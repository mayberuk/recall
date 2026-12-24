package scan

import (
	"cmp"
	"math"
	"math/bits"
	"slices"
	"unicode/utf8"

	"github.com/mayberuk/recall/internal/schema"
)

// DefaultNearbyMax is how many corpus terms a missing query term reports.
const DefaultNearbyMax = 8

// The miss path is allowed to cost more than the hit path, because it only runs
// when the caller has nothing and needs a next query. It is still bounded three
// ways: candidateCap on memory, nearbyBudget on bytes tokenized, and minToken on
// what is worth offering. The budget applies to suggestions only — the per-term
// turn counts are exhaustive, because they are a claim about the corpus rather
// than an offer, and an under-counted claim is the dealbreaker shape.
const (
	candidateCap = 4096
	minToken     = 3
)

// nearbyBudget is how many bytes of text the suggestion pass may tokenize. It
// covers the whole conversation tier several times over and stops an all-tier
// miss from tokenizing 173 MB of tool output. A test shrinks it; nothing else
// writes it.
var nearbyBudget = 64 << 20

// TermReport is one query term's fate on a search that found nothing.
type TermReport struct {
	Term string

	// Turns is how many turns in the searched tiers carry this term on its own.
	// A zero-result query where every term has a non-zero count means the terms
	// never co-occur, which is a different next move from a term nothing carries.
	Turns int

	// Nearby is populated only when Turns is zero: corpus terms close to this
	// one, nearest first.
	Nearby []Term
}

// Term is a word that exists in the searched tiers, offered as the next query.
type Term struct {
	// Text is lowercased, because matching is: it is a query to run, not a
	// quotation of the corpus.
	Text string

	// Count is occurrences, not turns: a term worth suggesting is one the corpus
	// uses, and counting turns would need a second dedup pass over the miss path.
	Count int

	// Distance is the edit distance from the query term it is offered for.
	Distance int
}

func nearbyMax(n int) int {
	if n == 0 {
		return DefaultNearbyMax
	}
	return n
}

// substituteDistance is how far a corpus word may sit from what the caller
// typed and still be searched in its place. One edit is a typo; two is often
// a different word, so a neighbour further out stays an offer in the Nearby
// report instead, where the caller decides.
const substituteDistance = 1

// variantsPerTerm caps how many neighbours one term is searched under, so the
// re-run's needle count stays a small multiple of the query's word count.
const variantsPerTerm = 4

// substitutions relies on each report's Nearby list already being ordered
// nearest, then most used, then alphabetically, and stops at the first
// neighbour the distance rules out.
func substitutions(reports []TermReport) []Expansion {
	var out []Expansion
	for _, r := range reports {
		var vars []string
		for _, n := range r.Nearby {
			if n.Distance > substituteDistance || len(vars) == variantsPerTerm {
				break
			}
			vars = append(vars, n.Text)
		}
		if len(vars) > 0 {
			out = append(out, Expansion{Term: r.Term, Variants: vars, Distance: substituteDistance})
		}
	}
	return out
}

// survey explains a zero-result search: what each term matched on its own, and
// for the terms nothing matched, what the corpus does carry near them. It
// returns the work it did alongside, because this is a second reading of the
// corpus and the coverage line reports work rather than corpus size.
//
// Sharing both walks out is safe for a simpler reason than the hit path's: a
// worker only ever accumulates, and the merge is addition, which does not care
// what order it happens in. The one thing it must not move is where the byte
// budget runs out, so allowance settles that by corpus order first.
func (s *search) survey(max int) ([]TermReport, work, error) {
	m := &s.m
	reports := make([]TermReport, len(m.terms))
	for i := range m.terms {
		reports[i].Term = m.terms[i].text
	}
	var done work

	// A single-term search that found nothing proves that term is carried by no
	// turn, so the counting pass would only re-derive a zero.
	if len(m.terms) > 1 {
		counts, err := overBlocks(s.src, &s.mem, nil, func() *counted {
			return &counted{turns: make([]int, len(m.terms))}
		}, func(c *counted, _ int, b *buffers) { s.count(c, b) })
		if err != nil {
			return nil, done, err
		}
		for _, c := range counts {
			for j, n := range c.turns {
				reports[j].Turns += n
			}
			done.absorb(c.work)
		}
	}

	var missing []int
	for i := range reports {
		if reports[i].Turns == 0 {
			missing = append(missing, i)
		}
	}
	if len(missing) == 0 {
		return reports, done, nil
	}
	newGathered := func() *gathered {
		g := &gathered{cols: make([]*collector, len(missing))}
		for i, j := range missing {
			g.cols[i] = newCollector(m.terms[j].text)
		}
		return g
	}

	allowed, err := s.allowance()
	if err != nil {
		return nil, done, err
	}
	parts, err := overBlocks(s.src, &s.mem, func(i int) bool { return allowed[i].bytes > 0 && allowed[i].turns > 0 },
		newGathered, func(g *gathered, i int, b *buffers) { s.gather(g, b, allowed[i]) })
	if err != nil {
		return nil, done, err
	}
	// Even a budget that bought no turns owes every missing term an answer: an
	// empty offer, which is not the same as no report.
	found := newGathered()
	for _, g := range parts {
		for i := range found.cols {
			found.cols[i].absorb(g.cols[i])
		}
		done.absorb(g.work)
	}
	if err := s.regather(found.cols); err != nil {
		return nil, done, err
	}
	for i, j := range missing {
		reports[j].Nearby = found.cols[i].best(max)
	}
	return reports, done, nil
}

