package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/mayberuk/recall/internal/archive"
	"github.com/mayberuk/recall/internal/jsonl"
	"github.com/mayberuk/recall/internal/schema"
	"github.com/mayberuk/recall/internal/strip"
)

// unread decodes like Claude Code's provider did before it read RuCode's words:
// every message RuCode delivered is of unknown sender.
type unread struct{ *strip.ClaudeCodeProvider }

func (u unread) Decoder(rel string) archive.Decoder {
	return unreadFile{u.ClaudeCodeProvider.Decoder(rel)}
}

type unreadFile struct{ inner archive.Decoder }

func (f unreadFile) Turns(rec jsonl.Record) ([]schema.Turn, bool) {
	turns, ok := f.inner.Turns(rec)
	if source, _ := rec.PromptSource(); source == "sdk" {
		for i := range turns {
			turns[i].Author = schema.AuthorUnknown
		}
	}
	return turns, ok
}

func TestARereadRefilesArchivedNoticesAndAgentMessagesAndLosesNothing(t *testing.T) {
	const kept, gone = "7d000000-0000-4000-8000-00000000000a", "7d000000-0000-4000-8000-00000000000b"
	const notice = "RuCode coordinator wake: 2 items since 10:00Z (urgent)"
	const agent = `[RuCode: the agent in RuCode thread "0af1" sent this message, not the user.]`
	root, home := t.TempDir(), t.TempDir()
	t.Setenv("RECALL_HOME", home)
	t.Setenv("CLAUDE_PROJECTS_DIR", root)
	t.Setenv("RECALL_AGENT", "claude-code")
	write := func(session string, first int, texts ...string) string {
		var lines []string
		for i, text := range texts {
			content, err := json.Marshal(text)
			if err != nil {
				t.Fatal(err)
			}
			lines = append(lines, fmt.Sprintf(`{"type":"user","uuid":"7d000000-0000-4000-8000-%012d","sessionId":%q,`+
				`"timestamp":"2026-12-20T10:00:%02d.000Z","cwd":"/w/app","entrypoint":"t3-code","promptSource":"sdk",`+
				`"message":{"role":"user","content":%s}}`, first+i, session, first+i, content))
		}
		path := filepath.Join(root, "-w-app", session+".jsonl")
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		return path
	}
	write(kept, 1, notice, agent, "ship it")
	removed := write(gone, 4, notice)

	store, err := archive.Open(archive.Options{
		Provider: unread{strip.ClaudeCode()}, Resolve: func(string) string { return "" },
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Update(); err != nil {
		t.Fatal(err)
	}
	forgetDecoders(t, home)
	if err := os.Remove(removed); err != nil {
		t.Fatal(err)
	}

	said := func(session string) []string {
		t.Helper()
		out, err := callShow(t, session, "--full", "--json")
		if err != nil {
			t.Fatal(err)
		}
		var shown struct {
			Windows []struct {
				Turns []struct{ Author, Text string }
			}
		}
		if err := json.Unmarshal([]byte(out), &shown); err != nil {
			t.Fatal(err)
		}
		var turns []string
		for _, w := range shown.Windows {
			for _, turn := range w.Turns {
				turns = append(turns, turn.Author+": "+turn.Text)
			}
		}
		return turns
	}
	if got, want := said(kept), []string{"system: " + notice, "agent: " + agent, "unknown: ship it"}; !slices.Equal(got, want) {
		t.Errorf("reread:\n got %q\nwant %q", got, want)
	}
	// With its transcript gone there is nothing to reread it from.
	if got, want := said(gone), []string{"unknown: " + notice}; !slices.Equal(got, want) {
		t.Errorf("the session whose transcript is gone:\n got %q\nwant %q", got, want)
	}
}
