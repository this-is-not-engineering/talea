package server

import (
	"context"
	"log/slog"
	"time"

	"github.com/this-is-not-engineering/talea/internal/store"
)

// loseChecks fails, every 10 seconds, the checks whose second runner is gone
// (checks.md, "Lost jobs"). The function that it returns waits for its end.
func loseChecks(stop context.Context, s *store.Store, may func() bool, log *slog.Logger) (wait func()) {
	done := make(chan struct{})
	go func() {
		defer close(done)
		tick := time.NewTicker(10 * time.Second)
		defer tick.Stop()
		for {
			select {
			case <-stop.Done():
				return
			case <-tick.C:
			}
			if !may() {
				continue
			}
			if err := s.LoseChecks(stop); err != nil && stop.Err() == nil {
				log.Error("lost checks", "error", err)
			}
		}
	}()
	return func() { <-done }
}
