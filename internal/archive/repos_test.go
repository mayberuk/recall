package archive

import (
	"encoding/binary"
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

// identified reports whether this platform identifies files, which is the only
// place a summary is written or blocks are skipped. Elsewhere every scoped read
// reads every block, and only the equality checks apply.
func identified(t *testing.T, path string) (fileID, bool) {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return identify(info)
}

func skipUnlessIdentified(t *testing.T, s *Store) {
	t.Helper()
	if _, ok := identified(t, s.TierPath(schema.TierConversation)); !ok {
		t.Skip("files are not identified on this platform, so no summary is written")
	}
}

// scoped is one read of the turns keep accepts, how many blocks it took, and a
// second read of every turn from the same open files.
type scoped struct {
	turns  []schema.Turn
	blocks int
	view   *View
}

func readScoped(t *testing.T, s *Store, keep func(string) bool, want ...schema.Tier) (scoped, error) {
	t.Helper()
	v, err := (&Group{stores: []*Store{s}}).Open(want...)
	if err != nil {
		return scoped{}, err
	}
	t.Cleanup(func() { _ = v.Close() })
	b, err := v.Blocks(keep)
	if err != nil {
		return scoped{}, err
	}
	got, err := readBlocks(b)
	return scoped{bare(got), b.Len(), v}, err
}

func (r scoped) rest() (scoped, error) {
	b, err := r.view.Blocks(nil)
	if err != nil {
		return scoped{}, err
	}
	got, err := readBlocks(b)
	return scoped{bare(got), b.Len(), r.view}, err
}

func scopedStore(t *testing.T) (*Store, fixtures.Corpus) {
	t.Helper()
	shrinkBlocks(t, 2<<10)
	c := corpus(t)
	s := storeWith(t, c.Root, "", tieredStrip)
	mustUpdate(t, s)
	return s, c
}

// checkScoped holds a scoped read to its contract for every scope: it returns
// what filtering every turn would, and the same open files still give them all.
// It returns whether any scope read fewer blocks than there are.
func checkScoped(t *testing.T, s *Store, what string) bool {
	t.Helper()
	whole, err := readScoped(t, s, nil)
	if err != nil {
		t.Fatal(err)
	}
	all := whole.turns
	if len(reposIn(all)) < 3 {
		t.Fatalf("%s: the fixture carries %d repos; skipping needs several", what, len(reposIn(all)))
	}
	narrowed := false
	for name, keep := range scopes(all) {
		got, err := readScoped(t, s, keep)
		if err != nil {
			t.Fatalf("%s, %s: %v", what, name, err)
		}
		sameTurns(t, what+", "+name, got.turns, inRepo(all, keep))
		rest, err := got.rest()
		if err != nil {
			t.Fatalf("%s, %s: all: %v", what, name, err)
		}
		sameTurns(t, what+", "+name+", all", rest.turns, all)
		narrowed = narrowed || got.blocks < rest.blocks
	}
	return narrowed
}

func TestAScopedReadKeepsEveryTurnInScope(t *testing.T) {
	s, _ := scopedStore(t)
	if !checkScoped(t, s, "base only") {
		skipUnlessIdentified(t, s)
		t.Fatal("no scope skipped a block, so nothing here tests skipping")
	}
}

func TestAScopedReadMergesTheTail(t *testing.T) {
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
		skipUnlessIdentified(t, s)
		t.Fatal("no scope skipped a block, so nothing here tests skipping")
	}
}

// Every way a summary can fail to describe the base it sits beside must read
// that tier whole, never trust it.
func TestAScopedReadReadsWholeOnASummaryItCannotTrust(t *testing.T) {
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
		"rewritten in place, mtime restored": func(t *testing.T, s *Store) {
			path := s.TierPath(schema.TierConversation)
			b := tierFileBytes(t, path)
			info, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			was, _ := identified(t, path)
			if err := os.WriteFile(path, b, 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.Chtimes(path, time.Now(), info.ModTime()); err != nil {
				t.Fatal(err)
			}
			now, _ := identified(t, path)
			if now == was {
				t.Skip("this filesystem's clock did not advance the ctime across the rewrite")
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
			skipUnlessIdentified(t, s)
			whole, err := readScoped(t, s, nil, schema.TierConversation)
			if err != nil {
				t.Fatal(err)
			}
			keep := func(r string) bool { return r == reposIn(whole.turns)[0] }
			if got, _ := readScoped(t, s, keep, schema.TierConversation); got.blocks == whole.blocks {
				t.Fatal("the intact summary skipped nothing, so this case proves nothing")
			}
			spoil(t, s)
			got, err := readScoped(t, s, keep, schema.TierConversation)
			if err != nil {
				t.Fatal(err)
			}
			if got.blocks != whole.blocks {
				t.Errorf("read %d of %d blocks on the word of a summary it cannot trust", got.blocks, whole.blocks)
			}
			sameTurns(t, name, got.turns, inRepo(whole.turns, keep))
		})
	}
}

