package server

import (
	"log/slog"
	"net/http"
	"net/netip"
	"strings"

	"github.com/this-is-not-engineering/talea/internal/access"
	"github.com/this-is-not-engineering/talea/internal/db"
	"github.com/this-is-not-engineering/talea/internal/store"
)

// withFollowHook takes POST /hooks/follow/<token> away from next. It cannot be
// a pattern of the same ServeMux: it would conflict with the git paths of a
// repository follow of an owner hooks, which stay with next.
func withFollowHook(next http.Handler, hook http.HandlerFunc) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		token, ok := strings.CutPrefix(r.URL.Path, "/hooks/follow/")
		if r.Method != http.MethodPost || !ok || strings.Contains(token, "/") || token == "git-upload-pack" || token == "git-receive-pack" {
			next.ServeHTTP(w, r)
			return
		}
		r.SetPathValue("token", token)
		hook(w, r)
	})
}

// followHook is the incoming hook of a follow (events.md): it reads no body,
// trusts nothing and answers 202 in every case. An address has a rate limit.
func followHook(d *db.DB, s *store.Store, limiter *access.Limiter, log *slog.Logger) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		defer w.WriteHeader(http.StatusAccepted)
		var addr netip.Addr
		if ap, err := netip.ParseAddrPort(r.RemoteAddr); err == nil {
			addr = ap.Addr()
		}
		tx, err := d.Read.BeginTx(r.Context(), nil)
		if err != nil {
			log.Error("hook", "path", "/hooks/follow/{token}", "cause", err.Error())
			return
		}
		budgets, err := access.Budgets(r.Context(), tx, nil, "calls_per_minute", addr)
		tx.Rollback()
		if err == nil {
			if _, ok := limiter.Take("calls_per_minute", budgets, 1); !ok {
				return
			}
			err = s.FollowHook(r.Context(), r.PathValue("token"))
		}
		if err != nil {
			log.Error("hook", "path", "/hooks/follow/{token}", "cause", err.Error())
		}
	}
}
