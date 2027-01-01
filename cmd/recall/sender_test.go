package main

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/mayberuk/recall/internal/archive"
	"github.com/mayberuk/recall/internal/rucode"
	"github.com/mayberuk/recall/internal/strip"
)

const (
	typedSession = "c3000000-0000-4000-8000-00000000000a"
	awaySession  = "c3000000-0000-4000-8000-00000000000b"
)

// deliveredByRuCode writes a transcript of messages RuCode delivered, a minute
// apart from 2026-12-20T10:00Z.
func deliveredByRuCode(t *testing.T, root, session string, texts ...string) {
	t.Helper()
	var b strings.Builder
	for i, text := range texts {
		line, err := json.Marshal(map[string]any{
			"type": "user", "uuid": fmt.Sprintf("%s-0000-4000-8000-%012d", session[:8], i), "sessionId": session,
			"timestamp": fmt.Sprintf("2026-12-20T10:%02d:01.000Z", i), "cwd": "/scratch/project",
			"entrypoint": "t3-code", "promptSource": "sdk",
			"message": map[string]any{"role": "user", "content": text},
		})
		if err != nil {
			t.Fatal(err)
		}
		b.Write(line)
		b.WriteByte('\n')
	}
	dir := filepath.Join(root, "-scratch-project")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, session+".jsonl"), []byte(b.String()), 0o600); err != nil {
		t.Fatal(err)
	}
}

type stored struct {
	text, createdBy, source string
}

// ruCodeDatabase stands one up where this test's T3CODE_HOME says, holding one
// thread whose session is typedSession. Message i was sent at 10:0i.
func ruCodeDatabase(t *testing.T, messages ...stored) {
	t.Helper()
	sqlite, err := exec.LookPath("sqlite3")
	if err != nil {
		t.Skip("sqlite3 is not installed")
	}
	sql := `CREATE TABLE orchestration_v2_projection_provider_threads (thread_id TEXT, payload_json TEXT);
CREATE TABLE orchestration_v2_projection_messages (message_id TEXT PRIMARY KEY, thread_id TEXT, role TEXT, created_at TEXT, payload_json TEXT);
CREATE TABLE orchestration_command_receipts (command_id TEXT PRIMARY KEY, aggregate_id TEXT, command_type TEXT, accepted_at TEXT);
INSERT INTO orchestration_v2_projection_provider_threads VALUES ('t1', '{"nativeThreadRef":{"nativeId":"` + typedSession + `"}}');
`
	for i, m := range messages {
		payload, err := json.Marshal(map[string]string{"text": m.text, "createdBy": m.createdBy, "creationSource": m.source})
		if err != nil {
			t.Fatal(err)
		}
		sql += fmt.Sprintf("INSERT INTO orchestration_v2_projection_messages VALUES ('00000000-0000-4000-8000-%012d', 't1', 'user', '2026-12-20T10:%02d:00.000Z', '%s');\n",
			i, i, strings.ReplaceAll(string(payload), "'", "''"))
	}
	path := rucodeHome(t)
	cmd := exec.Command(sqlite, "-batch", path)
	cmd.Stdin = strings.NewReader(sql)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("sqlite3: %v\n%s", err, out)
	}
}

// rucodeHome gives the test a RuCode home of its own and returns where its
// database goes.
func rucodeHome(t *testing.T) string {
	t.Helper()
	t.Setenv("T3CODE_HOME", t.TempDir())
	path := rucode.DefaultPath()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	return path
}

const (
	byPerson = "paint the shed green"
	byServer = "restart the painter"
)

func typedAndServer(t *testing.T) {
	t.Helper()
	root := transcripts(t)
	deliveredByRuCode(t, root, typedSession, byPerson, byServer)
}

var bothMessages = []stored{{byPerson, "user", "web"}, {byServer, "user", "server"}}

// minePassages is the passages turns printed, as "author: text", and its footer's notes.
func minePassages(t *testing.T, args ...string) (passages []string, notes string) {
	t.Helper()
	out, err := callTurns(t, append(args, "--all", "--json")...)
	if err != nil {
		t.Fatal(err)
	}
	var shown struct {
		Passages []struct{ Author, Text string }
		Coverage struct{ Notes []string }
	}
	if err := json.Unmarshal([]byte(out), &shown); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	for _, p := range shown.Passages {
		passages = append(passages, p.Author+": "+p.Text)
	}
	slices.Sort(passages)
	return passages, strings.Join(shown.Coverage.Notes, "\n")
}

func TestMineFindsWhatThePersonTypedInRuCodeAndNothingElse(t *testing.T) {
	typedAndServer(t)
	ruCodeDatabase(t, bothMessages...)

	got, notes := minePassages(t, "--session", typedSession, "--mine")
	if want := []string{"human: " + byPerson}; !slices.Equal(got, want) {
		t.Errorf("--mine: got %q, want %q", got, want)
	}
	if !strings.Contains(notes, "left out 1 message of unknown sender") || strings.Contains(notes, "database") {
		t.Errorf("notes: %q", notes)
	}
	got, _ = minePassages(t, "--session", typedSession, "--author", "unknown")
	if want := []string{"unknown: " + byServer}; !slices.Equal(got, want) {
		t.Errorf("--author unknown: got %q, want %q", got, want)
	}
	shown, err := callShow(t, typedSession, "--full")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(shown, "unknown sender") || strings.Count(shown, "unknown sender") != 1 {
		t.Errorf("show should name one message as of unknown sender:\n%s", shown)
	}
}

