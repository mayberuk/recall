package scan

import (
	"cmp"
	"errors"
	"maps"
	"math/rand"
	"reflect"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"unsafe"

	"github.com/mayberuk/recall/internal/hit"
	"github.com/mayberuk/recall/internal/schema"
)

// lentSource serves turns the way the archive does: every string is a view into
// the buffer the block was read to. It spoils that buffer before refilling it,
// and all of them on demand, so anything a search kept without copying reads as
// garbage instead of happening to be right.
type lentSource struct {
	turns       []schema.Turn
	blocks      [][]int
	interleaved bool

	mu   sync.Mutex
	lent [][]byte
}

func (l *lentSource) Len() int          { return len(l.blocks) }
func (l *lentSource) Interleaved() bool { return l.interleaved }

// Size makes every third block a large one, so that every test over this source
// also covers the memory large blocks share.
func (l *lentSource) Size(i int) int64 {
	if i%3 == 2 {
		return largeBlock + 1
	}
	return 0
}

func (l *lentSource) Read(i int, dst *schema.Batch) error {
	spoil(dst.Buf)
	dst.Buf, dst.Turns, dst.At = dst.Buf[:0], dst.Turns[:0], dst.At[:0]
	size := 0
	for _, n := range l.blocks[i] {
		size += lentSize(&l.turns[n])
	}
	if cap(dst.Buf) < size {
		dst.Buf = make([]byte, 0, size)
		l.mu.Lock()
		l.lent = append(l.lent, dst.Buf)
		l.mu.Unlock()
	}
	for _, n := range l.blocks[i] {
		dst.Turns = append(dst.Turns, lend(&dst.Buf, &l.turns[n]))
		dst.At = append(dst.At, int64(n))
	}
	return nil
}

func (l *lentSource) Walk(fn func(block, index int, t *schema.Turn) bool) error {
	type place struct{ block, index int }
	at := make([]place, len(l.turns))
	for b, block := range l.blocks {
		for i, n := range block {
			at[n] = place{b, i}
		}
	}
	var buf []byte
	for n := range l.turns {
		spoil(buf)
		buf = slices.Grow(buf[:0], lentSize(&l.turns[n]))
		t := lend(&buf, &l.turns[n])
		if !fn(at[n].block, at[n].index, &t) {
			break
		}
	}
	return nil
}

func (l *lentSource) spoilAll() {
	for _, b := range l.lent {
		spoil(b)
	}
}

func spoil(b []byte) {
	b = b[:cap(b)]
	for i := range b {
		b[i] = 0xEE
	}
}

func lentSize(t *schema.Turn) int {
	return len(t.Session) + len(t.UUID) + len(t.TS) + len(t.Repo) + len(t.Branch) + len(t.Text)
}

// lend copies a turn's strings into buf, which must have the room, and returns
// the turn made of views of them.
func lend(buf *[]byte, t *schema.Turn) schema.Turn {
	out := *t
	for _, f := range []*string{&out.Session, &out.UUID, &out.TS, &out.Repo, &out.Branch, &out.Text} {
		if *f == "" {
			continue
		}
		from := len(*buf)
		*buf = append(*buf, *f...)
		*f = unsafe.String(&(*buf)[from], len(*f))
	}
	return out
}

// cutUp lays the turns out over blocks: end to end, or scattered so that corpus
// order jumps from block to block. A block may come out empty.
func cutUp(rnd *rand.Rand, turns []schema.Turn, blocks int, interleaved bool) *lentSource {
	l := &lentSource{turns: turns, blocks: make([][]int, blocks), interleaved: interleaved}
	for n := range turns {
		b := n * blocks / max(len(turns), 1)
		if interleaved {
			b = rnd.Intn(blocks)
		}
		l.blocks[b] = append(l.blocks[b], n)
	}
	return l
}

