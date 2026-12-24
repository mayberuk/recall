package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/mayberuk/recall/internal/fixtures"
	"github.com/mayberuk/recall/internal/fperr"
	"github.com/mayberuk/recall/internal/scan"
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
	c := recapHarness(t)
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
	c := recapHarness(t)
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
	c := recapHarness(t)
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
	c := recapHarness(t)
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
	if !strings.Contains(out, "(--input-budget)") || !strings.Contains(out, "the model saw 6 of 60 turns") || !strings.Contains(out, "54 in between were skipped") {
		t.Errorf("the footer does not say turns were skipped:\n%s", out)
	}
}

func TestRecapFooterNamesEverythingReadWhenNothingWasSkipped(t *testing.T) {
	c := recapHarness(t)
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
	c := recapHarness(t)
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
	c := recapHarness(t)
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
	c := recapHarness(t)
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
		{"error envelope", `{"is_error":true,"result":"rate limited"}`, 0, nil, "reported an error"},
		{"error envelope with no result text", `{"is_error":true,"errors":["no such model"]}`, 0, nil, "reported an error"},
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
	c := recapHarness(t)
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
	c := recapHarness(t)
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
	pinRecapEnvironment(t, "codex")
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
	c := recapHarness(t)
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

func newestOf(t *testing.T, turns []schema.Turn, selves ...string) string {
	t.Helper()
	id, err := newestSession(scan.Slice(turns), selves...)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func TestNewestSessionSkipsTheCaller(t *testing.T) {
	h := schema.AuthorHuman
	turns := []schema.Turn{
		{Session: "old", Author: h, TS: "2026-01-01T00:00:00Z"},
		{Session: "new", Author: h, TS: "2026-02-01T00:00:00Z"},
		{Session: "new", Author: h, TS: "2026-01-02T00:00:00Z"},
	}
	if got := newestOf(t, turns, ""); got != "new" {
		t.Errorf("newest = %q, want new", got)
	}
	if got := newestOf(t, turns, "new"); got != "old" {
		t.Errorf("newest other than the caller = %q, want old", got)
	}
	if got := newestOf(t, turns[:2], "old"); got != "new" {
		t.Errorf("newest = %q, want new", got)
	}
	if got := newestOf(t, turns[:1], "old"); got != "" {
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
	c := recapHarness(t)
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
	c := recapHarness(t)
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

// pinRecapEnvironment keeps a recap test off the machine it runs on: the agent
// is named instead of detected from the environment, the Codex store is an empty
// temporary directory, and no calling-session id is inherited. A test run from
// inside a Codex or Claude Code session would otherwise read that agent's real
// store, and a whole-machine corpus load is what exhausted the devbox's memory.
func pinRecapEnvironment(t *testing.T, agent string) {
	t.Helper()
	t.Setenv("RECALL_AGENT", agent)
	t.Setenv("CODEX_HOME", filepath.Join(t.TempDir(), "codex-home"))
	for _, k := range []string{"CLAUDE_CODE_SESSION_ID", "CODEX_THREAD_ID", "CODEX_SESSION_ID"} {
		t.Setenv(k, "")
	}
}

func recapHarness(t *testing.T) fixtures.Corpus {
	t.Helper()
	pinRecapEnvironment(t, "claude-code")
	return harness(t)
}

func scriptModel(t *testing.T, body string) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the fake model is a sh script")
	}
	path := filepath.Join(t.TempDir(), "scriptmodel")
	if err := os.WriteFile(path, []byte("#!/bin/sh\ncat >/dev/null\n"+body), 0o700); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestRecapHarnessIgnoresTheAgentTheTestsRunInside(t *testing.T) {
	t.Setenv("CODEX_THREAD_ID", "019b1df0-0000-7000-8000-000000000000")
	t.Setenv("CLAUDE_CODE_SESSION_ID", "caller")
	t.Setenv("RECALL_AGENT", "codex")
	recapHarness(t)
	for _, k := range []string{"CODEX_THREAD_ID", "CODEX_SESSION_ID", "CLAUDE_CODE_SESSION_ID"} {
		if v := os.Getenv(k); v != "" {
			t.Errorf("%s = %q leaked into a recap test", k, v)
		}
	}
	if got := os.Getenv("RECALL_AGENT"); got != "claude-code" {
		t.Errorf("RECALL_AGENT = %q, want claude-code", got)
	}
	if home := os.Getenv("CODEX_HOME"); home == "" || !strings.HasPrefix(home, os.TempDir()) {
		t.Errorf("CODEX_HOME = %q, want a temporary directory", home)
	}
}

func TestRecapWithNoSessionExcludesACodexCallerAndSaysHowItChose(t *testing.T) {
	c := recapHarness(t)
	t.Chdir(c.ScratchPath(fixtures.ScratchNormal))
	newest := "bbbbbbbb-1111-4222-8333-444444444444"
	older := "cccccccc-1111-4222-8333-444444444444"
	addSession(t, c, older, "2030-01-01T09:00:00Z", 4, 20)
	addSession(t, c, newest, "2030-06-01T09:00:00Z", 4, 20)
	model := newFakeModel(t, "About: x\n", 0)

	for _, env := range []string{"CODEX_THREAD_ID", "CODEX_SESSION_ID"} {
		t.Run(env, func(t *testing.T) {
			t.Setenv(env, newest)
			out, err := callRecap(t, "--model-cmd", model.path)
			if err != nil {
				t.Fatalf("recap: %v", err)
			}
			if !strings.HasPrefix(out, older) {
				t.Errorf("recapped the Codex caller's own session:\n%s", out)
			}
			if !strings.Contains(out, "other than the calling session") {
				t.Errorf("the footer does not say the caller was left out:\n%s", out)
			}
		})
	}

	out, err := callRecap(t, "--model-cmd", model.path)
	if err != nil {
		t.Fatalf("recap with no caller id: %v", err)
	}
	if !strings.Contains(out, "calling session could not be detected") || strings.Contains(out, "other than the calling session") {
		t.Errorf("with no caller id the footer must not claim an exclusion:\n%s", out)
	}

	t.Setenv("CODEX_THREAD_ID", newest)
	out, err = callRecap(t, "--include-self", "--model-cmd", model.path)
	if err != nil {
		t.Fatalf("recap --include-self: %v", err)
	}
	if !strings.HasPrefix(out, newest) || !strings.Contains(out, "including the calling session") {
		t.Errorf("--include-self must pick the newest and say the caller was allowed:\n%s", out)
	}
}

func TestRecapFactsCountASubagentRecordAndKeepItOffTheCheckout(t *testing.T) {
	turns := []schema.Turn{
		{Author: schema.AuthorHuman, TS: "2026-01-01T00:00:00Z", Repo: "github.com/acme/api", CWD: "/work/api", Branch: "main", Text: "go"},
		{Author: schema.AuthorAssistant, TS: "2026-01-01T00:01:00Z", Repo: "github.com/acme/api", CWD: "/work/api", Branch: "main", Text: "ok"},
		{Author: schema.AuthorAgent, TS: "2026-01-01T00:02:00Z", Agent: "unnamed", Repo: "github.com/acme/other", CWD: "/work/other", Branch: "side", Text: "sub"},
	}
	facts, dialogue, notRead, _ := recapFacts(turns)
	if facts.Checkout != "/work/api" || facts.Branch != "main" || facts.Repo != "github.com/acme/api" {
		t.Errorf("repo, checkout, branch = %q, %q, %q; a subagent record moved the main thread", facts.Repo, facts.Checkout, facts.Branch)
	}
	if facts.SubagentTurns != 1 || notRead != 1 || len(dialogue) != 2 {
		t.Errorf("subagent turns = %d, not read = %d, dialogue = %d; want 1, 1, 2", facts.SubagentTurns, notRead, len(dialogue))
	}
}

func TestRecapFailureNeverEchoesTheModelsStderrOrTheCommandsArguments(t *testing.T) {
	c := recapHarness(t)
	t.Chdir(c.ScratchPath(fixtures.ScratchNormal))
	failing := scriptModel(t, "echo 'TRANSCRIPT-LEAK we settled on the quixotrope adapter' >&2\nexit 3\n")

	for _, extra := range [][]string{nil, {"--json"}} {
		args := append([]string{fixtures.SessNeedle, "--model-cmd", failing + " --api-key sk-SECRET"}, extra...)
		out, err := callRecap(t, args...)
		if err == nil {
			t.Fatalf("a failing model succeeded:\n%s", out)
		}
		if strings.Contains(out, "TRANSCRIPT-LEAK") || strings.Contains(out, "quixotrope adapter") || strings.Contains(err.Error(), "TRANSCRIPT-LEAK") {
			t.Errorf("the model's stderr reached the output:\n%s", out)
		}
		if strings.Contains(out, "sk-SECRET") || strings.Contains(err.Error(), "sk-SECRET") {
			t.Errorf("a command argument reached the output:\n%s", out)
		}
		if !strings.Contains(out, "exited with status 3") {
			t.Errorf("the failure reason lacks the exit code:\n%s", out)
		}
	}
	out, _ := callRecap(t, fixtures.SessNeedle, "--model-cmd", failing+" --api-key sk-SECRET")
	if !strings.Contains(out, "model: "+failing+" (2 arguments hidden)") {
		t.Errorf("the footer should name the command and how many arguments it hides:\n%s", out)
	}

	envelope := scriptModel(t, `echo '{"is_error":true,"result":"TRANSCRIPT-LEAK echoed back"}'`+"\n")
	out, err := callRecap(t, fixtures.SessNeedle, "--model-cmd", envelope)
	if err == nil || strings.Contains(out, "TRANSCRIPT-LEAK") || strings.Contains(err.Error(), "TRANSCRIPT-LEAK") {
		t.Errorf("an error envelope's text reached the output (err %v):\n%s", err, out)
	}

	_, err = callRecap(t, fixtures.SessNeedle, "--model-cmd", `claude "-p sk-SECRET`)
	if err == nil || strings.Contains(err.Error(), "sk-SECRET") {
		t.Errorf("an unreadable command echoed its text: %v", err)
	}
}

func TestRecapDefaultCommandIsShownInFull(t *testing.T) {
	argv, err := recapArgv("", "")
	if err != nil {
		t.Fatal(err)
	}
	if got := modelCommandLabel(argv, true); got != displayCmd(argv) || !strings.Contains(got, "--model haiku") {
		t.Errorf("the default command's label = %q, want the whole command", got)
	}
	if got := modelCommandLabel([]string{"claude"}, false); got != "claude" {
		t.Errorf("a bare override's label = %q", got)
	}
	if got := modelCommandLabel([]string{"claude", "-p"}, false); got != "claude (1 argument hidden)" {
		t.Errorf("a one-argument override's label = %q", got)
	}
}

func TestPickTurnsAlwaysKeepsTheNewestUserRequest(t *testing.T) {
	d := []schema.Turn{
		{Author: schema.AuthorHuman, Text: "first request"},
		{Author: schema.AuthorAssistant, Text: "a1"},
		{Author: schema.AuthorHuman, Text: "THE REAL LAST REQUEST"},
	}
	for i := 0; i < 23; i++ {
		d = append(d, schema.Turn{Author: schema.AuthorAssistant, Text: fmt.Sprintf("work-%02d ", i) + strings.Repeat("w", 400)})
	}
	picked, skipped := pickTurns(d, 3000)
	var got *pickedTurn
	for i := range picked {
		if picked[i].n == 3 {
			got = &picked[i]
		}
	}
	if got == nil || got.text != "THE REAL LAST REQUEST" {
		t.Fatalf("the user's newest request (turn 3) was dropped; picked %d of %d, skipped %d", len(picked), len(d), skipped)
	}
	if prompt := recapPrompt(picked, len(d), skipped); !strings.Contains(prompt, "The user's last turn is turn 3.") {
		t.Errorf("the prompt names the wrong turn as the user's last:\n%s", prompt[strings.Index(prompt, "The user's last"):])
	}
	if picked[len(picked)-1].n != len(d) {
		t.Errorf("the newest turn is not last: %d", picked[len(picked)-1].n)
	}
}

func TestPickTurnsStaysWithinTheBudgetWhenTheRequiredTurnsAreLong(t *testing.T) {
	const budget = 2000
	d := []schema.Turn{
		{Author: schema.AuthorHuman, Text: strings.Repeat("a", 4000)},
		{Author: schema.AuthorAssistant, Text: strings.Repeat("b", 4000)},
	}
	picked, _ := pickTurns(d, budget)
	if got := transcriptBytes(picked); got > budget {
		t.Errorf("sent %d bytes of transcript under a %d-byte budget", got, budget)
	}
	if len(picked) != 2 || !picked[0].shortened || !picked[1].shortened {
		t.Errorf("both required turns must still be sent, cut to fit: %+v", picked)
	}
	if !strings.HasPrefix(picked[0].text, "aaa") || !strings.HasSuffix(picked[1].text, "bbb") {
		t.Errorf("a cut turn lost an end")
	}

	three := append(d, schema.Turn{Author: schema.AuthorHuman, Text: strings.Repeat("c", 4000)}, schema.Turn{Author: schema.AuthorAssistant, Text: strings.Repeat("d", 4000)})
	picked, _ = pickTurns(three, budget)
	if got := transcriptBytes(picked); got > budget {
		t.Errorf("sent %d bytes with three required turns under a %d-byte budget", got, budget)
	}
}

func TestRecapInputBudgetBoundsWhatReachesTheModel(t *testing.T) {
	c := recapHarness(t)
	t.Chdir(c.ScratchPath(fixtures.ScratchNormal))
	id := "dddddddd-1111-4222-8333-444444444444"
	addSession(t, c, id, "2026-09-01T09:00:00Z", 2, 4000)
	model := newFakeModel(t, "About: x\n", 0)

	if _, err := callRecap(t, id, "--input-budget", "500", "--model-cmd", model.path); err != nil {
		t.Fatalf("recap: %v", err)
	}
	stdin := model.stdin(t)
	body := stdin[strings.LastIndex(stdin, "<transcript>\n"):]
	if len(body) > 500*BytesPerToken+300 {
		t.Errorf("the transcript part of the prompt is %d bytes under a 500-token (%d-byte) budget", len(body), 500*BytesPerToken)
	}
}

func TestNewestSessionSkipsASessionWithNoMainThreadTurns(t *testing.T) {
	h, a, sub := schema.AuthorHuman, schema.AuthorAssistant, schema.AuthorAgent
	turns := []schema.Turn{
		{Session: "main", Author: h, TS: "2026-01-01T00:00:00Z"},
		{Session: "main", Author: a, TS: "2026-01-01T00:01:00Z"},
		{Session: "subagents-only", Author: sub, Agent: "unnamed", TS: "2026-03-01T00:00:00Z"},
		{Session: "nicknamed", Author: a, Agent: "worker", TS: "2026-04-01T00:00:00Z"},
		{Session: "system-only", Author: schema.AuthorSystem, TS: "2026-05-01T00:00:00Z"},
	}
	if got := newestOf(t, turns, ""); got != "main" {
		t.Errorf("newest = %q, want main: the others have no turn from the user or the main agent", got)
	}
}

func TestGitStatusIgnoresAnInheritedGitDir(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	other, mine := t.TempDir(), t.TempDir()
	for _, dir := range []string{other, mine} {
		if out, err := exec.Command("git", "-C", dir, "init", "-q", "-b", "main").CombinedOutput(); err != nil {
			t.Fatalf("git init: %v\n%s", err, out)
		}
	}
	if err := os.WriteFile(filepath.Join(other, "belongs-to-the-other-repo.txt"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(mine, "belongs-here.txt"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_DIR", filepath.Join(other, ".git"))
	t.Setenv("GIT_WORK_TREE", other)

	status, note := gitStatus(mine)
	if note != "" {
		t.Fatalf("git status failed: %s", note)
	}
	if !strings.Contains(status, "belongs-here.txt") || strings.Contains(status, "belongs-to-the-other-repo") {
		t.Errorf("git status followed the inherited GIT_DIR:\n%s", status)
	}
}

func TestParseModelOutputTreatsIsErrorAsAFailureWhateverTheShape(t *testing.T) {
	for _, in := range []string{
		`{"is_error":true,"errors":["no such model"]}`,
		`{"is_error":true,"result":{"message":"overloaded"}}`,
		`{"is_error":true}`,
		`{"is_error":true,"result":"rate limited"}`,
	} {
		if ans, err := parseModelOutput([]byte(in)); err == nil {
			t.Errorf("parseModelOutput(%s) = %+v, want an error", in, ans)
		}
	}
	if _, err := parseModelOutput([]byte(`{"is_error":false,"result":"About: x"}`)); err != nil {
		t.Errorf("a clean envelope was rejected: %v", err)
	}
}

func TestRecapFactsOrderTimestampsByInstantNotByText(t *testing.T) {
	turns := []schema.Turn{
		{Author: schema.AuthorHuman, TS: "2026-08-01T10:00:00+05:00", Text: "a"},
		{Author: schema.AuthorAssistant, TS: "2026-08-01T07:00:00Z", Text: "b"},
		{Author: schema.AuthorAssistant, TS: "2026-08-01T04:30:00-02:00", Text: "c"},
	}
	facts, _, _, _ := recapFacts(turns)
	if facts.Started != "2026-08-01T05:00:00.000Z" {
		t.Errorf("started = %q, want 05:00Z, the earliest instant", facts.Started)
	}
	if facts.LastActivity != "2026-08-01T07:00:00.000Z" {
		t.Errorf("last activity = %q, want 07:00Z, the latest instant (04:30-02:00 is 06:30Z)", facts.LastActivity)
	}
}

func TestNewestSessionOrdersByInstantNotByText(t *testing.T) {
	h := schema.AuthorHuman
	turns := []schema.Turn{
		{Session: "east", Author: h, TS: "2026-08-01T10:00:00+05:00"},
		{Session: "utc", Author: h, TS: "2026-08-01T07:00:00Z"},
	}
	if got := newestOf(t, turns, ""); got != "utc" {
		t.Errorf("newest = %q, want utc (07:00Z is later than 05:00Z)", got)
	}
}

func TestRecapFooterClaimsCoverageOnlyAfterTheModelAnswered(t *testing.T) {
	c := recapHarness(t)
	t.Chdir(c.ScratchPath(fixtures.ScratchNormal))

	out, err := callRecap(t, fixtures.SessNeedle, "--model-cmd", filepath.Join(t.TempDir(), "no-such-cli"))
	if err == nil {
		t.Fatal("a missing model succeeded")
	}
	if strings.Contains(out, "the model saw") {
		t.Errorf("the footer says the model saw turns, but it never ran:\n%s", out)
	}
	if !strings.Contains(out, "the command never started, so no turns were sent") {
		t.Errorf("the footer does not say nothing was read:\n%s", out)
	}

	failing := scriptModel(t, "exit 4\n")
	out, err = callRecap(t, fixtures.SessNeedle, "--model-cmd", failing)
	if err == nil || strings.Contains(out, "the model saw") {
		t.Errorf("a failed call claims the model saw the turns (err %v):\n%s", err, out)
	}

	ok := newFakeModel(t, "About: x\n", 0)
	out, err = callRecap(t, fixtures.SessNeedle, "--model-cmd", ok.path)
	if err != nil || !strings.Contains(out, "the model saw all 5 turns") {
		t.Errorf("a successful call lost its coverage line (err %v):\n%s", err, out)
	}
}

func TestRecapShowsAnUnknownCostAsUnknownNotAsFree(t *testing.T) {
	c := recapHarness(t)
	t.Chdir(c.ScratchPath(fixtures.ScratchNormal))

	noPrice := newFakeModel(t, `{"is_error":false,"result":"About: x","usage":{"input_tokens":10,"output_tokens":5}}`, 0)
	out, err := callRecap(t, fixtures.SessNeedle, "--model-cmd", noPrice.path)
	if err != nil {
		t.Fatalf("recap: %v", err)
	}
	if strings.Contains(out, "$0.0000") || !strings.Contains(out, "10 tokens in, 5 out · cost unknown") {
		t.Errorf("a missing price must read as unknown:\n%s", out)
	}
	j, err := callRecap(t, fixtures.SessNeedle, "--json", "--model-cmd", noPrice.path)
	if err != nil {
		t.Fatal(err)
	}
	if m, _ := decodeJSON(t, j)["model"].(map[string]any); m["cost_usd"] != nil {
		t.Errorf("cost_usd = %v in --json, want it absent when the command reported no price", m["cost_usd"])
	}

	free := newFakeModel(t, `{"is_error":false,"result":"About: x","total_cost_usd":0,"usage":{"input_tokens":10,"output_tokens":5}}`, 0)
	out, err = callRecap(t, fixtures.SessNeedle, "--model-cmd", free.path)
	if err != nil || !strings.Contains(out, "· $0.0000") {
		t.Errorf("a reported price of zero must still print as $0.0000 (err %v):\n%s", err, out)
	}
}

func TestRecapExcludesEveryCallerIDItFindsNotJustTheFirst(t *testing.T) {
	c := recapHarness(t)
	t.Chdir(c.ScratchPath(fixtures.ScratchNormal))
	newest := "bbbbbbbb-1111-4222-8333-444444444444"
	older := "cccccccc-1111-4222-8333-444444444444"
	addSession(t, c, older, "2030-01-01T09:00:00Z", 4, 20)
	addSession(t, c, newest, "2030-06-01T09:00:00Z", 4, 20)
	model := newFakeModel(t, "About: x\n", 0)

	// A Codex process started from a Claude Code one inherits both ids; the
	// session it is running is the Codex thread.
	t.Setenv("CLAUDE_CODE_SESSION_ID", "eeeeeeee-1111-4222-8333-444444444444")
	t.Setenv("CODEX_THREAD_ID", newest)
	out, err := callRecap(t, "--model-cmd", model.path)
	if err != nil {
		t.Fatalf("recap: %v", err)
	}
	if !strings.HasPrefix(out, older) {
		t.Errorf("recapped the Codex thread that is running the command:\n%s", out)
	}
}

func TestRecapFailureDoesNotClaimNoModelReadTheTurnsWhenTheCommandRan(t *testing.T) {
	c := recapHarness(t)
	t.Chdir(c.ScratchPath(fixtures.ScratchNormal))
	reads := scriptModel(t, "exit 3\n") // scriptModel drains stdin first: the turns were delivered

	out, err := callRecap(t, fixtures.SessNeedle, "--model-cmd", reads)
	if err == nil {
		t.Fatal("a failing model succeeded")
	}
	if strings.Contains(out, "the command never started, so no turns were sent") {
		t.Errorf("the footer assures that nothing was read, but the command read its stdin before failing:\n%s", out)
	}
	if !strings.Contains(out, "whether it received the 5 selected turns is unknown") {
		t.Errorf("the footer does not say delivery is unknown:\n%s", out)
	}
	read := decodeJSON(t, mustJSON(t, fixtures.SessNeedle, "--model-cmd", reads))["read"].(map[string]any)
	if read["delivery"] != "unknown" || read["turns_selected"] != float64(5) {
		t.Errorf("read = %v, want delivery unknown and 5 turns selected", read)
	}

	out, err = callRecap(t, fixtures.SessNeedle, "--model-cmd", filepath.Join(t.TempDir(), "no-such-cli"))
	if err == nil || !strings.Contains(out, "the command never started, so no turns were sent") {
		t.Errorf("a command that never started must say nothing was sent (err %v):\n%s", err, out)
	}
	read = decodeJSON(t, mustJSON(t, fixtures.SessNeedle, "--model-cmd", filepath.Join(t.TempDir(), "no-such-cli")))["read"].(map[string]any)
	if read["delivery"] != "not_started" {
		t.Errorf("delivery = %v, want not_started", read["delivery"])
	}

	ok := newFakeModel(t, "About: x\n", 0)
	read = decodeJSON(t, mustJSON(t, fixtures.SessNeedle, "--model-cmd", ok.path))["read"].(map[string]any)
	if read["delivery"] != "answered" || read["turns_selected"] != float64(5) {
		t.Errorf("read = %v, want delivery answered", read)
	}
}

// mustJSON runs recap --json, ignoring the exit a failing model sets: the
// document is what the caller reads either way.
func mustJSON(t *testing.T, args ...string) string {
	t.Helper()
	out, _ := callRecap(t, append(args, "--json")...)
	return out
}

func TestRecapOrdersTurnsByInstantBeforeReadingTheNewestFacts(t *testing.T) {
	c := recapHarness(t)
	t.Chdir(c.ScratchPath(fixtures.ScratchNormal))
	other := t.TempDir()
	id := "ffffffff-1111-4222-8333-444444444444"
	rec := func(n int, ts, cwd, text string) string {
		b, _ := json.Marshal(map[string]any{
			"type": "user", "promptSource": "typed", "uuid": fmt.Sprintf("%08x-0000-4000-8000-%012x", n, n),
			"timestamp": ts, "cwd": cwd, "sessionId": id, "gitBranch": "main", "isSidechain": false,
			"message": map[string]any{"role": "user", "content": text},
		})
		return string(b) + "\n"
	}
	// 10:00+05:00 is 05:00Z, earlier than 07:00Z, though it sorts after it as text.
	body := rec(1, "2026-08-01T10:00:00+05:00", c.ScratchPath(fixtures.ScratchNormal), "REQUEST-IN-A") +
		rec(2, "2026-08-01T07:00:00Z", other, "REQUEST-IN-B")
	if err := os.WriteFile(filepath.Join(c.Root, "-scratch-normal", id+".jsonl"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	model := newFakeModel(t, "About: x\n", 0)

	got := decodeJSON(t, mustJSON(t, id, "--model-cmd", model.path))
	facts := got["facts"].(map[string]any)
	if facts["checkout"] != other {
		t.Errorf("checkout = %v, want %s: the newest request (07:00Z) was made there", facts["checkout"], other)
	}
	stdin := model.stdin(t)
	if strings.Index(stdin, "REQUEST-IN-A") > strings.Index(stdin, "REQUEST-IN-B") {
		t.Errorf("the transcript lists the 07:00Z request before the 05:00Z one:\n%s", stdin[strings.LastIndex(stdin, "<transcript>"):])
	}
	if !strings.Contains(stdin, "The user's last turn is turn 2.") || !strings.Contains(stdin[strings.Index(stdin, "[turn 2"):], "REQUEST-IN-B") {
		t.Errorf("turn 2 is not the newest request")
	}
}

func TestRecapNeverEchoesAnUnvalidatedProgramName(t *testing.T) {
	c := recapHarness(t)
	t.Chdir(c.ScratchPath(fixtures.ScratchNormal))

	for _, cmd := range []string{
		"API_KEY=sk-SECRET " + scriptModel(t, "echo hi\n"),
		"A=1 B=sk-SECRET model",
	} {
		out, err := callRecap(t, fixtures.SessNeedle, "--model-cmd", cmd)
		if err == nil || codeOf(t, err) != fperr.ArgError {
			t.Errorf("%q: err = %v, want an arg_error", cmd, err)
		}
		if strings.Contains(out, "sk-SECRET") || (err != nil && strings.Contains(err.Error(), "sk-SECRET")) {
			t.Errorf("%q: an environment assignment's value was echoed:\n%s%v", cmd, out, err)
		}
	}

	out, err := callRecap(t, fixtures.SessNeedle, "--model-cmd", "sk-SECRET-no-such-program --flag")
	if err == nil || codeOf(t, err) != fperr.ToolMissing {
		t.Fatalf("err = %v, want tool_missing", err)
	}
	if strings.Contains(out, "sk-SECRET") || strings.Contains(err.Error(), "sk-SECRET") {
		t.Errorf("a program name that was never found was echoed:\n%s%v", out, err)
	}
}

func TestPickTurnsKeepsTheNewestReplyWhenTwoLongRequestsFillTheBudget(t *testing.T) {
	d := []schema.Turn{
		{Author: schema.AuthorHuman, Text: strings.Repeat("a", 4000)},
		{Author: schema.AuthorAssistant, Text: "THE-LAST-REPLY"},
		{Author: schema.AuthorHuman, Text: strings.Repeat("b", 4000)},
	}
	picked, _ := pickTurns(d, 500*BytesPerToken)
	var reply bool
	for _, p := range picked {
		reply = reply || p.text == "THE-LAST-REPLY"
	}
	if !reply {
		t.Errorf("the newest assistant turn was dropped; picked turns %v", func() (ns []int) {
			for _, p := range picked {
				ns = append(ns, p.n)
			}
			return
		}())
	}
	if got := transcriptBytes(picked); got > 500*BytesPerToken {
		t.Errorf("sent %d bytes under a %d-byte budget", got, 500*BytesPerToken)
	}
}

func TestNewestSessionSkipsASessionWhoseOnlyTurnIsHarnessContext(t *testing.T) {
	h := schema.AuthorHuman
	turns := []schema.Turn{
		{Session: "real", Author: h, TS: "2026-01-01T00:00:00Z", Text: "fix the retry bug"},
		{Session: "wrapper", Author: h, TS: "2026-02-01T00:00:00Z", Text: "<environment_context>\n  <cwd>/x</cwd>\n</environment_context>"},
		{Session: "agents", Author: h, TS: "2026-03-01T00:00:00Z", Text: "# AGENTS.md instructions for /x"},
	}
	if got := newestOf(t, turns, ""); got != "real" {
		t.Errorf("newest = %q, want real: the newer sessions hold no conversation", got)
	}
}

func TestParseModelOutputTakesAPriceOnlyFromANumber(t *testing.T) {
	for _, price := range []string{`null`, `"0.01"`, `true`} {
		ans, err := parseModelOutput([]byte(`{"result":"About: x","total_cost_usd":` + price + `}`))
		if err != nil || ans.cost != nil {
			t.Errorf("total_cost_usd %s: cost = %v, err = %v; want no price", price, ans.cost, err)
		}
	}
	ans, err := parseModelOutput([]byte(`{"result":"About: x","total_cost_usd":0}`))
	if err != nil || ans.cost == nil || *ans.cost != 0 {
		t.Errorf("a numeric zero price must be kept as a price: %v, %v", ans.cost, err)
	}
}
