package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/mayberuk/recall/internal/render"
	"github.com/mayberuk/recall/internal/schema"
)

const (
	claudeSess = "c1a00000-0000-4000-8000-000000000001"
	codexSess  = "0198f0e4-1c2b-7a3d-9f10-000000000002"
)

// twoAgents is one Claude Code session, holding a typed message and one RuCode
// delivered, and one Codex rollout. All three carry "zebrafish".
func twoAgents(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	write := func(path string, lines ...string) {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	claude := func(n int, fields, text string) string {
		return fmt.Sprintf(`{"type":"user","uuid":"c1a00000-0000-4000-8000-0000000001%02d","sessionId":%q,`+
			`"timestamp":"2026-12-20T10:00:%02d.000Z","cwd":"/w/app",%s,"message":{"role":"user","content":%q}}`,
			n, claudeSess, n, fields, text)
	}
	write(filepath.Join(dir, "projects", "-w-app", claudeSess+".jsonl"),
		claude(1, `"entrypoint":"cli","promptSource":"typed"`, "zebrafish from the keyboard"),
		claude(2, `"entrypoint":"t3-code","promptSource":"sdk"`, "zebrafish from the panel"))
	write(filepath.Join(dir, "codex", "sessions", "2026", "12", "20", "rollout-2026-12-20T10-00-00-"+codexSess+".jsonl"),
		`{"type":"session_meta","timestamp":"2026-12-20T11:00:00.000Z","payload":{"id":"`+codexSess+`","cwd":"/w/app"}}`,
		`{"type":"response_item","timestamp":"2026-12-20T11:00:01.000Z","payload":{"type":"message","role":"user",`+
			`"content":[{"type":"input_text","text":"zebrafish from the rollout"}]}}`)

	t.Setenv("RECALL_HOME", filepath.Join(dir, "archive"))
	t.Setenv("CLAUDE_PROJECTS_DIR", filepath.Join(dir, "projects"))
	t.Setenv("CODEX_HOME", filepath.Join(dir, "codex"))
	t.Setenv("RECALL_AGENT", "")
}

type found struct {
	Sessions []render.Session `json:"sessions"`
	Coverage render.Coverage  `json:"coverage"`
}

func findJSON(t *testing.T, args ...string) found {
	t.Helper()
	out, errOut, err := callFind(t, append(args, "--all", "--json")...)
	if err != nil {
		t.Fatalf("find %v: %v\n%s", args, err, errOut)
	}
	var f found
	if err := json.Unmarshal([]byte(out), &f); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	return f
}

// answered is each session with the agent its result names, sorted.
func answered(f found) []string {
	var out []string
	for _, s := range f.Sessions {
		out = append(out, s.ID+" "+s.Provider)
	}
	slices.Sort(out)
	return out
}

func narrowing(f found) string {
	for _, n := range f.Coverage.Notes {
		if strings.HasPrefix(n, "narrowed to ") {
			return n
		}
	}
	return ""
}

func TestByDefaultEveryAgentIsSearchedAndEveryResultNamesIts(t *testing.T) {
	twoAgents(t)

	f := findJSON(t, "zebrafish")
	want := []string{codexSess + " codex", claudeSess + " claude-code"}
	slices.Sort(want)
	if got := answered(f); !slices.Equal(got, want) {
		t.Errorf("sessions = %q, want %q", got, want)
	}
	if n := narrowing(f); n != "" {
		t.Errorf("nothing was narrowed, yet the footer says %q", n)
	}

	lines, _, err := callFind(t, "zebrafish", "--all", "--format", "jsonl")
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Split(strings.TrimSpace(lines), "\n") {
		var m struct{ Type, Session, Provider string }
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			t.Fatal(err)
		}
		wanted := map[string]string{claudeSess: "claude-code", codexSess: "codex"}[m.Session]
		if m.Type == "match" && m.Provider != wanted {
			t.Errorf("match line for %s names %q, want %q", m.Session, m.Provider, wanted)
		}
	}

	text, _, err := callFind(t, "zebrafish", "--all")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{claudeSess + "  claude-code  ", codexSess + "  codex  "} {
		if !strings.Contains(text, want) {
			t.Errorf("no result header starts %q:\n%s", want, text)
		}
	}

	for verb, run := range map[string]func(*bytes.Buffer) error{
		"turns": func(b *bytes.Buffer) error { return turns([]string{"rollout", "--all"}, b) },
		"show":  func(b *bytes.Buffer) error { return show([]string{codexSess[:13]}, b) },
		"when":  func(b *bytes.Buffer) error { return when([]string{"rollout", "--all"}, b) },
	} {
		var b bytes.Buffer
		if err := run(&b); err != nil {
			t.Fatalf("%s: %v", verb, err)
		}
		if !strings.Contains(b.String(), "  codex  ") {
			t.Errorf("%s does not name the agent:\n%s", verb, b.String())
		}
	}
}

