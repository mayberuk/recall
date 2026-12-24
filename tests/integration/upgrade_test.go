package integration

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// lastRelease wrote archives with no decoder version.
const lastRelease = "v1.5.0"

func buildRelease(t *testing.T) string {
	t.Helper()
	root := repoRoot(t)
	if exec.Command("git", "-C", root, "rev-parse", "--verify", "--quiet", lastRelease+"^{commit}").Run() != nil {
		// A skip reads as a pass, so CI has to fetch the tag.
		if os.Getenv("CI") != "" {
			t.Fatalf("%s is not in this checkout", lastRelease)
		}
		t.Skipf("%s is not in this checkout", lastRelease)
	}
	dir := t.TempDir()
	tree, binary := filepath.Join(dir, "tree"), filepath.Join(dir, "recall")
	for _, step := range [][]string{
		{root, "git", "worktree", "add", "--detach", "--quiet", tree, lastRelease},
		{tree, "go", "build", "-o", binary, "./cmd/recall"},
		{root, "git", "worktree", "remove", "--force", tree},
	} {
		cmd := exec.Command(step[1], step[2:]...)
		cmd.Dir = step[0]
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%s: %v\n%s", strings.Join(step[1:], " "), err, out)
		}
	}
	return binary
}

// Archives outlive binaries, and a long-running server can still be the old one
// after the upgrade: both have to use one archive without losing a turn.
func TestAnArchiveMovesBetweenTheLastReleaseAndThisOne(t *testing.T) {
	old, head := buildRelease(t), buildRecall(t)
	home := t.TempDir()
	env := append(os.Environ(), "HOME="+home, "RECALL_HOME=", "XDG_DATA_HOME=", "CLAUDE_PROJECTS_DIR=",
		"CODEX_HOME=", "RECALL_AGENT=", "CLAUDE_CODE_SESSION_ID=", "CODEX_THREAD_ID=", "CODEX_SESSION_ID=", "NO_COLOR=1")

	const kept, gone = "7b000000-0000-4000-8000-00000000000a", "7b000000-0000-4000-8000-00000000000b"
	record := func(session string, n int, fields, text string) string {
		return fmt.Sprintf(`{"type":"user","uuid":"7b000000-0000-4000-8000-%012d","sessionId":%q,"timestamp":"2026-08-09T10:00:%02d.000Z",`+
			`"cwd":"/w/app",%s,"message":{"role":"user","content":%q}}`, n, session, n, fields, text)
	}
	const panel = `"entrypoint":"t3-code","promptSource":"sdk"`
	const typed = `"entrypoint":"cli","promptSource":"typed"`
	queued := fmt.Sprintf(`{"type":"attachment","uuid":"7b000000-0000-4000-8000-000000000002","sessionId":%q,"timestamp":"2026-08-09T10:00:02.000Z",`+
		`"cwd":"/w/app","entrypoint":"t3-code","attachment":{"type":"queued_command","commandMode":"prompt","prompt":"said midway"}}`, kept)

	transcript := func(session string) string {
		return filepath.Join(home, ".claude", "projects", "-w-app", session+".jsonl")
	}
	add := func(session string, lines ...string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(transcript(session)), 0o755); err != nil {
			t.Fatal(err)
		}
		f, err := os.OpenFile(transcript(session), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.WriteString(strings.Join(lines, "\n") + "\n"); err != nil {
			t.Fatal(err)
		}
		if err := f.Close(); err != nil {
			t.Fatal(err)
		}
	}
	run := func(binary string, args ...string) []byte {
		t.Helper()
		cmd := exec.Command(binary, args...)
		cmd.Env, cmd.Dir = env, home
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("%s %s: %v\n%s", filepath.Base(binary), strings.Join(args, " "), err, out)
		}
		return out
	}
	// said is every turn of a session as the binary reads it back.
	said := func(binary, session string) []string {
		t.Helper()
		var shown struct {
			Windows []struct {
				Turns []struct{ Author, Text string }
			}
		}
		if err := json.Unmarshal(run(binary, "show", session, "--full", "--json"), &shown); err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, w := range shown.Windows {
			for _, turn := range w.Turns {
				out = append(out, turn.Author+": "+turn.Text)
			}
		}
		return out
	}
	want := func(when, binary, session string, turns ...string) {
		t.Helper()
		if got := said(binary, session); !slices.Equal(got, turns) {
			t.Errorf("%s, session %s:\n got %q\nwant %q", when, session[len(session)-1:], got, turns)
		}
	}

	const notice = "RuCode coordinator wake: 2 items since 10:00Z (urgent)"
	const agent = `[RuCode: the agent in RuCode thread "0af1" sent this message, not the user.]`
	add(kept, record(kept, 1, panel, "from the panel"), queued, record(kept, 3, typed, "from the keyboard"),
		record(kept, 6, panel, notice), record(kept, 7, panel, agent))
	add(gone, record(gone, 4, panel, "soon deleted"))
	want("as the release archived it", old, kept,
		"system: from the panel", "human: from the keyboard", "system: "+notice, "system: "+agent)
	if err := os.Remove(transcript(gone)); err != nil {
		t.Fatal(err)
	}

	upgraded := []string{"unknown: from the panel", "unknown: said midway", "human: from the keyboard",
		"system: " + notice, "agent: " + agent}
	want("after the upgrade", head, kept, upgraded...)
	want("after the upgrade", head, gone, "system: soon deleted")
	want("read by the release", old, kept, upgraded...)

	add(kept, record(kept, 8, typed, "added later"))
	want("updated by the release", old, kept, append(slices.Clone(upgraded), "human: added later")...)
	want("updated by the release", old, gone, "system: soon deleted")

	want("back on this build", head, kept, append(slices.Clone(upgraded), "human: added later")...)
	want("back on this build", head, gone, "system: soon deleted")
	run(old, "doctor")
	run(head, "doctor")
}
