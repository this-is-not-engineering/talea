package taltest

// A real MinIO server, one for each test program, behind a small proxy that
// counts the requests and can fail on demand. What looks into a bucket asks
// MinIO itself.

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
)

const s3Region = "us-east-1"

// S3 is one bucket of the server, which keeps versions.
type S3 struct {
	URL, KeyID, Secret string // URL is the proxy

	t      *testing.T
	bucket string
	c      *minio.Client // straight to MinIO

	mu     sync.Mutex
	faults []*S3Fault
	log    []string // "METHOD key", for the tests to count
	aged   map[s3Listed]time.Duration
}

// s3Listed is one version, as a list names it.
type s3Listed struct {
	key string
	ms  int64
}

// S3Fault changes the answer of the requests that it matches.
type S3Fault struct {
	Method string        // "": any
	Key    string        // a part of the key, or of the prefix of a list
	Times  int           // how many requests; < 0: all
	Status int           // answer this error, and do nothing
	Delay  time.Duration // wait first: a timeout
	Cut    bool          // send half of the body and drop the connection
	Lose   bool          // do the write, then drop the connection
	// Stall holds a body that long: a PUT is not read, a GET stops in the middle.
	Stall time.Duration
	// Versions takes only the lists of versions.
	Versions bool
}

// NewS3 makes an empty bucket with versions. The credentials are put into the
// environment, where the client looks for them.
func NewS3(t *testing.T) *S3 {
	t.Helper()
	m := &minioServer
	m.once.Do(startMinio)
	if m.err != nil {
		t.Fatalf("MinIO is needed (go install %s): %v", minioModule, m.err)
	}
	s := &S3{t: t, KeyID: m.keyID, Secret: m.secret, c: m.c,
		bucket: "tal-" + strconv.FormatInt(m.buckets.Add(1), 10), aged: map[s3Listed]time.Duration{}}
	if err := m.c.MakeBucket(background, s.bucket, minio.MakeBucketOptions{Region: s3Region}); err != nil {
		t.Fatal(err)
	}
	if err := m.c.EnableVersioning(background, s.bucket); err != nil {
		t.Fatal(err)
	}
	proxy := httptest.NewServer(s)
	t.Cleanup(proxy.Close)
	s.URL = proxy.URL
	t.Setenv("AWS_ACCESS_KEY_ID", s.KeyID)
	t.Setenv("AWS_SECRET_ACCESS_KEY", s.Secret)
	t.Setenv("AWS_SESSION_TOKEN", "")
	return s
}

// The release whose source builds the program. dl.min.io has no binaries of it.
const minioModule = "github.com/minio/minio@RELEASE.2025-10-15T17-29-55Z"

var minioServer struct {
	once                sync.Once
	err                 error
	addr, keyID, secret string
	c                   *minio.Client
	pipe                io.Closer // held open: when it closes, the server ends
	buckets             atomic.Int64
}

// As for PostgreSQL, the shell outlives the test program, also after kill -9:
// the pipe closes, cat ends, and the shell kills MinIO and removes its data.
const minioScript = `trap '' HUP INT TERM PIPE
dir=$1 bin=$2 addr=$3
trap 'rm -rf "$dir"' EXIT
"$bin" server --quiet --address "$addr" "$dir/data" >"$dir/log" 2>&1 & p=$!
cat >/dev/null
kill -KILL "$p" 2>/dev/null
wait "$p"
`

func startMinio() {
	m := &minioServer
	m.err = func() error {
		bin, err := minioBin()
		if err != nil {
			return err
		}
		// shortcut: another process can take the port before MinIO does; try
		// another port if that is ever seen.
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			return err
		}
		m.addr = l.Addr().String()
		l.Close()
		secret := func() string {
			var b [20]byte
			rand.Read(b[:])
			return hex.EncodeToString(b[:])
		}
		m.keyID, m.secret = "KEY"+secret()[:16], secret()
		dir, err := os.MkdirTemp("", "tal-minio-")
		if err != nil {
			return err
		}
		cmd := exec.Command("/bin/sh", "-c", minioScript, "sh", dir, bin, m.addr)
		cmd.Dir = dir
		// Nothing of this machine: no proxy, no settings, no check for updates.
		cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + dir, "MINIO_ROOT_USER=" + m.keyID,
			"MINIO_ROOT_PASSWORD=" + m.secret, "MINIO_BROWSER=off", "MINIO_UPDATE=off", "MINIO_CI_CD=1"}
		// Its own group: a Ctrl-C in the terminal must not stop the cleanup.
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		pipe, err := cmd.StdinPipe()
		if err == nil {
			err = cmd.Start()
		}
		if err != nil {
			os.RemoveAll(dir)
			return err
		}
		m.pipe = pipe
		if m.c, err = minio.New(m.addr, &minio.Options{Creds: credentials.NewStaticV4(m.keyID, m.secret, ""),
			Region: s3Region, MaxRetries: 1}); err != nil {
			return err
		}
		for deadline := time.Now().Add(time.Minute); ; time.Sleep(100 * time.Millisecond) {
			if _, err = m.c.ListBuckets(background); err == nil {
				return nil
			}
			if time.Now().After(deadline) {
				log, _ := os.ReadFile(filepath.Join(dir, "log"))
				pipe.Close()
				cmd.Wait()
				return fmt.Errorf("it does not answer: %v\n%s", err, log)
			}
		}
	}()
}

