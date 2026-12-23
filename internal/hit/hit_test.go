package hit

import (
	"cmp"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
	"unsafe"

	"github.com/mayberuk/recall/internal/schema"
)

// The set can only be bounded because a record is: 80 bytes a matched turn is
// what a query matching the whole archive is budgeted on.
func TestARecordIsEightyBytes(t *testing.T) {
	if n := unsafe.Sizeof(Record{}); n != 80 {
		t.Errorf("a record takes %d bytes, want 80", n)
	}
}

func ofTurns(turns ...schema.Turn) (*Set, []*Record) {
	hits := make([]schema.Hit, len(turns))
	for i := range turns {
		hits[i].Turn = &turns[i]
	}
	s := Of(hits)
	var recs []*Record
	s.Each(func(_ Ref, r *Record) { recs = append(recs, r) })
	return s, recs
}

// Canonical and packed, or near enough to be mistaken for it: each must come
// back as written and compare as its text does.
var uuids = []string{
	"0198c1f2-7a3b-7c4d-8e5f-0123456789ab",
	"0198c1f2-7a3b-7c4d-8e5f-0123456789ac",
	"0198C1F2-7A3B-7C4D-8E5F-0123456789AB",
	"0198c1f2-7a3b-7c4d-8e5f-0123456789a",
	"0198c1f2-7a3b-7c4d-8e5f-0123456789abc",
	"0198c1f27-a3b-7c4d-8e5f-0123456789ab",
	"0198c1f2-7a3b-7c4d-8e5f-0123456789ag",
	"0198c1f2-7a3b-7c4d-8e5f--123456789ab",
	"ffffffff-ffff-ffff-ffff-ffffffffffff",
	"00000000-0000-0000-0000-000000000000",
	"00000000000000000000000000000000",
	"msg-1", "msg-2", "a", "",
}

func TestUUIDsComeBackAsWrittenAndCompareAsText(t *testing.T) {
	var turns []schema.Turn
	for _, u := range uuids {
		turns = append(turns, schema.Turn{UUID: u})
	}
	s, recs := ofTurns(turns...)
	for i, a := range recs {
		if got := s.UUID(a); got != uuids[i] {
			t.Errorf("%q came back as %q", uuids[i], got)
		}
		for j, b := range recs {
			if got, want := s.CompareUUID(a, b), strings.Compare(uuids[i], uuids[j]); got != want {
				t.Errorf("%q against %q is %d, want %d", uuids[i], uuids[j], got, want)
			}
			if got, want := a.ID() == b.ID(), uuids[i] == uuids[j]; got != want {
				t.Errorf("%q and %q equal: %v, want %v", uuids[i], uuids[j], got, want)
			}
		}
	}
}

var stamps = []string{
	"2026-08-01T10:00:00.000Z",
	"2026-08-01T10:00:00.001Z",
	"2026-08-01T10:00:00Z",
	"2026-08-01T10:00:00.0000Z",
	"2026-08-01T12:00:00.000+02:00",
	"2026-08-01T09:59:59.999Z",
	"2026-02-28T23:59:59.999Z",
	"2026-02-29T00:00:00.000Z",
	"2026-13-01T00:00:00.000Z",
	"2026-00-10T00:00:00.000Z",
	"2026-08-01T24:00:00.000Z",
	"2026-08-01T10:60:00.000Z",
	"2026-08-01T10:00:60.000Z",
	"2026-08-01 10:00:00.000Z",
	"2026-08-01T10:00:00,000Z",
	"1969-12-31T23:59:59.999Z",
	"0001-01-01T00:00:00.000Z",
	"9999-12-31T23:59:59.999Z",
	"soon", "later", "",
}

func TestStampsParseAndCompareAsTheirTextDoes(t *testing.T) {
	var turns []schema.Turn
	for _, ts := range stamps {
		turns = append(turns, schema.Turn{TS: ts})
	}
	s, recs := ofTurns(turns...)
	for i, a := range recs {
		want, err := time.Parse(time.RFC3339, stamps[i])
		got, ok := s.Time(a)
		if ok != (err == nil) || ok && !got.Equal(want) {
			t.Errorf("%q is %v (%v), want %v (%v)", stamps[i], got, ok, want, err == nil)
		}
		for j, b := range recs {
			if got, want := s.CompareStamp(a, b), strings.Compare(stamps[i], stamps[j]); got != want {
				t.Errorf("%q against %q as text is %d, want %d", stamps[i], stamps[j], got, want)
			}
			if got, want := s.CompareTime(a, b), compareInstants(stamps[i], stamps[j]); got != want {
				t.Errorf("%q against %q in time is %d, want %d", stamps[i], stamps[j], got, want)
			}
		}
	}
}

