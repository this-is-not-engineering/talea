package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

// client talks to the server in TAL_SERVER, and to no other host, with the token
// in TAL_TOKEN or else the one that `tal login` keeps.
type client struct {
	base, token string
	http        *http.Client
	// signInAgain gets a new token for a person at a terminal; nil: none.
	signInAgain func(context.Context) error
	// account, if set, is the only one that a sign-in may give: nobody asked
	// for another.
	account string
}

const noToken = "set TAL_SERVER to the URL of the server and TAL_TOKEN to a token, or run tal login"

func newClient() (*client, error) {
	server, token := os.Getenv("TAL_SERVER"), os.Getenv("TAL_TOKEN")
	c, err := clientFor(server, token)
	if err != nil || token != "" {
		return c, err
	}
	k, err := signedIn(context.Background(), c.base)
	if err != nil {
		return nil, errors.New(noToken)
	}
	c.token = k.Token
	if terminal(os.Stdin) && terminal(os.Stderr) {
		c.account = k.Account
		c.signInAgain = func(ctx context.Context) error {
			_, err := c.signIn(ctx, k.Issuer, false, false)
			return err
		}
	}
	return c, nil
}

// envClient takes the token of the environment only: tal mcp serves a program,
// which must not get what a person signed in with.
func envClient() (*client, error) {
	server, token := os.Getenv("TAL_SERVER"), os.Getenv("TAL_TOKEN")
	if token == "" {
		return nil, errors.New("set TAL_SERVER to the URL of the server and TAL_TOKEN to a token")
	}
	return clientFor(server, token)
}

func clientFor(server, token string) (*client, error) {
	if server == "" {
		return nil, errors.New(noToken)
	}
	u, err := url.Parse(server)
	if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || (u.Scheme != "http" && u.Scheme != "https") {
		return nil, errors.New("TAL_SERVER is an http or https URL")
	}
	// A token never goes over the network in clear.
	if ip := net.ParseIP(u.Hostname()); u.Scheme == "http" && u.Hostname() != "localhost" && (ip == nil || !ip.IsLoopback()) {
		return nil, errors.New("TAL_SERVER is an https URL; http is for this machine only")
	}
	return &client{base: strings.TrimRight(server, "/"), token: token, http: &http.Client{
		// A redirect could take the token to another host.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}, nil
}

// repoPath is /v1/repos/<owner>/<name> of a repository owner/name.
func repoPath(repo string) (string, error) {
	owner, name, ok := strings.Cut(repo, "/")
	if !ok || owner == "" || name == "" || owner == ".." || name == ".." || strings.Contains(name, "/") {
		return "", fmt.Errorf("a repository is owner/name, not %q", repo)
	}
	return "/v1/repos/" + url.PathEscape(owner) + "/" + url.PathEscape(name), nil
}

// request sends one request with the token.
func (c *client) request(ctx context.Context, method, path string, body io.Reader, set func(*http.Request)) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, body)
	if err != nil {
		return nil, err
	}
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	if set != nil {
		set(req)
	}
	return c.http.Do(req)
}

// apiError is the error object of the server.
type apiError struct {
	Code         string          `json:"code"`
	Message      string          `json:"message"`
	RetryAfterMS int64           `json:"retry_after_ms"`
	Details      json.RawMessage `json:"details"`
}

func (e *apiError) Error() string {
	s := e.Code + ": " + e.Message
	if len(e.Details) > 0 {
		s += "\n" + string(e.Details)
	}
	return s
}

// answered gives the body of an answer of 200, else the error that it holds.
func answered(res *http.Response) ([]byte, error) {
	defer res.Body.Close()
	body, err := io.ReadAll(res.Body)
	if err != nil {
		return nil, err
	}
	if res.StatusCode == http.StatusOK {
		return body, nil
	}
	var e struct{ Error *apiError }
	if json.Unmarshal(body, &e) != nil || e.Error == nil {
		return nil, fmt.Errorf("the server answered %s", res.Status)
	}
	return nil, e.Error
}

// call is POST /v1/<op>. It returns the answer as it came, and decoded in out.
// A token from a sign-in has credentials for 10 minutes: an operation that needs
// them later signs in again and runs once more.
func (c *client) call(ctx context.Context, op string, in, out any) ([]byte, error) {
	body, err := c.once(ctx, op, in, out)
	var refused *apiError
	if signIn := c.signInAgain; signIn != nil && errors.As(err, &refused) && refused.Code == "denied" &&
		strings.Contains(refused.Message, "credentials") {
		c.signInAgain = nil
		fmt.Fprintf(os.Stderr, "tal: %s. Sign in again.\n", refused.Message)
		if err := signIn(ctx); err != nil {
			return nil, err
		}
		return c.once(ctx, op, in, out)
	}
	return body, err
}

func (c *client) once(ctx context.Context, op string, in, out any) ([]byte, error) {
	data, err := json.Marshal(in)
	if err != nil {
		return nil, err
	}
	res, err := c.request(ctx, "POST", "/v1/"+op, bytes.NewReader(data), func(r *http.Request) {
		r.Header.Set("Content-Type", "application/json")
	})
	if err != nil {
		return nil, err
	}
	body, err := answered(res)
	if err != nil {
		return nil, err
	}
	return body, json.Unmarshal(body, out)
}

// again runs a call up to three more times when the connection breaks or the
// answer is unavailable (writing.md).
func again(ctx context.Context, call func() error) error {
	for try := 0; ; try++ {
		err := call()
		pause := time.Second
		var e *apiError
		var network net.Error
		switch {
		case errors.As(err, &e) && e.Code == "unavailable":
			pause = max(pause, time.Duration(e.RetryAfterMS)*time.Millisecond)
		case errors.As(err, &network), errors.Is(err, io.ErrUnexpectedEOF), errors.Is(err, io.EOF):
		default:
			return err
		}
		if try == 3 {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(pause):
		}
	}
}
