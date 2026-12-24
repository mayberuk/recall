// Package scan is recall's linear search over stripped turns.
//
// Every byte of every tier it was asked to search is examined. Head and tail
// truncation was measured to index 19% of tool-result text, so a term sitting in
// the unindexed middle would be a false negative by construction — the one
// outcome the tool exists to prevent. What makes the narrow default honest is
// that a Result names the tiers it did not cover, so a caller can say so.
package scan

import (
	"github.com/mayberuk/recall/internal/hit"
	"github.com/mayberuk/recall/internal/schema"
)

// Query is one search. The zero value is the safest configuration: the
// conversation tier, stem expansion on, best-partial matching, and
// terms-present-nearby on a miss.
type Query struct {
	// Text is split on whitespace into terms, except inside double quotes,
	// which make a phrase. A turn matches when it carries as many terms as the
	// best turn in the corpus does.
	Text string

	// Tiers is what to search. Empty means the conversation tier alone, which
	// is the coverage contract's default.
	Tiers []schema.Tier

	// Exact matches each term literally, without stem expansion.
	Exact bool

	// AllTerms requires every term, returning nothing rather than the best
	// partial match.
	AllTerms bool

	// Not excludes any turn carrying one of these terms.
	Not []string

	// Keep, when set, restricts the search to the turns it accepts. A rejected
	// turn is still counted in Turns and Sessions, so the coverage line's
	// searched-of-total figures state the narrowing rather than hiding it.
	Keep func(*schema.Turn) bool

	// Again answers as Keep does and is asked in its place on every pass after
	// the first, so that a Keep which counts what it rejects counts a turn once.
	// Nil means Keep itself.
	Again func(*schema.Turn) bool

	// NearbyMax caps the corpus terms reported per missing term on a
	// zero-result search. Zero takes DefaultNearbyMax; negative skips the pass.
	NearbyMax int

	// CountWords asks for the counters that read the scanned text a second
	// time: words, and lines with them. Both are opt-in because both were
	// measured, and a second pass over the folded buffer costs 3.2% to 16.1%
	// depending on the query shape — too much to charge every search for a
	// figure most callers never ask for.
	CountWords bool

	// ListAll keeps every turn in scope when Text holds no term, for a listing.
	ListAll bool

	// PerTurn returns one hit per matched turn, standing for all of its matches
	// (see schema.Hit.Count), instead of one hit per match. Ranking needs only
	// the count and the best match, and a broad query matched 8.1M times in 203k
	// turns.
	PerTurn bool
}

// Match is how a query was read and what the returned turns actually carry. A
// relaxed search is not a silent one: every field here is stated in the
// coverage line.
type Match struct {
	// Terms is what was searched, after phrase grouping and stopword removal.
	Terms []string

	// Dropped is the common words removed from a query of more than two terms.
	Dropped []string

	// Excluded is the --not terms.
	Excluded []string

	// Required is how many terms a returned turn carries. Below Total it means
	// no turn in the corpus carried them all and the best available was kept.
	Required int
	Total    int

	// Carried names the terms the returned turns hold, so a caller reading a
	// relaxed result knows which words the answer is actually about.
	Carried []string

	// Expanded is the terms answered by a word the caller did not type.
	Expanded []Expansion
}

// Expansion is one query term searched under another spelling: what was typed,
// the corpus words put in its place, and how far from the typed term they are.
type Expansion struct {
	Term     string
	Variants []string
	Distance int

	// Synonym marks an expansion from the shipped table rather than edit-distance
	// substitution; Distance is meaningless here and left zero.
	Synonym bool
}

// Relaxed reports whether the search returned turns carrying fewer than every
// term.
func (m Match) Relaxed() bool { return m.Required > 0 && m.Required < m.Total }