// counted and gathered pair a worker's answer with the work it took, so the two
// travel together through the merge and cannot come apart.
type counted struct {
	turns []int
	work  work
}

type gathered struct {
	cols []*collector
	work work
}

// count adds how many turns of a block carry each term on its own. It reads the
// compiled terms and writes nothing shared, so workers need no fork.
func (s *search) count(out *counted, b *buffers) {
	for i := range b.batch.Turns {
		t := &b.batch.Turns[i]
		if !s.inScope(t) {
			continue
		}
		b.folded = fold(b.folded, t.Text)
		out.work.addFolded(t.Text, b.folded, s.q.CountWords)
		for j := range s.m.terms {
			if s.m.terms[j].found(b.folded) {
				out.turns[j]++
			}
		}
	}
}

// gather offers every word of a block, as far as it is allowed, to every
// collector.
func (s *search) gather(out *gathered, b *buffers, allowed allowed) {
	for i := range b.batch.Turns {
		if allowed.bytes <= 0 || i >= allowed.turns {
			return
		}
		t := &b.batch.Turns[i]
		if !s.inScope(t) {
			continue
		}
		allowed.bytes -= int64(len(t.Text))
		b.folded = fold(b.folded, t.Text)
		out.work.addFolded(t.Text, b.folded, s.q.CountWords)
		tokenize(b.folded, func(tok []byte) {
			for _, c := range out.cols {
				c.offer(tok)
			}
		})
	}
}

// regather collects again, one turn at a time in corpus order, for each term
// that had more candidates than the cap. Which of them a full collector keeps
// depends on what it met first, and among several workers that is a matter of
// scheduling.
func (s *search) regather(cols []*collector) error {
	var full []*collector
	for i, c := range cols {
		if c.full || len(c.counts) > candidateCap {
			cols[i] = newCollector(c.term)
			full = append(full, cols[i])
		}
	}
	if len(full) == 0 {
		return nil
	}
	budget, b := int64(nearbyBudget), s.mem.own[0]
	return s.src.Walk(func(_, _ int, t *schema.Turn) bool {
		if budget <= 0 {
			return false
		}
		if !s.inScope(t) {
			return true
		}
		budget -= int64(len(t.Text))
		b.folded = fold(b.folded, t.Text)
		tokenize(b.folded, func(tok []byte) {
			for _, c := range full {
				c.offer(tok)
			}
		})
		return true
	})
}

// allowed is how much of one block the suggestion pass may read: turns up to
// the one that spends the last of bytes, and no more than turns of them.
type allowed struct {
	bytes int64
	turns int
}

// allowance shares the byte budget out over the blocks, in corpus order.
//
// It is settled over the whole corpus before any block is read. A budget each
// worker spent as it went would run out at a different turn on a machine with a
// different core count, and the suggestions would follow it — the one way
// sharing this pass out could change an answer.
//
// fold preserves every byte position, so a turn's folded length is the length of
// its text, and what the first pass read of a block is what it costs here.
func (s *search) allowance() ([]allowed, error) {
	out := make([]allowed, len(s.searched))
	budget := int64(nearbyBudget)
	if !s.src.Interleaved() {
		for i, n := range s.searched {
			out[i] = allowed{bytes: budget, turns: math.MaxInt}
			budget -= n
		}
		return out, nil
	}
	err := s.src.Walk(func(block, index int, t *schema.Turn) bool {
		if budget <= 0 {
			return false
		}
		out[block] = allowed{bytes: math.MaxInt64, turns: index + 1}
		if s.inScope(t) {
			budget -= int64(len(t.Text))
		}
		return true
	})
	return out, err
}

// collector accumulates the corpus terms close to one missing query term.
type collector struct {
	term    string
	mask    uint32
	maxDist int
	prefix  int
	lo, hi  int
	counts  map[string]int

	// full is set once a candidate was turned away for want of room.
	full bool
}

func newCollector(t string) *collector {
	dist := 2
	if len(t) < 5 {
		dist = 1
	}
	// A term nothing carries cannot be a prefix of a term the corpus does carry:
	// that word would have matched it as a substring. So the family rule wants a
	// shared prefix and a divergent ending — "retries" for "retry", 3 edits away.
	prefix := len(t) - 3
	if prefix < minStem {
		prefix = minStem
	}
	lo := len(t) - dist
	if prefix < lo {
		lo = prefix
	}
	if lo < minToken {
		lo = minToken
	}
	return &collector{
		term:    t,
		mask:    maskOf([]byte(t)),
		maxDist: dist,
		prefix:  prefix,
		lo:      lo,
		hi:      len(t) + 4,
		counts:  make(map[string]int, 64),
	}
}

