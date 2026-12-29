package api

import (
	"net/http"
	"time"

	"github.com/this-is-not-engineering/talea/internal/db"
)

// count is the metrics of one request of /v1 or /mcp (events.md, "Metrics").
func (a *api) count(st *request, r *http.Request, lines []line, w *recorder, took time.Duration) {
	via := "http"
	if r.URL.Path == "/mcp" {
		via = "mcp"
	}
	db.RequestBytes.Add(float64(max(r.ContentLength, int64(len(st.body)), 0)), via, "in")
	db.RequestBytes.Add(float64(w.bytes), via, "out")
	for _, l := range lines {
		// An unknown name is the caller's text: it makes no series of its own.
		op := l.operation
		if o := a.ops[op]; o == nil && op != "upload" && op != "import_bundle" && op != "raw" && op != "archive" {
			op = ""
		}
		db.Requests.Add(1, op, via, l.result)
		// The answers of these are mostly the time that they waited.
		if op != "events" && op != "check_list" && op != "claim" {
			db.RequestSeconds.Observe(took.Seconds(), op, via)
		}
	}
}
