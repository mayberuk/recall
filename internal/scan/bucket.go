package scan

import (
	"cmp"
	"slices"

	"github.com/mayberuk/recall/internal/hit"
	"github.com/mayberuk/recall/internal/schema"
)

// bucket collects one worker's matched turns at one term count.
type bucket interface {
	// Add takes a turn found in the given block, or one of its matches.
	Add(block int, t *schema.Turn, at int64, m hit.Match)
	Drop()
	Len() int
}

// packed is a bucket of compact records.
type packed struct{ *hit.List }

// counter is a bucket that keeps only how many it was given.
type counter int

func (c *counter) Add(int, *schema.Turn, int64, hit.Match) { *c++ }
func (c *counter) Drop()                                   { *c = 0 }
func (c *counter) Len() int                                { return int(*c) }

// hitList is a bucket of hits that point at their turns, for a corpus that
// stays in memory.
type hitList struct{ blocks []blockHits }

type blockHits struct {
	block int
	hits  []schema.Hit
}

func (l *hitList) Add(block int, t *schema.Turn, _ int64, m hit.Match) {
	n := len(l.blocks)
	if n == 0 || l.blocks[n-1].block != block {
		l.blocks = append(l.blocks, blockHits{block: block})
		n++
	}
	b := &l.blocks[n-1]
	b.hits = append(b.hits, schema.Hit{
		Turn: t, Offset: m.Offset, Length: m.Length, Match: m.Kind, Terms: m.Terms, Count: m.Count, First: m.First,
	})
}

func (l *hitList) Drop() { l.blocks = nil }

func (l *hitList) Len() int {
	n := 0
	for _, b := range l.blocks {
		n += len(b.hits)
	}
	return n
}

// joinHits lays the groups end to end, each in block order.
func joinHits(groups [][]bucket) []schema.Hit {
	var blocks []blockHits
	total := 0
	for _, g := range groups {
		from := len(blocks)
		for _, b := range g {
			blocks = append(blocks, b.(*hitList).blocks...)
			total += b.Len()
		}
		slices.SortFunc(blocks[from:], func(a, b blockHits) int { return cmp.Compare(a.block, b.block) })
	}
	// One block's hits are already the answer, and a search that matches often
	// has more hit bytes than corpus bytes.
	if len(blocks) == 1 {
		return blocks[0].hits
	}
	if total == 0 {
		return nil
	}
	out := make([]schema.Hit, 0, total)
	for _, b := range blocks {
		out = append(out, b.hits...)
	}
	return out
}
