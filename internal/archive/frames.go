package archive

import (
	"encoding/binary"
	"io"
	"math"
	"strings"
	"unsafe"

	"github.com/mayberuk/recall/internal/schema"
)

// tierMagic heads every tier file. A file whose framing this build does not
// understand is rebuilt rather than misread: the frames carry no self-describing
// structure, so a stale format decodes into plausible nonsense.
const tierMagic = "recall-turns-3\n"

// blockBytes is roughly how much framed text one block covers. Varint frames are
// not splittable, so a decoder cannot start anywhere; a block offset is a place
// the encoder promises it may.
//
// It is also what a reader holds at once: a pass over the archive costs one
// block per worker, so the size trades header bytes and per-block setup against
// both balance across cores and resident memory. At 256 KB a 661 MB tier cuts
// into about 2,600 blocks and costs about 13 KB of header.
//
// Tests shrink it to reach the many-block paths on a fixture small enough to
// build in a test; nothing else writes it.
var blockBytes = 256 << 10

// block is one place a decoder may start, and how many turns it will find from
// there. Offsets are held relative to the end of the header while encoding,
// because the header's own length depends on how many blocks there turn out to
// be, and absolutised by readHeader.
//
// These live in the tier file rather than beside it in meta.json. A tier that
// gained no turns is not rewritten while meta.json is rewritten on every update,
// so the two files go out of step by design, and an offset table that can
// disagree with the bytes it describes is the one failure this has to rule out.
// In the file it travels with them.
type block struct {
	off   int64
	turns int

	// end is where the next block starts, or the file's end; set by readHeader.
	end int64
}

// entry is one archived turn. Seq is the turn's position within the record it
// was stripped from, which is what keeps a record's thinking and its prose in
// the order they were written after the global sort.
type entry struct {
	schema.Turn
	Seq int
}

// compare is the archive's total order. It is a function of a turn's own fields
// only, so a cold rebuild and a sequence of incremental updates sort to the same
// bytes — which is what acceptance case a9 asserts. It covers every framed
// field, so two entries comparing equal frame to identical bytes.
func compare(a, b *entry) int {
	if c := strings.Compare(a.TS, b.TS); c != 0 {
		return c
	}
	if c := strings.Compare(a.Session, b.Session); c != 0 {
		return c
	}
	if c := strings.Compare(a.UUID, b.UUID); c != 0 {
		return c
	}
	if a.Seq != b.Seq {
		if a.Seq < b.Seq {
			return -1
		}
		return 1
	}
	return compareRest(&a.Turn, &b.Turn)
}

// compareTurns is compare's field order over a decoded turn, which is the same
// order minus the sequence number a turn does not carry.
func compareTurns(a, b *schema.Turn) int {
	if c := strings.Compare(a.TS, b.TS); c != 0 {
		return c
	}
	if c := strings.Compare(a.Session, b.Session); c != 0 {
		return c
	}
	if c := strings.Compare(a.UUID, b.UUID); c != 0 {
		return c
	}
	return compareRest(a, b)
}

func compareRest(a, b *schema.Turn) int {
	if c := strings.Compare(string(a.Tier), string(b.Tier)); c != 0 {
		return c
	}
	if c := strings.Compare(string(a.Author), string(b.Author)); c != 0 {
		return c
	}
	if c := strings.Compare(a.Agent, b.Agent); c != 0 {
		return c
	}
	if c := strings.Compare(a.Repo, b.Repo); c != 0 {
		return c
	}
	if c := strings.Compare(a.Branch, b.Branch); c != 0 {
		return c
	}
	if c := strings.Compare(a.CWD, b.CWD); c != 0 {
		return c
	}
	return strings.Compare(a.Text, b.Text)
}

func appendStr(dst []byte, s string) []byte {
	dst = binary.AppendUvarint(dst, uint64(len(s)))
	return append(dst, s...)
}

func appendEntry(dst []byte, e *entry) []byte {
	dst = appendStr(dst, e.Session)
	dst = appendStr(dst, e.UUID)
	dst = appendStr(dst, e.TS)
	dst = appendStr(dst, string(e.Tier))
	dst = appendStr(dst, string(e.Author))
	dst = appendStr(dst, e.Agent)
	dst = appendStr(dst, e.Repo)
	dst = appendStr(dst, e.Branch)
	dst = appendStr(dst, e.CWD)
	dst = appendStr(dst, e.Text)
	return binary.AppendUvarint(dst, uint64(e.Seq))
}