func TestMineSaysWhenASessionIsNotInThisDatabase(t *testing.T) {
	root := transcripts(t)
	deliveredByRuCode(t, root, typedSession, byPerson)
	deliveredByRuCode(t, root, awaySession, "written on another machine")
	ruCodeDatabase(t, stored{byPerson, "user", "web"})

	got, notes := minePassages(t, "--since", "2026-12-01", "--mine")
	if want := []string{"human: " + byPerson}; !slices.Equal(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
	if !strings.Contains(notes, "1 of those are in sessions RuCode's database here does not list") {
		t.Errorf("notes: %q", notes)
	}
}

func TestWithoutADatabaseRecallAnswersAsBeforeAndSaysSoUnderMine(t *testing.T) {
	typedAndServer(t)
	rucodeHome(t)

	got, notes := minePassages(t, "--session", typedSession)
	if want := []string{"unknown: " + byPerson, "unknown: " + byServer}; !slices.Equal(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
	if strings.Contains(notes, "database") {
		t.Errorf("a search that left nothing out named the database: %q", notes)
	}
	out, err := callTurns(t, "--session", typedSession, "--all", "--mine")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"left out 2 messages of unknown sender", "there is no RuCode database here"} {
		if !strings.Contains(out, want) {
			t.Errorf("no %q in:\n%s", want, out)
		}
	}
}

func TestADatabaseRecallCannotReadIsNamedInEveryFooter(t *testing.T) {
	typedAndServer(t)
	if err := os.WriteFile(rucodeHome(t), []byte(strings.Repeat("not a database ", 100)), 0o600); err != nil {
		t.Fatal(err)
	}
	const want = "RuCode's database could not be read ("
	for name, run := range map[string]func() (string, error){
		"find": func() (string, error) {
			out, _, err := callFind(t, "shed", "--all")
			return out, err
		},
		"turns": func() (string, error) { return callTurns(t, "shed", "--all") },
		"when":  func() (string, error) { return callWhen(t, "shed", "--all") },
		"show":  func() (string, error) { return callShow(t, typedSession) },
	} {
		out, err := run()
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if !strings.Contains(out, want) || !strings.Contains(out, "shed") {
			t.Errorf("%s: want the answer and the reason:\n%s", name, out)
		}
	}
}

// An archive made before the trailing line was read holds such a message as of
// unknown sender, and its transcript may be gone.
func TestATrailingSenderLineIsReadFromAnArchiveAlreadyMade(t *testing.T) {
	const line = `/dp go [RuCode: the whole message above was sent by the agent in RuCode thread "0af1", not the user.]`
	root := transcripts(t)
	deliveredByRuCode(t, root, typedSession, line)
	rucodeHome(t)

	store, err := archive.Open(archive.Options{
		Provider: unread{strip.ClaudeCode()}, Resolve: func(string) string { return "" },
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Update(); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Join(root, "-scratch-project")); err != nil {
		t.Fatal(err)
	}
	got, _ := minePassages(t, "--session", typedSession, "--no-update")
	if want := []string{"agent: " + line}; !slices.Equal(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
}

// Claude Code records a command it was sent without saying it was delivered, so
// one an agent sent reads as typed until RuCode's record says otherwise.
func TestMineKeepsATypedCommandAndDropsAnAgents(t *testing.T) {
	root := transcripts(t)
	var b strings.Builder
	for i, args := range []string{"review the parser", "plan the rollout"} {
		name, rest, _ := strings.Cut(args, " ")
		line, err := json.Marshal(map[string]any{
			"type": "user", "uuid": fmt.Sprintf("c3000000-0000-4000-8000-%012d", i), "sessionId": typedSession,
			"timestamp": fmt.Sprintf("2026-12-20T10:%02d:01.000Z", i), "cwd": "/scratch/project", "entrypoint": "t3-code",
			"message": map[string]any{"role": "user", "content": "<command-message>" + name + "</command-message>\n" +
				"<command-name>/" + name + "</command-name>\n<command-args>" + rest + "</command-args>"},
		})
		if err != nil {
			t.Fatal(err)
		}
		b.Write(line)
		b.WriteByte('\n')
	}
	dir := filepath.Join(root, "-scratch-project")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, typedSession+".jsonl"), []byte(b.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	ruCodeDatabase(t, stored{"/review the parser", "agent", "mcp"}, stored{"/plan the rollout", "user", "web"})

	mine, _ := minePassages(t, "--session", typedSession, "--mine")
	if want := []string{"human: /plan the rollout"}; !slices.Equal(mine, want) {
		t.Errorf("--mine returned %q, want %q", mine, want)
	}
	agents, _ := minePassages(t, "--session", typedSession, "--author", "agent")
	if want := []string{"agent: /review the parser"}; !slices.Equal(agents, want) {
		t.Errorf("--author agent returned %q, want %q", agents, want)
	}
}
