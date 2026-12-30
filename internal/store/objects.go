package store

// The files that never change (servers.md, "Object storage"): contents, the
// records of removals and the files of snapshots, in the data directory or in a
// bucket.

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"

	"github.com/this-is-not-engineering/talea/internal/db"
)

// Objects stores immutable files. A name is never used for other bytes.
type Objects interface {
	// Put stores the file under name. sum is the SHA-256 of the stored bytes.
	// The directory takes the file away.
	Put(ctx context.Context, name string, f *os.File, size int64, sum [32]byte) error
	// Get returns n bytes from off; n < 0 means up to the end. A missing name is fs.ErrNotExist.
	Get(ctx context.Context, name string, off, n int64) (io.ReadCloser, error)
	// Delete removes the file. all also removes old versions that the bucket keeps.
	Delete(ctx context.Context, name string, all bool) error
	// List calls each for every file whose name begins with prefix.
	List(ctx context.Context, prefix string, each func(name string, size int64, modified time.Time) error) error
}

// dirObjects is the files below data_dir.
type dirObjects struct{ s *Store }

func (d dirObjects) path(name string) string { return filepath.Join(d.s.dir, filepath.FromSlash(name)) }

func (d dirObjects) Put(_ context.Context, name string, f *os.File, _ int64, _ [32]byte) error {
	to := d.path(name)
	if err := d.s.mkdir(filepath.Dir(to)); err != nil {
		return disk(err)
	}
	if err := errors.Join(f.Sync(), os.Rename(f.Name(), to)); err != nil {
		return disk(err)
	}
	return disk(syncDir(filepath.Dir(to)))
}

func (d dirObjects) Get(_ context.Context, name string, off, n int64) (io.ReadCloser, error) {
	f, err := os.Open(d.path(name))
	if err != nil {
		return nil, disk(err)
	}
	if _, err := f.Seek(off, io.SeekStart); err != nil {
		f.Close()
		return nil, disk(err)
	}
	if n < 0 {
		return f, nil
	}
	return struct {
		io.Reader
		io.Closer
	}{io.LimitReader(f, n), f}, nil
}

func (d dirObjects) Delete(_ context.Context, name string, _ bool) error {
	if err := os.Remove(d.path(name)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return disk(err)
	}
	return nil
}

