package main

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"
	"golang.org/x/sys/unix"

	talea "github.com/this-is-not-engineering/talea/client"
	"github.com/this-is-not-engineering/talea/internal/access"
)

// loginTime is how long a sign-in waits for the person.
const loginTime = 10 * time.Minute

// kept is the entry of one server in the system's keychain. It holds our token
// and nothing of the identity provider.
type kept struct {
	Token   string `json:"token"`
	ID      string `json:"id"`
	Account string `json:"account"`
	Issuer  string `json:"issuer"` // to sign in there again
}

// origin is scheme://host of a URL in lower case: the keychain and git know a
// server by it.
func origin(server string) string {
	u, err := url.Parse(server)
	if err != nil {
		return server
	}
	return u.Scheme + "://" + strings.ToLower(u.Host)
}

// keychain runs the program of the system for its keychain. The secret goes in
// by stdin: an argument is visible to every program on the machine.
func keychain(ctx context.Context, verb, server, secret string) (string, error) {
	server = origin(server)
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "linux":
		at := []string{"service", "talea", "host", server}
		switch verb {
		case "store":
			cmd = exec.CommandContext(ctx, "secret-tool", append([]string{"store", "--label=Talea " + server}, at...)...)
		case "lookup":
			cmd = exec.CommandContext(ctx, "secret-tool", append([]string{"lookup"}, at...)...)
		default:
			cmd = exec.CommandContext(ctx, "secret-tool", append([]string{"clear"}, at...)...)
		}
		cmd.Stdin = strings.NewReader(secret)
	case "darwin":
		// Neither server, a checked URL, nor the base64 secret needs quoting.
		switch verb {
		case "store":
			cmd = exec.CommandContext(ctx, "security", "-i")
			cmd.Stdin = strings.NewReader("add-generic-password -U -s talea -a " + server + " -w " + secret + "\n")
		case "lookup":
			cmd = exec.CommandContext(ctx, "security", "find-generic-password", "-s", "talea", "-a", server, "-w")
		default:
			cmd = exec.CommandContext(ctx, "security", "delete-generic-password", "-s", "talea", "-a", server)
		}
	default:
		return "", errors.New("tal keeps a sign-in in the keychain of macOS or in that of Linux (secret-tool): " +
			"set TAL_TOKEN to a token instead")
	}
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("the keychain (%s): %w", cmd.Args[0], err)
	}
	return strings.TrimSpace(string(out)), nil
}

// signedIn reads the entry of a server.
func signedIn(ctx context.Context, server string) (kept, error) {
	var k kept
	text, err := keychain(ctx, "lookup", server, "")
	if err != nil {
		return k, err
	}
	b, err := base64.StdEncoding.DecodeString(text)
	if err == nil {
		err = json.Unmarshal(b, &k)
	}
	if err != nil || k.Token == "" {
		return k, errors.New("no sign-in is kept for " + server)
	}
	return k, nil
}

func login(ctx context.Context, args []string) error {
	f := newCommand("login")
	device := f.Bool("device", false, "")
	issuer := f.String("issuer", "", "")
	if err := f.parse(args, 0, 1); err != nil {
		return err
	}
	server := f.arg(0)
	if server == "" {
		server = os.Getenv("TAL_SERVER")
	}
	c, err := clientFor(server, "")
	if err != nil {
		return err
	}
	k, err := c.signIn(ctx, *issuer, *issuer != "", *device)
	if err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "Signed in to %s as %s.\n", c.Server(), k.Account)
	if os.Getenv("TAL_SERVER") == "" {
		fmt.Fprintf(os.Stderr, "For the other commands: export TAL_SERVER=%s\n", c.Server())
	}
	return nil
}

