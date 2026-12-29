package gitcopy

// The LFS client of an import and a follow (large-files.md, "Import"). The
// source chooses the links, so every connection goes through Outgoing.Dial and
// the credential goes to the host of the import URL only.

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/this-is-not-engineering/talea/internal/access"
	"github.com/this-is-not-engineering/talea/internal/format"
	"github.com/this-is-not-engineering/talea/internal/store"
)

const (
	lfsAsk       = 100 // objects in one batch
	lfsAtOnce    = 8   // downloads
	lfsRedirects = 3
	lfsAnswerMax = 4 << 20
)

// rejected is the key of Importer.bad; the value is the time.
type rejected struct {
	repo format.RowID
	oid  format.ID
}

// lfsSource is the LFS server of one import, follow or mirror.
type lfsSource struct {
	x     *importRun
	batch string // the address of the batch API
	host  string // of the import URL: only it gets the credential
	pool  format.RowID
	http  http.Client
}

// objects fetches what the pointers of this repository name and it was not
// given. An object that the source does not give is listed in the report and
// does not stop the run.
func (x *importRun) objects(ctx context.Context, take []sourceRef) error {
	if x.bundle { // tal import sends them itself
		return nil
	}
	source, err := x.lfsSource(ctx, take)
	if err != nil || source == nil {
		return err
	}
	defer source.http.CloseIdleConnections()
	var after []byte
	for {
		list, err := x.Store.MissingObjects(ctx, x.j.Repo, after, lfsAsk, true)
		if err != nil || len(list) == 0 {
			return err
		}
		after = list[len(list)-1].OID[:]
		if err := source.fetch(ctx, list); err != nil {
			return err
		}
	}
}

// lfsSource is nil if a .lfsconfig of the default branch names another host:
// the objects stay there.
func (x *importRun) lfsSource(ctx context.Context, take []sourceRef) (*lfsSource, error) {
	u, err := url.Parse(x.url)
	if err != nil {
		return nil, failure("unreachable", "the address of the source cannot be read")
	}
	head := ""
	for _, r := range take {
		if head == "" || r.name == x.report.Source.DefaultBranch {
			head = r.id.String()
		}
	}
	if head != "" {
		var config bytes.Buffer
		dir := x.dir
		if x.loaded {
			dir = x.staging // the copy has the commit only with the lock
		}
		err := Run(ctx, Command{GitDir: dir, Args: []string{"cat-file", "blob", head + ":.lfsconfig"},
			Stdout: &config, MaxOutput: maxAttributeFiles})
		if err == nil {
			there, err := lfsURL(ctx, config.Bytes())
			if err != nil {
				return nil, err
			}
			if other, err := lfsAddress(there); there != "" && (err != nil || !strings.EqualFold(other.Host, u.Host)) {
				return nil, nil
			}
		} else if ctx.Err() != nil {
			return nil, ctx.Err()
		}
	}
	base := strings.TrimSuffix(x.url, "/")
	if !strings.HasSuffix(base, ".git") {
		base += ".git"
	}
	var roots *x509.CertPool // those of the machine
	if importCA != "" {
		pem, err := os.ReadFile(importCA)
		if err != nil {
			return nil, unavailable(err)
		}
		roots = x509.NewCertPool()
		roots.AppendCertsFromPEM(pem)
	}
	repo, err := x.Store.RepoByID(ctx, x.j.Repo)
	if err != nil {
		return nil, err
	}
	s := &lfsSource{x: x, batch: base + "/info/lfs/objects/batch", host: u.Host, pool: repo.Pool}
	s.http = http.Client{
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, address string) (net.Conn, error) {
				host, port, err := net.SplitHostPort(address)
				if err != nil {
					return nil, err
				}
				return x.out.Dial(ctx, host, port)
			},
			TLSClientConfig:       &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12},
			ResponseHeaderTimeout: quiet,
			ForceAttemptHTTP2:     true,
		},
		CheckRedirect: func(next *http.Request, via []*http.Request) error {
			// 301, 302 and 303 would turn an upload into a GET, whose 200 says nothing.
			if next.Method != via[0].Method {
				return http.ErrUseLastResponse
			}
			if len(via) > lfsRedirects || next.URL.Scheme != "https" {
				return errors.New("a redirect that is not followed")
			}
			// Go keeps the credential for a subdomain, and every other field:
			// what was for one host goes to no other.
			if next.URL.Host != via[0].URL.Host {
				next.Header = http.Header{}
			}
			return nil
		},
	}
	return s, nil
}

func (s *lfsSource) credential(h http.Header, host string) {
	if s.x.cred != nil && host == s.host && h.Get("Authorization") == "" {
		h.Set("Authorization", "Basic "+s.x.basic())
	}
}

