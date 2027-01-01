package gitcopy

// The routes of Git LFS (large-files.md, "The HTTP routes"): git-lfs asks where
// to get or put each object, and moves the bytes. The door is that of git.

import (
	"bufio"
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/this-is-not-engineering/talea/internal/access"
	"github.com/this-is-not-engineering/talea/internal/format"
	"github.com/this-is-not-engineering/talea/internal/store"
)

const (
	lfsType       = "application/vnd.git-lfs+json"
	maxBatch      = 1000
	maxBatchBody  = 1 << 20
	leastObject   = 4 << 10 // of upload_bytes_per_day for one object (access.md)
	leastFreeDisk = 0.05    // for an upload
)

func (c *Copies) registerLFS(mux *http.ServeMux) {
	mux.HandleFunc("POST /{owner}/{name}/info/lfs/objects/batch", measured("lfs_batch", c.lfsBatch))
	mux.HandleFunc("GET /{owner}/{name}/info/lfs/objects/{oid}", measured("lfs_get", c.lfsGet))
	mux.HandleFunc("PUT /{owner}/{name}/info/lfs/objects/{oid}", measured("lfs_put", c.lfsPut))
	// No file locking: git-lfs then goes on without.
	noLocks := func(w http.ResponseWriter, _ *http.Request) {
		lfsMessage(w, http.StatusNotFound, "this server has no file locking")
	}
	mux.HandleFunc("/{owner}/{name}/info/lfs/locks", noLocks)
	mux.HandleFunc("/{owner}/{name}/info/lfs/locks/", noLocks)
}

func lfsMessage(w http.ResponseWriter, status int, text string) {
	w.Header().Set("Content-Type", lfsType)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(map[string]string{"message": text})
}

func (c *Copies) lfsRefuse(w http.ResponseWriter, r *http.Request, op string, caller *access.Caller, no *refusal) {
	c.log(r.Context(), op, caller, r, no)
	if no.status == http.StatusUnauthorized {
		w.Header().Set("WWW-Authenticate", `Basic realm="Talea"`)
		w.Header().Set("LFS-Authenticate", `Basic realm="Talea"`)
	}
	if no.after > 0 {
		w.Header().Set("Retry-After", strconv.Itoa(no.after))
	}
	lfsMessage(w, no.status, no.text)
}

// mayUpload is the right write, on a repository that takes writes.
func (c *Copies) mayUpload(ctx context.Context, caller *access.Caller, repo *store.Repo) *refusal {
	if caller.Anonymous {
		return &refusal{status: http.StatusUnauthorized, text: "login needed"}
	}
	_, err := c.Store.OpenRepo(ctx, caller, repo.Name, "write")
	switch {
	case errors.Is(err, access.ErrDenied), errors.Is(err, access.ErrNotFound):
		return &refusal{status: http.StatusForbidden, text: "denied: you may read " + repo.Name + ", but not write to it"}
	case err != nil:
		return busyRefusal(err)
	case repo.Mode == "archived":
		return &refusal{status: http.StatusForbidden, text: repo.Name + " is archived"}
	case repo.Mode == "following":
		return &refusal{status: http.StatusForbidden, text: repo.Name + " follows another repository and takes no writes"}
	}
	return nil
}

func (c *Copies) limited(ctx context.Context, caller *access.Caller, r *http.Request, name string, n int64) *refusal {
	budgets, err := c.budgets(ctx, caller, r, name)
	if err != nil {
		return busyRefusal(err)
	}
	if wait, ok := c.Limiter.Take(name, budgets, n); !ok {
		return &refusal{status: http.StatusTooManyRequests, text: "the limit " + name + " is reached",
			after: int(math.Ceil(wait.Seconds()))}
	}
	return nil
}

// transferring counts one transfer against calls_at_once.
func (c *Copies) transferring(ctx context.Context, caller *access.Caller, r *http.Request) (func(), *refusal) {
	budgets, err := c.budgets(ctx, caller, r, "calls_at_once")
	if err != nil {
		return nil, busyRefusal(err)
	}
	done, ok := c.Limiter.Hold("calls_at_once", budgets)
	if !ok {
		return nil, &refusal{status: http.StatusTooManyRequests, text: "too many transfers at once for this account", after: 1}
	}
	return done, nil
}

