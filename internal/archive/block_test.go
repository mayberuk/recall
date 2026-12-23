package archive

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"math/rand/v2"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/mayberuk/recall/internal/fperr"
	"github.com/mayberuk/recall/internal/schema"
)

// shrinkBlocks cuts a block down to a size a test fixture can span several of.
// Every test here that means to cross a block boundary has to call it: at the
// shipping 256 KB a fixture cheap enough to build in a test is one block, and the
// test proves nothing about the path it was written for.
func shrinkBlocks(t *testing.T, to int) {
	t.Helper()
	was := blockBytes
	blockBytes = to
	t.Cleanup(func() { blockBytes = was })
}

// blockFixture builds entries whose framed size spans many blocks, with text
// distinct per entry so a decode that mixed two turns up is visible.
func blockFixture(n int) []entry {
	out := make([]entry, n)
	for i := range out {
		out[i] = entry{Turn: schema.Turn{
			Session: fmt.Sprintf("session-%02d", i/7),
			UUID:    fmt.Sprintf("uuid-%05d", i),
			TS:      fmt.Sprintf("2026-08-09T10:%02d:%02d.000Z", i/60%60, i%60),
			Tier:    schema.TierConversation,
			Author:  schema.AuthorAssistant,
			Repo:    "example/repo",
			Branch:  "main",
			CWD:     "/checkout",
			Text:    fmt.Sprintf("turn %05d %s", i, strings.Repeat("payload ", 24)),
		}, Seq: i % 3}
	}
	sortEntries(out)
	return out
}

func TestBlocksHoldEveryTurnOfTheFileInOrder(t *testing.T) {
	shrinkBlocks(t, 1024)
	entries := blockFixture(400)
	v := openView(t, storeHolding(t, entries, nil))
	b := blocksOf(t, v, nil)
	if b.Len() < 4 {
		t.Fatalf("the fixture framed into %d blocks, too few to cross a boundary", b.Len())
	}
	got, err := readBlocks(b)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(bare(got), turnsOf(entries)) {
		t.Fatalf("the blocks hold %d turns, or in another order, than the %d written", len(got), len(entries))
	}
}

// A turn is printed from what Turn reads back, long after the buffer it matched
// in was reused, so the place a pass reported has to name that very turn.
func TestATurnReadBackByItsPlaceIsTheTurnThatWasThere(t *testing.T) {
	shrinkBlocks(t, 1024)
	r := rand.New(rand.NewPCG(5, 6))
	all := randomEntries(r, 400)
	// Longer than the first read back guesses, so that it has to read again.
	all[3].Text = strings.Repeat("long ", 5000)
	base, tail := split2(r, all)
	v := openView(t, storeHolding(t, base, tail))
	got, err := readBlocks(blocksOf(t, v, nil))
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range got {
		for _, guess := range []int{len(p.Text), 0} {
			back, err := v.Turn(p.at, guess)
			if err != nil {
				t.Fatalf("Turn(%d): %v", p.at, err)
			}
			if back != p.Turn {
				t.Fatalf("read back %+v, the pass read %+v", back, p.Turn)
			}
		}
	}
}

// TestBlockTableOffsetsAreFrameBoundaries is the property the whole scheme rests
// on: every offset names the first byte of a turn, and the turn counts add up to
// what was written.
func TestBlockTableOffsetsAreFrameBoundaries(t *testing.T) {
	shrinkBlocks(t, 512)
	entries := blockFixture(200)
	path := filepath.Join(t.TempDir(), "tier")
	streams := func() []stream { return []stream{&listStream{list: entries}} }
	l, err := measure(streams(), nil)
	if err != nil {
		t.Fatal(err)
	}
	st, err := l.write(path, streams(), func() {})
	if err != nil {
		t.Fatal(err)
	}
	blob := tierFileBytes(t, path)

	marks, _, _ := parseHeader(blob, int64(len(blob)))
	if len(marks) < 4 {
		t.Fatalf("the fixture framed into %d blocks, too few to say anything", len(marks))
	}
	total := 0
	for i, m := range marks {
		f := frames{b: blob[:m.end], off: int(m.off)}
		for range m.turns {
			var e entry
			f.entry(&e)
		}
		if f.bad {
			t.Fatalf("block %d did not frame from its own offset", i)
		}
		if int64(f.off) != m.end {
			t.Fatalf("block %d declared %d turns but ended at %d, not %d", i, m.turns, f.off, m.end)
		}
		total += m.turns
	}
	if total != len(entries) || st.Turns != len(entries) {
		t.Errorf("the block table covers %d turns and the write reported %d, of %d", total, st.Turns, len(entries))
	}
}