// Result is what one search covered and found.
//
// Turns and Sessions count everything handed to Search; TurnsScanned and
// SessionsScanned count the searched tiers alone. Both halves are here because
// the coverage line states both and a second pass to recover one would be a
// chance for the two numbers to disagree.
type Result struct {
	// Hits are every occurrence, in the order the turns arrived and by offset
	// within a turn. Two matches at different offsets in one turn are two hits.
	Hits  []schema.Hit
	Tiers []schema.Tier

	Turns    int
	Sessions int

	TurnsScanned    int
	SessionsScanned int

	// BytesScanned is the text this search read, over exactly the turns
	// TurnsScanned counts. It measures work rather than corpus size: a search
	// that walked the corpus twice reports both walks, which is what Passes is
	// there to explain.
	BytesScanned int64

	// LinesScanned and WordsScanned are populated only when Query.CountWords was
	// set, because both need a pass over the text that BytesScanned does not.
	// WordsCounted covers the pair, and distinguishes the two ways they can be
	// zero — text with no lines or words in it, and a search that was never
	// asked to count either.
	LinesScanned int64
	WordsScanned int64
	WordsCounted bool

	// Passes is how many readings the coverage footer explains: one to find
	// hits, one to explain a short result, one for a substitution re-run.
	// Dividing BytesScanned by Passes does not give corpus size.
	Passes int

	// TurnsBySession is conversation turns per session, counted over every turn
	// handed to Search whatever tiers were searched. It is ranking's
	// concentration denominator, which counts conversation turns only so that a
	// session is not penalised for having used tools.
	TurnsBySession map[string]int

	// Terms is populated when the search came back short: per query term, how
	// many turns carry it, and the closest corpus terms for one none does. A
	// substitution can still fill Hits without emptying it.
	Terms []TermReport

	// Match is how the query was read and what the hits carry.
	Match Match
}

// Unsearched is the tiers this search did not cover, in schema order. A
// coverage line names these, and an empty result with nothing unsearched is a
// different claim from an empty result with a tier left out.
func (r Result) Unsearched() []schema.Tier {
	searched := make(map[schema.Tier]bool, len(r.Tiers))
	for _, t := range r.Tiers {
		searched[t] = true
	}
	var out []schema.Tier
	for _, t := range allTiers {
		if !searched[t] {
			out = append(out, t)
		}
	}
	return out
}

var allTiers = []schema.Tier{schema.TierConversation, schema.TierInvocation, schema.TierResult}

// Tiers is the tier set for a run of `find`: conversation always, the
// invocation tier on --tools, the result tier on --results.
func Tiers(results, tools bool) []schema.Tier {
	out := []schema.Tier{schema.TierConversation}
	if tools {
		out = append(out, schema.TierInvocation)
	}
	if results {
		out = append(out, schema.TierResult)
	}
	return out
}

// Search scans turns already in memory for q and reports both what it found and
// what it covered.
//
// It never returns an error: a search that cannot answer is an empty result with
// its coverage stated, not a failure. A query with no terms matches nothing
// rather than everything.
func Search(turns []schema.Turn, q Query) Result {
	s := newSearch(Slice(turns), q, func() bucket { return &hitList{} })
	res, found, _ := s.run()
	res.Hits = joinHits(found.groups())
	return res
}

// SearchSource is Search over a corpus read in blocks, holding a block per
// worker and a record per matched turn. The hits it returns are one per turn
// whatever q.PerTurn says; Result.Hits is left empty.
func SearchSource(src Source, q Query) (Result, *hit.Set, error) {
	q.PerTurn = true
	set := hit.NewSet()
	var in *hit.Interner
	calls := 0
	s := newSearch(src, q, func() bucket {
		// Buckets are asked for two at a time, by the worker that will fill both.
		if calls%2 == 0 {
			in = set.NewInterner()
		}
		calls++
		return packed{set.NewList(in)}
	})
	res, found, err := s.run()
	if err != nil {
		return Result{}, nil, err
	}
	groups := found.groups()
	lists := make([][]*hit.List, len(groups))
	for i, g := range groups {
		for _, b := range g {
			lists[i] = append(lists[i], b.(packed).List)
		}
	}
	set.Keep(lists...)
	return res, set, nil
}

// Measure is a search for a caller that wants only what it learned: how much of
// the query the corpus carries, and what looking cost. No turn is kept.
func Measure(src Source, q Query) (Result, error) {
	q.PerTurn = true
	res, _, err := newSearch(src, q, func() bucket { return new(counter) }).run()
	return res, err
}

// normalize copies the requested tiers into schema order, dropping repeats and
// anything unrecognised. Copying matters: Result.Tiers is what a caller prints
// as its coverage, and a shared backing array would let one search rewrite
// another's declaration.
func normalize(tiers []schema.Tier) []schema.Tier {
	if len(tiers) == 0 {
		return []schema.Tier{schema.TierConversation}
	}
	asked := make(map[schema.Tier]bool, len(tiers))
	for _, t := range tiers {
		asked[t] = true
	}
	out := make([]schema.Tier, 0, len(allTiers))
	for _, t := range allTiers {
		if asked[t] {
			out = append(out, t)
		}
	}
	if len(out) == 0 {
		return []schema.Tier{schema.TierConversation}
	}
	return out
}

// sessionState is what one session accumulated over the walk. It is held by
// pointer so the common case — consecutive turns of one session — touches the
// map once per session rather than once per turn.
type sessionState struct {
	conversation int
	scanned      bool
}
