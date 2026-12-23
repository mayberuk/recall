package archive

import (
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mayberuk/recall/internal/schema"
	"github.com/mayberuk/recall/internal/strip"
)

// requestLines is a transcript whose requests repeat what it holds, all of it or
// beside something new, spread over more than one look-back window.
func requestLines(session string, records int) []string {
	rnd := rand.New(rand.NewPCG(9, 9))
	var said, out []string
	for i := range records {
		text := fmt.Sprintf("message %d %s", i, strings.Repeat("x", rnd.IntN(60_000)))
		said = append(said, text)
		out = append(out, grownRecord(session, fmt.Sprintf("u-%04d", i), fmt.Sprintf("2026-08-09T10:%02d:%02d.000Z", i/60, i%60), text))
		blocks := fmt.Sprintf(`{"type":"text","text":%q}`, said[rnd.IntN(len(said))])
		if rnd.IntN(3) == 0 {
			blocks += fmt.Sprintf(`,{"type":"text","text":"<system-reminder>%d</system-reminder>"}`, rnd.IntN(20))
		}
		if rnd.IntN(3) == 0 {
			blocks += fmt.Sprintf(`,{"type":"tool_use","name":"Bash","input":{"command":"step %d"}}`, rnd.IntN(20))
		}
		out = append(out, fmt.Sprintf(`{"type":"api-request-blob","sessionId":%q,"hash":"h","message":{"role":"assistant","content":[%s]}}`, session, blocks))
	}
	return out
}

func storeDecodedBy(t *testing.T, root, dir string, p Provider) *Store {
	t.Helper()
	s, err := Open(Options{Dir: dir, Root: root, Provider: p, Resolve: stubResolve})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	return s
}

func framesOf(t *testing.T, s *Store) []string {
	t.Helper()
	var out []string
	for _, turn := range mustTurns(t, s) {
		out = append(out, string(appendEntry(nil, &entry{Turn: turn})))
	}
	slices.Sort(out)
	return out
}

// What is archived may not depend on when recall happened to run while the
// transcript was being written.
func TestATranscriptArchivedAsItGrewHoldsWhatOneReadOfItHolds(t *testing.T) {
	const session = "5d0b7c46-8d05-4e93-a712-0000000000aa"
	lines := requestLines(session, 120)
	rel := "-p/" + session + ".jsonl"

	once := storeDecodedBy(t, tinyCorpus(t, map[string]string{rel: strings.Join(lines, "\n")}), t.TempDir(), strip.ClaudeCode())
	mustUpdate(t, once)

	root := tinyCorpus(t, map[string]string{rel: lines[0]})
	dir := t.TempDir()
	mustUpdate(t, storeDecodedBy(t, root, dir, strip.ClaudeCode()))
	f, err := os.OpenFile(filepath.Join(root, rel), os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	for from := 1; from < len(lines); from += 7 {
		if _, err := f.WriteString(strings.Join(lines[from:min(from+7, len(lines))], "\n") + "\n"); err != nil {
			t.Fatal(err)
		}
		mustUpdate(t, storeDecodedBy(t, root, dir, strip.ClaudeCode()))
	}

	want, got := framesOf(t, once), framesOf(t, storeDecodedBy(t, root, dir, strip.ClaudeCode()))
	if !slices.Equal(want, got) {
		t.Fatalf("grown in steps it holds %d turns, read once %d, or their text differs", len(got), len(want))
	}
	requests := 0
	for _, turn := range mustTurns(t, once) {
		if turn.UUID == "" {
			requests++
		}
	}
	if requests == 0 || requests >= 120 {
		t.Fatalf("%d of 120 requests left something to archive: the transcript no longer tests both cases", requests)
	}
}

// An archive an earlier version wrote holds each request entire. Reading such a
// transcript again must recognise them, not file the shorter copy beside each,
// and must not take away what is archived.
func TestRequestsArchivedEntireAreRecognisedWhenReadAgain(t *testing.T) {
	const session = "5d0b7c46-8d05-4e93-a712-0000000000ab"
	rel := "-p/" + session + ".jsonl"
	root := tinyCorpus(t, map[string]string{rel: strings.Join(requestLines(session, 40), "\n")})
	dir := t.TempDir()
	entire := storeWith(t, root, dir, strip.New().Strip)
	mustUpdate(t, entire)
	before := framesOf(t, entire)

	when := time.Date(2026, 8, 13, 12, 0, 0, 0, time.UTC)
	if err := os.Chtimes(filepath.Join(root, rel), when, when); err != nil {
		t.Fatal(err)
	}
	s := storeDecodedBy(t, root, dir, strip.ClaudeCode())
	res := mustUpdate(t, s)
	if res.FilesWhole != 1 {
		t.Fatalf("%d files were read whole, want the touched one", res.FilesWhole)
	}
	if after := framesOf(t, s); !slices.Equal(after, before) {
		t.Errorf("the archive went from %d turns to %d", len(before), len(after))
	}

	fresh := storeDecodedBy(t, root, t.TempDir(), strip.ClaudeCode())
	mustUpdate(t, fresh)
	if slices.Equal(framesOf(t, fresh), before) {
		t.Fatal("trimming changes nothing here, so there was nothing to recognise")
	}
}

// Two requests with no uuid and no time are told apart by where their turns stood
// in the record. Skipping a block that repeats must not move the ones after it,
// or one of them passes for the other and is dropped.
func TestATurnKeepsItsPlaceWhenABlockBeforeItIsSkipped(t *testing.T) {
	const call = `{"type":"tool_use","name":"Bash","input":{"command":"go"}}`
	request := func(blocks string) string {
		return fmt.Sprintf(`{"type":"api-request-blob","sessionId":%q,"message":{"role":"assistant","content":[%s]}}`, crashSess, blocks)
	}
	root := tinyCorpus(t, map[string]string{
		"-p/a.jsonl": request(call),
		"-p/b.jsonl": grownRecord(crashSess, "u1", "", "hello") + "\n" + request(`{"type":"text","text":"hello"},`+call),
	})
	s := storeDecodedBy(t, root, t.TempDir(), strip.ClaudeCode())
	mustUpdate(t, s)
	var seqs []int
	for _, e := range decodeAll(t, tierBytes(t, s, schema.TierInvocation)) {
		seqs = append(seqs, e.Seq)
	}
	if want := []int{0, 1}; !slices.Equal(seqs, want) {
		t.Errorf("the commands are archived at places %v, want %v: one per request", seqs, want)
	}
	if n := len(decodeAll(t, tierBytes(t, s, schema.TierConversation))); n != 1 {
		t.Errorf("%d texts are archived, want the one that was said", n)
	}
}
