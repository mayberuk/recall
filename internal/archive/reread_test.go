package archive

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mayberuk/recall/internal/jsonl"
	"github.com/mayberuk/recall/internal/schema"
)

const (
	keptSess = "7a000000-0000-4000-8000-00000000000a"
	goneSess = "7a000000-0000-4000-8000-00000000000b"
)

func uid(n int) string { return fmt.Sprintf("7a000000-0000-4000-8000-%012d", n) }

func at(sec int) string { return fmt.Sprintf("2026-08-09T10:00:%02d.000Z", sec) }

func prompted(session string, n int, source, text string) string {
	return fmt.Sprintf(`{"type":"user","uuid":%q,"sessionId":%q,"timestamp":%q,"cwd":"/w/app","promptSource":%q,"message":{"role":"user","content":%q}}`,
		uid(n), session, at(n), source, text)
}

func queued(session string, n int, text string) string {
	return fmt.Sprintf(`{"type":"attachment","uuid":%q,"sessionId":%q,"timestamp":%q,"cwd":"/w/app","attachment":{"type":"queued_command","commandMode":"prompt","prompt":%q}}`,
		uid(n), session, at(n), text)
}

// asBefore is a decoder of an earlier release: no queued messages, and a message
// a tool delivered counted as the harness's.
func asBefore(rec jsonl.Record) ([]schema.Turn, bool) { return stubStrip(rec) }

func asNow(rec jsonl.Record) ([]schema.Turn, bool) {
	if rec.Type() == "attachment" {
		return []schema.Turn{{
			Session: rec.SessionID(), UUID: rec.UUID(), TS: rec.Timestamp(), CWD: rec.CWD(),
			Tier: schema.TierConversation, Author: schema.AuthorUnknown,
			Text: rec.Get("attachment.prompt").String(),
		}}, true
	}
	turns, ok := stubStrip(rec)
	if src, _ := rec.PromptSource(); src == "sdk" {
		for i := range turns {
			turns[i].Author = schema.AuthorUnknown
		}
	}
	return turns, ok
}

// inEveryTier files each decoded turn once per tier.
func inEveryTier(strip func(jsonl.Record) ([]schema.Turn, bool)) func(jsonl.Record) ([]schema.Turn, bool) {
	return func(rec jsonl.Record) ([]schema.Turn, bool) {
		turns, ok := strip(rec)
		if !ok {
			return nil, false
		}
		var out []schema.Turn
		for _, tier := range tierFiles {
			for _, t := range turns {
				t.Tier = tier
				out = append(out, t)
			}
		}
		return out, true
	}
}

// upgradeCorpus is two sessions: one whose transcript stays, holding a message
// sent mid-task between its two records, and one whose transcript can be removed.
func upgradeCorpus(t *testing.T) (root, goneFile string) {
	t.Helper()
	root = tinyCorpus(t, map[string]string{
		"-p/" + keptSess + ".jsonl": strings.Join([]string{
			prompted(keptSess, 1, "sdk", "start the work"),
			queued(keptSess, 2, "also check the logs"),
			prompted(keptSess, 3, "typed", "thanks"),
		}, "\n"),
		"-p/" + goneSess + ".jsonl": strings.Join([]string{
			prompted(goneSess, 4, "sdk", "an older request"),
			queued(goneSess, 5, "never archived"),
		}, "\n"),
	})
	return root, filepath.Join(root, "-p", goneSess+".jsonl")
}

// forgetDecoder leaves the store as a release with no decoder version wrote it.
func forgetDecoder(t *testing.T, s *Store) {
	t.Helper()
	m, ok := s.loadMeta()
	if !ok {
		t.Fatal("no metadata to rewrite")
	}
	m.Decoder = 0
	if err := s.writeMeta(m); err != nil {
		t.Fatal(err)
	}
	if err := s.writeChecksums(); err != nil {
		t.Fatal(err)
	}
}

