package server

// Read copies (servers.md, "Read copies"): the jobs that get and drop those of
// this server, and the follow between two servers, on the port of git traffic.
// gitcopy does the work.

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sync"
	"time"

	"github.com/this-is-not-engineering/talea/internal/format"
	"github.com/this-is-not-engineering/talea/internal/gitcopy"
	"github.com/this-is-not-engineering/talea/internal/store"
)

// readEvery is the time between two rounds of the read copies; a test sets it
// shorter.
var readEvery = 10 * time.Second

// readCopies gets and drops the read copies of this server until stop ends.
func (s *instance) readCopies(stop context.Context, wait *sync.WaitGroup) {
	// Apart: a copy that takes long to make does not hold back a removal.
	wait.Go(func() { s.every(stop, readEvery, "drop read copies", s.copies.SweepReadCopies) })
	wait.Go(func() {
		s.every(stop, readEvery, "get read copies", func(ctx context.Context) error {
			if !s.leased() {
				return nil
			}
			// With little free disk, or while it stops, it takes no further copy.
			share, _, err := freeShare(s.cfg.DataDir)
			if err != nil {
				return err
			}
			return s.copies.GetReadCopies(ctx, !s.draining.Load() && share >= HomeShare)
		})
	})
}

// readCopyFor gives a server with a read copy for the fetch r, if this server
// has no copy of the repository. A session of protocol 0 is for the home.
func (s *instance) readCopyFor(ctx context.Context, r gitcopy.GitRun) (store.Home, bool) {
	if s.peers == nil || r.Service != "upload-pack" || !r.Stateless {
		return store.Home{}, false
	}
	at, ok, err := s.store.ReadCopyServer(ctx, r.Repo, s.id)
	if err != nil {
		s.log.Warn("look for a read copy", "repo_id", r.Repo.String(), "cause", err.Error())
	}
	return at, ok && err == nil
}

// asReadCopy runs what another server passed on to the read copy here. What the
// copy does not answer goes on to the home, and to no further copy.
type asReadCopy struct {
	s     *instance
	local gitcopy.GitRunner
}

func (a asReadCopy) Run(ctx context.Context, r gitcopy.GitRun) (int, []byte, error) {
	if exit, stderr, err := a.s.copies.ReadRun(ctx, &r); !errors.Is(err, gitcopy.ErrToHome) {
		return exit, stderr, err
	}
	return gitForward{a.s, a.local}.atHome(ctx, r)
}

// followHome sends what a read copy here has to the home of repo and gives the
// answer.
func (s *instance) followHome(ctx context.Context, repo format.RowID, have []byte) (io.ReadCloser, error) {
	home, err := s.store.HomeOf(ctx, repo)
	if err != nil {
		return nil, err
	}
	if !home.Live || home.Server == s.id {
		return nil, errors.New("no other server is the home")
	}
	to, err := gitAddr(home.Addr)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://"+to+"/git/"+repo.String()+"/follow", bytes.NewReader(have))
	if err != nil {
		return nil, err
	}
	res, err := s.peers.web(to, home.Cert).RoundTrip(req)
	if err != nil {
		return nil, err
	}
	if res.StatusCode != http.StatusOK {
		res.Body.Close()
		return nil, fmt.Errorf("the home answered %s", res.Status)
	}
	return res.Body, nil
}

// follow answers a read copy. Only a server gets here: the port asks for the
// certificate of one.
func (g gitHome) follow(w http.ResponseWriter, r *http.Request) {
	var repo format.RowID
	if repo.UnmarshalText([]byte(r.PathValue("repo"))) != nil {
		http.NotFound(w, r)
		return
	}
	http.NewResponseController(w).SetReadDeadline(time.Now().Add(time.Minute))
	have, err := io.ReadAll(http.MaxBytesReader(w, r.Body, int64(gitcopy.MaxFollowHave)))
	out := &sent{w: w}
	if err == nil {
		err = g.s.copies.AnswerFollow(r.Context(), repo, have, out)
	}
	switch {
	case err == nil:
		return
	case errors.Is(err, store.ErrNotHome) && !out.any:
		http.Error(w, "this server is not the home", http.StatusMisdirectedRequest)
		return
	}
	g.log.Warn("follow of a server", "repo_id", repo.String(), "cause", err.Error())
	if out.any {
		panic(http.ErrAbortHandler) // the reader must not take half an answer for all
	}
	http.Error(w, "the server is busy; try again in a moment", http.StatusServiceUnavailable)
}

// sent notes that the answer has begun.
type sent struct {
	w   io.Writer
	any bool
}

func (s *sent) Write(p []byte) (int, error) {
	s.any = true
	return s.w.Write(p)
}
