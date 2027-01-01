package gitcopy

// The pack cache (servers.md, "Many reads of one repository"). git upload-pack
// starts the hook pack-objects in place of git pack-objects. For equal requests
// of a shallow or filtered fetch the server runs one git pack-objects, writes
// its pack to cache/packs and gives it to all who ask.

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/this-is-not-engineering/talea/internal/format"
	"github.com/this-is-not-engineering/talea/internal/internalpb"
)

const (
	packLife  = 5 * time.Minute // of an entry, after it is complete
	packPiece = 256 << 10       // of one message
)

var errNoRoom = errors.New("gitcopy: no room for the pack")

// packCache is the zero value until Hooks: then no run uses it.
type packCache struct {
	hook string // the link that git starts
	room int64  // bytes that all entries may have together
	life time.Duration

	mu      sync.Mutex
	runs    map[string]*packRun // by the secret name that only the hook of the run has
	entries map[[32]byte]*packEntry
	used    int64
}

// packRun is a run of upload-pack, whose hook may ask once.
type packRun struct {
	ctx  context.Context // ends with the run, a removal or a lost home
	repo format.RowID
	dir  string
}

// packEntry is one pack, complete or being made. The mutex of the cache guards it.
type packEntry struct {
	key     [32]byte
	repo    format.RowID
	path    string
	file    *os.File
	stop    context.CancelFunc // of its git
	changed chan struct{}      // closed, and made anew, when noRoom or done may have changed
	size    int64
	waiters int
	done    bool
	err     error // of a done entry
	noRoom  bool
	dropped bool // it is not in the cache any more
	expiry  *time.Timer
}

// packing gives what a run of upload-pack in dir needs to use the cache: further
// settings and variables. The caller calls done when the run has ended.
func (c *Copies) packing(ctx context.Context, repo format.RowID, dir string) (settings, env []string, done func()) {
	p := &c.packs
	sock, err := filepath.Rel(dir, c.push.sock)
	if p.hook == "" || err != nil {
		return nil, nil, func() {}
	}
	var b [32]byte
	rand.Read(b[:])
	id := hex.EncodeToString(b[:])
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.runs == nil {
		p.runs, p.entries = map[string]*packRun{}, map[[32]byte]*packEntry{}
	}
	p.runs[id] = &packRun{ctx: ctx, repo: repo, dir: dir}
	// Git gives the value to a shell.
	quoted := "'" + strings.ReplaceAll(p.hook, "'", `'\''`) + "'"
	return []string{"-c", "uploadpack.packObjectsHook=" + quoted},
		[]string{"TAL_RUN=" + id, "TAL_SOCK=" + sock}, func() {
			p.mu.Lock()
			defer p.mu.Unlock()
			delete(p.runs, id)
		}
}

var packFilter = regexp.MustCompile(`^--filter=(blob:none|blob:limit=[0-9]+|tree:[0-9]+)$`)

// worthCaching says whether args is, word for word, a list that upload-pack
// gives the hook for a shallow or a filtered fetch. The server runs no other.
func worthCaching(args []string) (yes bool) {
	if len(args) > 1 && args[0] == "--shallow-file" && args[1] == "" {
		args = args[2:]
	}
	if len(args) < 2 || args[0] != "pack-objects" || args[1] != "--revs" {
		return false
	}
	args = args[2:]
	stdout := false
	// In git's order; each but --stdout may be missing.
	for _, word := range []string{"--thin", "--stdout", "--shallow", "--progress", "--delta-base-offset", "--include-tag"} {
		if len(args) > 0 && args[0] == word {
			args = args[1:]
			stdout = stdout || word == "--stdout"
			yes = yes || word == "--shallow"
		}
	}
	if len(args) > 0 && packFilter.MatchString(args[0]) {
		args, yes = args[1:], true
	}
	return yes && stdout && len(args) == 0
}

