package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/mayberuk/recall/internal/archive"
	"github.com/mayberuk/recall/internal/fperr"
	"github.com/mayberuk/recall/internal/schema"
)

const (
	statsClaude   = "aaaa1111-0000-4000-8000-000000000001"
	statsCodex    = "019b0000-0000-7000-8000-000000000001"
	statsChild    = "019b0000-0000-7000-8000-000000000002"
	statsGrand    = "019b0000-0000-7000-8000-000000000003"
	statsStranger = "019b0000-0000-7000-8000-000000000004"
)

// statsStores points both session stores and the archive at empty directories,
// and selects agent. The selection is process-wide, so it is put back.
func statsStores(t *testing.T, agent schema.Agent) (claude, codex string) {
	t.Helper()
	claude, codex = t.TempDir(), t.TempDir()
	t.Setenv("CLAUDE_PROJECTS_DIR", claude)
	t.Setenv("CODEX_HOME", codex)
	t.Setenv("RECALL_HOME", t.TempDir())
	t.Cleanup(func() { _ = archive.SetSelection("auto") })
	if err := archive.SetSelection(string(agent)); err != nil {
		t.Fatal(err)
	}
	return claude, codex
}

func writeLines(t *testing.T, path string, lines ...string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

func transcriptPath(root, id string) string {
	return filepath.Join(root, "-home-dev-app", id+".jsonl")
}

func usage(in, read, write, out int) string {
	return fmt.Sprintf(`{"input_tokens":%d,"cache_read_input_tokens":%d,"cache_creation_input_tokens":%d,"output_tokens":%d}`,
		in, read, write, out)
}

func reply(session, uuid, at, id, usage, block string) string {
	return fmt.Sprintf(`{"type":"assistant","uuid":%q,"sessionId":%q,"timestamp":%q,"message":{"id":%q,"role":"assistant","model":"claude-a","usage":%s,"content":[%s]}}`,
		uuid, session, at, id, usage, block)
}

func toolUse(id, name string) string {
	return fmt.Sprintf(`{"type":"tool_use","id":%q,"name":%q,"input":{"command":"make"}}`, id, name)
}

// toolResult leaves is_error out unless it is set, as Claude Code does.
func toolResult(session, uuid, at, call, content string, failed bool) string {
	mark := ""
	if failed {
		mark = `,"is_error":true`
	}
	return fmt.Sprintf(`{"type":"user","uuid":%q,"sessionId":%q,"timestamp":%q,"message":{"role":"user","content":[{"type":"tool_result","tool_use_id":%q,"content":%q%s}]}}`,
		uuid, session, at, call, content, mark)
}

func boundary(uuid, at, metadata string) string {
	return fmt.Sprintf(`{"type":"system","subtype":"compact_boundary","uuid":%q,"sessionId":%q,"timestamp":%q,"compactMetadata":%s}`,
		uuid, statsClaude, at, metadata)
}

// claudeSession is a forked session with a repeated usage, a failed call, a call
// with no result, two compactions and a subagent. By hand, from the main file:
//
//	requests m1 (10, 100, 1000, 5), m2 (20, 200, 2000, 7), m3 (1, 4000, 0, 3)
//	input 31, cache read 4300, cache write 3000, output 15
//	largest prompt: m3, 4001 (m1 is 1110, m2 2220)
//	calls t1 Bash (failed), t2 Read, t3 Bash (no result)
//	outputs t2 18 characters (20 bytes), t1 5 characters
//
// and from the subagent: s1 (2, 3, 4, 5) and s2 (10, 0, 0, 1).
func claudeSession(t *testing.T, root string) {
	t.Helper()
	m1 := usage(10, 100, 1000, 5)
	first := reply(statsClaude, "a1", "2026-12-01T10:00:01.000Z", "m1", m1, `{"type":"text","text":"on it"}`)
	bash := reply(statsClaude, "a2", "2026-12-01T10:00:02.000Z", "m1", m1, toolUse("t1", "Bash"))
	failed := toolResult(statsClaude, "r1", "2026-12-01T10:00:03.000Z", "t1", "boom!", true)
	cut := boundary("c1", "2026-12-01T10:10:00.000Z", `{"trigger":"auto","preTokens":5000}`)

	writeLines(t, transcriptPath(root, statsClaude),
		`{"type":"user","uuid":"u1","sessionId":"`+statsClaude+`","timestamp":"2026-12-01T10:00:00.000Z","message":{"role":"user","content":"build it"}}`,
		first, bash,
		reply(statsClaude, "a3", "2026-12-01T10:00:02.500Z", "m1", m1, toolUse("t2", "Read")),
		failed,
		// Text that reads like a failure, on a result not marked as one.
		toolResult(statsClaude, "r2", "2026-12-01T10:00:04.000Z", "t2", "Error: héllo wörld", false),
		cut,
		reply(statsClaude, "a4", "2026-12-01T10:11:00.000Z", "m2", usage(20, 200, 2000, 7), toolUse("t3", "Bash")),
		boundary("c2", "2026-12-01T10:20:00.000Z", `{"trigger":"manual"}`),
		`{"type":"system","subtype":"stop_hook_summary","uuid":"h1","timestamp":"2026-12-01T10:21:00.000Z"}`,
		// The fork writes earlier records again.
		bash, failed, cut,
		reply(statsClaude, "a5", "2026-12-01T10:30:00.000Z", "m3", usage(1, 4000, 0, 3), `{"type":"text","text":"done"}`),
		// A copy of the request, which is not a record of the conversation.
		`{"type":"api-request-blob","message":{"content":[`+toolUse("t9", "Bash")+`]}}`,
		`{"type":"assistant","uuid":"e1","timestamp":"2026-12-01T10:30:00.000Z","message":{"id":"x1","model":"<synthetic>","usage":`+usage(0, 0, 0, 0)+`,"content":[]}}`,
	)

	s1 := usage(2, 3, 4, 5)
	writeLines(t, filepath.Join(root, "-home-dev-app", statsClaude, "subagents", "agent-s1.jsonl"),
		sidechain(reply(statsClaude, "b1", "2026-12-01T11:00:00.000Z", "s1", s1, `{"type":"text","text":"looking"}`)),
		sidechain(reply(statsClaude, "b2", "2026-12-01T11:00:01.000Z", "s1", s1, toolUse("st1", "Grep"))),
		sidechain(reply(statsClaude, "b3", "2026-12-01T11:00:02.000Z", "s2", usage(10, 0, 0, 1), `{"type":"text","text":"found"}`)),
		// The parent's request, repeated into the subagent's context.
		sidechain(first),
	)
}

func sidechain(record string) string {
	return `{"isSidechain":true,"agentId":"s1",` + record[1:]
}

// statsJSON decodes the machine form into maps, so that null and an absent key
// stay distinct from zero.
func statsJSON(t *testing.T, args ...string) map[string]any {
	t.Helper()
	var out bytes.Buffer
	if err := sessionStats(append(args, "--json"), &out); err != nil {
		t.Fatalf("stats %v: %v", args, err)
	}
	var m map[string]any
	if err := json.Unmarshal(out.Bytes(), &m); err != nil {
		t.Fatalf("not JSON: %v\n%s", err, out.String())
	}
	return m
}

func statsText(t *testing.T, args ...string) string {
	t.Helper()
	var out bytes.Buffer
	if err := sessionStats(args, &out); err != nil {
		t.Fatalf("stats %v: %v", args, err)
	}
	return out.String()
}

// want compares the value at a dotted path as the JSON it re-encodes to.
func want(t *testing.T, m map[string]any, path, expected string) {
	t.Helper()
	var v any = m
	for _, key := range strings.Split(path, ".") {
		switch node := v.(type) {
		case map[string]any:
			v = node[key]
		case []any:
			var i int
			if _, err := fmt.Sscan(key, &i); err != nil || i >= len(node) {
				t.Errorf("%s: no element %s", path, key)
				return
			}
			v = node[i]
		default:
			v = nil
		}
	}
	got, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != expected {
		t.Errorf("%s = %s, want %s", path, got, expected)
	}
}

func TestStatsCountsAClaudeSessionOncePerRequestAndCall(t *testing.T) {
	root, _ := statsStores(t, schema.AgentClaudeCode)
	claudeSession(t, root)
	m := statsJSON(t, statsClaude)

	want(t, m, "session", `"`+statsClaude+`"`)
	want(t, m, "agent", `"claude-code"`)
	want(t, m, "started", `"2026-12-01T10:00:00Z"`)
	// The subagent ran on past 10:30, which is not the session's own thread.
	want(t, m, "ended", `"2026-12-01T10:30:00Z"`)
	want(t, m, "duration_seconds", `1800`)
	want(t, m, "models", `["claude-a"]`)
	want(t, m, "tokens", `{"cache_read":4300,"cache_write":3000,"input":31,"output":15}`)
	want(t, m, "largest_context", `4001`)

	want(t, m, "tool_calls.total", `3`)
	want(t, m, "tool_calls.failed", `1`)
	want(t, m, "tool_calls.no_outcome", `1`)
	want(t, m, "tool_calls.tools", `[{"calls":2,"failed":1,"name":"Bash","no_outcome":1},{"calls":1,"failed":0,"name":"Read","no_outcome":0}]`)

	want(t, m, "largest_outputs", `[{"call_id":"t2","chars":18,"time":"2026-12-01T10:00:04.000Z","tool":"Read","turn":"r2"},`+
		`{"call_id":"t1","chars":5,"time":"2026-12-01T10:00:03.000Z","tool":"Bash","turn":"r1"}]`)

	want(t, m, "compactions.count", `2`)
	want(t, m, "compactions.events", `[{"context_before":5000,"time":"2026-12-01T10:10:00.000Z"},{"context_before":null,"time":"2026-12-01T10:20:00.000Z"}]`)

	want(t, m, "subagents.count", `1`)
	want(t, m, "subagents.tokens", `{"cache_read":3,"cache_write":4,"input":12,"output":6}`)
}

func TestStatsTextSaysTheSameFacts(t *testing.T) {
	root, _ := statsStores(t, schema.AgentClaudeCode)
	claudeSession(t, root)
	got := statsText(t, statsClaude)

	for _, line := range []string{
		"session " + statsClaude + " · claude-code",
		"started 2026-12-01T10:00:00Z · ended 2026-12-01T10:30:00Z · lasted 30m0s",
		"models: claude-a",
		"tool calls: 3 · 1 failed · 1 with no recorded outcome",
		"  Bash 2 (1 failed) · Read 1",
		"  Read · 18 chars · 2026-12-01T10:00:04Z · turn r2",
		"tokens: input 31 · cache read 4,300 · cache write 3,000 · output 15",
		"largest context of one request: 4,001",
		"compactions: 2 · 2026-12-01T10:10:00Z (5,000 tokens before) · 2026-12-01T10:20:00Z (size before not recorded)",
		"subagents: 1",
		"subagent tokens: input 12 · cache read 3 · cache write 4 · output 6",
	} {
		if !strings.Contains(got, line+"\n") {
			t.Errorf("missing line %q in:\n%s", line, got)
		}
	}
}

func TestStatsNamesAnOutputThatShowOpens(t *testing.T) {
	root, _ := statsStores(t, schema.AgentClaudeCode)
	claudeSession(t, root)
	turn := statsJSON(t, statsClaude)["largest_outputs"].([]any)[0].(map[string]any)["turn"].(string)

	var out bytes.Buffer
	if err := show([]string{statsClaude, "--results", "--turn", turn, "--around", "0"}, &out); err != nil {
		t.Fatalf("show --turn %s: %v", turn, err)
	}
	if !strings.Contains(out.String(), "héllo wörld") {
		t.Errorf("show did not open the output stats named:\n%s", out.String())
	}
}

func TestStatsPrintsNothingItWasNotTold(t *testing.T) {
	root, _ := statsStores(t, schema.AgentClaudeCode)
	writeLines(t, transcriptPath(root, statsClaude),
		`{"type":"user","message":{"role":"user","content":"hello"}}`,
		`{"type":"assistant","uuid":"a1","message":{"id":"m1","role":"assistant","content":[{"type":"text","text":"hi"}]}}`)

	m := statsJSON(t, statsClaude)
	for _, path := range []string{"started", "ended", "duration_seconds", "models", "largest_context"} {
		want(t, m, path, `null`)
	}
	want(t, m, "tokens", `{"cache_read":null,"cache_write":null,"input":null,"output":null}`)
	if _, ok := m["subagents"]; ok {
		t.Errorf("a session with no subagent reports %v", m["subagents"])
	}

	got := statsText(t, statsClaude)
	for _, line := range []string{
		"started, ended and duration: not recorded",
		"models: not recorded",
		"tokens: not recorded",
		"largest context of one request: not recorded",
	} {
		if !strings.Contains(got, line+"\n") {
			t.Errorf("missing line %q in:\n%s", line, got)
		}
	}

	// The control: a zero the transcript does hold is printed as one.
	writeLines(t, transcriptPath(root, statsClaude),
		reply(statsClaude, "a1", "2026-12-01T10:00:00.000Z", "m1", `{"input_tokens":0,"output_tokens":4}`, `{"type":"text","text":"hi"}`))
	want(t, statsJSON(t, statsClaude), "tokens", `{"cache_read":null,"cache_write":null,"input":0,"output":4}`)
	if got := statsText(t, statsClaude); !strings.Contains(got, "tokens: input 0 · cache read not recorded · cache write not recorded · output 4\n") {
		t.Errorf("a recorded zero was not printed as one:\n%s", got)
	}
}

func meta(id, extra string) string {
	return fmt.Sprintf(`{"timestamp":"2026-12-02T09:00:00.000Z","type":"session_meta","payload":{"id":%q%s}}`, id, extra)
}

func codexLine(at, typ, payload string) string {
	return fmt.Sprintf(`{"timestamp":"2026-12-02T%sZ","type":%q,"payload":%s}`, at, typ, payload)
}

func tokenCount(at string, in, cached, write, out, last int) string {
	return codexLine(at, "event_msg", fmt.Sprintf(
		`{"type":"token_count","info":{"total_token_usage":{"input_tokens":%d,"cached_input_tokens":%d,"cache_write_input_tokens":%d,"output_tokens":%d},"last_token_usage":{"input_tokens":%d}}}`,
		in, cached, write, out, last))
}

func item(at, body string) string {
	return codexLine(at, "event_msg", `{"type":"item_completed","item":`+body+`}`)
}

func rollout(root, id string) string {
	return filepath.Join(root, "sessions", "2026", "12", "02", "rollout-2026-12-02T09-00-00-"+id+".jsonl")
}

// codexSession has, by hand: a final total of 2500 input of which 1500 cached and
// 100 stored, so 900 new; a compaction whose own request read 1600, the largest;
// two model calls; three actions, two of them failed; a child and a grandchild of
// (100 of which 40 cached, out 10) and (7, out 1), and one unrelated rollout.
func codexSession(t *testing.T, root string) {
	t.Helper()
	writeLines(t, rollout(root, statsCodex),
		meta(statsCodex, ""),
		codexLine("09:00:01.000", "turn_context", `{"model":"gpt-x"}`),
		codexLine("09:00:02.000", "response_item", `{"type":"custom_tool_call","call_id":"call_1","name":"exec","status":"completed","input":"x"}`),
		item("09:00:03.000", `{"type":"CommandExecution","id":"exec-a","status":"failed","exit_code":1,"aggregated_output":"ok"}`),
		item("09:00:03.100", `{"type":"CommandExecution","id":"exec-b","status":"completed","exit_code":0,"aggregated_output":"error: not marked"}`),
		item("09:00:03.200", `{"type":"McpToolCall","id":"exec-c","server":"s","tool":"t","status":"failed","error":{"message":"no"}}`),
		codexLine("09:00:04.000", "response_item", `{"type":"custom_tool_call_output","call_id":"call_1","output":[{"type":"input_text","text":"abcd"},{"type":"input_text","text":"ef"}]}`),
		tokenCount("09:00:05.000", 1000, 600, 0, 50, 1000),
		codexLine("09:00:06.000", "response_item", `{"type":"function_call","call_id":"call_2","name":"wait","arguments":"{}"}`),
		codexLine("09:00:07.000", "response_item", `{"type":"function_call_output","call_id":"call_2","output":"0123456789"}`),
		tokenCount("09:00:08.000", 2500, 1500, 100, 90, 1500),
		tokenCount("09:00:09.000", 2500, 1500, 100, 90, 1500),
		codexLine("09:00:10.000", "compacted", `{"compaction_response_id":"resp_c","latest_token_usage_record":{"response_id":"resp_c","usage":{"input_tokens":1600}}}`),
		tokenCount("09:00:11.000", 2500, 1500, 100, 90, 0),
	)
	child := func(id, extra string, in, cached, out int) {
		writeLines(t, rollout(root, id),
			meta(id, extra),
			codexLine("09:00:02.000", "event_msg", fmt.Sprintf(
				`{"type":"token_count","info":{"total_token_usage":{"input_tokens":%d,"cached_input_tokens":%d,"output_tokens":%d}}}`, in, cached, out)))
	}
	child(statsChild, `,"parent_thread_id":"`+statsCodex+`"`, 100, 40, 10)
	child(statsGrand, `,"source":{"subagent":{"thread_spawn":{"parent_thread_id":"`+statsChild+`"}}}`, 7, 0, 1)
	child(statsStranger, `,"parent_thread_id":"019b0000-0000-7000-8000-0000000000ff"`, 5000, 0, 5000)
}

func TestStatsCountsACodexSessionFromItsFinalTotalAndItsMarkedFailures(t *testing.T) {
	_, root := statsStores(t, schema.AgentCodex)
	codexSession(t, root)
	m := statsJSON(t, statsCodex)

	want(t, m, "agent", `"codex"`)
	want(t, m, "duration_seconds", `11`)
	want(t, m, "models", `["gpt-x"]`)
	want(t, m, "tokens", `{"cache_read":1500,"cache_write":100,"input":900,"output":90}`)
	want(t, m, "largest_context", `1600`)
	want(t, m, "compactions.events", `[{"context_before":1600,"time":"2026-12-02T09:00:10.000Z"}]`)

	// Neither call's result carries an error mark, so none failed and none passed.
	want(t, m, "tool_calls.total", `2`)
	want(t, m, "tool_calls.failed", `null`)
	want(t, m, "tool_calls.no_outcome", `2`)
	want(t, m, "inner_actions.total", `3`)
	want(t, m, "inner_actions.failed", `2`)
	want(t, m, "inner_actions.tools", `[{"calls":2,"failed":1,"name":"command","no_outcome":0},{"calls":1,"failed":1,"name":"mcp s.t","no_outcome":0}]`)

	want(t, m, "largest_outputs.0.tool", `"wait"`)
	want(t, m, "largest_outputs.0.chars", `10`)
	want(t, m, "largest_outputs.1.tool", `"exec"`)
	// The turn recall archives holds the two blocks a blank line apart.
	want(t, m, "largest_outputs.1.chars", `8`)

	want(t, m, "subagents.count", `2`)
	want(t, m, "subagents.tokens", `{"cache_read":40,"cache_write":null,"input":67,"output":11}`)

	exec, _ := m["largest_outputs"].([]any)[1].(map[string]any)["turn"].(string)
	var opened bytes.Buffer
	if err := show([]string{statsCodex, "--results", "--turn", exec, "--around", "0"}, &opened); err != nil {
		t.Fatalf("show --turn %q: %v", exec, err)
	}
	if !strings.Contains(opened.String(), "abcd") || strings.Contains(opened.String(), "0123456789") {
		t.Errorf("show did not open the exec output stats named:\n%s", opened.String())
	}

	got := statsText(t, statsCodex, "--provider", "codex")
	for _, line := range []string{
		"tool calls: 2 · failures not recorded",
		"run by those calls: 3 · 2 failed · command 2 (1 failed) · mcp s.t 1 (1 failed)",
		"largest tool outputs (recall show " + statsCodex + " --results --turn <turn> --provider codex):",
		"  exec · 8 chars · 2026-12-02T09:00:04Z · turn " + exec,
	} {
		if !strings.Contains(got, line+"\n") {
			t.Errorf("missing line %q in:\n%s", line, got)
		}
	}

	turn := m["largest_outputs"].([]any)[0].(map[string]any)["turn"].(string)
	var out bytes.Buffer
	if err := show([]string{statsCodex, "--results", "--turn", turn, "--around", "0"}, &out); err != nil {
		t.Fatalf("show --turn %s: %v", turn, err)
	}
	if !strings.Contains(out.String(), "0123456789") {
		t.Errorf("show did not open the Codex output stats named:\n%s", out.String())
	}
}

func TestStatsStaysWithinFifteenLines(t *testing.T) {
	_, root := statsStores(t, schema.AgentCodex)
	codexSession(t, root)
	lines := []string{meta(statsCodex, "")}
	for i := range 9 {
		at := fmt.Sprintf("09:01:%02d.000", i)
		lines = append(lines,
			codexLine(at, "turn_context", fmt.Sprintf(`{"model":"gpt-%d"}`, i)),
			codexLine(at, "response_item", fmt.Sprintf(`{"type":"function_call","call_id":"c%d","name":"tool%d"}`, i, i)),
			codexLine(at, "response_item", fmt.Sprintf(`{"type":"function_call_output","call_id":"c%d","output":"text"}`, i)),
			item(at, fmt.Sprintf(`{"type":"Extension","id":"e%d","kind":"kind%d"}`, i, i)),
			codexLine(at, "compacted", fmt.Sprintf(`{"compaction_response_id":"r%d"}`, i)),
			tokenCount(at, 10, 1, 1, 1, 10))
	}
	writeLines(t, rollout(root, statsCodex), lines...)

	got := statsText(t, statsCodex)
	if n := strings.Count(got, "\n"); n != 15 {
		t.Errorf("%d lines with every section present and every list cut, want 15:\n%s", n, got)
	}
	for _, cut := range []string{"4 more tools", "6 more in --json"} {
		if !strings.Contains(got, cut) {
			t.Errorf("a cut list does not say %q:\n%s", cut, got)
		}
	}
	m := statsJSON(t, statsCodex)
	want(t, m, "compactions.count", `9`)
	if n := len(m["compactions"].(map[string]any)["events"].([]any)); n != 9 {
		t.Errorf("--json carries %d compactions, want all 9", n)
	}
}

func TestStatsReadsARecordOfSeveralMegabytes(t *testing.T) {
	root, _ := statsStores(t, schema.AgentClaudeCode)
	writeLines(t, transcriptPath(root, statsClaude),
		reply(statsClaude, "a1", "2026-12-01T10:00:00.000Z", "m1", usage(1, 2, 3, 4), toolUse("t1", "Read")),
		toolResult(statsClaude, "r1", "2026-12-01T10:00:01.000Z", "t1", strings.Repeat("é", 3<<20), false),
		`{"type":"user","message":{"role":"user","content":"a half-writ`)

	m := statsJSON(t, statsClaude)
	want(t, m, "largest_outputs.0.chars", `3145728`)
	want(t, m, "tool_calls.failed", `0`)
}

func wantCode(t *testing.T, err error, code fperr.Code, mentions ...string) {
	t.Helper()
	var coded *fperr.Error
	if !errors.As(err, &coded) || coded.Code != code {
		t.Fatalf("error = %v, want code %s", err, code)
	}
	for _, s := range mentions {
		if !strings.Contains(coded.Msg, s) {
			t.Errorf("message %q does not mention %q", coded.Msg, s)
		}
	}
}

func TestStatsResolvesAPrefix(t *testing.T) {
	root, _ := statsStores(t, schema.AgentClaudeCode)
	other := "aaaa2222-0000-4000-8000-000000000002"
	for _, id := range []string{statsClaude, other, "bbbb", "bbbb-longer"} {
		writeLines(t, transcriptPath(root, id), reply(id, "a1", "2026-12-01T10:00:00.000Z", "m1", usage(1, 0, 0, 1), `{"type":"text","text":"hi"}`))
	}

	want(t, statsJSON(t, "aaaa1"), "session", `"`+statsClaude+`"`)
	want(t, statsJSON(t, "bbbb"), "session", `"bbbb"`)

	var out bytes.Buffer
	wantCode(t, sessionStats([]string{"aaaa"}, &out), fperr.ArgError, "matches 2 sessions", statsClaude, other)
	wantCode(t, sessionStats(nil, &out), fperr.ArgError)
	if out.Len() != 0 {
		t.Errorf("a refused request printed %q", out.String())
	}
}

func TestStatsSaysATranscriptIsGoneRatherThanPrintingZeros(t *testing.T) {
	root, _ := statsStores(t, schema.AgentClaudeCode)
	claudeSession(t, root)
	var out, errOut bytes.Buffer

	// Before anything is archived, a missing id is only unknown.
	wantCode(t, sessionStats([]string{"cccc"}, &out), fperr.NotFound, "cccc")

	if _, _, err := callFind(t, "build", "--all"); err != nil {
		t.Fatalf("building the archive: %v", err)
	}
	wantCode(t, sessionStats([]string{"cccc"}, &out), fperr.NotFound)

	if err := os.Remove(transcriptPath(root, statsClaude)); err != nil {
		t.Fatal(err)
	}
	if code := run([]string{"stats", "aaaa1111"}, &out, &errOut); code != 3 {
		t.Errorf("exit = %d, want 3", code)
	}
	if !strings.HasSuffix(errOut.String(), "ERROR_CODE=source_vanished\n") || !strings.Contains(errOut.String(), statsClaude) {
		t.Errorf("stderr = %q", errOut.String())
	}
	if out.Len() != 0 {
		t.Errorf("a gone transcript still printed %q", out.String())
	}
}

func TestStatsRefusesATranscriptWithNoReadableRecord(t *testing.T) {
	root, _ := statsStores(t, schema.AgentClaudeCode)
	writeLines(t, transcriptPath(root, statsClaude), `{"type":"user","mess`)
	var out bytes.Buffer
	wantCode(t, sessionStats([]string{statsClaude}, &out), fperr.CorpusUnreadable)
	if out.Len() != 0 {
		t.Errorf("an unreadable transcript still printed %q", out.String())
	}
}

// bothAgents writes one session of each and selects none, so that a child
// process reads both.
func bothAgents(t *testing.T) (codex string) {
	t.Helper()
	claude, codex := t.TempDir(), t.TempDir()
	t.Setenv("CLAUDE_PROJECTS_DIR", claude)
	t.Setenv("CODEX_HOME", codex)
	t.Setenv("RECALL_HOME", t.TempDir())
	claudeSession(t, claude)
	codexSession(t, codex)
	return codex
}

func TestStatsFindsEitherAgentsSessionWithNoProvider(t *testing.T) {
	bothAgents(t)
	for id, agent := range map[string]string{statsClaude: "claude-code", statsCodex: "codex"} {
		got := freshRecall(t, "stats", id, "--json")
		if got.code != 0 || !strings.Contains(got.stdout, `"agent":"`+agent+`"`) {
			t.Errorf("stats %s: exit %d, want the %s session:\n%s%s", id, got.code, agent, got.stdout, got.stderr)
		}
	}
	narrowed := freshRecall(t, "stats", statsCodex, "--provider", "claude-code")
	if !strings.Contains(narrowed.stderr, "ERROR_CODE=not_found") || !strings.Contains(narrowed.stderr, "--provider all") {
		t.Errorf("narrowed to Claude Code: exit %d, want not_found and how to widen:\n%s", narrowed.code, narrowed.stderr)
	}
}

func TestStatsGoesOnWithoutAnAgentItCannotRead(t *testing.T) {
	codex := bothAgents(t)
	missing := func() freshRun { return freshRecall(t, "stats", "cccc") }
	if got := missing(); !strings.Contains(got.stderr, "ERROR_CODE=not_found") {
		t.Fatalf("with every agent read: exit %d, want not_found:\n%s", got.code, got.stderr)
	}

	lockOut(t, filepath.Dir(rollout(codex, statsCodex)), 0)
	got := freshRecall(t, "stats", statsClaude)
	if got.code != 0 || !strings.Contains(got.stdout, statsClaude) ||
		!strings.Contains(got.stderr, "codex sessions were NOT searched") {
		t.Errorf("exit %d, want the Claude Code session and a note naming Codex:\n%s%s", got.code, got.stdout, got.stderr)
	}
	for name, run := range map[string]freshRun{
		"an id nothing matches": missing(),
		"the unread session":    freshRecall(t, "stats", statsCodex),
		"the agent named":       freshRecall(t, "stats", statsClaude, "--provider", "codex"),
	} {
		if run.code != 3 || !strings.Contains(run.stderr, "ERROR_CODE=corpus_unreadable") {
			t.Errorf("%s: exit %d, want 3 and corpus_unreadable:\n%s", name, run.code, run.stderr)
		}
	}
}

func TestStatsReadsTheNewestSessionOfARuCodeThreadThatHasATranscript(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the fake t3 is a sh script")
	}
	claude, codex := statsStores(t, "auto")
	claudeSession(t, claude)
	codexSession(t, codex)
	const gone = "99999999-9999-4999-8999-999999999999"

	// A thread lists its sessions oldest first.
	for name, tc := range map[string]struct {
		ids  []string
		want string
	}{
		"the last listed":              {[]string{statsClaude, statsCodex}, statsCodex},
		"the last listed, reversed":    {[]string{statsCodex, statsClaude}, statsClaude},
		"the newest is gone from here": {[]string{statsCodex, statsClaude, gone}, statsClaude},
	} {
		fakeT3(t, threadJSON(tc.ids...), 0)
		if got := statsJSON(t, threadID)["session"]; got != tc.want {
			t.Errorf("%s: session %v, want %s", name, got, tc.want)
		}
	}

	fakeT3(t, threadJSON(gone), 0)
	var out bytes.Buffer
	wantCode(t, sessionStats([]string{threadID}, &out), fperr.NotFound, "none of its sessions (1)")
	if out.Len() != 0 {
		t.Errorf("a thread with no transcript printed %q", out.String())
	}
}
