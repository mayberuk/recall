package strip

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/mayberuk/recall/internal/fperr"
	"github.com/mayberuk/recall/internal/jsonl"
	"github.com/mayberuk/recall/internal/schema"
	"github.com/mayberuk/recall/internal/stats"
)

func put(t *testing.T, path, body string) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func collect(t *testing.T, src stats.Source, thread string, lines ...string) stats.Report {
	t.Helper()
	c := stats.NewCollector()
	for i, line := range lines {
		rec, ok := jsonl.Parse(jsonl.Line{Offset: int64(i * 1000), Bytes: []byte(line)})
		if !ok {
			t.Fatalf("fixture line does not parse: %s", line)
		}
		src.Stats(rec, thread, c)
	}
	return c.Report("s", schema.AgentClaudeCode)
}

func same(t *testing.T, what string, v any, want string) {
	t.Helper()
	got, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != want {
		t.Errorf("%s = %s, want %s", what, got, want)
	}
}

func ids(sessions []stats.Session) []string {
	var out []string
	for _, s := range sessions {
		out = append(out, s.ID)
	}
	slices.Sort(out)
	return out
}

func TestClaudeSessionsAndSubagentsAreFoundAcrossProjects(t *testing.T) {
	root := t.TempDir()
	t.Setenv("CLAUDE_PROJECTS_DIR", root)
	put(t, filepath.Join(root, "p1", "abc.jsonl"), "{}")
	put(t, filepath.Join(root, "p2", "abc.jsonl"), "{}")
	put(t, filepath.Join(root, "p2", "abd.jsonl"), "{}")
	put(t, filepath.Join(root, "p2", "zzz.jsonl"), "{}")
	put(t, filepath.Join(root, "p2", "ab.txt"), "")
	put(t, filepath.Join(root, "stray.jsonl"), "{}")
	// The session moved, and its subagents stayed where it started.
	put(t, filepath.Join(root, "p3", "abc", "subagents", "agent-1.jsonl"), "{}")
	put(t, filepath.Join(root, "p3", "abc", "subagents", "nested", "agent-2.jsonl"), "{}")
	put(t, filepath.Join(root, "p3", "abc", "subagents", "agent-1.meta.json"), "{}")
	put(t, filepath.Join(root, "p3", "abc", "subagents", "journal.jsonl"), "{}")

	p := ClaudeCode()
	found, err := p.Sessions("ab")
	if err != nil {
		t.Fatal(err)
	}
	same(t, "ids", ids(found), `["abc","abd"]`)
	for _, s := range found {
		want := map[string]int{"abc": 2, "abd": 1}[s.ID]
		if len(s.Files) != want {
			t.Errorf("%s has %d files, want %d", s.ID, len(s.Files), want)
		}
	}

	subs, err := p.Subagents(stats.Session{ID: "abc"})
	if err != nil {
		t.Fatal(err)
	}
	var threads []string
	for _, f := range subs {
		threads = append(threads, f.Thread)
	}
	slices.Sort(threads)
	same(t, "threads", threads, `["agent-1","agent-2"]`)

	// A store that is not there holds no session, which is not a failure.
	t.Setenv("CLAUDE_PROJECTS_DIR", filepath.Join(root, "none"))
	if found, err := p.Sessions(""); err != nil || len(found) != 0 {
		t.Errorf("missing store: %v, %v", found, err)
	}
}

func TestAStoreThatCannotBeReadIsReported(t *testing.T) {
	notADir := put(t, filepath.Join(t.TempDir(), "file"), "")
	t.Setenv("CLAUDE_PROJECTS_DIR", notADir)
	t.Setenv("CODEX_HOME", notADir)
	for name, src := range map[string]stats.Source{"claude": ClaudeCode(), "codex": Codex()} {
		_, listErr := src.Sessions("")
		_, subErr := src.Subagents(stats.Session{ID: "a"})
		for _, err := range []error{listErr, subErr} {
			var coded *fperr.Error
			if !errors.As(err, &coded) || coded.Code != fperr.CorpusUnreadable {
				t.Errorf("%s: error = %v, want %s", name, err, fperr.CorpusUnreadable)
			}
		}
	}
}