// signIn takes an ID token from the identity provider of the server, changes it
// for our token, keeps that and makes git use it (access.md, "People"). named:
// the person chose issuer, so no other one takes its place.
func (c *client) signIn(ctx context.Context, issuer string, named, device bool) (kept, error) {
	var k kept
	ctx, cancel := context.WithTimeout(ctx, loginTime)
	defer cancel()
	// Before the person does anything: without a keychain nothing is kept.
	program := map[string]string{"linux": "secret-tool", "darwin": "security"}[runtime.GOOS]
	if _, err := exec.LookPath(program); err != nil {
		return k, errors.New("tal keeps a sign-in in the system's keychain, and there is none here (on Linux: install " +
			"secret-tool): set TAL_TOKEN to a token instead")
	}
	res, err := c.Do(ctx, "GET", "/v1/sign_in", nil, nil)
	if err != nil {
		return k, err
	}
	body, err := talea.Answer(res)
	if err != nil {
		return k, err
	}
	var offered struct{ Issuers []access.SignInIssuer }
	if err := json.Unmarshal(body, &offered); err != nil {
		return k, err
	}
	var chosen *access.SignInIssuer
	var urls []string
	for i, o := range offered.Issuers {
		urls = append(urls, o.URL)
		if o.URL == issuer || !named && len(offered.Issuers) == 1 {
			chosen = &offered.Issuers[i]
		}
	}
	switch {
	case len(urls) == 0:
		return k, errors.New("this server has no sign-in: ask the operator for a token")
	case chosen == nil:
		return k, fmt.Errorf("choose with --issuer: %s", strings.Join(urls, ", "))
	}
	if u, err := url.Parse(chosen.URL); err != nil || u.Scheme != "https" {
		return k, fmt.Errorf("the server names an identity provider without https: %q", chosen.URL)
	}
	provider, err := oidc.NewProvider(ctx, chosen.URL)
	if err != nil {
		return k, fmt.Errorf("the identity provider: %w", err)
	}
	// The page goes to the browser of the system: nothing but a web page.
	if e := provider.Endpoint(); !strings.HasPrefix(e.AuthURL, "https://") {
		return k, fmt.Errorf("the identity provider names a sign-in page without https: %q", e.AuthURL)
	}
	conf := &oauth2.Config{ClientID: chosen.ClientID, Endpoint: provider.Endpoint(), Scopes: []string{"openid", "profile", "email"}}
	conf.Endpoint.AuthStyle = oauth2.AuthStyleInParams // a public client has no secret
	var token *oauth2.Token
	if opener := browser(); opener != "" && !device {
		token, err = loopbackFlow(ctx, conf, opener)
	} else {
		token, err = deviceFlow(ctx, conf)
	}
	if err != nil {
		return k, fmt.Errorf("sign-in: %w", err)
	}
	idToken, _ := token.Extra("id_token").(string)
	if idToken == "" {
		return k, errors.New("sign-in: the identity provider gave no ID token")
	}
	var made struct{ Token, ID, Account string }
	if _, err := c.call(ctx, "token_exchange", access.ExchangeInput{Token: idToken, Label: "tal login"}, &made); err != nil {
		return k, err
	}
	if c.account != "" && made.Account != c.account {
		return k, fmt.Errorf("the sign-in at %s is of the account %s, not of %s as before, so nothing is kept: "+
			"run tal login if you want %s", chosen.URL, made.Account, c.account, made.Account)
	}
	k = kept{made.Token, made.ID, made.Account, chosen.URL}
	b, err := json.Marshal(k)
	if err != nil {
		return k, err
	}
	if _, err := keychain(ctx, "store", c.Server(), base64.StdEncoding.EncodeToString(b)); err != nil {
		return k, err
	}
	c.Token = k.Token
	if err := gitHelper(ctx, c.Server(), true); err != nil {
		fmt.Fprintln(os.Stderr, "tal: git does not know the sign-in:", err)
	}
	return k, nil
}

// browser is the program that opens a page here, or "".
func browser() string {
	name := "xdg-open"
	switch {
	case runtime.GOOS == "darwin":
		name = "open"
	case os.Getenv("DISPLAY") == "" && os.Getenv("WAYLAND_DISPLAY") == "":
		return ""
	}
	path, err := exec.LookPath(name)
	if err != nil {
		return ""
	}
	return path
}

