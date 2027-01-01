package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"

	talea "github.com/this-is-not-engineering/talea/client"
)

// tal mcp is MCP over stdio: each message of in goes to /mcp of the server, and
// its answer to out. The server keeps no session, so this side keeps only the
// protocol version (access.md, "Where each credential is accepted").
func mcpProxy(ctx context.Context, args []string, in io.Reader, out io.Writer) error {
	if err := newCommand("mcp").parse(args, 0, 0); err != nil {
		return err
	}
	c, err := envClient()
	if err != nil {
		return err
	}
	// shortcut: one message at a time; a client that calls tools side by side
	// waits for each.
	lines := bufio.NewReader(in)
	version := ""
	for {
		line, readErr := lines.ReadBytes('\n')
		if len(bytes.TrimSpace(line)) > 0 {
			answer, err := c.forward(ctx, line, &version)
			if err != nil {
				return err
			}
			if answer != nil {
				if _, err := out.Write(append(answer, '\n')); err != nil {
					return err
				}
			}
		}
		if errors.Is(readErr, io.EOF) {
			return nil
		}
		if readErr != nil {
			return readErr
		}
	}
}

// forward sends one message and gives the line to answer with, or nil.
func (c *client) forward(ctx context.Context, message []byte, version *string) ([]byte, error) {
	var sent struct {
		ID     json.RawMessage `json:"id"`
		Method string          `json:"method"`
	}
	json.Unmarshal(message, &sent) // what is no message, the server refuses
	body, err := func() ([]byte, error) {
		res, err := c.Do(ctx, "POST", "/mcp", bytes.NewReader(message), func(r *http.Request) {
			r.Header.Set("Content-Type", "application/json")
			r.Header.Set("Accept", "application/json, text/event-stream")
			if *version != "" {
				r.Header.Set("MCP-Protocol-Version", *version)
			}
		})
		if err != nil {
			return nil, err
		}
		if res.StatusCode == http.StatusAccepted {
			res.Body.Close()
			return nil, nil
		}
		return talea.Answer(res)
	}()
	if err != nil {
		// The client waits for an answer to each request.
		fmt.Fprintln(os.Stderr, "tal mcp:", err)
		if sent.ID == nil || sent.Method == "" {
			return nil, nil
		}
		return json.Marshal(map[string]any{"jsonrpc": "2.0", "id": sent.ID,
			"error": map[string]any{"code": -32000, "message": err.Error()}})
	}
	if len(body) == 0 {
		return nil, nil
	}
	if sent.Method == "initialize" {
		var res struct {
			Result struct {
				ProtocolVersion string `json:"protocolVersion"`
			} `json:"result"`
		}
		if json.Unmarshal(body, &res) == nil {
			*version = res.Result.ProtocolVersion
		}
	}
	var line bytes.Buffer
	if err := json.Compact(&line, body); err != nil {
		return nil, fmt.Errorf("the server answered no JSON: %w", err)
	}
	return line.Bytes(), nil
}
