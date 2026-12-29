package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/this-is-not-engineering/talea/internal/read"
	"github.com/this-is-not-engineering/talea/internal/store"
)

// importCommand is tal import (import.md, "On the command line"). The server
// fetches an address; a directory or a bundle file is sent from here.
func importCommand(ctx context.Context, args []string) error {
	f := newCommand("import")
	stop, asJSON := f.Bool("stop", false, ""), f.Bool("json", false, "")
	follow := f.Bool("follow", false, "")
	if err := f.parse(args, 1, 2); err != nil {
		return err
	}
	want := 2
	if *stop {
		want = 1
	}
	if len(f.args) != want || *follow && (*stop || !strings.Contains(f.arg(0), "://")) {
		return fmt.Errorf("%w: import <url|directory|bundle> <repo>, import --follow <url> <repo>, or import --stop <repo>", errUsage)
	}
	c, err := newClient()
	if err != nil {
		return err
	}
	repo := f.arg(want - 1)
	var row store.Import
	if *stop {
		body, err := c.call(ctx, "import_stop", store.ImportInput{Repo: repo}, &row)
		if err != nil {
			return err
		}
		if *asJSON {
			_, err = os.Stdout.Write(body)
			return err
		}
		fmt.Println("the import is", row.State)
		return nil
	}

	// The source is looked at before a repository is made for it.
	source := f.arg(0)
	isURL := strings.Contains(source, "://")
	bundle := source
	lfsDir := "" // of a directory source: its LFS objects are sent first
	if !isURL {
		info, err := os.Stat(source)
		if err != nil {
			return fmt.Errorf("%s is no directory, no bundle file and no https URL: %w", source, err)
		}
		if info.IsDir() {
			lfsDir = source
			dir, err := os.MkdirTemp("", "tal-import-*")
			if err != nil {
				return err
			}
			defer os.RemoveAll(dir)
			bundle = filepath.Join(dir, "bundle")
			if err := makeBundle(ctx, source, bundle); err != nil {
				return err
			}
		}
	}
	if _, err := c.call(ctx, "repo_get", store.RepoGetInput{Repo: repo}, &store.Repository{}); err != nil {
		var e *apiError
		if !errors.As(err, &e) || e.Code != "not_found" {
			return err
		}
		if _, err := c.call(ctx, "repo_create", store.RepoCreateInput{Repo: repo}, &store.Repository{}); err != nil {
			return err
		}
	}
	if *follow {
		return c.startFollow(ctx, repo, source, *asJSON)
	}
	if isURL {
		// The same address is returned again, so the call may repeat.
		in := store.ImportStartInput{Repo: repo, URL: source, Credential: credential(ctx, source)}
		err = again(ctx, func() error {
			_, err := c.call(ctx, "import_start", in, &row)
			return err
		})
	} else {
		if lfsDir != "" {
			if err := c.sendObjects(ctx, lfsDir, repo); err != nil {
				return err
			}
		}
		row, err = c.sendBundle(ctx, repo, bundle)
	}
	if err != nil {
		return err
	}
	return c.follow(ctx, repo, *asJSON)
}

// gitHere runs the person's own git. Without the variables of a git that runs tal,
// -C names the repository.
func gitHere(ctx context.Context, stdin io.Reader, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Stdin = stdin
	var out, errs bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errs
	cmd.Env = slices.DeleteFunc(os.Environ(), func(v string) bool {
		name, _, _ := strings.Cut(v, "=")
		return name == "GIT_DIR" || name == "GIT_WORK_TREE" || name == "GIT_COMMON_DIR" || name == "GIT_OBJECT_DIRECTORY" || name == "GIT_NAMESPACE"
	})
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("git %s: %w: %s", args[0], err, strings.TrimSpace(errs.String()))
	}
	return out.Bytes(), nil
}

// makeBundle packs the branches and tags of the repository in dir. HEAD goes with
// them, so that the server knows the default branch.
func makeBundle(ctx context.Context, dir, file string) error {
	args := []string{"-C", dir, "bundle", "create", "--quiet", file, "--branches", "--tags"}
	if _, err := gitHere(ctx, nil, "-C", dir, "rev-parse", "--verify", "--quiet", "HEAD"); err == nil {
		args = append(args, "HEAD")
	}
	_, err := gitHere(ctx, nil, args...)
	return err
}

// credential asks the person's own git. None is no fault: the source may be open.
func credential(ctx context.Context, address string) *store.ImportCredential {
	out, err := gitHere(ctx, strings.NewReader("url="+address+"\n\n"), "credential", "fill")
	if err != nil {
		return nil
	}
	var c store.ImportCredential
	for line := range strings.Lines(string(out)) {
		key, value, _ := strings.Cut(strings.TrimSuffix(line, "\n"), "=")
		switch key {
		case "username":
			c.User = value
		case "password":
			c.Password = value
		}
	}
	if c.Password == "" {
		return nil
	}
	return &c
}