func TestANarrowedSearchSaysWhatItLeftOutAndNamesNoAgent(t *testing.T) {
	twoAgents(t)
	t.Setenv("RECALL_AGENT", "codex")

	f := findJSON(t, "zebrafish")

	if got, want := answered(f), []string{codexSess + " "}; !slices.Equal(got, want) {
		t.Errorf("sessions = %q, want the Codex one alone", got)
	}
	if n := narrowing(f); !strings.Contains(n, "narrowed to codex") || !strings.Contains(n, "claude-code sessions were NOT searched") {
		t.Errorf("footer = %q, want it to name what was searched and what was not", n)
	}
}

func TestACodexCallerIsLeftOutOfItsOwnSearch(t *testing.T) {
	for _, env := range []string{"CODEX_THREAD_ID", "CODEX_SESSION_ID"} {
		t.Run(env, func(t *testing.T) {
			twoAgents(t)
			t.Setenv(env, codexSess)

			if got, want := answered(findJSON(t, "zebrafish")), []string{claudeSess + " claude-code"}; !slices.Equal(got, want) {
				t.Errorf("sessions = %q, want the caller's own left out", got)
			}
			if got := answered(findJSON(t, "zebrafish", "--include-self")); len(got) != 2 {
				t.Errorf("--include-self answered %q, want both", got)
			}
			if got, want := answered(findJSON(t, "zebrafish", "--session", codexSess)), []string{codexSess + " codex"}; !slices.Equal(got, want) {
				t.Errorf("--session on the caller's own id answered %q", got)
			}
		})
	}
}

func TestMineIsTypedOnlyAndSaysWhatItLeftOut(t *testing.T) {
	twoAgents(t)
	t.Setenv("RECALL_AGENT", "claude-code")
	const note = "left out 1 message of unknown sender"
	snippets := func(args ...string) (string, []string) {
		var said []string
		f := findJSON(t, append([]string{"zebrafish"}, args...)...)
		for _, s := range f.Sessions {
			for _, h := range s.Shown {
				said = append(said, string(h.Author)+" "+h.Snippet)
			}
		}
		slices.Sort(said)
		return strings.Join(f.Coverage.Notes, "\n"), said
	}

	for _, flags := range [][]string{{"--mine"}, {"--author", "human"}} {
		notes, said := snippets(flags...)
		if len(said) != 1 || !strings.HasPrefix(said[0], "human ") || !strings.Contains(said[0], "keyboard") {
			t.Errorf("%v returned %q, want the typed message alone", flags, said)
		}
		if !strings.Contains(notes, note) {
			t.Errorf("%v footer = %q, want %q", flags, notes, note)
		}
	}

	_, said := snippets("--author", "unknown")
	if len(said) != 1 || !strings.HasPrefix(said[0], "unknown ") || !strings.Contains(said[0], "panel") {
		t.Errorf("--author unknown returned %q, want the delivered message alone", said)
	}
	// Nothing was left out of these: the last one excludes the message by date,
	// whoever sent it.
	for _, args := range [][]string{{"--author", "unknown"}, nil, {"--mine", "--since", "2027-01-01"}} {
		out, _, err := callFind(t, append([]string{"zebrafish", "--all"}, args...)...)
		if err != nil {
			t.Fatalf("%v: %v", args, err)
		}
		if strings.Contains(out, "of unknown sender") {
			t.Errorf("%v claims a message was left out:\n%s", args, out)
		}
	}

	text, _, err := callFind(t, "panel", "--all")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(text, "unknown sender ") {
		t.Errorf("the text form does not say the sender is unknown:\n%s", text)
	}
}