// A block table that lies is refused rather than decoded into plausible
// nonsense. An offset inside a frame lands in a length prefix; a count too high
// would run into the next block; a count too low frames every turn cleanly and
// stops early, so only holding a block to its exact end catches it.
func TestAReadRefusesABlockThatIsNotWhatItsTableSays(t *testing.T) {
	shrinkBlocks(t, 512)
	for name, lie := range map[string]func(*block){
		"an offset inside a frame":  func(m *block) { m.off++ },
		"more turns than it holds":  func(m *block) { m.turns++ },
		"fewer turns than it holds": func(m *block) { m.turns-- },
	} {
		t.Run(name, func(t *testing.T) {
			v := openView(t, storeHolding(t, blockFixture(200), nil))
			if _, err := readBlocks(blocksOf(t, v, nil)); err != nil {
				t.Fatalf("the honest table was refused: %v", err)
			}
			lie(&v.files[0].marks[1])
			_, err := readBlocks(blocksOf(t, v, nil))
			var coded *fperr.Error
			if !errors.As(err, &coded) || coded.Code != fperr.BadArchive {
				t.Fatalf("a search read it and returned %v, want %s", err, fperr.BadArchive)
			}

			r := blockReader{r: v.files[0].base, marks: v.files[0].marks}
			var e entry
			for _, ok := r.next(&e); ok; _, ok = r.next(&e) {
			}
			if !r.bad {
				t.Fatal("an update read it to the end")
			}
		})
	}
}

func TestReadHeaderRefusesACorruptBlockTable(t *testing.T) {
	body := appendEntry(nil, &entry{Turn: schema.Turn{Session: "s", UUID: "u", Text: "x"}})
	head := func(marks ...block) []byte { return append(encodeTable(marks), body...) }

	for _, tc := range []struct {
		name string
		blob []byte
		ok   bool
	}{
		{"an honest table", head(block{off: 0, turns: 1}), true},
		{"a block starting past the end of the file", head(block{off: 1 << 20, turns: 1}), false},
		{"a first block that does not start at the body", head(block{off: 3, turns: 1}), false},
		{"offsets that do not increase", head(block{off: 0, turns: 1}, block{off: 0, turns: 1}), false},
		{"a block holding no turns", head(block{off: 0, turns: 0}), false},
		{"a count with no table behind it", append([]byte(tierMagic), 9), false},
		{"a count no file could hold", append([]byte(tierMagic), binary.AppendUvarint(nil, 1<<63)...), false},
		{"a truncated magic", []byte(tierMagic[:4]), false},
		{"an empty file", nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, _, ok, err := readHeader(strings.NewReader(string(tc.blob)), int64(len(tc.blob)))
			if err != nil {
				t.Fatal(err)
			}
			if ok != tc.ok {
				t.Errorf("readHeader accepted it: %v, want %v", ok, tc.ok)
			}
		})
	}
}

// The first read of a header is a guess at its length, and a longer one has to
// come back whole.
func TestReadHeaderReadsATableLongerThanItsFirstRead(t *testing.T) {
	marks := make([]block, 40_000)
	for i := range marks {
		marks[i] = block{off: int64(i), turns: 1}
	}
	blob := encodeTable(marks)
	if len(blob) <= 2*headerGuess {
		t.Fatalf("the header is %d bytes, which the first reads cover", len(blob))
	}
	head := len(blob)
	blob = append(blob, make([]byte, len(marks))...)
	got, raw, ok, err := readHeader(strings.NewReader(string(blob)), int64(len(blob)))
	if err != nil || !ok {
		t.Fatalf("readHeader: ok %v, err %v", ok, err)
	}
	if len(raw) != head || len(got) != len(marks) || got[len(got)-1].off != int64(head+len(marks)-1) {
		t.Fatalf("read a %d-byte header naming %d blocks, want %d and %d", len(raw), len(got), head, len(marks))
	}
}

// A tier file may be longer than a 32-bit int counts, and recall ships for
// 32-bit machines.
func TestAHeaderMayPlaceABlockPastTwoGigabytes(t *testing.T) {
	const n = 1<<13 + 1
	marks := make([]block, n)
	for i := range marks {
		marks[i] = block{off: int64(i) << 18, turns: 1}
	}
	if last := marks[n-1].off; last <= math.MaxInt32 {
		t.Fatalf("the last block starts at %d", last)
	}
	head := encodeTable(marks)
	size := int64(len(head)) + marks[n-1].off + 100
	got, raw, ok, err := readHeader(bytes.NewReader(head), size)
	if err != nil || !ok || len(got) != n || len(raw) != len(head) {
		t.Fatalf("ok %v, err %v, %d blocks of %d", ok, err, len(got), n)
	}
	if want := (block{off: size - 100, turns: 1, end: size}); got[n-1] != want {
		t.Errorf("the last block is %+v, want %+v", got[n-1], want)
	}
}

