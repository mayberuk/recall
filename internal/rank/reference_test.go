package rank_test

import (
	"cmp"
	"maps"
	"math"
	"slices"
	"strings"
	"time"

	records "github.com/mayberuk/recall/internal/hit"
	"github.com/mayberuk/recall/internal/rank"
	"github.com/mayberuk/recall/internal/schema"
)

// The reference ranks the hits themselves with a map for every question it
// asks. It is the ranking rank.Rank must reproduce from packed records, and it
// is allowed to be slow so that it can be read.

type refMatched struct {
	hit         schema.Hit
	occurrences int
	signal      float64
}

type refSession struct {
	rank.Session
	turns []refMatched
}

type refResult struct {
	sessions            []refSession
	facets              rank.Facets
	hitCount, redundant int
	unknown             []string
}

type refKey struct {
	session, uuid, tier, text string
	offset, length            int
}

func refMatches(h schema.Hit) int { return max(h.Count, 1) }

func refLead(h schema.Hit) int {
	if h.Count > 1 {
		return h.First
	}
	return h.Offset
}

func refRank(hits []schema.Hit, turns map[string]int, mode rank.Mode) refResult {
	var out refResult
	seen := map[refKey]bool{}
	var kept []schema.Hit
	bySession := map[string][]schema.Hit{}
	for _, h := range hits {
		k := refKey{h.Session, h.UUID, string(h.Tier), h.Text, h.Offset, h.Length}
		if seen[k] {
			out.redundant += refMatches(h)
			continue
		}
		seen[k] = true
		kept = append(kept, h)
		bySession[h.Session] = append(bySession[h.Session], h)
		out.hitCount += refMatches(h)
	}
	for _, id := range slices.Sorted(maps.Keys(bySession)) {
		s := refRankSession(id, bySession[id], turns)
		if !s.TurnsKnown {
			out.unknown = append(out.unknown, id)
		}
		out.sessions = append(out.sessions, s)
	}
	refSort(out.sessions, mode)
	out.facets = rank.Facets{
		Repo:   refFacet(kept, func(h schema.Hit) (string, bool) { return h.Repo, true }),
		Author: refFacet(kept, func(h schema.Hit) (string, bool) { return string(h.Author), true }),
		Tier:   refFacet(kept, func(h schema.Hit) (string, bool) { return string(h.Tier), true }),
		Branch: refFacet(kept, func(h schema.Hit) (string, bool) { return h.Branch, true }),
		Month: refFacet(kept, func(h schema.Hit) (string, bool) {
			ts, err := time.Parse(time.RFC3339, h.TS)
			return ts.UTC().Format("2006-01"), err == nil
		}),
	}
	slices.SortFunc(out.facets.Month, func(a, b rank.Facet) int { return cmp.Compare(a.Value, b.Value) })
	return out
}

func refRankSession(id string, hits []schema.Hit, turns map[string]int) refSession {
	s := refSession{Session: rank.Session{ID: id}}
	repos, branches, conversation := map[string]int{}, map[string]int{}, map[string]bool{}
	for _, h := range hits {
		n := refMatches(h)
		s.HitCount += n
		if h.Author == schema.AuthorAgent {
			s.AgentHits += n
		}
		repos[h.Repo] += n
		branches[h.Branch] += n
		if h.Tier == schema.TierConversation {
			conversation[h.UUID] = true
		}
		ts, err := time.Parse(time.RFC3339, h.TS)
		if err != nil {
			continue
		}
		if !s.Dated || ts.Before(s.First) {
			s.First = ts
		}
		if !s.Dated || ts.After(s.Last) {
			s.Last = ts
		}
		s.Dated = true
	}
	s.Repo, s.Branch = refDominant(repos), refDominant(branches)
	s.HitTurns = len(conversation)
	s.Turns, s.TurnsKnown = s.HitTurns, turns[id] > 0
	if s.TurnsKnown {
		s.Turns = max(turns[id], s.HitTurns)
	}
	s.turns = refCollapse(hits)
	total := 0.0
	for _, m := range s.turns {
		total += m.signal
	}
	s.Score = rank.Score(total, s.Turns)
	return s
}

// refCollapse is one entry per (uuid, tier), in the order of each one's earliest
// hit, carrying the best match of all of them.
func refCollapse(hits []schema.Hit) []refMatched {
	groups := map[[2]string][]schema.Hit{}
	for _, h := range hits {
		k := [2]string{h.UUID, string(h.Tier)}
		groups[k] = append(groups[k], h)
	}
	sorted := slices.Clone(hits)
	slices.SortStableFunc(sorted, func(a, b schema.Hit) int {
		return cmp.Or(refCompareTS(a.TS, b.TS), strings.Compare(a.UUID, b.UUID), cmp.Compare(refLead(a), refLead(b)))
	})
	kinds := []schema.MatchKind{schema.MatchWord, schema.MatchPrefix, schema.MatchInside}
	var out []refMatched
	for _, h := range sorted {
		k := [2]string{h.UUID, string(h.Tier)}
		group, ok := groups[k]
		if !ok {
			continue
		}
		delete(groups, k)
		m := refMatched{hit: h}
		best := slices.MinFunc(group, func(a, b schema.Hit) int {
			return cmp.Or(
				cmp.Compare(slices.Index(kinds, a.Match), slices.Index(kinds, b.Match)),
				cmp.Compare(a.Offset, b.Offset),
				refCompareTS(a.TS, b.TS),
			)
		})
		for _, g := range group {
			m.occurrences += refMatches(g)
		}
		m.hit.Offset, m.hit.Length, m.hit.Match = best.Offset, best.Length, best.Match
		m.signal = rank.Signal(h.Terms, h.Author, best.Match, len(h.Text))
		out = append(out, m)
	}
	return out
}