// A block count too large for an int converts to a negative one, which every
// bound check passed and make then panicked on. The update after such damage
// summarises every tier, so it reached the parser even when nothing changed.
func TestAnUnrepresentableBlockCountIsDamageNotAPanic(t *testing.T) {
	s, _ := scopedStore(t)
	path := s.TierPath(schema.TierResult)
	b := tierFileBytes(t, path)
	f := frames{b: b, off: len(tierMagic)}
	f.num()
	huge := binary.AppendUvarint(nil, 1<<63)
	if len(huge) < f.off-len(tierMagic) {
		t.Fatal("the varint for 2^63 is shorter than the count it replaces; the fixture needs more blocks")
	}
	damaged := append(append(append([]byte{}, b[:len(tierMagic)]...), huge...), b[len(tierMagic)+len(huge):]...)
	if err := os.WriteFile(path, damaged, 0o644); err != nil {
		t.Fatal(err)
	}
	if marks, _, _ := parseHeader(damaged, int64(len(damaged))); marks != nil {
		t.Fatal("parseHeader accepted a block count of 2^63")
	}
	s.summarize()
}

// The wider probe reads the files the scoped read opened, so a fold that lands
// between the two cannot make it see an archive the search did not.
func TestAWiderReadUsesTheFilesTheScopedOneOpened(t *testing.T) {
	shrinkBlocks(t, 2<<10)
	c := corpus(t)
	restore := cut(t, c.Path(fixtures.FileNeedle))
	s := storeWith(t, c.Root, "", tieredStrip)
	mustUpdate(t, s)
	before, err := readScoped(t, s, nil)
	if err != nil {
		t.Fatal(err)
	}
	search, err := readScoped(t, s, func(r string) bool { return r == reposIn(before.turns)[0] })
	if err != nil {
		t.Fatal(err)
	}

	restore()
	foldNext(t)
	other := storeWith(t, c.Root, s.Dir(), tieredStrip)
	mustUpdate(t, other)
	if len(mustTurns(t, other)) == len(before.turns) {
		t.Fatal("the fold added no turns, so this case proves nothing")
	}

	whole, err := search.rest()
	if err != nil {
		t.Fatal(err)
	}
	sameTurns(t, "all after a fold", whole.turns, before.turns)
}

// A skipped block is never read, so damage inside one surfaces when the rest is,
// not as a silently short answer from it.
func TestDamageInASkippedBlockIsReportedByTheReadThatNeedsIt(t *testing.T) {
	s, _ := scopedStore(t)
	skipUnlessIdentified(t, s)
	all := mustTurns(t, s)
	keep := func(r string) bool { return r == reposIn(all)[0] }

	path := s.TierPath(schema.TierConversation)
	data := tierFileBytes(t, path)
	marks, _, _ := parseHeader(data, int64(len(data)))
	sm, _ := readSummary(s.reposPath(schema.TierConversation))
	pick, _ := sm.picks(keep)
	victim := slices.Index(pick, false)
	if victim < 0 {
		t.Fatal("every block holds the repo, so nothing is skipped")
	}

	f, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	// Overwriting a block's first varint with continuation bytes leaves the
	// block undecodable. The summary is stamped with whatever identity the file
	// has now, so this is damage the summary cannot see, such as a bad sector.
	if _, err := f.WriteAt([]byte{0xff, 0xff, 0xff, 0xff}, marks[victim].off); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	sm.id, _ = identified(t, path)
	if err := os.WriteFile(s.reposPath(schema.TierConversation), sm.encode(), 0o644); err != nil {
		t.Fatal(err)
	}

	got, err := readScoped(t, s, keep, schema.TierConversation)
	if err != nil {
		t.Fatalf("the scoped read decoded the damaged block: %v", err)
	}
	if _, err := got.rest(); err == nil {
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
	skipUnlessIdentified(t, s)
	described := func(what string) {
		for _, tier := range tierFiles {
			fr, err := openFramed(s.TierPath(tier))
			if err != nil {
				t.Fatal(err)
			}
			defer fr.close()
			sm, ok := readSummary(s.reposPath(tier))
			if !ok || !sm.describes(fr.head, len(fr.marks), fr.id) {
				t.Fatalf("%s: %s has no summary describing it", what, tier)
			}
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
