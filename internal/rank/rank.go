// Package rank turns scan hits into ranked sessions with facet counts.
//
// The session is the unit of result: 947 of 1,077 files are subagent
// transcripts and 6 files carry two sessions, so a file is never one. Counts
// deduplicate by record uuid first, because 17,659 records exist in more than
// one file and a count that skips that perturbs the ranking it feeds.
package rank

import (
	"cmp"
	"slices"
	"time"

	"github.com/mayberuk/recall/internal/hit"
	"github.com/mayberuk/recall/internal/schema"
)

// Mode is how ranked sessions are ordered. Sort follows the verb — find is
// Concentration, when is Chronological — and --sort recent overrides either, so
// the caller names the order instead of re-sorting the result. Any other value
// is ranked as Concentration and Result.Mode reports what was applied.
type Mode string

const (
	Concentration Mode = "concentration"
	Chronological Mode = "chronological"
	Recent        Mode = "recent"
)

// Matched is the display unit: one turn the query matched, however many times
// it matched inside it. Six terms landing in one long turn used to print as six
// windows onto the same sentence at sliding offsets, which reads as six results
// and is one.
type Matched struct {
	// At is where the turn is stored and TextLen how long its text is, which is
	// what reading it back takes.
	At      int64
	TextLen int

	// Offset, Length and Kind are the best of the turn's matches: a whole word
	// ahead of a match inside a longer word, earliest first. Occurrences is how
	// many there are.
	Offset, Length int
	Kind           schema.MatchKind
	Terms          int
	Occurrences    int

	// Signal is what the turn is worth, and is what both the session's score and
	// the choice of which turns to print are built on.
	Signal float64
}

// Session is one ranked session with its subagent hits folded in. Repo and
// Branch are the dominant value among its hits, since a session can span both.
type Session struct {
	ID         string
	Repo       string
	Branch     string
	HitCount   int
	HitTurns   int // distinct conversation turns the hits occupy: the denominator's floor
	Turns      int // denominator actually used
	TurnsKnown bool
	AgentHits  int
	Score      float64
	First      time.Time
	Last       time.Time
	Dated      bool

	// matched is the turns, oldest first and undated last.
	set     *hit.Set
	matched []matched
}

// matched is one of a session's turns: the hit that stands for it, and the hit
// that places its best match, which is nearly always the same one.
type matched struct {
	rep, best hit.Ref
	count     uint32
}

// Result is the ranked outcome. Redundant is how many duplicate record copies
// dedup dropped, and UnknownTurns names the sessions the caller supplied no
// usable turn count for — those rank below every session that has one, so a
// missing denominator can only demote a session, never promote it.
type Result struct {
	Mode         Mode
	Sessions     []Session
	Facets       Facets
	HitCount     int
	Redundant    int
	UnknownTurns []string
}

// Rank deduplicates the hits, groups them by session, scores each session and
// orders the result by mode. Turns holds conversation turns per session, which
// must come from the caller: counting tool-result records in the denominator
// would penalise a session for using tools.
//
// The result reads the set for as long as it is used.
func Rank(set *hit.Set, turns map[string]int, mode Mode) Result {
	who := speakersOf(set)
	r := ranker{set: set, turns: turns, who: who, folder: newFolder(set, who.tierOf)}
	for _, refs := range bySession(set) {
		r.rank(refs)
	}
	slices.Sort(r.out.UnknownTurns)
	r.out.Mode = normalize(mode)
	sortSessions(r.out.Sessions, r.out.Mode)
	r.out.Facets = Facets{
		Repo:   r.repo.facets(set.Name),
		Author: r.author.facets(func(id uint32) string { return string(who.authors[id]) }),
		Tier:   r.tier.facets(func(id uint32) string { return string(who.tiers[id]) }),
		Branch: r.branch.facets(set.Name),
		Month:  r.month.facets(func(id uint32) string { return r.months.months[id] }),
	}
	slices.SortFunc(r.out.Facets.Month, byValue)
	return r.out
}

