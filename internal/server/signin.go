package server

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"

	"github.com/this-is-not-engineering/talea/internal/access"
	"github.com/this-is-not-engineering/talea/internal/db"
)

// signInRoutes adds what a client asks before it has a token (access.md,
// "Sign-in"): where persons sign in, and for MCP clients, who issues the access
// tokens of /mcp.
func signInRoutes(mux *http.ServeMux, d *db.DB, limiter *access.Limiter, issuers *access.Issuers, publicURL string,
	log *slog.Logger) {
	fixed := func(path, name string, v any) {
		data, err := json.Marshal(v)
		if err != nil {
			panic(err) // texts and lists
		}
		mux.HandleFunc("GET "+path, public(d, limiter, log, name, "application/json",
			func(context.Context) (string, error) { return string(data) + "\n", nil }))
	}
	fixed("/v1/sign_in", "sign_in", struct {
		Issuers []access.SignInIssuer `json:"issuers"`
	}{issuers.SignIn()})
	if servers := issuers.MCPServers(); len(servers) > 0 {
		fixed(access.ResourceMetadataPath, "resource_metadata", struct {
			Resource string   `json:"resource"`
			Servers  []string `json:"authorization_servers"`
			Scopes   []string `json:"scopes_supported"`
			Bearer   []string `json:"bearer_methods_supported"`
		}{publicURL + "/mcp", servers, []string{"read"}, []string{"header"}})
	}
}
