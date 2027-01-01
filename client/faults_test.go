package client_test

// What a caller's mistake or a proxy can do, seen by a server that only counts.

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/this-is-not-engineering/talea/client"
)

func to(t *testing.T, handler http.HandlerFunc) *client.Client {
	t.Helper()
	s := httptest.NewServer(handler)
	t.Cleanup(s.Close)
	return must[*client.Client](t)(client.New(s.URL, "made-up"))
}

// encoding/json makes U+FFFD of a byte that is no UTF-8, and the server would
// store that. Its escapes of markup grow a text towards the body limit.
func TestInputIsUTF8(t *testing.T) {
	var sent []string
	c := to(t, func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		sent = append(sent, string(body))
		io.WriteString(w, "{}")
	})
	ctx := context.Background()
	latin1, markup := "caf\xe9\n", "<a>&</a>"
	for _, change := range []client.FileChange{{Path: "a.txt", Text: &latin1}, {Path: "n\xe9.txt", Text: &markup}} {
		_, err := c.ChangesetCreate(ctx, client.ChangesetCreateInput{Repo: "ana/app", Message: "m", Root: true, Changes: []client.FileChange{change}})
		if err == nil || !strings.Contains(err.Error(), "UTF-8") {
			t.Error(change.Path, err)
		}
	}
	if _, err := c.Call(ctx, "repo_get", map[string]string{"repo": "ana/n\xe9"}, nil); err == nil || len(sent) != 0 {
		t.Fatal("sent", sent, err)
	}
	if _, err := c.Call(ctx, "repo_get", map[string]string{"repo": markup}, nil); err != nil || len(sent) != 1 || sent[0] != `{"repo":"<a>&</a>"}` {
		t.Error(sent, err)
	}
}

func TestContentHasItsSize(t *testing.T) {
	var whole atomic.Int32
	c := to(t, func(w http.ResponseWriter, r *http.Request) {
		if _, err := io.ReadAll(r.Body); err == nil {
			whole.Add(1)
			io.WriteString(w, "{}")
		}
	})
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	// A stream that has more and does not end.
	open := func() io.Reader {
		r, w := io.Pipe()
		t.Cleanup(func() { r.Close() })
		go w.Write([]byte("abcdef"))
		return r
	}
	for _, in := range []struct {
		size    int64
		content io.Reader
	}{{0, strings.NewReader("x")}, {0, open()}, {3, strings.NewReader("abcdef")}, {3, open()}} {
		if _, err := c.Upload(ctx, "ana/app", in.size, in.content); err == nil || !strings.Contains(err.Error(), "longer than its size") {
			t.Error(in.size, err)
		}
	}
	if _, err := c.Upload(ctx, "ana/app", -1, strings.NewReader("abc")); err == nil || !strings.Contains(err.Error(), "cannot have") {
		t.Error(err)
	}
	if n := whole.Load(); n != 0 {
		t.Error("the server got", n, "parts as if they were all")
	}
	// What has its size goes, and so does a part of a stream that goes on.
	for _, content := range []io.Reader{strings.NewReader("abc"), io.LimitReader(open(), 3)} {
		if _, err := c.Upload(ctx, "ana/app", 3, content); err != nil {
			t.Error(err)
		}
	}
	if n := whole.Load(); n != 2 {
		t.Error(n)
	}
}

// slow gives a byte for each Read and counts them.
type slow struct{ reads atomic.Int64 }

func (s *slow) Read(p []byte) (int, error) {
	time.Sleep(time.Millisecond)
	s.reads.Add(1)
	p[0] = 'x'
	return 1, nil
}

