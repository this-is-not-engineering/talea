package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/this-is-not-engineering/talea/internal/merge"
	"github.com/this-is-not-engineering/talea/internal/read"
)

// The commands that call the server, those of step 1. Text from others goes through
// read.Show, so that it cannot steer a terminal.

type uploaded struct {
	ContentID string `json:"content_id"`
}

// put is one upload. open starts the bytes from the beginning.
func (c *client) put(ctx context.Context, repo string, size int64, open func() (io.ReadCloser, error)) (body []byte, id string, err error) {
	path, err := repoPath(repo)
	if err != nil {
		return nil, "", err
	}
	err = again(ctx, func() error {
		f, err := open()
		if err != nil {
			return err
		}
		defer f.Close()
		var content io.Reader = f
		if size == 0 {
			content = http.NoBody // with another reader of length 0 the body is chunked
		}
		res, err := c.request(ctx, "PUT", path+"/blobs", content, func(r *http.Request) {
			r.ContentLength = size
			// A refused upload sends no bytes.
			r.Header.Set("Expect", "100-continue")
		})
		if err != nil {
			return err
		}
		if body, err = answered(res); err != nil {
			return err
		}
		var u uploaded
		err = json.Unmarshal(body, &u)
		id = u.ContentID
		return err
	})
	return body, id, err
}

func (c *client) putFile(ctx context.Context, repo, file string) ([]byte, string, error) {
	info, err := os.Stat(file)
	if err != nil {
		return nil, "", err
	}
	if !info.Mode().IsRegular() {
		return nil, "", fmt.Errorf("%s is not a file", file)
	}
	return c.put(ctx, repo, info.Size(), func() (io.ReadCloser, error) { return os.Open(file) })
}

func upload(ctx context.Context, args []string) error {
	f := newCommand("upload")
	asJSON := f.Bool("json", false, "")
	if err := f.parse(args, 2, 2); err != nil {
		return err
	}
	c, err := newClient()
	if err != nil {
		return err
	}
	body, id, err := c.putFile(ctx, f.arg(0), f.arg(1))
	if err != nil {
		return err
	}
	if *asJSON {
		_, err = os.Stdout.Write(body)
	} else {
		_, err = fmt.Println(id)
	}
	return err
}

// at gives the changeset of a revision; "" is the default branch.
func (c *client) at(ctx context.Context, repo, rev string) (string, error) {
	var out read.DirListOutput
	_, err := c.call(ctx, "dir_list", read.DirList{Repo: repo, Rev: rev, Limit: 1}, &out)
	return out.ChangesetID.String(), err
}

// cat writes the bytes of one file.
func cat(ctx context.Context, args []string) error {
	f := newCommand("cat")
	rev := f.String("rev", "", "")
	if err := f.parse(args, 2, 2); err != nil {
		return err
	}
	c, err := newClient()
	if err != nil {
		return err
	}
	repo, err := repoPath(f.arg(0))
	if err != nil {
		return err
	}
	// The raw route takes a revision, so the default branch is resolved first.
	if *rev == "" {
		if *rev, err = c.at(ctx, f.arg(0), ""); err != nil {
			return err
		}
	}
	parts := strings.Split(f.arg(1), "/")
	for i, p := range parts {
		if p == "" || p == "." || p == ".." {
			return fmt.Errorf("%q is not the path of a file", f.arg(1))
		}
		parts[i] = url.PathEscape(p)
	}
	res, err := c.request(ctx, "GET", repo+"/raw/"+url.PathEscape(*rev)+"/"+strings.Join(parts, "/"), nil, nil)
	if err != nil {
		return err
	}
	if res.StatusCode != http.StatusOK {
		_, err := answered(res)
		return err
	}
	defer res.Body.Close()
	_, err = io.Copy(os.Stdout, res.Body)
	return err
}