type sizedReader struct {
	io.ReaderAt
	most int
}

func (r *sizedReader) ReadAt(p []byte, off int64) (int, error) {
	r.most = max(r.most, len(p))
	return r.ReaderAt.ReadAt(p, off)
}

// A table that is wrong in its first bytes must not be chased through the rest
// of the file: that reads a damaged archive into memory before any repair.
func TestReadHeaderStopsAtTheFirstWrongNumber(t *testing.T) {
	garbage := func(at int, table []byte) []byte {
		b := make([]byte, 16*headerGuess)
		copy(b, append([]byte(tierMagic), table...))
		for i := range 11 {
			b[at+i] = 0xff
		}
		return b
	}
	count := len(tierMagic)
	for name, blob := range map[string][]byte{
		"the count":             garbage(count, nil),
		"a block's offset":      garbage(count+3, []byte{9, 0, 1}),
		"a block's turn count":  garbage(count+4, []byte{9, 0, 1, 5}),
		"the first block's own": garbage(count+2, []byte{9, 0}),
	} {
		r := &sizedReader{ReaderAt: bytes.NewReader(blob)}
		if _, _, ok, err := readHeader(r, int64(len(blob))); ok || err != nil {
			t.Fatalf("%s: ok %v, err %v", name, ok, err)
		}
		if r.most > headerGuess {
			t.Errorf("%s is wrong and %d bytes were read at once, want %d", name, r.most, headerGuess)
		}
	}
}

