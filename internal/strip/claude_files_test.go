package strip

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/mayberuk/recall/internal/schema"
)

func documentTurns(t *testing.T, root, rel string) []schema.Turn {
	t.Helper()
	var out []schema.Turn
	err := ClaudeCode().Document(root, rel, func(turn schema.Turn) bool {
		out = append(out, turn)
		return true
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestOnlyTextUnderASessionsToolResultsIsADocument(t *testing.T) {
	p := ClaudeCode()
	for rel, want := range map[string]bool{
		"-w-app/s1/tool-results/a.txt":            true,
		"-w-app/s1/tool-results/a.md":             true,
		"-w-app/s1/tool-results/a.json":           true,
		"-w-app/s1/tool-results/a.png":            false,
		"-w-app/s1/notes/a.txt":                   false,
		"-w-app/tool-results/a.txt":               false,
		"-w-app/s1.jsonl":                         false,
		"-w-app/s1/subagents/tool-results/no.txt": false,
	} {
		if got := p.IsDocument(rel); got != want {
			t.Errorf("IsDocument(%q) = %v, want %v", rel, got, want)
		}
	}
}

func TestADocumentIsItsWholeFileInBoundedPieces(t *testing.T) {
	root := t.TempDir()
	lines := strings.Repeat("0123456789\n", 40_000)
	// Two bytes a rune and no newline, one byte off, so a byte cut splits a rune.
	wide := "x" + strings.Repeat("é", 200_000)
	for name, content := range map[string]string{"lines.txt": lines, "wide.txt": wide} {
		rel := "-w-app/s1/tool-results/" + name
		put(t, filepath.Join(root, filepath.FromSlash(rel)), content)

		turns := documentTurns(t, root, rel)
		if len(turns) < 2 {
			t.Fatalf("%s: %d pieces, want several", name, len(turns))
		}
		var joined strings.Builder
		ids := map[string]bool{}
		for i, turn := range turns {
			joined.WriteString(turn.Text)
			ids[turn.UUID] = true
			if len(turn.Text) > 256<<10 || !utf8.ValidString(turn.Text) {
				t.Errorf("%s piece %d: %d bytes, valid %v", name, i, len(turn.Text), utf8.ValidString(turn.Text))
			}
			if name == "lines.txt" && !strings.HasSuffix(turn.Text, "\n") {
				t.Errorf("piece %d ends inside a line", i)
			}
		}
		if joined.String() != content || len(ids) != len(turns) {
			t.Errorf("%s: pieces do not add up to the file, or share ids (%d ids, %d pieces)", name, len(ids), len(turns))
		}
		if again := documentTurns(t, root, rel); !slices.Equal(again, turns) {
			t.Errorf("%s: a second read made different turns", name)
		}
	}
}

func TestADocumentTakesItsSessionsPlaceAndItsOwnTime(t *testing.T) {
	root := t.TempDir()
	put(t, filepath.Join(root, "-w-app", "s1.jsonl"),
		"not json\n"+`{"type":"summary"}`+"\n"+`{"type":"user","sessionId":"s1","cwd":"/w/app","gitBranch":"topic"}`+"\n")
	for _, session := range []string{"s1", "gone"} {
		path := filepath.Join(root, "-w-app", session, "tool-results", "a.txt")
		put(t, path, "out")
		at := time.Date(2026, 3, 4, 5, 6, 7, 8_000_000, time.UTC)
		if err := os.Chtimes(path, at, at); err != nil {
			t.Fatal(err)
		}
	}

	got := documentTurns(t, root, "-w-app/s1/tool-results/a.txt")
	want := schema.Turn{Session: "s1", TS: "2026-03-04T05:06:07.008Z", Tier: schema.TierResult,
		Author: schema.AuthorSystem, CWD: "/w/app", Branch: "topic", Text: "out"}
	if len(got) != 1 {
		t.Fatalf("turns = %+v", got)
	}
	want.UUID = got[0].UUID
	if got[0] != want {
		t.Errorf("turn = %+v, want %+v", got[0], want)
	}

	orphan := documentTurns(t, root, "-w-app/gone/tool-results/a.txt")
	if len(orphan) != 1 || orphan[0].Session != "gone" || orphan[0].CWD != "" || orphan[0].Text != "out" {
		t.Errorf("output of a session with no transcript: %+v", orphan)
	}
}

func TestAnEmptyOrMissingDocumentMakesNoTurns(t *testing.T) {
	root := t.TempDir()
	put(t, filepath.Join(root, "-w-app", "s1", "tool-results", "empty.txt"), "")
	if got := documentTurns(t, root, "-w-app/s1/tool-results/empty.txt"); len(got) != 0 {
		t.Errorf("turns = %+v", got)
	}
	err := ClaudeCode().Document(root, "-w-app/s1/tool-results/none.txt", func(schema.Turn) bool { return true })
	if !os.IsNotExist(err) {
		t.Errorf("err = %v, want not-exist", err)
	}
}

func TestExtraRootsAreEachRealDirectoryOnceAndNeverTheMainOne(t *testing.T) {
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	main, second := filepath.Join(home, "main"), filepath.Join(home, "acct", "b", "projects")
	for _, dir := range []string{main, second, filepath.Join(home, "acct", "a"), filepath.Join(home, "acct", "c")} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	put(t, filepath.Join(home, "acct", "d", "projects"), "a file, not a directory")
	if err := os.Symlink(main, filepath.Join(home, "acct", "a", "projects")); err != nil {
		t.Skipf("no symlinks here: %v", err)
	}
	if err := os.Symlink(second, filepath.Join(home, "acct", "c", "projects")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("CLAUDE_PROJECTS_DIR", main)

	t.Setenv("RECALL_CLAUDE_EXTRA_DIRS", "")
	if got := ClaudeCode().ExtraRoots(); len(got) != 0 {
		t.Errorf("unset: %q", got)
	}
	t.Setenv("RECALL_CLAUDE_EXTRA_DIRS", strings.Join(
		[]string{"~/acct/*/projects", second, filepath.Join(home, "absent"), "["}, string(os.PathListSeparator)))
	if got := ClaudeCode().ExtraRoots(); !slices.Equal(got, []string{second}) {
		t.Errorf("ExtraRoots = %q, want only %q", got, second)
	}
}

func TestADocumentOfAMovedSessionTakesTheDirectoryItMovedTo(t *testing.T) {
	root := t.TempDir()
	put(t, filepath.Join(root, "-w-app", "s1.jsonl"),
		`{"type":"user","sessionId":"s1","relocatedCwd":"/w/moved","gitBranch":"topic"}`+"\n")
	put(t, filepath.Join(root, "-w-app", "s1", "tool-results", "a.txt"), "out")

	got := documentTurns(t, root, "-w-app/s1/tool-results/a.txt")
	if len(got) != 1 || got[0].CWD != "/w/moved" || got[0].Branch != "topic" {
		t.Errorf("turns = %+v", got)
	}
}