// packKey names an entry: only equal requests share one.
func packKey(repo format.RowID, removalNo int64, args []string, input []byte) [32]byte {
	b := binary.BigEndian.AppendUint64(repo[:], uint64(removalNo))
	b = binary.BigEndian.AppendUint64(b, uint64(len(args)))
	for _, a := range args {
		b = append(binary.BigEndian.AppendUint64(b, uint64(len(a))), a...)
	}
	return sha256.Sum256(append(b, input...))
}

func (s hookService) PackObjects(in *internalpb.PackObjectsRequest, stream grpc.ServerStreamingServer[internalpb.PackObjectsResponse]) (err error) {
	c := s.c
	p := &c.packs
	p.mu.Lock()
	run := p.runs[in.RunId]
	delete(p.runs, in.RunId) // it works once
	p.mu.Unlock()
	if run == nil {
		return status.Error(codes.NotFound, "no such run")
	}
	// gRPC catches no panic: without this one fetch would end the server.
	defer func() {
		if x := recover(); x != nil {
			c.Log.Error("pack cache", "repo_id", run.repo.String(), "cause", fmt.Sprintf("panic: %v\n%s", x, debug.Stack()))
			err = status.Error(codes.Internal, "the run failed")
		}
	}()
	own := func() error {
		return stream.Send(&internalpb.PackObjectsResponse{Part: &internalpb.PackObjectsResponse_RunYourself{RunYourself: true}})
	}
	if !worthCaching(in.Args) {
		return own()
	}
	removalNo, err := c.Store.RemovalNo(run.ctx, run.repo)
	if err != nil {
		c.Log.Warn("pack cache", "repo_id", run.repo.String(), "cause", err.Error())
		return own()
	}
	e, f := c.joinPack(run, packKey(run.repo, removalNo, in.Args, in.Input), in.Args, in.Input)
	if e == nil {
		return own()
	}
	defer f.Close()
	defer p.leave(e)
	// Nothing goes out before the pack is complete: git pack-objects does not
	// make the same bytes twice, so who has got a part cannot make the rest.
	for {
		p.mu.Lock()
		done, noRoom, changed := e.done, e.noRoom, e.changed
		p.mu.Unlock()
		if noRoom {
			return own()
		}
		if done {
			break
		}
		select {
		case <-changed:
		case <-stream.Context().Done():
			return status.FromContextError(stream.Context().Err()).Err()
		case <-run.ctx.Done():
			return status.Error(codes.Aborted, "the run has ended")
		}
	}
	// A done entry does not change. A slow reader holds up nobody: each reads
	// the file for itself.
	if e.err != nil {
		return status.Error(codes.Aborted, "the pack could not be made")
	}
	buf := make([]byte, packPiece)
	for sent := int64(0); sent < e.size; {
		n, err := f.ReadAt(buf[:min(e.size-sent, packPiece)], sent)
		if n == 0 {
			return status.Error(codes.Aborted, err.Error())
		}
		if err := stream.Send(&internalpb.PackObjectsResponse{Part: &internalpb.PackObjectsResponse_Data{Data: buf[:n]}}); err != nil {
			return err
		}
		sent += int64(n)
	}
	return nil
}

