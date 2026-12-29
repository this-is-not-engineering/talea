package main

import (
	"context"
	"encoding/base64"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// A host is the same however it is written: git asks with the name of its remote.
func TestOrigin(t *testing.T) {
	if got := origin("HTTPS://Tal.Example:8443/path"); got != "https://tal.example:8443" {
		t.Error(got)
	}
}

// Only a terminal has a person who can sign in again, at the same issuer as
// before. /dev/null is none.
func TestSignInAgainAtTerminal(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("a fake secret-tool and /dev/ptmx")
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"issuers":[{"url":"https://127.0.0.1:1/one","client_id":"tal"},{"url":"https://127.0.0.1:1/two","client_id":"tal"}]}`)
	}))
	defer server.Close()
	bin := t.TempDir()
	entry := base64.StdEncoding.EncodeToString([]byte(`{"token":"x","id":"i","account":"ana","issuer":"https://127.0.0.1:1/two"}`))
	must(t, os.WriteFile(filepath.Join(bin, "secret-tool"), []byte("#!/bin/sh\necho "+entry+"\n"), 0o700))
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("TAL_SERVER", server.URL)
	t.Setenv("TAL_TOKEN", "")
	null, err := os.Open(os.DevNull)
	must(t, err)
	defer null.Close()
	pty, err := os.OpenFile("/dev/ptmx", os.O_RDWR, 0)
	must(t, err)
	defer pty.Close()
	stdin, stderr := os.Stdin, os.Stderr
	defer func() { os.Stdin, os.Stderr = stdin, stderr }()

	os.Stdin, os.Stderr = null, null
	c, err := newClient()
	must(t, err)
	if c.signInAgain != nil {
		t.Error("/dev/null counts as a terminal")
	}
	os.Stdin, os.Stderr = pty, pty
	c, err = newClient()
	must(t, err)
	if c.signInAgain == nil {
		t.Fatal("a terminal does not count")
	}
	err = c.signInAgain(context.Background())
	if err == nil || !strings.Contains(err.Error(), "/two/.well-known/") {
		t.Error("not at the issuer of the sign-in:", err)
	}
}

// An operator who replaces the only issuer breaks no sign-in in a command, which
// has no --issuer. A person who names an issuer gets that one or none.
func TestSignInAfterTheIssuerChanged(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"issuers":[{"url":"https://127.0.0.1:1/new","client_id":"tal"}]}`)
	}))
	defer server.Close()
	bin := t.TempDir()
	for _, program := range []string{"secret-tool", "security"} {
		must(t, os.WriteFile(filepath.Join(bin, program), []byte("#!/bin/sh\n"), 0o700))
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	c, err := clientFor(server.URL, "")
	must(t, err)
	_, err = c.signIn(context.Background(), "https://127.0.0.1:1/old", false, false)
	if err == nil || !strings.Contains(err.Error(), "/new/.well-known/") {
		t.Error("the only issuer is not taken:", err)
	}
	_, err = c.signIn(context.Background(), "https://127.0.0.1:1/old", true, false)
	if err == nil || !strings.Contains(err.Error(), "choose with --issuer") {
		t.Error("another issuer than the named one:", err)
	}
}
