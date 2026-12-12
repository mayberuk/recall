package archive

import (
	"os"
	"path/filepath"
	"testing"
)

const crashSess = "5d0b7c46-8d05-4e93-a712-00000000000f"

func copyDir(t *testing.T, src, dst string) {
	t.Helper()
	ents, err := os.ReadDir(src)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range ents {
		copyFile(t, filepath.Join(src, e.Name()), filepath.Join(dst, e.Name()))
	}
}

func copyFile(t *testing.T, src, dst string) {
	t.Helper()
	b, err := os.ReadFile(src)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dst, b, 0o644); err != nil {
		t.Fatal(err)
	}
}

func crashCorpus(t *testing.T) (root, file string) {
	root = tinyCorpus(t, map[string]string{
		"-p/" + crashSess + ".jsonl": grownRecord(crashSess, "5d0b7c46-0000-4000-8000-000000000001", "2026-08-09T10:00:00.000Z", "alpha"),
	})
	return root, filepath.Join(root, "-p", crashSess+".jsonl")
}

func coldCount(t *testing.T, root string) int {
	cold := storeWith(t, root, "", tieredStrip)
	mustUpdate(t, cold)
	return len(mustTurns(t, cold))
}

// One record yields turns in several tier files, each replaced by its own rename.
// An update killed after the conversation tail's rename and before the
// invocation tail's must not count the record as archived in every tier.
func TestACrashBetweenTailRenamesLosesNoTurn(t *testing.T) {
	root, file := crashCorpus(t)
	s := storeWith(t, root, "", tieredStrip)
	mustUpdate(t, s)
	keepTail(t)
	appendRecord(t, file, grownRecord(crashSess, "5d0b7c46-0000-4000-8000-000000000002", "2026-08-09T10:00:01.000Z", "bravo"))

	ghost := t.TempDir()
	copyDir(t, s.Dir(), ghost)
	g := storeWith(t, root, ghost, tieredStrip)
	mustUpdate(t, g)
	copyFile(t, g.TailPath("conversation"), s.TailPath("conversation"))

	mustUpdate(t, s)
	got := len(mustTurns(t, s))
	want := coldCount(t, root)
	t.Logf("after recovery: %d turns, cold build %d", got, want)
	if got != want {
		t.Errorf("lost turns: %d vs %d", got, want)
	}
	foldNext(t)
	appendRecord(t, file, grownRecord(crashSess, "5d0b7c46-0000-4000-8000-000000000003", "2026-08-09T10:00:02.000Z", "charlie"))
	mustUpdate(t, s)
	got = len(mustTurns(t, s))
	want = coldCount(t, root)
	t.Logf("after fold: %d turns, cold build %d", got, want)
	if got != want {
		t.Errorf("lost turns after fold: %d vs %d", got, want)
	}
}

// A fold killed after the conversation base's rename and before the invocation
// base's must keep the invocation turns its tail had already committed.
func TestACrashBetweenBaseRenamesKeepsCommittedTailTurns(t *testing.T) {
	root, file := crashCorpus(t)
	s := storeWith(t, root, "", tieredStrip)
	mustUpdate(t, s)
	keepTail(t)
	appendRecord(t, file, grownRecord(crashSess, "5d0b7c46-0000-4000-8000-000000000002", "2026-08-09T10:00:01.000Z", "bravo"))
	mustUpdate(t, s)
	if len(tailFiles(t, s)) != 3 {
		t.Fatalf("want three tails, got %v", tailFiles(t, s))
	}

	ghost := t.TempDir()
	copyDir(t, s.Dir(), ghost)
	g := storeWith(t, root, ghost, tieredStrip)
	foldNext(t)
	appendRecord(t, file, grownRecord(crashSess, "5d0b7c46-0000-4000-8000-000000000003", "2026-08-09T10:00:02.000Z", "charlie"))
	mustUpdate(t, g)
	copyFile(t, g.TierPath("conversation"), s.TierPath("conversation"))

	res := mustUpdate(t, s)
	got := len(mustTurns(t, s))
	want := coldCount(t, root)
	t.Logf("rebuilt=%v after recovery: %d turns, cold build %d", res.Rebuilt, got, want)
	if got != want {
		t.Errorf("lost turns: %d vs %d", got, want)
	}
}

