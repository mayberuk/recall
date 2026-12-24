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

// ranking is everything a caller can read out of a result, with each printed
// turn as the turn itself, so results reached by different routes compare.
type ranking struct {
	Mode                rank.Mode
	Sessions            []rankedSession
	Facets              rank.Facets
	HitCount, Redundant int
	Unknown             []string
	Best                []rankedPassage
}

type rankedSession struct {
	ID, Repo, Branch                     string
	HitCount, HitTurns, Turns, AgentHits int
	TurnsKnown, Dated                    bool
	Score                                float64
	First, Last                          string
	Printed                              []rankedTurn
	Few                                  []rankedTurn
}

type rankedPassage struct {
	Session string
	rankedTurn
}

type rankedTurn struct {
	Turn                               *schema.Turn
	Offset, Length, Terms, Occurrences int
	Kind                               schema.MatchKind
	Signal                             float64
}

// few is below the number of turns the random sessions match, so it cuts.
const few = 2

func sessionOf(s rank.Session) rankedSession {
	return rankedSession{
		ID: s.ID, Repo: s.Repo, Branch: s.Branch,
		HitCount: s.HitCount, HitTurns: s.HitTurns, Turns: s.Turns, AgentHits: s.AgentHits,
		TurnsKnown: s.TurnsKnown, Dated: s.Dated, Score: s.Score,
		First: s.First.UTC().String(), Last: s.Last.UTC().String(),
	}
}

func readOut(r rank.Result, turn func(at int64) *schema.Turn) ranking {
	of := func(m rank.Matched) rankedTurn {
		return rankedTurn{
			Turn: turn(m.At), Offset: m.Offset, Length: m.Length, Terms: m.Terms,
			Occurrences: m.Occurrences, Kind: m.Kind, Signal: m.Signal,
		}
	}
	out := ranking{Mode: r.Mode, Facets: r.Facets, HitCount: r.HitCount, Redundant: r.Redundant, Unknown: r.UnknownTurns}
	for _, s := range r.Sessions {
		v := sessionOf(s)
		for _, m := range everyTurn(s) {
			v.Printed = append(v.Printed, of(m))
		}
		for _, m := range s.Best(few) {
			v.Few = append(v.Few, of(m))
		}
		out.Sessions = append(out.Sessions, v)
	}
	for _, p := range r.Best(3 * few) {
		out.Best = append(out.Best, rankedPassage{p.Session.ID, of(p.Matched)})
	}
	return out
}

func readReference(r refResult, mode rank.Mode) ranking {
	of := func(m refMatched) rankedTurn {
		return rankedTurn{
			Turn: m.hit.Turn, Offset: m.hit.Offset, Length: m.hit.Length, Terms: m.hit.Terms,
			Occurrences: m.occurrences, Kind: m.hit.Match, Signal: m.signal,
		}
	}
	out := ranking{Mode: mode, Facets: r.facets, HitCount: r.hitCount, Redundant: r.redundant, Unknown: r.unknown}
	for _, s := range r.sessions {
		v := sessionOf(s.Session)
		for _, m := range s.turns {
			v.Printed = append(v.Printed, of(m))
		}
		for _, m := range s.best(few) {
			v.Few = append(v.Few, of(m))
		}
		out.Sessions = append(out.Sessions, v)
	}
	for _, p := range r.best(3 * few) {
		out.Best = append(out.Best, rankedPassage{p.session, of(p.refMatched)})
	}
	return out
}

func readHits(hits []schema.Hit, turns map[string]int, mode rank.Mode) ranking {
	return readOut(rankHits(hits, turns, mode), func(at int64) *schema.Turn { return hits[at].Turn })
}

// Every route to a ranking must agree with the reference over every single
// match: one hit per match, one hit per turn, and the packed records a search of
// the archive produces, down to which turn and which match each printed entry
// shows.
func TestEveryRouteRanksAsTheReference(t *testing.T) {
	queries := []string{"build", "build test", "test", "contest build zebra", "builds"}
	tiers := []schema.Tier{schema.TierConversation, schema.TierInvocation, schema.TierResult}
	cut, doubled := 0, 0
	for seed := range uint64(300) {
		turns := randomTurns(rand.New(rand.NewPCG(seed, 7)))
		for _, q := range queries {
			query := scan.Query{Text: q, Tiers: tiers, NearbyMax: -1}
			each := scan.Search(turns, query)
			query.PerTurn = true
			per := scan.Search(turns, query)
			res, set, err := scan.SearchSource(scan.Slice(turns), query)
			if err != nil {
				t.Fatal(err)
			}
			for _, mode := range []rank.Mode{rank.Concentration, rank.Chronological, rank.Recent} {
				want := readReference(refRank(each.Hits, each.TurnsBySession, mode), mode)
				for route, got := range map[string]ranking{
					"per match": readHits(each.Hits, each.TurnsBySession, mode),
					"per turn":  readHits(per.Hits, per.TurnsBySession, mode),
					"packed": readOut(rank.Rank(set, res.TurnsBySession, mode), func(at int64) *schema.Turn {
						return &turns[at]
					}),
				} {
					if !reflect.DeepEqual(got, want) {
						t.Fatalf("seed %d, query %q, mode %s, %s: the ranking differs\n got %+v\nwant %+v",
							seed, q, mode, route, got, want)
					}
				}
				doubled += want.Redundant
				for _, s := range want.Sessions {
					if len(s.Few) < len(s.Printed) {
						cut++
					}
				}
			}
		}
	}
	if cut == 0 || doubled == 0 {
		t.Fatalf("%d sessions had turns to cut and %d copies were dropped: the corpus no longer reaches both", cut, doubled)
	}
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
			Agent:   []string{"", "worker"}[r.IntN(2)],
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
	for route, hits := range map[string][]schema.Hit{"per match": each, "per turn": per} {
		got := rankHits(hits, map[string]int{"s": 5}, rank.Concentration)
		m := everyTurn(got.Sessions[0])[0]
		if hits[m.At].Turn != older || m.Length != 6 || m.Occurrences != 3 {
			t.Errorf("%s: printed %q +%d ×%d, want the older block's six-byte match ×3",
				route, hits[m.At].Text, m.Length, m.Occurrences)
		}
	}
}