// bySession is the set's hits a session at a time, each session's in the order
// the search found them.
func bySession(set *hit.Set) [][]hit.Ref {
	sizes := make([]int, set.Names())
	sessions := 0
	set.Each(func(_ hit.Ref, h *hit.Record) {
		if sizes[h.Session] == 0 {
			sessions++
		}
		sizes[h.Session]++
	})
	all := make([]hit.Ref, set.Len())
	out := make([][]hit.Ref, 0, sessions)
	at := make([]int, len(sizes))
	for id, n := range sizes {
		if n == 0 {
			continue
		}
		at[id] = len(out)
		out = append(out, all[:0:n])
		all = all[n:]
	}
	set.Each(func(ref hit.Ref, h *hit.Record) {
		out[at[h.Session]] = append(out[at[h.Session]], ref)
	})
	return out
}

// ranker ranks a set's sessions one after another, reusing its memory.
type ranker struct {
	set    *hit.Set
	turns  map[string]int
	who    speakers
	folder *folder
	months calendar

	repo, author, tier, branch, month field

	out Result
}

func (r *ranker) rank(refs []hit.Ref) {
	s := Session{ID: r.set.Name(r.set.Rec(refs[0]).Session), set: r.set}
	f := r.folder
	f.begin(len(refs))
	conversation := slices.Index(r.who.tiers, schema.TierConversation)
	for pos, ref := range refs {
		h := r.set.Rec(ref)
		n := h.Matches()
		if f.repeated(refs, pos, h) {
			r.out.Redundant += n
			continue
		}
		s.HitCount += n
		author, tier := r.who.authorOf[h.Voice], r.who.tierOf[h.Voice]
		if r.who.authors[author] == schema.AuthorAgent {
			s.AgentHits += n
		}
		r.repo.add(h.Repo, n)
		r.branch.add(h.Branch, n)
		r.author.add(author, n)
		r.tier.add(tier, n)
		if ts, ok := r.set.Time(h); ok {
			r.month.add(r.months.month(ts), n)
			if !s.Dated || ts.Before(s.First) {
				s.First = ts
			}
			if !s.Dated || ts.After(s.Last) {
				s.Last = ts
			}
			s.Dated = true
		}
		if f.fold(ref, pos, h) && int(tier) == conversation {
			s.HitTurns++
		}
	}
	s.Repo, s.Branch = r.repo.dominant(r.set.Name), r.branch.dominant(r.set.Name)
	for _, facet := range []*field{&r.repo, &r.branch, &r.author, &r.tier, &r.month} {
		facet.close()
	}

	s.matched = f.matched()
	signal := 0.0
	for i := range s.matched {
		signal += s.signal(i)
	}
	s.Turns, s.TurnsKnown = denominator(r.turns, s.ID, s.HitTurns)
	s.Score = Score(signal, s.Turns)
	if !s.TurnsKnown {
		r.out.UnknownTurns = append(r.out.UnknownTurns, s.ID)
	}
	r.out.HitCount += s.HitCount
	r.out.Sessions = append(r.out.Sessions, s)
}

// matched is the turns filed since begin, in time order.
func (f *folder) matched() []matched {
	slices.SortFunc(f.entries, func(a, b entry) int {
		if d := f.compareHits(f.set.Rec(a.rep), f.set.Rec(b.rep)); d != 0 {
			return d
		}
		return cmp.Compare(a.pos, b.pos)
	})
	out := make([]matched, len(f.entries))
	for i, e := range f.entries {
		out[i] = matched{rep: e.rep, best: e.best, count: e.count}
	}
	return out
}

// signal is what the session's i-th matched turn is worth.
func (s *Session) signal(i int) float64 {
	rep := s.set.Rec(s.matched[i].rep)
	author, _ := s.set.Voice(rep.Voice)
	worth := Signal(int(rep.Terms), author, s.set.Rec(s.matched[i].best).Kind(), int(rep.TextLen))
	if rep.SearchOnly() {
		worth *= searchWeight
	}
	return worth
}

func (s *Session) at(i int) Matched {
	m := s.matched[i]
	rep, best := s.set.Rec(m.rep), s.set.Rec(m.best)
	return Matched{
		At: rep.At, TextLen: int(rep.TextLen),
		Offset: int(best.Offset), Length: int(best.Length), Kind: best.Kind(),
		Terms: int(rep.Terms), Occurrences: int(m.count), Signal: s.signal(i),
	}
}

// Matched is how many of the session's turns the query matched.
func (s *Session) Matched() int { return len(s.matched) }