func (c *client) sendBundle(ctx context.Context, repo, file string) (row store.Import, err error) {
	path, err := repoPath(repo)
	if err != nil {
		return row, err
	}
	f, err := os.Open(file)
	if err != nil {
		return row, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return row, err
	}
	res, err := c.request(ctx, "PUT", path+"/import", f, func(r *http.Request) {
		r.ContentLength = info.Size()
		r.Header.Set("Expect", "100-continue")
	})
	if err != nil {
		return row, err
	}
	body, err := answered(res)
	if err != nil {
		return row, err
	}
	return row, json.Unmarshal(body, &row)
}

// follow shows the progress once a second until the import ends, and then the
// report. Ctrl-C ends only this.
func (c *client) follow(ctx context.Context, repo string, asJSON bool) error {
	shown := ""
	for {
		var row store.Import
		var body []byte
		err := again(ctx, func() (err error) {
			body, err = c.call(ctx, "import_get", store.ImportInput{Repo: repo}, &row)
			return err
		})
		if ctx.Err() != nil {
			return errors.New("the import goes on; tal import --stop " + repo + " ends it")
		}
		if err != nil {
			return err
		}
		if row.State != "waiting" && row.State != "running" {
			if asJSON {
				if _, err := os.Stdout.Write(body); err != nil {
					return err
				}
			} else if len(row.Report) > 0 {
				if err := printReport(os.Stdout, row.Report); err != nil {
					return err
				}
			}
			if row.State != "done" {
				return fmt.Errorf("the import %s", row.State)
			}
			return nil
		}
		var p struct {
			Phase       string
			Done, Total int
		}
		now := row.State
		if json.Unmarshal(row.Progress, &p) == nil && p.Phase != "" {
			now = p.Phase
			if p.Total > 0 {
				now = fmt.Sprintf("%s %d of %d", p.Phase, p.Done, p.Total)
			}
		}
		if now != shown {
			fmt.Fprintln(os.Stderr, read.Show(now))
			shown = now
		}
		select {
		case <-ctx.Done():
		case <-time.After(time.Second):
		}
	}
}

// printReport writes the report of import.md, "The report", for a person. The
// text of the source goes through read.Show.
func printReport(w io.Writer, report []byte) error {
	var r struct {
		Result  string
		Refs    struct{ Created, Moved, Unchanged int }
		Kept    []struct{ Ref, Here, Source string }
		Refused []struct{ Ref, Reason string }
		Skipped []struct {
			Ref, Reason string
		}
		OtherRefs map[string]int `json:"other_refs"`
		New       struct {
			Commits, Tags, Contents int
		}
		Warnings []struct {
			Message string
			Count   int
		}
		LFS struct {
			Pointers, Fetched int
			Missing           []string
		}
		Problem *struct{ Reason, Text, Object string }
	}
	if err := json.Unmarshal(report, &r); err != nil {
		return err
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s: %d refs created, %d moved, %d unchanged\n", read.Show(r.Result), r.Refs.Created, r.Refs.Moved, r.Refs.Unchanged)
	fmt.Fprintf(&b, "new: %d commits, %d tags, %d contents\n", r.New.Commits, r.New.Tags, r.New.Contents)
	for _, k := range r.Kept {
		here := k.Here
		if here == "" {
			here = "deleted"
		}
		fmt.Fprintf(&b, "kept %s: here %s, source %s\n", read.Show(k.Ref), read.Show(here), read.Show(k.Source))
	}
	for _, x := range r.Refused {
		fmt.Fprintf(&b, "refused %s: %s\n", read.Show(x.Ref), read.Show(x.Reason))
	}
	for _, x := range r.Skipped {
		fmt.Fprintf(&b, "skipped %s: %s\n", read.Show(x.Ref), read.Show(x.Reason))
	}
	for _, name := range slices.Sorted(maps.Keys(r.OtherRefs)) {
		fmt.Fprintf(&b, "left out: %d refs under %s\n", r.OtherRefs[name], read.Show(name))
	}
	for _, x := range r.Warnings {
		fmt.Fprintf(&b, "warning: %s in %d objects\n", read.Show(x.Message), x.Count)
	}
	if r.LFS.Pointers > 0 || r.LFS.Fetched > 0 || len(r.LFS.Missing) > 0 {
		fmt.Fprintf(&b, "%d LFS pointers, %d large files fetched, %d missing at the source\n", r.LFS.Pointers, r.LFS.Fetched, len(r.LFS.Missing))
	}
	if p := r.Problem; p != nil {
		fmt.Fprintf(&b, "%s: %s\n", read.Show(p.Reason), read.Show(p.Text))
		if p.Object != "" {
			fmt.Fprintf(&b, "object %s\n", read.Show(p.Object))
		}
	}
	_, err := io.WriteString(w, b.String())
	return err
}
