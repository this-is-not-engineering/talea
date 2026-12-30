package store

import (
	"context"
	"crypto/sha256"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/this-is-not-engineering/talea/internal/db"
	"github.com/this-is-not-engineering/talea/internal/taltest"
)

// quick makes the tries of the bucket fast.
func quick(t *testing.T) {
	pause := bucketPause
	bucketPause = time.Millisecond
	t.Cleanup(func() { bucketPause = pause })
}

func openTestBucket(t *testing.T, fake *taltest.S3) *Bucket {
	t.Helper()
	cfg, err := ParseContents([]byte(fake.Contents("main")))
	if err != nil {
		t.Fatal(err)
	}
	b, err := OpenBucket(*cfg)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func putBytes(ctx context.Context, t *testing.T, o Objects, name, data string) error {
	t.Helper()
	f, err := os.CreateTemp(t.TempDir(), "put-*")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.WriteString(data); err != nil {
		t.Fatal(err)
	}
	return o.Put(ctx, name, f, int64(len(data)), sha256.Sum256([]byte(data)))
}

func getBytes(ctx context.Context, o Objects, name string, off, n int64) (string, error) {
	r, err := o.Get(ctx, name, off, n)
	if err != nil {
		return "", err
	}
	defer r.Close()
	b, err := io.ReadAll(r)
	return string(b), err
}

// Design test 20: the same calls against the directory and an S3 server.
func TestObjects(t *testing.T) {
	quick(t)
	for _, kind := range []string{"directory", "bucket"} {
		t.Run(kind, func(t *testing.T) {
			ctx := t.Context()
			var o Objects
			if kind == "directory" {
				o = dirObjects{New(nil, t.TempDir())}
			} else {
				o = openTestBucket(t, taltest.NewS3(t))
			}
			if _, err := getBytes(ctx, o, "contents/p/aa/one", 0, -1); !errors.Is(err, fs.ErrNotExist) {
				t.Fatalf("a missing name: %v", err)
			}
			for name, data := range map[string]string{"contents/p/aa/one": "0123456789", "contents/p/bb/two": "", "contents/p/cc/three": "3", "contents/q/dd/four": "4444"} {
				if err := putBytes(ctx, t, o, name, data); err != nil {
					t.Fatalf("put %s: %v", name, err)
				}
			}
			for _, c := range []struct {
				off, n int64
				want   string
			}{{0, -1, "0123456789"}, {3, -1, "3456789"}, {0, 1, "0"}, {2, 3, "234"}, {4, 0, ""}} {
				if got, err := getBytes(ctx, o, "contents/p/aa/one", c.off, c.n); err != nil || got != c.want {
					t.Fatalf("get %d %d: %q %v", c.off, c.n, got, err)
				}
			}
			list := func(prefix string) (out []string) {
				if err := o.List(ctx, prefix, func(name string, size int64, modified time.Time) error {
					if time.Since(modified) > time.Minute || size < 0 {
						t.Errorf("%s: size %d, changed %v", name, size, modified)
					}
					out = append(out, name)
					return nil
				}); err != nil {
					t.Fatal(err)
				}
				slices.Sort(out)
				return out
			}
			if got := list("contents/p/"); !slices.Equal(got, []string{"contents/p/aa/one", "contents/p/bb/two", "contents/p/cc/three"}) {
				t.Fatalf("list: %v", got)
			}
			if got := list("git/"); got != nil {
				t.Fatalf("list of nothing: %v", got)
			}
			for _, all := range []bool{false, true} {
				name := list("contents/p/")[0]
				if err := o.Delete(ctx, name, all); err != nil {
					t.Fatal(err)
				}
				if err := o.Delete(ctx, name, all); err != nil {
					t.Fatalf("a second delete: %v", err)
				}
			}
			if got := list("contents/"); !slices.Equal(got, []string{"contents/p/cc/three", "contents/q/dd/four"}) {
				t.Fatalf("after the deletes: %v", got)
			}
		})
	}
}

func TestBucketFaults(t *testing.T) {
	quick(t)
	ctx := t.Context()
	fake := taltest.NewS3(t)
	b := openTestBucket(t, fake)
	const name, key = "contents/p/aa/one", "main/contents/p/aa/one"
	data := strings.Repeat("talea ", 1000)

	// An answer that is lost after the write: the next try finds the name.
	fake.Fail(taltest.S3Fault{Method: http.MethodPut, Lose: true, Times: 1})
	if err := putBytes(ctx, t, b, name, data); err != nil {
		t.Fatalf("a lost answer: %v", err)
	}
	if got := string(fake.Data(key)); got != data || fake.Requests(http.MethodPut, name) != 2 {
		t.Fatalf("after a lost answer: %d bytes, %d requests", len(got), fake.Requests(http.MethodPut, name))
	}
	// The condition: a name that is there keeps its bytes.
	if err := putBytes(ctx, t, b, name, "other"); err != nil || string(fake.Data(key)) != data {
		t.Fatalf("a second put: %v", err)
	}
	for _, status := range []int{409, 500, 503} {
		fake.Fail(taltest.S3Fault{Status: status, Times: 2})
		if err := putBytes(ctx, t, b, name+"x", data); err != nil {
			t.Fatalf("two answers %d: %v", status, err)
		}
		fake.Set("main/"+name+"x", nil, 0)
	}

	// A bucket that keeps failing: unavailable, and no secret in the error.
	// One that gives up soon, for the answer that does not come. The others keep
	// the usual time: a loaded machine is slow.
	header := headerTimeout
	headerTimeout = 100 * time.Millisecond
	slow := openTestBucket(t, fake)
	headerTimeout = header
	for _, f := range []taltest.S3Fault{{Status: 500, Times: -1}, {Status: 403, Times: -1}, {Delay: time.Second, Times: -1}} {
		b := b
		if f.Delay > 0 {
			b = slow
		}
		fake.Fail(f)
		err := putBytes(ctx, t, b, "contents/p/bb/two", data)
		_, gerr := getBytes(ctx, b, name, 0, -1)
		derr := b.Delete(ctx, name, true)
		lerr := b.List(ctx, "contents/", func(string, int64, time.Time) error { return nil })
		for _, err := range []error{err, gerr, derr, lerr} {
			if !errors.Is(err, db.ErrUnavailable) {
				t.Fatalf("%+v: %v", f, err)
			}
			if s := err.Error(); strings.Contains(s, fake.KeyID) || strings.Contains(s, fake.Secret) {
				t.Fatalf("a credential in an error: %s", s)
			}
		}
		fake.Heal()
	}

	// A cut answer is an error for whoever reads it.
	fake.Fail(taltest.S3Fault{Method: http.MethodGet, Cut: true, Times: 1})
	if got, err := getBytes(ctx, b, name, 0, -1); err == nil {
		t.Fatalf("a cut answer read %d of %d bytes without an error", len(got), len(data))
	}

	// The server checks the signature: another secret is refused.
	t.Setenv("AWS_SECRET_ACCESS_KEY", fake.Secret+"x")
	wrong := openTestBucket(t, fake)
	err := putBytes(ctx, t, wrong, "contents/p/cc/three", data)
	if err == nil || !strings.Contains(err.Error(), "SignatureDoesNotMatch") || strings.Contains(err.Error(), fake.KeyID) {
		t.Fatalf("a wrong secret: %v", err)
	}

	// Damaged bytes are refused by the checksum.
	t.Setenv("AWS_SECRET_ACCESS_KEY", fake.Secret)
	f, err := os.Create(filepath.Join(t.TempDir(), "f"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	f.WriteString("damaged")
	if err := b.Put(ctx, "contents/p/dd/four", f, 7, sha256.Sum256([]byte("meant"))); err == nil || fake.Data("main/contents/p/dd/four") != nil {
		t.Fatalf("a wrong checksum: %v", err)
	}
}

// A file above the limit of one request goes in parts.
func TestBucketParts(t *testing.T) {
	quick(t)
	single, part := singlePut, partSize
	singlePut, partSize = 6<<20, 5<<20
	t.Cleanup(func() { singlePut, partSize = single, part })
	ctx := t.Context()
	fake := taltest.NewS3(t)
	b := openTestBucket(t, fake)
	data := strings.Repeat("0123456789abcdef", 11<<16) // 11 MiB
	if err := putBytes(ctx, t, b, "git/r/0/pack", data); err != nil {
		t.Fatal(err)
	}
	if got := string(fake.Data("main/git/r/0/pack")); got != data {
		t.Fatalf("parts: %d of %d bytes", len(got), len(data))
	}
	if n := fake.Requests(http.MethodPut, "git/r/0/pack"); n != 3 {
		t.Fatalf("%d parts, want 3", n)
	}
}

func TestParseContents(t *testing.T) {
	if c, err := ParseContents([]byte(`"disk"`)); c != nil || err != nil {
		t.Fatal(c, err)
	}
	for _, ok := range []string{`{"endpoint":"https://s3.example.com","bucket":"b","prefix":"/a/"}`, `{"endpoint":"http://127.0.0.1:9000","bucket":"b"}`} {
		if _, err := ParseContents([]byte(ok)); err != nil {
			t.Errorf("%s: %v", ok, err)
		}
	}
	for _, bad := range []string{`"bucket"`, `{}`, `{"endpoint":"https://s3.example.com"}`, `{"endpoint":"http://s3.example.com","bucket":"b"}`,
		`{"endpoint":"https://ana:x@s3.example.com","bucket":"b"}`, `{"endpoint":"https://s3.example.com/path","bucket":"b"}`,
		`{"endpoint":"https://s3.example.com","bucket":"b","secret":"x"}`} {
		if _, err := ParseContents([]byte(bad)); err == nil {
			t.Errorf("%s was taken", bad)
		}
	}
}