func oldArchive(t *testing.T, root string, strip func(jsonl.Record) ([]schema.Turn, bool)) *Store {
	t.Helper()
	s := storeWith(t, root, "", strip)
	mustUpdate(t, s)
	forgetDecoder(t, s)
	return s
}

// said is each turn as "author: text", in corpus order.
func said(turns []schema.Turn, session string, tier schema.Tier) []string {
	var out []string
	for _, t := range turns {
		if t.Session == session && t.Tier == tier {
			out = append(out, string(t.Author)+": "+t.Text)
		}
	}
	return out
}

func wantSaid(t *testing.T, turns []schema.Turn, session string, tier schema.Tier, want ...string) {
	t.Helper()
	if got := said(turns, session, tier); !slices.Equal(got, want) {
		t.Errorf("session %s, %s tier:\n got %q\nwant %q", session[len(session)-1:], tier, got, want)
	}
}

func TestARereadCorrectsAuthorsAddsMissedMessagesAndKeepsGoneSessions(t *testing.T) {
	root, goneFile := upgradeCorpus(t)
	old := oldArchive(t, root, asBefore)
	wantSaid(t, mustTurns(t, old), keptSess, schema.TierConversation, "system: start the work", "human: thanks")
	if err := os.Remove(goneFile); err != nil {
		t.Fatal(err)
	}

	s := storeWith(t, root, old.Dir(), asNow)
	if !s.Stale() {
		t.Fatal("an archive with no decoder version is not reported stale")
	}
	res := mustUpdate(t, s)

	if res.Rebuilt {
		t.Error("the update reports a rebuild of a sound archive")
	}
	got := mustTurns(t, s)
	// In time order, and each once: the author changed where it was.
	wantSaid(t, got, keptSess, schema.TierConversation,
		"unknown: start the work", "unknown: also check the logs", "human: thanks")
	// Its transcript is gone, so it keeps what was archived, old author included.
	wantSaid(t, got, goneSess, schema.TierConversation, "system: an older request")
	if s.Stale() {
		t.Error("the archive is still stale after the reread")
	}
}

func TestAnArchiveTheCurrentDecoderWroteIsNotReread(t *testing.T) {
	root, _ := upgradeCorpus(t)
	old := storeWith(t, root, "", asBefore)
	mustUpdate(t, old)

	s := storeWith(t, root, old.Dir(), asNow)
	if s.Stale() {
		t.Fatal("a current archive is reported stale")
	}
	if res := mustUpdate(t, s); res.FilesWhole != 0 {
		t.Errorf("%d files read again with nothing changed", res.FilesWhole)
	}
	wantSaid(t, mustTurns(t, s), keptSess, schema.TierConversation, "system: start the work", "human: thanks")
}

func TestASecondRereadChangesNothing(t *testing.T) {
	root, _ := upgradeCorpus(t)
	old := oldArchive(t, root, inEveryTier(asBefore))
	s := storeWith(t, root, old.Dir(), inEveryTier(asNow))
	mustUpdate(t, s)
	once, turns := archived(t, s), mustTurns(t, s)

	forgetDecoder(t, s)
	res := mustUpdate(t, s)

	if res.FilesWhole != 2 {
		t.Fatalf("%d files read whole, want both: the second reread did not happen", res.FilesWhole)
	}
	if res.TurnsAdded != 0 {
		t.Errorf("%d turns added by a second reread", res.TurnsAdded)
	}
	sameTurns(t, "after a second reread", mustTurns(t, s), turns)
	if got := archived(t, s); string(got) != string(once) {
		t.Errorf("the tier files changed: %d bytes, were %d", len(got), len(once))
	}
}

