package gitcopy

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// After a refusal a compressed request is dropped as it came: unpacking it can
// cost much, and no limit counts the caller by then.
func TestDrainDoesNotUnpack(t *testing.T) {
	sent := strings.NewReader(strings.Repeat("no gzip ", 16<<10))
	h := NewHTTPStream(httptest.NewRecorder(), &unzipped{in: sent})
	defer h.End()
	h.Drain()
	if left := sent.Len(); left != 0 {
		t.Error("not dropped as it came:", left, "bytes are left")
	}
}

// A request that does not unpack leaves its connection good for the next one.
func TestBadGzipKeepsTheConnection(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "GET" {
			time.Sleep(100 * time.Millisecond) // the end of the connection comes late
			if r.Context().Err() != nil {
				w.WriteHeader(http.StatusServiceUnavailable)
			}
			return
		}
		h := NewHTTPStream(w, &unzipped{in: r.Body})
		defer h.End()
		if _, err := io.ReadAll(h); err == nil {
			t.Error("it unpacked")
		}
		h.Write([]byte("no"))
		h.Drain()
		time.Sleep(50 * time.Millisecond) // the handler has more to do, as with its log
	}))
	defer server.Close()
	for _, method := range []string{"POST", "GET"} {
		req, err := http.NewRequest(method, server.URL, strings.NewReader("no gzip"))
		if err != nil {
			t.Fatal(err)
		}
		res, err := server.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		io.Copy(io.Discard, res.Body)
		res.Body.Close()
		if res.StatusCode != http.StatusOK {
			t.Error(method, res.Status)
		}
	}
}
