package archive

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mayberuk/recall/internal/fixtures"
	"github.com/mayberuk/recall/internal/schema"
	"github.com/mayberuk/recall/internal/strip"
)

// keepTail makes every update carry a tail, however small the archive.
func keepTail(t *testing.T) {
	t.Helper()
	floor, ceiling := compactFloor, tailCeiling
	compactFloor, tailCeiling = 0, 1<<40
	t.Cleanup(func() { compactFloor, tailCeiling = floor, ceiling })
}

// foldNext makes the next update fold whatever tail there is.
func foldNext(t *testing.T) {
	t.Helper()
	ceiling := tailCeiling
	tailCeiling = -1
	t.Cleanup(func() { tailCeiling = ceiling })
}

// cut leaves only the first line of a transcript and returns a func that puts
// the rest back, which is the corpus growing between two updates.
func cut(t *testing.T, path string) func() {
	t.Helper()
	full, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	head := full[:strings.Index(string(full), "\n")+1]
	if err := os.WriteFile(path, head, 0o644); err != nil {
		t.Fatalf("truncate %s: %v", path, err)
	}
	return func() {
		if err := os.WriteFile(path, full, 0o644); err != nil {
			t.Fatalf("restore %s: %v", path, err)
		}
	}
}

func tailFiles(t *testing.T, s *Store) []schema.Tier {
	t.Helper()
	var out []schema.Tier
	for _, tier := range tierFiles {
		if _, err := os.Stat(s.TailPath(tier)); err == nil {
			out = append(out, tier)
		}
	}
	return out
}

func baseInodes(t *testing.T, s *Store) map[schema.Tier]os.FileInfo {
	t.Helper()
	out := map[schema.Tier]os.FileInfo{}
	for _, tier := range tierFiles {
		fi, err := os.Stat(s.TierPath(tier))
		if err != nil {
			t.Fatalf("stat the %s tier: %v", tier, err)
		}
		out[tier] = fi
	}
	return out
}

func sameTurns(t *testing.T, what string, got, want []schema.Turn) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("%s: %d turns, want %d", what, len(got), len(want))
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("%s: turn %d is %+v, want %+v", what, i, got[i], want[i])
		}
	}
}

func sameCoverage(t *testing.T, what string, got, want Coverage) {
	t.Helper()
	if got.Turns != want.Turns || got.Sessions != want.Sessions ||
		!got.ContentFrom.Equal(want.ContentFrom) || !got.ContentTo.Equal(want.ContentTo) {
		t.Errorf("%s: coverage %d turns, %d sessions, %s..%s; a cold build says %d, %d, %s..%s", what,
			got.Turns, got.Sessions, got.ContentFrom, got.ContentTo,
			want.Turns, want.Sessions, want.ContentFrom, want.ContentTo)
	}
}

// An update over a grown corpus must not rewrite the base files, and what it
// archives must read back exactly as a cold build of the same corpus does. A
// fold afterwards must leave the files a cold build writes, byte for byte.
func TestTailUpdateLeavesTheBaseAndReadsLikeAColdBuild(t *testing.T) {
	c := corpus(t)
	restoreA := cut(t, c.Path(fixtures.FileRemoteless))
	restoreB := cut(t, c.Path(fixtures.FileNeedle))

	s := storeWith(t, c.Root, "", tieredStrip)
	mustUpdate(t, s)
	keepTail(t)
	before := archived(t, s)
	inodes := baseInodes(t, s)

	restoreA()
	res := mustUpdate(t, s)
	if res.FilesAppended != 1 || res.TurnsAdded == 0 {
		t.Fatalf("resumed %d files adding %d turns, want one file adding some", res.FilesAppended, res.TurnsAdded)
	}
	if string(archived(t, s)) != string(before) {
		t.Fatal("an update that only grew the tail changed the base files")
	}
	for tier, fi := range baseInodes(t, s) {
		if !os.SameFile(fi, inodes[tier]) {
			t.Errorf("the %s base file was replaced by an update that should only write the tail", tier)
		}
	}
	if len(tailFiles(t, s)) == 0 {
		t.Fatal("the new turns were not written to any tail file")
	}

	cold := storeWith(t, c.Root, "", tieredStrip)
	coldRes := mustUpdate(t, cold)
	sameTurns(t, "base plus tail against a cold build", mustTurns(t, s), mustTurns(t, cold))
	sameCoverage(t, "base plus tail", res.Coverage, coldRes.Coverage)
	if rep, err := s.Verify(); err != nil || !rep.OK {
		t.Errorf("Verify over a store with a tail: ok=%v problems=%v err=%v", rep.OK, rep.Problems, err)
	}

	restoreB()
	foldNext(t)
	res = mustUpdate(t, s)
	if got := tailFiles(t, s); len(got) != 0 {
		t.Errorf("tail files %v survived a fold", got)
	}
	cold = storeWith(t, c.Root, "", tieredStrip)
	coldRes = mustUpdate(t, cold)
	if string(archived(t, s)) != string(archived(t, cold)) {
		t.Fatal("a folded archive differs byte for byte from a cold build")
	}
	sameFiles(t, "folded against cold", storeFiles(t, cold), storeFiles(t, s))
	sameCoverage(t, "folded", res.Coverage, coldRes.Coverage)
}

