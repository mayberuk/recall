package render

import (
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/mayberuk/recall/internal/stats"
)

// The text form of stats is at most fifteen lines, so the two lists that grow
// with the session are cut. --json carries both whole.
const (
	statsTools       = 5
	statsCompactions = 3
)

const notRecorded = "not recorded"

// SessionStats is the text form of one session's report. provider is the --provider the
// reader has to repeat to open a named output, empty when none is needed.
func SessionStats(r stats.Report, provider string) []byte {
	var b strings.Builder
	line := func(format string, a ...any) { fmt.Fprintf(&b, format+"\n", a...) }

	line("session %s · %s", r.Session, r.Agent)
	if r.Started != nil {
		line("started %s · ended %s · lasted %s", Stamp(*r.Started), Stamp(*r.Ended),
			time.Duration(*r.DurationSeconds)*time.Second)
	} else {
		line("started, ended and duration: %s", notRecorded)
	}
	if len(r.Models) > 0 {
		line("models: %s", collapse(strings.Join(r.Models, ", ")))
	} else {
		line("models: %s", notRecorded)
	}

	if r.ToolCalls.Total == 0 {
		line("tool calls: none")
	} else {
		line("tool calls: %s", callsSummary(r.ToolCalls))
		line("  %s", toolList(r.ToolCalls))
	}
	if in := r.InnerActions; in != nil {
		line("run by those calls: %s · %s", callsSummary(*in), toolList(*in))
	}

	if len(r.LargestOutputs) == 0 {
		line("largest tool outputs: none")
	} else {
		open := "recall show " + r.Session + " --results --turn <turn>"
		if provider != "" {
			open += " --provider " + provider
		}
		line("largest tool outputs (%s):", open)
		for _, o := range r.LargestOutputs {
			name, at := collapse(o.Tool), o.Time
			if name == "" {
				name = "unknown tool"
			}
			if t, err := time.Parse(time.RFC3339Nano, at); err == nil {
				at = Stamp(t)
			} else {
				at = "time " + notRecorded
			}
			where := "turn " + o.Turn
			if o.Turn == "" {
				where = "not in recall's archive (call " + o.CallID + ")"
			}
			line("  %s · %s chars · %s · %s", name, grouped(int64(o.Chars)), at, where)
		}
	}

	line("tokens: %s", tokenList(r.Tokens))
	line("largest context of one request: %s", figure(r.LargestContext))
	line("compactions: %s", compactionList(r.Compactions))
	if r.Subagents != nil {
		line("subagents: %d", r.Subagents.Count)
		line("subagent tokens: %s", tokenList(r.Subagents.Tokens))
	}
	return []byte(b.String())
}

func callsSummary(c stats.Calls) string {
	s := grouped(int64(c.Total))
	if c.Failed == nil {
		return s + " · failures " + notRecorded
	}
	s += " · " + grouped(int64(*c.Failed)) + " failed"
	if c.NoOutcome > 0 {
		s += " · " + grouped(int64(c.NoOutcome)) + " with no recorded outcome"
	}
	return s
}

func toolList(c stats.Calls) string {
	var parts []string
	for _, t := range c.Tools[:min(len(c.Tools), statsTools)] {
		s := collapse(t.Name) + " " + grouped(int64(t.Calls))
		if t.Failed != nil && *t.Failed > 0 {
			s += " (" + grouped(int64(*t.Failed)) + " failed)"
		}
		parts = append(parts, s)
	}
	if more := len(c.Tools) - statsTools; more > 0 {
		parts = append(parts, fmt.Sprintf("%d more %s", more, plural(more, "tool", "tools")))
	}
	return strings.Join(parts, " · ")
}

func tokenList(t stats.Tokens) string {
	if !t.Recorded() {
		return notRecorded
	}
	return "input " + figure(t.Input) + " · cache read " + figure(t.CacheRead) +
		" · cache write " + figure(t.CacheWrite) + " · output " + figure(t.Output)
}

func compactionList(c stats.Compactions) string {
	if c.Count == 0 {
		return "none"
	}
	parts := []string{strconv.Itoa(c.Count)}
	for _, ev := range c.Events[:min(len(c.Events), statsCompactions)] {
		at := "time " + notRecorded
		if t, err := time.Parse(time.RFC3339Nano, ev.Time); err == nil {
			at = Stamp(t)
		}
		before := "size before " + notRecorded
		if ev.ContextBefore != nil {
			before = grouped(*ev.ContextBefore) + " tokens before"
		}
		parts = append(parts, at+" ("+before+")")
	}
	if more := c.Count - statsCompactions; more > 0 {
		parts = append(parts, fmt.Sprintf("%d more in --json", more))
	}
	return strings.Join(parts, " · ")
}

func figure(n *int64) string {
	if n == nil {
		return notRecorded
	}
	return grouped(*n)
}

// grouped writes a count with thousands separators.
func grouped(n int64) string {
	s := strconv.FormatInt(n, 10)
	for i := len(s) - 3; i > 0 && s[i-1] != '-'; i -= 3 {
		s = s[:i] + "," + s[i:]
	}
	return s
}