// minioBin finds the program in PATH, or else where go install puts it.
func minioBin() (string, error) {
	if p, err := exec.LookPath("minio"); err == nil {
		return filepath.Abs(p)
	}
	out, err := exec.Command("go", "env", "GOPATH").Output()
	if list := filepath.SplitList(strings.TrimSpace(string(out))); err == nil && len(list) > 0 {
		if p, err := exec.LookPath(filepath.Join(list[0], "bin", "minio")); err == nil {
			return p, nil
		}
	}
	return "", errors.New("minio is not in PATH or in the bin directory of GOPATH; if GOBIN is set, add it to PATH")
}

// Env is what another program needs to reach the server.
func (s *S3) Env() []string {
	return []string{"AWS_ACCESS_KEY_ID=" + s.KeyID, "AWS_SECRET_ACCESS_KEY=" + s.Secret}
}

// Contents is the value of the setting "contents".
func (s *S3) Contents(prefix string) string {
	return fmt.Sprintf(`{"endpoint":%q,"region":%q,"bucket":%q,"prefix":%q}`, s.URL, s3Region, s.bucket, prefix)
}

// Fail switches a fault on.
func (s *S3) Fail(f S3Fault) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.faults = append(s.faults, &f)
}

// Heal switches all faults off.
func (s *S3) Heal() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.faults = nil
}

// list asks MinIO. An error fails the test: an empty answer could pass it.
func (s *S3) list(prefix string, versions bool) (out []minio.ObjectInfo) {
	ctx, stop := context.WithCancel(background)
	defer stop()
	for o := range s.c.ListObjects(ctx, s.bucket, minio.ListObjectsOptions{Prefix: prefix, Recursive: true, WithVersions: versions}) {
		if o.Err != nil {
			s.t.Error("MinIO:", o.Err)
			break
		}
		out = append(out, o)
	}
	return out
}

// Keys are the names that are there, below prefix.
func (s *S3) Keys(prefix string) (out []string) {
	for _, o := range s.list(prefix, false) {
		out = append(out, o.Key)
	}
	return out
}

// Versions are the names of which any version is kept, below prefix.
func (s *S3) Versions(prefix string) (out []string) {
	for _, o := range s.list(prefix, true) {
		out = append(out, o.Key)
	}
	return slices.Compact(out)
}

func (s *S3) get(key, version string) []byte {
	o, err := s.c.GetObject(background, s.bucket, key, minio.GetObjectOptions{VersionID: version})
	var data []byte
	if err == nil {
		defer o.Close()
		data, err = io.ReadAll(o)
	}
	if err != nil {
		// Gone since the list named it: no data, no fault.
		if c := minio.ToErrorResponse(err).Code; c != "NoSuchKey" && c != "NoSuchVersion" {
			s.t.Error("MinIO:", err)
		}
		return nil
	}
	return data
}

// Data is what the server holds under key, or nil.
func (s *S3) Data(key string) []byte { return s.get(key, "") }

// Set writes under key without the proxy: damage, or a file that nobody made.
// age sets the time of the change back.
func (s *S3) Set(key string, data []byte, age time.Duration) {
	if _, err := s.c.PutObject(background, s.bucket, key, bytes.NewReader(data), int64(len(data)), minio.PutObjectOptions{}); err != nil {
		s.t.Error("MinIO:", err)
	}
	if age != 0 {
		s.older(key, age, func(o minio.ObjectInfo) bool { return o.Key == key && o.IsLatest })
	}
}

// Age sets the time of the change of every version back.
func (s *S3) Age(by time.Duration) {
	s.older("", by, func(minio.ObjectInfo) bool { return true })
}

// older notes what the proxy takes from the times of a list: MinIO sets the
// times itself.
func (s *S3) older(prefix string, by time.Duration, pick func(minio.ObjectInfo) bool) {
	all := s.list(prefix, true)
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, o := range all {
		if pick(o) {
			s.aged[s3Listed{o.Key, o.LastModified.UnixMilli()}] += by
		}
	}
}

// Each gives every version that the bucket keeps of the keys below prefix.
func (s *S3) Each(prefix string, f func(key string, data []byte)) {
	for _, o := range s.list(prefix, true) {
		if !o.IsDeleteMarker {
			f(o.Key, s.get(o.Key, o.VersionID))
		}
	}
}

