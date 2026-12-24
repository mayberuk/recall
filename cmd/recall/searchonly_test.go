package main

import (
	"slices"
	"strings"
	"testing"

	"github.com/mayberuk/recall/internal/render"
)

const (
	runnerSession   = "c3333333-3333-4333-8333-333333333333"
	searcherSession = "d4444444-4444-4444-8444-444444444444"
)

// searchedStore holds one long command that ran a thing and two short ones that
// only looked for it, so that without the rule the short ones rank first.
func searchedStore(t *testing.T) (ran string) {
	t.Helper()
	root := transcripts(t)
	ran = "shipit deploy-widgets --note " + strings.Repeat("region-east ", 60)
	writeSession(t, root, runnerSession,
		written{"2026-08-01T09:00:00.000Z", "call", ran},
	)
	writeSession(t, root, searcherSession,
		written{"2026-08-02T09:00:00.000Z", "call", `rg "shipit deploy-widgets" notes/`},
		written{"2026-08-02T09:01:00.000Z", "call", `git log -S "shipit deploy-widgets" --oneline`},
	)
	return strings.TrimSpace(ran)
}

func TestTheTurnThatRanACommandRanksAboveTurnsThatSearchedForIt(t *testing.T) {
	ran := searchedStore(t)

	view := listed(t, `"shipit deploy-widgets"`, "--tools", "--chars", "0")

	if view.Matched != 3 || len(view.Passages) != 3 {
		t.Fatalf("matched %d and showed %d turns, want all 3", view.Matched, len(view.Passages))
	}
	if got := strings.TrimSpace(view.Passages[0].Text); got != "Bash "+ran {
		t.Errorf("first passage is %q, want the turn that ran the command", got)
	}
}

func TestTheSessionThatRanACommandOutranksTheOneThatSearchedForIt(t *testing.T) {
	searchedStore(t)

	out, _, err := callFind(t, `"shipit deploy-widgets"`, "--tools", "--ids")
	if err != nil {
		t.Fatalf("find: %v", err)
	}
	want := []string{runnerSession, searcherSession}
	if got := strings.Fields(out); !slices.Equal(got, want) {
		t.Errorf("sessions ranked %q, want %q", got, want)
	}
}

func TestMCPTurnsRanksTheCommandThatRanFirst(t *testing.T) {
	searchedStore(t)

	var view render.Turns
	args := map[string]any{"query": `"shipit deploy-widgets"`, "tools": true}
	if failed := toolAnswer(t, recallOverMCP(t), "recall_turns", args, &view); failed != "" {
		t.Fatalf("recall_turns: %s", failed)
	}
	if len(view.Passages) != 3 || view.Passages[0].Session != runnerSession {
		t.Errorf("passages = %+v, want three with the turn that ran the command first", view.Passages)
	}
}