// ls lists a directory, or the files that a glob finds, to the end.
func ls(ctx context.Context, args []string) error {
	f := newCommand("ls")
	rev, glob, asJSON := f.String("rev", "", ""), f.String("glob", "", ""), f.Bool("json", false, "")
	if err := f.parse(args, 1, 2); err != nil {
		return err
	}
	c, err := newClient()
	if err != nil {
		return err
	}
	in := read.DirList{Repo: f.arg(0), Rev: *rev, Path: f.arg(1), Glob: *glob}
	for {
		var out read.DirListOutput
		body, err := c.call(ctx, "dir_list", in, &out)
		if err != nil {
			return err
		}
		if *asJSON {
			os.Stdout.Write(body) // one line for each page
		} else {
			for _, e := range out.Entries {
				kind, size := e.Type, ""
				if e.Executable {
					kind = "exec"
				}
				if e.Size != nil {
					size = fmt.Sprint(*e.Size)
				}
				fmt.Printf("%-9s %10s  %s\n", kind, size, read.Show(e.Name))
			}
		}
		if out.Cursor == "" {
			return nil
		}
		in.Cursor = out.Cursor
	}
}

// show prints one changeset.
func show(ctx context.Context, args []string) error {
	f := newCommand("show")
	asJSON := f.Bool("json", false, "")
	if err := f.parse(args, 1, 2); err != nil {
		return err
	}
	c, err := newClient()
	if err != nil {
		return err
	}
	rev := f.arg(1)
	if rev == "" {
		if rev, err = c.at(ctx, f.arg(0), ""); err != nil {
			return err
		}
	}
	var out read.Changeset
	body, err := c.call(ctx, "changeset_get", read.ChangesetGet{Repo: f.arg(0), Rev: rev}, &out)
	if err != nil {
		return err
	}
	if *asJSON {
		_, err = os.Stdout.Write(body)
		return err
	}
	date := func(microseconds int64) string {
		return time.UnixMicro(microseconds).UTC().Format("2006-01-02 15:04:05 UTC")
	}
	fmt.Printf("changeset %s\ngit       %s\n", out.ChangesetID, out.GitID)
	for _, p := range out.Parents {
		fmt.Printf("parent    %s\n", p)
	}
	if o := out.Origin; o != nil {
		by := read.Show(o.By) + ", verified"
		if o.LaunchedBy != "" {
			by = read.Show(o.By) + ", started by " + read.Show(o.LaunchedBy) + ", verified"
		}
		fmt.Printf("by        %s\n", by)
	}
	fmt.Printf("author    %s  %s  (as the commit claims)\n", read.Show(out.Author), date(out.AuthoredAt))
	fmt.Printf("committer %s  %s\n", read.Show(out.Committer), date(out.CommittedAt))
	for _, l := range out.Landed {
		fmt.Printf("landed    %s  move %d  %s\n", read.Show(l.Ref), l.MoveNo, l.LandedID)
	}
	if out.Draft != nil {
		fmt.Printf("draft     on no branch, expires %s\n", date(out.Draft.ExpiresAt))
	}
	fmt.Println()
	for line := range strings.Lines(out.Message) {
		fmt.Printf("    %s\n", read.Show(strings.TrimSuffix(line, "\n")))
	}
	return nil
}

var hexID = regexp.MustCompile(`^[0-9a-f]{16,64}$`)

// changeset gives the full id of an argument that names a changeset to write
// from: an id and not a branch.
func (c *client) changeset(ctx context.Context, what, repo, id string) (string, error) {
	if !hexID.MatchString(id) {
		return "", fmt.Errorf("%s is the id of a changeset (16 hex digits or more), not %q", what, id)
	}
	if len(id) == 64 {
		return id, nil
	}
	var out read.Changeset
	if _, err := c.call(ctx, "changeset_get", read.ChangesetGet{Repo: repo, Rev: id}, &out); err != nil {
		return "", err
	}
	if out.Ref != "" {
		return "", fmt.Errorf("%s %q is the name of a branch or tag: give the id of the changeset", what, id)
	}
	return out.ChangesetID.String(), nil
}

// fileChange uploads one file of the disk and makes its change: the mode is that
// of the file.
func (c *client) fileChange(ctx context.Context, repo, path, file string) (merge.Change, error) {
	change := merge.Change{Path: path, Mode: "file"}
	info, err := os.Lstat(file)
	if err != nil {
		return change, err
	}
	switch {
	case info.Mode()&fs.ModeSymlink != 0:
		target, err := os.Readlink(file)
		if err != nil {
			return change, err
		}
		change.Mode = "link"
		_, change.ContentID, err = c.put(ctx, repo, int64(len(target)),
			func() (io.ReadCloser, error) { return io.NopCloser(strings.NewReader(target)), nil })
		return change, err
	case info.Mode()&0o100 != 0:
		change.Mode = "exec"
	}
	_, change.ContentID, err = c.putFile(ctx, repo, file)
	return change, err
}

