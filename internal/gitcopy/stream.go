package gitcopy

// The In and the Out of a run over one HTTP request: that of a git client, or
// that of another server.

import (
	"compress/gzip"
	"io"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/this-is-not-engineering/talea/internal/store"
)

// HTTPStream reads a request body and writes its answer, each block with a time
// limit and at once.
type HTTPStream struct {
	w    http.ResponseWriter
	rc   *http.ResponseController
	body io.Reader
	// First goes out before the first byte of the answer.
	First []byte
	// Early sends status 200 before the body is read: the first server holds the
	// body of its client back until then (servers.md, "Git traffic").
	Early bool

	over atomic.Bool // End was called
	cut  atomic.Bool

	reading     sync.Mutex    // one read at a time; guards the three below
	next, usual time.Duration // for the next block, and else; 0: quiet, <0: none
	failed      error         // of the body: a read after it would wait again

	writing sync.Mutex // guards the two below and the writes
	started bool       // the status has gone out
	sent    bool       // bytes of the answer too

	stop  sync.Mutex // guards ended and the deadlines of Cut
	ended bool
}

// NewHTTPStream is the stream of one request; body may be nil.
func NewHTTPStream(w http.ResponseWriter, body io.Reader) *HTTPStream {
	return &HTTPStream{w: w, rc: http.NewResponseController(w), body: body}
}

// Wait is for a client that may be silent now: d for its next byte, then the
// usual limit again. d < 0: no limit.
func (h *HTTPStream) Wait(d time.Duration) {
	h.reading.Lock()
	defer h.reading.Unlock()
	h.next = d
	if d < 0 {
		h.usual = d
	}
}

// Patience is the usual limit from now on: for each block, not only the next.
func (h *HTTPStream) Patience(d time.Duration) {
	h.reading.Lock()
	defer h.reading.Unlock()
	h.usual = d
}

func (h *HTTPStream) Read(p []byte) (int, error) {
	h.reading.Lock()
	defer h.reading.Unlock()
	switch {
	case h.over.Load():
		return 0, io.ErrClosedPipe
	case h.failed != nil:
		return 0, h.failed
	}
	if h.Early {
		h.Open()
	}
	d := h.usual
	if h.next != 0 {
		d, h.next = h.next, 0
	}
	var until time.Time
	switch {
	case d < 0:
	case d == 0:
		until = time.Now().Add(quiet)
	default:
		until = time.Now().Add(d)
	}
	h.rc.SetReadDeadline(until) // no connection, no deadline
	// Looked at after the new limit, which would replace the one of the cut.
	if h.cut.Load() {
		h.rc.SetReadDeadline(time.Now())
	}
	n, err := h.body.Read(p)
	switch {
	case err == io.EOF:
		// Or the server takes the silence of a client that waits for a dead one.
		h.rc.SetReadDeadline(time.Time{})
	case err != nil:
		h.failed = err
	}
	return n, err
}

// Drain reads and drops what is left of the body, so that the client gets the
// answer and not a broken pipe.
func (h *HTTPStream) Drain() {
	if !h.reading.TryLock() {
		h.rc.SetReadDeadline(time.Now().Add(dropTime)) // the read that waits ends too
		h.reading.Lock()
	}
	h.next, h.usual = 0, dropTime
	if u, ok := h.body.(*unzipped); ok {
		// What is dropped is not unpacked: a little gzip can cost much. Nor is a
		// bad one a failed body: a deadline of now would end the whole connection.
		h.body, h.failed = u.in, nil
	}
	if h.failed != nil {
		// Or net/http waits for the rest of a body that has already failed.
		h.rc.SetReadDeadline(time.Now())
	}
	h.reading.Unlock()
	var buf [32 << 10]byte
	for until := time.Now().Add(dropTime); time.Now().Before(until); {
		if _, err := h.Read(buf[:]); err != nil {
			return
		}
	}
}

// Broken says whether Cut was called: the answer is not a whole one.
func (h *HTTPStream) Broken() bool { return h.cut.Load() }

// Open sends status 200 now, if nothing was sent yet.
func (h *HTTPStream) Open() {
	h.writing.Lock()
	defer h.writing.Unlock()
	if !h.started && !h.over.Load() {
		h.started = true
		h.w.WriteHeader(http.StatusOK)
		h.rc.Flush()
	}
}

func (h *HTTPStream) Write(p []byte) (int, error) {
	h.writing.Lock()
	defer h.writing.Unlock()
	if h.over.Load() {
		return 0, io.ErrClosedPipe
	}
	if h.cut.Load() {
		return 0, store.ErrBlocked
	}
	h.rc.SetWriteDeadline(time.Now().Add(quiet)) // no connection, no deadline
	// HTTP/2 ends a stream whose deadline passes, also while git computes.
	defer h.rc.SetWriteDeadline(time.Time{})
	if h.cut.Load() {
		h.rc.SetWriteDeadline(time.Now())
	}
	h.started = true
	if !h.sent {
		h.sent = true
		if _, err := h.w.Write(h.First); err != nil {
			return 0, err
		}
	}
	n, err := h.w.Write(p)
	if err == nil {
		h.rc.Flush() // http.ErrNotSupported: a test recorder
	}
	return n, err
}

// Cut ends a read and a write that wait, and all later ones.
func (h *HTTPStream) Cut() {
	h.stop.Lock()
	defer h.stop.Unlock()
	if !h.ended {
		h.cut.Store(true)
		h.rc.SetReadDeadline(time.Now())
		h.rc.SetWriteDeadline(time.Now())
	}
}

// End is called before the handler returns: nothing touches the request after
// it. started says whether a status or a byte of the answer has gone out.
func (h *HTTPStream) End() (started bool) {
	h.over.Store(true)
	if !h.reading.TryLock() { // a read still waits for the client
		h.rc.SetReadDeadline(time.Now())
		h.reading.Lock()
	}
	h.reading.Unlock()
	h.stop.Lock()
	h.ended = true
	h.stop.Unlock()
	h.writing.Lock()
	defer h.writing.Unlock()
	return h.started
}

// unzipped reads a gzip body. Its header is read with the first byte, not
// before: the body may not be read before the home has answered.
type unzipped struct {
	in io.Reader
	z  *gzip.Reader
}

func (u *unzipped) Read(p []byte) (int, error) {
	if u.z == nil {
		z, err := gzip.NewReader(u.in)
		if err != nil {
			if err == io.EOF {
				err = io.ErrUnexpectedEOF
			}
			return 0, err
		}
		u.z = z
	}
	return u.z.Read(p)
}