func compareInstants(a, b string) int {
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

func TestAHitIsKeptWithEverythingRankingReads(t *testing.T) {
	turn := schema.Turn{
		Session: "s", UUID: "u", TS: "2026-08-01T10:00:00.250Z", Tier: schema.TierResult, Author: schema.AuthorAgent,
		Repo: "repo", Branch: "branch", Text: "some text",
	}
	other := turn
	other.Text = "some texT"
	s := Of([]schema.Hit{
		{Turn: &turn, Offset: 70, Length: 5, Match: schema.MatchPrefix, Terms: 2, Count: 3, First: 12},
		{Turn: &turn, Offset: 7, Length: 4, Match: schema.MatchInside, Terms: 1},
		{Turn: &other, Offset: 7, Length: 4, Match: schema.MatchWord, Terms: 1, Count: 1, First: 7},
	})
	a, b, c := s.Rec(0), s.Rec(1), s.Rec(2)
	author, tier := s.Voice(a.Voice)
	if author != turn.Author || tier != turn.Tier {
		t.Errorf("author and tier %q %q, want %q %q", author, tier, turn.Author, turn.Tier)
	}
	if got := [3]string{s.Name(a.Session), s.Name(a.Repo), s.Name(a.Branch)}; got != [3]string{"s", "repo", "branch"} {
		t.Errorf("session, repo and branch %q", got)
	}
	if a.Offset != 70 || a.Length != 5 || a.Kind() != schema.MatchPrefix || a.Terms != 2 || int(a.TextLen) != len(turn.Text) {
		t.Errorf("the match was kept as %+v", a)
	}
	if a.Matches() != 3 || a.Lead() != 12 {
		t.Errorf("%d matches from %d, want 3 from 12", a.Matches(), a.Lead())
	}
	if b.Matches() != 1 || b.Lead() != 7 || b.Kind() != schema.MatchInside {
		t.Errorf("a hit for one match stands for %d from %d", b.Matches(), b.Lead())
	}
	if c.Kind() != schema.MatchWord {
		t.Errorf("kind %q, want %q", c.Kind(), schema.MatchWord)
	}
	if a.Text != b.Text || a.Text == c.Text {
		t.Error("one text must give one fingerprint, and another text another")
	}
}

// Several workers fill one set at once, throw lists away and fill them again
// from the memory that freed, and what is kept must be exactly what each last
// added, in block order.
func TestListsFilledAtOnceKeepWhatTheyWereLastGiven(t *testing.T) {
	const workers, blocks = 8, 200
	s := NewSet()
	lists := make([]*List, workers)
	var wg sync.WaitGroup
	for w := range workers {
		lists[w] = s.NewList(s.NewInterner())
		wg.Add(1)
		go func() {
			defer wg.Done()
			rnd := rand.New(rand.NewPCG(uint64(w), 1))
			l := lists[w]
			for range 1 + rnd.IntN(5) {
				for i := range rnd.IntN(3 * chunkLen) {
					l.Add(i, &schema.Turn{Session: "dropped", UUID: "dropped"}, -1, Match{})
				}
				l.Drop()
			}
			for b := w; b < blocks; b += workers {
				for i := range turnsOf(b) {
					buf := []byte(fmt.Sprintf("session-%d", b%5))
					l.Add(b, &schema.Turn{Session: unsafe.String(&buf[0], len(buf)), UUID: fmt.Sprintf("u-%d-%d", b, i)}, int64(b*1000+i), Match{})
					clear(buf)
				}
			}
		}()
	}
	wg.Wait()
	s.Keep(lists)

	want := []string{}
	for b := range blocks {
		for i := range turnsOf(b) {
			want = append(want, fmt.Sprintf("session-%d u-%d-%d @%d", b%5, b, i, b*1000+i))
		}
	}
	var got []string
	s.Each(func(ref Ref, r *Record) {
		if s.Rec(ref) != r {
			t.Fatalf("record %d is not the one its number names", ref)
		}
		got = append(got, fmt.Sprintf("%s %s @%d", s.Name(r.Session), s.UUID(r), r.At))
	})
	if s.Len() != len(want) || !slices.Equal(got, want) {
		t.Fatalf("the set holds %d records, %d when visited, want %d in block order", s.Len(), len(got), len(want))
	}
	if chunks := cmp.Or(len(s.chunks), 1); chunks > workers*(3+blocks/chunkLen+1)+workers {
		t.Errorf("%d chunks were taken: dropped memory is not being used again", chunks)
	}
}

func turnsOf(block int) int { return block * 37 % 23 }

func TestKeepingTwoGroupsPutsOneAfterTheOther(t *testing.T) {
	s := NewSet()
	in := s.NewInterner()
	first, second := s.NewList(in), s.NewList(in)
	for b := range 3 {
		second.Add(b, &schema.Turn{UUID: fmt.Sprintf("second-%d", b)}, 0, Match{})
		first.Add(b, &schema.Turn{UUID: fmt.Sprintf("first-%d", b)}, 0, Match{})
	}
	s.Keep([]*List{first}, []*List{second})
	var got []string
	s.Each(func(_ Ref, r *Record) { got = append(got, s.UUID(r)) })
	if want := []string{"first-0", "first-1", "first-2", "second-0", "second-1", "second-2"}; !slices.Equal(got, want) {
		t.Errorf("kept %v, want %v", got, want)
	}
	if s.Voices() != 1 {
		t.Errorf("%d voices for turns that all have the same one", s.Voices())
	}
}
