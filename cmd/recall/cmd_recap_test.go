package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/mayberuk/recall/internal/fixtures"
	"github.com/mayberuk/recall/internal/fperr"
	"github.com/mayberuk/recall/internal/schema"
)

// fakeModel writes a stand-in for the model CLI: it records its argv and its
// stdin beside itself and prints answer. Nothing here calls a real model.
type fakeModel struct {
	path, argsFile, stdinFile string
}

func newFakeModel(t *testing.T, answer string, exit int) fakeModel {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the fake model is a sh script")
	}
	dir := t.TempDir()
	f := fakeModel{path: filepath.Join(dir, "fakemodel"), argsFile: filepath.Join(dir, "args"), stdinFile: filepath.Join(dir, "stdin")}
	ans := filepath.Join(dir, "answer")
	if err := os.WriteFile(ans, []byte(answer), 0o600); err != nil {
		t.Fatal(err)
	}
	script := fmt.Sprintf("#!/bin/sh\nprintf '%%s\\n' \"$@\" > %q\ncat > %q\ncat %q\nexit %d\n", f.argsFile, f.stdinFile, ans, exit)
	if err := os.WriteFile(f.path, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	return f
}

func (f fakeModel) stdin(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile(f.stdinFile)
	if err != nil {
		t.Fatalf("the model command never ran: %v", err)
	}
	return string(b)
}

func (f fakeModel) args(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile(f.argsFile)
	if err != nil {
		t.Fatalf("the model command never ran: %v", err)
	}
	return string(b)
}

func callRecap(t *testing.T, args ...string) (string, error) {
	t.Helper()
	var out bytes.Buffer
	err := recap(args, &out)
	return out.String(), err
}

