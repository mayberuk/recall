package render

import (
	"encoding/json"
	"strings"
	"testing"
)

func sampleRecap() Recap {
	return Recap{
		Verb:    "recap",
		Session: "5fd86b00-0000-4000-8000-000000000000",
		Facts: RecapFacts{
			Agent: "Codex", Repo: "github.com/acme/api", Checkout: "/work/api", Branch: "fix-retry",
			Started: "2026-08-01T10:00:00.000Z", LastActivity: "2026-08-01T10:02:30.000Z",
			Turns: 5, HumanTurns: 3, AssistantTurns: 2, GitStatus: "## fix-retry\n M a.go\n",
		},
		Narrative: "About: retries.",
		Read:      RecapRead{TurnsSelected: 5, TurnsTotal: 5},
		Model:     RecapModel{Command: "claude -p"},
	}
}

func TestRecapTextPutsTheFactsBeforeTheNarrative(t *testing.T) {
	out := string(sampleRecap().Text())
	for _, want := range []string{
		"agent         Codex", "checkout      /work/api", "branch        fix-retry (as the session recorded it)",
		"started       2026-08-01 10:00 UTC", "last activity 2026-08-01 10:02 UTC",
		"turns         5 (3 you, 2 assistant)", "     M a.go", "About: retries.",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("text lacks %q:\n%s", want, out)
		}
	}
	if strings.Index(out, "git status") > strings.Index(out, "About: retries.") {
		t.Errorf("the narrative came before the facts:\n%s", out)
	}
}

func TestRecapTextWithoutANarrativeStatesWhy(t *testing.T) {
	r := sampleRecap()
	r.Narrative, r.NarrativeError = "", "claude is not on PATH"
	r.Facts.GitStatus, r.Facts.GitNote = "", "/work/api no longer exists"
	out := string(r.Text())
	for _, want := range []string{"narrative: unavailable — claude is not on PATH", "not read: /work/api no longer exists"} {
		if !strings.Contains(out, want) {
			t.Errorf("text lacks %q:\n%s", want, out)
		}
	}
}

func TestRecapJSONLIsARecapLineThenACoverageLine(t *testing.T) {
	b, err := sampleRecap().JSONL()
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(b)), "\n")
	if len(lines) != 2 {
		t.Fatalf("got %d lines, want 2:\n%s", len(lines), b)
	}
	var first, second map[string]any
	if err := json.Unmarshal([]byte(lines[0]), &first); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(lines[1]), &second); err != nil {
		t.Fatal(err)
	}
	if first["type"] != "recap" || second["type"] != "coverage" {
		t.Errorf("types = %v, %v", first["type"], second["type"])
	}
	if _, has := first["coverage"]; has {
		t.Errorf("the recap line repeats the coverage record")
	}
}

func TestRecapTextCapsALongGitStatusAndSaysSo(t *testing.T) {
	status := func(n int) string {
		var b strings.Builder
		for i := 0; i < n; i++ {
			b.WriteString(" M file" + string(rune('a'+i)) + ".go\n")
		}
		return b.String()
	}
	r := sampleRecap()
	r.Facts.GitStatus = status(RecapGitLines + 5)
	out := string(r.Text())
	if !strings.Contains(out, "… and 5 more lines") {
		t.Errorf("no count of the lines left out:\n%s", out)
	}
	if strings.Contains(out, "file"+string(rune('a'+RecapGitLines))+".go") {
		t.Errorf("a line past the cap was printed:\n%s", out)
	}
	r.Facts.GitStatus = status(RecapGitLines)
	if strings.Contains(string(r.Text()), "more lines") {
		t.Errorf("a status at exactly the cap was reported as cut")
	}
	b, err := r.JSONL()
	if err != nil || !strings.Contains(string(b), "filea.go") {
		t.Errorf("the machine form must carry the whole status: %v", err)
	}
}
