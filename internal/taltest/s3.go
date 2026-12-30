package taltest

// A small S3 server with versions, only what this program uses. It checks the
// signature of each request, and a test can switch faults on.

import (
	"bytes"
	"compress/gzip"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/xml"
	"fmt"
	"hash/crc32"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	s3Bucket = "tal"
	s3Region = "us-east-1"
)

// S3 is one server with one bucket, which keeps versions.
type S3 struct {
	URL, KeyID, Secret string

	mu      sync.Mutex
	objects map[string][]s3Version // newest last
	uploads map[string]map[int][]byte
	faults  []*S3Fault
	log     []string // "METHOD key", for the tests to count
	page    int      // entries of one page of a list
	n       int
}

type s3Version struct {
	id     string
	data   []byte
	marker bool // a delete marker
	at     time.Time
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
}

// NewS3 starts a server. The credentials are made now and put into the
// environment, where the client looks for them.
func NewS3(t *testing.T) *S3 {
	t.Helper()
	secret := func() string {
		var b [20]byte
		rand.Read(b[:])
		return hex.EncodeToString(b[:])
	}
	s := &S3{KeyID: "KEY" + secret()[:16], Secret: secret(), objects: map[string][]s3Version{}, uploads: map[string]map[int][]byte{}, page: 2}
	server := httptest.NewServer(s)
	t.Cleanup(server.Close)
	s.URL = server.URL
	t.Setenv("AWS_ACCESS_KEY_ID", s.KeyID)
	t.Setenv("AWS_SECRET_ACCESS_KEY", s.Secret)
	t.Setenv("AWS_SESSION_TOKEN", "")
	return s
}

// Env is what another program needs to reach the server.
func (s *S3) Env() []string {
	return []string{"AWS_ACCESS_KEY_ID=" + s.KeyID, "AWS_SECRET_ACCESS_KEY=" + s.Secret}
}

// Contents is the value of the setting "contents".
func (s *S3) Contents(prefix string) string {
	return fmt.Sprintf(`{"endpoint":%q,"region":%q,"bucket":%q,"prefix":%q}`, s.URL, s3Region, s3Bucket, prefix)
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

// Keys are the names that are there, below prefix.
func (s *S3) Keys(prefix string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for k, v := range s.objects {
		if strings.HasPrefix(k, prefix) && !v[len(v)-1].marker {
			out = append(out, k)
		}
	}
	slices.Sort(out)
	return out
}

// Versions are the names of which any version is kept, below prefix.
func (s *S3) Versions(prefix string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for k := range s.objects {
		if strings.HasPrefix(k, prefix) {
			out = append(out, k)
		}
	}
	slices.Sort(out)
	return out
}

// Data is what the server holds under key, or nil.
func (s *S3) Data(key string) []byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	if v := s.objects[key]; len(v) > 0 && !v[len(v)-1].marker {
		return slices.Clone(v[len(v)-1].data)
	}
	return nil
}

// Set writes under key without a request: damage, or a file that nobody made.
// age sets the time of the change back.
func (s *S3) Set(key string, data []byte, age time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.add(key, s3Version{data: slices.Clone(data), at: time.Now().Add(-age)})
}

// Age sets the time of the change of every version back.
func (s *S3) Age(by time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, versions := range s.objects {
		for i := range versions {
			versions[i].at = versions[i].at.Add(-by)
		}
	}
}

