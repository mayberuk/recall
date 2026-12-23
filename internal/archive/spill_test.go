package archive

import (
	"bytes"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/mayberuk/recall/internal/schema"
	"github.com/mayberuk/recall/internal/strip"
)

func shrink(t *testing.T, spill, inflight int) {
	t.Helper()
	wasSpill, wasInflight := spillBytes, inflightBytes
	t.Cleanup(func() { spillBytes, inflightBytes = wasSpill, wasInflight })
	spillBytes, inflightBytes = spill, inflight
}

// manySessions is a store of transcripts of very different lengths, so that the
// files read in parallel finish out of order.
func manySessions(t *testing.T) string {
	t.Helper()
	files := map[string]string{}
	for i := range 12 {
		session := fmt.Sprintf("5d0b7c46-8d05-4e93-a712-%012d", i)
		files[fmt.Sprintf("-p%d/%s.jsonl", i%3, session)] = strings.Join(requestLines(session, 1+(i*7)%23), "\n")
	}
	return tinyCorpus(t, files)
}

// How much memory an update may use decides when it spills and which reader
// waits for which. It may not decide one byte of what is written.
func TestABuildThatSpillsWritesTheFilesOneInMemoryWould(t *testing.T) {
	root := manySessions(t)
	whole := storeDecodedBy(t, root, t.TempDir(), strip.ClaudeCode())
	mustUpdate(t, whole)
	want := archived(t, whole)

	for _, size := range []int{1, 50_000, 300_000} {
		shrink(t, size, size)
		dir := t.TempDir()
		s := storeDecodedBy(t, root, dir, strip.ClaudeCode())
		mustUpdate(t, s)
		if !bytes.Equal(archived(t, s), want) {
			t.Errorf("with %d bytes to work in, the archive differs from the one built in memory", size)
		}
		if left, _ := filepath.Glob(filepath.Join(dir, "*spill*")); len(left) > 0 {
			t.Errorf("left %v behind", left)
		}
	}
}

func TestSpilledRunsMergeToTheSortedTurns(t *testing.T) {
	shrink(t, 100_000, inflightBytes)
	rnd := rand.New(rand.NewPCG(4, 4))
	g := newGathered(t.TempDir())
	defer g.close()
	want := map[schema.Tier][]entry{}
	for i := range 3000 {
		e := entry{Turn: schema.Turn{
			Session: fmt.Sprintf("s%d", rnd.IntN(5)), UUID: fmt.Sprintf("u%d", i),
			TS:   fmt.Sprintf("2026-08-09T10:%02d:%02d.000Z", rnd.IntN(60), rnd.IntN(60)),
			Tier: tierFiles[rnd.IntN(len(tierFiles))], Text: strings.Repeat("t", rnd.IntN(700)),
		}, Seq: rnd.IntN(2)}
		if err := g.add(e); err != nil {
			t.Fatal(err)
		}
		want[e.Tier] = append(want[e.Tier], e)
	}
	g.settle()
	for tier, list := range want {
		if len(g.runs[tier]) < 3 {
			t.Fatalf("the %s tier spilled %d runs, want enough to merge", tier, len(g.runs[tier]))
		}
		slices.SortStableFunc(list, func(a, b entry) int { return compare(&a, &b) })
		// Twice, because a file is measured on one pass and written on the next.
		for pass := range 2 {
			n := 0
			err := weave(g.streams(tier), func(e *entry, frame []byte, _ int) error {
				if n < len(list) && !bytes.Equal(frame, appendEntry(nil, &list[n])) {
					t.Fatalf("%s tier, pass %d: turn %d is %s, want %s", tier, pass, n, e.UUID, list[n].UUID)
				}
				n++
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			if n != len(list) {
				t.Fatalf("%s tier, pass %d: %d turns came back of %d", tier, pass, n, len(list))
			}
		}
	}
}

func TestASpillThatCannotBeWrittenIsAnError(t *testing.T) {
	shrink(t, 1, inflightBytes)
	g := newGathered(filepath.Join(t.TempDir(), "missing"))
	if err := g.add(entry{Turn: schema.Turn{Tier: schema.TierConversation, Text: "x"}}); err == nil {
		t.Error("spilling into a directory that is not there reported nothing")
	}
}

// One record's turns land in three files, each replaced by its own rename. When
// one file is lost, the record is still held by the others, and only what the
// lost one had may be added.
func TestARecordHeldInTwoTierFilesGetsItsThirdBack(t *testing.T) {
	const session = "5d0b7c46-8d05-4e93-a712-0000000000ac"
	record := func(i int) string {
		return fmt.Sprintf(`{"type":"assistant","uuid":"u%d","timestamp":"2026-08-09T10:00:%02d.000Z","sessionId":%q,"message":{"role":"assistant","content":[`+
			`{"type":"text","text":"said %d"},{"type":"tool_use","name":"Bash","input":{"command":"ran %d"}},{"type":"tool_result","content":"got %d"}]}}`, i, i, session, i, i, i)
	}
	root := tinyCorpus(t, map[string]string{"-p/" + session + ".jsonl": record(1) + "\n" + record(2)})
	for _, lost := range tierFiles {
		dir := t.TempDir()
		s := storeDecodedBy(t, root, dir, strip.ClaudeCode())
		mustUpdate(t, s)
		want := archived(t, s)
		if err := os.Remove(s.TierPath(lost)); err != nil {
			t.Fatal(err)
		}
		s = storeDecodedBy(t, root, dir, strip.ClaudeCode())
		res := mustUpdate(t, s)
		if !bytes.Equal(archived(t, s), want) {
			t.Errorf("without the %s file, the repaired archive differs from the first", lost)
		}
		if res.TurnsAdded != 2 {
			t.Errorf("without the %s file, %d turns were added, want the 2 it held", lost, res.TurnsAdded)
		}
	}
}
