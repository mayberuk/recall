package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mayberuk/recall/internal/mcp"
)

// lockOut makes path unreadable or unwritable for the rest of the test.
func lockOut(t *testing.T, path string, mode os.FileMode) {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Skip("running as root, which ignores the file mode")
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(path, 0o755) })
}

func codexDay() string { return filepath.Join(os.Getenv("CODEX_HOME"), "sessions", "2026", "12", "20") }

func codexArchive() string { return filepath.Join(os.Getenv("RECALL_HOME"), "agents", "codex") }

func ruin(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Stat(path); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("{ruined"), 0o644); err != nil {
		t.Fatal(err)
	}
}

// build archives both agents in a process of its own: an earlier test's
// --provider would otherwise narrow it.
func build(t *testing.T) {
	t.Helper()
	if got := freshRecall(t, "find", "zebrafish", "--all"); got.code != 0 {
		t.Fatalf("exit %d\n%s", got.code, got.stderr)
	}
}

// Each way the Codex corpus can fail to read, with Claude Code's sound.
var codexFailures = map[string]struct {
	args  []string
	code  string
	spoil func(t *testing.T)
}{
	"an unreadable session folder": {nil, "corpus_unreadable", func(t *testing.T) {
		lockOut(t, codexDay(), 0)
	}},
	"a damaged archive file, read as it is": {[]string{"--no-update"}, "bad_archive", func(t *testing.T) {
		build(t)
		ruin(t, filepath.Join(codexArchive(), "conversation.turns"))
	}},
	"damaged archive metadata, read as it is": {[]string{"--no-update"}, "bad_archive", func(t *testing.T) {
		build(t)
		ruin(t, filepath.Join(codexArchive(), "meta.json"))
	}},
}

func TestAnAgentThatCannotBeReadIsNamedAndTheOthersAreSearched(t *testing.T) {
	for name, tc := range codexFailures {
		t.Run(name, func(t *testing.T) {
			twoAgents(t)
			tc.spoil(t)
			argv := append([]string{"find", "zebrafish", "--all"}, tc.args...)

			got := freshRecall(t, argv...)
			if got.code != 0 || !strings.Contains(got.stdout, claudeSess[:8]) {
				t.Errorf("exit %d, and the sound agent's session is not in:\n%s%s", got.code, got.stdout, got.stderr)
			}
			for stream, text := range map[string]string{"stdout": got.stdout, "stderr": got.stderr} {
				if !strings.Contains(text, "codex sessions were NOT searched") {
					t.Errorf("%s does not name the agent left out:\n%s", stream, text)
				}
			}
			if strings.Contains(got.stdout+got.stderr, "no archive") {
				t.Errorf("claims there is no archive:\n%s%s", got.stdout, got.stderr)
			}

			var f found
			asJSON := freshRecall(t, append(argv, "--json")...)
			if err := json.Unmarshal([]byte(asJSON.stdout), &f); err != nil {
				t.Fatalf("%v\n%s%s", err, asJSON.stdout, asJSON.stderr)
			}
			if !strings.Contains(strings.Join(f.Coverage.Notes, "\n"), "codex sessions were NOT searched") {
				t.Errorf("--json notes %q do not name the agent left out", f.Coverage.Notes)
			}

			// Named, it is the whole run, and its failure ends it.
			named := freshRecall(t, append(argv, "--provider", "codex")...)
			if named.code != 3 || !strings.Contains(named.stderr, "ERROR_CODE="+tc.code) {
				t.Errorf("--provider codex: exit %d, want 3 and %s:\n%s", named.code, tc.code, named.stderr)
			}

			// "rollout" is in the Codex session alone.
			none := freshRecall(t, append([]string{"find", "rollout", "--all"}, tc.args...)...)
			if none.code != 3 || !strings.Contains(none.stderr, "ERROR_CODE="+tc.code) {
				t.Errorf("nothing found: exit %d, want 3 and %s:\n%s", none.code, tc.code, none.stderr)
			}
			show := freshRecall(t, append([]string{"show", codexSess[:8]}, tc.args...)...)
			if show.code != 3 || !strings.Contains(show.stderr, "ERROR_CODE="+tc.code) {
				t.Errorf("show of the unread session: exit %d, want 3 and %s:\n%s", show.code, tc.code, show.stderr)
			}
		})
	}
}

