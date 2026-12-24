package rank

import (
	"cmp"
	"slices"
	"strings"
	"time"

	"github.com/mayberuk/recall/internal/hit"
	"github.com/mayberuk/recall/internal/schema"
)

// Facet is one value of a facet field: how many deduped hits carry it and how
// many sessions those hits fall in. Value is the field as it appears, empty
// string included — rank does not invent a label for a field a record omitted.
type Facet struct {
	Value    string
	Hits     int
	Sessions int
}

// Facets summarises the ranked hits over the fields a hit carries. The richer
// facets the raw records hold — pr-link, attributionSkill/attributionPlugin,
// custom-title/ai-title, relocated — are absent from the pinned Turn schema and
// so cannot reach here.
type Facets struct {
	Repo   []Facet
	Author []Facet
	Tier   []Facet
	Branch []Facet

	// Month is the dated hits by calendar month in UTC, written 2006-01 and
	// oldest first.
	Month []Facet
}

// field is one facet in the making. Sessions are ranked one at a time, so how
// many sessions carry a value is how many of them had any hit with it.
type field struct {
	hits, sessions tally

	// here is the session being ranked.
	here tally
}

func (f *field) add(id uint32, by int) { f.here.add(id, by) }

// close adds the finished session in and clears it.
func (f *field) close() {
	for _, id := range f.here.used {
		f.hits.add(id, f.here.n[id])
		f.sessions.add(id, 1)
	}
	f.here.reset()
}

func (f *field) facets(name func(id uint32) string) []Facet {
	out := make([]Facet, 0, len(f.hits.used))
	for _, id := range f.hits.used {
		out = append(out, Facet{Value: name(id), Hits: f.hits.n[id], Sessions: f.sessions.n[id]})
	}
	slices.SortFunc(out, func(a, b Facet) int {
		if d := cmp.Compare(b.Hits, a.Hits); d != 0 {
			return d
		}
		return cmp.Compare(a.Value, b.Value)
	})
	return out
}

// dominant is the open session's most common value, preferring a present one
// over an absent one at equal count and breaking any remaining tie lexically.
func (f *field) dominant(name func(id uint32) string) string {
	best, most := "", 0
	for _, id := range f.here.used {
		n, v := f.here.n[id], name(id)
		if n > most || (n == most && v != "" && (best == "" || v < best)) {
			best, most = v, n
		}
	}
	return best
}

// speakers numbers the authors and tiers of a set's voices apart.
type speakers struct {
	authors  []schema.Author
	tiers    []schema.Tier
	authorOf []uint32
	tierOf   []uint32
	subagent []bool
}

func speakersOf(set *hit.Set) speakers {
	var s speakers
	for v := range set.Voices() {
		author, tier := set.Voice(uint32(v))
		var a, t uint32
		s.authors, a = numbered(s.authors, author)
		s.tiers, t = numbered(s.tiers, tier)
		s.authorOf, s.tierOf = append(s.authorOf, a), append(s.tierOf, t)
		s.subagent = append(s.subagent, set.Subagent(uint32(v)))
	}
	return s
}

func numbered[T comparable](list []T, v T) ([]T, uint32) {
	i := slices.Index(list, v)
	if i < 0 {
		i, list = len(list), append(list, v)
	}
	return list, uint32(i)
}

// calendar numbers months. Hits next to each other mostly share a day, so the
// last day's answer is kept.
type calendar struct {
	months []string
	day    int64
	last   uint32
}

const secondsPerDay = 24 * 60 * 60

func (c *calendar) month(t time.Time) uint32 {
	// Zero is no day yet, which costs the first of January 1970 its shortcut.
	day := t.Unix() / secondsPerDay
	if day <= 0 || day != c.day {
		c.months, c.last = numbered(c.months, t.UTC().Format("2006-01"))
		c.day = day
	}
	return c.last
}

func byValue(a, b Facet) int { return strings.Compare(a.Value, b.Value) }