func refCompareTS(a, b string) int {
	at, aerr := time.Parse(time.RFC3339, a)
	bt, berr := time.Parse(time.RFC3339, b)
	switch {
	case aerr == nil && berr == nil:
		return at.Compare(bt)
	case aerr == nil:
		return -1
	case berr == nil:
		return 1
	}
	return 0
}

func refDominant(counts map[string]int) string {
	values := slices.Sorted(maps.Keys(counts))
	return slices.MinFunc(values, func(a, b string) int {
		if d := cmp.Compare(counts[b], counts[a]); d != 0 {
			return d
		}
		if (a == "") != (b == "") {
			if a == "" {
				return 1
			}
			return -1
		}
		return strings.Compare(a, b)
	})
}

func refFacet(hits []schema.Hit, value func(schema.Hit) (string, bool)) []rank.Facet {
	counts, sessions := map[string]int{}, map[string]map[string]bool{}
	for _, h := range hits {
		v, ok := value(h)
		if !ok {
			continue
		}
		counts[v] += refMatches(h)
		if sessions[v] == nil {
			sessions[v] = map[string]bool{}
		}
		sessions[v][h.Session] = true
	}
	out := []rank.Facet{}
	for v, n := range counts {
		out = append(out, rank.Facet{Value: v, Hits: n, Sessions: len(sessions[v])})
	}
	slices.SortFunc(out, func(a, b rank.Facet) int {
		return cmp.Or(cmp.Compare(b.Hits, a.Hits), cmp.Compare(a.Value, b.Value))
	})
	return out
}

func refSort(sessions []refSession, mode rank.Mode) {
	first := func(yes, no bool) int {
		if yes == no {
			return 0
		}
		if yes {
			return -1
		}
		return 1
	}
	slices.SortFunc(sessions, func(a, b refSession) int {
		if d := first(a.Dated, b.Dated); d != 0 {
			return d
		}
		d := 0
		switch mode {
		case rank.Chronological:
			d = a.First.Compare(b.First)
		case rank.Recent:
			d = b.Last.Compare(a.Last)
		default:
			d = cmp.Or(first(a.TurnsKnown, b.TurnsKnown), cmp.Compare(b.Score, a.Score),
				cmp.Compare(b.HitCount, a.HitCount), b.Last.Compare(a.Last))
		}
		return cmp.Or(d, strings.Compare(a.ID, b.ID))
	})
}

// best is the session's n most worthwhile turns in the order they happened.
func (s refSession) best(n int) []refMatched {
	order := make([]int, len(s.turns))
	for i := range order {
		order[i] = i
	}
	slices.SortStableFunc(order, func(a, b int) int {
		return cmp.Or(cmp.Compare(s.turns[b].signal, s.turns[a].signal),
			cmp.Compare(s.turns[b].occurrences, s.turns[a].occurrences))
	})
	order = order[:min(n, len(order))]
	slices.Sort(order)
	out := []refMatched{}
	for _, i := range order {
		out = append(out, s.turns[i])
	}
	return out
}

type refPassage struct {
	refMatched
	session string
}

// best is every session's turns in one ranking.
func (r refResult) best(n int) []refPassage {
	type scored struct {
		refPassage
		score float64
	}
	var all []scored
	for _, s := range r.sessions {
		for _, m := range s.turns {
			all = append(all, scored{refPassage{m, s.ID}, s.Score})
		}
	}
	slices.SortStableFunc(all, func(a, b scored) int {
		return cmp.Or(cmp.Compare(b.signal, a.signal), cmp.Compare(b.occurrences, a.occurrences),
			cmp.Compare(b.score, a.score), strings.Compare(b.hit.TS, a.hit.TS))
	})
	out := []refPassage{}
	for _, p := range all[:min(n, len(all))] {
		out = append(out, p.refPassage)
	}
	return out
}

// rankHits ranks hits already in memory. A ranked turn's At is then the hit's
// place in the slice.
func rankHits(hits []schema.Hit, turns map[string]int, mode rank.Mode) rank.Result {
	return rank.Rank(records.Of(hits), turns, mode)
}

// everyTurn is all of a session's matched turns in the order they happened.
func everyTurn(s rank.Session) []rank.Matched { return s.Best(math.MaxInt) }
