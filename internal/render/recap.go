package render

import (
	"bytes"
	"fmt"
	"strings"
	"time"

	"github.com/mayberuk/recall/internal/style"
)

// RecapGitLines is how many lines of git status the text form prints: a dirty
// checkout can list hundreds of files, and the branch line plus the first few
// say the state. --json carries every line.
const RecapGitLines = 15

// RecapFacts are the parts of a recap that are read, never written by a model:
// every field comes from a stored turn or from the checkout itself. They are a
// separate value from the narrative so no code path can let the model's words
// stand in for them.
type RecapFacts struct {
	Agent    string `json:"agent"`
	Repo     string `json:"repo,omitempty"`
	Checkout string `json:"checkout,omitempty"`
	Branch   string `json:"branch,omitempty"`

	// Started and LastActivity are RFC3339 UTC.
	Started      string `json:"started"`
	LastActivity string `json:"last_activity"`

	// Turns counts the conversation turns of the main thread. Subagent turns are
	// counted apart, so the figure does not move with how much work was delegated.
	Turns          int `json:"turns"`
	HumanTurns     int `json:"human_turns"`
	UnknownTurns   int `json:"unknown_turns,omitempty"`
	AgentTurns     int `json:"agent_turns,omitempty"`
	AssistantTurns int `json:"assistant_turns"`
	SubagentTurns  int `json:"subagent_turns,omitempty"`

	// GitStatus is `git status --short --branch` run in the checkout when the
	// view was built; GitNote says why it is empty when it could not be.
	GitStatus string `json:"git_status,omitempty"`
	GitNote   string `json:"git_note,omitempty"`
}

func (f RecapFacts) turnTally() string {
	others := ""
	if f.UnknownTurns > 0 {
		others = fmt.Sprintf(", %d unknown sender", f.UnknownTurns)
	}
	if f.AgentTurns > 0 {
		others += fmt.Sprintf(", %d from other agents", f.AgentTurns)
	}
	return fmt.Sprintf("%d (%d you%s, %d assistant)", f.Turns, f.HumanTurns, others, f.AssistantTurns)
}

// The values of RecapRead.Delivery.
const (
	DeliveryAnswered   = "answered"
	DeliveryNotStarted = "not_started"
	DeliveryUnknown    = "unknown"
)

// RecapRead says how much of the session the model was shown.
type RecapRead struct {
	// TurnsSelected is how many turns were chosen to send. Delivery says whether
	// they reached a model: a command that started and then failed may have read
	// them first.
	TurnsSelected int    `json:"turns_selected"`
	Delivery      string `json:"delivery"`
	TurnsTotal    int    `json:"turns_total"`
	TurnsSkipped  int    `json:"turns_skipped"`

	// Shortened is how many sent turns were cut to a per-turn cap.
	Shortened int `json:"turns_shortened,omitempty"`

	// NotRead is the conversation turns that are neither a message to the main
	// agent nor its reply: system wrappers, subagent traffic and the context a
	// harness recorded as the user's.
	NotRead int `json:"turns_not_read,omitempty"`

	// Unwrapped is how many user turns lost an IDE header around the request.
	Unwrapped int `json:"turns_unwrapped,omitempty"`

	// Bytes is the size of the transcript part of the prompt.
	Bytes int `json:"bytes"`

	// BudgetTokens is the --input-budget the selection ran under.
	BudgetTokens int `json:"budget_tokens"`
}

// RecapModel is the command that wrote the narrative and what it reported.
// CostUSD is nil when the command reported no price: a free model and a silent
// one are different answers, and an absent price must not print as $0.
type RecapModel struct {
	Command      string   `json:"command"`
	Reported     bool     `json:"usage_reported"`
	CostUSD      *float64 `json:"cost_usd,omitempty"`
	InputTokens  int      `json:"input_tokens,omitempty"`
	OutputTokens int      `json:"output_tokens,omitempty"`
	ElapsedMS    int64    `json:"elapsed_ms,omitempty"`
}

// Recap is the whole result of `recall recap`.
type Recap struct {
	Verb    string `json:"verb"`
	Session string `json:"session"`

	Facts RecapFacts `json:"facts"`

	// Narrative is empty, and NarrativeError says why, when the model command
	// could not be run or gave no answer.
	Narrative      string `json:"narrative,omitempty"`
	NarrativeError string `json:"narrative_error,omitempty"`

	// StatusWords are the words of the narrative that claim a state, which the
	// model was told not to write. They are listed so a reader is not left to
	// spot them.
	StatusWords []string `json:"status_words,omitempty"`

	Read     RecapRead  `json:"read"`
	Model    RecapModel `json:"model"`
	Coverage Coverage   `json:"coverage"`

	pal style.Palette
}

