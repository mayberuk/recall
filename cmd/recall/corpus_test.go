package main

import (
	"testing"

	"github.com/mayberuk/recall/internal/rank"
	"github.com/mayberuk/recall/internal/render"
	"github.com/mayberuk/recall/internal/scan"
	"github.com/mayberuk/recall/internal/schema"
)

// heldTurns is an archive already in memory: a turn is stored at its place in
// the slice.
type heldTurns []schema.Turn

func (h heldTurns) Turn(at int64, _ int) (schema.Turn, error) { return h[at], nil }
func (h heldTurns) Unknown() []string                         { return nil }
func (h heldTurns) Close() error                              { return nil }

// scopedTurns is turns narrowed to a scope that keep their places in the whole.
type scopedTurns struct {
	scan.Source
	at []int64
}

func (s scopedTurns) Read(i int, dst *schema.Batch) error {
	if err := s.Source.Read(i, dst); err != nil {
		return err
	}
	for j, n := range dst.At {
		dst.At[j] = s.at[n]
	}
	return nil
}

// corpusOf is the corpus openCorpus would return for a scope, over turns already
// in memory.
func corpusOf(sc render.Scope, turns ...schema.Turn) *corpus {
	c := &corpus{
		view: heldTurns(turns), src: scan.Slice(turns),
		scope: &sc, tiers: []schema.Tier{schema.TierConversation},
	}
	keep := repoMatcher(sc)
	if keep == nil {
		return c
	}
	var in []schema.Turn
	var at []int64
	for i := range turns {
		if keep(turns[i].Repo) {
			in, at = append(in, turns[i]), append(at, int64(i))
		}
	}
	c.src = scopedTurns{scan.Slice(in), at}
	c.wide = func() (scan.Source, error) { return scan.Slice(turns), nil }
	return c
}

var everyRepo = render.Scope{All: true}

func searchIn(t *testing.T, c *corpus, q string, f *searchFlags) searched {
	t.Helper()
	s, err := c.search(q, f, rank.Concentration)
	if err != nil {
		t.Fatalf("search %q: %v", q, err)
	}
	return s
}

func elsewhereOf(t *testing.T, c *corpus, q string, f *searchFlags) ([]render.Elsewhere, []render.Term) {
	t.Helper()
	repos, terms, err := c.elsewhere(q, f, *c.scope)
	if err != nil {
		t.Fatalf("elsewhere %q: %v", q, err)
	}
	return repos, terms
}
