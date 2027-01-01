package store

import (
	"bytes"
	"cmp"
	"context"
	"database/sql"
	"encoding/binary"
	"errors"
	"fmt"
	"slices"

	"github.com/this-is-not-engineering/talea/internal/access"
	"github.com/this-is-not-engineering/talea/internal/format"
)

// The limits of the column trees.data.
const (
	fullAlways  = 1024 // a list of at most so many bytes is stored whole
	maxBases    = 31
	maxReadTree = 64
)

// trees.data is a list of entries in the order of the names. It is ours and not
// hashed. With a base it has only the entries that differ, and mode 0 removes.
func appendEntry(b []byte, e format.Entry) []byte {
	b = binary.AppendUvarint(b, uint64(len(e.Name)))
	b = append(append(b, e.Name...), byte(e.Mode))
	if e.Mode == format.ModeDeleted {
		return b
	}
	if e.Mode != format.ModeSubmodule {
		b = append(b, e.ID[:]...)
	}
	if e.Mode < format.ModeSubmodule {
		b = binary.AppendUvarint(b, e.Size)
	}
	return append(b, e.Git[:]...)
}

// encodeEntries never gives nil, which would be NULL in the database.
func encodeEntries(entries []format.Entry) []byte {
	b := []byte{}
	for _, e := range entries {
		b = appendEntry(b, e)
	}
	return b
}

func damagedTree() error {
	return fmt.Errorf("%w: the list of a tree cannot be read", format.ErrDamaged)
}

func decodeEntries(b []byte) ([]format.Entry, error) {
	var out []format.Entry
	bad := false
	take := func(n uint64) []byte {
		if bad || n > uint64(len(b)) {
			bad = true
			return nil
		}
		part := b[:n:n]
		b = b[n:]
		return part
	}
	number := func() uint64 {
		v, n := binary.Uvarint(b)
		if n <= 0 {
			bad, n = true, 0
		}
		b = b[n:]
		return v
	}
	for len(b) > 0 && !bad {
		e := format.Entry{Name: take(number())}
		if mode := take(1); mode != nil {
			e.Mode = format.Mode(mode[0])
		}
		if e.Mode > format.ModeDirReceived {
			bad = true
		}
		if e.Mode != format.ModeDeleted {
			if e.Mode != format.ModeSubmodule {
				copy(e.ID[:], take(uint64(len(e.ID))))
			}
			if e.Mode < format.ModeSubmodule {
				e.Size = number()
			}
			copy(e.Git[:], take(uint64(len(e.Git))))
		}
		out = append(out, e)
	}
	if bad {
		return nil, damagedTree()
	}
	return out, nil
}

// merge walks two lists in the order of the names. Where a name is in one list
// only, the other side is nil.
func merge(a, b []format.Entry, f func(a, b *format.Entry)) {
	for len(a) > 0 || len(b) > 0 {
		var c int
		switch {
		case len(a) == 0:
			c = 1
		case len(b) == 0:
			c = -1
		default:
			c = bytes.Compare(a[0].Name, b[0].Name)
		}
		var x, y *format.Entry
		if c <= 0 {
			x, a = &a[0], a[1:]
		}
		if c >= 0 {
			y, b = &b[0], b[1:]
		}
		f(x, y)
	}
}

// diffEntries gives the data of next against base.
func diffEntries(base, next []format.Entry) []byte {
	out := []byte{}
	merge(base, next, func(a, b *format.Entry) {
		switch {
		case b == nil:
			out = appendEntry(out, format.Entry{Name: a.Name})
		case a == nil || a.Mode != b.Mode || a.ID != b.ID || a.Git != b.Git || a.Size != b.Size:
			out = appendEntry(out, *b)
		}
	})
	return out
}

// applyEntries is the reverse of diffEntries.
func applyEntries(base, diff []format.Entry) []format.Entry {
	var out []format.Entry
	merge(base, diff, func(a, b *format.Entry) {
		switch {
		case b == nil:
			out = append(out, *a)
		case b.Mode != format.ModeDeleted:
			out = append(out, *b)
		}
	})
	return out
}

// entry finds a name in a node, or gives nil.
func entry(n *format.Node, name []byte) *format.Entry {
	i, found := slices.BinarySearchFunc(n.Entries, name, func(e format.Entry, name []byte) int {
		return bytes.Compare(e.Name, name)
	})
	if !found {
		return nil
	}
	return &n.Entries[i]
}

const readTree = `WITH RECURSIVE t(base_id, git_id, data, n) AS (
  SELECT base_id, git_id, data, 0 FROM trees WHERE pool_id=$1 AND tree_id=$2
  UNION ALL
  SELECT b.base_id, b.git_id, b.data, t.n+1 FROM t CROSS JOIN trees b
  WHERE b.pool_id=$1 AND b.tree_id=t.base_id)
SELECT git_id, data FROM t ORDER BY n`

type treeKey struct {
	pool format.RowID
	tree format.ID
}

// shortcut: the cache is emptied when it is full. An order by last use is worth
// its code when reads show many misses.
const treeCacheBytes = 64 << 20

