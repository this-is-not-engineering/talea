// Command clientgen writes operations.go of the package client from the table of
// operations (docs/design/quality.md). Run it with: go generate ./client
package main

import (
	"bytes"
	"cmp"
	"encoding"
	"encoding/json"
	"fmt"
	"go/format"
	"log"
	"maps"
	"os"
	"reflect"
	"slices"
	"strings"

	"github.com/this-is-not-engineering/talea/internal/api"
)

func main() {
	src, err := generate()
	if err == nil {
		err = os.WriteFile("operations.go", src, 0o644)
	}
	if err != nil {
		log.Fatal(err)
	}
}

// renames are the types whose name in the server says too little here, or is
// taken: Error is the error of a call, Change is a change of change_get.
var renames = map[string]string{
	"merge.Change": "FileChange", "merge.From": "CopyFrom", "read.Error": "FileError",
	"api.repoList": "RepoListOutput", "api.refList": "RefListOutput", "api.refLog": "RefLogOutput",
	"api.ruleList": "RuleListOutput", "api.whoAmI": "WhoamiOutput", "api.newToken": "NewToken",
	"api.tokenPage": "TokenListOutput", "api.stopped": "TokenRevokeOutput", "api.principalSet": "PrincipalSetOutput",
	"api.memberRow": "MemberSetOutput", "api.grantPage": "GrantListOutput", "api.changePage": "AccessChangeListOutput",
	"api.emails": "EmailSetOutput", "api.sshKeys": "SSHKeyListOutput", "api.sshKey": "SSHKey",
	"api.trustRow": "Trust", "api.trustPage": "TrustListOutput", "api.uploaded": "UploadOutput",
	"merge.CombineOutput": "ChangesetCombineOutput",
	// The call that goes on after a conflict.
	"merge.Combine": "ChangesetCombineInput", "merge.Hunk": "ConflictHunk",
}

// written are the types that write themselves in JSON: what stands for them.
var written = map[string]string{
	"format.ID": "string", "format.GitID": "string", "format.RowID": "string",
	"jsontext.Value": "json.RawMessage",
}

// retyped are the answers that the server holds as stored JSON.
var retyped = map[string]string{
	"TokenInfo.Scope": "[]ScopeItem", "SSHKey.Scope": "[]ScopeItem", "Trust.Scope": "[]ScopeItem",
	"Trust.Claims": "map[string]string",
}

// said are comments of fields that the server has none for.
var said = map[string]string{"RepoSetInput.ForkedFrom": "only null is valid: it ends the link of a fork"}

// added are fields that only this package has (client.go, check).
var added = map[string]string{
	"ChangesetCreateInput": "// Root asks for a changeset without a parent, with a nil ParentID.\nRoot bool `json:\"-\"`\n",
	"TokenCreateInput":     "// FullScope asks for a token without limits, with a nil Scope.\nFullScope bool `json:\"-\"`\n",
	"RefSetInput":          "// Delete asks to delete the ref, with a nil To.\nDelete bool `json:\"-\"`\n",
}

var initials = map[string]string{"id": "ID", "lfs": "LFS", "ssh": "SSH"}

// method is the Go name of an operation: ssh_key_add is SSHKeyAdd.
func method(op string) string {
	var b strings.Builder
	for _, word := range strings.Split(op, "_") {
		if s := initials[word]; s != "" {
			b.WriteString(s)
		} else {
			b.WriteString(strings.ToUpper(word[:1]) + word[1:])
		}
	}
	return b.String()
}

type generator struct {
	types map[string]string       // by name, the declaration
	from  map[string]reflect.Type // by name, the type of the server
}

// declare adds the struct t under name.
func (g *generator) declare(name string, t reflect.Type) {
	if old, ok := g.from[name]; ok {
		if old != t {
			panic(fmt.Sprintf("%s and %s are both %s: add a rename", old, t, name))
		}
		return
	}
	g.from[name] = t
	// It writes itself (merge.MergedFile); a dry run knows no changeset.
	if t.String() == "merge.MergedFile" {
		g.types[name] = "// MergedFile is a file of a new changeset whose content the server merged.\n" +
			"type MergedFile struct {\nChangesetID string `json:\"changeset_id,omitempty\"`\nPath string `json:\"path\"`\n}\n"
		return
	}
	var b strings.Builder
	fmt.Fprintf(&b, "type %s struct {\n", name)
	for i := range t.NumField() {
		f := t.Field(i)
		tag := f.Tag.Get("json")
		switch {
		case tag == "-":
		case f.Anonymous && tag == "":
			if exports(f.Type) {
				fmt.Fprintf(&b, "%s\n", g.expr(f.Type))
			}
		case f.IsExported():
			field := name + "." + f.Name
			if say := cmp.Or(said[field], f.Tag.Get("jsonschema")); say != "" {
				fmt.Fprintf(&b, "// %s\n", say)
			}
			typ := retyped[field]
			if typ == "" {
				typ = g.expr(f.Type)
			}
			// A field Repo that holds repo_id says so.
			goName := f.Name
			if id, _, _ := strings.Cut(tag, ","); strings.HasSuffix(id, "_id") && !strings.HasSuffix(goName, "ID") {
				goName += "ID"
			}
			fmt.Fprintf(&b, "%s %s `json:%q`\n", goName, typ, tag)
		}
	}
	b.WriteString(added[name] + "}\n")
	g.types[name] = b.String()
}

