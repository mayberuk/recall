package scan

import (
	"fmt"
	"math/rand"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mayberuk/recall/internal/schema"
)

// TestTheSuggestionBudgetStopsAtTheSameTurnHoweverTheCorpusIsCut is the one way
// scanning the miss path concurrently could change an answer. Counting and
// collecting are both addition, so the order ranges finish in cannot matter —
// but the byte budget is a running total, and a budget handed out range by range
// would stop at a different turn on a machine with a different core count. The
// word planted just past the cut is the witness: it must never be offered.
func TestTheSuggestionBudgetStopsAtTheSameTurnHoweverTheCorpusIsCut(t *testing.T) {
	const (
		inside  = 100
		outside = 150
	)
	corpus := make([]schema.Turn, 0, 200)
	for i := range 200 {
		text := "walk value return path offset reader window"
		switch i {
		case inside:
			text = "the cursor moved"
		case outside:
			text = "the cursos moved"
		}
		corpus = append(corpus, turnOf("s1", fmt.Sprintf("u%03d", i), schema.AuthorAssistant, text))
	}

	// The budget is tested before a turn is read, so a turn is covered when
	// everything ahead of it fits. Paying for turns 0 through `inside` therefore
	// buys exactly those and stops.
	spent := 0
	for i := range inside + 1 {
		spent += len(corpus[i].Text)
	}
	restore := nearbyBudget
	nearbyBudget = spent
	t.Cleanup(func() { nearbyBudget = restore })

	want := searchWith(t, corpus, Query{Text: "curson"}, len(corpus)+1)
	got := names(report(t, want, "curson").Nearby)
	if !slices.Contains(got, "cursor") {
		t.Fatalf("the single pass offered %v, missing the word inside the budget — the fixture is wrong", got)
	}
	if slices.Contains(got, "cursos") {
		t.Fatalf("the single pass offered %v, including the word past the budget — the fixture is wrong", got)
	}

	for _, per := range []int{1, 7, 33, 64} {
		sharded := searchWith(t, corpus, Query{Text: "curson"}, per)
		if !reflect.DeepEqual(want.Terms, sharded.Terms) {
			t.Errorf("%d turns per range moved the budget: offered %v, want %v",
				per, names(report(t, sharded, "curson").Nearby), got)
		}
	}
}

// TestTermCountsAddUpAcrossRanges guards the counting walk's merge. Each range
// counts the turns it saw and the merge sums them, so a range whose count was
// dropped or overwritten would under-report — and an under-counted claim about
// the corpus is the failure shape this tool exists to avoid.
func TestTermCountsAddUpAcrossRanges(t *testing.T) {
	const carriers = 40
	corpus := make([]schema.Turn, 0, 400)
	for i := range 400 {
		text := "walk value return path offset reader window"
		if i%10 == 0 {
			text = "the cursor moved here"
		}
		corpus = append(corpus, turnOf("s1", fmt.Sprintf("u%03d", i), schema.AuthorAssistant, text))
	}

	// Both terms are needed, and no turn carries the absent one, so the search
	// misses and the survey runs over a corpus one term is spread all through.
	q := Query{Text: "cursor jabberwock", AllTerms: true}
	for _, per := range []int{len(corpus) + 1, 1, 7, 33, 64} {
		res := searchWith(t, corpus, q, per)
		if len(res.Hits) != 0 {
			t.Fatalf("%d turns per range returned %d hits, so this does not measure the miss path", per, len(res.Hits))
		}
		if n := report(t, res, "cursor").Turns; n != carriers {
			t.Errorf("%d turns per range counted %d turns carrying \"cursor\", want %d", per, n, carriers)
		}
	}
}

// TestASuggestedWordIsCountedInEveryRangeItAppearsIn guards the collector merge.
// Occurrences are what orders two suggestions at the same edit distance, so a
// merge that took one range's tally instead of the sum would reorder the offer.
func TestASuggestedWordIsCountedInEveryRangeItAppearsIn(t *testing.T) {
	corpus := make([]schema.Turn, 0, 400)
	for i := range 400 {
		// "cursor" in most turns and "cursos" in a handful, both one edit from the
		// query. Ordering them is the count's whole job here.
		text := "the cursor moved here"
		if i%40 == 0 {
			text = "the cursos moved here"
		}
		corpus = append(corpus, turnOf("s1", fmt.Sprintf("u%03d", i), schema.AuthorAssistant, text))
	}
	const (
		cursos = 400 / 40
		cursor = 400 - cursos
	)

	for _, per := range []int{len(corpus) + 1, 1, 7, 33, 64} {
		nearby := report(t, searchWith(t, corpus, Query{Text: "curson"}, per), "curson").Nearby
		if len(nearby) < 2 {
			t.Fatalf("%d turns per range offered %v, want both spellings", per, names(nearby))
		}
		if nearby[0].Text != "cursor" || nearby[0].Count != cursor {
			t.Errorf("%d turns per range offered %q first with %d occurrences, want \"cursor\" with %d",
				per, nearby[0].Text, nearby[0].Count, cursor)
		}
		if nearby[1].Text != "cursos" || nearby[1].Count != cursos {
			t.Errorf("%d turns per range offered %q second with %d occurrences, want \"cursos\" with %d",
				per, nearby[1].Text, nearby[1].Count, cursos)
		}
	}
}

