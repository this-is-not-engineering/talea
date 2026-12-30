// Package client calls a Talea server over /v1, for programs such as forge
// products, bots and runners.
//
//	c, err := client.New("https://tal.example.com", token)
//
// Each operation of the server is one method of Client. It takes a context and
// the input, and gives the output. The methods and their types are generated
// from the server's table of operations (go generate). Uploads, imports of a
// bundle and downloads of files are the methods Upload, ImportBundle, Raw and
// Archive.
//
// The protocol is v1beta: it promises nothing yet, and so neither does this
// package. It needs only the standard library.
//
// # Errors
//
// A refusal of the server is an *Error with a code, such as CodeNotFound, and
// details of that code:
//
//	var refused *client.Error
//	if errors.As(err, &refused) && refused.Code == client.CodeConflict { … }
//
// No method repeats a call by itself. An Error with Retry says that the same
// call can succeed later.
//
// # Lists
//
// A long answer comes in pages. An answer with a Cursor has more: send the same
// input again with that Cursor.
//
// # Events
//
// Events gives the events of up to 100 repositories after a position. With WaitS
// it waits for the next one, so a loop over it is a stream. Keep the position of
// the last event that was handled: Repos[].After of an answer is the next one.
//
// # Values
//
// An id is opaque text: compare it only for equality. A time in an answer is in
// microseconds since 1970, UTC. A path that is not clean UTF-8 begins with "/"
// and has its bytes as %XX.
package client

//go:generate go run ../tools/clientgen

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
	"strings"
	"time"
)

// Client talks to one server, and to no other host, with one token. It may be
// used by many goroutines while its fields do not change.
type Client struct {
	// Token is sent as Authorization: Bearer. Empty: none, which reads what is
	// public.
	Token string
	// Transport of the requests; nil: http.DefaultTransport.
	Transport http.RoundTripper

	server string
}

// ErrPlainHTTP is New with an http URL of another machine: a token never goes
// over the network in clear.
var ErrPlainHTTP = errors.New("the server is an https URL; http is for this machine only")

// New gives a client of the server at an https URL, or at an http URL of this
// machine.
func New(server, token string) (*Client, error) {
	u, err := url.Parse(server)
	if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || (u.Scheme != "http" && u.Scheme != "https") {
		return nil, errors.New("the server is an http or https URL")
	}
	if ip := net.ParseIP(u.Hostname()); u.Scheme == "http" && u.Hostname() != "localhost" && (ip == nil || !ip.IsLoopback()) {
		return nil, ErrPlainHTTP
	}
	return &Client{Token: token, server: strings.TrimRight(server, "/")}, nil
}

// Server is the URL of the server, without a slash at its end.
func (c *Client) Server() string { return c.server }

// Do sends a request for path, which begins with "/", to the server. It is for a
// route that has no method here. It adds the token and follows no redirect. set,
// if not nil, changes the request before it goes. The caller closes the body of
// the answer; Answer does that and reads the error.
func (c *Client) Do(ctx context.Context, method, path string, body io.Reader, set func(*http.Request)) (*http.Response, error) {
	// Without the slash the path would extend the host.
	if !strings.HasPrefix(path, "/") {
		return nil, fmt.Errorf("a path of the server begins with /, not %q", path)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.server+path, body)
	if err != nil {
		return nil, err
	}
	if c.Token != "" {
		req.Header.Set("Authorization", "Bearer "+c.Token)
	}
	if set != nil {
		set(req)
	}
	hc := http.Client{Transport: c.Transport,
		// A redirect could take the token to another host.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	return hc.Do(req)
}

// Error is the error object of the server.
type Error struct {
	Code    string
	Message string
	// Retry: the same call can succeed later without a change.
	Retry      bool
	RetryAfter time.Duration // 0: the server names no time
	// Details of the code and the operation, a JSON object; nil: none.
	Details json.RawMessage
	Status  int // of HTTP
}

func (e *Error) Error() string {
	s := e.Code + ": " + e.Message
	if len(e.Details) > 0 {
		s += "\n" + string(e.Details)
	}
	return s
}

// Answer reads and closes an answer. It gives the body of an answer of 200, else
// the *Error that it holds.
func Answer(res *http.Response) ([]byte, error) {
	defer res.Body.Close()
	body, err := io.ReadAll(res.Body)
	if err != nil {
		return nil, err
	}
	if res.StatusCode == http.StatusOK {
		return body, nil
	}
	var e struct {
		Error *struct {
			Code, Message string
			Retry         bool
			RetryAfterMS  int64 `json:"retry_after_ms"`
			Details       json.RawMessage
		}
	}
	if json.Unmarshal(body, &e) != nil || e.Error == nil {
		return nil, fmt.Errorf("the server answered %s", res.Status)
	}
	w := e.Error
	return nil, &Error{Code: w.Code, Message: w.Message, Retry: w.Retry,
		RetryAfter: time.Duration(w.RetryAfterMS) * time.Millisecond, Details: w.Details, Status: res.StatusCode}
}

// Call is POST /v1/<op>. It sends in as JSON, decodes the answer into out, if
// out is not nil, and returns the answer as it came. The method of an operation
// is the typed form of it.
func (c *Client) Call(ctx context.Context, op string, in, out any) ([]byte, error) {
	data, err := json.Marshal(in)
	if err != nil {
		return nil, err
	}
	res, err := c.Do(ctx, http.MethodPost, "/v1/"+op, bytes.NewReader(data), func(r *http.Request) {
		r.Header.Set("Content-Type", "application/json")
	})
	if err != nil {
		return nil, err
	}
	body, err := Answer(res)
	if err != nil || out == nil {
		return body, err
	}
	return body, json.Unmarshal(body, out)
}

// setTime gives a changeset the time of this side, so that the same call gives
// the same changeset (writing.md, "Repeat a call"). A caller that repeats a call
// sets Time itself.
func (in *ChangesetCreateInput) setTime() {
	if in.Time == nil {
		now := time.Now().Unix()
		in.Time = &now
	}
}