func (d dirObjects) List(ctx context.Context, prefix string, each func(string, int64, time.Time) error) error {
	root := prefix
	if !strings.HasSuffix(root, "/") {
		root = path.Dir(root)
	}
	err := filepath.WalkDir(d.path(root), func(p string, e fs.DirEntry, err error) error {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil || e.IsDir() {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		rel, err := filepath.Rel(d.s.dir, p)
		if err != nil {
			return err
		}
		name := filepath.ToSlash(rel)
		if !strings.HasPrefix(name, prefix) {
			return nil
		}
		info, err := e.Info()
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		return each(name, info.Size(), info.ModTime())
	})
	return disk(err)
}

// BucketConfig is the value of "contents" for a bucket.
type BucketConfig struct {
	Endpoint string `json:"endpoint"`
	Region   string `json:"region"`
	Bucket   string `json:"bucket"`
	Prefix   string `json:"prefix"`
}

// ParseContents reads the setting "contents": "disk" gives nil.
func ParseContents(raw []byte) (*BucketConfig, error) {
	if string(bytes.TrimSpace(raw)) == `"disk"` {
		return nil, nil
	}
	var c BucketConfig
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if err := d.Decode(&c); err != nil {
		return nil, fmt.Errorf(`contents is "disk" or a bucket: %w`, err)
	}
	u, err := url.Parse(c.Endpoint)
	switch {
	// The credentials are not in the file: an address with a password is refused.
	case err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || strings.Trim(u.Path, "/") != "":
		return nil, errors.New("contents: endpoint is an http or https URL of a host, without a path, a query or a password")
	case u.Scheme != "https" && !(u.Scheme == "http" && loopback(u.Hostname())):
		return nil, errors.New("contents: endpoint is https; http is only for a loopback address")
	case c.Bucket == "":
		return nil, errors.New("contents: bucket is missing")
	}
	if c.Prefix = strings.Trim(c.Prefix, "/"); c.Prefix != "" {
		c.Prefix += "/"
	}
	return &c, nil
}

func loopback(host string) bool {
	a, err := netip.ParseAddr(host)
	return host == "localhost" || err == nil && a.IsLoopback()
}

// The sizes and times of a bucket. Variables only for the tests.
var (
	singlePut     int64 = 5 << 30 // above it, which only a pack can be, parts
	partSize      int64 = 64 << 20
	bucketTries         = 5
	bucketWithin        = time.Minute
	bucketPause         = 200 * time.Millisecond // doubles with each try
	headerTimeout       = time.Minute            // for the answer of the bucket to begin
	idleTimeout         = time.Minute            // for the next bytes of a body
)

var errStalled = errors.New("nothing moved for too long")

// idleCut cuts a request of which no byte of a body moves for idleTimeout. The
// header timeout ends where the answer begins, and others wait for a body.
type idleCut struct{ http.RoundTripper }

func (c idleCut) RoundTrip(r *http.Request) (*http.Response, error) {
	ctx, cancel := context.WithCancelCause(r.Context())
	r = r.WithContext(ctx)
	// The time between two reads of the body is the time of a write.
	var send *time.Timer
	if r.Body != nil && r.Body != http.NoBody {
		send = time.AfterFunc(idleTimeout, func() { cancel(errStalled) })
		r.Body = &sentBody{r.Body, send}
	}
	res, err := c.RoundTripper.RoundTrip(r)
	if send != nil {
		send.Stop()
	}
	if err != nil {
		if context.Cause(ctx) == errStalled {
			err = errStalled
		}
		cancel(nil)
		return nil, err
	}
	// Only while a read runs: a slow reader of ours is not the bucket's fault.
	t := time.AfterFunc(idleTimeout, func() { cancel(errStalled) })
	t.Stop()
	res.Body = &answerBody{res.Body, ctx, cancel, t}
	return res, nil
}

type sentBody struct {
	io.ReadCloser
	t *time.Timer
}

func (b *sentBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if err != nil {
		b.t.Stop()
	} else {
		b.t.Reset(idleTimeout)
	}
	return n, err
}

type answerBody struct {
	io.ReadCloser
	ctx    context.Context
	cancel context.CancelCauseFunc
	t      *time.Timer
}

func (b *answerBody) Read(p []byte) (int, error) {
	b.t.Reset(idleTimeout)
	n, err := b.ReadCloser.Read(p)
	b.t.Stop()
	if err != nil && err != io.EOF && context.Cause(b.ctx) == errStalled {
		err = errStalled
	}
	return n, err
}

func (b *answerBody) Close() error {
	err := b.ReadCloser.Close()
	b.cancel(nil)
	return err
}

// Bucket is Objects in S3-compatible storage.
type Bucket struct {
	c      *minio.Client
	name   string
	prefix string
}

// OpenBucket opens the bucket. The credentials come from the usual places:
// AWS_ACCESS_KEY_ID and AWS_SECRET_ACCESS_KEY, a web identity file, or the
// metadata service of the machine.
func OpenBucket(cfg BucketConfig) (*Bucket, error) {
	u, err := url.Parse(cfg.Endpoint)
	if err != nil {
		return nil, fmt.Errorf("contents: endpoint: %w", err)
	}
	creds := credentials.NewChainCredentials([]credentials.Provider{&credentials.EnvAWS{}, &credentials.IAM{}})
	// Without any the client would ask without a signature.
	if v, err := creds.GetWithContext(nil); err != nil || v.AccessKeyID == "" {
		return nil, errors.New("contents: no credentials for the bucket: set AWS_ACCESS_KEY_ID and AWS_SECRET_ACCESS_KEY, or give this machine a role")
	}
	secure := u.Scheme == "https"
	transport, err := minio.DefaultTransport(secure)
	if err != nil {
		return nil, err
	}
	transport.ResponseHeaderTimeout = headerTimeout
	transport.DialContext = (&net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}).DialContext
	c, err := minio.New(u.Host, &minio.Options{Creds: creds, Secure: secure, Region: cfg.Region, Transport: idleCut{transport},
		TrailingHeaders: true, MaxRetries: 1}) // the tries are ours: retry
	if err != nil {
		return nil, fmt.Errorf("contents: %w", err)
	}
	return &Bucket{c: c, name: cfg.Bucket, prefix: cfg.Prefix}, nil
}

var errorCode = regexp.MustCompile(`^[A-Za-z0-9]{1,64}$`)

