package archive

import (
	"bytes"
	"encoding/binary"
	"os"
	"slices"
	"testing"

	"github.com/mayberuk/recall/internal/schema"
)

// This file is the tier format said a second time, over whole files in memory
// and with nothing clever in it. The package reads and writes a block at a time;
// these are what its answers are held to.

// encodeTier is the file sorted entries make, and how many turns are in it.
// Adjacent identical entries are dropped: a record with no uuid has no dedup
// key, and re-reading its file would otherwise add a second copy each time.
func encodeTier(entries []entry) ([]byte, int) {
	var body, prev []byte
	var marks []block
	kept, open := 0, block{}
	for i := range entries {
		frame := appendEntry(nil, &entries[i])
		if bytes.Equal(prev, frame) {
			continue
		}
		if open.turns > 0 && int64(len(body))-open.off >= int64(blockBytes) {
			marks = append(marks, open)
			open = block{off: int64(len(body))}
		}
		body = append(body, frame...)
		prev = frame
		kept++
		open.turns++
	}
	if open.turns > 0 {
		marks = append(marks, open)
	}
	return append(encodeTable(marks), body...), kept
}

func encodeTable(marks []block) []byte {
	out := append([]byte(tierMagic), binary.AppendUvarint(nil, uint64(len(marks)))...)
	for _, m := range marks {
		out = binary.AppendUvarint(out, uint64(m.off))
		out = binary.AppendUvarint(out, uint64(m.turns))
	}
	return out
}

// decodeAll walks a file's frames from the end of its header to the end of the
// file, ignoring the block table.
func decodeAll(t *testing.T, blob []byte) []entry {
	t.Helper()
	_, head, _ := parseHeader(blob, int64(len(blob)))
	if head == 0 {
		t.Fatal("the header does not parse")
	}
	f := frames{b: blob, off: head}
	var out []entry
	for !f.done() {
		var e entry
		if !f.entry(&e) {
			t.Fatal("the sequential walk hit a bad frame")
		}
		out = append(out, e)
	}
	return out
}

func sortedUnion(lists ...[]entry) []entry {
	all := slices.Concat(lists...)
	sortEntries(all)
	return all
}

func turnsOf(entries []entry) []schema.Turn {
	out := make([]schema.Turn, len(entries))
	for i, e := range entries {
		out[i] = e.Turn
	}
	return out
}

// storeHolding is a store whose conversation tier is the given base and tail, as
// a commit would have left them. A nil slice leaves that file out.
func storeHolding(t *testing.T, base, tail []entry) *Store {
	t.Helper()
	s := newStore(t, t.TempDir())
	put := func(path string, entries []entry) {
		if entries == nil {
			return
		}
		blob, _ := encodeTier(entries)
		if err := os.WriteFile(path, blob, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	put(s.TierPath(schema.TierConversation), base)
	put(s.TailPath(schema.TierConversation), tail)
	m := meta{Tails: map[string]tierState{}}
	if len(tail) > 0 {
		m.Tails[string(schema.TierConversation)] = tierState{Bytes: 1}
	}
	s.noteTails(m)
	return s
}

func openView(t *testing.T, stores ...*Store) *View {
	t.Helper()
	v, err := (&Group{stores: stores}).Open()
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = v.Close() })
	return v
}

func blocksOf(t *testing.T, v *View, keep func(string) bool) *Blocks {
	t.Helper()
	b, err := v.Blocks(keep)
	if err != nil {
		t.Fatalf("Blocks: %v", err)
	}
	return b
}

// placed is a turn and where a pass said it is stored.
type placed struct {
	schema.Turn
	at int64
}

// readBlocks is every block's turns in index order, read through one reused
// batch as a search worker reads them.
func readBlocks(b *Blocks) ([]placed, error) {
	var out []placed
	var batch schema.Batch
	for i := range b.Len() {
		if err := b.Read(i, &batch); err != nil {
			return out, err
		}
		for j := range batch.Turns {
			out = append(out, placed{batch.Turns[j].Clone(), batch.At[j]})
		}
	}
	return out, nil
}

func bare(list []placed) []schema.Turn {
	out := make([]schema.Turn, len(list))
	for i, p := range list {
		out[i] = p.Turn
		// The view stamps whose store a turn came from; a tier file does not say.
		out[i].Origin = ""
	}
	return out
}