// ReadTrees returns up to 64 directory nodes, from the cache or the database.
// The nodes are shared: do not change them.
func (s *Store) ReadTrees(ctx context.Context, pool format.RowID, trees []format.ID) ([]*format.Node, error) {
	if len(trees) > maxReadTree {
		return nil, fmt.Errorf("%w: at most %d trees in one call", format.ErrInvalid, maxReadTree)
	}
	out := make([]*format.Node, len(trees))
	for i, id := range trees {
		var err error
		if out[i], err = s.tree(ctx, pool, id); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// tree is one node. Nodes never change, so the cache is never wrong.
func (s *Store) tree(ctx context.Context, pool format.RowID, id format.ID) (*format.Node, error) {
	key := treeKey{pool, id}
	s.mu.Lock()
	n := s.trees[key]
	drops := s.treeDrops
	s.mu.Unlock()
	if n != nil {
		return n, nil
	}
	var git format.GitID
	var diffs [][]byte // the node first, its last base last
	err := each(ctx, s.db.Read, func(rows *sql.Rows) error {
		var id, data []byte
		err := rows.Scan(&id, &data)
		if len(diffs) == 0 && err == nil {
			git = format.GitID(id)
		}
		diffs = append(diffs, data)
		return err
	}, readTree, pool[:], id[:])
	if err != nil {
		return nil, err
	}
	if len(diffs) == 0 {
		return nil, fmt.Errorf("%w: no such tree", access.ErrNotFound)
	}
	n = &format.Node{}
	size := 0
	for _, data := range slices.Backward(diffs) {
		diff, err := decodeEntries(data)
		if err != nil {
			return nil, err
		}
		n.Entries = applyEntries(n.Entries, diff)
	}
	for _, e := range n.Entries {
		size += len(e.Name) + 120
	}
	if format.GitHash("tree", n.StandardTree()) != git {
		n.Received = &git
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.treeDrops != drops { // a removal may have deleted the row meanwhile
		return n, nil
	}
	if s.treeBytes+size > treeCacheBytes {
		clear(s.trees)
		s.treeBytes = 0
	}
	s.trees[key], s.treeBytes = n, s.treeBytes+size
	return n, nil
}

// insertTree writes the row of n, if the pool lacks it. base is the node at the
// same path in the first parent, or nil.
func insertTree(ctx context.Context, tx *sql.Tx, pool format.RowID, n, base *format.Node) error {
	id, git := n.ID(), n.GitID()
	data, depth := encodeEntries(n.Entries), int64(0)
	var baseID []byte
	if base != nil && len(data) > fullAlways {
		if diff := diffEntries(base.Entries, n.Entries); len(diff) < len(data)/2 {
			b := base.ID()
			// The stored row says how long the chain is: a node that was computed
			// again can have a base there although it had none in memory.
			var d int64
			err := tx.QueryRowContext(ctx, `SELECT base_depth FROM trees WHERE pool_id=$1 AND tree_id=$2`, pool[:], b[:]).Scan(&d)
			switch {
			case errors.Is(err, sql.ErrNoRows):
			case err != nil:
				return err
			case d < maxBases:
				data, baseID, depth = diff, b[:], d+1
			}
		}
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO trees (pool_id, tree_id, git_id, base_id, base_depth, data)
		VALUES ($1,$2,$3,$4,$5,$6) ON CONFLICT (pool_id, tree_id) DO NOTHING`,
		pool[:], id[:], git[:], baseID, depth, data)
	return err
}

// bases pairs each written node with the node at the same path below old, the
// root of the first parent. Nodes of new directories have none.
func bases(written []*format.Node, root, old *format.Node, load func(format.ID) (*format.Node, error)) (map[format.ID]*format.Node, error) {
	byID := map[format.ID]*format.Node{}
	for _, n := range written {
		byID[n.ID()] = n
	}
	out := map[format.ID]*format.Node{}
	var walk func(n, old *format.Node) error
	walk = func(n, old *format.Node) error {
		out[n.ID()] = old
		for _, e := range n.Entries {
			child := byID[e.ID]
			before := entry(old, e.Name)
			if e.Mode < format.ModeDir || child == nil || out[e.ID] != nil || before == nil || before.Mode < format.ModeDir {
				continue
			}
			sub, err := load(before.ID)
			if err != nil {
				return err
			}
			if err := walk(child, sub); err != nil {
				return err
			}
		}
		return nil
	}
	return out, walk(root, old)
}

// sortedByID gives the nodes in one order for all callers, so that two
// transactions do not wait for each other. Their bases are stored already.
func sortedByID(nodes []*format.Node) []*format.Node {
	return slices.SortedFunc(slices.Values(nodes), func(a, b *format.Node) int {
		x, y := a.ID(), b.ID()
		return cmp.Compare(string(x[:]), string(y[:]))
	})
}

// dropTrees empties the cache: a removal deleted rows that it may hold.
func (s *Store) dropTrees() {
	s.mu.Lock()
	defer s.mu.Unlock()
	clear(s.trees)
	s.treeBytes = 0
	s.treeDrops++
}