func (c *Copies) full() (bool, error) {
	free, err := diskShare(c.DataDir)
	return free < leastFreeDisk, err
}

type lfsObject struct {
	OID  string `json:"oid"`
	Size int64  `json:"size"`
}

type lfsAction struct {
	Href   string            `json:"href"`
	Header map[string]string `json:"header,omitempty"`
}

type lfsFault struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type lfsAnswer struct {
	lfsObject
	Authenticated bool                 `json:"authenticated,omitempty"`
	Actions       map[string]lfsAction `json:"actions,omitempty"`
	Error         *lfsFault            `json:"error,omitempty"`
}

// lfsBatch is POST objects/batch. The status is 200 even when each object has an
// error.
func (c *Copies) lfsBatch(w http.ResponseWriter, r *http.Request) {
	const op = "lfs_batch"
	ctx := r.Context()
	http.NewResponseController(w).SetReadDeadline(time.Now().Add(quiet))
	caller, repo, no := c.door(r)
	if no == nil {
		no = c.count(ctx, caller, r)
	}
	if no != nil {
		c.lfsRefuse(w, r, op, caller, no)
		return
	}
	refuse := func(status int, text string) {
		c.lfsRefuse(w, r, op, caller, &refusal{status: status, text: text})
	}
	var in struct {
		Operation string      `json:"operation"`
		Transfers []string    `json:"transfers"`
		Objects   []lfsObject `json:"objects"`
		HashAlgo  string      `json:"hash_algo"`
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBatchBody))
	var large *http.MaxBytesError
	switch {
	case errors.As(err, &large):
		refuse(http.StatusRequestEntityTooLarge, "the request is too large")
		return
	case err != nil || json.Unmarshal(body, &in) != nil || in.Operation != "download" && in.Operation != "upload":
		refuse(http.StatusUnprocessableEntity, "this is not a batch request")
		return
	case in.HashAlgo != "" && in.HashAlgo != "sha256":
		refuse(http.StatusConflict, "the hash algorithm is sha256")
		return
	case len(in.Transfers) > 0 && !slices.Contains(in.Transfers, "basic"):
		refuse(http.StatusUnprocessableEntity, "the transfer is basic")
		return
	case len(in.Objects) > maxBatch:
		refuse(http.StatusRequestEntityTooLarge, "a batch has at most 1000 objects")
		return
	}
	upload := in.Operation == "upload"
	if upload {
		if no := c.mayUpload(ctx, caller, repo); no != nil {
			c.lfsRefuse(w, r, op, caller, no)
			return
		}
	}
	// git-lfs would not send the credential it has again by itself, over SSH.
	var header map[string]string
	if a := r.Header.Get("Authorization"); a != "" {
		header = map[string]string{"Authorization": a}
	}
	answers := []lfsAnswer{}
	for _, o := range in.Objects {
		a, err := c.lfsOne(ctx, repo, o, upload)
		if err != nil {
			c.lfsRefuse(w, r, op, caller, busyRefusal(err))
			return
		}
		for name, action := range a.Actions {
			action.Href = c.PublicURL + "/" + repo.Name + ".git/info/lfs/objects/" + o.OID
			action.Header = header
			a.Actions[name] = action
		}
		answers = append(answers, a)
	}
	c.log(ctx, op, caller, r, nil)
	w.Header().Set("Content-Type", lfsType)
	json.NewEncoder(w).Encode(map[string]any{"transfer": "basic", "hash_algo": "sha256", "objects": answers})
}

