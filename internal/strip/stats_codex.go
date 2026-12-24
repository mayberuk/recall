package strip

import (
	"bufio"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"github.com/mayberuk/recall/internal/fperr"
	"github.com/mayberuk/recall/internal/jsonl"
	"github.com/mayberuk/recall/internal/stats"
)

// Sessions finds the rollouts whose thread id starts with prefix.
func (p *CodexProvider) Sessions(prefix string) ([]stats.Session, error) {
	var found sessionSet
	err := p.rollouts(func(path, base string) error {
		plain := strings.TrimSuffix(base, ".zst")
		id := threadIDFromName(plain)
		// A forked rollout's name carries two ids, and only the file says which is
		// its own.
		if strings.Contains(plain, "_") && plain == base {
			if meta, ok := rolloutMeta(path); ok && meta.id != "" {
				id = meta.id
			}
		}
		if id == "" || !strings.HasPrefix(id, prefix) {
			return nil
		}
		s := found.get(id)
		if plain == base {
			s.Files = append(s.Files, path)
		} else {
			s.Compressed = append(s.Compressed, path)
		}
		return nil
	})
	return found.list, err
}

// Subagents finds the rollouts spawned by s, and theirs. A rollout names its
// parent only in its own first line, so every one is opened.
func (p *CodexProvider) Subagents(s stats.Session) ([]stats.File, error) {
	children := map[string][]stats.File{}
	err := p.rollouts(func(path, base string) error {
		if !strings.HasSuffix(base, ".jsonl") {
			return nil
		}
		if meta, ok := rolloutMeta(path); ok && meta.parent != "" {
			children[meta.parent] = append(children[meta.parent], stats.File{Thread: meta.id, Path: path})
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	var out []stats.File
	seen := map[string]bool{s.ID: true}
	for queue := []string{s.ID}; len(queue) > 0; queue = queue[1:] {
		for _, f := range children[queue[0]] {
			out = append(out, f)
			if !seen[f.Thread] {
				seen[f.Thread] = true
				queue = append(queue, f.Thread)
			}
		}
	}
	return out, nil
}

func (p *CodexProvider) rollouts(each func(path, base string) error) error {
	root, err := p.Root()
	if err != nil {
		return err
	}
	return filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			return fperr.New(fperr.CorpusUnreadable, "cannot read %s: %v", path, err)
		}
		base := d.Name()
		if d.IsDir() || !strings.HasPrefix(base, rolloutPrefix) ||
			!(strings.HasSuffix(base, ".jsonl") || strings.HasSuffix(base, ".jsonl.zst")) {
			return nil
		}
		return each(path, base)
	})
}

type codexMeta struct{ id, parent string }

// rolloutMeta reads a rollout's first line. jsonl.Reader is not used: it fills a
// megabyte per file, and every rollout in the store is opened here.
func rolloutMeta(path string) (codexMeta, bool) {
	f, err := os.Open(path)
	if err != nil {
		return codexMeta{}, false
	}
	defer func() { _ = f.Close() }()
	line, err := bufio.NewReader(f).ReadBytes('\n')
	if err != nil && err != io.EOF {
		return codexMeta{}, false
	}
	rec, ok := jsonl.Parse(jsonl.Line{Bytes: line})
	if !ok {
		return codexMeta{}, false
	}
	typ, payload, _ := rec.CodexEnvelope()
	if typ != codexSessionMeta {
		return codexMeta{}, false
	}
	parent := payload.Get("parent_thread_id").String()
	if parent == "" {
		parent = payload.Get("source.subagent.thread_spawn.parent_thread_id").String()
	}
	return codexMeta{id: payload.Get("id").String(), parent: parent}, true
}

// Stats reads one rollout record. A call and its output are response items. How
// a command, edit or MCP call ended is said only by the item_completed event.
func (p *CodexProvider) Stats(rec jsonl.Record, thread string, c *stats.Collector) {
	typ, payload, ok := rec.CodexEnvelope()
	if !ok {
		return
	}
	main := thread == ""
	at := rec.Get("timestamp").String()
	if main {
		c.Stamp(at)
	} else {
		c.Subagent(thread)
	}

	switch typ {
	case "turn_context":
		if main {
			c.Model(payload.Get("model").String())
		}
	case codexResponseItem:
		if !main {
			return
		}
		switch payload.Get("type").String() {
		case codexFunctionCall, codexCustomToolCall:
			c.Call(codexCallID(rec, payload), payload.Get("name").String())
		case codexFunctionCallOutput, codexCustomToolOutput:
			id := codexCallID(rec, payload)
			chars := textChars(payload.Get("output"))
			if payload.Get("type").String() == codexCustomToolOutput {
				chars = utf8.RuneCountInString(codexCustomOutput(payload))
			}
			c.Result(stats.Result{
				CallID: id,
				Tool:   payload.Get("name").String(),
				Time:   at,
				Chars:  chars,
				Turn:   func() string { return resultTurn(Codex().Decoder("").Turns(rec)) },
			})
		}
	case codexEventMsg:
		switch payload.Get("type").String() {
		case "token_count":
			c.Total(thread, codexTokens(payload.Get("info.total_token_usage")))
			if n := number(payload.Get("info.last_token_usage.input_tokens")); main && n != nil {
				c.Context(*n)
			}
		case "item_completed":
			if main {
				codexAction(payload.Get("item"), c)
			}
		}
	case codexCompacted:
		if !main {
			return
		}
		key := payload.Get("compaction_response_id").String()
		ev := stats.Compaction{Time: at}
		// The usage is the compacting request's own, so its input is the context
		// that was summarised. token_count never reports that request.
		if usage := payload.Get("latest_token_usage_record"); key != "" && usage.Get("response_id").String() == key {
			if ev.ContextBefore = number(usage.Get("usage.input_tokens")); ev.ContextBefore != nil {
				c.Context(*ev.ContextBefore)
			}
		}
		if key == "" {
			key = at
		}
		c.Compaction(key, ev)
	}
}

// codexCallID gives a record with no call_id one of its own, so that two such
// records are not counted as one call.
func codexCallID(rec jsonl.Record, payload jsonl.Value) string {
	if id := payload.Get("call_id").String(); id != "" {
		return id
	}
	return codexUUID(rec)
}

// codexTokens takes the cached and stored tokens out of input_tokens, which
// counts them, so that input means the same for every agent.
func codexTokens(u jsonl.Value) stats.Tokens {
	t := stats.Tokens{
		Input:      number(u.Get("input_tokens")),
		CacheRead:  number(u.Get("cached_input_tokens")),
		CacheWrite: number(u.Get("cache_write_input_tokens")),
		Output:     number(u.Get("output_tokens")),
	}
	if t.Input != nil {
		for _, part := range []*int64{t.CacheRead, t.CacheWrite} {
			if part != nil {
				*t.Input -= *part
			}
		}
	}
	return t
}

func codexAction(item jsonl.Value, c *stats.Collector) {
	var name string
	switch item.Get("type").String() {
	case "CommandExecution":
		name = "command"
	case "FileChange":
		name = "file change"
	case "McpToolCall":
		name = "mcp " + item.Get("server").String() + "." + item.Get("tool").String()
	case "Extension":
		name = item.Get("kind").String()
	default:
		return
	}
	var failed *bool
	switch status := item.Get("status").String(); {
	case status == "failed" || item.Get("result.isError").Bool():
		failed = new(bool)
		*failed = true
	case status == "completed":
		failed = new(bool)
	}
	c.Action(item.Get("id").String(), name, failed)
}
