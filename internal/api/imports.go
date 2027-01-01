package api

// The operations of an import (import.md, "Operations"). The run itself is a job
// of the server (gitcopy.Importer).

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"time"

	"github.com/this-is-not-engineering/talea/internal/access"
	"github.com/this-is-not-engineering/talea/internal/format"
	"github.com/this-is-not-engineering/talea/internal/gitcopy"
	"github.com/this-is-not-engineering/talea/internal/store"
)

func importCalls() []*operation {
	at := func(in store.ImportInput) (string, []string) { return in.Repo, nil }
	return []*operation{
		op("import_start", func(in store.ImportStartInput) (string, []string) { return in.Repo, nil },
			func(ctx context.Context, a *api, c *access.Caller, in store.ImportStartInput) (store.Import, error) {
				return a.Store.ImportStart(ctx, c, in, a.CredentialKey)
			}),
		op("import_get", at, func(ctx context.Context, a *api, c *access.Caller, in store.ImportInput) (store.Import, error) {
			return a.Store.ImportGet(ctx, c, in)
		}), // not read(): an anonymous caller has no right import
		op("import_stop", at, func(ctx context.Context, a *api, c *access.Caller, in store.ImportInput) (store.Import, error) {
			return a.Store.ImportStop(ctx, c, in)
		}),
	}
}

// uploadBundle is PUT …/import: the body is a bundle, and a new import of it
// starts. Every check comes before the body is read.
func (a *api) uploadBundle(w http.ResponseWriter, r *http.Request) {
	st := state(r.Context())
	l := line{operation: "import_bundle", repo: r.PathValue("owner") + "/" + r.PathValue("name"), result: "ok"}
	out, err := a.receiveBundle(w, r, st, l.repo)
	if err != nil {
		e := a.toError(st, err)
		l.result, l.cause = e.Code, e.cause
		st.log(l)
		writeError(w, e)
		return
	}
	st.log(l)
	data, err := json.Marshal(out)
	if err != nil {
		writeError(w, a.toError(st, err))
		return
	}
	writeJSON(w, http.StatusOK, data)
}

func (a *api) receiveBundle(w http.ResponseWriter, r *http.Request, st *request, name string) (none store.Import, err error) {
	ctx := r.Context()
	release, err := a.begin(ctx, st, false)
	if err != nil {
		return none, err
	}
	defer release()
	if st.caller.Anonymous {
		return none, a.refuse(ctx, st, a.anonymous(ctx, st.caller, false, name))
	}
	repo, err := a.Store.OpenRepo(ctx, st.caller, name, "import")
	if err != nil {
		return none, err
	}
	size := r.ContentLength
	switch _, encoded := r.Header["Content-Encoding"]; {
	case repo.Mode == "following" || repo.Mode == "archived":
		return none, coded("denied", repo.Name+" is "+repo.Mode, map[string]any{"reason": repo.Mode})
	case a.Importer == nil:
		return none, coded("unavailable", "this server runs no imports", nil)
	case len(r.TransferEncoding) > 0 || size <= 0 || encoded:
		e := invalidError("send the bundle as it is, with Content-Length")
		e.Details = map[string]any{"field": "content_length", "reason": "content_length"}
		return none, e
	}
	budgets, err := a.budgets(ctx, st, "upload_bytes_per_day")
	if err != nil {
		return none, err
	}
	if wait, ok := a.Limiter.Take("upload_bytes_per_day", budgets, size); !ok {
		return none, limited("upload_bytes_per_day", budgets, wait)
	}
	rc := http.NewResponseController(w)
	body := &idleReader{r: r.Body, rc: rc}
	out, err := a.Bundles(ctx, st.caller, repo.Name, repo.Access.ID, body, size)
	if body.err != nil {
		return none, invalidError("the body ended before Content-Length")
	}
	rc.SetReadDeadline(time.Time{})
	return out, err
}

// Bundler puts an uploaded bundle into the home of repo and starts its import.
// The caller has passed every check of the server that got it.
type Bundler func(ctx context.Context, c *access.Caller, name string, repo format.RowID, body io.Reader, size int64) (store.Import, error)

// LocalBundle is the Bundler of the home, which needs the disk for the file.
func LocalBundle(im *gitcopy.Importer, dataDir string) Bundler {
	return func(ctx context.Context, c *access.Caller, name string, repo format.RowID, body io.Reader, size int64) (store.Import, error) {
		free, err := freeShare(dataDir)
		if err != nil {
			return store.Import{}, err
		}
		if free < leastFree {
			return store.Import{}, coded("unavailable", "the disk of the server is nearly full", nil).wait(unavailableWait)
		}
		return im.Bundle(ctx, c, name, repo, body, size)
	}
}
