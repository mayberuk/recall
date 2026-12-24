// Package hit holds one search's matched turns in as little memory as ranking
// them needs.
//
// A search reads the archive through buffers it reuses, so a match cannot point
// at its turn, and a broad query matches most of the archive, so it cannot copy
// it either. A Record is 80 bytes: the fields ranking reads, with names replaced
// by numbers and the text by its length and a fingerprint. The few turns that
// are printed are read back by position.
package hit

import (
	"hash/maphash"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/mayberuk/recall/internal/schema"
)

// Record is one matched turn.
type Record struct {
	// At is where the turn is stored, as the search's source reported it.
	At int64

	// Text identifies the turn's text among turns of one record: a 64-bit hash
	// is compared only between hits sharing a session, a uuid and a tier.
	Text uint64

	stamp int64

	// Session, Repo and Branch are names, and Voice an author and tier, in the
	// set's tables. A number means nothing but equality: it depends on which
	// worker met the name first.
	Session, Repo, Branch, Voice uint32

	TextLen uint32

	// Offset and Length are the turn's best match, Count how many matches it
	// holds and First the earliest. Count zero is a hit standing for one match.
	Offset, Length, Count, First uint32

	Terms uint16
	id    [16]byte
	flags uint8
}

const (
	kindBits = 0b11

	// namedID and namedStamp mark a value kept as a name because it is not in
	// the packed form: not a canonical uuid, not a UTC stamp in milliseconds.
	namedID    = 1 << 2
	namedStamp = 1 << 3

	searchOnly = 1 << 4
)

var kinds = [...]schema.MatchKind{schema.MatchInside, schema.MatchPrefix, schema.MatchWord}

// Kind is where the best match sits.
func (r *Record) Kind() schema.MatchKind { return kinds[r.flags&kindBits] }

// SetKind replaces it.
func (r *Record) SetKind(k schema.MatchKind) {
	r.flags = r.flags&^kindBits | uint8(max(slices.Index(kinds[:], k), 0))
}

// SearchOnly reports a tool call whose every match is something it searched
// for rather than ran.
func (r *Record) SearchOnly() bool { return r.flags&searchOnly != 0 }

// Matches is how many matches the record stands for.
func (r *Record) Matches() int { return max(int(r.Count), 1) }

// Lead is the offset the record sorts by: its earliest match.
func (r *Record) Lead() uint32 {
	if r.Count > 1 {
		return r.First
	}
	return r.Offset
}

// ID is a record uuid as a value to compare for equality. Two are equal exactly
// when the strings are.
type ID struct {
	b     [16]byte
	named bool
}

// ID is the turn's uuid.
func (r *Record) ID() ID { return ID{b: r.id, named: r.flags&namedID != 0} }

// Match is what a search learned about a turn beyond the turn itself.
type Match struct {
	Offset, Length int
	Kind           schema.MatchKind
	Terms          int
	Count, First   int
	SearchOnly     bool
}

// Ref names a record in its set.
type Ref uint32

// A chunk is allocated whole and never moved, so a set grows without copying
// what it holds: growing one slice instead peaked at three times its contents.
const (
	chunkShift = 9
	chunkLen   = 1 << chunkShift
)

type chunk [chunkLen]Record

// Set is a search's records, and the names they refer to.
type Set struct {
	names  names
	voices voices
	seed   maphash.Seed

	mu     sync.Mutex
	chunks []*chunk
	free   []uint32

	runs []run
	n    int
}

// run is consecutive records of one block.
type run struct {
	block int
	first Ref
	n     uint32
}

// NewSet returns an empty set.
func NewSet() *Set { return &Set{seed: maphash.MakeSeed()} }

// Len is how many records the set holds.
func (s *Set) Len() int { return s.n }

// Rec is the record ref names. No list may be growing while it is called.
func (s *Set) Rec(ref Ref) *Record { return &s.chunks[ref>>chunkShift][ref&(chunkLen-1)] }

// Each visits every record in corpus order.
func (s *Set) Each(fn func(Ref, *Record)) {
	for _, r := range s.runs {
		for i := range Ref(r.n) {
			fn(r.first+i, s.Rec(r.first+i))
		}
	}
}

// Name is the session, repo or branch behind a number.
func (s *Set) Name(id uint32) string { return s.names.list[id] }

// Names is one more than the highest number in use.
func (s *Set) Names() int { return len(s.names.list) }

// Voices is how many voices there are.
func (s *Set) Voices() int { return len(s.voices.list) }

// Voice is the author and tier behind a number.
func (s *Set) Voice(id uint32) (schema.Author, schema.Tier) {
	v := s.voices.list[id]
	return v.author, v.tier
}

// Subagent reports whether the voice is a subagent's.
func (s *Set) Subagent(id uint32) bool { return s.voices.list[id].subagent }

// UUID is the turn's uuid as it was written.
func (s *Set) UUID(r *Record) string {
	if r.flags&namedID != 0 {
		return s.names.list[nameOf(r.id)]
	}
	return string(appendUUID(nil, r.id))
}

