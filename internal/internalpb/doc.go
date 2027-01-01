// Package internalpb is generated from talea/internal/v1/internal.proto, the
// calls between tal's own processes. Run "go generate" here after a change of
// that file; its copy in docs/design is changed with it.
package internalpb

//go:generate sh -c "cd ../.. && go run github.com/bufbuild/buf/cmd/buf@v1.76.0 generate && sha256sum talea/internal/v1/internal.proto | cut -c1-64 > internal/internalpb/proto.sha256"
