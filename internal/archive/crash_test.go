package archive

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"runtime/debug"
	"slices"
	"strings"
	"testing"

	"github.com/mayberuk/recall/internal/schema"
	"github.com/mayberuk/recall/internal/strip"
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

func coldTurns(t *testing.T, root string) []schema.Turn {
	cold := storeWith(t, root, "", tieredStrip)
	mustUpdate(t, cold)
	return mustTurns(t, cold)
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
	sameTurns(t, "after recovery", mustTurns(t, s), coldTurns(t, root))
	foldNext(t)
	appendRecord(t, file, grownRecord(crashSess, "5d0b7c46-0000-4000-8000-000000000003", "2026-08-09T10:00:02.000Z", "charlie"))
	mustUpdate(t, s)
	sameTurns(t, "after the next fold", mustTurns(t, s), coldTurns(t, root))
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

	mustUpdate(t, s)
	sameTurns(t, "after recovery", mustTurns(t, s), coldTurns(t, root))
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
	if !res.Coverage.ContentFrom.Equal(coldRes.Coverage.ContentFrom) {
		t.Errorf("content from %s, a cold build says %s", res.Coverage.ContentFrom, coldRes.Coverage.ContentFrom)
	}
	sameTurns(t, "after a partial load", mustTurns(t, s), mustTurns(t, cold))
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
	sameTurns(t, "after a partial load", mustTurns(t, s), mustTurns(t, cold))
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
	sameTurns(t, "after a re-read", mustTurns(t, s), coldTurns(t, root))
}

// soloSessions is a store of transcripts that are deleted once archived, so what
// a repair fails to read is lost for good. It returns the archive's turns.
func soloSessions(t *testing.T) (*Store, []schema.Turn) {
	t.Helper()
	files := map[string]string{}
	for i := range 40 {
		session := fmt.Sprintf("5d0b7c46-8d05-4e93-a712-%012d", i)
		var lines []string
		for n := range 10 {
			lines = append(lines, grownRecord(session, fmt.Sprintf("u%d", n), fmt.Sprintf("2026-08-09T%02d:%02d:%02d.000Z", i/60, i%60, n),
				fmt.Sprintf("session %d turn %d %s", i, n, strings.Repeat("words ", 20))))
		}
		files["-p/"+session+".jsonl"] = strings.Join(lines, "\n")
	}
	root := tinyCorpus(t, files)
	s := storeDecodedBy(t, root, t.TempDir(), strip.ClaudeCode())
	mustUpdate(t, s)
	for name := range files {
		if err := os.Remove(filepath.Join(root, name)); err != nil {
			t.Fatal(err)
		}
	}
	return s, mustTurns(t, s)
}

