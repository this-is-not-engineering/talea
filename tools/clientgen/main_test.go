package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"

	"github.com/this-is-not-engineering/talea/client"
	"github.com/this-is-not-engineering/talea/internal/api"
	"github.com/this-is-not-engineering/talea/internal/format"
	"github.com/this-is-not-engineering/talea/internal/merge"
)

func TestUpToDate(t *testing.T) {
	want, err := generate()
	if err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile("../../client/operations.go")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Error("client/operations.go is not what the table of operations gives: run go generate ./client")
	}
}

// Numbers that the golden files hide stand there without quotes.
var hidden = regexp.MustCompile(`([:\[,]\s*)<(micros|seconds|ms)>`)

// The golden files of the server are its real requests and answers. Each one
// decodes into the types of the package client, with no field left over.
func TestGoldenAnswersFit(t *testing.T) {
	files, err := filepath.Glob("../../internal/api/testdata/v1/*.txt")
	if err != nil {
		t.Fatal(err)
	}
	strict := func(data []byte, into reflect.Type) error {
		d := json.NewDecoder(bytes.NewReader(hidden.ReplaceAll(data, []byte("${1}0"))))
		d.DisallowUnknownFields()
		return d.Decode(reflect.New(into).Interface())
	}
	answered := map[reflect.Type]bool{} // the types of an answer that was checked
	for _, file := range files {
		data, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		first, rest, _ := strings.Cut(string(data), "\n")
		op, post := strings.CutPrefix(first, "POST /v1/")
		if !post {
			continue
		}
		request, answer, _ := strings.Cut(rest, "\n\n")
		if !strings.HasPrefix(answer, "200\n") {
			continue // a refusal: its input need not fit
		}
		m, ok := reflect.TypeFor[*client.Client]().MethodByName(method(op))
		if !ok {
			t.Errorf("%s: no method %s", file, method(op))
			continue
		}
		answered[m.Type.Out(0)] = true
		if err := strict([]byte(request), m.Type.In(2)); err != nil {
			t.Errorf("%s, the request: %v", file, err)
		}
		if err := strict([]byte(answer[strings.Index(answer, "{"):]), m.Type.Out(0)); err != nil {
			t.Errorf("%s, the answer: %v", file, err)
		}
	}
	ops, _, _, _ := api.Table()
	for _, o := range ops {
		if m, ok := reflect.TypeFor[*client.Client]().MethodByName(method(o.Name)); !ok || !answered[m.Type.Out(0)] {
			t.Error("no golden answer checks the types of", o.Name)
		}
	}
}

// MergedFile writes itself, so the generator has its fields by hand.
func TestMergedFileFits(t *testing.T) {
	data, err := json.Marshal(merge.MergedFile{Changeset: format.ID{1}, Path: []byte("a.txt")})
	if err != nil {
		t.Fatal(err)
	}
	var got client.MergedFile
	d := json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	if err := d.Decode(&got); err != nil || got.Path != "a.txt" || got.ChangesetID != (format.ID{1}).String() {
		t.Error(got, err)
	}
}

// A nil Scope of SSHKeyAddInput is a key with no limit of its own, so it says so.
func TestKeyScopeIsSaid(t *testing.T) {
	src, err := generate()
	if err != nil {
		t.Fatal(err)
	}
	if !regexp.MustCompile(`// narrows the key; without it .*\n\s*Scope `).Match(src) {
		t.Error("SSHKeyAddInput.Scope does not say what nil gives")
	}
}

// A nil Scope of TokenExchangeInput and a nil Expires of GrantSetInput give what
// has no limit, so the fields say so.
func TestNoLimitIsSaid(t *testing.T) {
	src, err := generate()
	if err != nil {
		t.Fatal(err)
	}
	for field, said := range map[string]string{
		"Scope":   `// narrows the token of a person; without it .*`,
		"Expires": `// .*; without it the grant has no end`,
	} {
		if !regexp.MustCompile(said + `\n\s*` + field + ` `).Match(src) {
			t.Error(field, "does not say what nil gives")
		}
	}
}