// Each tier file is renamed into place on its own, so a reread can stop with one
// tier rewritten and the rest, with the metadata, as they were.
func TestARereadStoppedBetweenTwoTiersIsFinishedByTheNextUpdate(t *testing.T) {
	root, goneFile := upgradeCorpus(t)
	old := oldArchive(t, root, inEveryTier(asBefore))
	if err := os.Remove(goneFile); err != nil {
		t.Fatal(err)
	}

	ghost := t.TempDir()
	copyDir(t, old.Dir(), ghost)
	finished := storeWith(t, root, ghost, inEveryTier(asNow))
	mustUpdate(t, finished)
	want := mustTurns(t, finished)
	copyFile(t, finished.TierPath(schema.TierConversation), old.TierPath(schema.TierConversation))

	s := storeWith(t, root, old.Dir(), inEveryTier(asNow))
	between := mustTurns(t, s)
	wantSaid(t, between, goneSess, schema.TierConversation, "system: an older request")
	wantSaid(t, between, keptSess, schema.TierInvocation, "system: start the work", "human: thanks")

	mustUpdate(t, s)
	got := mustTurns(t, s)
	sameTurns(t, "after finishing the reread", got, want)
	for _, tier := range tierFiles {
		wantSaid(t, got, keptSess, tier,
			"unknown: start the work", "unknown: also check the logs", "human: thanks")
		wantSaid(t, got, goneSess, tier, "system: an older request")
	}
}

// A tail is where the newest turns are, and a reread has to reach them too.
func TestARereadReachesTurnsStillInATail(t *testing.T) {
	root, _ := upgradeCorpus(t)
	keepTail(t)
	s := storeWith(t, root, "", asBefore)
	mustUpdate(t, s)
	appendRecord(t, filepath.Join(root, "-p", keptSess+".jsonl"), prompted(keptSess, 6, "sdk", "one more"))
	mustUpdate(t, s)
	if len(tailFiles(t, s)) == 0 {
		t.Fatal("no tail to reread")
	}
	forgetDecoder(t, s)

	now := storeWith(t, root, s.Dir(), asNow)
	mustUpdate(t, now)

	wantSaid(t, mustTurns(t, now), keptSess, schema.TierConversation,
		"unknown: start the work", "unknown: also check the logs", "human: thanks", "unknown: one more")
}

func TestAMessageFoundByARereadIsFiledWithItsSessionWhenTheCheckoutIsGone(t *testing.T) {
	root, _ := upgradeCorpus(t)
	old := oldArchive(t, root, asBefore)

	s := storeWith(t, root, old.Dir(), asNow)
	s.resolve = func(string) string { return "" }
	mustUpdate(t, s)

	for _, turn := range mustTurns(t, s) {
		if turn.Text == "also check the logs" {
			if turn.Repo != "repo(app)" {
				t.Errorf("repo = %q, want the one the rest of its session is filed under", turn.Repo)
			}
			return
		}
	}
	t.Error("the queued message was not archived")
}

// Two transcripts of one session hold record 1: the session file as the typed
// message, a later-sorting file as a sidechain copy. A cold build keeps the first.
func TestARereadTakesARecordsAuthorFromItsFirstSighting(t *testing.T) {
	side := strings.Replace(prompted(keptSess, 1, "typed", "please fix it"), `"type":"user"`, `"type":"user","isSidechain":true`, 1)
	root := tinyCorpus(t, map[string]string{
		"-p/" + keptSess + ".jsonl":                   prompted(keptSess, 1, "typed", "please fix it"),
		"-p/" + keptSess + "/subagents/agent-1.jsonl": side,
	})
	cold := storeWith(t, root, "", asNow)
	mustUpdate(t, cold)
	wantSaid(t, mustTurns(t, cold), keptSess, schema.TierConversation, "human: please fix it")
	forgetDecoder(t, cold)
	mustUpdate(t, cold)
	wantSaid(t, mustTurns(t, cold), keptSess, schema.TierConversation, "human: please fix it")
}

func noUUID(line string, n int) string { return strings.Replace(line, `"uuid":"`+uid(n)+`",`, "", 1) }

