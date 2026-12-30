package client

// The routes that carry bytes and are no operations (writing.md, "Uploads";
// reading.md, "HTTP reads"; import.md).

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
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

// Upload keeps content for 24 hours, for the ContentID of a change of
// ChangesetCreate. content has exactly size bytes and then ends, else the call
// fails; a part of a stream is an io.LimitReader. A repeat does no harm. It does
// not close content, and reads it no more after it has returned. So it returns
// only when a Read that runs has returned.
func (c *Client) Upload(ctx context.Context, repo string, size int64, content io.Reader) (UploadOutput, error) {
	var out UploadOutput
	err := c.put(ctx, repo, "/blobs", size, content, &out)
	return out, err
}

// ImportBundle starts an import of a git bundle of size bytes. ImportGet shows
// how it goes. It reads bundle as Upload reads its content.
func (c *Client) ImportBundle(ctx context.Context, repo string, size int64, bundle io.Reader) (Import, error) {
	var out Import
	err := c.put(ctx, repo, "/import", size, bundle, &out)
	return out, err
}

var (
	errLonger  = errors.New("the content is longer than its size")
	errShorter = errors.New("the content is shorter than its size")
)

// ended is nil if r has no more bytes.
func ended(r io.Reader) error {
	switch n, err := io.ReadFull(r, make([]byte, 1)); {
	case n > 0:
		return errLonger
	case err != io.EOF:
		return err
	}
	return nil
}

// exact gives the transport left bytes of r, and not the last of them if r has
// more: the server then never has a part as if it were all.
type exact struct {
	mu   sync.Mutex
	r    io.Reader
	left int64
	err  error // the failure of the content; ends all further reads
}

func (e *exact) Read(p []byte) (int, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.err != nil {
		return 0, e.err
	}
	if e.left <= 0 {
		return 0, io.EOF
	}
	n, err := e.r.Read(p[:min(int64(len(p)), e.left)])
	if e.left -= int64(n); e.left == 0 && (err == nil || err == io.EOF) {
		if e.err = ended(e.r); e.err != nil {
			return 0, e.err
		}
	} else if err == io.EOF {
		e.err = errShorter
	} else {
		e.err = err // nil, or a failure of the content
	}
	return n, err
}

// stop waits for a Read that runs, ends all further ones and gives how the
// content failed, if it did.
func (e *exact) stop() error {
	e.mu.Lock()
	defer e.mu.Unlock()
	why := e.err
	if why == nil {
		e.err = errors.New("the call has ended")
	}
	return why
}

func (c *Client) put(ctx context.Context, repo, route string, size int64, content io.Reader, out any) error {
	path, err := RepoPath(repo)
	if err != nil {
		return err
	}
	if size < 0 {
		return fmt.Errorf("the content cannot have %d bytes", size)
	}
	sent := &exact{r: content, left: size}
	body := io.NopCloser(sent) // the transport would close content
	if size == 0 {
		if err := ended(content); err != nil {
			return err
		}
		body = http.NoBody // with another reader of length 0 the body is chunked
	}
	res, err := c.Do(ctx, http.MethodPut, path+route, body, func(r *http.Request) {
		r.ContentLength = size
		// A refused upload sends no bytes.
		r.Header.Set("Expect", "100-continue")
	})
	// First the whole answer: an end of the body while it comes makes the
	// transport close the connection, and the answer is lost.
	var data []byte
	if err == nil {
		data, err = Answer(res)
	}
	// The transport can still run now. The content is the caller's again only
	// after this.
	// A failure of the content says more than what the closed connection gives,
	// and a refusal of the server says more than that.
	var refused *Error
	if why := sent.stop(); why != nil && (errors.Is(why, errLonger) || !errors.As(err, &refused)) {
		return why
	}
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
	// A proxy that compresses makes it weak.
	return strings.Trim(strings.TrimPrefix(etag, "W/"), `"`)
}