// loopbackFlow is the code flow with PKCE, answered on a port of this machine.
func loopbackFlow(ctx context.Context, conf *oauth2.Config, opener string) (*oauth2.Token, error) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	conf.RedirectURL = "http://" + l.Addr().String() + "/callback"
	state, verifier := rand.Text(), oauth2.GenerateVerifier()
	type answer struct {
		code string
		err  error
	}
	answers := make(chan answer, 1)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /callback", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		// Any page can send a browser here: only who has the state is heard.
		if q.Get("state") != state {
			http.Error(w, "This is not the sign-in that tal started.", http.StatusBadRequest)
			return
		}
		a := answer{code: q.Get("code")}
		if a.code == "" {
			a.err = fmt.Errorf("the identity provider answered %q", q.Get("error"))
		}
		select {
		case answers <- a:
		default:
		}
		io.WriteString(w, "Return to the terminal: tal goes on there.\n")
	})
	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	go srv.Serve(l)
	defer func() {
		end, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		srv.Shutdown(end) // the page is sent
	}()
	page := conf.AuthCodeURL(state, oauth2.S256ChallengeOption(verifier))
	fmt.Fprintf(os.Stderr, "Sign in on the page that opens. If none opens:\n%s\n", page)
	open := exec.CommandContext(ctx, opener, page)
	if err := open.Start(); err != nil {
		return nil, err
	}
	go open.Wait()
	select {
	case a := <-answers:
		if a.err != nil {
			return nil, a.err
		}
		return conf.Exchange(ctx, a.code, oauth2.VerifierOption(verifier))
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// deviceFlow is for a machine without a browser: a short code to type elsewhere.
func deviceFlow(ctx context.Context, conf *oauth2.Config) (*oauth2.Token, error) {
	if conf.Endpoint.DeviceAuthURL == "" {
		return nil, errors.New("the identity provider has no device flow: sign in on a machine with a browser, " +
			"or ask the operator for a token")
	}
	auth, err := conf.DeviceAuth(ctx)
	if err != nil {
		return nil, err
	}
	fmt.Fprintf(os.Stderr, "Open %s and type the code %s\n", auth.VerificationURI, auth.UserCode)
	return conf.DeviceAccessToken(ctx, auth)
}

// gitHelper makes git ask tal for the password of one server, and no other
// helper: those would keep our token elsewhere. Without add it takes that back.
func gitHelper(ctx context.Context, server string, add bool) error {
	key := "credential." + origin(server) + ".helper"
	run := func(args ...string) error {
		out, err := exec.CommandContext(ctx, "git", append([]string{"config", "--global"}, args...)...).CombinedOutput()
		if err != nil {
			return fmt.Errorf("git config: %w: %s", err, out)
		}
		return nil
	}
	if !add {
		return run("--unset-all", key)
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	if err := run("--replace-all", key, ""); err != nil {
		return err
	}
	return run("--add", key, "!'"+strings.ReplaceAll(exe, "'", `'\''`)+"' credential")
}

// credential is git's credential helper. It answers only for a server that the
// person signed in to; store and erase change nothing.
func gitCredential(ctx context.Context, args []string) error {
	f := newCommand("credential")
	if err := f.parse(args, 1, 1); err != nil {
		return err
	}
	ask := map[string]string{}
	in := bufio.NewScanner(os.Stdin)
	for in.Scan() && in.Text() != "" {
		name, value, _ := strings.Cut(in.Text(), "=")
		ask[name] = value
	}
	if f.arg(0) != "get" || ask["protocol"] == "" || ask["host"] == "" {
		return in.Err()
	}
	k, err := signedIn(ctx, ask["protocol"]+"://"+ask["host"])
	if err != nil {
		return nil // git asks in its own way
	}
	_, err = fmt.Printf("username=%s\npassword=%s\n", k.Account, k.Token)
	return err
}

func logout(ctx context.Context, args []string) error {
	f := newCommand("logout")
	if err := f.parse(args, 0, 1); err != nil {
		return err
	}
	server := f.arg(0)
	if server == "" {
		server = os.Getenv("TAL_SERVER")
	}
	c, err := clientFor(server, "")
	if err != nil {
		return err
	}
	k, err := signedIn(ctx, c.Server())
	if err != nil {
		return fmt.Errorf("not signed in to %s: %w", c.Server(), err)
	}
	c.Token = k.Token
	var out struct{}
	_, err = c.call(ctx, "token_revoke", map[string]any{"token_id": k.ID, "only_this": true}, &out)
	var refused *talea.Error
	// A token that is already dead has nothing to revoke.
	if err != nil && !(errors.As(err, &refused) && refused.Message == access.ErrToken.Error()) {
		return fmt.Errorf("the server did not revoke the token, so it is kept: %w", err)
	}
	if _, err := keychain(ctx, "clear", c.Server(), ""); err != nil {
		return err
	}
	if err := gitHelper(ctx, c.Server(), false); err != nil {
		fmt.Fprintln(os.Stderr, "tal:", err)
	}
	fmt.Fprintf(os.Stderr, "Signed out of %s.\n", c.Server())
	return nil
}

// terminal tells whether a person can answer. /dev/null is a character device
// too, so only the question for a window size tells.
func terminal(f *os.File) bool {
	_, err := unix.IoctlGetWinsize(int(f.Fd()), unix.TIOCGWINSZ)
	return err == nil
}