// Best is the session's n most worthwhile matched turns, returned in the order
// they happened. Taking the first n chronologically is what buried the answer:
// the injected preamble at the top of a session outranked nothing, it merely
// came first.
func (s *Session) Best(n int) []Matched {
	if n <= 0 {
		return nil
	}
	type worth struct {
		i      int
		signal float64
	}
	picked := top(n, func(a, b worth) int {
		if d := cmp.Compare(b.signal, a.signal); d != 0 {
			return d
		}
		return cmp.Compare(s.matched[b.i].count, s.matched[a.i].count)
	}, func(offer func(worth)) {
		for i := range s.matched {
			offer(worth{i, s.signal(i)})
		}
	})
	slices.SortFunc(picked, func(a, b worth) int { return cmp.Compare(a.i, b.i) })
	out := make([]Matched, len(picked))
	for i, w := range picked {
		out[i] = s.at(w.i)
	}
	return out
}

// Passage is one matched turn with the session it came from.
type Passage struct {
	Matched
	Session *Session
}

// Matched is how many turns the query matched over every session.
func (r *Result) Matched() int {
	n := 0
	for i := range r.Sessions {
		n += r.Sessions[i].Matched()
	}
	return n
}

// Best is the n most worthwhile turns of every session in one ranking. A turn's
// own worth leads, because the question is which passage answers it; the
// session's concentration breaks ties, so a turn from a session that is about
// the topic beats an identical turn from one that mentioned it once.
func (r *Result) Best(n int) []Passage {
	type worth struct {
		s      *Session
		i      int
		signal float64
	}
	picked := top(n, func(a, b worth) int {
		x, y := a.s.matched[a.i], b.s.matched[b.i]
		if d := cmp.Compare(b.signal, a.signal); d != 0 {
			return d
		}
		if d := cmp.Compare(y.count, x.count); d != 0 {
			return d
		}
		if d := cmp.Compare(b.s.Score, a.s.Score); d != 0 {
			return d
		}
		return a.s.set.CompareStamp(b.s.set.Rec(y.rep), a.s.set.Rec(x.rep))
	}, func(offer func(worth)) {
		for i := range r.Sessions {
			s := &r.Sessions[i]
			for j := range s.matched {
				offer(worth{s, j, s.signal(j)})
			}
		}
	})
	out := make([]Passage, len(picked))
	for i, w := range picked {
		out[i] = Passage{Matched: w.s.at(w.i), Session: w.s}
	}
	return out
}

// denominator prefers the caller's count but never lets it fall below the
// conversation turns the hits themselves prove exist. A count that is absent or
// non-positive contradicts a session that has hits, so it is reported unknown
// rather than divided by.
func denominator(turns map[string]int, id string, hitTurns int) (int, bool) {
	supplied, ok := turns[id]
	if !ok || supplied <= 0 {
		return hitTurns, false
	}
	return max(supplied, hitTurns), true
}

func normalize(mode Mode) Mode {
	switch mode {
	case Chronological, Recent:
		return mode
	default:
		return Concentration
	}
}

func sortSessions(sessions []Session, mode Mode) {
	slices.SortFunc(sessions, func(a, b Session) int {
		if d := compareDated(a, b); d != 0 {
			return d
		}
		switch mode {
		case Chronological:
			if d := a.First.Compare(b.First); d != 0 {
				return d
			}
		case Recent:
			if d := b.Last.Compare(a.Last); d != 0 {
				return d
			}
		default:
			if d := boolCompare(b.TurnsKnown, a.TurnsKnown); d != 0 {
				return d
			}
			if d := cmp.Compare(b.Score, a.Score); d != 0 {
				return d
			}
			if d := cmp.Compare(b.HitCount, a.HitCount); d != 0 {
				return d
			}
			if d := b.Last.Compare(a.Last); d != 0 {
				return d
			}
		}
		return cmp.Compare(a.ID, b.ID)
	})
}

// compareDated keeps undated sessions last in every mode: a zero timestamp
// would otherwise sort first in Chronological and claim to be the oldest.
func compareDated(a, b Session) int {
	if a.Dated == b.Dated {
		return 0
	}
	return boolCompare(b.Dated, a.Dated)
}

func boolCompare(a, b bool) int {
	switch {
	case a == b:
		return 0
	case a:
		return 1
	default:
		return -1
	}
}
