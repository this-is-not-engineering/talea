package main

// The LFS objects of a directory that tal import reads go to the server first,
// through the batch API (large-files.md, "Import").

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	talea "github.com/this-is-not-engineering/talea/client"
)

// localObjects are the files of .git/lfs/objects of a repository, by oid.
func localObjects(ctx context.Context, dir string) (map[string]string, error) {
	out, err := gitHere(ctx, nil, "-C", dir, "rev-parse", "--git-common-dir")
	if err != nil {
		return nil, err
	}
	common := strings.TrimSpace(string(out))
	if !filepath.IsAbs(common) {
		common = filepath.Join(dir, common)
	}
	found := map[string]string{}
	err = filepath.WalkDir(filepath.Join(common, "lfs", "objects"), func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			if os.IsNotExist(err) {
				return nil
			}
			return err
		}
		if name := d.Name(); d.Type().IsRegular() && len(name) == 2*sha256.Size && strings.Trim(name, "0123456789abcdef") == "" {
			found[name] = path
		}
		return nil
	})
	return found, err
}

func (c *client) sendObjects(ctx context.Context, dir, repo string) error {
	files, err := localObjects(ctx, dir)
	if err != nil || len(files) == 0 {
		return err
	}
	if _, err := talea.RepoPath(repo); err != nil {
		return err
	}
	type object struct {
		OID  string `json:"oid"`
		Size int64  `json:"size"`
	}
	var all []object
	for oid, path := range files {
		info, err := os.Stat(path)
		if err != nil {
			return err
		}
		all = append(all, object{oid, info.Size()})
	}
	base := "/" + repo + ".git/info/lfs/objects/"
	// The routes of LFS take the token as a password, as git does.
	send := func(method, path string, body io.Reader, size int64) (*http.Response, error) {
		res, err := c.Do(ctx, method, path, body, func(r *http.Request) {
			r.SetBasicAuth("tal", c.Token)
			r.ContentLength = size
			r.Header.Set("Content-Type", "application/vnd.git-lfs+json")
		})
		if err != nil {
			return nil, err
		}
		if res.StatusCode != http.StatusOK {
			defer res.Body.Close()
			var said struct{ Message string }
			json.NewDecoder(io.LimitReader(res.Body, 4<<10)).Decode(&said)
			return nil, fmt.Errorf("send a large file: %s: %s", res.Status, said.Message)
		}
		return res, nil
	}
	sent := 0
	for len(all) > 0 {
		some := all[:min(len(all), 100)]
		all = all[len(some):]
		body, err := json.Marshal(map[string]any{"operation": "upload", "objects": some})
		if err != nil {
			return err
		}
		res, err := send("POST", base+"batch", bytes.NewReader(body), int64(len(body)))
		if err != nil {
			return err
		}
		var answer struct {
			Objects []struct {
				OID     string
				Size    int64
				Actions map[string]any
				Error   *struct{ Message string }
			}
		}
		err = json.NewDecoder(io.LimitReader(res.Body, 4<<20)).Decode(&answer)
		res.Body.Close()
		if err != nil {
			return err
		}
		for _, o := range answer.Objects {
			path, ok := files[o.OID]
			switch {
			case o.Error != nil:
				return fmt.Errorf("the large file %.12s was not taken: %s", o.OID, o.Error.Message)
			case !ok || o.Actions["upload"] == nil: // the server has it
				continue
			}
			f, err := os.Open(path)
			if err != nil {
				return err
			}
			// Not the link of the answer: the token goes to TAL_SERVER only.
			res, err := send("PUT", base+o.OID, f, o.Size)
			f.Close()
			if err != nil {
				return err
			}
			res.Body.Close()
			sent++
		}
	}
	if sent > 0 {
		fmt.Fprintf(os.Stderr, "%d large files sent\n", sent)
	}
	return nil
}
