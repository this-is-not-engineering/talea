package api

import (
	"net/http"
	"slices"
	"strings"

	"github.com/this-is-not-engineering/talea/internal/access"
	"github.com/this-is-not-engineering/talea/internal/read"
)

// archive is GET …/archive/<rev>.tar (reading.md, "HTTP reads"). The token and
// the repository are checked before the ETag is compared.
func (a *api) archive(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	st := state(ctx)
	rev, isTar := strings.CutSuffix(r.PathValue("file"), ".tar")
	name := r.PathValue("owner") + "/" + r.PathValue("name")
	l := line{operation: "archive", repo: name, rev: rev, result: "ok"}
	var tree *read.Archive
	release, err := a.begin(ctx, st, true)
	if err == nil {
		defer release()
		if st.caller.Anonymous {
			err = a.anonymous(ctx, st.caller, true, name)
		}
	}
	if err == nil && !isTar {
		err = access.ErrNotFound
	}
	if err == nil {
		err = a.guarded(ctx, st, name, []string{rev}, func() (err error) {
			tree, err = a.read.Archive(ctx, st.caller, name, rev, r.URL.Query().Get("lfs") == "true")
			return err
		})
	}
	if err != nil {
		e := a.toError(st, err)
		l.result, l.cause = e.Code, e.cause
		st.log(l)
		writeError(w, e)
		return
	}
	etag := `"` + tree.ETag + `"`
	h := w.Header()
	if tree.ETag != "" {
		h.Set("ETag", etag)
	}
	h.Set("Talea-Changeset", tree.ChangesetID.String())
	h.Set("Cache-Control", "private, no-cache")
	h.Set("X-Content-Type-Options", "nosniff")
	if tree.ETag != "" && slices.Contains(strings.Split(strings.ReplaceAll(r.Header.Get("If-None-Match"), " ", ""), ","), etag) {
		st.log(l)
		w.WriteHeader(http.StatusNotModified)
		return
	}
	h.Set("Content-Type", "application/x-tar")
	if r.Method == http.MethodHead {
		st.log(l)
		return
	}
	if err := tree.Write(ctx, w); err != nil {
		e := a.toError(st, err)
		l.result, l.cause = e.Code, e.cause
		st.log(l)
		// The tar must not end as if it were whole.
		panic(http.ErrAbortHandler)
	}
	st.log(l)
}