// A reader that has already answered once must see a tail another process
// committed since, not skip it on the metadata it read the first time.
func TestAServedReaderSeesATailCommittedSince(t *testing.T) {
	c := corpus(t)
	restore := cut(t, c.Path(fixtures.FileNeedle))
	w := storeWith(t, c.Root, "", tieredStrip)
	mustUpdate(t, w)
	r := storeWith(t, c.Root, w.Dir(), tieredStrip)
	before := len(mustTurns(t, r))

	keepTail(t)
	restore()
	mustUpdate(t, w)
	if len(tailFiles(t, w)) == 0 {
		t.Fatal("the update wrote no tail")
	}
	cold := storeWith(t, c.Root, "", tieredStrip)
	mustUpdate(t, cold)
	after := mustTurns(t, r)
	if len(after) <= before {
		t.Fatalf("the reader returned %d turns after the tail, %d before", len(after), before)
	}
	sameTurns(t, "a served reader after a tail", after, mustTurns(t, cold))
}

// The process that wrote the archive knows of no tail. That stops being true when
// another process commits one, before the first read as much as after it.
func TestAWritersFirstReadSeesATailCommittedSince(t *testing.T) {
	root, file := crashCorpus(t)
	a := newStore(t, root)
	mustUpdate(t, a)

	keepTail(t)
	b := storeWith(t, root, a.dir, stubStrip)
	appendRecord(t, file, grownRecord(crashSess, "u2", "2026-08-09T10:00:01.000Z", "bravo"))
	mustUpdate(t, b)
	if len(tailFiles(t, b)) == 0 {
		t.Fatal("the update wrote no tail")
	}
	var texts []string
	for _, turn := range mustTurns(t, a) {
		texts = append(texts, turn.Text)
	}
	if want := []string{"alpha", "bravo"}; !slices.Equal(texts, want) {
		t.Errorf("the first read gave %q, want %q", texts, want)
	}
}

// A session can be named by the very bytes another record is recognised by. The
// index holding that session says nothing about the record.
func TestASessionNamedLikeARecordDoesNotHideIt(t *testing.T) {
	const odd = `s\u0000u\u0000conversation`
	say := func(session, uuid, text string) string {
		return fmt.Sprintf(`{"type":"assistant","sessionId":"%s","uuid":%q,"message":{"content":%q}}`, session, uuid, text)
	}
	root := tinyCorpus(t, map[string]string{"-p/x.jsonl": say(odd, "a", "alpha")})
	file := filepath.Join(root, "-p", "x.jsonl")
	s := storeDecodedBy(t, root, t.TempDir(), strip.ClaudeCode())
	mustUpdate(t, s)
	if got := mustTurns(t, s); len(got) != 1 || recordDigest(&entry{Turn: schema.Turn{Session: "s", UUID: "u", Tier: schema.TierConversation}}) != digestString(got[0].Session) {
		t.Fatalf("the session is not named like the record: %+v", got)
	}

	keepTail(t)
	appendRecord(t, file, say(odd, "b", "bravo"))
	appendRecord(t, file, say("s", "u", "unique"))
	mustUpdate(t, s)
	foldNext(t)
	appendRecord(t, file, say("z", "z", "charlie"))
	mustUpdate(t, s)
	if n := len(tailFiles(t, s)); n != 0 {
		t.Fatalf("%d tails are left, so nothing was folded", n)
	}
	var texts []string
	for _, turn := range mustTurns(t, s) {
		texts = append(texts, turn.Text)
	}
	slices.Sort(texts)
	if want := []string{"alpha", "bravo", "charlie", "unique"}; !slices.Equal(texts, want) {
		t.Errorf("after the fold the archive holds %q, want %q", texts, want)
	}
}

