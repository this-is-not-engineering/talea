package api

import (
	"strings"
	"testing"

	"github.com/this-is-not-engineering/talea/internal/db"
)

// The bytes routes are operations too: their requests have their name in the
// metrics, and no name of a repository does (events.md, "Metrics").
func TestMetricsOfByteRoutes(t *testing.T) {
	each(t, func(t *testing.T, e *env) {
		e.newRepo("ana/secret-project", "private")
		e.send("PUT", "/v1/repos/ana/secret-project/import", e.ana, strings.NewReader("x"))
		var out strings.Builder
		db.WriteMetrics(&out)
		if !strings.Contains(out.String(), `tal_request_seconds_count{op="import_bundle",via="http"}`) {
			t.Error("the bundle upload has no series of its own")
		}
		if strings.Contains(out.String(), "secret-project") {
			t.Error("the metrics name a private repository")
		}
	})
}
