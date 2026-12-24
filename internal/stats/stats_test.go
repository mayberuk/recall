package stats

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/mayberuk/recall/internal/fperr"
	"github.com/mayberuk/recall/internal/jsonl"
	"github.com/mayberuk/recall/internal/schema"
)

func ptr(n int64) *int64 { return &n }

func is(t *testing.T, what string, v any, want string) {
	t.Helper()
	got, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != want {
		t.Errorf("%s = %s, want %s", what, got, want)
	}
}

func TestARequestCountsOnceAndStaysWithTheThreadThatMadeIt(t *testing.T) {
	c := NewCollector()
	c.Request("", "m1", Tokens{Input: ptr(1), Output: ptr(2)})
	c.Request("", "m1", Tokens{Input: ptr(1), Output: ptr(9)})
	// A subagent repeating the parent's request neither adds to it nor takes it.
	c.Subagent("a")
	c.Request("a", "m1", Tokens{Input: ptr(100)})
	c.Request("a", "m2", Tokens{Input: ptr(5)})
	// The control: a second id is a second request.
	c.Request("", "m3", Tokens{Input: ptr(10)})
	// A record that says nothing about cost changes nothing.
	c.Request("", "m4", Tokens{})

	r := c.Report("s", schema.AgentClaudeCode)
	is(t, "tokens", r.Tokens, `{"input":11,"cache_read":null,"cache_write":null,"output":9}`)
	is(t, "subagents", r.Subagents, `{"count":1,"tokens":{"input":5,"cache_read":null,"cache_write":null,"output":null}}`)
}

func TestASubagentWithNoUsageIsCountedAndItsTokensAreNotRecorded(t *testing.T) {
	c := NewCollector()
	c.Subagent("a")
	is(t, "subagents", c.Report("s", schema.AgentClaudeCode).Subagents,
		`{"count":1,"tokens":{"input":null,"cache_read":null,"cache_write":null,"output":null}}`)
}

func TestCallsOutputsAndActions(t *testing.T) {
	yes, no := true, false
	c := NewCollector()
	for _, id := range []string{"c1", "c2", "c3", "c4"} {
		c.Call(id, "Bash")
	}
	c.Call("c1", "Other")
	c.Result(Result{CallID: "c1", Chars: 5, Time: "2", Failed: &yes})
	// Only the first result of a call counts.
	c.Result(Result{CallID: "c1", Chars: 500, Time: "3", Failed: &no})
	c.Result(Result{CallID: "c2", Chars: 7, Time: "2", Failed: &no})
	// A result with no error mark takes the outcome of the action sharing its id.
	c.Result(Result{CallID: "c3", Chars: 7, Time: "1"})
	c.Action("c3", "mcp s.t", &yes)
	c.Result(Result{CallID: "c4", Chars: 6, Time: "4", Tool: "ignored, the call names it"})
	c.Result(Result{CallID: "orphan", Chars: 1, Time: "5", Tool: "named by the record"})
	c.Result(Result{CallID: "empty", Chars: 0, Time: "0"})

	r := c.Report("s", schema.AgentCodex)
	is(t, "calls", r.ToolCalls, `{"total":4,"failed":2,"no_outcome":1,"tools":[{"name":"Bash","calls":4,"failed":2,"no_outcome":1}]}`)
	if r.InnerActions != nil {
		t.Errorf("an action that is a call was counted again: %+v", r.InnerActions)
	}
	// Largest first, the older of two equals first, and three at most.
	is(t, "outputs", r.LargestOutputs, `[{"tool":"Bash","chars":7,"time":"1","call_id":"c3"},`+
		`{"tool":"Bash","chars":7,"time":"2","call_id":"c2"},{"tool":"Bash","chars":6,"time":"4","call_id":"c4"}]`)
}

func TestToolsAreOrderedByUseThenName(t *testing.T) {
	c := NewCollector()
	for id, name := range map[string]string{"1": "b", "2": "c", "3": "c", "4": "a"} {
		c.Call(id, name)
	}
	var names []string
	for _, tool := range c.Report("s", schema.AgentClaudeCode).ToolCalls.Tools {
		names = append(names, tool.Name)
	}
	is(t, "order", names, `["c","a","b"]`)
}