// joinPack gives the entry of key and the caller's own handle on its file. It
// starts git for a new key. nil: there is no room, or no run to work for.
func (c *Copies) joinPack(run *packRun, key [32]byte, args []string, input []byte) (*packEntry, *os.File) {
	p := &c.packs
	p.mu.Lock()
	defer p.mu.Unlock()
	e := p.entries[key]
	if e == nil {
		if p.used >= p.room || run.ctx.Err() != nil {
			return nil, nil
		}
		path := filepath.Join(c.DataDir, "cache", "packs", hex.EncodeToString(key[:]))
		file, err := os.OpenFile(path, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
		if err != nil {
			c.Log.Warn("pack cache", "repo_id", run.repo.String(), "cause", err.Error())
			return nil, nil
		}
		ctx, stop := context.WithCancel(c.ctx)
		e = &packEntry{key: key, repo: run.repo, path: path, file: file, stop: stop, changed: make(chan struct{})}
		p.entries[key] = e
		// The copy waits for this git as for a run: it is not dropped, and
		// what a removal or a prune would delete stays.
		ctx, ended := c.running(ctx, run.repo, false)
		read := c.Reading(run.repo)
		dir := run.dir
		c.background(func() {
			defer ended()
			defer read()
			c.fillPack(ctx, e, dir, args, input)
		})
	}
	f, err := os.Open(e.path)
	if err != nil {
		c.Log.Warn("pack cache", "repo_id", run.repo.String(), "cause", err.Error())
		p.drop(e)
		return nil, nil
	}
	e.waiters++
	return e, f
}

// fillPack runs git for an entry, with the settings that upload-pack gives its
// own pack-objects.
func (c *Copies) fillPack(ctx context.Context, e *packEntry, dir string, args []string, input []byte) {
	// A removal that begins now ends it, as it ends the runs that wait.
	ctx, finished := c.Store.Serving(ctx, e.repo)
	defer finished()
	settings := uploadSettings[:len(uploadSettings)-1] // without the name of the command
	err := Run(ctx, Command{GitDir: dir, Args: slices.Concat(settings, args),
		Stdin: bytes.NewReader(input), Stdout: packWriter{&c.packs, e}, Timeout: runLimit})
	err = errors.Join(err, e.file.Close())

	p := &c.packs
	p.mu.Lock()
	defer p.mu.Unlock()
	e.stop()
	e.done, e.err = true, err
	e.wake()
	switch {
	case err == nil && !e.dropped:
		e.expiry = time.AfterFunc(p.life, func() {
			p.mu.Lock()
			defer p.mu.Unlock()
			p.drop(e)
		})
		return
	case err != nil && e.noRoom:
		c.Log.Warn("pack cache: no room", "repo_id", e.repo.String())
	case err != nil && !e.dropped:
		c.Log.Error("pack cache", "repo_id", e.repo.String(), "cause", err.Error())
	}
	p.drop(e)
}

// packWriter adds what git writes to the entry.
type packWriter struct {
	p *packCache
	e *packEntry
}

func (w packWriter) Write(b []byte) (int, error) {
	p, e, n := w.p, w.e, int64(len(b))
	p.mu.Lock()
	full := p.used+n > p.room
	if e.dropped || full {
		e.noRoom = !e.dropped
		e.wake()
		p.mu.Unlock()
		return 0, errNoRoom
	}
	p.used += n
	at := e.size
	p.mu.Unlock()
	wrote, err := e.file.WriteAt(b, at)
	p.mu.Lock()
	defer p.mu.Unlock()
	if e.dropped { // drop has given back e.size, not this
		p.used -= n
		return 0, errNoRoom
	}
	p.used -= n - int64(wrote)
	e.size += int64(wrote)
	if err != nil {
		e.noRoom = true
		e.wake()
	}
	return wrote, err
}

// wake tells the readers that the entry has changed. The mutex is held.
func (e *packEntry) wake() {
	close(e.changed)
	e.changed = make(chan struct{})
}

// drop takes an entry out of the cache and stops its git. A reader keeps its
// handle on the file. The mutex is held.
func (p *packCache) drop(e *packEntry) {
	if e.dropped {
		return
	}
	e.dropped = true
	delete(p.entries, e.key)
	p.used -= e.size
	e.stop()
	if e.expiry != nil {
		e.expiry.Stop()
	}
	os.Remove(e.path)
}

// leave ends one reader. Git stops when nobody waits for what it still makes.
func (p *packCache) leave(e *packEntry) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if e.waiters--; e.waiters == 0 && !e.done {
		p.drop(e)
	}
}

// forget drops every entry of a repository: a removal.
func (p *packCache) forget(repo format.RowID) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, e := range p.entries {
		if e.repo == repo {
			p.drop(e)
		}
	}
}