// slowFirst is a corpus whose first block takes longest to read, so that another
// worker is through the later ones before it.
type slowFirst struct{ Source }

func (s slowFirst) Read(i int, dst *schema.Batch) error {
	if i == 0 {
		time.Sleep(20 * time.Millisecond)
	}
	return s.Source.Read(i, dst)
}

// A term may have more words near it than are collected. The ones that count are
// the first in the archive, not the first a worker came to: a word met after the
// cap is not offered, let alone searched for in the caller's place.
func TestTheWordsCollectedAreTheFirstOfTheCorpusHoweverItIsCut(t *testing.T) {
	var filling []string
	for i := range candidateCap {
		filling = append(filling, fmt.Sprintf("abcd%04d", i))
	}
	corpus := []schema.Turn{
		turnOf("s1", "u1", schema.AuthorAssistant, strings.Join(filling, " ")),
		turnOf("s1", "u2", schema.AuthorAssistant, "abcdy abcd0007"),
	}
	for _, per := range []int{1, 2} {
		withShardSize(t, per)
		for name, query := range map[string]string{"alone": "abcdz", "beside a word that is there": "abcdz abcd0001"} {
			res, err := Measure(slowFirst{Slice(corpus)}, Query{Text: query, NearbyMax: 2 * candidateCap})
			if err != nil {
				t.Fatal(err)
			}
			if len(res.Match.Expanded) != 0 {
				t.Errorf("%d turns to a block, %s: searched for %+v instead", per, name, res.Match.Expanded)
			}
			if name != "alone" {
				continue
			}
			got := report(t, res, "abcdz").Nearby
			if len(got) != candidateCap || slices.Contains(names(got), "abcdy") {
				t.Errorf("%d turns to a block: %d words offered, abcdy among them: %v", per, len(got), slices.Contains(names(got), "abcdy"))
			}
			for _, w := range got {
				if want := map[bool]int{true: 2, false: 1}[w.Text == "abcd0007"]; w.Count != want {
					t.Errorf("%d turns to a block: %s counted %d times, want %d", per, w.Text, w.Count, want)
				}
			}
		}
	}
}

// A search may read the corpus five times over. What its predicate turned down is
// reported to the caller as a number of turns, so each counts once. One of a tier
// that is not searched was never turned down.
func TestATurnTurnedDownIsCountedOnceHoweverManyPassesASearchMakes(t *testing.T) {
	corpus := shardCorpus(300)
	corpus = append(corpus, turnOf("other", "x", schema.AuthorAssistant, "the cursor moved"))
	own := 0
	for _, turn := range corpus {
		if turn.Session == corpus[0].Session && turn.Tier == schema.TierConversation {
			own++
		}
	}
	accepts := func(turn *schema.Turn) bool { return turn.Session != corpus[0].Session }
	for _, interleaved := range []bool{false, true} {
		for query, passes := range map[string]int{"cursor": 1, "curson": 3, "curson moved": 3, "nothinglikeit": 2} {
			var counted atomic.Int64
			res, err := Measure(cutUp(rand.New(rand.NewSource(1)), corpus, 9, interleaved), Query{
				Text: query, Again: accepts, Keep: func(turn *schema.Turn) bool {
					if !accepts(turn) {
						counted.Add(1)
						return false
					}
					return true
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			if res.Passes != passes {
				t.Fatalf("%q took %d passes, want %d", query, res.Passes, passes)
			}
			if n := counted.Load(); n != int64(own) {
				t.Errorf("%q, interleaved %v: %d turns counted, want the %d there are", query, interleaved, n, own)
			}
		}
	}
}

// Over several stores read as one, a worker can fill up on turns that come late
// in the corpus and turn away a word from an early one.
func TestAWordTurnedAwayIsCollectedIfItCameFirst(t *testing.T) {
	var filling []string
	for i := range candidateCap {
		filling = append(filling, fmt.Sprintf("abcd%04d", i))
	}
	src := &lentSource{
		turns: []schema.Turn{
			turnOf("s1", "u1", schema.AuthorAssistant, "abcdy"),
			turnOf("s2", "u2", schema.AuthorAssistant, strings.Join(filling, " ")),
		},
		blocks: [][]int{{1}, {0}}, interleaved: true,
	}
	procs := runtime.GOMAXPROCS(1)
	defer runtime.GOMAXPROCS(procs)
	res, err := Measure(src, Query{Text: "abcdz", Exact: true, NearbyMax: 2 * candidateCap})
	if err != nil {
		t.Fatal(err)
	}
	got := names(report(t, res, "abcdz").Nearby)
	if len(got) != candidateCap || !slices.Contains(got, "abcdy") || slices.Contains(got, filling[candidateCap-1]) {
		t.Errorf("%d words offered; the first in the corpus among them: %v, the last: %v",
			len(got), slices.Contains(got, "abcdy"), slices.Contains(got, filling[candidateCap-1]))
	}
}
