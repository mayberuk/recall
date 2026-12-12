package rank_test

import (
	"fmt"
	"math/rand/v2"
	"reflect"
	"testing"

	"github.com/mayberuk/recall/internal/rank"
	"github.com/mayberuk/recall/internal/scan"
	"github.com/mayberuk/recall/internal/schema"
)

// A per-turn search must rank exactly as the per-match search it replaces: the
// same sessions, scores, counts, facets and printed turns, down to which turn
// and which match each printed entry shows.
func TestPerTurnHitsRankAsPerMatchHits(t *testing.T) {
	queries := []string{"build", "build test", "test", "contest build zebra", "builds"}
	tiers := []schema.Tier{schema.TierConversation, schema.TierInvocation, schema.TierResult}
	for seed := range uint64(300) {
		turns := randomTurns(rand.New(rand.NewPCG(seed, 7)))
		for _, q := range queries {
			each := scan.Search(turns, scan.Query{Text: q, Tiers: tiers, NearbyMax: -1})
			per := scan.Search(turns, scan.Query{Text: q, Tiers: tiers, NearbyMax: -1, PerTurn: true})
			for _, mode := range []rank.Mode{rank.Concentration, rank.Chronological, rank.Recent} {
				want := comparable(rank.Rank(each.Hits, each.TurnsBySession, mode))
				got := comparable(rank.Rank(per.Hits, per.TurnsBySession, mode))
				if !reflect.DeepEqual(got, want) {
					t.Fatalf("seed %d, query %q, mode %s: per-turn ranking differs\n got %s\nwant %s",
						seed, q, mode, describe(got), describe(want))
				}
			}
		}
	}
}

// comparable drops what is allowed to differ: the hits themselves, and the
// per-turn bookkeeping a printed entry carries.
func comparable(r rank.Result) rank.Result {
	for i := range r.Sessions {
		s := &r.Sessions[i]
		s.Hits = nil
		for j := range s.Turnwise {
			s.Turnwise[j].Count, s.Turnwise[j].First = 0, 0
		}
	}
	return r
}

func describe(r rank.Result) string {
	out := fmt.Sprintf("hits=%d redundant=%d", r.HitCount, r.Redundant)
	for _, s := range r.Sessions {
		out += fmt.Sprintf("\n  %s hits=%d agent=%d score=%.6f repo=%q", s.ID, s.HitCount, s.AgentHits, s.Score, s.Repo)
		for _, m := range s.Turnwise {
			out += fmt.Sprintf("\n    %s/%s %p @%d+%d %s ×%d", m.UUID, m.Tier, m.Turn, m.Offset, m.Length, m.Match, m.Occurrences)
		}
	}
	return out
}

// randomTurns builds a corpus dense in the cases the per-turn path must get
// right: words matched whole, at their start and inside, several blocks of one
// record sharing a uuid, copies of a record held twice, and stamps that are
// equal, equal as instants, missing or unparseable.
func randomTurns(r *rand.Rand) []schema.Turn {
	words := []string{"build", "Build", "builds", "rebuild", "buildTest", "test", "testing", "contest", "the", "a", "zebra", "\n"}
	stamps := []string{"", "2026-01-01T00:00:00Z", "2026-01-01T00:00:00.000Z", "2026-02-01T00:00:00Z", "soon"}
	authors := []schema.Author{schema.AuthorHuman, schema.AuthorAssistant, schema.AuthorAgent, schema.AuthorSystem}
	tiers := []schema.Tier{schema.TierConversation, schema.TierInvocation, schema.TierResult}

	n := 5 + r.IntN(40)
	turns := make([]schema.Turn, 0, n+n/3)
	for range n {
		text := ""
		for range 1 + r.IntN(12) {
			if text != "" && r.IntN(3) > 0 {
				text += " "
			}
			text += words[r.IntN(len(words))]
		}
		turns = append(turns, schema.Turn{
			Session: fmt.Sprintf("s%d", r.IntN(3)),
			UUID:    fmt.Sprintf("u%d", r.IntN(6)),
			TS:      stamps[r.IntN(len(stamps))],
			Tier:    tiers[r.IntN(len(tiers))],
			Author:  authors[r.IntN(len(authors))],
			Repo:    fmt.Sprintf("repo%d", r.IntN(3)),
			Branch:  fmt.Sprintf("b%d", r.IntN(2)),
			Text:    text,
		})
	}
	for range n / 3 {
		c := turns[r.IntN(n)]
		if r.IntN(2) == 0 {
			c.Repo = "elsewhere"
		}
		turns = append(turns, c)
	}
	r.Shuffle(len(turns), func(i, j int) { turns[i], turns[j] = turns[j], turns[i] })
	return turns
}

// Two blocks of one record tie on their best match's kind and offset but not
// its length. Walked in time order, the older block's match is met first and
// kept; the per-turn path sees the blocks in input order, newer first, and must
// still keep the older one's.
func TestPerTurnTieKeepsTheOlderBlocksMatch(t *testing.T) {
	newer := &schema.Turn{Session: "s", UUID: "u", TS: "2026-02-01T00:00:00Z", Tier: schema.TierConversation, Text: "the builder"}
	older := &schema.Turn{Session: "s", UUID: "u", TS: "2026-01-01T00:00:00Z", Tier: schema.TierConversation, Text: "a build here"}
	each := []schema.Hit{
		{Turn: newer, Offset: 4, Length: 5, Match: schema.MatchWord, Terms: 1},
		{Turn: older, Offset: 0, Length: 2, Match: schema.MatchInside, Terms: 1},
		{Turn: older, Offset: 4, Length: 6, Match: schema.MatchWord, Terms: 1},
	}
	per := []schema.Hit{
		{Turn: newer, Offset: 4, Length: 5, Match: schema.MatchWord, Terms: 1},
		{Turn: older, Offset: 4, Length: 6, Match: schema.MatchWord, Terms: 1, Count: 2, First: 0},
	}
	want := comparable(rank.Rank(each, map[string]int{"s": 5}, rank.Concentration))
	got := comparable(rank.Rank(per, map[string]int{"s": 5}, rank.Concentration))
	if m := want.Sessions[0].Turnwise[0]; m.Turn != older || m.Length != 6 {
		t.Fatalf("the per-match ranking printed %p +%d; the fixture no longer pins the older block", m.Turn, m.Length)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("per-turn tie differs\n got %s\nwant %s", describe(got), describe(want))
	}
}