// lfsOne answers for one object. An answer with an empty action needs its link.
func (c *Copies) lfsOne(ctx context.Context, repo *store.Repo, o lfsObject, upload bool) (lfsAnswer, error) {
	a := lfsAnswer{lfsObject: o}
	fault := func(code int, text string) (lfsAnswer, error) {
		a.Error = &lfsFault{code, text}
		return a, nil
	}
	var oid format.ID
	if oid.UnmarshalText([]byte(o.OID)) != nil || o.Size < 0 {
		return fault(http.StatusUnprocessableEntity, "the oid is 64 hex digits and the size is 0 or more")
	}
	removal, removed, err := c.Store.ObjectRemoved(ctx, repo.Access.ID, repo.Pool, oid)
	if err != nil {
		return a, err
	}
	gone := goneText(removal)
	if !upload {
		if removed {
			return fault(http.StatusGone, gone)
		}
		_, ok, err := c.Store.ObjectReadable(ctx, repo.Access.ID, oid)
		if err != nil || !ok {
			a.Error = &lfsFault{http.StatusNotFound, "the object is not in this repository"}
			return a, err
		}
		a.Authenticated, a.Actions = true, map[string]lfsAction{"download": {}}
		return a, nil
	}
	_, held, err := c.Store.ObjectHeld(ctx, repo.Access.ID, oid)
	switch {
	case err != nil:
		return a, err
	case removed:
		return fault(http.StatusGone, gone)
	case held:
		return a, nil // no actions: git-lfs skips it
	case o.Size > store.MaxObject:
		return fault(http.StatusRequestEntityTooLarge, "an object has at most 5 GiB")
	}
	if full, err := c.full(); err != nil || full {
		a.Error = &lfsFault{http.StatusInsufficientStorage, "the disk of the server is nearly full"}
		return a, err
	}
	a.Authenticated, a.Actions = true, map[string]lfsAction{"upload": {}}
	return a, nil
}

// moving moves the write deadline with each block, so that only a client that
// takes nothing is cut.
type moving struct{ http.ResponseWriter }

func (w moving) Write(p []byte) (int, error) {
	http.NewResponseController(w.ResponseWriter).SetWriteDeadline(time.Now().Add(quiet))
	return w.ResponseWriter.Write(p)
}

// lfsGet is GET objects/<oid>. The read rule runs before anything is compared.
func (c *Copies) lfsGet(w http.ResponseWriter, r *http.Request) {
	const op = "lfs_get"
	ctx := r.Context()
	caller, repo, no := c.door(r)
	if no == nil {
		no = c.count(ctx, caller, r)
	}
	if no != nil {
		c.lfsRefuse(w, r, op, caller, no)
		return
	}
	refuse := func(no *refusal) { c.lfsRefuse(w, r, op, caller, no) }
	notFound := &refusal{status: http.StatusNotFound, text: "the object is not in this repository"}
	var oid format.ID
	if oid.UnmarshalText([]byte(r.PathValue("oid"))) != nil {
		refuse(notFound)
		return
	}
	switch removal, removed, err := c.Store.ObjectRemoved(ctx, repo.Access.ID, repo.Pool, oid); {
	case err != nil:
		refuse(busyRefusal(err))
		return
	case removed:
		refuse(&refusal{status: http.StatusGone, text: goneText(removal)})
		return
	}
	switch _, ok, err := c.Store.ObjectReadable(ctx, repo.Access.ID, oid); {
	case err != nil:
		refuse(busyRefusal(err))
		return
	case !ok:
		refuse(notFound)
		return
	}
	done, no := c.transferring(ctx, caller, r)
	if no != nil {
		refuse(no)
		return
	}
	defer done()
	file, _, err := c.Store.OpenContent(ctx, repo.Access.ID, repo.Pool, oid)
	if err != nil {
		refuse(busyRefusal(err))
		return
	}
	defer file.Close()
	h := w.Header()
	h.Set("Content-Type", "application/octet-stream")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Cache-Control", "private, no-cache")
	h.Set("ETag", `"`+oid.String()+`"`)
	// Many small ranges would read the file as often: the caller gets all of it.
	if strings.Contains(r.Header.Get("Range"), ",") {
		r.Header.Del("Range")
	}
	c.log(ctx, op, caller, r, nil)
	serving, finished := c.Store.Serving(ctx, repo.Access.ID)
	defer finished()
	out, stop := store.Cuttable(serving, moving{w})
	defer stop()
	http.ServeContent(out, r, "", time.Time{}, file)
}

// sent keeps the error that the client's side gave.
type sent struct {
	r   io.Reader
	err error
}

func (s *sent) Read(p []byte) (int, error) {
	n, err := s.r.Read(p)
	if err != nil && err != io.EOF {
		s.err = err
	}
	return n, err
}

