package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"strconv"
	"syscall"
	"time"
)

func atoi(s string) int { n, _ := strconv.Atoi(s); return max(n, 1) }

func call(ctx context.Context, method, url string, body io.Reader) (*http.Response, error) {
	r, err := http.NewRequestWithContext(ctx, method, os.Getenv("TAL_URL")+url, body)
	if err != nil {
		return nil, err
	}
	r.Header.Set("Authorization", "Bearer "+os.Getenv("TAL_TOKEN"))
	resp, err := http.DefaultClient.Do(r)
	if err == nil && resp.StatusCode != 200 {
		resp.Body.Close()
		err = fmt.Errorf("%s: %s", url, resp.Status)
	}
	return resp, err
}

type tail struct{ b []byte } // keeps the last 20 KiB

func (t *tail) Write(p []byte) (int, error) {
	t.b = append(t.b, p...)
	if n := len(t.b); n > 40<<10 {
		t.b = append([]byte(nil), t.b[n-20<<10:]...)
	}
	return len(p), nil
}

// runner runs args for each claimed check: the tree as a tar on stdin, exit 0 is a pass.
func runner(name string, minutes int, args []string) {
	for {
		if err := one(name, minutes, args); err != nil {
			log.Print(err)
			time.Sleep(5 * time.Second)
		}
	}
}

func one(name string, minutes int, args []string) error {
	resp, err := call(context.Background(), "POST", fmt.Sprintf("/v1/claim/%s?minutes=%d", name, minutes+1), nil)
	if err != nil {
		return err
	}
	b, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil || len(b) == 0 {
		return err
	}
	id := string(b)
	ctx, stop := context.WithTimeout(context.Background(), time.Duration(minutes)*time.Minute)
	defer stop()
	tree, err := call(ctx, "GET", "/v1/tree/"+id, nil)
	if err != nil {
		return err
	}
	defer tree.Body.Close()
	var out tail
	c := exec.CommandContext(ctx, args[0], args[1:]...)
	c.Stdin, c.Stdout, c.Stderr = tree.Body, &out, &out
	c.Cancel = func() error { return c.Process.Signal(syscall.SIGTERM) } // docker passes it to the container
	c.WaitDelay = 20 * time.Second
	state := "pass"
	if err := c.Run(); err != nil {
		state = "fail"
		fmt.Fprintf(&out, "\n[runner] %v", err)
	}
	if n := len(out.b); n > 20<<10 {
		out.b = out.b[n-20<<10:]
	}
	body, _ := json.Marshal(setIn{id, name, state, string(out.b)})
	r, err := call(context.Background(), "POST", "/v1/check_set", bytes.NewReader(body))
	if err == nil {
		r.Body.Close()
	}
	return err
}

func main() {
	if os.Args[1] == "serve" {
		repo = os.Args[4]
		log.Fatal(serve(os.Args[2], os.Args[3]))
	}
	runner(os.Args[2], atoi(os.Args[3]), os.Args[4:]) // runner <check> <minutes> <command...>
}