// A pass over ten times the turns must not cost ten times the allocations: what
// a search holds is a block, and the turns in it are views.
//
// It is a comparison between two sizes rather than a ceiling because a ceiling
// would have to be read off a run of this code, which proves only that the code
// does what it does.
func TestReadingBlocksDoesNotAllocatePerTurn(t *testing.T) {
	shrinkBlocks(t, 4096)
	measure := func(turns int) float64 {
		b := blocksOf(t, openView(t, storeHolding(t, blockFixture(turns), nil)), nil)
		if b.Len() < 2 {
			t.Fatalf("%d turns framed into %d blocks", turns, b.Len())
		}
		var batch schema.Batch
		return testing.AllocsPerRun(5, func() {
			for i := range b.Len() {
				if err := b.Read(i, &batch); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
	const few, many = 400, 4000
	fewAllocs, manyAllocs := measure(few), measure(many)
	budget := float64(many-few) / 100
	if extra := manyAllocs - fewAllocs; extra > budget {
		t.Errorf("%d more turns cost %.0f more allocations (budget %.0f) — reading a block is allocating per turn",
			many-few, extra, budget)
	}
}

// Whatever a base and its tail share out between them, a pass reads them as the
// one sorted file a fold would have made: every turn once, in that order.
func TestABaseAndItsTailReadAsOneSortedFile(t *testing.T) {
	shrinkBlocks(t, 512)
	r := rand.New(rand.NewPCG(3, 4))
	for round := range 200 {
		all := randomEntries(r, 1+r.IntN(300))
		base, tail := split2(r, all)
		if round%7 == 0 {
			base = nil
		}
		blob, _ := encodeTier(sortedUnion(base, tail))
		want := turnsOf(decodeAll(t, blob))

		b := blocksOf(t, openView(t, storeHolding(t, base, tail)), nil)
		got, err := readBlocks(b)
		if err != nil {
			t.Fatalf("round %d: %v", round, err)
		}
		if !reflect.DeepEqual(bare(got), want) {
			t.Fatalf("round %d: read %d turns, one sorted file holds %d, or in another order", round, len(got), len(want))
		}
		checkWalk(t, b, want)
	}
}

// checkWalk holds Walk to the corpus order given, and to the block and index
// Read would return each turn at.
func checkWalk(t *testing.T, b *Blocks, want []schema.Turn) {
	t.Helper()
	at := map[[2]int]schema.Turn{}
	var batch schema.Batch
	for i := range b.Len() {
		if err := b.Read(i, &batch); err != nil {
			t.Fatal(err)
		}
		for j := range batch.Turns {
			at[[2]int{i, j}] = batch.Turns[j].Clone()
		}
	}
	var got []schema.Turn
	err := b.Walk(func(block, index int, turn *schema.Turn) bool {
		if at[[2]int{block, index}] != *turn {
			t.Fatalf("Walk places a turn at block %d index %d, where Read has another", block, index)
		}
		c := turn.Clone()
		c.Origin = ""
		got = append(got, c)
		return true
	})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("Walk visited %d turns, want %d, or in another order", len(got), len(want))
	}
}

// Several stores are walked as one corpus: always the lowest turn at the front
// of any, the earlier store on a tie, and nothing reordered within a store.
func TestWalkInterleavesStores(t *testing.T) {
	shrinkBlocks(t, 512)
	r := rand.New(rand.NewPCG(7, 8))
	for range 40 {
		var stores []*Store
		var parts [][]schema.Turn
		for range 2 + r.IntN(2) {
			base, tail := split2(r, randomEntries(r, 1+r.IntN(120)))
			stores = append(stores, storeHolding(t, base, tail))
			blob, _ := encodeTier(sortedUnion(base, tail))
			parts = append(parts, turnsOf(decodeAll(t, blob)))
		}
		var want []schema.Turn
		for {
			low := -1
			for i, p := range parts {
				if len(p) > 0 && (low < 0 || compareTurns(&p[0], &parts[low][0]) < 0) {
					low = i
				}
			}
			if low < 0 {
				break
			}
			want = append(want, parts[low][0])
			parts[low] = parts[low][1:]
		}
		b := blocksOf(t, openView(t, stores...), nil)
		if !b.Interleaved() {
			t.Fatal("several stores do not report that their order runs across blocks")
		}
		checkWalk(t, b, want)
	}
}

func TestWalkStopsWhenTold(t *testing.T) {
	b := blocksOf(t, openView(t, storeHolding(t, blockFixture(20), nil)), nil)
	n := 0
	if err := b.Walk(func(_, _ int, _ *schema.Turn) bool { n++; return n < 5 }); err != nil || n != 5 {
		t.Fatalf("Walk visited %d turns after being stopped at 5 (err %v)", n, err)
	}
}

// Every pass reads the files Open found, whatever is renamed over them since.
func TestAViewKeepsReadingTheFilesItOpened(t *testing.T) {
	entries := blockFixture(50)
	s := storeHolding(t, entries, nil)
	v := openView(t, s)
	other, _ := encodeTier(entries[:10])
	next := s.TierPath(schema.TierConversation) + ".next"
	if err := os.WriteFile(next, other, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(next, s.TierPath(schema.TierConversation)); err != nil {
		t.Skipf("this platform does not replace an open file: %v", err)
	}
	got, err := readBlocks(blocksOf(t, v, nil))
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != len(entries) {
		t.Fatalf("read %d turns, the file opened held %d", len(got), len(entries))
	}
}

// failingReader fails every read past a point, as a bad sector would.
type failingReader struct {
	io.ReaderAt
	from int64
}

var errSector = errors.New("bad sector")

func (r failingReader) ReadAt(p []byte, off int64) (int, error) {
	if off+int64(len(p)) > r.from {
		return 0, errSector
	}
	return r.ReaderAt.ReadAt(p, off)
}

func TestABlockReaderReportsAFailedReadAndNotDamage(t *testing.T) {
	shrinkBlocks(t, 512)
	blob, _ := encodeTier(blockFixture(100))
	marks, _, _ := parseHeader(blob, int64(len(blob)))
	r := blockReader{r: failingReader{strings.NewReader(string(blob)), marks[2].off + 1}, marks: marks}
	var e entry
	n := 0
	for _, ok := r.next(&e); ok; _, ok = r.next(&e) {
		n++
	}
	if !errors.Is(r.fault(), errSector) {
		t.Fatalf("fault is %v, want the read's own error", r.fault())
	}
	if want := marks[0].turns + marks[1].turns; n != want {
		t.Errorf("handed out %d turns before the failure, want the %d of the blocks before it", n, want)
	}
}

func TestWeaveOfAnyNumberOfStreamsIsTheirSortedUnion(t *testing.T) {
	r := rand.New(rand.NewPCG(9, 10))
	for range 100 {
		lists := make([][]entry, r.IntN(6))
		for _, e := range randomEntries(r, r.IntN(200)) {
			for i := range lists {
				if r.IntN(2) == 0 {
					lists[i] = append(lists[i], e)
				}
			}
		}
		streams := make([]stream, len(lists))
		for i := range lists {
			sortEntries(lists[i])
			streams[i] = &listStream{list: lists[i]}
		}
		var got []entry
		if err := weave(streams, func(e *entry, _ []byte, from int) error {
			for i := range from {
				if slices.Contains(lists[i], *e) {
					t.Fatalf("an entry stream %d holds was taken from stream %d", i, from)
				}
			}
			got = append(got, *e)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		want := slices.Compact(sortedUnion(lists...))
		if len(got) != len(want) || (len(want) > 0 && !reflect.DeepEqual(got, want)) {
			t.Fatalf("wove %d entries, the sorted union holds %d, or in another order", len(got), len(want))
		}
	}
}