func TestARecapCountsAnUnknownSenderApartFromYou(t *testing.T) {
	turn := func(a schema.Author, text string) schema.Turn {
		return schema.Turn{Session: "s", Author: a, Tier: schema.TierConversation, Text: text, TS: "2026-12-20T10:00:00.000Z"}
	}
	facts, dialogue, notRead, _ := recapFacts([]schema.Turn{
		turn(schema.AuthorUnknown, "please fix the build"),
		turn(schema.AuthorAssistant, "looking"),
		turn(schema.AuthorHuman, "thanks"),
		turn(schema.AuthorSystem, "noise"),
	})
	if facts.HumanTurns != 1 || facts.UnknownTurns != 1 || facts.AssistantTurns != 1 || facts.Turns != 3 || notRead != 1 {
		t.Errorf("facts = %+v, not read %d", facts, notRead)
	}
	picked, skipped := pickTurns(dialogue, 10000)
	prompt := recapPrompt(picked, len(dialogue), skipped)
	if !strings.Contains(prompt, "· user (unknown sender) ·") || !strings.Contains(prompt, "please fix the build") {
		t.Errorf("the model is not sent the delivered request as one:\n%s", prompt)
	}
}

// A session another agent drives has no turn from the user, and is still one to
// recap.
func TestARecapReadsAnotherAgentsMessagesAsTheMainThread(t *testing.T) {
	turn := func(n int, a schema.Author, sub, text string) schema.Turn {
		return schema.Turn{Session: "s", Author: a, Agent: sub, Tier: schema.TierConversation, Text: text,
			CWD: "/w/" + text, TS: fmt.Sprintf("2026-12-20T10:00:%02d.000Z", n)}
	}
	facts, dialogue, notRead, _ := recapFacts([]schema.Turn{
		turn(1, schema.AuthorAgent, "", "implement the brief"),
		turn(2, schema.AuthorAssistant, "", "started"),
		turn(3, schema.AuthorAgent, "", "also the second part"),
		turn(4, schema.AuthorAgent, "a1", "subagent findings"),
	})
	if facts.AgentTurns != 2 || facts.SubagentTurns != 1 || facts.HumanTurns != 0 || facts.UnknownTurns != 0 ||
		facts.Turns != 3 || notRead != 1 {
		t.Errorf("facts = %+v, not read %d; want 2 from other agents and 1 subagent turn", facts, notRead)
	}
	if facts.Checkout != "/w/also the second part" {
		t.Errorf("checkout = %q, want the newest main-thread turn's", facts.Checkout)
	}
	picked, skipped := pickTurns(dialogue, 10000)
	prompt := recapPrompt(picked, len(dialogue), skipped)
	for _, want := range []string{
		"· another agent ·", "implement the brief", "also the second part",
		"The transcript has no turn from the user. The agent's last turn is turn 2.", "newest is turn 3", "say an agent sent it",
	} {
		if !strings.Contains(prompt, want) {
			t.Errorf("the prompt does not say %q:\n%s", want, prompt)
		}
	}
	if strings.Contains(prompt, "subagent findings") || strings.Contains(prompt, "· user") {
		t.Errorf("a subagent's turn was sent, or an agent's message as the user's:\n%s", prompt)
	}
	text := string(render.Recap{Session: "s", Facts: facts}.Text())
	if !strings.Contains(text, "3 (0 you, 2 from other agents, 1 assistant)") {
		t.Errorf("the facts do not count the other agent:\n%s", text)
	}
}

// What another agent sent is found as an agent's, is not the user's, and is not
// a subagent's.
func TestAnotherAgentsMessageIsFoundInItsSession(t *testing.T) {
	twoAgents(t)
	t.Setenv("RECALL_AGENT", "claude-code")
	path := filepath.Join(os.Getenv("CLAUDE_PROJECTS_DIR"), "-w-app", claudeSess+".jsonl")
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	_, err = f.WriteString(`{"type":"user","uuid":"c1a00000-0000-4000-8000-000000000103","sessionId":"` + claudeSess +
		`","timestamp":"2026-12-20T10:00:03.000Z","cwd":"/w/app","entrypoint":"t3-code","promptSource":"sdk",` +
		`"message":{"role":"user","content":"[RuCode: the agent in RuCode thread \"0af1\" sent this message, not the user.]\n\nquokka sighting"}}` + "\n")
	if err := errors.Join(err, f.Close()); err != nil {
		t.Fatal(err)
	}

	got := findJSON(t, "quokka", "--author", "agent")
	if len(got.Sessions) != 1 || len(got.Sessions[0].Shown) != 1 || got.Sessions[0].Shown[0].Author != schema.AuthorAgent {
		t.Fatalf("--author agent found %+v", got.Sessions)
	}
	if n := got.Sessions[0].AgentHits; n != 0 {
		t.Errorf("%d hits counted as a subagent's, want 0", n)
	}
	mine := findJSON(t, "quokka", "--mine")
	// The one of unknown sender is the fixture's own.
	if len(mine.Sessions) != 0 || !strings.Contains(strings.Join(mine.Coverage.Notes, "\n"), "left out 1 message of unknown sender") {
		t.Errorf("--mine returned %+v with notes %q; the agent's message is known not to be the user's", mine.Sessions, mine.Coverage.Notes)
	}
}

