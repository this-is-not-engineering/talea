package api

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"syscall"
	"time"

	"github.com/this-is-not-engineering/talea/internal/format"
	"github.com/this-is-not-engineering/talea/internal/read"
	"github.com/this-is-not-engineering/talea/internal/store"
)

// The two routes that carry bytes: uploads (writing.md) and raw (reading.md).

const (
	leastCharge = 4 << 10 // of upload_bytes_per_day for one content (access.md)
	leastFree   = 0.05    // of the disk, for an upload
)

// Variables only for the tests.
var (
	uploadIdle = 60 * time.Second
	freeShare  = diskFree
)

func diskFree(dir string) (float64, error) {
	var s syscall.Statfs_t
	if err := syscall.Statfs(dir, &s); err != nil {
		return 0, err
	}
	return float64(s.Bavail) / float64(s.Blocks), nil
}

// uploaded is the answer to an upload. It is the same whether the server had the
// bytes or not.
type uploaded struct {
	ContentID format.ID    `json:"content_id"`
	GitID     format.GitID `json:"git_id"`
	Size      int64        `json:"size"`
	ExpiresAt int64        `json:"expires_at"`
}

// idleReader ends a body that sends nothing for uploadIdle. It keeps the error
// that the client's side gave.
type idleReader struct {
	r   io.Reader
	rc  *http.ResponseController
	err error
}

func (b *idleReader) Read(p []byte) (int, error) {
	b.rc.SetReadDeadline(time.Now().Add(uploadIdle))
	n, err := b.r.Read(p)
	if err != nil && err != io.EOF {
		b.err = err
	}
	return n, err
}

// upload is PUT …/blobs.
func (a *api) upload(w http.ResponseWriter, r *http.Request) {
	st := state(r.Context())
	l := line{operation: "upload", repo: r.PathValue("owner") + "/" + r.PathValue("name"), result: "ok"}
	up, err := a.receive(w, r, st, l.repo)
	if err != nil {
		e := a.toError(st, err)
		l.result, l.cause = e.Code, e.cause
		st.log(l)
		writeError(w, e)
		return
	}
	st.later(up.Cleanup)
	st.log(l)
	data, _ := json.Marshal(uploaded{up.ID, up.Git, up.Size, up.ExpiresAt}) // ids and numbers cannot fail
	writeJSON(w, http.StatusOK, data)
}

// receive makes every check before it reads the body, so that a client that
// sends Expect: 100-continue and is refused sends nothing.
func (a *api) receive(w http.ResponseWriter, r *http.Request, st *request, name string) (*store.Upload, error) {
	ctx := r.Context()
	release, err := a.begin(ctx, st, false)
	if err != nil {
		return nil, err
	}
	defer release()
	if st.caller.Anonymous {
		return nil, a.refuse(ctx, st, a.anonymous(ctx, st.caller, false, name))
	}
	repo, err := a.Store.OpenRepo(ctx, st.caller, name, "write")
	if err != nil {
		return nil, err
	}
	refused := func(field, message string) error {
		e := invalidError(message)
		e.Details = map[string]any{"field": field, "reason": field}
		return e
	}
	size := r.ContentLength
	switch _, encoded := r.Header["Content-Encoding"]; {
	case repo.Mode == "archived":
		return nil, coded("denied", repo.Name+" is archived", map[string]any{"reason": "archived"})
	case len(r.TransferEncoding) > 0 || size < 0 || r.Header.Get("Content-Length") == "":
		return nil, refused("content_length", "Content-Length is required, and the body is not chunked")
	case encoded:
		return nil, refused("content_encoding", "send the bytes as they are, without Content-Encoding")
	case size > store.MaxObject:
		return nil, coded("too_large", fmt.Sprintf("an upload has at most %d bytes", int64(store.MaxObject)),
			map[string]any{"limit": "content_bytes", "max": int64(store.MaxObject), "value": size})
	}
	budgets, err := a.budgets(ctx, st, "upload_bytes_per_day")
	if err != nil {
		return nil, err
	}
	if wait, ok := a.Limiter.Take("upload_bytes_per_day", budgets, max(size, leastCharge)); !ok {
		return nil, limited("upload_bytes_per_day", budgets, wait)
	}
	free, err := freeShare(a.DataDir)
	if err != nil {
		return nil, err
	}
	if free < leastFree {
		return nil, coded("unavailable", "the disk of the server is nearly full", nil).wait(unavailableWait)
	}
	rc := http.NewResponseController(w)
	body := &idleReader{r: r.Body, rc: rc}
	up, err := a.Store.Upload(ctx, repo.Access.ID, st.caller.Principal, body, size)
	if body.err != nil {
		return nil, refused("body", "the body ended before Content-Length")
	}
	rc.SetReadDeadline(time.Time{})
	return up, err
}

// raw is GET …/raw/<rev>/<path>.
func (a *api) raw(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	st := state(ctx)
	name, rev := r.PathValue("owner")+"/"+r.PathValue("name"), r.PathValue("rev")
	l := line{operation: "raw", repo: name, rev: rev, result: "ok"}
	var file *read.RawFile
	var text bool
	release, err := a.begin(ctx, st, true)
	if err == nil {
		defer release()
		if st.caller.Anonymous {
			err = a.anonymous(ctx, st.caller, true, name)
		}
	}
	if err == nil {
		err = a.guarded(ctx, st, name, []string{rev}, func() (err error) {
			file, err = a.read.Raw(ctx, st.caller, name, rev, []byte(r.PathValue("path")), r.URL.Query().Get("lfs") == "true")
			return err
		})
	}
	if file != nil {
		defer file.Close()
		if !file.LFS { // too large to be read for this alone
			text, err = file.IsText()
		}
	}
	if err != nil {
		e := a.toError(st, err)
		l.result, l.cause = e.Code, e.cause
		st.log(l)
		writeError(w, e)
		return
	}
	_, w, _, done, err := a.cutting(ctx, w, name)
	defer done()
	if err != nil {
		e := a.toError(st, err)
		l.result, l.cause = e.Code, e.cause
		st.log(l)
		writeError(w, e)
		return
	}
	st.log(l)
	// A stored HTML file must not run on the address of the server.
	h := w.Header()
	h.Set("Content-Type", "application/octet-stream")
	if text {
		h.Set("Content-Type", "text/plain; charset=utf-8")
	}
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Content-Security-Policy", "sandbox; default-src 'none'")
	h.Set("ETag", `"`+file.ContentID.String()+`"`)
	h.Set("Talea-Changeset", file.ChangesetID.String())
	h.Set("Cache-Control", "private, no-cache")
	if file.Link {
		h.Set("Talea-Mode", "link")
	}
	// Many small ranges would read the file as often: the caller gets all of it.
	if strings.Contains(r.Header.Get("Range"), ",") {
		r.Header.Del("Range")
	}
	http.ServeContent(w, r, "", time.Time{}, file)
}