// A fold writes the new base before it removes the tail. A reader that opened
// the tail first and the base after sees each folded turn twice, and must
// return it once; the next update must clear the leftover tail.
func TestALeftoverTailAfterAFoldIsReadOnceAndCleared(t *testing.T) {
	c := corpus(t)
	restoreA := cut(t, c.Path(fixtures.FileRemoteless))
	restoreB := cut(t, c.Path(fixtures.FileNeedle))
	s := storeWith(t, c.Root, "", tieredStrip)
	mustUpdate(t, s)
	keepTail(t)

	restoreA()
	mustUpdate(t, s)
	leftover := map[schema.Tier][]byte{}
	for _, tier := range tailFiles(t, s) {
		leftover[tier] = tierFileBytes(t, s.TailPath(tier))
	}
	if len(leftover) == 0 {
		t.Fatal("no tail to leave over")
	}
	// A reader that loaded the metadata while the tails were named, as one
	// that started before the fold would have.
	early := storeWith(t, c.Root, s.Dir(), tieredStrip)
	early.loadMeta()
	foldNext(t)
	restoreB()
	mustUpdate(t, s)
	for tier, b := range leftover {
		if err := os.WriteFile(s.TailPath(tier), b, 0o644); err != nil {
			t.Fatal(err)
		}
	}

	cold := storeWith(t, c.Root, "", tieredStrip)
	mustUpdate(t, cold)
	sameTurns(t, "a leftover tail over its own fold", mustTurns(t, early), mustTurns(t, cold))
	sameTurns(t, "a leftover tail read after the fold", mustTurns(t, s), mustTurns(t, cold))

	later := time.Now().Add(time.Minute)
	if err := os.Chtimes(c.Path(fixtures.FileNeedle), later, later); err != nil {
		t.Fatal(err)
	}
	keepTail(t)
	res := mustUpdate(t, s)
	cold = storeWith(t, c.Root, "", tieredStrip)
	coldRes := mustUpdate(t, cold)
	sameTurns(t, "after the next update", mustTurns(t, s), mustTurns(t, cold))
	sameCoverage(t, "after the next update", res.Coverage, coldRes.Coverage)
	for tier, b := range leftover {
		if now, err := os.ReadFile(s.TailPath(tier)); err == nil && string(now) == string(b) {
			t.Errorf("the leftover %s tail is still on disk unchanged", tier)
		}
	}
}

func tierFileBytes(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return b
}

// A key index that does not match its metadata is rebuilt from the base, and
// dedup still holds: re-reading a whole transcript the base already has adds
// nothing.
func TestAnUntrustedKeyIndexIsRebuiltAndStillDedups(t *testing.T) {
	c := corpus(t)
	s := storeWith(t, c.Root, "", tieredStrip)
	first := mustUpdate(t, s)
	keepTail(t)
	if err := os.WriteFile(s.KeysPath(), []byte("not an index"), 0o644); err != nil {
		t.Fatal(err)
	}

	path := c.Path(fixtures.FileRemoteless)
	later := time.Now().Add(time.Minute)
	if err := os.Chtimes(path, later, later); err != nil {
		t.Fatal(err)
	}
	res := mustUpdate(t, s)
	if res.FilesWhole != 1 {
		t.Fatalf("re-read %d files whole, want the one whose mtime moved", res.FilesWhole)
	}
	if res.TurnsAdded != 0 {
		t.Errorf("re-reading an archived transcript added %d turns", res.TurnsAdded)
	}
	if res.Coverage.Turns != first.Coverage.Turns {
		t.Errorf("the archive holds %d turns after a no-op re-read, it held %d", res.Coverage.Turns, first.Coverage.Turns)
	}
	m, ok := s.loadMeta()
	if !ok {
		t.Fatal("metadata did not load")
	}
	keys, _, ok := s.openKeys(m, [keySets][]digest{})
	if !ok {
		t.Fatal("the rebuilt key index was not written back for the next update")
	}
	keys.close()
}