// A tail that does not frame cleanly marks the load partial; the update then
// rebuilds with the key index it read from disk, which carries no content bounds.
func TestAPartialTailLoadKeepsTheContentRange(t *testing.T) {
	root, file := crashCorpus(t)
	s := storeWith(t, root, "", tieredStrip)
	mustUpdate(t, s)
	keepTail(t)
	appendRecord(t, file, grownRecord(crashSess, "5d0b7c46-0000-4000-8000-000000000002", "2026-08-10T10:00:01.000Z", "bravo"))
	mustUpdate(t, s)
	foldNext(t)
	appendRecord(t, file, grownRecord(crashSess, "5d0b7c46-0000-4000-8000-000000000003", "2026-08-11T10:00:02.000Z", "charlie"))
	mustUpdate(t, s)
	tailCeiling = 1 << 40
	appendRecord(t, file, grownRecord(crashSess, "5d0b7c46-0000-4000-8000-000000000004", "2026-08-12T10:00:02.000Z", "delta"))
	mustUpdate(t, s)
	b, err := os.ReadFile(s.TailPath("conversation"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(s.TailPath("conversation"), b[:len(b)-3], 0o644); err != nil {
		t.Fatal(err)
	}
	appendRecord(t, file, grownRecord(crashSess, "5d0b7c46-0000-4000-8000-000000000005", "2026-08-13T10:00:02.000Z", "echo"))
	res := mustUpdate(t, s)
	cold := storeWith(t, root, "", tieredStrip)
	coldRes := mustUpdate(t, cold)
	t.Logf("rebuilt=%v content %s..%s; cold %s..%s; turns %d vs %d", res.Rebuilt,
		res.Coverage.ContentFrom, res.Coverage.ContentTo, coldRes.Coverage.ContentFrom, coldRes.Coverage.ContentTo,
		len(mustTurns(t, s)), len(mustTurns(t, cold)))
	if !res.Coverage.ContentFrom.Equal(coldRes.Coverage.ContentFrom) {
		t.Error("content-from differs from a cold build")
	}
	if got, want := len(mustTurns(t, s)), len(mustTurns(t, cold)); got != want {
		t.Errorf("lost turns: %d vs %d", got, want)
	}
}

// A tail of the size the metadata records that still fails to frame reaches the
// update through the key index read from disk, not through a rebuild.
func TestACorruptTailOfTheRecordedSizeKeepsTheContentRange(t *testing.T) {
	root, file := crashCorpus(t)
	s := storeWith(t, root, "", tieredStrip)
	mustUpdate(t, s)
	keepTail(t)
	appendRecord(t, file, grownRecord(crashSess, "5d0b7c46-0000-4000-8000-000000000002", "2026-08-10T10:00:01.000Z", "bravo"))
	mustUpdate(t, s)
	foldNext(t)
	appendRecord(t, file, grownRecord(crashSess, "5d0b7c46-0000-4000-8000-000000000003", "2026-08-11T10:00:02.000Z", "charlie"))
	mustUpdate(t, s)
	keepTail(t)
	appendRecord(t, file, grownRecord(crashSess, "5d0b7c46-0000-4000-8000-000000000004", "2026-08-12T10:00:02.000Z", "delta"))
	mustUpdate(t, s)
	b, err := os.ReadFile(s.TailPath("conversation"))
	if err != nil {
		t.Fatal(err)
	}
	for i := len(b) - 3; i < len(b); i++ {
		b[i] = 0xff
	}
	if err := os.WriteFile(s.TailPath("conversation"), b, 0o644); err != nil {
		t.Fatal(err)
	}
	appendRecord(t, file, grownRecord(crashSess, "5d0b7c46-0000-4000-8000-000000000005", "2026-08-13T10:00:02.000Z", "echo"))
	res := mustUpdate(t, s)
	cold := storeWith(t, root, "", tieredStrip)
	coldRes := mustUpdate(t, cold)
	if !res.Coverage.ContentFrom.Equal(coldRes.Coverage.ContentFrom) {
		t.Errorf("content from %s, a cold build says %s", res.Coverage.ContentFrom, coldRes.Coverage.ContentFrom)
	}
	if got, want := len(mustTurns(t, s)), len(mustTurns(t, cold)); got != want {
		t.Errorf("lost turns: %d vs %d", got, want)
	}
}

// A tail the metadata names but the directory no longer holds carries turns the
// cursor has already passed, so the next update must read them again.
func TestAMissingTailIsReadAgainFromItsTranscripts(t *testing.T) {
	root, file := crashCorpus(t)
	s := storeWith(t, root, "", tieredStrip)
	mustUpdate(t, s)
	keepTail(t)
	appendRecord(t, file, grownRecord(crashSess, "5d0b7c46-0000-4000-8000-000000000002", "2026-08-09T10:00:01.000Z", "bravo"))
	mustUpdate(t, s)
	if err := os.Remove(s.TailPath("conversation")); err != nil {
		t.Fatal(err)
	}
	mustUpdate(t, s)
	if got, want := len(mustTurns(t, s)), coldCount(t, root); got != want {
		t.Errorf("lost turns: %d vs %d", got, want)
	}
}