// packedHits is a set written out as the hits it stands for, in its own order.
func packedHits(set *hit.Set, turns []schema.Turn) []schema.Hit {
	var out []schema.Hit
	set.Each(func(_ hit.Ref, r *hit.Record) {
		author, tier := set.Voice(r.Voice)
		ts := ""
		if when, ok := set.Time(r); ok {
			ts = when.Format("2006-01-02T15:04:05Z")
		}
		want := &turns[r.At]
		got := schema.Turn{
			Session: set.Name(r.Session), UUID: set.UUID(r), TS: ts, Tier: tier, Author: author,
			Repo: set.Name(r.Repo), Branch: set.Name(r.Branch), Text: want.Text,
		}
		h := schema.Hit{
			Turn: &got, Offset: int(r.Offset), Length: int(r.Length), Match: r.Kind(),
			Terms: int(r.Terms), Count: int(r.Count), First: int(r.First),
		}
		if got == *want && int(r.TextLen) == len(want.Text) {
			h.Turn = want
		}
		out = append(out, h)
	})
	return out
}

// inCorpusOrder sorts hits by where their turns sit. Over interleaved blocks a
// set lists its hits block by block, which is another order than a search in
// memory gives. Ranking goes by time and uuid before it asks which came first.
func inCorpusOrder(hits []schema.Hit, turns []schema.Turn) []schema.Hit {
	at := make(map[*schema.Turn]int, len(turns))
	for i := range turns {
		at[&turns[i]] = i
	}
	hits = slices.Clone(hits)
	slices.SortStableFunc(hits, func(a, b schema.Hit) int { return cmp.Compare(at[a.Turn], at[b.Turn]) })
	return hits
}

// A search that reads the archive through reused buffers must find what a search
// of the same turns in memory finds, whatever blocks they are in.
func TestASearchOverLentBlocksFindsWhatASearchInMemoryFinds(t *testing.T) {
	corpus := shardCorpus(1500)
	for i := range corpus {
		corpus[i].Repo, corpus[i].Branch = "repo-"+corpus[i].Session[8:], "main"
	}
	withShardSize(t, len(corpus)+1)
	rnd := rand.New(rand.NewSource(11))
	relaxed, substituted, missed := 0, 0, 0
	for round := range 200 {
		q := randomQuery(rnd)
		q.PerTurn = true
		want := Search(corpus, q)
		switch {
		case len(want.Hits) == 0:
			missed++
		case len(want.Match.Expanded) > 0:
			substituted++
		case want.Match.Relaxed():
			relaxed++
		}
		for _, interleaved := range []bool{false, true} {
			src := cutUp(rnd, corpus, 1+rnd.Intn(60), interleaved)
			got, set, err := SearchSource(src, q)
			if err != nil {
				t.Fatal(err)
			}
			src.spoilAll()
			got.Hits = packedHits(set, corpus)
			want := want
			if interleaved {
				got.Hits, want.Hits = inCorpusOrder(got.Hits, corpus), inCorpusOrder(want.Hits, corpus)
			}
			if !reflect.DeepEqual(want, got) {
				t.Fatalf("round %d, query %+v, %d blocks, interleaved %v: the answer changed\n%s",
					round, q, src.Len(), interleaved, describe(want, got))
			}
			measured, err := Measure(src, q)
			if err != nil {
				t.Fatal(err)
			}
			src.spoilAll()
			got.Hits = nil
			if !reflect.DeepEqual(got, measured) {
				t.Fatalf("round %d, query %+v: measuring reports another search\n%s", round, q, describe(got, measured))
			}
		}
	}
	if relaxed < 10 || substituted < 10 || missed < 10 {
		t.Fatalf("%d relaxed, %d substituted and %d empty results: the queries no longer reach every pass",
			relaxed, substituted, missed)
	}
}

// The suggestion budget runs along the corpus, so over blocks that corpus order
// jumps between it must stop at the same turn as over one unbroken run.
func TestTheSuggestionBudgetFollowsCorpusOrderAcrossInterleavedBlocks(t *testing.T) {
	corpus := shardCorpus(400)
	rnd := rand.New(rand.NewSource(5))
	total := 0
	for i := range corpus {
		// A word no other turn uses, one edit or two from the query.
		corpus[i].Text += " curso" + string(rune('a'+i%26)) + strings.Repeat("x", i%2)
		total += len(corpus[i].Text)
	}
	restore := nearbyBudget
	t.Cleanup(func() { nearbyBudget = restore })
	withShardSize(t, len(corpus)+1)
	different := map[string]bool{}
	for range 60 {
		nearbyBudget = rnd.Intn(total / 8)
		q := Query{Text: "curson1", NearbyMax: 40}
		want := Search(corpus, q).Terms
		got, err := Measure(cutUp(rnd, corpus, 1+rnd.Intn(30), true), q)
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(want, got.Terms) {
			t.Fatalf("a budget of %d bytes offered %+v, want %+v", nearbyBudget, got.Terms, want)
		}
		different[strings.Join(names(want[0].Nearby), " ")] = true
	}
	if len(different) < 5 {
		t.Fatalf("60 budgets gave %d different offers: the budget no longer decides anything here", len(different))
	}
}

