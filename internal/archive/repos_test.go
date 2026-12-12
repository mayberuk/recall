package archive

import (
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mayberuk/recall/internal/fixtures"
	"github.com/mayberuk/recall/internal/schema"
)

func inRepo(turns []schema.Turn, keep func(string) bool) []schema.Turn {
	var out []schema.Turn
	for _, t := range turns {
		if keep(t.Repo) {
			out = append(out, t)
		}
	}
	return out
}

func reposIn(turns []schema.Turn) []string {
	var out []string
	for _, t := range turns {
		if !slices.Contains(out, t.Repo) {
			out = append(out, t.Repo)
		}
	}
	slices.Sort(out)
	return out
}

// scopes is one exact test per repo the archive holds, plus a substring, a
// repo nothing carries, and one accepting everything.
func scopes(all []schema.Turn) map[string]func(string) bool {
	out := map[string]func(string) bool{
		"substring": func(r string) bool { return strings.Contains(r, "repo(") },
		"no repo":   func(r string) bool { return r == "no such repo" },
		"every":     func(string) bool { return true },
	}
	for _, repo := range reposIn(all) {
		out["exact "+repo] = func(r string) bool { return r == repo }
	}
	return out
}

func scopedStore(t *testing.T) (*Store, fixtures.Corpus) {
	t.Helper()
	shrinkBlocks(t, 2<<10)
	c := corpus(t)
	s := storeWith(t, c.Root, "", tieredStrip)
	mustUpdate(t, s)
	return s, c
}

// checkScoped holds TurnsWhere to its contract for every scope: filtering what
// it returns gives what filtering Turns gives, and all gives Turns. It returns
// whether any scope read fewer turns than the archive holds.
func checkScoped(t *testing.T, s *Store, what string) bool {
	t.Helper()
	all := mustTurns(t, s)
	if len(reposIn(all)) < 3 {
		t.Fatalf("%s: the fixture carries %d repos; skipping needs several", what, len(reposIn(all)))
	}
	narrowed := false
	for name, keep := range scopes(all) {
		got, rest, err := s.TurnsWhere(keep)
		if err != nil {
			t.Fatalf("%s, %s: %v", what, name, err)
		}
		sameTurns(t, what+", "+name, inRepo(got, keep), inRepo(all, keep))
		whole, err := rest()
		if err != nil {
			t.Fatalf("%s, %s: all: %v", what, name, err)
		}
		sameTurns(t, what+", "+name+", all", whole, all)
		narrowed = narrowed || len(got) < len(all)
	}
	return narrowed
}

func TestTurnsWhereKeepsEveryTurnInScope(t *testing.T) {
	s, _ := scopedStore(t)
	if !checkScoped(t, s, "base only") {
		t.Fatal("no scope skipped a block, so nothing here tests skipping")
	}
}

func TestTurnsWhereMergesTheTail(t *testing.T) {
	shrinkBlocks(t, 2<<10)
	c := corpus(t)
	restore := cut(t, c.Path(fixtures.FileNeedle))
	s := storeWith(t, c.Root, "", tieredStrip)
	mustUpdate(t, s)
	keepTail(t)
	restore()
	mustUpdate(t, s)
	if len(tailFiles(t, s)) == 0 {
		t.Fatal("the update wrote no tail")
	}
	if !checkScoped(t, s, "base and tail") {
		t.Fatal("no scope skipped a block, so nothing here tests skipping")
	}
}

// Every way a summary can fail to describe the base it sits beside must read
// that tier whole, never trust it.
func TestTurnsWhereReadsWholeOnASummaryItCannotTrust(t *testing.T) {
	for name, spoil := range map[string]func(t *testing.T, s *Store){
		"missing": func(t *testing.T, s *Store) {
			if err := os.Remove(s.reposPath(schema.TierConversation)); err != nil {
				t.Fatal(err)
			}
		},
		"damaged": func(t *testing.T, s *Store) {
			path := s.reposPath(schema.TierConversation)
			b := tierFileBytes(t, path)
			b[len(b)/2] ^= 0xff
			if err := os.WriteFile(path, b, 0o644); err != nil {
				t.Fatal(err)
			}
		},
		"base replaced since": func(t *testing.T, s *Store) {
			path := s.TierPath(schema.TierConversation)
			b := tierFileBytes(t, path)
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, b, 0o644); err != nil {
				t.Fatal(err)
			}
		},
		"unknown tier": func(t *testing.T, s *Store) {
			path := s.reposPath(schema.TierConversation)
			sm, ok := readSummary(path)
			if !ok {
				t.Fatal("the summary does not decode")
			}
			sm.tiers = append(sm.tiers, "mystery")
			if err := os.WriteFile(path, sm.encode(), 0o644); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			s, _ := scopedStore(t)
			all, err := s.Turns(schema.TierConversation)
			if err != nil {
				t.Fatal(err)
			}
			keep := func(r string) bool { return r == reposIn(all)[0] }
			if got, _, _ := s.TurnsWhere(keep, schema.TierConversation); len(got) == len(all) {
				t.Fatal("the intact summary skipped nothing, so this case proves nothing")
			}
			spoil(t, s)
			got, _, err := s.TurnsWhere(keep, schema.TierConversation)
			if err != nil {
				t.Fatal(err)
			}
			sameTurns(t, name, got, all)
		})
	}
}