// ask is the batch API. status is 0 when no answer came.
func (s *lfsSource) ask(ctx context.Context, operation string, list []store.MissingObject) (objects []lfsAnswer, status int, err error) {
	ask := struct {
		Operation string      `json:"operation"`
		Transfers []string    `json:"transfers"`
		Objects   []lfsObject `json:"objects"`
		HashAlgo  string      `json:"hash_algo"`
	}{operation, []string{"basic"}, nil, "sha256"}
	for _, o := range list {
		ask.Objects = append(ask.Objects, lfsObject{o.OID.String(), o.Size})
	}
	body, err := json.Marshal(ask)
	if err != nil {
		return nil, 0, err
	}
	var answer struct{ Objects []lfsAnswer }
	batch, cancel := context.WithTimeout(ctx, quiet)
	defer cancel()
	r, err := http.NewRequestWithContext(batch, "POST", s.batch, bytes.NewReader(body))
	if err != nil {
		return nil, 0, err
	}
	r.Header.Set("Accept", lfsType)
	r.Header.Set("Content-Type", lfsType)
	s.credential(r.Header, r.URL.Host)
	res, err := s.http.Do(r)
	if err != nil {
		// A download is listed as missing; an upload says why.
		if operation == "upload" && errors.Is(err, ErrAddress) {
			return nil, 0, noAnswer(err)
		}
		return nil, 0, ctx.Err()
	}
	defer res.Body.Close()
	if res.StatusCode == http.StatusOK && json.NewDecoder(io.LimitReader(res.Body, lfsAnswerMax)).Decode(&answer) != nil {
		return nil, 0, nil
	}
	return answer.Objects, res.StatusCode, nil
}

// fetch asks for one batch and downloads it. An error is a fault of this
// server or a limit; what the source does not give goes into the report.
func (s *lfsSource) fetch(ctx context.Context, list []store.MissingObject) error {
	answer, _, err := s.ask(ctx, "download", list)
	if err != nil {
		return err
	}
	links := map[string]lfsAction{}
	for _, o := range answer {
		if a, ok := o.Actions["download"]; ok {
			links[o.OID] = a
		}
	}

	var wg sync.WaitGroup
	var mu sync.Mutex
	var failed error
	slot := make(chan struct{}, lfsAtOnce)
	for _, o := range list {
		slot <- struct{}{}
		wg.Add(1)
		go func() {
			defer func() { <-slot; wg.Done() }()
			link, ok := links[o.OID.String()]
			var err error
			if ok && o.Size <= store.MaxObject {
				ok, err = s.download(ctx, o, link)
			} else {
				ok = false
			}
			mu.Lock()
			defer mu.Unlock()
			switch {
			case err != nil:
				failed = errors.Join(failed, err)
			case ok:
				s.x.report.LFS.Fetched++
			case len(s.x.report.LFS.Missing) < maxListed:
				s.x.report.LFS.Missing = append(s.x.report.LFS.Missing, o.OID.String())
			}
		}()
	}
	wg.Wait()
	return errors.Join(failed, ctx.Err())
}

// download gets one object and keeps it. false: the source did not give it.
func (s *lfsSource) download(ctx context.Context, o store.MissingObject, link lfsAction) (bool, error) {
	x := s.x
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	// Before the body, which is counted: a follow asks again every minute.
	if _, removed, err := x.Store.ObjectRemoved(ctx, x.j.Repo, s.pool, o.OID); err != nil || removed {
		return false, err
	}
	// A repeated import tries all of them; a follow waits after a bad body.
	key := rejected{x.j.Repo, o.OID}
	if at, ok := x.bad.Load(key); ok && x.follow != nil && time.Since(at.(time.Time)) < longestWait {
		return false, nil
	}
	r, err := http.NewRequestWithContext(ctx, "GET", link.Href, nil)
	if err != nil || r.URL.Scheme != "https" {
		return false, nil
	}
	for name, value := range link.Header {
		r.Header.Set(name, value)
	}
	s.credential(r.Header, r.URL.Host)
	// A source that stops sending is cut.
	quietly := time.AfterFunc(quiet, cancel)
	defer quietly.Stop()
	res, err := s.http.Do(r)
	if err != nil {
		return false, nil
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK || res.ContentLength >= 0 && res.ContentLength != o.Size {
		return false, nil
	}
	if _, ok := x.Limiter.Take("upload_bytes_per_day", x.budgets, max(o.Size, leastObject)); !ok {
		return false, failure("limit", "upload_bytes_per_day is reached: run the import again later")
	}
	if full, err := x.full(); err != nil || full {
		if err == nil {
			err = failure("disk", "the disk of the server is nearly full")
		}
		return false, err
	}
	body := &sent{r: &alive{res.Body, quietly}}
	cleanup, err := x.Store.PutObject(ctx, x.j.Repo, x.row.Principal, o.OID, body, o.Size)
	switch {
	case body.err != nil || errors.Is(err, format.ErrInvalid):
		x.bad.Store(key, time.Now())
		return false, nil
	case errors.Is(err, access.ErrDenied): // a removal that began meanwhile
		return false, nil
	case err != nil:
		return false, fmt.Errorf("lfs: %w", err)
	}
	cleanup()
	return true, nil
}

// alive moves the time limit with each block.
type alive struct {
	r     io.Reader
	timer *time.Timer
}

func (a *alive) Read(b []byte) (int, error) {
	a.timer.Reset(quiet)
	return a.r.Read(b)
}