// CompareUUID orders two records by uuid.
func (s *Set) CompareUUID(a, b *Record) int {
	if (a.flags|b.flags)&namedID == 0 {
		return slices.Compare(a.id[:], b.id[:])
	}
	return strings.Compare(s.UUID(a), s.UUID(b))
}

// Time is the turn's timestamp, false when it has none that parses.
func (s *Set) Time(r *Record) (time.Time, bool) {
	if r.flags&namedStamp == 0 {
		return time.UnixMilli(r.stamp).UTC(), true
	}
	return parseTime(s.names.list[r.stamp])
}

func parseTime(ts string) (time.Time, bool) {
	// An error is an allocation, and undated turns can be most of a result.
	if ts == "" {
		return time.Time{}, false
	}
	t, err := time.Parse(time.RFC3339, ts)
	return t, err == nil
}

// CompareTime orders two records oldest first, undated and unparseable last, and
// calls two stamps for one instant equal.
func (s *Set) CompareTime(a, b *Record) int {
	if (a.flags|b.flags)&namedStamp == 0 {
		return cmpInt(a.stamp, b.stamp)
	}
	if a.flags&b.flags&namedStamp != 0 && a.stamp == b.stamp {
		return 0
	}
	at, aok := s.Time(a)
	bt, bok := s.Time(b)
	switch {
	case aok && bok:
		return at.Compare(bt)
	case aok:
		return -1
	case bok:
		return 1
	}
	return 0
}

// CompareStamp orders two records by their timestamps as text.
func (s *Set) CompareStamp(a, b *Record) int {
	if (a.flags|b.flags)&namedStamp == 0 {
		return cmpInt(a.stamp, b.stamp)
	}
	return strings.Compare(s.stampText(a), s.stampText(b))
}

func (s *Set) stampText(r *Record) string {
	if r.flags&namedStamp != 0 {
		return s.names.list[r.stamp]
	}
	return time.UnixMilli(r.stamp).UTC().Format(milliLayout)
}

func cmpInt(a, b int64) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
}

// List is records one goroutine appends, dropped or kept as a whole. The lists
// of one set may be filled at the same time.
type List struct {
	set  *Set
	in   *Interner
	runs []run
	mem  *chunk
	used int
	own  []uint32
}

// NewList returns an empty list filled through in.
func (s *Set) NewList(in *Interner) *List { return &List{set: s, in: in, used: chunkLen} }

// Len is how many records the list holds.
func (l *List) Len() int {
	n := 0
	for _, r := range l.runs {
		n += int(r.n)
	}
	return n
}

// Add appends a turn found in the given block.
func (l *List) Add(block int, t *schema.Turn, at int64, m Match) {
	if l.used == chunkLen {
		var id uint32
		id, l.mem = l.set.chunk()
		l.own, l.used = append(l.own, id), 0
	}
	ref := Ref(l.own[len(l.own)-1])<<chunkShift | Ref(l.used)
	l.in.pack(&l.mem[l.used], t, at, m)
	l.used++
	if n := len(l.runs); n > 0 && l.runs[n-1].block == block && l.runs[n-1].first+Ref(l.runs[n-1].n) == ref {
		l.runs[n-1].n++
		return
	}
	l.runs = append(l.runs, run{block: block, first: ref, n: 1})
}

// Drop empties the list and gives its memory back to the set.
func (l *List) Drop() {
	l.set.mu.Lock()
	l.set.free = append(l.set.free, l.own...)
	l.set.mu.Unlock()
	l.runs, l.own, l.mem, l.used = l.runs[:0], l.own[:0], nil, chunkLen
}

func (s *Set) chunk() (uint32, *chunk) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if n := len(s.free); n > 0 {
		id := s.free[n-1]
		s.free = s.free[:n-1]
		return id, s.chunks[id]
	}
	c := new(chunk)
	s.chunks = append(s.chunks, c)
	return uint32(len(s.chunks) - 1), c
}

// Keep makes the lists the set's contents, each group in block order and one
// group after another. Whatever is in no list is forgotten.
func (s *Set) Keep(groups ...[]*List) {
	s.runs, s.n = nil, 0
	for _, lists := range groups {
		from := len(s.runs)
		for _, l := range lists {
			s.runs = append(s.runs, l.runs...)
			s.n += l.Len()
		}
		// Stable, because a block's records can straddle two chunks.
		slices.SortStableFunc(s.runs[from:], func(a, b run) int { return cmpInt(int64(a.block), int64(b.block)) })
	}
}

// Of packs hits already in memory, in the order given.
func Of(hits []schema.Hit) *Set {
	s := NewSet()
	l := s.NewList(s.NewInterner())
	for i := range hits {
		h := &hits[i]
		l.Add(0, h.Turn, int64(i), Match{
			Offset: h.Offset, Length: h.Length, Kind: h.Match, Terms: h.Terms, Count: h.Count, First: h.First,
		})
	}
	s.Keep([]*List{l})
	return s
}
