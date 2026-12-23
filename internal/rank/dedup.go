package rank

import (
	"hash/maphash"

	"github.com/mayberuk/recall/internal/hit"
	"github.com/mayberuk/recall/internal/schema"
)

// turnKey is what makes two of a session's hits one turn for display, and
// spanKey what makes the second a redundant copy of the first.
//
// One record yields several turns that share its uuid — an assistant text block
// and its thinking block — and each turn's offsets are relative to its own text,
// so uuid plus offset alone collides between them and drops a real hit. A hit is
// therefore a copy of another when its turn's session, uuid, tier and text all
// match and it sits at the same offset and length.
type turnKey struct {
	id   hit.ID
	tier uint32
}

type spanKey struct {
	turn           turnKey
	text           uint64
	textLen        uint32
	offset, length uint32
}

// entry is one matched turn while its session's hits are being read.
type entry struct {
	// rep is its earliest hit in time order, which stands for the turn; best is
	// the hit worth quoting. pos is where rep came in the input.
	rep, best hit.Ref
	pos       uint32
	count     uint32
}

// folder turns one session's hits into its matched turns, reusing its memory
// from one session to the next.
type folder struct {
	set  *hit.Set
	seed maphash.Seed

	spans, turns index
	entries      []entry

	// tierOf numbers the tier of each voice.
	tierOf []uint32
}

func newFolder(set *hit.Set, tierOf []uint32) *folder {
	return &folder{set: set, seed: maphash.MakeSeed(), tierOf: tierOf}
}

func (f *folder) begin(hits int) {
	f.spans.reset(hits)
	f.turns.reset(hits)
	f.entries = f.entries[:0]
}

// repeated reports whether an earlier one of refs is the same hit as refs[pos],
// and otherwise files it. The session is part of what makes a copy, and is
// settled before a hit gets here: 3,402 uuids on one machine carry two session
// ids, because a fork rewrites the session on the records it carries forward,
// and collapsing those would delete the turn from one of the two sessions it
// genuinely belongs to.
func (f *folder) repeated(refs []hit.Ref, pos int, h *hit.Record) bool {
	k := f.spanOf(h)
	_, dup := f.spans.find(maphash.Comparable(f.seed, k), uint32(pos), func(at uint32) bool {
		return f.spanOf(f.set.Rec(refs[at])) == k
	})
	return dup
}

func (f *folder) spanOf(h *hit.Record) spanKey {
	return spanKey{turn: f.turnOf(h), text: h.Text, textLen: h.TextLen, offset: h.Offset, length: h.Length}
}

func (f *folder) turnOf(h *hit.Record) turnKey { return turnKey{h.ID(), f.tierOf[h.Voice]} }

// fold files a hit under its turn, and reports whether it is the turn's first.
//
// The best match is settled in input order, and apart from which hit stands for
// the turn, because a per-turn hit's best match need not be its earliest: two
// turns tying on their best match must be settled by where that match sorts,
// which is by time and then input order, not by where each turn's earliest match
// sorts.
func (f *folder) fold(ref hit.Ref, pos int, h *hit.Record) bool {
	k := f.turnOf(h)
	at, seen := f.turns.find(maphash.Comparable(f.seed, k), uint32(len(f.entries)), func(at uint32) bool {
		return f.turnOf(f.set.Rec(f.entries[at].rep)) == k
	})
	if !seen {
		f.entries = append(f.entries, entry{rep: ref, best: ref, pos: uint32(pos), count: uint32(h.Matches())})
		return true
	}
	e := &f.entries[at]
	e.count += uint32(h.Matches())
	if f.compareHits(h, f.set.Rec(e.rep)) < 0 {
		e.rep, e.pos = ref, uint32(pos)
	}
	if f.better(h, f.set.Rec(e.best)) {
		e.best = ref
	}
	return false
}

// better prefers the occurrence a reader can act on: a whole word over a match
// inside a longer word, and the earliest of equals. Called in input order, it
// settles an exact tie the way a walk in time order would: the older turn wins,
// and between equally old ones the earlier input.
func (f *folder) better(a, b *hit.Record) bool {
	if r := kindRank(a.Kind()) - kindRank(b.Kind()); r != 0 {
		return r > 0
	}
	if a.Offset != b.Offset {
		return a.Offset < b.Offset
	}
	return f.set.CompareTime(a, b) < 0
}

// compareHits is time order: oldest first, undated last.
func (f *folder) compareHits(a, b *hit.Record) int {
	if d := f.set.CompareTime(a, b); d != 0 {
		return d
	}
	if d := f.set.CompareUUID(a, b); d != 0 {
		return d
	}
	return int(a.Lead()) - int(b.Lead())
}

func kindRank(k schema.MatchKind) int {
	switch k {
	case schema.MatchWord:
		return 2
	case schema.MatchPrefix:
		return 1
	default:
		return 0
	}
}