// A turn with no uuid has no dedup key, so a whole-file re-read archives it
// again. With a tail, the copy has to be recognised against the base by its
// bytes, as one sorted file would have dropped it as identical to its neighbour.
func TestAUUIDLessTurnIsNotArchivedTwiceThroughTheTail(t *testing.T) {
	root := tinyCorpus(t, map[string]string{
		"p/s1.jsonl": `{"type":"user","sessionId":"s1","timestamp":"2026-01-02T03:04:05Z","cwd":"/w","message":{"role":"user","content":"no uuid here"}}` + "\n" +
			`{"type":"user","uuid":"u1","sessionId":"s1","timestamp":"2026-01-02T03:04:06Z","cwd":"/w","message":{"role":"user","content":"with a uuid"}}`,
	})
	s := storeWith(t, root, "", stubStrip)
	first := mustUpdate(t, s)
	if first.Coverage.Turns != 2 {
		t.Fatalf("the tiny corpus archived %d turns, want 2", first.Coverage.Turns)
	}
	keepTail(t)
	want := mustTurns(t, s)

	later := time.Now().Add(time.Minute)
	if err := os.Chtimes(root+"/p/s1.jsonl", later, later); err != nil {
		t.Fatal(err)
	}
	res := mustUpdate(t, s)
	if res.FilesWhole != 1 {
		t.Fatalf("re-read %d files whole, want 1", res.FilesWhole)
	}
	if res.Coverage.Turns != 2 {
		t.Errorf("the archive claims %d turns after re-reading the same two", res.Coverage.Turns)
	}
	sameTurns(t, "after a whole-file re-read", mustTurns(t, s), want)
}

// Metadata from a build that had no tail is read as it stands rather than
// treated as corrupt: a rebuild re-reads a session store cleanup may already
// have emptied, and would lose whatever only the archive still holds.
func TestVersion2MetadataIsReadNotRebuilt(t *testing.T) {
	c := corpus(t)
	restore := cut(t, c.Path(fixtures.FileRemoteless))
	s := storeWith(t, c.Root, "", tieredStrip)
	mustUpdate(t, s)
	keepTail(t)

	m, ok := s.loadMeta()
	if !ok {
		t.Fatal("metadata did not load")
	}
	m.Version, m.Keys, m.Tails = 2, nil, nil
	if err := s.writeMeta(m); err != nil {
		t.Fatal(err)
	}
	if err := s.writeChecksums(); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(s.KeysPath()); err != nil {
		t.Fatal(err)
	}

	restore()
	res := mustUpdate(t, s)
	if res.Rebuilt {
		t.Fatal("version 2 metadata forced a rebuild")
	}
	cold := storeWith(t, c.Root, "", tieredStrip)
	mustUpdate(t, cold)
	sameTurns(t, "after reading version 2 metadata", mustTurns(t, s), mustTurns(t, cold))
	if m, _ := s.loadMeta(); m.Version != formatVersion {
		t.Errorf("metadata is still version %d after an update", m.Version)
	}
}

// Two processes updating one archive at once must fold each new turn in once.
func TestConcurrentUpdatesArchiveEachTurnOnce(t *testing.T) {
	c := corpus(t)
	restoreA := cut(t, c.Path(fixtures.FileRemoteless))
	restoreB := cut(t, c.Path(fixtures.FileNeedle))
	dir := t.TempDir()
	mustUpdate(t, storeWith(t, c.Root, dir, tieredStrip))
	keepTail(t)
	restoreA()
	restoreB()

	var wg sync.WaitGroup
	errs := make([]error, 4)
	for i := range errs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, errs[i] = storeWith(t, c.Root, dir, tieredStrip).Update()
		}()
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			t.Fatalf("Update: %v", err)
		}
	}

	s := storeWith(t, c.Root, dir, tieredStrip)
	cold := storeWith(t, c.Root, "", tieredStrip)
	coldRes := mustUpdate(t, cold)
	sameTurns(t, "after concurrent updates", mustTurns(t, s), mustTurns(t, cold))
	m, _ := s.loadMeta()
	if m.Turns != coldRes.Coverage.Turns {
		t.Errorf("metadata claims %d turns, a cold build holds %d", m.Turns, coldRes.Coverage.Turns)
	}
}

