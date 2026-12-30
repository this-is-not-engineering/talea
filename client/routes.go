package client

// The routes that carry bytes and are no operations (writing.md, "Uploads";
// reading.md, "HTTP reads"; import.md).

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
)

// RepoPath is /v1/repos/<owner>/<name> of a repository owner/name, where its
// routes are.
func RepoPath(repo string) (string, error) {
	owner, name, ok := strings.Cut(repo, "/")
	if !ok || owner == "" || name == "" || owner == ".." || name == ".." || strings.Contains(name, "/") {
		return "", fmt.Errorf("a repository is owner/name, not %q", repo)
	}
	return "/v1/repos/" + url.PathEscape(owner) + "/" + url.PathEscape(name), nil
}

// Upload keeps size bytes of content for 24 hours, for the ContentID of a change
// of ChangesetCreate. A repeat does no harm. It does not close content.
func (c *Client) Upload(ctx context.Context, repo string, size int64, content io.Reader) (UploadOutput, error) {
	var out UploadOutput
	err := c.put(ctx, repo, "/blobs", size, content, &out)
	return out, err
}

// ImportBundle starts an import of a git bundle of size bytes. ImportGet shows
// how it goes. It does not close bundle.
func (c *Client) ImportBundle(ctx context.Context, repo string, size int64, bundle io.Reader) (Import, error) {
	var out Import
	err := c.put(ctx, repo, "/import", size, bundle, &out)
	return out, err
}

func (c *Client) put(ctx context.Context, repo, route string, size int64, content io.Reader, out any) error {
	path, err := RepoPath(repo)
	if err != nil {
		return err
	}
	body := io.NopCloser(content) // the transport would close it
	if size == 0 {
		body = http.NoBody // with another reader of length 0 the body is chunked
	}
	res, err := c.Do(ctx, http.MethodPut, path+route, body, func(r *http.Request) {
		r.ContentLength = size
		// A refused upload sends no bytes.
		r.Header.Set("Expect", "100-continue")
	})
	if err != nil {
		return err
	}
	data, err := Answer(res)
	if err != nil {
		return err
	}
	return json.Unmarshal(data, out)
}

// Download is the body of Raw or of Archive. The caller reads it to its end and
// closes it. Only a body that was read without an error is whole: the server
// breaks the connection rather than end a part as if it were all.
type Download struct {
	io.ReadCloser
	ChangesetID string // that was read
	Size        int64  // -1: not known
	ContentID   string // of the file; empty for an archive
	Link        bool   // the file is a symbolic link, and the body is its target
}

// RawInput names one file.
type RawInput struct {
	Repo string
	Rev  string // a branch, a tag or a changeset id; it is needed
	Path string // as in an answer of the server, "/caf%E9.txt" included
	LFS  bool   // the object behind an LFS pointer
}

// Raw gives the bytes of one file.
func (c *Client) Raw(ctx context.Context, in RawInput) (*Download, error) {
	path := in.Path
	if rest, coded := strings.CutPrefix(path, "/"); coded {
		var err error
		if path, err = url.PathUnescape(rest); err != nil {
			return nil, fmt.Errorf("%q is not the path of a file", in.Path)
		}
	}
	parts := strings.Split(path, "/")
	for i, p := range parts {
		if p == "" || p == "." || p == ".." {
			return nil, fmt.Errorf("%q is not the path of a file", in.Path)
		}
		parts[i] = url.PathEscape(p)
	}
	return c.download(ctx, in.Repo, "/raw/", in.Rev, "/"+strings.Join(parts, "/"), in.LFS)
}

// ArchiveInput names the files of one revision.
type ArchiveInput struct {
	Repo string
	Rev  string // a branch, a tag or a changeset id; it is needed
	LFS  bool   // the objects in place of their LFS pointers
}

// Archive gives a tar of all files of a revision.
func (c *Client) Archive(ctx context.Context, in ArchiveInput) (*Download, error) {
	return c.download(ctx, in.Repo, "/archive/", in.Rev, ".tar", in.LFS)
}

func (c *Client) download(ctx context.Context, repo, route, rev, rest string, lfs bool) (*Download, error) {
	path, err := RepoPath(repo)
	if err != nil {
		return nil, err
	}
	if rev == "" || rev == "." || rev == ".." {
		return nil, fmt.Errorf("%q is not a revision", rev)
	}
	path += route + url.PathEscape(rev) + rest // a slash in rev is %2F
	if lfs {
		path += "?lfs=true"
	}
	res, err := c.Do(ctx, http.MethodGet, path, nil, nil)
	if err != nil {
		return nil, err
	}
	if res.StatusCode != http.StatusOK {
		_, err := Answer(res)
		return nil, err
	}
	return &Download{ReadCloser: res.Body, ChangesetID: res.Header.Get("Talea-Changeset"), Size: res.ContentLength,
		ContentID: contentID(res.Header.Get("ETag"), route), Link: res.Header.Get("Talea-Mode") == "link"}, nil
}

// contentID is the ETag of a file; that of an archive is no id.
func contentID(etag, route string) string {
	if route != "/raw/" {
		return ""
	}
	return strings.Trim(etag, `"`)
}