// baseContents sets base_content_id for each change whose path the parent has as
// a file.
func (c *client) baseContents(ctx context.Context, repo, parent string, changes []merge.Change) error {
	const most = 20 // files of one file_read
	for len(changes) > 0 {
		batch := changes[:min(most, len(changes))]
		changes = changes[len(batch):]
		in := read.FileRead{Repo: repo, Rev: parent}
		for _, change := range batch {
			in.Files = append(in.Files, read.FileReq{Path: change.Path, MaxLines: 1})
		}
		var out read.FileReadOutput
		if _, err := c.call(ctx, "file_read", in, &out); err != nil {
			return err
		}
		if len(out.Files) != len(batch) {
			return fmt.Errorf("file_read answered for %d of %d files", len(out.Files), len(batch))
		}
		for i, file := range out.Files { // in the order of the request
			if file.ContentID != nil {
				batch[i].BaseContentID = file.ContentID.String()
			}
		}
	}
	return nil
}

// repeated collects a flag that may come more than once.
type repeated []string

func (r *repeated) String() string     { return strings.Join(*r, " ") }
func (r *repeated) Set(v string) error { *r = append(*r, v); return nil }

func changesetCreate(ctx context.Context, args []string) error {
	f := newCommand("changeset create")
	parent, message, messageFile := f.String("parent", "", ""), f.String("m", "", ""), f.String("F", "", "")
	input, asJSON := f.String("input", "", ""), f.Bool("json", false, "")
	var puts, deletes repeated
	f.Var(&puts, "put", "")
	f.Var(&deletes, "delete", "")
	if err := f.parse(args, 1, 1); err != nil {
		return err
	}
	if *parent == "" || (*message == "") == (*messageFile == "") {
		return fmt.Errorf("%w: changeset create needs --parent and one of -m and -F", errUsage)
	}
	c, err := newClient()
	if err != nil {
		return err
	}
	// The time of this side, so that a repeat gives the same changeset.
	now := time.Now().Unix()
	in := merge.ChangesetCreate{Repo: f.arg(0), Message: *message, Time: &now, Changes: []merge.Change{}}
	if *messageFile != "" {
		b, err := os.ReadFile(*messageFile)
		if err != nil {
			return err
		}
		in.Message = string(b)
	}
	if *parent != "none" {
		id, err := c.changeset(ctx, "--parent", in.Repo, *parent)
		if err != nil {
			return err
		}
		in.ParentID = &id
	}
	for _, put := range puts {
		path, file, ok := strings.Cut(put, "=")
		if !ok {
			file = path
		}
		change, err := c.fileChange(ctx, in.Repo, path, file)
		if err != nil {
			return err
		}
		in.Changes = append(in.Changes, change)
	}
	if in.ParentID != nil {
		if err := c.baseContents(ctx, in.Repo, *in.ParentID, in.Changes); err != nil {
			return err
		}
	}
	for _, path := range deletes {
		in.Changes = append(in.Changes, merge.Change{Path: path, Delete: true})
	}
	// --input is the changes of the API, sent as they are.
	if *input != "" {
		var b []byte
		if *input == "-" {
			b, err = io.ReadAll(os.Stdin)
		} else {
			b, err = os.ReadFile(*input)
		}
		if err != nil {
			return err
		}
		var more []merge.Change
		d := json.NewDecoder(bytes.NewReader(b))
		d.DisallowUnknownFields()
		if err := d.Decode(&more); err != nil {
			return fmt.Errorf("--input is a JSON list of changes: %w", err)
		}
		in.Changes = append(in.Changes, more...)
	}
	var out merge.ChangesetCreateOutput
	var body []byte
	err = again(ctx, func() (err error) {
		body, err = c.call(ctx, "changeset_create", in, &out)
		return err
	})
	if err != nil {
		return err
	}
	if *asJSON {
		_, err = os.Stdout.Write(body)
		return err
	}
	for _, p := range out.NormalizedPaths {
		fmt.Fprintf(os.Stderr, "line ends changed to LF: %s\n", read.Show(p))
	}
	fmt.Printf("draft, git %s, expires %s\n%s\n", out.GitID,
		time.UnixMicro(out.ExpiresAt).UTC().Format(time.DateOnly), out.ChangesetID)
	return nil
}