// randomEntries builds entries that collide on everything the order compares
// before Seq, with exact duplicates among them, which is where a merge that
// ignored Seq or kept both copies would disagree with one sorted file.
func randomEntries(r *rand.Rand, n int) []entry {
	out := make([]entry, 0, n)
	for len(out) < n {
		e := entry{Turn: schema.Turn{
			Session: fmt.Sprintf("s%d", r.IntN(3)),
			TS:      fmt.Sprintf("2026-01-01T00:00:0%dZ", r.IntN(4)),
			Tier:    schema.TierConversation,
			Author:  schema.AuthorAssistant,
			Text:    fmt.Sprintf("text %d %s", r.IntN(5), strings.Repeat("x", r.IntN(200))),
		}, Seq: r.IntN(3)}
		if r.IntN(2) == 0 {
			e.UUID = fmt.Sprintf("u%d", r.IntN(4))
		}
		out = append(out, e)
		if r.IntN(8) == 0 {
			out = append(out, e)
		}
	}
	return out
}

func split2(r *rand.Rand, all []entry) (base, tail []entry) {
	for _, e := range all {
		switch r.IntN(5) {
		case 0:
			base = append(base, e)
			tail = append(tail, e)
		case 1, 2:
			tail = append(tail, e)
		default:
			base = append(base, e)
		}
	}
	sortEntries(base)
	sortEntries(tail)
	return base, tail
}

// Folding streams the base and what is new through once to measure and once to
// write. What comes out must be the file encoding both in one sorted slice makes,
// to the byte, or two archives of one corpus would differ by how they grew.
func TestAFoldWritesTheFileOneSortedSliceWould(t *testing.T) {
	shrinkBlocks(t, 512)
	r := rand.New(rand.NewPCG(1, 2))
	for round := range 40 {
		base, tail := split2(r, randomEntries(r, 1+r.IntN(300)))
		if round%7 == 0 {
			base = nil
		}
		baseBlob, _ := encodeTier(base)
		marks, _, _ := parseHeader(baseBlob, int64(len(baseBlob)))
		streams := func() []stream {
			return []stream{&blockReader{r: bytes.NewReader(baseBlob), marks: marks}, &listStream{list: tail}}
		}
		l, err := measure(streams(), nil)
		if err != nil {
			t.Fatalf("round %d: measure: %v", round, err)
		}
		path := filepath.Join(t.TempDir(), "tier")
		st, err := l.write(path, streams(), func() {})
		if err != nil {
			t.Fatalf("round %d: write: %v", round, err)
		}
		want, kept := encodeTier(sortedUnion(base, tail))
		got := tierFileBytes(t, path)
		if !bytes.Equal(got, want) {
			t.Fatalf("round %d: wrote %d bytes that differ from the reference's %d", round, len(got), len(want))
		}
		sum := sha256.Sum256(want)
		if st.Bytes != int64(len(want)) || st.Turns != kept || st.Checksum != hex.EncodeToString(sum[:]) || l.size() != int64(len(want)) {
			t.Errorf("round %d: state %+v and size %d, want %d bytes, %d turns", round, st, l.size(), len(want), kept)
		}
	}
}

// An update holds the archive lock for its whole run, so a second process waits
// for the first instead of doing the same work alongside it.
func TestUpdateWaitsForTheArchiveLock(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("the archive lock is an flock, which this platform does not take")
	}
	c := corpus(t)
	s := storeWith(t, c.Root, "", tieredStrip)
	unlock, err := lockDir(s.Dir())
	if err != nil {
		t.Fatalf("lockDir: %v", err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := storeWith(t, c.Root, s.Dir(), tieredStrip).Update()
		done <- err
	}()
	select {
	case err := <-done:
		unlock()
		t.Fatalf("Update returned (%v) while another holder had the archive locked", err)
	case <-time.After(200 * time.Millisecond):
	}
	unlock()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Update: %v", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("Update never returned after the lock was released")
	}
}
