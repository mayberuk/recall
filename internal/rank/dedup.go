package rank

import "github.com/mayberuk/recall/internal/schema"

// One record yields several turns that share its uuid — an assistant text block
// and its thinking block — and each turn's offsets are relative to its own text,
// so uuid plus offset alone collides between them and drops a real hit. A hit is
// therefore a copy of another when its turn's session, uuid, tier and text all
// match and it sits at the same offset and length.
type turnKey struct {
	session string
	uuid    string
	tier    schema.Tier
	text    string
}

type spanKey struct {
	turn           int32
	offset, length int
}

// Dedup returns the hits with redundant copies of a record removed, in input
// order, plus the number of matches dropped. The key is deliberately not the uuid alone:
// 3,402 uuids on this machine carry two different sessionIds, because a fork
// rewrites the session on the records it carries forward, and collapsing those
// would delete the turn from one of the two sessions it genuinely belongs to.
//
// A turn's hits arrive together, so a turn whose hits form one unbroken run can
// only repeat a span inside that run, and needs no entry per hit. Only a turn
// whose copies appear in more than one run — a record held twice — pays for a
// set over its spans: a broad query is millions of hits and almost none of them.
func Dedup(hits []schema.Hit) ([]schema.Hit, int) {
	turns := 0
	for i := range hits {
		if i == 0 || hits[i].Turn != hits[i-1].Turn {
			turns++
		}
	}
	index := make(map[turnKey]int32, turns)
	runs := make([]int32, 0, turns)
	id := func(i int) int32 {
		h := &hits[i]
		k := turnKey{h.Session, h.UUID, h.Tier, h.Text}
		v, ok := index[k]
		if !ok {
			v = int32(len(runs))
			index[k] = v
			runs = append(runs, 0)
		}
		return v
	}
	// Runs are counted per turn pointer, not per content id: two adjacent copies
	// of one turn then take the set path below rather than one long run whose
	// second copy, restarting its offsets, walks the whole run for every span.
	for i := range hits {
		if i > 0 && hits[i].Turn == hits[i-1].Turn {
			continue
		}
		runs[id(i)]++
	}

	kept := make([]schema.Hit, 0, len(hits))
	dropped := 0
	var seen map[spanKey]struct{}
	runStart, cur, ascending := 0, int32(-1), true
	prev := int32(-1)
	for i, h := range hits {
		if i == 0 || h.Turn != hits[i-1].Turn {
			cur = id(i)
		}
		if runs[cur] > 1 {
			prev = -1
			if seen == nil {
				seen = map[spanKey]struct{}{}
			}
			k := spanKey{cur, h.Offset, h.Length}
			if _, dup := seen[k]; dup {
				dropped += Matches(h)
				continue
			}
			seen[k] = struct{}{}
			kept = append(kept, h)
			continue
		}
		if cur != prev {
			runStart, prev, ascending = len(kept), cur, true
		}
		if repeats(kept[runStart:], h, &ascending) {
			dropped += Matches(h)
			continue
		}
		kept = append(kept, h)
	}
	return kept, dropped
}

// Matches is how many matches h stands for: its Count from a per-turn search,
// one otherwise.
func Matches(h schema.Hit) int {
	return max(h.Count, 1)
}

// lead is the offset h sorts by: its earliest match.
func lead(h schema.Hit) int {
	if h.Count > 1 {
		return h.First
	}
	return h.Offset
}

// repeats reports whether run already holds h's span. The matcher emits a turn's
// spans in ascending order, so the common case is one comparison against the
// last; anything out of order falls back to a walk of the run.
func repeats(run []schema.Hit, h schema.Hit, ascending *bool) bool {
	if len(run) == 0 {
		return false
	}
	last := run[len(run)-1]
	if *ascending {
		if h.Offset > last.Offset || (h.Offset == last.Offset && h.Length > last.Length) {
			return false
		}
		if h.Offset == last.Offset && h.Length == last.Length {
			return true
		}
		*ascending = false
	}
	for _, k := range run {
		if k.Offset == h.Offset && k.Length == h.Length {
			return true
		}
	}
	return false
}