// A turn with no uuid whose author changed is recognised during the reread only.
func TestATurnWithNoUUIDIsNotStoredAgainByALaterWholeRead(t *testing.T) {
	root := tinyCorpus(t, map[string]string{"-p/" + keptSess + ".jsonl": noUUID(prompted(keptSess, 1, "sdk", "no uuid here"), 1)})
	old := oldArchive(t, root, asBefore)
	s := storeWith(t, root, old.Dir(), asNow)
	mustUpdate(t, s)
	wantSaid(t, mustTurns(t, s), keptSess, schema.TierConversation, "system: no uuid here")
	later := time.Now().Add(time.Hour)
	if err := os.Chtimes(filepath.Join(root, "-p", keptSess+".jsonl"), later, later); err != nil {
		t.Fatal(err)
	}
	mustUpdate(t, s)
	wantSaid(t, mustTurns(t, s), keptSess, schema.TierConversation, "system: no uuid here")
}

// One session, one directory, archived under two repos because the directory
// became a checkout between two updates.
func TestARereadStoresATurnWithNoUUIDOnceThoughItsDirectoryChangedRepo(t *testing.T) {
	file := "-p/" + keptSess + ".jsonl"
	root := tinyCorpus(t, map[string]string{file: noUUID(prompted(keptSess, 1, "typed", "first"), 1)})
	s := storeWith(t, root, "", asBefore)
	s.resolve = func(string) string { return "outside any repo" }
	mustUpdate(t, s)
	appendRecord(t, filepath.Join(root, file), noUUID(prompted(keptSess, 2, "typed", "second"), 2))
	s = storeWith(t, root, s.Dir(), asBefore)
	mustUpdate(t, s)
	wantSaid(t, mustTurns(t, s), keptSess, schema.TierConversation, "human: first", "human: second")
	forgetDecoder(t, s)
	mustUpdate(t, s)
	wantSaid(t, mustTurns(t, s), keptSess, schema.TierConversation, "human: first", "human: second")
}

// A transcript that cannot be read during the reread and can afterwards.
func TestATranscriptUnreadableDuringTheRereadIsCorrectedOnceItReads(t *testing.T) {
	root, goneFile := upgradeCorpus(t)
	old := oldArchive(t, root, asBefore)
	if err := os.Chmod(goneFile, 0); err != nil {
		t.Fatal(err)
	}
	s := storeWith(t, root, old.Dir(), asNow)
	res := mustUpdate(t, s)
	t.Log("unreadable:", len(res.Unreadable))
	_ = os.Chmod(goneFile, 0o644)
	mustUpdate(t, s)
	wantSaid(t, mustTurns(t, s), goneSess, schema.TierConversation, "unknown: an older request", "unknown: never archived")
}

// Between the first tier's rename and the tail's removal a reader merges the two.
func TestAReaderBetweenTheRenameAndTheTailsRemovalSeesATurnOnce(t *testing.T) {
	root, _ := upgradeCorpus(t)
	keepTail(t)
	s := storeWith(t, root, "", asBefore)
	mustUpdate(t, s)
	appendRecord(t, filepath.Join(root, "-p", keptSess+".jsonl"), prompted(keptSess, 6, "sdk", "one more"))
	mustUpdate(t, s)
	forgetDecoder(t, s)
	ghost := t.TempDir()
	copyDir(t, s.Dir(), ghost)
	done := storeWith(t, root, ghost, asNow)
	mustUpdate(t, done)
	copyFile(t, done.TierPath(schema.TierConversation), s.TierPath(schema.TierConversation))
	between := storeWith(t, root, s.Dir(), asNow)
	wantSaid(t, mustTurns(t, between), keptSess, schema.TierConversation,
		"unknown: start the work", "unknown: also check the logs", "human: thanks", "unknown: one more")
}