type brokenSource struct {
	*lentSource
	bad int
}

var errBroken = errors.New("block is damaged")

func (b brokenSource) Read(i int, dst *schema.Batch) error {
	if i == b.bad {
		return errBroken
	}
	return b.lentSource.Read(i, dst)
}

// A block that cannot be read must fail the search: an answer without it would
// look complete.
func TestABlockThatCannotBeReadFailsTheSearch(t *testing.T) {
	src := cutUp(rand.New(rand.NewSource(1)), shardCorpus(400), 20, false)
	for bad := range src.Len() {
		if _, _, err := SearchSource(brokenSource{src, bad}, Query{Text: "alpha"}); !errors.Is(err, errBroken) {
			t.Fatalf("block %d is damaged and the search reported %v", bad, err)
		}
	}
	if _, _, err := SearchSource(brokenSource{src, -1}, Query{Text: "alpha"}); err != nil {
		t.Fatalf("nothing is damaged and the search reported %v", err)
	}
}

// faulty fails to read some blocks, the first of them last.
type faulty struct {
	Source
	bad map[int]error
	now chan struct{}
}

func (f faulty) Read(i int, dst *schema.Batch) error {
	switch err := f.bad[i]; {
	case err == nil:
		return f.Source.Read(i, dst)
	case i == 3:
		<-f.now
		return err
	default:
		defer close(f.now)
		return err
	}
}

// Which file an error names may not depend on which worker met trouble first.
// roomySource records which memory each block was read into.
type roomySource struct {
	lentSource
	mu    sync.Mutex
	large map[*schema.Batch]int
	small map[*schema.Batch]int
}

func (r *roomySource) Read(i int, dst *schema.Batch) error {
	r.mu.Lock()
	if r.Size(i) > largeBlock {
		r.large[dst]++
	} else {
		r.small[dst]++
	}
	r.mu.Unlock()
	return r.lentSource.Read(i, dst)
}

func TestLargeBlocksShareOneSetOfBuffers(t *testing.T) {
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(8))
	src := &roomySource{large: map[*schema.Batch]int{}, small: map[*schema.Batch]int{}}
	for i := range 300 {
		src.turns = append(src.turns, schema.Turn{Session: "s", Tier: schema.TierConversation, Text: strconv.Itoa(i)})
		src.blocks = append(src.blocks, []int{i})
	}
	seen, err := Over(src, nil, func() map[string]bool { return map[string]bool{} }, func(w map[string]bool, _ int, turns []schema.Turn) {
		w[strings.Clone(turns[0].Text)] = true
	})
	if err != nil {
		t.Fatal(err)
	}
	all := map[string]bool{}
	for _, w := range seen {
		maps.Copy(all, w)
	}
	if len(all) != 300 {
		t.Errorf("%d of 300 turns were visited", len(all))
	}
	for dst, n := range src.large {
		if len(src.large) != 1 || n != 100 || src.small[dst] != 0 {
			t.Errorf("100 large blocks went to %d sets of buffers, one of which also took %d small ones", len(src.large), src.small[dst])
		}
	}
}

func TestTheErrorIsTheFirstBlocksThatFailed(t *testing.T) {
	withShardSize(t, 10)
	first, second := errors.New("block 3"), errors.New("block 6")
	src := faulty{Slice(shardCorpus(100)), map[int]error{3: first, 6: second}, make(chan struct{})}
	if _, err := Measure(src, Query{Text: "cursor"}); err != first {
		t.Errorf("the search failed with %v, want %v", err, first)
	}
}
