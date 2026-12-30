package main

// The commands of a removal (removal.md, "Operations").

import (
	"bufio"
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/this-is-not-engineering/talea/internal/format"
	"github.com/this-is-not-engineering/talea/internal/store"
)

// literalsFrom reads the texts to remove from a file or from standard input,
// never from the command line: one a line, or the JSON array of the operation,
// for a text with line feeds, a mask or keep_out.
func literalsFrom(name string) ([]store.RemovalLiteral, error) {
	var b []byte
	var err error
	if name == "-" {
		b, err = io.ReadAll(os.Stdin)
	} else {
		b, err = os.ReadFile(name)
	}
	if err != nil {
		return nil, err
	}
	var out []store.RemovalLiteral
	if bytes.HasPrefix(bytes.TrimSpace(b), []byte(`[{`)) {
		// A U+FFFD for a byte that is no UTF-8 would remove another text.
		if !jsontext.Value(b).IsValid() {
			return nil, errors.New("the literals are not JSON in UTF-8")
		}
		if err := json.Unmarshal(b, &out); err != nil {
			return nil, fmt.Errorf("the literals are not JSON: %w", err)
		}
		return out, nil
	}
	for line := range strings.Lines(string(b)) {
		if line = strings.TrimRight(line, "\r\n"); line != "" {
			out = append(out, store.RemovalLiteral{Find: line})
		}
	}
	return out, nil
}

func rowID(text string) (id format.RowID, err error) {
	b, err := hex.DecodeString(text)
	if err != nil || len(b) != len(id) {
		return id, fmt.Errorf("%w: an id of a removal is %d hex digits", errUsage, 2*len(id))
	}
	return format.RowID(b), nil
}

func removalCreate(ctx context.Context, args []string) error {
	f := newCommand("removal create")
	var in store.RemovalCreateInput
	literals := f.String("literals-file", "", "")
	f.Func("file", "", func(v string) error {
		path, rev, _ := strings.Cut(v, "@")
		in.Files = append(in.Files, store.RemovalFile{Path: path, Rev: rev})
		return nil
	})
	f.Func("changeset", "", func(v string) error {
		var id format.ID
		err := id.UnmarshalText([]byte(v))
		in.Changesets = append(in.Changesets, id)
		return err
	})
	f.Func("tag", "", func(v string) error { in.Tags = append(in.Tags, v); return nil })
	f.BoolVar(&in.WholeRepo, "whole-repo", false, "")
	f.BoolVar(&in.AllPools, "all-pools", false, "")
	f.StringVar(&in.Reason, "reason", "", "")
	from := f.String("from", "", "")
	if err := f.parse(args, 0, 1); err != nil {
		return err
	}
	in.Repo = f.arg(0)
	if *from != "" {
		id, err := rowID(*from)
		if err != nil {
			return err
		}
		in.From = &id
	}
	if *literals != "" {
		var err error
		if in.Literals, err = literalsFrom(*literals); err != nil {
			return err
		}
	}
	return removalCall(ctx, "removal_create", in)
}

// removalCall prints the answer as it came: a plan has too much for a table.
func removalCall(ctx context.Context, op string, in any) error {
	c, err := newClient()
	if err != nil {
		return err
	}
	var out any
	body, err := c.call(ctx, op, in, &out)
	if err != nil {
		return err
	}
	var pretty bytes.Buffer
	if err := json.Indent(&pretty, body, "", "  "); err != nil {
		return err
	}
	_, err = os.Stdout.Write(pretty.Bytes())
	return err
}

func removalList(ctx context.Context, args []string) error {
	f := newCommand("removal list")
	cursor := f.String("cursor", "", "")
	if err := f.parse(args, 0, 1); err != nil {
		return err
	}
	return removalCall(ctx, "removal_list", store.RemovalListInput{Repo: f.arg(0), Cursor: *cursor})
}

func removalOne(ctx context.Context, name string, args []string) error {
	f := newCommand(name)
	least := 1
	if name == "removal start" {
		least = 2
	}
	if err := f.parse(args, least, least); err != nil {
		return err
	}
	id, err := rowID(f.arg(0))
	if err != nil {
		return err
	}
	switch name {
	case "removal start":
		in := store.RemovalStartInput{RemovalID: id}
		if err := in.PlanID.UnmarshalText([]byte(f.arg(1))); err != nil {
			return fmt.Errorf("%w: the plan_id that removal get shows", errUsage)
		}
		return removalCall(ctx, "removal_start", in)
	case "removal cancel":
		return removalCall(ctx, "removal_cancel", store.RemovalRef{RemovalID: id})
	}
	return removalCall(ctx, "removal_get", store.RemovalRef{RemovalID: id})
}

// gitIDLookup prints "old new" for each id that was replaced. With "-" it reads
// the ids from standard input, one a line.
func gitIDLookup(ctx context.Context, args []string) error {
	f := newCommand("git-id-lookup")
	if err := f.parse(args, 2, 1<<20); err != nil {
		return err
	}
	c, err := newClient()
	if err != nil {
		return err
	}
	var ids []string
	ask := func() error {
		if len(ids) == 0 {
			return nil
		}
		var out store.GitIDLookupOutput
		if _, err := c.call(ctx, "git_id_lookup", store.GitIDLookupInput{Repo: f.arg(0), IDs: ids}, &out); err != nil {
			return err
		}
		for _, e := range out.IDs {
			if e.NewID != nil {
				fmt.Println(e.ID, e.NewID)
			}
		}
		ids = ids[:0]
		return nil
	}
	add := func(id string) error {
		if ids = append(ids, id); len(ids) < 1000 {
			return nil
		}
		return ask()
	}
	if f.arg(1) != "-" {
		for _, id := range f.args[1:] {
			if err := add(id); err != nil {
				return err
			}
		}
		return ask()
	}
	lines := bufio.NewScanner(os.Stdin)
	for lines.Scan() {
		if id := strings.TrimSpace(lines.Text()); id != "" {
			if err := add(id); err != nil {
				return err
			}
		}
	}
	if err := lines.Err(); err != nil {
		return err
	}
	return ask()
}