func TestAnUpgradedArchiveSaysOnceWhyTheRunIsSlow(t *testing.T) {
	twoAgents(t)
	findJSON(t, "zebrafish")
	forgetDecoders(t, os.Getenv("RECALL_HOME"))

	first := freshRecall(t, "find", "zebrafish", "--all")
	if n := strings.Count(first.stderr, "once more"); first.code != 0 || n != 1 {
		t.Errorf("exit %d, %d notices:\n%s", first.code, n, first.stderr)
	}
	if strings.Contains(first.stderr, "building") {
		t.Errorf("a second line beside the notice:\n%s", first.stderr)
	}
	if second := freshRecall(t, "find", "zebrafish", "--all"); second.stderr != "" {
		t.Errorf("the next run still says something:\n%s", second.stderr)
	}
}

// forgetDecoders leaves every store under home as a release with no decoder
// version wrote it.
func forgetDecoders(t *testing.T, home string) {
	t.Helper()
	rewritten := 0
	err := filepath.WalkDir(home, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.Name() != "meta.json" {
			return err
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		var meta map[string]json.RawMessage
		if err := json.Unmarshal(raw, &meta); err != nil {
			return err
		}
		delete(meta, "decoder")
		now, err := json.Marshal(meta)
		if err != nil {
			return err
		}
		sums := filepath.Join(filepath.Dir(path), "checksums")
		old, err := os.ReadFile(sums)
		if err != nil {
			return err
		}
		next := strings.Replace(string(old), fmt.Sprintf("%x", sha256.Sum256(raw)), fmt.Sprintf("%x", sha256.Sum256(now)), 1)
		rewritten++
		if err := os.WriteFile(sums, []byte(next), 0o644); err != nil {
			return err
		}
		return os.WriteFile(path, now, 0o644)
	})
	if err != nil || rewritten == 0 {
		t.Fatalf("rewrote %d metadata files: %v", rewritten, err)
	}
}

func TestCodexCommandOutputIsSearchedOnlyWhenAskedFor(t *testing.T) {
	twoAgents(t)
	rollout := filepath.Join(os.Getenv("CODEX_HOME"), "sessions", "2026", "12", "20",
		"rollout-2026-12-20T10-00-00-"+codexSess+".jsonl")
	f, err := os.OpenFile(rollout, os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	_, err = f.WriteString(`{"type":"response_item","timestamp":"2026-12-20T11:00:02.000Z","payload":{"type":"custom_tool_call","name":"exec","call_id":"call_1","input":"true"}}` + "\n" +
		`{"type":"response_item","timestamp":"2026-12-20T11:00:03.000Z","payload":{"type":"custom_tool_call_output","call_id":"call_1","output":[{"type":"input_text","text":"wombat in the build log"}]}}` + "\n")
	if err := errors.Join(err, f.Close()); err != nil {
		t.Fatal(err)
	}

	if out, _, _ := callFind(t, "wombat", "--all", "--ids"); out != "" {
		t.Errorf("an ordinary search reads tool output: %q", out)
	}
	if got, want := answered(findJSON(t, "wombat", "--results")), []string{codexSess + " codex"}; !slices.Equal(got, want) {
		t.Errorf("--results answered %q, want %q", got, want)
	}
	if got, want := answered(findJSON(t, "call_1", "--tools")), []string{codexSess + " codex"}; !slices.Equal(got, want) {
		t.Errorf("--tools answered %q, want %q", got, want)
	}
}