// Each case keeps one session's transcript from the reread and brings it back.
func TestATranscriptNotThereForTheRereadIsCorrectedOnceItIsBack(t *testing.T) {
	rename := func(t *testing.T, from, to string) {
		t.Helper()
		if err := os.Rename(from, to); err != nil {
			t.Fatal(err)
		}
	}
	other := "7a000000-0000-4000-8000-00000000000c"
	for name, away := range map[string]func(t *testing.T, root, goneFile string) (back func()){
		"a missing root": func(t *testing.T, root, _ string) func() {
			rename(t, root, root+".away")
			return func() { rename(t, root+".away", root) }
		},
		"a root holding other files": func(t *testing.T, root, _ string) func() {
			rename(t, root, root+".away")
			if err := os.MkdirAll(filepath.Join(root, "-q"), 0o755); err != nil {
				t.Fatal(err)
			}
			line := prompted(other, 9, "typed", "elsewhere") + "\n"
			if err := os.WriteFile(filepath.Join(root, "-q", other+".jsonl"), []byte(line), 0o644); err != nil {
				t.Fatal(err)
			}
			return func() {
				rename(t, filepath.Join(root+".away", "-p"), filepath.Join(root, "-p"))
			}
		},
		"an unreadable file": func(t *testing.T, _, goneFile string) func() {
			if err := os.Chmod(goneFile, 0); err != nil {
				t.Fatal(err)
			}
			if f, err := os.Open(goneFile); err == nil {
				_ = f.Close()
				t.Skip("this user reads a file with no permission bits")
			}
			return func() {
				if err := os.Chmod(goneFile, 0o644); err != nil {
					t.Fatal(err)
				}
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			root, goneFile := upgradeCorpus(t)
			old := oldArchive(t, root, asBefore)
			back := away(t, root, goneFile)
			s := storeWith(t, root, old.Dir(), asNow)
			mustUpdate(t, s)
			wantSaid(t, mustTurns(t, s), goneSess, schema.TierConversation, "system: an older request")

			before, err := os.Stat(s.MetaPath())
			if err != nil {
				t.Fatal(err)
			}
			if s.Stale() {
				t.Error("an archive with nothing to reread from is reported stale")
			}
			res := mustUpdate(t, s)
			after, err := os.Stat(s.MetaPath())
			if err != nil {
				t.Fatal(err)
			}
			if res.Wrote || !os.SameFile(before, after) {
				t.Error("a run that could read nothing owed rewrote the archive")
			}

			back()
			if !s.Stale() {
				t.Error("an archive whose owed transcript is back is not reported stale")
			}
			mustUpdate(t, s)
			got := mustTurns(t, s)
			wantSaid(t, got, keptSess, schema.TierConversation,
				"unknown: start the work", "unknown: also check the logs", "human: thanks")
			wantSaid(t, got, goneSess, schema.TierConversation,
				"unknown: an older request", "unknown: never archived")
			if s.Stale() {
				t.Error("the archive is still stale with every transcript read")
			}
		})
	}
}

// The new decoder version must reach disk only after the turns it describes: a
// version written first would end the reread for good when a later write fails.
func TestAFailedRereadLeavesTheArchiveMarkedOld(t *testing.T) {
	root, _ := upgradeCorpus(t)
	old := oldArchive(t, root, asBefore)
	s := storeWith(t, root, old.Dir(), asNow)
	last := s.TierPath(tierFiles[len(tierFiles)-1])
	saved, err := os.ReadFile(last)
	if err != nil {
		t.Fatal(err)
	}
	var once sync.Once
	s.onStatted = func(string) {
		once.Do(func() {
			if err := os.Remove(last); err != nil {
				t.Error(err)
			}
			if err := os.Mkdir(last, 0o755); err != nil {
				t.Error(err)
			}
		})
	}
	if _, err := s.Update(); err == nil {
		t.Fatal("an update that could not finish its tiers reports no error")
	}
	if m, ok := s.loadMeta(); !ok || m.Decoder != 0 {
		t.Errorf("the metadata records decoder %d before every tier was written", m.Decoder)
	}

	if err := os.Remove(last); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(last, saved, 0o644); err != nil {
		t.Fatal(err)
	}
	s = storeWith(t, root, old.Dir(), asNow)
	mustUpdate(t, s)
	wantSaid(t, mustTurns(t, s), keptSess, schema.TierConversation,
		"unknown: start the work", "unknown: also check the logs", "human: thanks")
}