// WithPalette returns a copy that renders its text form in colour.
func (r Recap) WithPalette(p style.Palette) Recap { r.pal = p; return r }

// JSONL is the recap as one line, then the coverage record, the shape every
// other verb's jsonl form ends in.
func (r Recap) JSONL() ([]byte, error) {
	var b bytes.Buffer
	line, err := JSON(recapLine{
		Type: "recap", Verb: r.Verb, Session: r.Session, Facts: r.Facts,
		Narrative: r.Narrative, NarrativeError: r.NarrativeError, StatusWords: r.StatusWords, Read: r.Read, Model: r.Model,
	})
	if err != nil {
		return nil, err
	}
	b.Write(line)
	line, err = JSON(coverageLine{Type: "coverage", Sessions: 1, Coverage: r.Coverage})
	if err != nil {
		return nil, err
	}
	b.Write(line)
	return b.Bytes(), nil
}

type recapLine struct {
	Type           string     `json:"type"`
	Verb           string     `json:"verb"`
	Session        string     `json:"session"`
	Facts          RecapFacts `json:"facts"`
	Narrative      string     `json:"narrative,omitempty"`
	NarrativeError string     `json:"narrative_error,omitempty"`
	StatusWords    []string   `json:"status_words,omitempty"`
	Read           RecapRead  `json:"read"`
	Model          RecapModel `json:"model"`
}

// RecapTime is how a recap prints a stored timestamp: UTC, to the minute.
func RecapTime(ts string) string {
	t, err := time.Parse(time.RFC3339, ts)
	if err != nil {
		return ts
	}
	return t.UTC().Format("2006-01-02 15:04 UTC")
}

// Text is the human form. The facts come first and are labelled as read, so a
// reader who skims never takes the model's paragraph for the state.
func (r Recap) Text() []byte {
	var b strings.Builder
	f := r.Facts
	fmt.Fprintf(&b, "%s  %s\n", r.pal.Handle(r.Session), strings.Join(nonEmpty(f.Repo, f.Branch), "  "))
	b.WriteString(r.pal.Key("facts") + " (read from the transcript and the checkout, not written by a model)\n")
	writeFact(&b, r.pal, "agent", f.Agent)
	writeFact(&b, r.pal, "checkout", orNone(f.Checkout, "none recorded"))
	branch := "none recorded"
	if f.Branch != "" {
		branch = f.Branch + " (as the session recorded it)"
	}
	writeFact(&b, r.pal, "branch", branch)
	writeFact(&b, r.pal, "started", RecapTime(f.Started))
	writeFact(&b, r.pal, "last activity", RecapTime(f.LastActivity))
	writeFact(&b, r.pal, "turns", f.turnTally())
	if f.GitStatus != "" {
		writeFact(&b, r.pal, "git status", "now, in the checkout")
		lines := strings.Split(strings.TrimRight(f.GitStatus, "\n"), "\n")
		for i, l := range lines {
			if i == RecapGitLines {
				fmt.Fprintf(&b, "    … and %d more lines\n", len(lines)-RecapGitLines)
				break
			}
			b.WriteString("    " + l + "\n")
		}
	} else {
		writeFact(&b, r.pal, "git status", "not read: "+f.GitNote)
	}

	b.WriteString("\n" + r.pal.Key("narrative"))
	if r.Narrative != "" {
		b.WriteString(" (written by a model from the turns listed in the footer; state is only what the facts above say)\n")
		b.WriteString(strings.TrimSpace(r.Narrative) + "\n")
	} else {
		b.WriteString(": unavailable — " + r.NarrativeError + "\n")
	}
	b.WriteString("\n")
	writeLines(&b, r.Coverage.Lines(), r.pal)
	return []byte(b.String())
}

func writeFact(b *strings.Builder, p style.Palette, label, value string) {
	fmt.Fprintf(b, "  %s %s\n", p.Key(fmt.Sprintf("%-13s", label)), value)
}

func orNone(s, none string) string {
	if s == "" {
		return none
	}
	return s
}
