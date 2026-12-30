package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"

	"github.com/this-is-not-engineering/talea/internal/access"
)

type trustRow struct {
	Service string          `json:"service"`
	Issuer  string          `json:"issuer"`
	Claims  json.RawMessage `json:"claims"`
	Scope   json.RawMessage `json:"scope"`
}

// trustSet is tal trust add and tal trust remove.
func trustSet(ctx context.Context, name string, args []string) error {
	f := newCommand(name)
	in := access.TrustSetInput{Claims: map[string]string{}, Remove: name == "trust remove"}
	var scope access.ScopeItem
	list := func(name string, to *[]string) {
		f.Func(name, "", func(v string) error { *to = append(*to, v); return nil })
	}
	if !in.Remove {
		list("in", &scope.In)
		list("right", &scope.Rights)
		list("ref", &scope.Refs)
		list("path", &scope.Paths)
		list("check", &scope.Checks)
	}
	f.StringVar(&in.Issuer, "issuer", "", "")
	f.Func("claim", "", func(v string) error {
		claim, value, ok := strings.Cut(v, "=")
		if !ok || claim == "" || value == "" {
			return fmt.Errorf("a claim is name=value, not %q", v)
		}
		in.Claims[claim] = value
		return nil
	})
	if err := f.parse(args, 1, 1); err != nil {
		return err
	}
	switch {
	case in.Issuer == "" || len(in.Claims) == 0:
		return fmt.Errorf("%w: %s wants --issuer and --claim", errUsage, name)
	case !in.Remove && (len(scope.In) == 0 || len(scope.Rights) == 0):
		return fmt.Errorf("%w: %s wants --in and --right", errUsage, name)
	}
	in.Service = f.arg(0)
	if !in.Remove {
		in.Scope = []access.ScopeItem{scope}
	}
	var out trustRow
	return send(ctx, "trust_set", in, &out)
}

func trustList(ctx context.Context, args []string) error {
	f := newCommand("trust list")
	asJSON := f.Bool("json", false, "")
	if err := f.parse(args, 1, 1); err != nil {
		return err
	}
	c, err := newClient()
	if err != nil {
		return err
	}
	var out struct{ Trusts []trustRow }
	body, err := c.call(ctx, "trust_list", access.TrustListInput{Service: f.arg(0)}, &out)
	if err != nil {
		return err
	}
	if *asJSON {
		_, err = os.Stdout.Write(body)
		return err
	}
	for _, t := range out.Trusts {
		fmt.Printf("%s  %s  %s\n", t.Issuer, t.Claims, t.Scope)
	}
	return nil
}

// identitySet is tal identity set: which outside identity signs in as a person.
func identitySet(ctx context.Context, args []string) error {
	f := newCommand("identity set")
	var in access.IdentitySetInput
	f.StringVar(&in.Issuer, "issuer", "", "")
	f.StringVar(&in.Subject, "subject", "", "")
	f.BoolVar(&in.Remove, "remove", false, "")
	if err := f.parse(args, 1, 1); err != nil {
		return err
	}
	if in.Issuer == "" || in.Subject == "" {
		return fmt.Errorf("%w: identity set wants --issuer and --subject", errUsage)
	}
	in.Principal = f.arg(0)
	var out access.IdentitySetInput
	return send(ctx, "identity_set", in, &out)
}
