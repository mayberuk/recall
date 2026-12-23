package rank_test

import (
	"testing"

	hitset "github.com/mayberuk/recall/internal/hit"
	"github.com/mayberuk/recall/internal/rank"
	"github.com/mayberuk/recall/internal/schema"
)

func hitAt(session, uuid string, offset int, kind schema.MatchKind, author schema.Author, text string) schema.Hit {
	return schema.Hit{Turn: &schema.Turn{Session: session, UUID: uuid, TS: "2026-08-01T10:00:00Z", Tier: schema.TierConversation, Author: author, Text: text}, Offset: offset, Length: 5, Match: kind, Terms: 1}
}

func signal(h schema.Hit) float64 { return rank.Signal(h.Terms, h.Author, h.Match, len(h.Text)) }

// Six query terms landing in one long turn used to print as six lines, each a
// window onto the same sentence shifted by a few characters.
func TestOneTurnIsOneLineHoweverOftenItMatched(t *testing.T) {
	hits := []schema.Hit{
		hitAt("s", "u1", 0, schema.MatchWord, schema.AuthorAssistant, "build build build"),
		hitAt("s", "u1", 6, schema.MatchWord, schema.AuthorAssistant, "build build build"),
		hitAt("s", "u1", 12, schema.MatchWord, schema.AuthorAssistant, "build build build"),
		hitAt("s", "u2", 0, schema.MatchWord, schema.AuthorAssistant, "build once"),
	}
	got := rankHits(hits, map[string]int{"s": 10}, rank.Concentration)

	s := got.Sessions[0]
	if s.Matched() != 2 {
		t.Fatalf("%d display lines, want 2 — one per matched turn", s.Matched())
	}
	if first := everyTurn(s)[0]; first.Occurrences != 3 {
		t.Errorf("first turn reports %d occurrences, want 3", first.Occurrences)
	}
	if s.HitCount != 4 {
		t.Errorf("HitCount %d, want 4 — collapsing what is printed must not change what is counted", s.HitCount)
	}
}

// The line a reader acts on should quote a whole word, not the middle of an
// identifier that happened to come first in the turn.
func TestTheBestOccurrenceIsTheOneKept(t *testing.T) {
	hits := []schema.Hit{
		hitAt("s", "u1", 0, schema.MatchInside, schema.AuthorAssistant, "iosbuild and build"),
		hitAt("s", "u1", 13, schema.MatchWord, schema.AuthorAssistant, "iosbuild and build"),
	}
	got := rankHits(hits, map[string]int{"s": 10}, rank.Concentration)

	kept := everyTurn(got.Sessions[0])[0]
	if kept.Kind != schema.MatchWord {
		t.Errorf("kept the %q match, want the whole-word one", kept.Kind)
	}
	if kept.Offset != 13 {
		t.Errorf("kept offset %d, want 13", kept.Offset)
	}
}

// 479 of 629 hits on the query that prompted this were an injected skill
// preamble. Nothing is filtered, but the prose has to outrank the boilerplate.
func TestInjectedTextRanksBelowProse(t *testing.T) {
	// Same words, same match, same length: only the author differs, so the
	// comparison cannot pass on anything else.
	const text = "the build number was bumped"
	injected := signal(hitAt("s", "u1", 0, schema.MatchWord, schema.AuthorSystem, text))
	prose := signal(hitAt("s", "u2", 0, schema.MatchWord, schema.AuthorAssistant, text))
	if injected >= prose {
		t.Errorf("injected text scores %v against prose at %v", injected, prose)
	}
}

// "no" matching inside "know" is a real occurrence and a poor answer.
func TestAMatchInsideAWordRanksBelowAWholeWord(t *testing.T) {
	const text = "we know the answer"
	inside := signal(hitAt("s", "u1", 0, schema.MatchInside, schema.AuthorAssistant, text))
	whole := signal(hitAt("s", "u2", 0, schema.MatchWord, schema.AuthorAssistant, text))
	if inside >= whole {
		t.Errorf("interior match scores %v against a whole word at %v", inside, whole)
	}
}

// A 20 KB compact summary carries most query terms because it carries most
// words. Length has to discount it or a degraded query returns nothing else.
func TestALongTurnRanksBelowAShortOneCarryingTheSameQuery(t *testing.T) {
	long := hitAt("s", "u1", 0, schema.MatchWord, schema.AuthorAssistant, string(make([]byte, 40000)))
	short := hitAt("s", "u2", 0, schema.MatchWord, schema.AuthorAssistant, "the build number was 1817")
	if signal(long) >= signal(short) {
		t.Errorf("a 40 KB turn scores %v against a one-line turn at %v", signal(long), signal(short))
	}
}

