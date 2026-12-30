package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/this-is-not-engineering/talea/internal/store"
)

// tal follow start and switch wait for the job and say how it ended. The real
// program trusts no forge of a test, so this server only answers.
func TestFollowCommandsSucceed(t *testing.T) {
	var asked []string
	var rows []store.Follow // what follow_get answers, one after the other
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		op := strings.TrimPrefix(r.URL.Path, "/v1/")
		body, _ := io.ReadAll(r.Body)
		if op != "follow_get" {
			asked = append(asked, op+" "+string(body))
			json.NewEncoder(w).Encode(store.FollowStarted{})
			return
		}
		json.NewEncoder(w).Encode(rows[0])
		if len(rows) > 1 {
			rows = rows[1:]
		}
	}))
	t.Cleanup(s.Close)
	t.Setenv("TAL_SERVER", s.URL)
	t.Setenv("TAL_TOKEN", "token-of-the-test")
	// No credential helper of this machine is asked.
	t.Setenv("GIT_CONFIG_GLOBAL", "/dev/null")
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_TERMINAL_PROMPT", "0")
	t.Setenv("GIT_ASKPASS", "")

	const url = "https://forge.example.com/team/app.git"
	row := func(direction, state, problem string) store.Follow {
		f := store.Follow{Direction: direction, URL: url, State: state}
		if problem != "" {
			f.Problem = json.RawMessage(problem)
		}
		return f
	}
	ran := int64(1)
	done := row("out", "running", "")
	done.LastOKAt = &ran
	rows = []store.Follow{row("out", "running", ""), done}
	if err := followCommand(context.Background(), "follow start", []string{"ana/app", "out", url}); err != nil {
		t.Error("follow start:", err)
	}
	rows = []store.Follow{row("out", "running", ""), row("out", "switching", ""), row("in", "running", "")}
	if err := followCommand(context.Background(), "follow switch", []string{"ana/app", "in"}); err != nil {
		t.Error("follow switch:", err)
	}
	rows = []store.Follow{row("out", "running", `{"switch":{"reason":"diverged","text":"they differ"}}`)}
	err := followCommand(context.Background(), "follow switch", []string{"ana/app", "in"})
	if err == nil || !strings.Contains(err.Error(), "diverged") {
		t.Error("a switch that gave up:", err)
	}
	want := []string{`follow_start {"repo":"ana/app","direction":"out","url":"` + url + `"}`,
		`follow_switch {"repo":"ana/app","direction":"in"}`, `follow_switch {"repo":"ana/app","direction":"in"}`}
	if !slices.Equal(asked, want) {
		t.Errorf("asked:\n%s", strings.Join(asked, "\n"))
	}
}
