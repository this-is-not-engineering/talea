package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/this-is-not-engineering/talea/internal/store"
)

// The runner against a server that breaks in the ways of checks.md, "The
// runner". No container: what isolates is the command of the operator.
func TestRunner(t *testing.T) {
	killAfter = 200 * time.Millisecond
	t.Cleanup(func() { killAfter = 10 * time.Second })
	// one runs the runner for one job; the next claim is refused, which ends it.
	one := func(t *testing.T, serve func(w http.ResponseWriter, stop func()), busy int, command ...string) (store.CheckSetInput, error) {
		t.Helper()
		ctx, stop := context.WithCancel(context.Background())
		t.Cleanup(stop)
		var report store.CheckSetInput
		claims, reports := 0, 0
		refuse := func(w http.ResponseWriter, status int, code string) {
			w.WriteHeader(status)
			io.WriteString(w, `{"error":{"code":"`+code+`","message":"no"}}`)
		}
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/v1/claim":
				var in store.ClaimInput
				if json.NewDecoder(r.Body).Decode(&in); in.Name != "test" || in.Minutes != 2 || in.WaitS != 25 {
					t.Errorf("claim: %+v", in)
				}
				if claims++; claims > 1 {
					refuse(w, 401, "denied")
					return
				}
				io.WriteString(w, `{"job":{"repo":"ana/app","name":"test","changeset_id":"`+strings.Repeat("ab", 32)+
					`","git_id":"`+strings.Repeat("cd", 20)+`","attempt":2,"requested_at":7,"tree":"/tree"}}`)
			case "/tree":
				serve(w, stop)
			case "/v1/check_set":
				if reports++; reports <= busy {
					refuse(w, 503, "unavailable")
					return
				}
				json.NewDecoder(r.Body).Decode(&report)
				io.WriteString(w, `{"name":"test","state":"`+report.State+`"}`)
			}
		}))
		t.Cleanup(s.Close)
		t.Setenv("TAL_SERVER", s.URL)
		t.Setenv("TAL_TOKEN", "token-of-the-test")
		t.Setenv("TAL_OTHER", "not for the command")
		err := runner(ctx, append([]string{"test", "1"}, command...))
		return report, err
	}
	files := func(w http.ResponseWriter, _ func()) { io.WriteString(w, "the files\n") }
	denied := func(t *testing.T, err error) {
		t.Helper()
		if err == nil || !strings.HasPrefix(err.Error(), "denied") {
			t.Errorf("the runner ended with %v", err)
		}
	}

	t.Run("pass", func(t *testing.T) {
		got, err := one(t, files, 1, "sh", "-c", "cat; env")
		denied(t, err)
		if got.State != "pass" || got.ChangesetID != strings.Repeat("ab", 32) || got.Repo != "ana/app" || got.Attempt != 2 || got.RequestedAt != 7 {
			t.Fatalf("report: %+v", got)
		}
		for _, want := range []string{"the files\n", "TAL_REPO=ana/app\n", "TAL_CHANGESET=" + got.ChangesetID, "TAL_GIT_ID=" + strings.Repeat("cd", 20)} {
			if !strings.Contains(got.Output, want) {
				t.Errorf("no %q in the log", want)
			}
		}
		if strings.Contains(got.Output, "token-of-the-test") || strings.Contains(got.Output, "TAL_OTHER") || strings.Contains(got.Output, "TAL_SERVER") {
			t.Error("the command saw a variable of the runner")
		}
	})
	t.Run("fail", func(t *testing.T) {
		// The input is left unread, and the log is long.
		got, err := one(t, files, 0, "sh", "-c", "i=0; while [ $i -lt 3000 ]; do echo line of the log $i; i=$((i+1)); done; exit 3")
		denied(t, err)
		if got.State != "fail" || !strings.HasSuffix(got.Output, "line of the log 2999\n[runner] exit status 3\n") || len(got.Output) > logKept+100 {
			t.Errorf("report: %s, %d bytes, ends %q", got.State, len(got.Output), got.Output[max(0, len(got.Output)-80):])
		}
	})
	t.Run("broken files", func(t *testing.T) {
		got, err := one(t, func(w http.ResponseWriter, _ func()) {
			io.WriteString(w, "half of the files")
			w.(http.Flusher).Flush()
			panic(http.ErrAbortHandler)
		}, 0, "sh", "-c", "echo ran")
		denied(t, err)
		if got.State != "fail" || !strings.HasPrefix(got.Output, "[runner] the files did not all arrive") || strings.Contains(got.Output, "ran\n") {
			t.Errorf("report: %+v", got)
		}
	})
	t.Run("cannot start", func(t *testing.T) {
		got, err := one(t, files, 0, "/does-not-exist.invalid")
		denied(t, err)
		if got.State != "fail" || !strings.HasPrefix(got.Output, "[runner] ") {
			t.Errorf("report: %+v", got)
		}
	})
	t.Run("stop", func(t *testing.T) {
		// A signal during the job: it is finished and reported, and no other one
		// is claimed.
		got, err := one(t, func(w http.ResponseWriter, stop func()) { stop(); files(w, nil) }, 0, "cat")
		if err != nil || got.State != "pass" || got.Output != "the files\n" {
			t.Errorf("report: %+v, %v", got, err)
		}
	})
}

// At the limit the process group gets TERM, and KILL after a while.
func TestRunnerLimit(t *testing.T) {
	killAfter = 200 * time.Millisecond
	t.Cleanup(func() { killAfter = 10 * time.Second })
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	t.Cleanup(s.Close)
	c := &client{base: s.URL, token: "x", http: s.Client()}
	for name, script := range map[string]string{
		"term": `trap 'echo term; exit 0' TERM; sleep 60 & wait`,
		"kill": `trap '' TERM; echo term; sleep 60`,
	} {
		t.Run(name, func(t *testing.T) {
			start := time.Now()
			log, err := c.test(context.Background(), &store.CheckJob{Tree: "/tree"}, start.Add(500*time.Millisecond), []string{"sh", "-c", script})
			if err == nil || !strings.Contains(err.Error(), "time limit") || string(log) != "term\n" {
				t.Errorf("got %q, %v", log, err)
			}
			if d := time.Since(start); d > 10*time.Second {
				t.Errorf("took %s", d)
			}
		})
	}
}