// fail is the error of one request. It holds what we chose of the answer: a
// server may repeat the key id and the signature of a request in its message.
func fail(op, name string, err error) error {
	r := minio.ToErrorResponse(err)
	switch {
	case err == nil:
		return nil
	case r.StatusCode == 404 && (r.Code == "NoSuchKey" || r.Code == "NoSuchVersion"):
		return fmt.Errorf("the bucket: %s %s: %w", op, name, fs.ErrNotExist)
	case r.StatusCode != 0 || r.Code != "":
		code := r.Code
		if !errorCode.MatchString(code) {
			code = ""
		}
		return fmt.Errorf("%w: the bucket: %s %s: HTTP %d %s", db.ErrUnavailable, op, name, r.StatusCode, code)
	}
	var ue *url.Error
	if errors.As(err, &ue) {
		err = ue.Err // without the address
	}
	return fmt.Errorf("%w: the bucket: %s %s: %w", db.ErrUnavailable, op, name, err)
}

// retry runs f again after an answer 409, 429 or 5xx and after a lost
// connection, a few times within a minute. A file that is not there is none of
// these, also when the error no longer has the answer.
func retry(ctx context.Context, f func() error) error {
	start, pause := time.Now(), bucketPause
	for try := 1; ; try++ {
		err := f()
		r := minio.ToErrorResponse(err)
		again := !errors.Is(err, fs.ErrNotExist) &&
			(r.StatusCode == 0 || r.StatusCode >= 500 && r.StatusCode != http.StatusNotImplemented || r.StatusCode == 409 || r.StatusCode == 429)
		if err == nil || !again || try >= bucketTries || time.Since(start) > bucketWithin || ctx.Err() != nil {
			return err
		}
		select {
		case <-ctx.Done():
			return err
		case <-time.After(pause):
		}
		pause *= 2
	}
}

// Put sends the file. The bucket compares the SHA-256 and refuses damaged
// bytes. Nothing depends on the condition: a store that ignores it is no danger.
func (b *Bucket) Put(ctx context.Context, name string, f *os.File, size int64, sum [32]byte) error {
	o := minio.PutObjectOptions{DisableContentSha256: true}
	if size <= singlePut {
		o.DisableMultipart = true
		o.UserMetadata = map[string]string{"x-amz-checksum-sha256": base64.StdEncoding.EncodeToString(sum[:])}
		o.SetMatchETagExcept("*")
	} else {
		o.PartSize = uint64(partSize) // the client checks each part
	}
	err := retry(ctx, func() error {
		// The client closes a reader that it can close.
		_, err := b.c.PutObject(ctx, b.name, b.prefix+name, io.NewSectionReader(f, 0, size), size, o)
		return err
	})
	// The name exists: its bytes are these, so an earlier try of ours arrived.
	if minio.ToErrorResponse(err).StatusCode == 412 {
		return nil
	}
	return fail("put", name, err)
}

func (b *Bucket) Get(ctx context.Context, name string, off, n int64) (io.ReadCloser, error) {
	if n == 0 {
		return io.NopCloser(strings.NewReader("")), nil
	}
	var o minio.GetObjectOptions
	var err error
	switch {
	case n > 0:
		err = o.SetRange(off, off+n-1)
	case off > 0:
		err = o.SetRange(off, 0)
	}
	if err != nil {
		return nil, fail("get", name, err)
	}
	return b.get(ctx, name, o)
}

// version is Get of one version that the bucket keeps.
func (b *Bucket) version(ctx context.Context, name, id string) (io.ReadCloser, error) {
	return b.get(ctx, name, minio.GetObjectOptions{VersionID: id})
}

func (b *Bucket) get(ctx context.Context, name string, o minio.GetObjectOptions) (io.ReadCloser, error) {
	var body io.ReadCloser
	err := retry(ctx, func() (err error) {
		body, _, _, err = minio.Core{Client: b.c}.GetObject(ctx, b.name, b.prefix+name, o)
		return err
	})
	if err != nil {
		return nil, fail("get", name, err)
	}
	return body, nil
}

func (b *Bucket) Delete(ctx context.Context, name string, all bool) error {
	if !all {
		return fail("delete", name, retry(ctx, func() error {
			return b.c.RemoveObject(ctx, b.name, b.prefix+name, minio.RemoveObjectOptions{})
		}))
	}
	return b.versions(ctx, name, func(all []minio.ObjectInfo) []minio.ObjectInfo {
		var out []minio.ObjectInfo
		for _, o := range all {
			if o.Key == b.prefix+name {
				out = append(out, o)
			}
		}
		return out
	})
}

// wipe deletes every version of every name below prefix.
func (b *Bucket) wipe(ctx context.Context, prefix string) error {
	return b.versions(ctx, prefix, func(all []minio.ObjectInfo) []minio.ObjectInfo { return all })
}