// Each gives every version that the bucket keeps of the keys below prefix.
func (s *S3) Each(prefix string, f func(key string, data []byte)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for key, versions := range s.objects {
		for _, v := range versions {
			if strings.HasPrefix(key, prefix) && !v.marker {
				f(key, v.data)
			}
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

// add puts a new version on top. s.mu is held.
func (s *S3) add(key string, v s3Version) {
	s.n++
	v.id = strconv.Itoa(s.n)
	s.objects[key] = append(s.objects[key], v)
}

func (s *S3) fault(method, key string) *S3Fault {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.log = append(s.log, method+" "+key)
	for _, f := range s.faults {
		if f.Times != 0 && (f.Method == "" || f.Method == method) && strings.Contains(key, f.Key) {
			if f.Times > 0 {
				f.Times--
			}
			return f
		}
	}
	return nil
}

// refuse answers with an error. The message repeats the key id, as a real
// server does: no error of the program may show it.
func (s *S3) refuse(w http.ResponseWriter, status int, code string) {
	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(status)
	fmt.Fprintf(w, "<Error><Code>%s</Code><Message>no, %s</Message><AWSAccessKeyId>%s</AWSAccessKeyId></Error>", code, s.KeyID, s.KeyID)
}

var s3Codes = map[int]string{403: "AccessDenied", 409: "ConditionalRequestConflict", 412: "PreconditionFailed",
	500: "InternalError", 503: "SlowDown"}

func (s *S3) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	key, ok := strings.CutPrefix(r.URL.Path, "/"+s3Bucket)
	if !ok {
		s.refuse(w, 404, "NoSuchBucket")
		return
	}
	key = strings.TrimPrefix(key, "/")
	q := r.URL.Query()
	listed := key
	if key == "" {
		listed = q.Get("prefix")
	}
	f := s.fault(r.Method, listed)
	if f != nil && r.Method == http.MethodPut {
		time.Sleep(f.Stall)
	}
	body, err := io.ReadAll(r.Body)
	if err != nil {
		return
	}
	if code := s.signed(r, body); code != "" {
		s.refuse(w, 403, code)
		return
	}
	body, err = unchunk(r, body)
	if err != nil {
		s.refuse(w, 400, "IncompleteBody")
		return
	}
	if f != nil {
		time.Sleep(f.Delay)
		if f.Status != 0 {
			s.refuse(w, f.Status, s3Codes[f.Status])
			return
		}
	}
	rec := httptest.NewRecorder()
	s.serve(rec, r, key, q, body)
	if f != nil && f.Lose {
		panic(http.ErrAbortHandler)
	}
	for k, v := range rec.Header() {
		w.Header()[k] = v
	}
	out := rec.Body.Bytes()
	if f != nil && f.Cut {
		w.Header().Set("Content-Length", strconv.Itoa(len(out)))
		w.WriteHeader(rec.Code)
		w.Write(out[:len(out)/2])
		w.(http.Flusher).Flush()
		panic(http.ErrAbortHandler)
	}
	w.WriteHeader(rec.Code)
	if f != nil && f.Stall > 0 && r.Method == http.MethodGet {
		w.Write(out[:len(out)/2])
		w.(http.Flusher).Flush()
		time.Sleep(f.Stall)
		out = out[len(out)/2:]
	}
	w.Write(out)
}

func (s *S3) serve(w http.ResponseWriter, r *http.Request, key string, q url.Values, body []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var top *s3Version
	if v := s.objects[key]; len(v) > 0 && !v[len(v)-1].marker {
		top = &v[len(v)-1]
	}
	etag := func(b []byte) string { h := sha1.Sum(b); return `"` + hex.EncodeToString(h[:]) + `"` }
	switch {
	case key == "" && r.Method == http.MethodGet && q.Has("location"):
		fmt.Fprintf(w, "<LocationConstraint>%s</LocationConstraint>", s3Region)
	case key == "" && r.Method == http.MethodGet && q.Has("versions"):
		s.listVersions(w, q)
	case key == "" && r.Method == http.MethodGet:
		s.list(w, q)
	case r.Method == http.MethodPost && q.Has("uploads"):
		s.n++
		id := "upload-" + strconv.Itoa(s.n)
		s.uploads[id] = map[int][]byte{}
		fmt.Fprintf(w, "<InitiateMultipartUploadResult><Bucket>%s</Bucket><Key>%s</Key><UploadId>%s</UploadId></InitiateMultipartUploadResult>", s3Bucket, key, id)
	case r.Method == http.MethodPut && q.Has("partNumber"):
		parts := s.uploads[q.Get("uploadId")]
		n, err := strconv.Atoi(q.Get("partNumber"))
		if parts == nil || err != nil {
			s.refuse(w, 404, "NoSuchUpload")
			return
		}
		if !checksums(r, body) {
			s.refuse(w, 400, "BadDigest")
			return
		}
		parts[n] = body
		w.Header().Set("ETag", etag(body))
	case r.Method == http.MethodPost && q.Has("uploadId"):
		parts := s.uploads[q.Get("uploadId")]
		var all []byte
		for i := 1; i <= len(parts); i++ {
			all = append(all, parts[i]...)
		}
		delete(s.uploads, q.Get("uploadId"))
		if parts == nil {
			s.refuse(w, 404, "NoSuchUpload")
			return
		}
		s.add(key, s3Version{data: all, at: time.Now()})
		fmt.Fprintf(w, "<CompleteMultipartUploadResult><Bucket>%s</Bucket><Key>%s</Key><ETag>%s</ETag></CompleteMultipartUploadResult>", s3Bucket, key, etag(all))
	case r.Method == http.MethodDelete && q.Has("uploadId"):
		delete(s.uploads, q.Get("uploadId"))
		w.WriteHeader(http.StatusNoContent)
	case r.Method == http.MethodPut && r.Header.Get("x-amz-copy-source") != "":
		from, _ := url.PathUnescape(r.Header.Get("x-amz-copy-source"))
		from, _ = strings.CutPrefix(strings.TrimPrefix(from, "/"), s3Bucket+"/")
		v := s.objects[from]
		if len(v) == 0 || v[len(v)-1].marker {
			s.refuse(w, 404, "NoSuchKey")
			return
		}
		data := v[len(v)-1].data
		s.add(key, s3Version{data: data, at: time.Now()})
		fmt.Fprintf(w, "<CopyObjectResult><ETag>%s</ETag><LastModified>%s</LastModified></CopyObjectResult>", etag(data), s3Time(time.Now()))
	case r.Method == http.MethodPut:
		if r.Header.Get("If-None-Match") == "*" && top != nil {
			s.refuse(w, 412, "PreconditionFailed")
			return
		}
		if !checksums(r, body) {
			s.refuse(w, 400, "BadDigest")
			return
		}
		s.add(key, s3Version{data: body, at: time.Now()})
		w.Header().Set("ETag", etag(body))
	case r.Method == http.MethodGet && q.Get("versionId") != "":
		for _, v := range s.objects[key] {
			if v.id == q.Get("versionId") && !v.marker {
				http.ServeContent(w, r, "", v.at, bytes.NewReader(v.data))
				return
			}
		}
		s.refuse(w, 404, "NoSuchVersion")
	case r.Method == http.MethodGet:
		if top == nil {
			s.refuse(w, 404, "NoSuchKey")
			return
		}
		w.Header().Set("ETag", etag(top.data))
		http.ServeContent(w, r, "", top.at, bytes.NewReader(top.data))
	case r.Method == http.MethodDelete:
		if id := q.Get("versionId"); id != "" {
			s.objects[key] = slices.DeleteFunc(s.objects[key], func(v s3Version) bool { return v.id == id })
			if len(s.objects[key]) == 0 {
				delete(s.objects, key)
			}
		} else if top != nil {
			s.add(key, s3Version{marker: true, at: time.Now()})
		}
		w.WriteHeader(http.StatusNoContent)
	default:
		s.refuse(w, 501, "NotImplemented")
	}
}

func s3Time(t time.Time) string { return t.UTC().Format("2006-01-02T15:04:05.000Z") }

func (s *S3) keysBelow(prefix, after string) []string {
	var out []string
	for k := range s.objects {
		if strings.HasPrefix(k, prefix) && k > after {
			out = append(out, k)
		}
	}
	slices.Sort(out)
	return out
}

func escaped(s string) string {
	var b bytes.Buffer
	xml.EscapeText(&b, []byte(s))
	return b.String()
}

// list is ListObjectsV2. The token is the last key of the page before.
func (s *S3) list(w io.Writer, q url.Values) {
	keys := slices.DeleteFunc(s.keysBelow(q.Get("prefix"), q.Get("continuation-token")), func(k string) bool {
		v := s.objects[k]
		return v[len(v)-1].marker
	})
	more := len(keys) > s.page
	if more {
		keys = keys[:s.page]
	}
	fmt.Fprintf(w, "<ListBucketResult><Name>%s</Name><KeyCount>%d</KeyCount><IsTruncated>%t</IsTruncated>", s3Bucket, len(keys), more)
	if more {
		fmt.Fprintf(w, "<NextContinuationToken>%s</NextContinuationToken>", escaped(keys[len(keys)-1]))
	}
	for _, k := range keys {
		v := s.objects[k][len(s.objects[k])-1]
		fmt.Fprintf(w, "<Contents><Key>%s</Key><LastModified>%s</LastModified><Size>%d</Size></Contents>", escaped(k), s3Time(v.at), len(v.data))
	}
	fmt.Fprint(w, "</ListBucketResult>")
}

// listVersions is ListObjectVersions, all versions of a key on one page.
func (s *S3) listVersions(w io.Writer, q url.Values) {
	keys := s.keysBelow(q.Get("prefix"), q.Get("key-marker"))
	more := len(keys) > s.page
	if more {
		keys = keys[:s.page]
	}
	fmt.Fprintf(w, "<ListVersionsResult><Name>%s</Name><IsTruncated>%t</IsTruncated>", s3Bucket, more)
	if more {
		fmt.Fprintf(w, "<NextKeyMarker>%s</NextKeyMarker>", escaped(keys[len(keys)-1]))
	}
	for _, k := range keys {
		for i := len(s.objects[k]) - 1; i >= 0; i-- {
			v, tag := s.objects[k][i], "Version"
			if v.marker {
				tag = "DeleteMarker"
			}
			fmt.Fprintf(w, "<%s><Key>%s</Key><VersionId>%s</VersionId><IsLatest>%t</IsLatest><LastModified>%s</LastModified><Size>%d</Size></%s>",
				tag, escaped(k), v.id, i == len(s.objects[k])-1, s3Time(v.at), len(v.data), tag)
		}
	}
	fmt.Fprint(w, "</ListVersionsResult>")
}

// checksums compares the checksum headers that the request names with the body.
func checksums(r *http.Request, body []byte) bool {
	sum := sha256.Sum256(body)
	want := map[string]string{
		"x-amz-checksum-sha256": base64.StdEncoding.EncodeToString(sum[:]),
		"x-amz-checksum-crc32c": base64.StdEncoding.EncodeToString(binary.BigEndian.AppendUint32(nil, crc32.Checksum(body, crc32.MakeTable(crc32.Castagnoli)))),
	}
	for name, is := range want {
		// A trailer is in r.Trailer once unchunk has read it.
		if got := r.Header.Get(name) + r.Trailer.Get(name); got != "" && got != is {
			return false
		}
	}
	return true
}

// unchunk takes the body of the client's streaming form apart: chunks, then
// trailers, which go into r.Trailer.
func unchunk(r *http.Request, body []byte) ([]byte, error) {
	if !strings.HasPrefix(r.Header.Get("x-amz-content-sha256"), "STREAMING-") {
		return body, nil
	}
	var out []byte
	r.Trailer = http.Header{}
	for {
		line, rest, ok := bytes.Cut(body, []byte("\r\n"))
		size, _, _ := strings.Cut(string(line), ";")
		n, err := strconv.ParseInt(size, 16, 64)
		if !ok || err != nil || n < 0 || n > int64(len(rest)) {
			return nil, fmt.Errorf("not a chunk")
		}
		if n == 0 {
			for _, l := range strings.Split(string(rest), "\n") {
				if name, value, ok := strings.Cut(strings.TrimSpace(l), ":"); ok {
					r.Trailer.Set(name, value)
				}
			}
			return out, nil
		}
		out = append(out, rest[:n]...)
		body = bytes.TrimPrefix(rest[n:], []byte("\r\n"))
	}
}

// signed checks Signature Version 4 of the headers. It gives the error code, or "".
func (s *S3) signed(r *http.Request, body []byte) string {
	auth, ok := strings.CutPrefix(r.Header.Get("Authorization"), "AWS4-HMAC-SHA256 ")
	if !ok {
		return "AccessDenied"
	}
	field := map[string]string{}
	for _, p := range strings.Split(auth, ",") {
		k, v, _ := strings.Cut(strings.TrimSpace(p), "=")
		field[k] = v
	}
	id, scope, _ := strings.Cut(field["Credential"], "/")
	if id != s.KeyID {
		return "InvalidAccessKeyId"
	}
	date, _, _ := strings.Cut(scope, "/")
	payload := r.Header.Get("x-amz-content-sha256")
	if len(payload) == 2*sha256.Size {
		sum := sha256.Sum256(body)
		if payload != hex.EncodeToString(sum[:]) {
			return "XAmzContentSHA256Mismatch"
		}
	}
	var headers strings.Builder
	for _, name := range strings.Split(field["SignedHeaders"], ";") {
		value := strings.Join(r.Header.Values(name), ",")
		switch name {
		case "host":
			value = r.Host
		case "content-length":
			value = strconv.FormatInt(r.ContentLength, 10)
		}
		headers.WriteString(name + ":" + strings.TrimSpace(value) + "\n")
	}
	path, _, _ := strings.Cut(r.RequestURI, "?")
	query := strings.ReplaceAll(r.URL.Query().Encode(), "+", "%20")
	canonical := strings.Join([]string{r.Method, path, query, headers.String(), field["SignedHeaders"], payload}, "\n")
	sum := sha256.Sum256([]byte(canonical))
	key := []byte("AWS4" + s.Secret)
	mac := func(data string) []byte {
		h := hmac.New(sha256.New, key)
		h.Write([]byte(data))
		return h.Sum(nil)
	}
	for _, part := range []string{date, s3Region, "s3", "aws4_request"} {
		key = mac(part)
	}
	want := hex.EncodeToString(mac("AWS4-HMAC-SHA256\n" + r.Header.Get("x-amz-date") + "\n" + scope + "\n" + hex.EncodeToString(sum[:])))
	if !hmac.Equal([]byte(want), []byte(field["Signature"])) {
		return "SignatureDoesNotMatch"
	}
	return ""
}