// all reads the files the scoped read opened, so a fold that lands between the
// two cannot make the wider probe see an archive the search did not.
func TestTurnsWhereAllReadsTheFilesItStartedFrom(t *testing.T) {
	shrinkBlocks(t, 2<<10)
	c := corpus(t)
	restore := cut(t, c.Path(fixtures.FileNeedle))
	s := storeWith(t, c.Root, "", tieredStrip)
	mustUpdate(t, s)
	before := mustTurns(t, s)
	keep := func(r string) bool { return r == reposIn(before)[0] }
	_, rest, err := s.TurnsWhere(keep)
	if err != nil {
		t.Fatal(err)
	}

	restore()
	foldNext(t)
	other := storeWith(t, c.Root, s.Dir(), tieredStrip)
	mustUpdate(t, other)
	if len(mustTurns(t, other)) == len(before) {
		t.Fatal("the fold added no turns, so this case proves nothing")
	}

	whole, err := rest()
	if err != nil {
		t.Fatal(err)
	}
	sameTurns(t, "all after a fold", whole, before)
}

// A skipped block is never decoded, so damage inside one surfaces when the rest
// is read, not as a silently short answer from it.
func TestTurnsWhereReportsDamageInASkippedBlockWhenAllReadsIt(t *testing.T) {
	s, _ := scopedStore(t)
	all := mustTurns(t, s)
	keep := func(r string) bool { return r == reposIn(all)[0] }

	path := s.TierPath(schema.TierConversation)
	data, id, ok := mapIdentified(path)
	if !ok {
		t.Skip("tier files are not mapped on this platform")
	}
	sm, _ := readSummary(s.reposPath(schema.TierConversation))
	pick, _ := sm.picks(keep)
	_, marks, _ := openFrames(data)
	victim := slices.Index(pick, false)
	if victim < 0 {
		t.Fatal("every block holds the repo, so nothing is skipped")
	}
	unmap(data)

	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	// Overwriting a block's first varint with a continuation byte leaves the
	// block undecodable; the size, inode and restored mtime keep the summary
	// matching, so only the skipped read misses it.
	if _, err := f.WriteAt([]byte{0xff, 0xff, 0xff, 0xff}, int64(marks[victim].off)); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, time.Now(), info.ModTime()); err != nil {
		t.Fatal(err)
	}
	if _, id2, _ := mapIdentified(path); id2 != id {
		t.Skip("this filesystem changed the file's identity on an in-place write")
	}

	if _, _, err := s.TurnsWhere(keep, schema.TierConversation); err != nil {
		t.Fatalf("the scoped read decoded the damaged block: %v", err)
	}
	_, rest, _ := s.TurnsWhere(keep, schema.TierConversation)
	if _, err := rest(); err == nil {
		t.Fatal("reading the rest returned no error over a damaged block")
	}
}

// An update leaves every base file with a summary that describes it, and a fold
// replaces the summary along with the base.
func TestUpdateKeepsASummaryBesideEachBase(t *testing.T) {
	shrinkBlocks(t, 2<<10)
	c := corpus(t)
	restore := cut(t, c.Path(fixtures.FileNeedle))
	s := storeWith(t, c.Root, "", tieredStrip)
	mustUpdate(t, s)
	described := func(what string) {
		for _, tier := range tierFiles {
			data, id, ok := mapIdentified(s.TierPath(tier))
			if !ok {
				continue
			}
			sm, ok := readSummary(s.reposPath(tier))
			if !ok || !sm.describes(data, id) {
				t.Fatalf("%s: %s has no summary describing it", what, tier)
			}
			unmap(data)
		}
	}
	described("cold build")

	path := s.reposPath(schema.TierConversation)
	b := tierFileBytes(t, path)
	b[len(b)-1] ^= 0xff
	if err := os.WriteFile(path, b, 0o644); err != nil {
		t.Fatal(err)
	}
	mustUpdate(t, s)
	described("an update with nothing new, over a damaged summary")

	restore()
	foldNext(t)
	mustUpdate(t, s)
	described("after a fold")
}