// wipeDeleted deletes, of the names below prefix that were deleted, the
// versions that holds picks: a removal needs those that have the removed text.
// The others stay as long as the bucket keeps them: a backup from before their
// deletion may name them. A delete marker goes with the last of its versions.
func (b *Bucket) wipeDeleted(ctx context.Context, prefix string,
	holds func(name string, open func() (io.ReadCloser, error)) (bool, error)) error {
	var bad error
	err := b.versions(ctx, prefix, func(all []minio.ObjectInfo) []minio.ObjectInfo {
		gone, stays := map[string]bool{}, map[string]bool{}
		for _, o := range all {
			if o.IsLatest && o.IsDeleteMarker {
				gone[o.Key] = true
			}
		}
		var out []minio.ObjectInfo
		for _, o := range all {
			if !gone[o.Key] || o.IsDeleteMarker {
				continue
			}
			name := strings.TrimPrefix(o.Key, b.prefix)
			ok, err := holds(name, func() (io.ReadCloser, error) { return b.version(ctx, name, o.VersionID) })
			if errors.Is(err, fs.ErrNotExist) {
				continue // the bucket let it go meanwhile
			}
			if err != nil {
				bad = err
				return nil
			}
			if ok {
				out = append(out, o)
			} else {
				stays[o.Key] = true
			}
		}
		for _, o := range all {
			if gone[o.Key] && o.IsDeleteMarker && !stays[o.Key] {
				out = append(out, o)
			}
		}
		return out
	})
	return errors.Join(bad, err)
}

// versions deletes the versions that choose picks of those below prefix. A
// service that does not implement versions (501, as R2 and Garage) has only the
// objects themselves.
func (b *Bucket) versions(ctx context.Context, prefix string, choose func([]minio.ObjectInfo) []minio.ObjectInfo) error {
	var found []minio.ObjectInfo
	list := func(versions bool) error {
		return retry(ctx, func() error {
			found = nil
			one, stop := context.WithCancel(ctx)
			defer stop()
			for o := range b.c.ListObjects(one, b.name, minio.ListObjectsOptions{Prefix: b.prefix + prefix, Recursive: true, WithVersions: versions}) {
				if o.Err != nil {
					return o.Err
				}
				found = append(found, o)
			}
			return ctx.Err()
		})
	}
	err := list(true)
	if minio.ToErrorResponse(err).StatusCode == http.StatusNotImplemented {
		err = list(false)
	}
	if err != nil {
		return fail("list", prefix, err)
	}
	for _, o := range choose(found) {
		if err := retry(ctx, func() error {
			return b.c.RemoveObject(ctx, b.name, o.Key, minio.RemoveObjectOptions{VersionID: o.VersionID})
		}); err != nil {
			return fail("delete", strings.TrimPrefix(o.Key, b.prefix), err)
		}
	}
	return nil
}

func (b *Bucket) List(ctx context.Context, prefix string, each func(string, int64, time.Time) error) error {
	one, stop := context.WithCancel(ctx)
	defer stop()
	for o := range b.c.ListObjects(one, b.name, minio.ListObjectsOptions{Prefix: b.prefix + prefix, Recursive: true}) {
		if o.Err != nil {
			return fail("list", prefix, o.Err)
		}
		if err := each(strings.TrimPrefix(o.Key, b.prefix), o.Size, o.LastModified); err != nil {
			return err
		}
	}
	return ctx.Err()
}

// wipeBut is wipe for every name below prefix that keep does not pick. keep
// comes after the list: a row that was written meanwhile keeps its file.
func (b *Bucket) wipeBut(ctx context.Context, prefix string, keep func() (func(name string) bool, error)) error {
	var bad error
	err := b.versions(ctx, prefix, func(all []minio.ObjectInfo) []minio.ObjectInfo {
		kept, err := keep()
		if err != nil {
			bad = err
			return nil
		}
		return slices.DeleteFunc(all, func(o minio.ObjectInfo) bool { return kept(strings.TrimPrefix(o.Key, b.prefix)) })
	})
	return errors.Join(bad, err)
}

// copy is a copy inside the bucket, for the split of a pool.
func (b *Bucket) copy(ctx context.Context, from, to string) error {
	return fail("copy", from, retry(ctx, func() error {
		_, err := b.c.CopyObject(ctx, minio.CopyDestOptions{Bucket: b.name, Object: b.prefix + to},
			minio.CopySrcOptions{Bucket: b.name, Object: b.prefix + from})
		return err
	}))
}