func TestNothingFoundIsStillExitOneWhenEveryAgentWasRead(t *testing.T) {
	twoAgents(t)
	got := freshRecall(t, "find", "nothingsaysthis", "--all")
	if got.code != 1 || strings.Contains(got.stderr, "NOT") {
		t.Errorf("exit %d, want 1 and no agent named:\n%s", got.code, got.stderr)
	}
}

const mcpChildEnv = "RECALL_TEST_FAILED_AGENT_CHILD"

func TestTheMCPServerNamesAnAgentItCouldNotRead(t *testing.T) {
	// The server's choice of agent gives way to any --provider an earlier test
	// set in this process.
	if os.Getenv(mcpChildEnv) == "" {
		child := exec.Command(os.Args[0], "-test.run=^"+t.Name()+"$", "-test.count=1")
		child.Env = append(os.Environ(), mcpChildEnv+"=1")
		if out, err := child.CombinedOutput(); err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
		return
	}
	twoAgents(t)
	lockOut(t, codexDay(), 0)
	s := newVerbSearcher(&bytes.Buffer{})
	ask := func(query, provider string) ([]string, int, error) {
		a := mcp.FindArgs{SearchArgs: mcp.SearchArgs{Query: query, All: true, Provider: provider}}
		view, err := s.Find(context.Background(), a)
		return view.Coverage.Notes, len(view.Sessions), err
	}

	notes, sessions, err := ask("zebrafish", "")
	if err != nil || sessions != 1 || !strings.Contains(strings.Join(notes, "\n"), "codex sessions were NOT searched") {
		t.Errorf("got %d sessions, notes %q, error %v", sessions, notes, err)
	}
	if _, _, err := ask("rollout", ""); err == nil || !strings.Contains(err.Error(), "cannot walk") {
		t.Errorf("nothing found with an agent unread answered %v, want the failure", err)
	}
	if _, _, err := ask("zebrafish", "codex"); err == nil {
		t.Error("asked for the unreadable agent alone and got no error")
	}
}

func TestAFailedWriteSaysTheArchiveCanStillBeSearched(t *testing.T) {
	twoAgents(t)
	build(t)
	more := filepath.Join(codexDay(), "rollout-2026-12-20T12-00-00-0198f0e4-1c2b-7a3d-9f10-000000000003.jsonl")
	line := `{"type":"session_meta","timestamp":"2026-12-20T12:00:00.000Z","payload":{"id":"0198f0e4-1c2b-7a3d-9f10-000000000003","cwd":"/w/app"}}` + "\n"
	if err := os.WriteFile(more, []byte(line), 0o644); err != nil {
		t.Fatal(err)
	}
	lockOut(t, codexArchive(), 0o555)

	got := freshRecall(t, "find", "zebrafish", "--all")
	if got.code != 5 || !strings.Contains(got.stderr, "--no-update still searches") {
		t.Errorf("exit %d, want 5 and the way to search anyway:\n%s", got.code, got.stderr)
	}
	if held := freshRecall(t, "find", "zebrafish", "--all", "--no-update"); held.code != 0 {
		t.Errorf("--no-update, which the error offers: exit %d\n%s", held.code, held.stderr)
	}
}

// The same damage sets the agent aside under --no-update, which cannot write.
func TestADamagedArchiveThatCanBeRepairedIsRepairedNotSkipped(t *testing.T) {
	for _, file := range []string{"conversation.turns", "meta.json"} {
		t.Run(file, func(t *testing.T) {
			twoAgents(t)
			build(t)
			ruin(t, filepath.Join(codexArchive(), file))

			// "rollout" is in the Codex session alone.
			for _, args := range [][]string{{"find", "rollout", "--all"}, {"find", "rollout", "--all", "--no-update"}} {
				got := freshRecall(t, args...)
				if got.code != 0 || !strings.Contains(got.stdout, codexSess[:8]) {
					t.Errorf("%v: exit %d, want the Codex session:\n%s%s", args, got.code, got.stdout, got.stderr)
				}
				if said := got.stdout + got.stderr; strings.Contains(said, "codex sessions were NOT") {
					t.Errorf("%v reports Codex as not searched:\n%s", args, said)
				}
			}
		})
	}
}