func TestSpanModelsContextAndCompactions(t *testing.T) {
	c := NewCollector()
	for _, ts := range []string{"2026-01-01T10:00:05Z", "not a time", "2026-01-01T10:00:00Z", "2026-01-01T10:01:00Z"} {
		c.Stamp(ts)
	}
	for _, m := range []string{"b", "", "a", "b"} {
		c.Model(m)
	}
	c.Context(10)
	c.Context(3)
	c.Request("", "m", Tokens{Input: ptr(1), CacheRead: ptr(2), CacheWrite: ptr(3)})
	c.Compaction("k2", Compaction{Time: "2"})
	c.Compaction("k1", Compaction{Time: "1", ContextBefore: ptr(8)})
	c.Compaction("k1", Compaction{Time: "9"})

	r := c.Report("s", schema.AgentClaudeCode)
	is(t, "duration", r.DurationSeconds, `60`)
	is(t, "started", r.Started, `"2026-01-01T10:00:00Z"`)
	is(t, "models", r.Models, `["b","a"]`)
	is(t, "context", r.LargestContext, `10`)
	is(t, "compactions", r.Compactions, `{"count":2,"events":[{"time":"1","context_before":8},{"time":"2","context_before":null}]}`)
}

func TestARunningTotalOutranksTheSumOfRequests(t *testing.T) {
	c := NewCollector()
	c.Request("", "m", Tokens{Input: ptr(1)})
	c.Total("", Tokens{Input: ptr(40)})
	c.Total("", Tokens{Input: ptr(70)})
	c.Total("", Tokens{})
	is(t, "tokens", c.Report("s", schema.AgentCodex).Tokens, `{"input":70,"cache_read":null,"cache_write":null,"output":null}`)
}

// source reads the record's "n" field as the tokens of a request named for it.
type source struct {
	subs []File
	err  error
}

func (s source) Sessions(string) ([]Session, error) { return nil, nil }
func (s source) Subagents(Session) ([]File, error)  { return s.subs, s.err }
func (s source) Stats(rec jsonl.Record, thread string, c *Collector) {
	if thread != "" {
		c.Subagent(thread)
	}
	n := rec.Get("n").Int()
	c.Request(thread, thread+rec.Get("n").String(), Tokens{Input: &n})
}

func TestReadStreamsTheSessionThenItsSubagents(t *testing.T) {
	dir := t.TempDir()
	file := func(name, body string) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	main := file("main", "{\"n\":2}\n{\"n\":3}\n{\"n\":")
	sub := file("sub", "{\"n\":7}\n")

	r, err := Read(source{subs: []File{{Thread: "a", Path: sub}}}, Session{ID: "s", Files: []string{main}}, schema.AgentClaudeCode)
	if err != nil {
		t.Fatal(err)
	}
	is(t, "session", r.Session, `"s"`)
	is(t, "input", r.Tokens.Input, `5`)
	is(t, "subagent input", r.Subagents.Tokens.Input, `7`)

	boom := errors.New("boom")
	for _, tc := range []struct {
		name string
		src  source
		s    Session
		code fperr.Code
	}{
		{"nothing readable", source{}, Session{Files: []string{file("bad", "{\"half")}}, fperr.CorpusUnreadable},
		{"compressed only", source{}, Session{Compressed: []string{"x.zst"}}, fperr.CorpusUnreadable},
		{"gone", source{}, Session{Files: []string{filepath.Join(dir, "gone")}}, fperr.SourceVanished},
		{"a subagent gone", source{subs: []File{{Thread: "a", Path: filepath.Join(dir, "gone")}}}, Session{Files: []string{main}}, fperr.SourceVanished},
	} {
		_, err := Read(tc.src, tc.s, schema.AgentClaudeCode)
		var coded *fperr.Error
		if !errors.As(err, &coded) || coded.Code != tc.code {
			t.Errorf("%s: error = %v, want code %s", tc.name, err, tc.code)
		}
	}
	if _, err := Read(source{err: boom}, Session{Files: []string{main}}, schema.AgentClaudeCode); !errors.Is(err, boom) {
		t.Errorf("a failed subagent listing was swallowed: %v", err)
	}
}
