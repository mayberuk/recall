// Package stats counts what a session's transcript records about how the session
// behaved. It knows no record format: internal/strip decodes each agent's and
// feeds a Collector.
//
// A figure the transcript does not hold stays nil from here to the output, so
// that no form can print it as zero.
package stats

import (
	"cmp"
	"slices"
	"strings"
	"time"

	"github.com/mayberuk/recall/internal/schema"
)

// Largest is how many of the biggest tool outputs a report names.
const Largest = 3

// Tokens is what requests cost. Input leaves out what the cache served or stored.
type Tokens struct {
	Input      *int64 `json:"input"`
	CacheRead  *int64 `json:"cache_read"`
	CacheWrite *int64 `json:"cache_write"`
	Output     *int64 `json:"output"`
}

// Recorded reports whether any of the four figures is known.
func (t Tokens) Recorded() bool {
	return t.Input != nil || t.CacheRead != nil || t.CacheWrite != nil || t.Output != nil
}

func (t *Tokens) add(o Tokens) {
	t.Input = sum(t.Input, o.Input)
	t.CacheRead = sum(t.CacheRead, o.CacheRead)
	t.CacheWrite = sum(t.CacheWrite, o.CacheWrite)
	t.Output = sum(t.Output, o.Output)
}

// context is the prompt one request carried, cached or not.
func (t Tokens) context() *int64 { return sum(sum(t.Input, t.CacheRead), t.CacheWrite) }

func sum(a, b *int64) *int64 {
	switch {
	case b == nil:
		return a
	case a == nil:
		n := *b
		return &n
	}
	n := *a + *b
	return &n
}

// Report is one session's answer.
type Report struct {
	Session         string       `json:"session"`
	Agent           schema.Agent `json:"agent"`
	Started         *time.Time   `json:"started"`
	Ended           *time.Time   `json:"ended"`
	DurationSeconds *int64       `json:"duration_seconds"`
	Models          []string     `json:"models"`
	ToolCalls       Calls        `json:"tool_calls"`

	// InnerActions is what ran under the model's calls without being one of them:
	// Codex records the commands, edits and MCP calls of a script it ran, and only
	// those records say whether each failed.
	InnerActions *Calls `json:"inner_actions,omitempty"`

	LargestOutputs []Output    `json:"largest_outputs"`
	Tokens         Tokens      `json:"tokens"`
	LargestContext *int64      `json:"largest_context"`
	Compactions    Compactions `json:"compactions"`
	Subagents      *Subagents  `json:"subagents,omitempty"`
}

// Calls counts tool calls. Failed is nil when no call has a recorded outcome, and
// NoOutcome counts those that have none.
type Calls struct {
	Total     int    `json:"total"`
	Failed    *int   `json:"failed"`
	NoOutcome int    `json:"no_outcome"`
	Tools     []Tool `json:"tools"`
}

// Tool is one tool's share of Calls, under the same rules.
type Tool struct {
	Name      string `json:"name"`
	Calls     int    `json:"calls"`
	Failed    *int   `json:"failed"`
	NoOutcome int    `json:"no_outcome"`
}

// Output is one tool result. Turn is what `recall show --turn` takes, empty when
// recall archives no turn for the record.
type Output struct {
	Tool   string `json:"tool,omitempty"`
	Chars  int    `json:"chars"`
	Time   string `json:"time,omitempty"`
	Turn   string `json:"turn,omitempty"`
	CallID string `json:"call_id,omitempty"`
}

// Compactions is every time the context was summarised away, oldest first.
type Compactions struct {
	Count  int          `json:"count"`
	Events []Compaction `json:"events"`
}

// Compaction is one of them.
type Compaction struct {
	Time          string `json:"time,omitempty"`
	ContextBefore *int64 `json:"context_before"`
}

// Subagents is the delegated work, whose tokens are in no other figure.
type Subagents struct {
	Count  int    `json:"count"`
	Tokens Tokens `json:"tokens"`
}