// The server answers before the body ends. The content is the caller's again
// when Upload returns.
func TestContentIsFreeAfterUpload(t *testing.T) {
	c := to(t, func(w http.ResponseWriter, r *http.Request) {
		http.NewResponseController(w).EnableFullDuplex()
		r.Body.Read(make([]byte, 1)) // else no 100 and no body
		w.Header().Set("Content-Length", "2")
		io.WriteString(w, "{}")
		w.(http.Flusher).Flush()
		io.Copy(io.Discard, r.Body)
	})
	content := &slow{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if _, err := c.Upload(ctx, "ana/app", 1<<30, content); err != nil {
		t.Fatal(err)
	}
	read := content.reads.Load()
	if read == 0 {
		t.Fatal("nothing was read")
	}
	time.Sleep(100 * time.Millisecond)
	if n := content.reads.Load(); n != read {
		t.Error("read on after the return:", n-read)
	}
}

// The server answers before the body ends, and the end of the answer comes
// later, as a refusal behind a proxy does.
func TestAnswerInTwoFlushes(t *testing.T) {
	const answer = `{"error":{"code":"too_large","message":"too large"},"content_id":"9b1c"}`
	for _, two := range []bool{false, true} {
		for _, status := range []int{http.StatusOK, http.StatusServiceUnavailable} {
			s := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				http.NewResponseController(w).EnableFullDuplex() // HTTP/2 needs none
				r.Body.Read(make([]byte, 1))                     // else no 100 and no body
				w.WriteHeader(status)
				io.WriteString(w, answer[:10])
				w.(http.Flusher).Flush()
				time.Sleep(50 * time.Millisecond)
				io.WriteString(w, answer[10:])
			}))
			s.EnableHTTP2 = two
			if two {
				s.StartTLS()
			} else {
				s.Start()
			}
			t.Cleanup(s.Close)
			c := must[*client.Client](t)(client.New(s.URL, "made-up"))
			c.Transport = s.Client().Transport
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			defer cancel()
			out, err := c.Upload(ctx, "ana/app", 1<<30, &slow{})
			var refusal *client.Error
			if status == http.StatusOK && (err != nil || out.ContentID != "9b1c") ||
				status != http.StatusOK && (!errors.As(err, &refusal) || refusal.Code != client.CodeTooLarge) {
				t.Error("HTTP/2", two, status, out, err)
			}
		}
	}
}

// failing gives one byte, waits until the answer has begun, and then fails or
// ends too soon.
type failing struct {
	begun chan struct{}
	err   error
	given bool
}

func (f *failing) Read(p []byte) (int, error) {
	if !f.given {
		f.given, p[0] = true, 'x'
		return 1, nil
	}
	<-f.begun
	time.Sleep(50 * time.Millisecond) // the client has the head of the answer
	return 0, f.err
}

// The content fails, or is too short, while the answer comes: the caller learns
// that, or the refusal.
func TestContentFailsWhileTheAnswerComes(t *testing.T) {
	broken := errors.New("broken content")
	for _, two := range []bool{false, true} {
		for _, status := range []int{http.StatusOK, http.StatusServiceUnavailable} {
			for _, why := range []error{broken, io.EOF} {
				begun := make(chan struct{})
				s := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					http.NewResponseController(w).EnableFullDuplex() // HTTP/2 needs none
					r.Body.Read(make([]byte, 1))                     // else no 100 and no body
					w.WriteHeader(status)
					io.WriteString(w, `{"error":`)
					w.(http.Flusher).Flush()
					close(begun)
					time.Sleep(200 * time.Millisecond)
					io.WriteString(w, `{"code":"too_large","message":"too large"}}`)
				}))
				s.EnableHTTP2 = two
				if two {
					s.StartTLS()
				} else {
					s.Start()
				}
				t.Cleanup(s.Close)
				c := must[*client.Client](t)(client.New(s.URL, "made-up"))
				c.Transport = s.Client().Transport
				ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
				defer cancel()
				_, err := c.Upload(ctx, "ana/app", 1<<30, &failing{begun: begun, err: why})
				var refusal *client.Error
				said := errors.Is(err, broken)
				if why == io.EOF {
					said = err != nil && strings.Contains(err.Error(), "shorter than its size")
				}
				if !said && !(status != http.StatusOK && errors.As(err, &refusal) && refusal.Code == client.CodeTooLarge) {
					t.Error("HTTP/2", two, status, why, err)
				}
			}
		}
	}
}

// A proxy that compresses makes the ETag weak.
func TestContentIDOfAWeakETag(t *testing.T) {
	c := to(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("ETag", `W/"9b1c"`)
	})
	file := must[*client.Download](t)(c.Raw(context.Background(), client.RawInput{Repo: "ana/app", Rev: "main", Path: "a"}))
	file.Close()
	if file.ContentID != "9b1c" {
		t.Error(file.ContentID)
	}
}