// lfsPut is PUT objects/<oid>. Every check comes before the body is read.
func (c *Copies) lfsPut(w http.ResponseWriter, r *http.Request) {
	const op = "lfs_put"
	ctx := r.Context()
	rc := http.NewResponseController(w)
	// Before it answers, net/http reads what is left of a request: not for ever.
	rc.SetReadDeadline(time.Now().Add(quiet))
	caller, repo, no := c.door(r)
	if no == nil {
		no = c.mayUpload(ctx, caller, repo)
	}
	refuse := func(no *refusal) { c.lfsRefuse(w, r, op, caller, no) }
	if no != nil {
		refuse(no)
		return
	}
	var oid format.ID
	size := r.ContentLength
	switch {
	case oid.UnmarshalText([]byte(r.PathValue("oid"))) != nil:
		refuse(&refusal{status: http.StatusUnprocessableEntity, text: "the oid is 64 hex digits"})
		return
	case len(r.TransferEncoding) > 0 || size < 0:
		refuse(&refusal{status: http.StatusLengthRequired, text: "Content-Length is required"})
		return
	case size > store.MaxObject:
		refuse(&refusal{status: http.StatusRequestEntityTooLarge, text: "an object has at most 5 GiB"})
		return
	}
	switch removal, removed, err := c.Store.ObjectRemoved(ctx, repo.Access.ID, repo.Pool, oid); {
	case err != nil:
		refuse(busyRefusal(err))
		return
	case removed:
		refuse(&refusal{status: http.StatusGone, text: goneText(removal)})
		return
	}
	switch full, err := c.full(); {
	case err != nil:
		refuse(busyRefusal(err))
		return
	case full:
		refuse(&refusal{status: http.StatusInsufficientStorage, text: "the disk of the server is nearly full"})
		return
	}
	done, no := c.transferring(ctx, caller, r)
	if no != nil {
		refuse(no)
		return
	}
	defer done()
	if no := c.limited(ctx, caller, r, "upload_bytes_per_day", max(size, leastObject)); no != nil {
		refuse(no)
		return
	}
	body := &sent{r: &patient{r: r.Body, rc: rc}}
	// git-lfs gives up on a silent server, also while the object goes to a
	// bucket. The work goes on, so that its next batch finds the object. A body
	// that ends early fails it all the same, and the bucket has its own limits.
	ctx = context.WithoutCancel(ctx)
	cleanup, err := c.Store.PutObject(ctx, repo.Access.ID, caller.Principal, oid, body, size)
	switch {
	case body.err != nil, errors.Is(err, format.ErrInvalid):
		text := "the body ended before Content-Length"
		if body.err == nil {
			text = "the bytes do not have this id"
		}
		refuse(&refusal{status: http.StatusUnprocessableEntity, text: text, cause: err})
		return
	case errors.Is(err, access.ErrDenied): // a removal that began during the upload
		refuse(&refusal{status: http.StatusGone, text: "removed by the operator"})
		return
	case err != nil:
		refuse(busyRefusal(err))
		return
	}
	rc.SetReadDeadline(time.Time{})
	c.log(ctx, op, caller, r, nil)
	w.WriteHeader(http.StatusOK)
	rc.Flush()
	cleanup()
}

// sshAuthenticate is git-lfs-authenticate: a token for one repository and one
// hour, with which git-lfs then asks the HTTPS routes.
func (c *Copies) sshAuthenticate(ctx context.Context, s *sshRun) int {
	const op = "git_lfs_authenticate"
	caller, repo, no := c.sshDoor(ctx, s)
	if no == nil {
		no = c.count(ctx, caller, s.r)
	}
	if no == nil && s.Upload {
		no = c.mayUpload(ctx, caller, repo)
	}
	var token access.NewToken
	if no == nil {
		err := c.DB.Retry(ctx, func() error {
			return c.DB.Tx(ctx, func(tx *sql.Tx) (err error) {
				token, err = access.KeyToken(ctx, tx, caller, repo.Name, s.Upload)
				return err
			})
		})
		switch {
		case errors.Is(err, access.ErrDenied), errors.Is(err, access.ErrNotFound):
			no = &refusal{status: http.StatusForbidden, text: err.Error()}
		case err != nil:
			no = busyRefusal(err)
		}
	}
	c.log(ctx, op, caller, s.r, no)
	if no != nil {
		fmt.Fprintln(s.Errors, no.text)
		return 1
	}
	json.NewEncoder(s).Encode(map[string]any{
		"href":       c.PublicURL + "/" + repo.Name + ".git/info/lfs",
		"header":     map[string]string{"Authorization": "Basic " + base64.StdEncoding.EncodeToString([]byte("git:"+token.Token))},
		"expires_in": int(time.Until(token.Expires).Round(time.Minute).Seconds()),
	})
	return 0
}