// Contains tells whether any version that is kept has part in its bytes, as
// they are or unpacked.
func (s *S3) Contains(part string) (found bool) {
	s.Each("", func(_ string, data []byte) {
		if z, err := gzip.NewReader(bytes.NewReader(data)); err == nil {
			if raw, err := io.ReadAll(z); err == nil {
				data = raw
			}
		}
		found = found || bytes.Contains(data, []byte(part))
	})
	return found
}

// Requests counts the requests with this method whose key has part.
func (s *S3) Requests(method, part string) (n int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, l := range s.log {
		m, k, _ := strings.Cut(l, " ")
		if m == method && strings.Contains(k, part) {
			n++
		}
	}
	return n
}

// fault notes the request and gives the fault for it, or an empty one.
func (s *S3) fault(method, key string, versions bool) S3Fault {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.log = append(s.log, method+" "+key)
	for _, f := range s.faults {
		if f.Times != 0 && (f.Method == "" || f.Method == method) && strings.Contains(key, f.Key) &&
			(versions || !f.Versions) {
			if f.Times > 0 {
				f.Times--
			}
			return *f
		}
	}
	return S3Fault{}
}

var s3Codes = map[int]string{403: "AccessDenied", 409: "ConditionalRequestConflict", 412: "PreconditionFailed",
	500: "InternalError", 501: "NotImplemented", 503: "SlowDown"}

// Without compression the proxy passes on what the client and MinIO said.
// MinIO closes the connection after it refuses a PUT, so none is used again.
var s3Transport = &http.Transport{DisableCompression: true, DisableKeepAlives: true}

// ServeHTTP is the proxy. It keeps the Host header, so MinIO checks the
// signature that the client made.
func (s *S3) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	_, key, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/")
	list := r.Method == http.MethodGet && key == ""
	if key == "" {
		key = r.URL.Query().Get("prefix")
	}
	f := s.fault(r.Method, key, r.URL.Query().Has("versions"))
	if r.Method == http.MethodPut {
		time.Sleep(f.Stall)
	}
	body, err := io.ReadAll(r.Body)
	if err != nil {
		return
	}
	time.Sleep(f.Delay)
	if f.Status != 0 {
		// The message repeats the key id, as a real server does: no error of the
		// program may show it.
		w.Header().Set("Content-Type", "application/xml")
		w.WriteHeader(f.Status)
		fmt.Fprintf(w, "<Error><Code>%s</Code><Message>no, %s</Message><AWSAccessKeyId>%s</AWSAccessKeyId></Error>", s3Codes[f.Status], s.KeyID, s.KeyID)
		return
	}
	// A client that gave up does not stop what it asked for.
	out := r.Clone(context.WithoutCancel(r.Context()))
	out.RequestURI, out.URL.Scheme, out.URL.Host = "", "http", minioServer.addr
	out.Body, out.ContentLength, out.TransferEncoding = io.NopCloser(bytes.NewReader(body)), int64(len(body)), nil
	if len(body) == 0 {
		out.Body = http.NoBody
	}
	res, err := s3Transport.RoundTrip(out)
	if err != nil {
		panic(http.ErrAbortHandler)
	}
	defer res.Body.Close()
	answer, err := io.ReadAll(res.Body)
	if err != nil || f.Lose {
		panic(http.ErrAbortHandler)
	}
	if list {
		answer = s.backdate(answer)
	}
	for k, v := range res.Header {
		w.Header()[k] = v
	}
	w.WriteHeader(res.StatusCode)
	if f.Cut {
		w.Write(answer[:len(answer)/2])
		w.(http.Flusher).Flush()
		panic(http.ErrAbortHandler)
	}
	if f.Stall > 0 && r.Method == http.MethodGet {
		w.Write(answer[:len(answer)/2])
		w.(http.Flusher).Flush()
		time.Sleep(f.Stall)
		answer = answer[len(answer)/2:]
	}
	w.Write(answer)
}

var listedTime = regexp.MustCompile(`<Key>([^<]*)</Key><LastModified>([^<]*)</LastModified>`)

// backdate takes the age from the times of a list. A time has a fixed width, so
// the length of the answer stays.
func (s *S3) backdate(answer []byte) []byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.aged) == 0 {
		return answer
	}
	return listedTime.ReplaceAllFunc(answer, func(m []byte) []byte {
		g := listedTime.FindSubmatch(m)
		key, err := url.QueryUnescape(string(g[1])) // minio-go asks for encoded keys
		at, err2 := time.Parse(time.RFC3339, string(g[2]))
		if err != nil || err2 != nil {
			return m
		}
		old := at.Add(-s.aged[s3Listed{key, at.UnixMilli()}]).UTC().Format("2006-01-02T15:04:05.000Z")
		return bytes.Replace(m, g[2], []byte(old), 1)
	})
}
