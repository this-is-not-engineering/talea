package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// A file with a byte that is no UTF-8 is refused: a decoder would send U+FFFD.
func TestJSONFilesAreUTF8(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		t.Error("sent", r.URL.Path)
	}))
	defer server.Close()
	t.Setenv("TAL_SERVER", server.URL)
	t.Setenv("TAL_TOKEN", "made-up")
	input := writeFile(t, `[{"path":"a.txt","text":"caf`+"\xe9"+`"}]`)
	err := changesetCreate(context.Background(), []string{"ana/app", "--parent", "none", "-m", "m", "--input", input})
	if err == nil || !strings.Contains(err.Error(), "UTF-8") {
		t.Error(err)
	}
	if got, err := literalsFrom(writeFile(t, `[{"find":"caf`+"\xe9"+`"}]`)); err == nil || !strings.Contains(err.Error(), "UTF-8") {
		t.Error(got, err)
	}
}
