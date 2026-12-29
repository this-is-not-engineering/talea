package gitcopy

import (
	"bufio"
	"bytes"
	"compress/zlib"
	"context"
	"crypto/sha1"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"

	"github.com/this-is-not-engineering/talea/internal/format"
)

// Add puts one object into the pack that is being written and returns its git
// id. kind is "blob", "tree", "commit" or "tag", and r has exactly size bytes.
// An object that is in the pack already is not added again.
// It is for one goroutine.
type Add func(kind string, size int64, r io.Reader) (format.GitID, error)

// The numbers of the object types in a pack.
var packTypes = map[string]byte{"commit": 1, "tree": 2, "blob": 3, "tag": 4}

// WritePack writes into the git copy at gitDir, as one pack, the objects that
// fill adds. The pack is there completely or not at all, and no loose object is
// made. If fill adds nothing or fails, the copy is not touched.
func WritePack(ctx context.Context, gitDir string, fill func(Add) error) error {
	return writePack(ctx, gitDir, []string{"index-pack", "--stdin", "--fix-thin"}, fill)
}

func writePack(ctx context.Context, gitDir string, args []string, fill func(Add) error) error {
	// The header holds the number of objects, so the objects wait in a file.
	// A name with tmp_ is one that the repack job deletes after a crash.
	f, err := os.CreateTemp(filepath.Join(gitDir, "objects", "pack"), "tmp_tal_*")
	if err != nil {
		return unavailable(err)
	}
	defer func() {
		f.Close()
		os.Remove(f.Name())
	}()

	seen := map[format.GitID]bool{}
	var end int64 // of the last whole object
	z := zlib.NewWriter(nil)
	add := func(kind string, size int64, r io.Reader) (id format.GitID, err error) {
		typ, ok := packTypes[kind]
		if !ok || size < 0 {
			return id, fmt.Errorf("%w: no git object of type %q with %d bytes", format.ErrInvalid, kind, size)
		}
		defer func() {
			// Take back what was written of a failed or repeated object.
			if err != nil || seen[id] {
				err = errors.Join(err, f.Truncate(end))
				_, serr := f.Seek(end, io.SeekStart)
				err = errors.Join(err, serr)
				return
			}
			seen[id] = true
			end, err = f.Seek(0, io.SeekCurrent)
		}()
		// Type and size: 4 bits of the size in the first byte, then 7 in each.
		var hdr []byte
		c, rest := typ<<4|byte(size&15), size>>4
		for rest > 0 {
			hdr = append(hdr, c|0x80)
			c, rest = byte(rest&0x7f), rest>>7
		}
		if _, err := f.Write(append(hdr, c)); err != nil {
			return id, unavailable(err)
		}
		sum := sha1.New()
		sum.Write([]byte(kind + " " + strconv.FormatInt(size, 10) + "\x00"))
		w := bufio.NewWriter(f)
		z.Reset(w)
		n, err := io.Copy(io.MultiWriter(z, sum), r)
		if err != nil {
			return id, err
		}
		if n != size {
			return id, fmt.Errorf("%w: %d bytes were announced, %d came", format.ErrInvalid, size, n)
		}
		if err := errors.Join(z.Close(), w.Flush()); err != nil {
			return id, unavailable(err)
		}
		return format.GitID(sum.Sum(nil)), nil
	}
	if err := fill(add); err != nil {
		return err
	}
	if len(seen) == 0 {
		return nil
	}

	hdr := binary.BigEndian.AppendUint32([]byte("PACK\x00\x00\x00\x02"), uint32(len(seen)))
	sum := sha1.New()
	sum.Write(hdr)
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return unavailable(err)
	}
	if _, err := io.Copy(sum, f); err != nil {
		return unavailable(err)
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return unavailable(err)
	}
	return Run(ctx, Command{
		GitDir: gitDir, Args: args,
		Stdin: io.MultiReader(bytes.NewReader(hdr), f, bytes.NewReader(sum.Sum(nil))),
	})
}
