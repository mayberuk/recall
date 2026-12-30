package strip

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/mayberuk/recall/internal/fperr"
	"github.com/mayberuk/recall/internal/jsonl"
	"github.com/mayberuk/recall/internal/schema"
	"github.com/mayberuk/recall/internal/stats"
)

// syntheticModel is what Claude Code names a reply it wrote itself, such as an
// API error. No request was made, and its usage is all zeros.
const syntheticModel = "<synthetic>"

// Sessions finds the transcripts <project>/<id>.jsonl whose id starts with
// prefix. One id in two project directories is one session.
func (p *ClaudeCodeProvider) Sessions(prefix string) ([]stats.Session, error) {
	projects, err := p.projects()
	if err != nil {
		return nil, err
	}
	var found sessionSet
	for _, project := range projects {
		entries, err := readDir(project)
		if err != nil {
			return nil, err
		}
		for _, e := range entries {
			if e.IsDir() || !p.IsTranscript(e.Name()) {
				continue
			}
			id := strings.TrimSuffix(e.Name(), ".jsonl")
			if strings.HasPrefix(id, prefix) {
				s := found.get(id)
				s.Files = append(s.Files, filepath.Join(project, e.Name()))
			}
		}
	}
	return found.list, nil
}

// Subagents finds <project>/<id>/subagents/**/agent-*.jsonl in every project,
// since a session that changed directory leaves them behind.
func (p *ClaudeCodeProvider) Subagents(s stats.Session) ([]stats.File, error) {
	projects, err := p.projects()
	if err != nil {
		return nil, err
	}
	var out []stats.File
	for _, project := range projects {
		err := filepath.WalkDir(filepath.Join(project, s.ID, "subagents"), func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				if errors.Is(err, fs.ErrNotExist) {
					return nil
				}
				return fperr.New(fperr.CorpusUnreadable, "cannot read %s: %v", path, err)
			}
			name := d.Name()
			if !d.IsDir() && strings.HasPrefix(name, "agent-") && p.IsTranscript(name) {
				out = append(out, stats.File{Thread: strings.TrimSuffix(name, ".jsonl"), Path: path})
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

// projects is every project directory of every store.
func (p *ClaudeCodeProvider) projects() ([]string, error) {
	root, err := p.Root()
	if err != nil {
		return nil, err
	}
	var out []string
	for _, root := range append([]string{root}, p.ExtraRoots()...) {
		entries, err := readDir(root)
		if err != nil {
			return nil, err
		}
		for _, e := range entries {
			if e.IsDir() {
				out = append(out, filepath.Join(root, e.Name()))
			}
		}
	}
	return out, nil
}

// readDir is os.ReadDir with a missing directory read as an empty one. Any other
// failure is reported, because a count taken over part of a store is wrong.
func readDir(dir string) ([]os.DirEntry, error) {
	entries, err := os.ReadDir(dir)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, fperr.New(fperr.CorpusUnreadable, "cannot read %s: %v", dir, err)
	}
	return entries, nil
}

type sessionSet struct {
	list []stats.Session
	at   map[string]int
}

func (s *sessionSet) get(id string) *stats.Session {
	i, ok := s.at[id]
	if !ok {
		if s.at == nil {
			s.at = map[string]int{}
		}
		i = len(s.list)
		s.at[id] = i
		s.list = append(s.list, stats.Session{ID: id})
	}
	return &s.list[i]
}

// Stats reads one Claude Code record. Only user, assistant and system records
// are counted: api-request-blob records carry copies of the same tool blocks.
func (p *ClaudeCodeProvider) Stats(rec jsonl.Record, thread string, c *stats.Collector) {
	h := rec.Header()
	// A sidechain record is a subagent's even when the session's own file holds it.
	if thread == "" && h.IsSidechain {
		thread = "agent-" + h.AgentID
	}
	main := thread == ""
	if main {
		c.Stamp(h.Timestamp)
	} else {
		c.Subagent(thread)
	}

	switch h.Type {
	case roleAssistant:
		if model := rec.Get("message.model").String(); model != syntheticModel {
			if main {
				c.Model(model)
			}
			id := rec.Get("message.id").String()
			if id == "" {
				id = h.UUID
			}
			c.Request(thread, id, claudeTokens(rec.Get("message.usage")))
		}
		if main {
			eachBlock(rec, "tool_use", func(base string) {
				c.Call(rec.Get(base+"id").String(), rec.Get(base+"name").String())
			})
		}
	case roleUser:
		if !main {
			return
		}
		eachBlock(rec, "tool_result", func(base string) {
			failed := rec.Get(base + "is_error").Bool()
			c.Result(stats.Result{
				CallID: rec.Get(base + "tool_use_id").String(),
				Time:   h.Timestamp,
				Chars:  textChars(rec.Get(base + "content")),
				Failed: &failed,
				Turn:   func() string { return resultTurn(New().Strip(rec)) },
			})
		})
	case "system":
		if main && rec.Get("subtype").String() == "compact_boundary" {
			c.Compaction(h.UUID, stats.Compaction{
				Time:          h.Timestamp,
				ContextBefore: number(rec.Get("compactMetadata.preTokens")),
			})
		}
	}
}

func eachBlock(rec jsonl.Record, typ string, each func(base string)) {
	for i := range int(rec.Get("message.content.#").Int()) {
		base := "message.content." + strconv.Itoa(i) + "."
		if rec.Get(base+"type").String() == typ {
			each(base)
		}
	}
}

func claudeTokens(u jsonl.Value) stats.Tokens {
	return stats.Tokens{
		Input:      number(u.Get("input_tokens")),
		CacheRead:  number(u.Get("cache_read_input_tokens")),
		CacheWrite: number(u.Get("cache_creation_input_tokens")),
		Output:     number(u.Get("output_tokens")),
	}
}

// number is nil for a field that is absent or null.
func number(v jsonl.Value) *int64 {
	if !v.Exists() || v.Raw() == "null" {
		return nil
	}
	n := v.Int()
	return &n
}

// textChars counts the characters of a tool result, which is a string or a list
// of blocks. Images and references hold no text.
func textChars(content jsonl.Value) int {
	if !content.IsArray() {
		return utf8.RuneCountInString(content.String())
	}
	n := 0
	for _, b := range content.Array() {
		n += utf8.RuneCountInString(b.Get("text").String())
	}
	return n
}

// resultTurn is the id of the tool-output turn the decoder makes of a record.
// Asking the decoder keeps this in step with what the archive holds.
func resultTurn(turns []schema.Turn, _ bool) string {
	for _, t := range turns {
		if t.Tier == schema.TierResult {
			return t.UUID
		}
	}
	return ""
}