// Transcripts age out while the archive stays, so a repair may drop only the
// turns the damage reached: never one after it, never a file for having lost its
// end, and never put a turn there that was not.
func TestARepairKeepsEveryTurnTheDamageDidNotReach(t *testing.T) {
	shrinkBlocks(t, 4<<10)
	zero := func(b []byte, from, to int64) []byte {
		clear(b[from:to])
		return b
	}
	for _, tc := range []struct {
		name string
		// harm damages the file and says from where up to where.
		harm func(b []byte, marks []block) (damaged []byte, from, to int64)
	}{
		{"cut inside a block", func(b []byte, marks []block) ([]byte, int64, int64) {
			at := marks[len(marks)/2].off + 1000
			return b[:at], at, int64(len(b))
		}},
		{"cut between two blocks", func(b []byte, marks []block) ([]byte, int64, int64) {
			at := marks[len(marks)/2].off
			return b[:at], at, int64(len(b))
		}},
		{"a length that runs past the file", func(b []byte, marks []block) ([]byte, int64, int64) {
			at := marks[len(marks)/3].off
			b[at], b[at+1], b[at+2], b[at+3] = 0xff, 0xff, 0xff, 0x7f
			return b, at, at + 4
		}},
		{"a length that is short", func(b []byte, marks []block) ([]byte, int64, int64) {
			at := marks[len(marks)/3].off
			b[at]--
			return b, at, at + 1
		}},
		{"a text length that runs on into the next turn", func(b []byte, marks []block) ([]byte, int64, int64) {
			at := marks[len(marks)/3].off + int64(bytes.Index(b[marks[len(marks)/3].off:], []byte("session "))) - 2
			b[at]++
			return b, at, at + 1
		}},
		{"a block table that misplaces a block", func(b []byte, marks []block) ([]byte, int64, int64) {
			// The first block's entry is two bytes, and the second's offset is next.
			b[len(tierMagic)+1+2]++
			return b, 0, 0
		}},
		{"a block table that counts no blocks", func(b []byte, marks []block) ([]byte, int64, int64) {
			b[len(tierMagic)] = 0
			return b, 0, 0
		}},
		{"a block table of garbage", func(b []byte, marks []block) ([]byte, int64, int64) {
			for i := len(tierMagic); i < int(marks[0].off); i++ {
				b[i] = 0xff
			}
			return b, 0, 0
		}},
		{"a damaged first line", func(b []byte, marks []block) ([]byte, int64, int64) {
			b[3] = 'X'
			return b, 0, 0
		}},
		{"zeros across several turns", func(b []byte, marks []block) ([]byte, int64, int64) {
			at := marks[len(marks)/3].off + 300
			return zero(b, at, at+1500), at, at + 1500
		}},
		{"zeros across several blocks", func(b []byte, marks []block) ([]byte, int64, int64) {
			from, to := marks[len(marks)/3].off+300, marks[len(marks)/2].off+300
			return zero(b, from, to), from, to
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, before := soloSessions(t)
			blob := tierBytes(t, s, schema.TierConversation)
			marks, head, _ := parseHeader(blob, int64(len(blob)))
			if len(marks) < 10 {
				t.Fatalf("the archive has %d blocks, too few to damage one of", len(marks))
			}
			damaged, from, to := tc.harm(slices.Clone(blob), marks)
			if err := os.WriteFile(s.TierPath(schema.TierConversation), damaged, 0o644); err != nil {
				t.Fatal(err)
			}
			var want []schema.Turn
			f := frames{b: blob, off: head}
			for _, turn := range before {
				lo := int64(f.off)
				var e entry
				f.entry(&e)
				if int64(f.off) <= from || lo >= to {
					want = append(want, turn)
				}
			}
			if (len(want) == len(before)) != (to == 0) || len(want) < len(before)/3 {
				t.Fatalf("the damage reached %d of %d turns", len(before)-len(want), len(before))
			}

			s = storeDecodedBy(t, s.root, s.dir, strip.ClaudeCode())
			s.force = true
			mustUpdate(t, s)
			sameTurns(t, "after the repair", mustTurns(t, s), want)
			if rep, err := s.Verify(); err != nil || !rep.OK {
				t.Errorf("after the repair: ok=%v problems=%v err=%v", rep.OK, rep.Problems, err)
			}
		})
	}
}

// A disk that fails a read has not damaged the file. An update that took it for
// damage would index only what it could read and archive the rest a second time.
func TestAnUpdateThatCannotReadTheArchiveChangesNothing(t *testing.T) {
	root, _ := crashCorpus(t)
	s := newStore(t, root)
	mustUpdate(t, s)
	before := storeFiles(t, s)

	path := s.TierPath(schema.TierConversation)
	move := func(from, to string) {
		if err := os.Rename(from, to); err != nil {
			t.Fatal(err)
		}
	}
	move(path, path+".away")
	// A directory opens and then fails to read. An empty one can have no size, which
	// makes it an empty file instead.
	if err := os.MkdirAll(filepath.Join(path, "entry"), 0o700); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Stat(path); err != nil || fi.Size() == 0 {
		t.Skip("a directory has no size here, so nothing would be read")
	}
	s.root = oneRecordCorpus(t, "s2", "u2", "2026-08-09T10:00:01.000Z", "bravo")
	s.force = true
	// The file reads again before the update gets as far as writing.
	s.onStatted = func(string) {
		s.onStatted = nil
		move(path, path+".dir")
		move(path+".away", path)
	}
	_, err := s.Update()
	if s.onStatted != nil {
		move(path, path+".dir")
		move(path+".away", path)
	}
	if err == nil {
		t.Error("the update reported success over an archive it could not read")
	}
	if err := os.RemoveAll(path + ".dir"); err != nil {
		t.Fatal(err)
	}
	sameFiles(t, "after the failed update", before, storeFiles(t, s))
}

func TestAReadOfADamagedArchiveLeavesNoFileOpen(t *testing.T) {
	open := func() int {
		fds, err := os.ReadDir("/proc/self/fd")
		if err != nil {
			t.Skip("this platform does not list a process's open files")
		}
		return len(fds)
	}
	s := newStore(t, t.TempDir())
	if err := os.WriteFile(s.TierPath(schema.TierConversation), []byte("not a tier file"), 0o600); err != nil {
		t.Fatal(err)
	}
	// A collection would close what was dropped and hide it.
	defer debug.SetGCPercent(debug.SetGCPercent(-1))
	before := open()
	for range 32 {
		if _, err := s.View(); err == nil {
			t.Fatal("the file was read")
		}
	}
	if after := open(); after >= before+32 {
		t.Errorf("%d files are open after 32 failed reads, %d before", after, before)
	}
}