// frames walks the records in a stretch of a tier file. Every length is
// bounds-checked against the buffer, so a truncated or corrupt stretch stops the
// walk instead of reading past the end or inventing a field.
//
// A decoded field is a view into b, not a copy of it. That is worth 340,000
// allocations on a conversation-tier pass, and it makes a decoded turn valid
// only until b is filled again: every reader here reuses b for the next block,
// so whatever outlives the block must be cloned first.
type frames struct {
	b   []byte
	off int
	bad bool
}

func (f *frames) done() bool { return f.bad || f.off >= len(f.b) }

func (f *frames) str() string {
	n, w := binary.Uvarint(f.b[f.off:])
	if w <= 0 || n > uint64(len(f.b)-f.off-w) {
		f.bad = true
		return ""
	}
	start := f.off + w
	f.off = start + int(n)
	if n == 0 {
		// unsafe.String needs a pointer it may not form at the end of the buffer,
		// and an empty field is common: Agent and Branch are absent more often
		// than they are present.
		return ""
	}
	return unsafe.String(&f.b[start], int(n))
}

func (f *frames) num() int {
	n, w := binary.Uvarint(f.b[f.off:])
	// A count past MaxInt converts to a negative int that every later bound
	// check would pass, and a negative length panics in make.
	if w <= 0 || n > math.MaxInt {
		f.bad = true
		return 0
	}
	f.off += w
	return int(n)
}

// turn decodes one turn's fields in place, filling a slot the caller owns.
func (f *frames) turn(t *schema.Turn) {
	t.Session = f.str()
	t.UUID = f.str()
	t.TS = f.str()
	t.Tier = schema.Tier(f.str())
	t.Author = schema.Author(f.str())
	t.Agent = f.str()
	t.Repo = f.str()
	t.Branch = f.str()
	t.CWD = f.str()
	t.Text = f.str()
}

func (f *frames) entry(e *entry) bool {
	f.turn(&e.Turn)
	e.Seq = f.num()
	return !f.bad
}

// headerGuess is the first read of a tier file's header: enough for the block
// table of a 3 GB file, so one read is the usual case.
const headerGuess = 64 << 10

// readHeader reads a tier file's magic and block table. raw is the header's own
// bytes, which are known for any table that can be read to its end, even one ok
// is false for because it does not describe this file.
//
// Every offset is checked here — in bounds, strictly increasing, and starting
// exactly where the header ends — so a decoder that trusts the table has already
// had it validated against the file's own length. What that cannot prove is that
// an offset lands on a frame boundary, and every reader holds each block to
// finishing exactly on the next one for that.
func readHeader(r io.ReaderAt, size int64) (marks []block, raw []byte, ok bool, err error) {
	for n := min(size, headerGuess); ; n = min(size, 2*n) {
		raw = make([]byte, n)
		if _, err := r.ReadAt(raw, 0); err != nil && err != io.EOF {
			return nil, nil, false, err
		}
		marks, head, whole := parseHeader(raw, size)
		if whole {
			return marks, raw[:head], marks != nil, nil
		}
		if n == size {
			return nil, nil, false, nil
		}
	}
}