// LFSElsewhere tells whether this .lfsconfig file names an LFS server that is
// not this one, at publicURL (large-files.md, "The pointer rule").
func LFSElsewhere(ctx context.Context, config []byte, publicURL string) (bool, error) {
	there, err := lfsURL(ctx, config)
	if err != nil || there == "" {
		return false, err
	}
	own, err := url.Parse(publicURL)
	if err != nil {
		return false, err
	}
	// An address that cannot be read counts as another one.
	other, err := lfsAddress(there)
	return err != nil || !strings.EqualFold(other.Hostname(), own.Hostname()), nil
}

// lfsAddress is url.Parse that also reads the form "git@host:path" of SSH.
func lfsAddress(s string) (*url.URL, error) {
	if host, path, ok := strings.Cut(s, ":"); ok && !strings.HasPrefix(path, "//") && !strings.Contains(host, "/") {
		s = "ssh://" + host
	}
	return url.Parse(s)
}

// lfsURL is lfs.url of a .lfsconfig file, "" if it has none. git reads it, as
// git-lfs does.
func lfsURL(ctx context.Context, config []byte) (string, error) {
	f, err := os.CreateTemp("", "tal-lfsconfig-*")
	if err != nil {
		return "", unavailable(err)
	}
	defer os.Remove(f.Name())
	_, err = f.Write(config)
	if err = errors.Join(err, f.Close()); err != nil {
		return "", unavailable(err)
	}
	var out bytes.Buffer
	err = Run(ctx, Command{Plain: true, Args: []string{"config", "--file", f.Name(), "--get", "lfs.url"},
		Stdout: &out, MaxOutput: 1 << 20, Timeout: 10 * time.Second})
	var exit *exec.ExitError // no key, or no configuration that git can read
	if errors.As(err, &exit) && ctx.Err() == nil {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return string(bytes.TrimSpace(out.Bytes())), nil
}

// pushedFile is a file that a commit adds or changes, once for each content of
// each commit.
type pushedFile struct{ commit, blob, path string }

// changed lists them. The list is read as git writes it, and ends at a commit
// with more paths than one may change: a few trees can name a million.
func changed(ctx context.Context, stage, commits string) (files []pushedFile, err error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	out, in := io.Pipe()
	done := make(chan error, 1)
	go func() {
		// -m: a merge shows what differs from each parent.
		err := Run(ctx, Command{GitDir: stage, Args: []string{"diff-tree", "--stdin", "-r", "-m", "--root", "-z", "--no-renames", "--diff-filter=AMT"},
			Env: []string{"GIT_NO_REPLACE_OBJECTS=1"}, Stdin: strings.NewReader(commits), Stdout: in})
		in.CloseWithError(err)
		done <- err
	}()
	defer func() { // git stops before the stage is removed
		cancel()
		out.Close()
		<-done
	}()
	tokens := bufio.NewScanner(out)
	tokens.Buffer(nil, 1<<20)
	tokens.Split(func(data []byte, eof bool) (int, []byte, error) {
		if i := bytes.IndexByte(data, 0); i >= 0 {
			return i + 1, data[:i], nil
		}
		return 0, nil, nil
	})
	var commit string
	var listed int64
	var meta []string // of the path that comes next
	seen := map[[2]string]bool{}
	for tokens.Scan() {
		token := tokens.Text()
		listed += int64(len(token)) + 1
		switch {
		case meta != nil:
			if f := (pushedFile{commit, meta[3], token}); strings.HasPrefix(meta[1], "100") && !seen[[2]string{f.commit, f.blob}] {
				seen[[2]string{f.commit, f.blob}] = true
				files = append(files, f)
			}
			meta = nil
		case strings.HasPrefix(token, ":"):
			if meta = strings.Fields(token); len(meta) != 5 {
				meta = nil
			}
		case token != "":
			commit, listed = token, 0
		}
		if listed > maxDiff {
			return nil, refused("Commit %s changes more paths than one commit may.", commit[:min(len(commit), 7)])
		}
	}
	return files, tokens.Err()
}

// pushPointers is the pointer rule for a push: each pointer file that a new
// commit adds or changes needs its object here, or a .lfsconfig in the tree of
// that commit that names another server.
func (c *Copies) pushPointers(ctx context.Context, repo format.RowID, stage string, fresh []format.GitID) error {
	if len(fresh) == 0 {
		return nil
	}
	git := func(out *bytes.Buffer, in string, args ...string) error {
		return Run(ctx, Command{GitDir: stage, Args: args, Env: []string{"GIT_NO_REPLACE_OBJECTS=1"},
			Stdin: strings.NewReader(in), Stdout: out})
	}
	var ask strings.Builder
	for _, id := range fresh {
		ask.WriteString(id.String() + "\n")
	}
	files, err := changed(ctx, stage, ask.String())
	if err != nil || len(files) == 0 {
		return err
	}
	ask.Reset()
	for _, f := range files {
		ask.WriteString(f.blob + "\n")
	}
	var sizes bytes.Buffer
	if err := git(&sizes, ask.String(), "cat-file", "--batch-check"); err != nil {
		return err
	}
	read, err := openObjects(ctx, stage)
	if err != nil {
		return err
	}
	defer read.close()
	var wanted []store.NewPointer
	var in []string                         // the commit of each
	known := map[string]*store.NewPointer{} // by blob: each is read once
	for i, line := range strings.Split(strings.TrimSuffix(sizes.String(), "\n"), "\n") {
		answer := strings.Fields(line)
		if len(answer) != 3 || i >= len(files) {
			continue
		}
		if size, err := strconv.Atoi(answer[2]); err != nil || size >= 1024 {
			continue
		}
		w, seen := known[files[i].blob]
		if !seen {
			var blob format.GitID
			if err := blob.UnmarshalText([]byte(files[i].blob)); err != nil {
				return err
			}
			_, data, err := read.read(blob, "blob", 1024)
			if err != nil {
				return err
			}
			if p, is := format.ParsePointer(data); is {
				content, _ := format.HashContent(data)
				w = &store.NewPointer{Content: content, Pointer: p}
			}
			known[files[i].blob] = w
		}
		if w != nil {
			wanted = append(wanted, store.NewPointer{Path: []byte(files[i].path), Content: w.Content, Pointer: w.Pointer})
			in = append(in, files[i].commit)
		}
	}
	if len(wanted) == 0 {
		return nil
	}
	missing, err := c.Store.MissingPointers(ctx, repo, format.RowID{}, wanted)
	if err != nil {
		return err
	}
	elsewhere := map[string]bool{} // by commit
	for _, m := range missing {
		for i, w := range wanted {
			if w.Content != m.Content || !bytes.Equal(w.Path, m.Path) {
				continue
			}
			other, known := elsewhere[in[i]]
			if !known {
				var config bytes.Buffer
				// A tree without the file is the common case.
				if err := git(&config, "", "show", in[i]+":"+".lfsconfig"); err == nil && config.Len() <= 1<<20 {
					if other, err = LFSElsewhere(ctx, config.Bytes(), c.PublicURL); err != nil {
						return err
					}
				} else if ctx.Err() != nil {
					return ctx.Err()
				}
				elsewhere[in[i]] = other
			}
			if !other {
				no := refused("%s is a Git LFS pointer, but this repository does not have the object.", w.Path)
				no.More = []string{"Run: git lfs push --all <remote>"}
				return no
			}
		}
	}
	return nil
}

func goneText(removal format.RowID) string {
	return "removed by the operator (removal " + removal.String() + ")"
}