// Result is one tool result as a decoder read it.
type Result struct {
	CallID string
	// Tool names the tool when no call record does.
	Tool  string
	Time  string
	Chars int
	// Failed is nil when the record carries no error mark either way.
	Failed *bool
	// Turn is asked only for a result large enough to be named, while the record
	// it reads is still the current one.
	Turn func() string
}

type request struct {
	thread string
	tokens Tokens
}

type call struct {
	name   string
	failed *bool
}

// Collector gathers one session. A thread is "" for the session's own and any
// other string for one subagent. It keeps a few words per call and per request,
// and no text of either.
type Collector struct {
	first, last time.Time
	models      []string
	requests    map[string]*request
	calls       map[string]*call
	results     map[string]*bool
	actions     map[string]*call
	largest     []Output
	compactions map[string]Compaction
	context     *int64
	totals      map[string]Tokens
	subagents   map[string]bool
}

// NewCollector returns one that has seen nothing.
func NewCollector() *Collector {
	return &Collector{
		requests:    map[string]*request{},
		calls:       map[string]*call{},
		results:     map[string]*bool{},
		actions:     map[string]*call{},
		compactions: map[string]Compaction{},
		totals:      map[string]Tokens{},
		subagents:   map[string]bool{},
	}
}

// Stamp widens the session's span to include a record of its own thread.
func (c *Collector) Stamp(ts string) {
	at, err := time.Parse(time.RFC3339Nano, ts)
	if err != nil {
		return
	}
	at = at.UTC()
	if c.first.IsZero() || at.Before(c.first) {
		c.first = at
	}
	if at.After(c.last) {
		c.last = at
	}
}

// Model notes a model the session's own thread ran on.
func (c *Collector) Model(name string) {
	if name != "" && !slices.Contains(c.models, name) {
		c.models = append(c.models, name)
	}
}

// Request records one request's usage. A repeat of an id replaces what it said,
// and a subagent repeating the parent's request does not take it over, so the
// session's own transcript has to be read first.
func (c *Collector) Request(thread, id string, t Tokens) {
	if !t.Recorded() {
		return
	}
	if r := c.requests[id]; r != nil {
		if r.thread == thread {
			r.tokens = t
		}
		return
	}
	c.requests[id] = &request{thread: thread, tokens: t}
}

// Total records a thread's running total, which outranks any sum of requests.
func (c *Collector) Total(thread string, t Tokens) {
	if t.Recorded() {
		c.totals[thread] = t
	}
}

// Context notes the prompt size of one request of the session's own thread.
func (c *Collector) Context(n int64) {
	if c.context == nil || n > *c.context {
		c.context = &n
	}
}

// Call records a tool call, once per id.
func (c *Collector) Call(id, name string) {
	if c.calls[id] == nil {
		c.calls[id] = &call{name: name}
	}
}

// Result records a tool result, once per call id.
func (c *Collector) Result(r Result) {
	if _, seen := c.results[r.CallID]; seen {
		return
	}
	c.results[r.CallID] = r.Failed

	o := Output{Tool: r.Tool, Chars: r.Chars, Time: r.Time, CallID: r.CallID}
	at, _ := slices.BinarySearchFunc(c.largest, o, bySize)
	if r.Chars == 0 || at >= Largest {
		return
	}
	if r.Turn != nil {
		o.Turn = r.Turn()
	}
	c.largest = slices.Insert(c.largest, at, o)
	c.largest = c.largest[:min(len(c.largest), Largest)]
}

// bySize orders the biggest first, and settles a tie by age so that reading the
// same transcript twice names the same outputs.
func bySize(a, b Output) int {
	return cmp.Or(cmp.Compare(b.Chars, a.Chars), strings.Compare(a.Time, b.Time), strings.Compare(a.CallID, b.CallID))
}

// Action records something that ran, once per id. One whose id is a call's own
// supplies that call's outcome instead of counting again.
func (c *Collector) Action(id, name string, failed *bool) {
	if c.actions[id] == nil {
		c.actions[id] = &call{name: name, failed: failed}
	}
}