func TestCodexSessionsNameCompressedAndForkedRollouts(t *testing.T) {
	root := t.TempDir()
	t.Setenv("CODEX_HOME", root)
	const (
		plain  = "019b0000-0000-7000-8000-00000000000a"
		packed = "019b0000-0000-7000-8000-00000000000b"
		forked = "019b0000-0000-7000-8000-00000000000c"
		second = "019b0000-0000-7000-8000-00000000000d"
	)
	dir := filepath.Join(root, "sessions", "2026")
	name := func(id, ext string) string { return filepath.Join(dir, "rollout-2026-01-01T00-00-00-"+id+ext) }
	put(t, name(plain, ".jsonl"), "")
	put(t, name(packed, ".jsonl.zst"), "")
	put(t, name(forked+"_"+second, ".jsonl"), `{"type":"session_meta","payload":{"id":"`+second+`"}}`)
	put(t, filepath.Join(dir, "notes.jsonl"), "")

	found, err := Codex().Sessions("019b")
	if err != nil {
		t.Fatal(err)
	}
	same(t, "ids", ids(found), `["`+plain+`","`+packed+`","`+second+`"]`)
	for _, s := range found {
		if (s.ID == packed) != (len(s.Compressed) == 1 && len(s.Files) == 0) {
			t.Errorf("%s: files %v, compressed %v", s.ID, s.Files, s.Compressed)
		}
	}
}

func TestCodexSubagentsFollowTheParentChain(t *testing.T) {
	root := t.TempDir()
	t.Setenv("CODEX_HOME", root)
	rollout := func(name, first string) {
		put(t, filepath.Join(root, "sessions", "rollout-"+name+".jsonl"), first+"\n")
	}
	meta := func(id, parent string) string {
		return `{"type":"session_meta","payload":{"id":"` + id + `","parent_thread_id":"` + parent + `"}}`
	}
	rollout("child", meta("c", "p"))
	rollout("grandchild", `{"type":"session_meta","payload":{"id":"g","source":{"subagent":{"thread_spawn":{"parent_thread_id":"c"}}}}}`)
	rollout("other", meta("o", "q"))
	// A parent chain that loops back must still end.
	rollout("loop", meta("p", "g"))
	rollout("empty", "")
	rollout("torn", `{"type":"session_`)
	rollout("headless", `{"type":"turn_context","payload":{}}`)

	subs, err := Codex().Subagents(stats.Session{ID: "p"})
	if err != nil {
		t.Fatal(err)
	}
	var threads []string
	for _, f := range subs {
		threads = append(threads, f.Thread)
	}
	same(t, "threads", threads, `["c","g","p"]`)
}

func TestClaudeRecordsAreCountedByTheirOwnMarks(t *testing.T) {
	r := collect(t, ClaudeCode(), "",
		`{"type":"assistant","uuid":"a","message":{"model":"m","usage":{"input_tokens":3,"cache_read_input_tokens":null},"content":[{"type":"tool_use","id":"t","name":"Read"}]}}`,
		`{"type":"user","uuid":"u","timestamp":"2026-01-01T00:00:00Z","message":{"content":[{"type":"tool_result","tool_use_id":"t","content":[{"type":"text","text":"né"},{"type":"image","source":{}}]}]}}`,
		`{"type":"system","subtype":"compact_boundary","uuid":"c","compactMetadata":{}}`,
		// A subagent's records in the session's own file.
		`{"type":"assistant","uuid":"s","isSidechain":true,"agentId":"x","message":{"id":"sm","usage":{"input_tokens":9},"content":[{"type":"tool_use","id":"st","name":"Grep"}]}}`,
		`{"type":"user","uuid":"v","isSidechain":true,"agentId":"x","message":{"content":[{"type":"tool_result","tool_use_id":"st","content":"found"}]}}`)

	same(t, "tokens", r.Tokens, `{"input":3,"cache_read":null,"cache_write":null,"output":null}`)
	same(t, "calls", r.ToolCalls.Total, `1`)
	same(t, "outputs", r.LargestOutputs, `[{"tool":"Read","chars":2,"time":"2026-01-01T00:00:00Z","turn":"u","call_id":"t"}]`)
	same(t, "compactions", r.Compactions.Events, `[{"context_before":null}]`)
	same(t, "subagents", r.Subagents, `{"count":1,"tokens":{"input":9,"cache_read":null,"cache_write":null,"output":null}}`)
}