// parseHeader decodes a header from the start of a tier file size bytes long.
// whole is false when b ends inside a header that may continue; marks is nil
// when the header is not one this build can trust.
func parseHeader(b []byte, size int64) (marks []block, head int, whole bool) {
	if len(b) < len(tierMagic) {
		return nil, 0, int64(len(b)) == size
	}
	if string(b[:len(tierMagic)]) != tierMagic {
		return nil, 0, true
	}
	at := len(tierMagic)
	// Offsets are read as 64 bits wide whatever the platform: a tier file can be
	// longer than a 32-bit int counts. next reports whether there was a number,
	// and leaves whole false when b ends inside it.
	next := func() (uint64, bool) {
		v, w := binary.Uvarint(b[at:])
		whole = w < 0 || int64(len(b)) == size
		at += max(w, 0)
		return v, w > 0 && v <= math.MaxInt64
	}
	n, ok := next()
	if !ok {
		return nil, 0, whole
	}
	// Two bytes is the least a block can be framed in, so a count past that is a
	// corrupt header and not an allocation to attempt.
	if n > uint64(size) {
		return nil, 0, true
	}
	marks = make([]block, 0, min(n, uint64(len(b))))
	for range n {
		off, ok := next()
		if !ok {
			return nil, 0, whole
		}
		turns, ok := next()
		if !ok {
			return nil, 0, whole
		}
		// Refused as soon as it is wrong, so a corrupt table is not chased to the
		// end of the file for the rest of its entries.
		i := len(marks)
		if turns == 0 || turns > uint64(size) || (i == 0) != (off == 0) || (i > 0 && int64(off) <= marks[i-1].off) {
			return nil, 0, true
		}
		marks = append(marks, block{off: int64(off), turns: int(turns)})
	}
	base := int64(at)
	for i := range marks {
		m := &marks[i]
		if m.off >= size-base {
			return nil, at, true
		}
		m.off += base
		m.end = size
		if i > 0 {
			marks[i-1].end = m.off
		}
	}
	return marks, at, true
}

// blockReader walks sorted frames in order, one block in memory at a time.
type blockReader struct {
	r     io.ReaderAt
	marks []block

	// seen, when set, is shown every block's bytes as they are read.
	seen func([]byte)

	i     int
	buf   []byte
	f     frames
	turns int

	// bad is set by a block that does not decode to exactly the turns its table
	// entry declares; err by a read that failed.
	bad bool
	err error
}

// next decodes the following turn into e and returns the bytes it was framed
// in. Both are views that the next call may overwrite.
func (b *blockReader) next(e *entry) ([]byte, bool) {
	if b.bad || b.err != nil {
		return nil, false
	}
	if b.turns == 0 {
		if b.bad = b.f.off != len(b.f.b); b.bad || b.i == len(b.marks) {
			return nil, false
		}
		if b.fill(); b.err != nil {
			return nil, false
		}
	}
	lo := b.f.off
	if b.f.done() || !b.f.entry(e) {
		b.bad = true
		return nil, false
	}
	b.turns--
	return b.f.b[lo:b.f.off], true
}

func (b *blockReader) fill() {
	m := b.marks[b.i]
	b.i++
	b.buf = grow(b.buf, int(m.end-m.off))
	if _, b.err = io.ReadFull(io.NewSectionReader(b.r, m.off, m.end-m.off), b.buf); b.err != nil {
		return
	}
	if b.seen != nil {
		b.seen(b.buf)
	}
	b.f, b.turns = frames{b: b.buf}, m.turns
}

// grow returns b resized to n bytes, its old contents forfeit.
func grow(b []byte, n int) []byte {
	if cap(b) < n {
		return make([]byte, n, n+n/8)
	}
	return b[:n]
}

// layout decides where blocks fall as frames are appended, and what the header
// over them will be. Writing a file takes two passes, because the header leads
// the body and its length depends on every block.
type layout struct {
	marks []block
	open  block
	body  int64
	kept  int
}

func (l *layout) add(n int) {
	// A block closes before the turn that would overrun it rather than after,
	// so every offset recorded is the first byte of a frame.
	if l.open.turns > 0 && l.body-l.open.off >= int64(blockBytes) {
		l.marks = append(l.marks, l.open)
		l.open = block{off: l.body}
	}
	l.body += int64(n)
	l.kept++
	l.open.turns++
}

func (l *layout) close() {
	if l.open.turns > 0 {
		l.marks = append(l.marks, l.open)
		l.open = block{}
	}
}

func (l *layout) header() []byte {
	out := make([]byte, 0, len(tierMagic)+binary.MaxVarintLen64*(1+2*len(l.marks)))
	out = append(out, tierMagic...)
	out = binary.AppendUvarint(out, uint64(len(l.marks)))
	for _, m := range l.marks {
		out = binary.AppendUvarint(out, uint64(m.off))
		out = binary.AppendUvarint(out, uint64(m.turns))
	}
	return out
}