func exports(t reflect.Type) bool {
	for i := range t.NumField() {
		if t.Field(i).IsExported() {
			return true
		}
	}
	return false
}

// name is the name of a struct of the server in this package.
func name(t reflect.Type) string {
	if n := renames[t.String()]; n != "" {
		return n
	}
	return strings.ToUpper(t.Name()[:1]) + t.Name()[1:]
}

// writesItself tells whether encoding/json would ask t and not read its fields.
func writesItself(t reflect.Type) bool {
	return slices.ContainsFunc([]reflect.Type{reflect.TypeFor[json.Marshaler](), reflect.TypeFor[json.Unmarshaler](),
		reflect.TypeFor[encoding.TextMarshaler](), reflect.TypeFor[encoding.TextUnmarshaler]()},
		func(i reflect.Type) bool { return reflect.PointerTo(t).Implements(i) })
}

// expr is the Go text of t, with no type of another module than the standard
// library. It declares what it names.
func (g *generator) expr(t reflect.Type) string {
	if s := written[t.String()]; s != "" {
		return s
	}
	if t.Kind() != reflect.Pointer && t.String() != "merge.MergedFile" && writesItself(t) {
		panic(fmt.Sprintf("%s writes itself: say what stands for it", t))
	}
	switch t.Kind() {
	case reflect.Pointer:
		return "*" + g.expr(t.Elem())
	case reflect.Slice:
		return "[]" + g.expr(t.Elem())
	case reflect.Map:
		return "map[" + g.expr(t.Key()) + "]" + g.expr(t.Elem())
	case reflect.Interface:
		if t.NumMethod() == 0 {
			return "any"
		}
	case reflect.Struct:
		// A wrapper that only adds a Text for an agent is what it wraps.
		if t.NumField() == 1 && t.Field(0).Anonymous && t.Field(0).Tag == "" {
			return g.expr(t.Field(0).Type)
		}
		g.declare(name(t), t)
		return name(t)
	case reflect.Bool, reflect.Int, reflect.Int64, reflect.Uint64, reflect.String:
		return t.Kind().String()
	}
	panic(fmt.Sprintf("no Go text for %s", t))
}

func generate() ([]byte, error) {
	ops, upload, conflict, codes := api.Table()
	g := &generator{types: map[string]string{}, from: map[string]reflect.Type{}}
	g.declare(name(upload), upload)
	g.declare(name(conflict), conflict)
	var methods bytes.Buffer
	for _, o := range ops {
		m := method(o.Name)
		in := m + "Input"
		g.declare(in, o.In)
		out := in // limit_set and identity_set answer with their input
		switch {
		case o.Out == o.In:
		case o.Out.Name() == "": // struct{}
			out = m + "Output"
			g.declare(out, o.Out)
		default:
			out = g.expr(o.Out)
		}
		fmt.Fprintf(&methods, "\n// %s is the operation %s.", m, o.Name)
		if o.Text != "" {
			fmt.Fprintf(&methods, " %s", o.Text)
		}
		fmt.Fprintf(&methods, "\nfunc (c *Client) %s(ctx context.Context, in %s) (%s, error) {\n", m, in, out)
		// writing.md: the client library always sends time.
		if o.Name == "changeset_create" {
			methods.WriteString("in.setTime()\n")
		}
		fmt.Fprintf(&methods, "var out %s\n_, err := c.Call(ctx, %q, in, &out)\nreturn out, err\n}\n", out, o.Name)
	}
	var b bytes.Buffer
	b.WriteString("// Code generated by tools/clientgen. DO NOT EDIT.\n\npackage client\n\n" +
		"import (\n\"context\"\n\"encoding/json\"\n)\n\n// The codes of an Error.\nconst (\n")
	for _, code := range codes {
		fmt.Fprintf(&b, "Code%s = %q\n", method(code), code)
	}
	b.WriteString(")\n")
	b.Write(methods.Bytes())
	for _, n := range slices.Sorted(maps.Keys(g.types)) {
		b.WriteString("\n" + g.types[n])
	}
	return format.Source(b.Bytes())
}