// addSession writes a main-thread session of n alternating user/assistant turns
// into the corpus, each text padded to size bytes, one minute apart from start.
func addSession(t *testing.T, c fixtures.Corpus, id, start string, n, size int) {
	t.Helper()
	t0, err := time.Parse(time.RFC3339, start)
	if err != nil {
		t.Fatal(err)
	}
	cwd := c.ScratchPath(fixtures.ScratchNormal)
	var b strings.Builder
	for i := 0; i < n; i++ {
		ts := t0.Add(time.Duration(i) * time.Minute).UTC().Format("2006-01-02T15:04:05.000Z")
		text := fmt.Sprintf("turn-%03d ", i) + strings.Repeat("x", size)
		uuid := fmt.Sprintf("%08x-0000-4000-8000-%012x", i+1, i+1)
		var rec map[string]any
		if i%2 == 0 {
			rec = map[string]any{"type": "user", "promptSource": "typed", "message": map[string]any{"role": "user", "content": text}}
		} else {
			rec = map[string]any{"type": "assistant", "message": map[string]any{"role": "assistant",
				"content": []map[string]any{{"type": "text", "text": text}}}}
		}
		rec["uuid"], rec["timestamp"], rec["cwd"], rec["sessionId"], rec["gitBranch"], rec["isSidechain"] = uuid, ts, cwd, id, "main", false
		line, err := json.Marshal(rec)
		if err != nil {
			t.Fatal(err)
		}
		b.Write(line)
		b.WriteByte('\n')
	}
	dir := filepath.Join(c.Root, "-scratch-normal")
	if err := os.WriteFile(filepath.Join(dir, id+".jsonl"), []byte(b.String()), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestRecapStatesFactsReadFromTheStoreAndTheCheckout(t *testing.T) {
	c := harness(t)
	checkout := c.ScratchPath(fixtures.ScratchNormal)
	t.Chdir(checkout)
	if err := os.WriteFile(filepath.Join(checkout, "recap-marker.txt"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	model := newFakeModel(t, "About: retries.\n", 0)

	out, err := callRecap(t, fixtures.SessNeedle[:8], "--model-cmd", model.path)
	if err != nil {
		t.Fatalf("recap: %v\n%s", err, out)
	}
	for _, want := range []string{
		"Claude Code",
		checkout,
		"main",
		"2026-08-01 10:00 UTC",
		"5 (3 you, 2 assistant)",
		"?? recap-marker.txt",
		"## ",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("recap lacks %q:\n%s", want, out)
		}
	}
	if facts, narrative := strings.Index(out, "facts"), strings.Index(out, "narrative"); facts < 0 || narrative < facts {
		t.Errorf("the facts must come before the narrative:\n%s", out)
	}
	if !strings.Contains(out, "About: retries.") {
		t.Errorf("the model's answer is missing:\n%s", out)
	}
}

func TestRecapJSONKeepsFactsAndNarrativeApart(t *testing.T) {
	c := harness(t)
	t.Chdir(c.ScratchPath(fixtures.ScratchNormal))
	model := newFakeModel(t, "Decided: nothing stated.\n", 0)

	out, err := callRecap(t, fixtures.SessNeedle, "--json", "--model-cmd", model.path)
	if err != nil {
		t.Fatalf("recap --json: %v", err)
	}
	got := decodeJSON(t, out)
	facts, _ := got["facts"].(map[string]any)
	if facts["agent"] != "Claude Code" || facts["branch"] != "main" || facts["checkout"] != c.ScratchPath(fixtures.ScratchNormal) {
		t.Errorf("facts = %v", facts)
	}
	if facts["started"] != "2026-08-01T10:00:00.000Z" || facts["last_activity"] != "2026-08-01T10:02:30.000Z" {
		t.Errorf("started, last_activity = %v, %v", facts["started"], facts["last_activity"])
	}
	if facts["human_turns"] != float64(3) || facts["assistant_turns"] != float64(2) || facts["turns"] != float64(5) || facts["subagent_turns"] != float64(2) {
		t.Errorf("turn counts = %v", facts)
	}
	if got["narrative"] != "Decided: nothing stated." {
		t.Errorf("narrative = %q", got["narrative"])
	}
	if _, ok := facts["narrative"]; ok {
		t.Errorf("the narrative leaked into the facts: %v", facts)
	}
	cov, _ := got["coverage"].(map[string]any)
	if cov == nil || cov["notes"] == nil {
		t.Errorf("coverage with its notes is missing: %v", got["coverage"])
	}
}

func TestRecapPromptGoesOnStdinCarriesTheTranscriptAndForbidsStatusClaims(t *testing.T) {
	c := harness(t)
	t.Chdir(c.ScratchPath(fixtures.ScratchNormal))
	checkout := c.ScratchPath(fixtures.ScratchNormal)
	if err := os.WriteFile(filepath.Join(checkout, "dirty-marker.txt"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	model := newFakeModel(t, "About: x\n", 0)

	if _, err := callRecap(t, fixtures.SessNeedle, "--model-cmd", model.path+" --flag-a"); err != nil {
		t.Fatalf("recap: %v", err)
	}
	stdin := model.stdin(t)
	for _, want := range []string{
		"Look into the checkout retry handling",
		"We settled on the quixotrope adapter",
		"Good. Write that down before we lose it.",
		"the vorplextin cleanup is still open",
	} {
		if !strings.Contains(stdin, want) {
			t.Errorf("the prompt on stdin lacks %q", want)
		}
	}
	for _, banned := range []string{"merged", "deployed", "passing", "done"} {
		if !strings.Contains(stdin, banned) {
			t.Errorf("the prompt does not name %q among the claims it forbids", banned)
		}
	}
	if strings.Contains(stdin, "dirty-marker") || strings.Contains(stdin, checkout) {
		t.Errorf("state reached the model: the checkout and its git status must come only from the facts")
	}
	args := model.args(t)
	if strings.TrimSpace(args) != "--flag-a" {
		t.Errorf("argv = %q, want only the flag given", args)
	}
	if strings.Contains(args, "quixotrope") {
		t.Errorf("transcript text reached argv")
	}
}

func TestRecapSaysWhatItSkippedWhenTheSessionExceedsTheBudget(t *testing.T) {
	c := harness(t)
	t.Chdir(c.ScratchPath(fixtures.ScratchNormal))
	id := "aaaaaaaa-1111-4222-8333-444444444444"
	addSession(t, c, id, "2026-09-01T09:00:00Z", 60, 900)
	model := newFakeModel(t, "About: x\n", 0)

	out, err := callRecap(t, id, "--input-budget", "1500", "--model-cmd", model.path)
	if err != nil {
		t.Fatalf("recap: %v", err)
	}
	stdin := model.stdin(t)
	if !strings.Contains(stdin, "turn-000") {
		t.Errorf("the first request was dropped")
	}
	if !strings.Contains(stdin, "turn-059") {
		t.Errorf("the newest turn was dropped")
	}
	if strings.Contains(stdin, "turn-030") {
		t.Errorf("a turn from the middle was sent although the budget could not hold it")
	}
	if !strings.Contains(stdin, "turns omitted") {
		t.Errorf("the prompt does not tell the model turns are missing")
	}
	if !strings.Contains(out, "(--input-budget)") || !strings.Contains(out, "earlier turns in between were skipped") {
		t.Errorf("the footer does not say turns were skipped:\n%s", out)
	}
}

func TestRecapFooterNamesEverythingReadWhenNothingWasSkipped(t *testing.T) {
	c := harness(t)
	t.Chdir(c.ScratchPath(fixtures.ScratchNormal))
	model := newFakeModel(t, "About: x\n", 0)

	out, err := callRecap(t, fixtures.SessNeedle, "--model-cmd", model.path)
	if err != nil {
		t.Fatalf("recap: %v", err)
	}
	if !strings.Contains(out, "── the model saw all 5 turns") {
		t.Errorf("footer does not state the turns read:\n%s", out)
	}
	if strings.Contains(out, "--input-budget") {
		t.Errorf("the footer claims a narrowing that did not happen:\n%s", out)
	}
	if !strings.Contains(out, "── model: "+model.path) {
		t.Errorf("footer does not name the model command:\n%s", out)
	}
	if !strings.Contains(out, "reported no cost or tokens") {
		t.Errorf("a plain-text answer must say it reported no cost:\n%s", out)
	}
}

func TestRecapReportsTheCostAClaudeStyleAnswerCarries(t *testing.T) {
	c := harness(t)
	t.Chdir(c.ScratchPath(fixtures.ScratchNormal))
	answer := `{"type":"result","is_error":false,"result":"About: retries.","total_cost_usd":0.0123,` +
		`"usage":{"input_tokens":100,"cache_creation_input_tokens":20,"cache_read_input_tokens":3,"output_tokens":45}}`
	model := newFakeModel(t, answer, 0)

	out, err := callRecap(t, fixtures.SessNeedle, "--model-cmd", model.path)
	if err != nil {
		t.Fatalf("recap: %v", err)
	}
	if !strings.Contains(out, "About: retries.") || strings.Contains(out, `"result"`) {
		t.Errorf("the narrative should be the result text, not the JSON envelope:\n%s", out)
	}
	if !strings.Contains(out, "123 tokens in, 45 out · $0.0123") {
		t.Errorf("footer does not carry the reported tokens and cost:\n%s", out)
	}
}

func TestRecapWithNoModelPrintsFactsAndExitsWithToolMissing(t *testing.T) {
	c := harness(t)
	t.Chdir(c.ScratchPath(fixtures.ScratchNormal))

	out, err := callRecap(t, fixtures.SessNeedle, "--model-cmd", filepath.Join(t.TempDir(), "no-such-cli"))
	if err == nil {
		t.Fatalf("a missing model command succeeded:\n%s", out)
	}
	if got := codeOf(t, err); got != fperr.ToolMissing {
		t.Errorf("code = %s, want %s", got, fperr.ToolMissing)
	}
	if exitFor(fperr.ToolMissing) != 6 {
		t.Errorf("exit for a missing tool = %d, want 6", exitFor(fperr.ToolMissing))
	}
	for _, want := range []string{"Claude Code", "2026-08-01 10:00 UTC", "narrative: unavailable", "is not on PATH", "no answer"} {
		if !strings.Contains(out, want) {
			t.Errorf("the facts-only output lacks %q:\n%s", want, out)
		}
	}
}

func TestRecapModelFailuresKeepTheFactsAndExitSeven(t *testing.T) {
	c := harness(t)
	t.Chdir(c.ScratchPath(fixtures.ScratchNormal))
	for _, tt := range []struct {
		name   string
		answer string
		exit   int
		extra  []string
		reason string
	}{
		{"non-zero exit", "boom", 3, nil, "failed"},
		{"empty answer", "", 0, nil, "printed nothing"},
		{"error envelope", `{"is_error":true,"result":"rate limited"}`, 0, nil, "rate limited"},
		{"timeout", "", 0, []string{"--timeout", "150ms"}, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			model := newFakeModel(t, tt.answer, tt.exit)
			if tt.name == "timeout" {
				body := "#!/bin/sh\nsleep 5\n"
				if err := os.WriteFile(model.path, []byte(body), 0o700); err != nil {
					t.Fatal(err)
				}
				tt.reason = "did not answer within"
			}
			args := append([]string{fixtures.SessNeedle, "--model-cmd", model.path}, tt.extra...)
			out, err := callRecap(t, args...)
			if err == nil {
				t.Fatalf("succeeded:\n%s", out)
			}
			if got := codeOf(t, err); got != fperr.ModelFailed {
				t.Errorf("code = %s, want %s", got, fperr.ModelFailed)
			}
			if !strings.Contains(out, tt.reason) || !strings.Contains(out, "2026-08-01 10:00 UTC") {
				t.Errorf("want the reason %q and the facts in:\n%s", tt.reason, out)
			}
		})
	}
	if exitFor(fperr.ModelFailed) != 7 {
		t.Errorf("exit for a failed model = %d, want 7", exitFor(fperr.ModelFailed))
	}
}

func TestRecapWithNoSessionTakesTheNewestOtherThanTheCaller(t *testing.T) {
	c := harness(t)
	t.Chdir(c.ScratchPath(fixtures.ScratchNormal))
	newest := "bbbbbbbb-1111-4222-8333-444444444444"
	older := "cccccccc-1111-4222-8333-444444444444"
	addSession(t, c, older, "2030-01-01T09:00:00Z", 4, 20)
	addSession(t, c, newest, "2030-06-01T09:00:00Z", 4, 20)
	model := newFakeModel(t, "About: x\n", 0)

	out, err := callRecap(t, "--model-cmd", model.path)
	if err != nil {
		t.Fatalf("recap: %v", err)
	}
	if !strings.HasPrefix(out, newest) {
		t.Errorf("did not pick the newest session %s:\n%s", newest, out)
	}

	t.Setenv("CLAUDE_CODE_SESSION_ID", newest)
	out, err = callRecap(t, "--model-cmd", model.path)
	if err != nil {
		t.Fatalf("recap as the calling session: %v", err)
	}
	if !strings.HasPrefix(out, older) {
		t.Errorf("recapped the calling session instead of the one before it:\n%s", out)
	}

	out, err = callRecap(t, "--include-self", "--model-cmd", model.path)
	if err != nil {
		t.Fatalf("recap --include-self: %v", err)
	}
	if !strings.HasPrefix(out, newest) {
		t.Errorf("--include-self did not allow the calling session:\n%s", out)
	}
}

func TestRecapModelCommandPrecedenceIsFlagThenEnvironment(t *testing.T) {
	c := harness(t)
	t.Chdir(c.ScratchPath(fixtures.ScratchNormal))
	fromEnv := newFakeModel(t, "env answer\n", 0)
	fromFlag := newFakeModel(t, "flag answer\n", 0)
	t.Setenv(RecapEnv, fromEnv.path)

	out, err := callRecap(t, fixtures.SessNeedle)
	if err != nil || !strings.Contains(out, "env answer") {
		t.Fatalf("the environment command was not used (err %v):\n%s", err, out)
	}
	out, err = callRecap(t, fixtures.SessNeedle, "--model-cmd", fromFlag.path)
	if err != nil || !strings.Contains(out, "flag answer") || strings.Contains(out, "env answer") {
		t.Fatalf("the flag did not win over the environment (err %v):\n%s", err, out)
	}
}

func TestRecapReadsACodexSession(t *testing.T) {
	pinCodexSelection(t)
	harnessAt(t)
	codex := fixtures.MaterializeCodex(t)
	threadID := codex.Manifest.Rows[0].ThreadID
	model := newFakeModel(t, "About: x\n", 0)

	out, err := callRecap(t, "--provider", "codex", threadID, "--model-cmd", model.path)
	if err != nil {
		t.Fatalf("recap: %v\n%s", err, out)
	}
	if !strings.Contains(out, "agent         Codex") {
		t.Errorf("the agent is not named Codex:\n%s", out)
	}
	if strings.Contains(out, "Claude Code") {
		t.Errorf("a Codex session is attributed to Claude Code:\n%s", out)
	}
}

func TestRecapArgumentErrors(t *testing.T) {
	c := harness(t)
	t.Chdir(c.ScratchPath(fixtures.ScratchNormal))
	for _, tt := range []struct {
		name string
		args []string
	}{
		{"two sessions", []string{"aaaa", "bbbb"}},
		{"budget too small", []string{"--input-budget", "10"}},
		{"zero timeout", []string{"--timeout", "0s"}},
		{"unterminated quote", []string{"--model-cmd", `claude "-p`}},
		{"unknown flag", []string{"--bogus"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, err := callRecap(t, tt.args...)
			if err == nil || codeOf(t, err) != fperr.ArgError {
				t.Errorf("err = %v, want an arg_error", err)
			}
		})
	}
	if _, err := callRecap(t, "ffffffff", "--model-cmd", "true"); err == nil || codeOf(t, err) != fperr.NotFound {
		t.Errorf("an unknown session: err = %v, want not_found", err)
	}
}

func TestSplitCommand(t *testing.T) {
	for _, tt := range []struct {
		in   string
		want []string
	}{
		{"claude -p --model haiku", []string{"claude", "-p", "--model", "haiku"}},
		{`claude --tools "" --system-prompt 'a b'`, []string{"claude", "--tools", "", "--system-prompt", "a b"}},
		{`x "a \"b\" c" d\ e`, []string{"x", `a "b" c`, "d e"}},
		{"  spaced   out  ", []string{"spaced", "out"}},
		{"", nil},
		{`$(touch pwned) | tee`, []string{"$(touch", "pwned)", "|", "tee"}},
	} {
		got, err := splitCommand(tt.in)
		if err != nil || strings.Join(got, "\x00") != strings.Join(tt.want, "\x00") || len(got) != len(tt.want) {
			t.Errorf("splitCommand(%q) = %q, %v; want %q", tt.in, got, err, tt.want)
		}
	}
	for _, bad := range []string{`a "b`, `a 'b`, `a\`} {
		if _, err := splitCommand(bad); err == nil {
			t.Errorf("splitCommand(%q) accepted malformed input", bad)
		}
	}
}

func TestDisplayCmdRoundTripsThroughSplitCommand(t *testing.T) {
	argv := []string{"claude", "-p", "--tools", "", "--system-prompt", `say "hi" there`, `back\slash`}
	got, err := splitCommand(displayCmd(argv))
	if err != nil || strings.Join(got, "\x00") != strings.Join(argv, "\x00") {
		t.Errorf("round trip = %q, %v; want %q", got, err, argv)
	}
}

func TestParseModelOutput(t *testing.T) {
	ans, err := parseModelOutput([]byte("  plain words \n"))
	if err != nil || ans.text != "plain words" || ans.reported {
		t.Errorf("plain text = %+v, %v", ans, err)
	}
	ans, err = parseModelOutput([]byte(`{"result":"hi","total_cost_usd":0,"usage":{"input_tokens":1,"output_tokens":2}}`))
	if err != nil || ans.text != "hi" || !ans.reported || ans.in != 1 || ans.out != 2 {
		t.Errorf("a free answer must still count as reported: %+v, %v", ans, err)
	}
	if _, err = parseModelOutput([]byte("  \n")); err == nil {
		t.Errorf("empty output accepted")
	}
	if _, err = parseModelOutput([]byte(`{"result":"","usage":{}}`)); err == nil {
		t.Errorf("an empty result accepted")
	}
	ans, err = parseModelOutput([]byte(`{"not":"a claude envelope"}`))
	if err != nil || ans.text != `{"not":"a claude envelope"}` {
		t.Errorf("JSON with no result should pass through as text: %+v, %v", ans, err)
	}
}

func TestPickTurnsKeepsTheFirstRequestAndTheNewestRun(t *testing.T) {
	var dialogue []schema.Turn
	for i := 0; i < 100; i++ {
		a := schema.AuthorHuman
		if i%2 == 1 {
			a = schema.AuthorAssistant
		}
		dialogue = append(dialogue, schema.Turn{Author: a, Text: fmt.Sprintf("t%03d ", i) + strings.Repeat("y", 400)})
	}
	picked, skipped := pickTurns(dialogue, 3000)
	if len(picked) < 3 || len(picked) > 12 {
		t.Fatalf("picked %d turns under a 3000-byte budget", len(picked))
	}
	if picked[0].n != 1 {
		t.Errorf("the first request is not first: n=%d", picked[0].n)
	}
	if picked[len(picked)-1].n != 100 {
		t.Errorf("the newest turn is not last: n=%d", picked[len(picked)-1].n)
	}
	for i := 2; i < len(picked); i++ {
		if picked[i].n != picked[i-1].n+1 {
			t.Errorf("the newest run has a hole at %d", picked[i].n)
		}
	}
	if skipped != 100-len(picked) {
		t.Errorf("skipped = %d, want %d", skipped, 100-len(picked))
	}

	all, none := pickTurns(dialogue, 1<<30)
	if len(all) != 100 || none != 0 {
		t.Errorf("an ample budget picked %d turns and skipped %d, want 100 and 0", len(all), none)
	}
}

func TestPickTurnsKeepsTheNewestTurnWhateverTheBudget(t *testing.T) {
	dialogue := []schema.Turn{
		{Author: schema.AuthorHuman, Text: "first"},
		{Author: schema.AuthorAssistant, Text: strings.Repeat("z", 5000)},
	}
	picked, _ := pickTurns(dialogue, 10)
	if len(picked) != 2 || picked[1].n != 2 {
		t.Fatalf("picked %+v, want the first request and the newest reply", picked)
	}
	if !picked[1].shortened || len(picked[1].text) > recapEdgeChars {
		t.Errorf("the newest reply was not capped to %d: %d bytes", recapEdgeChars, len(picked[1].text))
	}
}

func TestShortenKeepsBothEndsAndRuneBoundaries(t *testing.T) {
	text := strings.Repeat("é", 2000)
	got, cut := shorten("START "+text+" END", 300)
	if !cut || len(got) > 300 {
		t.Fatalf("cut=%v len=%d", cut, len(got))
	}
	if !strings.HasPrefix(got, "START ") || !strings.HasSuffix(got, " END") {
		t.Errorf("an end was lost: %q…%q", got[:10], got[len(got)-10:])
	}
	if s, cut := shorten("short", 300); cut || s != "short" {
		t.Errorf("a short turn was changed: %q %v", s, cut)
	}
}

func TestNewestSessionSkipsTheCaller(t *testing.T) {
	turns := []schema.Turn{
		{Session: "old", TS: "2026-01-01T00:00:00Z"},
		{Session: "new", TS: "2026-02-01T00:00:00Z"},
		{Session: "new", TS: "2026-01-02T00:00:00Z"},
	}
	if got := newestSession(turns, ""); got != "new" {
		t.Errorf("newest = %q, want new", got)
	}
	if got := newestSession(turns, "new"); got != "old" {
		t.Errorf("newest other than the caller = %q, want old", got)
	}
	if got := newestSession(turns[:2], "old"); got != "new" {
		t.Errorf("newest = %q, want new", got)
	}
	if got := newestSession(turns[:1], "old"); got != "" {
		t.Errorf("the only session is the caller's, got %q", got)
	}
}

func TestGitStatusNamesWhyItCouldNotBeRead(t *testing.T) {
	if _, note := gitStatus(""); !strings.Contains(note, "no checkout") {
		t.Errorf("empty checkout note = %q", note)
	}
	gone := filepath.Join(t.TempDir(), "gone")
	if _, note := gitStatus(gone); !strings.Contains(note, "no longer exists") {
		t.Errorf("vanished checkout note = %q", note)
	}
	if status, note := gitStatus(t.TempDir()); status != "" || note == "" {
		t.Errorf("a directory that is no repo: status=%q note=%q", status, note)
	}
}

func TestRecapJSONLCarriesARecapLineThenACoverageLine(t *testing.T) {
	c := harness(t)
	t.Chdir(c.ScratchPath(fixtures.ScratchNormal))
	model := newFakeModel(t, "About: x\n", 0)

	out, err := callRecap(t, fixtures.SessNeedle, "--format", "jsonl", "--model-cmd", model.path)
	if err != nil {
		t.Fatalf("recap --format jsonl: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if len(lines) != 2 || !strings.Contains(lines[0], `"type":"recap"`) || !strings.Contains(lines[1], `"type":"coverage"`) {
		t.Errorf("jsonl = %q, want a recap line then a coverage line", out)
	}
	if strings.Contains(out, "\x1b[") {
		t.Errorf("colour reached a machine format")
	}
}

func TestRecapFactsKeepsHarnessContextOutOfTheTurnsAndTheFirstRequest(t *testing.T) {
	human := func(text string) schema.Turn {
		return schema.Turn{Author: schema.AuthorHuman, TS: "2026-01-01T00:00:00Z", Text: text}
	}
	turns := []schema.Turn{
		human("<environment_context>\n  <cwd>/x</cwd>\n</environment_context>"),
		human("# AGENTS.md instructions for /x\n\n<INSTRUCTIONS>be careful</INSTRUCTIONS>"),
		human("# Context from my IDE setup:\n\n## Active file: a.go\n\n## My request for Codex:\nfix the retry bug\n"),
		{Author: schema.AuthorAssistant, TS: "2026-01-01T00:01:00Z", Text: "on it"},
		human("why does <environment_context> show up in my logs?"),
		human("# Context from my IDE setup:\n\nno request marker follows"),
	}
	facts, dialogue, notRead, unwrapped := recapFacts(turns)
	if notRead != 2 || unwrapped != 1 {
		t.Errorf("notRead = %d, unwrapped = %d, want 2 and 1", notRead, unwrapped)
	}
	if facts.HumanTurns != 3 || facts.AssistantTurns != 1 || facts.Turns != 4 {
		t.Errorf("counts = %d you, %d assistant, %d total; want 3, 1, 4", facts.HumanTurns, facts.AssistantTurns, facts.Turns)
	}
	if got := dialogue[0].Text; got != "fix the retry bug" {
		t.Errorf("the first request = %q, want the typed request without the IDE header", got)
	}
	if got := dialogue[2].Text; !strings.Contains(got, "<environment_context>") {
		t.Errorf("a turn the user typed was dropped as harness context: %q", got)
	}
	if got := dialogue[3].Text; !strings.HasPrefix(got, "# Context from my IDE setup:") {
		t.Errorf("a header with no request marker was altered: %q", got)
	}
}

func TestPickTurnsSkipsABareSlashCommandAsTheFirstRequest(t *testing.T) {
	dialogue := []schema.Turn{
		{Author: schema.AuthorHuman, Text: "/model fable"},
		{Author: schema.AuthorHuman, Text: "add usage analytics to the CLI"},
		{Author: schema.AuthorAssistant, Text: strings.Repeat("a", 400)},
		{Author: schema.AuthorHuman, Text: strings.Repeat("b", 400)},
		{Author: schema.AuthorAssistant, Text: strings.Repeat("c", 400)},
	}
	picked, _ := pickTurns(dialogue, 1200)
	if picked[0].n != 2 || picked[0].turn.Text != "add usage analytics to the CLI" {
		t.Errorf("the head is turn %d %q, want the first real request (turn 2)", picked[0].n, picked[0].turn.Text)
	}
	for _, p := range picked {
		if p.n == 1 {
			t.Errorf("the slash command was sent although it fell outside the budget")
		}
	}

	only := []schema.Turn{{Author: schema.AuthorHuman, Text: "/clear"}, {Author: schema.AuthorAssistant, Text: "ok"}}
	if picked, _ := pickTurns(only, 1200); picked[0].n != 1 {
		t.Errorf("with no other request the slash command must still be the head, got turn %d", picked[0].n)
	}
	if bareSlashCommand("/review\nthe whole diff please") || bareSlashCommand("see /etc/hosts") {
		t.Errorf("a multi-line command, or text merely containing a slash, was treated as a bare command")
	}
}

func TestStatusWordsListsWhatTheNarrativeClaims(t *testing.T) {
	got := statusWords("The agent said PR 26 was Merged and released; tests passed. Merged again. The release is unfinished.")
	if strings.Join(got, ",") != "merged,released,passed" {
		t.Errorf("statusWords = %v, want merged, released, passed once each in order", got)
	}
	for _, clean := range []string{
		"About: retries. Decided: nothing stated. Open: the adapter choice. Last request: sure.",
		"The agent proposed a fix; the build was discussed.",
	} {
		if got := statusWords(clean); len(got) != 0 {
			t.Errorf("statusWords(%q) = %v, want none", clean, got)
		}
	}
}

func TestRecapFooterFlagsStatusWordsAMisbehavingModelWrote(t *testing.T) {
	c := harness(t)
	t.Chdir(c.ScratchPath(fixtures.ScratchNormal))

	bad := newFakeModel(t, "About: retries. The fix was merged and deployed.\n", 0)
	out, err := callRecap(t, fixtures.SessNeedle, "--model-cmd", bad.path)
	if err != nil {
		t.Fatalf("recap: %v", err)
	}
	if !strings.Contains(out, "── the narrative uses status words (merged, deployed)") {
		t.Errorf("the footer does not name the status words:\n%s", out)
	}
	j, err := callRecap(t, fixtures.SessNeedle, "--json", "--model-cmd", bad.path)
	if err != nil {
		t.Fatal(err)
	}
	if words, _ := decodeJSON(t, j)["status_words"].([]any); len(words) != 2 {
		t.Errorf("status_words = %v, want merged and deployed", words)
	}

	good := newFakeModel(t, "About: retries. Open: the adapter choice.\n", 0)
	out, err = callRecap(t, fixtures.SessNeedle, "--model-cmd", good.path)
	if err != nil || strings.Contains(out, "status words") {
		t.Errorf("a narrative with no status words was flagged (err %v):\n%s", err, out)
	}
}

func TestRecapFactsTakeRepoCheckoutAndBranchFromWhereTheMainThreadEnded(t *testing.T) {
	turns := []schema.Turn{
		{Author: schema.AuthorHuman, TS: "2026-01-01T00:00:00Z", Repo: "outside any repo", CWD: "/home/dev", Branch: "", Origin: schema.AgentClaudeCode},
		{Author: schema.AuthorAssistant, TS: "2026-01-01T00:01:00Z", Repo: "github.com/acme/api", CWD: "/home/dev/api", Branch: "fix"},
		{Author: schema.AuthorAssistant, TS: "2026-01-01T00:02:00Z", Agent: "sub1", Repo: "github.com/acme/other", CWD: "/tmp/wt", Branch: "other"},
	}
	facts, _, _, _ := recapFacts(turns)
	if facts.Repo != "github.com/acme/api" || facts.Checkout != "/home/dev/api" || facts.Branch != "fix" {
		t.Errorf("repo, checkout, branch = %q, %q, %q; want where the main thread ended, not a subagent's worktree", facts.Repo, facts.Checkout, facts.Branch)
	}
}

func TestRecapPromptNamesTheLastTurnOfEachSide(t *testing.T) {
	d := []schema.Turn{
		{Author: schema.AuthorHuman, Text: "first"},
		{Author: schema.AuthorAssistant, Text: "a"},
		{Author: schema.AuthorHuman, Text: "second"},
		{Author: schema.AuthorAssistant, Text: "b"},
		{Author: schema.AuthorAssistant, Text: "c"},
	}
	picked, skipped := pickTurns(d, 1<<20)
	got := recapPrompt(picked, len(d), skipped)
	if !strings.Contains(got, "The user's last turn is turn 3. The agent's last turn is turn 5.") {
		t.Errorf("the prompt does not point at the last turn of each side:\n%s", got)
	}
	none := recapPrompt([]pickedTurn{{n: 1, turn: schema.Turn{Author: schema.AuthorAssistant}, text: "x"}}, 1, 0)
	if !strings.Contains(none, "no turn from the user") {
		t.Errorf("a session with no user turn must say so")
	}
}