// Taking the first three chronologically is what buried the answer: the
// injected preamble at the top of a session outranked nothing, it came first.
func TestBestKeepsTheMostWorthwhileTurnsInTimeOrder(t *testing.T) {
	hits := []schema.Hit{
		hitAt("s", "u1", 0, schema.MatchWord, schema.AuthorSystem, "injected"),
		hitAt("s", "u2", 0, schema.MatchWord, schema.AuthorAssistant, "longer prose about it"),
		hitAt("s", "u3", 0, schema.MatchWord, schema.AuthorAssistant, "prose"),
	}
	hits[0].Count = 9
	s := rankHits(hits, map[string]int{"s": 10}, rank.Concentration).Sessions[0]
	got := s.Best(2)

	if len(got) != 2 {
		t.Fatalf("kept %d, want 2", len(got))
	}
	if first, second := hits[got[0].At].UUID, hits[got[1].At].UUID; first != "u2" || second != "u3" {
		t.Errorf("kept %s and %s, want u2 and u3 in the order they happened", first, second)
	}
	if got[1].Signal <= got[0].Signal {
		t.Error("the later turn must be worth more, or time order and worth order agree and the test proves nothing")
	}
}

func TestBestReturnsEverythingWhenItFits(t *testing.T) {
	hits := []schema.Hit{hitAt("s", "u1", 0, schema.MatchWord, schema.AuthorAssistant, "a")}
	s := rankHits(hits, map[string]int{"s": 10}, rank.Concentration).Sessions[0]
	if got := s.Best(5); len(got) != 1 {
		t.Errorf("kept %d of 1, want 1", len(got))
	}
	if got := s.Best(0); got != nil {
		t.Errorf("a zero cap kept %v, want nothing", got)
	}
}

// A passage is ranked over every session: its own worth first, then how often it
// matched, then the standing of its session, then which is newer. Each case
// ties on everything before the level it is named for.
func TestTheBestPassagesAreRankedInTheDeclaredOrder(t *testing.T) {
	word := func(session, uuid, ts, text string, count int) schema.Hit {
		h := hitAt(session, uuid, 0, schema.MatchWord, schema.AuthorAssistant, text)
		h.TS, h.Count = ts, count
		return h
	}
	const day1, day2 = "2026-08-01T00:00:00Z", "2026-08-02T00:00:00Z"
	for _, c := range []struct {
		level string
		turns map[string]int
		want  schema.Hit
		other schema.Hit
	}{
		{"worth", map[string]int{"a": 1, "b": 900}, word("b", "w", day1, "five!", 1), word("a", "o", day2, "a longer text", 9)},
		{"occurrences", map[string]int{"a": 1, "b": 900}, word("b", "w", day1, "five!", 3), word("a", "o", day2, "five!", 1)},
		{"session", map[string]int{"a": 1, "b": 900}, word("a", "w", day1, "five!", 1), word("b", "o", day2, "five!", 1)},
		{"recency", map[string]int{"a": 5}, word("a", "w", day2, "five!", 1), word("a", "o", day1, "five!", 1)},
	} {
		for _, hits := range [][]schema.Hit{{c.want, c.other}, {c.other, c.want}} {
			r := rankHits(hits, c.turns, rank.Concentration)
			got := r.Best(2)
			if len(got) != 2 || hits[got[0].At].UUID != "w" {
				t.Errorf("%s: the wrong passage leads of %d", c.level, len(got))
				continue
			}
			if got[0].Session.ID != c.want.Session {
				t.Errorf("%s: the leading passage names session %s, want %s", c.level, got[0].Session.ID, c.want.Session)
			}
			if one := r.Best(1); len(one) != 1 || one[0].At != got[0].At {
				t.Errorf("%s: asking for one passage does not give the first of two", c.level)
			}
		}
	}
}

// Two texts of different lengths are different texts, whatever their
// fingerprints say.
func TestTextsOfDifferentLengthsAreNeverCopies(t *testing.T) {
	texts := []string{"apple plum", "apple berries", "apple plum"}
	var hits []schema.Hit
	for _, text := range texts {
		hits = append(hits, schema.Hit{
			Turn:   &schema.Turn{Session: "s", UUID: "u", Tier: schema.TierConversation, Text: text},
			Length: len("apple"),
		})
	}
	set := hitset.Of(hits)
	set.Each(func(_ hitset.Ref, r *hitset.Record) { r.Text = 1 })
	got := rank.Rank(set, nil, rank.Concentration)
	if got.HitCount != 2 || got.Redundant != 1 {
		t.Errorf("%d hits and %d copies, want 2 and 1: only the repeated text is a copy", got.HitCount, got.Redundant)
	}
}