// Compaction records one compaction, once per key.
func (c *Collector) Compaction(key string, ev Compaction) {
	if _, seen := c.compactions[key]; !seen {
		c.compactions[key] = ev
	}
}

// Subagent notes that a subagent thread exists, whether or not it recorded usage.
func (c *Collector) Subagent(thread string) { c.subagents[thread] = true }

// Report is what everything fed in so far comes to.
func (c *Collector) Report(session string, agent schema.Agent) Report {
	r := Report{Session: session, Agent: agent, Models: c.models, LargestContext: c.context}
	if !c.first.IsZero() {
		first, last := c.first, c.last
		seconds := int64(last.Sub(first) / time.Second)
		r.Started, r.Ended, r.DurationSeconds = &first, &last, &seconds
	}

	calls := make([]call, 0, len(c.calls))
	for id, made := range c.calls {
		one := *made
		one.failed = c.results[id]
		if a := c.actions[id]; one.failed == nil && a != nil {
			one.failed = a.failed
		}
		calls = append(calls, one)
	}
	r.ToolCalls = tally(calls)

	var inner []call
	for id, a := range c.actions {
		if c.calls[id] == nil {
			inner = append(inner, *a)
		}
	}
	if len(inner) > 0 {
		t := tally(inner)
		r.InnerActions = &t
	}

	r.LargestOutputs = make([]Output, len(c.largest))
	for i, o := range c.largest {
		if made := c.calls[o.CallID]; made != nil {
			o.Tool = made.name
		}
		r.LargestOutputs[i] = o
	}

	threads := map[string]*Tokens{}
	for _, q := range c.requests {
		if threads[q.thread] == nil {
			threads[q.thread] = &Tokens{}
		}
		threads[q.thread].add(q.tokens)
		if n := q.tokens.context(); q.thread == "" && n != nil {
			if r.LargestContext == nil || *n > *r.LargestContext {
				r.LargestContext = n
			}
		}
	}
	for thread, total := range c.totals {
		threads[thread] = &total
	}
	if t := threads[""]; t != nil {
		r.Tokens = *t
	}
	if len(c.subagents) > 0 {
		sub := Subagents{Count: len(c.subagents)}
		for thread := range c.subagents {
			if t := threads[thread]; t != nil {
				sub.Tokens.add(*t)
			}
		}
		r.Subagents = &sub
	}

	r.Compactions.Events = make([]Compaction, 0, len(c.compactions))
	for _, ev := range c.compactions {
		r.Compactions.Events = append(r.Compactions.Events, ev)
	}
	slices.SortFunc(r.Compactions.Events, func(a, b Compaction) int { return strings.Compare(a.Time, b.Time) })
	r.Compactions.Count = len(r.Compactions.Events)
	return r
}

// tally groups calls by tool, the most used first and ties by name.
func tally(calls []call) Calls {
	out := Calls{Total: len(calls), Tools: []Tool{}}
	at := map[string]int{}
	for _, one := range calls {
		i, ok := at[one.name]
		if !ok {
			i = len(out.Tools)
			at[one.name] = i
			out.Tools = append(out.Tools, Tool{Name: one.name})
		}
		t := &out.Tools[i]
		t.Calls++
		if one.failed == nil {
			t.NoOutcome++
			out.NoOutcome++
			continue
		}
		n := 0
		if *one.failed {
			n = 1
		}
		t.Failed, out.Failed = addCount(t.Failed, n), addCount(out.Failed, n)
	}
	// A session that made no call failed none.
	if len(calls) == 0 {
		out.Failed = new(int)
	}
	slices.SortFunc(out.Tools, func(a, b Tool) int {
		return cmp.Or(cmp.Compare(b.Calls, a.Calls), strings.Compare(a.Name, b.Name))
	})
	return out
}

func addCount(p *int, n int) *int {
	if p != nil {
		n += *p
	}
	return &n
}
