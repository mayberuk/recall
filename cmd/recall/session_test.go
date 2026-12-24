package main

import (
	"fmt"
	"maps"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"time"
	"unsafe"

	"github.com/mayberuk/recall/internal/schema"
)

// lentBlocks hands turns out a few at a time from one buffer it overwrites
// before the next, as the archive does, so a field kept without copying it
// reads as garbage.
type lentBlocks struct {
	turns []schema.Turn
	per   int
}

func (l lentBlocks) Len() int          { return (len(l.turns) + l.per - 1) / l.per }
func (l lentBlocks) Interleaved() bool { return false }
func (l lentBlocks) Size(int) int64    { return 1 << 16 }

func (l lentBlocks) Read(i int, dst *schema.Batch) error {
	for j := range dst.Buf {
		dst.Buf[j] = '#'
	}
	dst.Buf = append(dst.Buf[:0], make([]byte, 1<<16)...)
	dst.Turns, dst.At = dst.Turns[:0], dst.At[:0]
	used := 0
	lo := i * l.per
	for n, t := range l.turns[lo:min(lo+l.per, len(l.turns))] {
		for _, s := range []*string{&t.Session, &t.UUID, &t.TS, &t.Text, &t.CWD} {
			if *s != "" {
				copy(dst.Buf[used:], *s)
				*s = unsafe.String(&dst.Buf[used], len(*s))
				used += len(*s)
			}
		}
		dst.Turns, dst.At = append(dst.Turns, t), append(dst.At, int64(lo+n))
	}
	return nil
}

func (l lentBlocks) Walk(func(int, int, *schema.Turn) bool) error { panic("not in these tests") }

// sessionsOf is a corpus as three tier files laid end to end, each in time
// order, which is how a session's turns come to be spread over many blocks.
func sessionsOf(rnd *rand.Rand) []schema.Turn {
	ids := []string{"aa11", "aa12", "aa1", "bb20", "b", "cc30"}
	var out []schema.Turn
	for i := range 40 + rnd.IntN(200) {
		s := ids[rnd.IntN(len(ids))]
		at := time.Date(2026, 8, 9, 10, rnd.IntN(40), 0, 0, time.UTC).Format("2006-01-02T15:04:05.000Z")
		for n := range 1 + rnd.IntN(3) {
			out = append(out, schema.Turn{
				Session: s, UUID: fmt.Sprintf("u%03d", i), TS: at,
				Tier:   []schema.Tier{schema.TierConversation, schema.TierInvocation, schema.TierResult}[n],
				Author: []schema.Author{schema.AuthorHuman, schema.AuthorAssistant}[rnd.IntN(2)],
				Text:   fmt.Sprintf("turn %d part %d", i, n), CWD: "/work",
			})
		}
	}
	slices.SortStableFunc(out, func(a, b schema.Turn) int {
		if c := tierRank(a.Tier) - tierRank(b.Tier); c != 0 {
			return c
		}
		return strings.Compare(a.TS, b.TS)
	})
	return out
}

func TestASessionReadsTheSameHoweverTheArchiveIsCut(t *testing.T) {
	rnd := rand.New(rand.NewPCG(7, 7))
	for range 60 {
		turns := sessionsOf(rnd)
		held := map[string]bool{}
		for _, turn := range turns {
			held[turn.Session] = true
		}
		for _, per := range []int{1, 7, len(turns)} {
			src := lentBlocks{turns, per}
			for id := range held {
				found, err := resolveSession(src, id)
				if err != nil || found.id != id {
					t.Fatalf("resolving the whole id %q: %q, %v", id, found.id, err)
				}
				got, err := sessionTurns(src, id, found.holds)
				if err != nil {
					t.Fatal(err)
				}
				var want []schema.Turn
				for _, turn := range turns {
					if turn.Session == id {
						want = append(want, turn)
					}
				}
				slices.SortStableFunc(want, func(a, b schema.Turn) int {
					return strings.Compare(a.TS+a.UUID+fmt.Sprint(tierRank(a.Tier)), b.TS+b.UUID+fmt.Sprint(tierRank(b.Tier)))
				})
				if !slices.Equal(got, want) {
					t.Fatalf("%d turns to a block: session %s came back as\n%v\nwant\n%v", per, id, got, want)
				}
			}
		}
	}
}

func TestAPrefixOfSeveralSessionsNamesThemWhereverTheyAre(t *testing.T) {
	var turns []schema.Turn
	for i := range 90 {
		turns = append(turns, schema.Turn{Session: []string{"aa12", "zz", "aa11"}[i/30], UUID: fmt.Sprint(i)})
	}
	for _, per := range []int{1, 40, 90} {
		_, err := resolveSession(lentBlocks{turns, per}, "aa")
		if err == nil || !strings.Contains(err.Error(), "matches 2 sessions: aa11 aa12") {
			t.Errorf("%d turns to a block: %v, want both sessions named in order", per, err)
		}
		if found, err := resolveSession(lentBlocks{turns, per}, "z"); err != nil || found.id != "zz" {
			t.Errorf("%d turns to a block: prefix z resolved to %q, %v", per, found.id, err)
		}
	}
}

func TestTheNewestSessionIsTheSameHoweverTheArchiveIsCut(t *testing.T) {
	rnd := rand.New(rand.NewPCG(8, 8))
	for range 100 {
		turns := sessionsOf(rnd)
		last := map[string]string{}
		for _, turn := range turns {
			if turn.Session != "cc30" && isDialogue(turn) {
				last[turn.Session] = max(last[turn.Session], turn.TS)
			}
		}
		want := slices.MaxFunc(slices.Sorted(maps.Keys(last)), func(a, b string) int {
			return strings.Compare(last[a]+a, last[b]+b)
		})
		for _, per := range []int{1, 7, len(turns)} {
			got, err := newestSession(lentBlocks{turns, per}, "cc30")
			if err != nil || got != want {
				t.Fatalf("%d turns to a block: newest is %q, %v; want %q", per, got, err, want)
			}
		}
	}
}

// A turn stamped with the zero time was never dated, and a session of nothing
// else is not the newest of anything.
func TestAnUndatedSessionIsNeverTheNewest(t *testing.T) {
	turns := []schema.Turn{{
		Session: "aa11", UUID: "u", TS: "0001-01-01T00:00:00.000Z", Text: "apple",
		Tier: schema.TierConversation, Author: schema.AuthorAssistant,
	}}
	if got, err := newestSession(lentBlocks{turns, 1}); got != "" || err != nil {
		t.Errorf("newest is %q, %v; want none", got, err)
	}
}