func (c *collector) offer(tok []byte) {
	if len(tok) < c.lo || len(tok) > c.hi {
		return
	}
	if !c.near(tok) {
		return
	}
	if n, ok := c.counts[string(tok)]; ok {
		c.counts[string(tok)] = n + 1
		return
	}
	if len(c.counts) == candidateCap {
		c.full = true
		return
	}
	c.counts[string(tok)] = 1
}

// near is ordered cheapest test first: the shared-prefix family rule needs no
// arithmetic, and the character-set mask rejects most of what survives the
// length window before any edit distance is computed.
func (c *collector) near(tok []byte) bool {
	if commonPrefix(c.term, tok) >= c.prefix {
		return true
	}
	d := len(tok) - len(c.term)
	if d < 0 {
		d = -d
	}
	if d > c.maxDist {
		return false
	}
	if bits.OnesCount32(c.mask^maskOf(tok)) > 2*c.maxDist {
		return false
	}
	return distance(c.term, tok, c.maxDist) <= c.maxDist
}

// absorb folds another worker's counts into c. The union may pass candidateCap,
// which regather then settles. That is rare: on the real corpus the widest query
// shape measured, a five-letter term over all three tiers, where the
// shared-prefix family rule is loosest, reached 70 candidates.
func (c *collector) absorb(other *collector) {
	c.full = c.full || other.full
	for tok, n := range other.counts {
		c.counts[tok] += n
	}
}

func (c *collector) best(max int) []Term {
	out := make([]Term, 0, len(c.counts))
	for text, n := range c.counts {
		out = append(out, Term{
			Text:     text,
			Count:    n,
			Distance: distance(c.term, []byte(text), len(c.term)+len(text)),
		})
	}
	slices.SortFunc(out, func(a, b Term) int {
		if d := cmp.Compare(a.Distance, b.Distance); d != 0 {
			return d
		}
		if d := cmp.Compare(b.Count, a.Count); d != 0 {
			return d
		}
		return cmp.Compare(a.Text, b.Text)
	})
	if max > 0 && len(out) > max {
		out = out[:max]
	}
	return out
}

// tokenize calls fn for every word in folded text. Bytes above ASCII stay inside
// a token: splitting them out would offer half a word in a language whose words
// are not ASCII.
func tokenize(folded []byte, fn func(tok []byte)) {
	start := -1
	for i := 0; i < len(folded); i++ {
		if wordByte(folded[i]) {
			if start < 0 {
				start = i
			}
			continue
		}
		if start >= 0 {
			fn(folded[start:i])
			start = -1
		}
	}
	if start >= 0 {
		fn(folded[start:])
	}
}

func wordByte(c byte) bool {
	switch {
	case c >= 'a' && c <= 'z', c >= '0' && c <= '9':
		return true
	case c >= utf8.RuneSelf:
		return true
	}
	return false
}

// maskOf is a set of the character classes a word uses: one bit per lowercase
// letter, one for digits, one for everything else. Two words within edit
// distance d differ by at most 2d bits, so this rejects most candidates without
// touching the distance table.
func maskOf(tok []byte) uint32 {
	var mask uint32
	for _, c := range tok {
		switch {
		case c >= 'a' && c <= 'z':
			mask |= 1 << (c - 'a')
		case c >= '0' && c <= '9':
			mask |= 1 << 26
		default:
			mask |= 1 << 27
		}
	}
	return mask
}

func commonPrefix(a string, b []byte) int {
	n := len(a)
	if len(b) < n {
		n = len(b)
	}
	for i := 0; i < n; i++ {
		if a[i] != b[i] {
			return i
		}
	}
	return n
}

// distance is Levenshtein, abandoned once every cell in a row exceeds limit.
func distance(a string, b []byte, limit int) int {
	if len(a) == 0 {
		return len(b)
	}
	if len(b) == 0 {
		return len(a)
	}
	prev := make([]int, len(a)+1)
	cur := make([]int, len(a)+1)
	for i := range prev {
		prev[i] = i
	}
	for j := 1; j <= len(b); j++ {
		cur[0] = j
		best := cur[0]
		for i := 1; i <= len(a); i++ {
			sub := prev[i-1]
			if a[i-1] != b[j-1] {
				sub++
			}
			m := sub
			if d := prev[i] + 1; d < m {
				m = d
			}
			if d := cur[i-1] + 1; d < m {
				m = d
			}
			cur[i] = m
			if m < best {
				best = m
			}
		}
		if best > limit {
			return limit + 1
		}
		prev, cur = cur, prev
	}
	return prev[len(a)]
}