func TestCodexRecordsAreCountedByTheirOwnMarks(t *testing.T) {
	r := collect(t, Codex(), "",
		`{"type":"response_item","payload":{"type":"function_call","name":"a"}}`,
		`{"type":"response_item","payload":{"type":"function_call","name":"b"}}`,
		`{"type":"response_item","payload":{"type":"message","role":"user"}}`,
		`{"type":"response_item","payload":{"type":"function_call_output","call_id":"x","name":"c","output":"hi"}}`,
		`{"type":"event_msg","payload":{"type":"token_count","info":null}}`,
		`{"type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":10,"output_tokens":1}}}}`,
		`{"type":"event_msg","payload":{"type":"item_completed","item":{"type":"FileChange","id":"f","status":"declined"}}}`,
		`{"type":"event_msg","payload":{"type":"item_completed","item":{"type":"McpToolCall","id":"m","server":"s","tool":"t","status":"completed","result":{"isError":true}}}}`,
		`{"type":"event_msg","payload":{"type":"item_completed","item":{"type":"Reasoning","id":"r"}}}`,
		// Usage of another request than the compacting one says nothing about the size.
		`{"type":"compacted","timestamp":"1","payload":{"compaction_response_id":"k","latest_token_usage_record":{"response_id":"other","usage":{"input_tokens":5}}}}`,
		`{"type":"compacted","timestamp":"2","payload":{}}`,
		`{"payload":{}}`)

	same(t, "calls", r.ToolCalls.Total, `2`)
	same(t, "tokens", r.Tokens, `{"input":10,"cache_read":null,"cache_write":null,"output":1}`)
	same(t, "context", r.LargestContext, `null`)
	same(t, "compactions", r.Compactions.Events, `[{"time":"1","context_before":null},{"time":"2","context_before":null}]`)
	// A declined edit neither failed nor passed; an MCP error result failed.
	same(t, "actions", r.InnerActions, `{"total":2,"failed":1,"no_outcome":1,"tools":[{"name":"file change","calls":1,"failed":null,"no_outcome":1},{"name":"mcp s.t","calls":1,"failed":1,"no_outcome":0}]}`)
	if o := r.LargestOutputs; len(o) != 1 || o[0].Tool != "c" || !strings.HasPrefix(o[0].Turn, "3000-") {
		t.Errorf("largest = %+v, want c's output named by the turn at offset 3000", o)
	}
}

func TestACodexSubagentFileGivesOnlyItsTokens(t *testing.T) {
	r := collect(t, Codex(), "child",
		`{"type":"turn_context","timestamp":"2026-01-01T00:00:00Z","payload":{"model":"m"}}`,
		`{"type":"response_item","payload":{"type":"function_call","call_id":"c","name":"a"}}`,
		`{"type":"event_msg","payload":{"type":"item_completed","item":{"type":"FileChange","id":"f"}}}`,
		`{"type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":4},"last_token_usage":{"input_tokens":4}}}}`,
		`{"type":"compacted","payload":{}}`)

	same(t, "subagents", r.Subagents, `{"count":1,"tokens":{"input":4,"cache_read":null,"cache_write":null,"output":null}}`)
	if r.ToolCalls.Total != 0 || r.InnerActions != nil || r.Models != nil || r.Started != nil ||
		r.LargestContext != nil || r.Compactions.Count != 0 || r.Tokens.Recorded() {
		t.Errorf("a subagent's records reached the session's own figures: %+v", r)
	}
}
