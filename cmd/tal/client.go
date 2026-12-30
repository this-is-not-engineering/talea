package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
	"time"

	talea "github.com/this-is-not-engineering/talea/client"
)

// client talks to the server in TAL_SERVER, and to no other host, with the token
// in TAL_TOKEN or else the one that `tal login` keeps.
type client struct {
	*talea.Client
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
	k, err := signedIn(context.Background(), c.Server())
	if err != nil {
		return nil, errors.New(noToken)
	}
	c.Token = k.Token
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
	c, err := talea.New(server, token)
	switch {
	case errors.Is(err, talea.ErrPlainHTTP):
		return nil, errors.New("TAL_SERVER is an https URL; http is for this machine only")
	case err != nil:
		return nil, errors.New("TAL_SERVER is an http or https URL")
	}
	return &client{Client: c}, nil
}

// call is POST /v1/<op>. It returns the answer as it came, and decoded in out.
// A token from a sign-in has credentials for 10 minutes: an operation that needs
// them later signs in again and runs once more.
func (c *client) call(ctx context.Context, op string, in, out any) ([]byte, error) {
	body, err := c.Call(ctx, op, in, out)
	var refused *talea.Error
	if signIn := c.signInAgain; signIn != nil && errors.As(err, &refused) && refused.Code == talea.CodeDenied &&
		strings.Contains(refused.Message, "credentials") {
		c.signInAgain = nil
		fmt.Fprintf(os.Stderr, "tal: %s. Sign in again.\n", refused.Message)
		if err := signIn(ctx); err != nil {
			return nil, err
		}
		return c.Call(ctx, op, in, out)
	}
	return body, err
}

// again runs a call up to three more times when the connection breaks or the
// answer is unavailable (writing.md).
func again(ctx context.Context, call func() error) error {
	for try := 0; ; try++ {
		err := call()
		pause := time.Second
		var e *talea.Error
		var network net.Error
		switch {
		case errors.As(err, &e) && e.Code == talea.CodeUnavailable:
			pause = max(pause, e.RetryAfter)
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
