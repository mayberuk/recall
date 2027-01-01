package main

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/mayberuk/recall/internal/fperr"
	"github.com/mayberuk/recall/internal/render"
	"github.com/mayberuk/recall/internal/schema"
)

// stringList is a flag that may be given more than once, so `--not a --not b`
// accumulates instead of the last one winning.
type stringList []string

func (l *stringList) String() string { return strings.Join(*l, ",") }

func (l *stringList) Set(v string) error {
	*l = append(*l, v)
	return nil
}

// relativeUnits are the suffixes an agent writes without being told they exist.
// "last week" is one of the four question shapes and there was no time filter
// at all, so the spellings are deliberately forgiving.
var relativeUnits = map[byte]time.Duration{
	'h': time.Hour,
	'd': 24 * time.Hour,
	'w': 7 * 24 * time.Hour,
	'm': 30 * 24 * time.Hour,
	'y': 365 * 24 * time.Hour,
}

// whenLayouts are the dates and times parseWhen reads. One without a zone is
// UTC, like every time recall prints.
var whenLayouts = []string{
	time.RFC3339,
	"2006-01-02T15:04Z07:00",
	"2006-01-02T15:04:05",
	"2006-01-02T15:04",
	"2006-01-02 15:04:05",
	"2006-01-02 15:04",
	"2006-01-02",
	"2006-01",
}

// parseWhen reads either a relative age (`2w`, `3d`, `12h`) or a date. Relative
// forms are subtracted from now, which is what makes `--since 2w` mean the last
// two weeks rather than a fortnight after the epoch.
func parseWhen(flag, v string, now time.Time) (time.Time, error) {
	v = strings.TrimSpace(v)
	if v == "" {
		return time.Time{}, nil
	}
	if d, ok := relative(v); ok {
		return now.Add(-d), nil
	}
	for _, layout := range whenLayouts {
		if t, err := time.Parse(layout, v); err == nil {
			return t, nil
		}
	}
	return time.Time{}, fperr.New(fperr.ArgError,
		"%s takes an age like 2w, 3d, 12h or 45min, a date like 2026-08-01, or a UTC time like 2026-08-01T09:30, got %q", flag, v)
}

// stamp is t in a form parseWhen reads back, so a footer can be pasted.
func stamp(t time.Time) string {
	t = t.UTC()
	if t.Equal(t.Truncate(24 * time.Hour)) {
		return t.Format("2006-01-02")
	}
	return t.Format("2006-01-02T15:04")
}

func relative(v string) (time.Duration, bool) {
	if len(v) < 2 {
		return 0, false
	}
	// "m" is months, so minutes are spelled out.
	if minutes, ok := strings.CutSuffix(strings.ToLower(v), "min"); ok {
		n, err := strconv.Atoi(minutes)
		return time.Duration(n) * time.Minute, err == nil && n >= 0
	}
	unit, ok := relativeUnits[v[len(v)-1]|0x20]
	if !ok {
		return 0, false
	}
	n, err := strconv.Atoi(v[:len(v)-1])
	if err != nil || n < 0 {
		return 0, false
	}
	return time.Duration(n) * unit, true
}

func parseAuthor(v string) (schema.Author, error) {
	switch schema.Author(strings.ToLower(strings.TrimSpace(v))) {
	case "":
		return "", nil
	case schema.AuthorHuman:
		return schema.AuthorHuman, nil
	case schema.AuthorAssistant:
		return schema.AuthorAssistant, nil
	case schema.AuthorAgent:
		return schema.AuthorAgent, nil
	case schema.AuthorSystem:
		return schema.AuthorSystem, nil
	case schema.AuthorUnknown:
		return schema.AuthorUnknown, nil
	default:
		return "", fperr.New(fperr.ArgError,
			"--author takes human, assistant, agent, system or unknown, got %q", v)
	}
}

// filter is everything that decides whether one turn is searched at all. It is
// built once per query and handed to the scanner, which counts the turns it
// rejects: a narrowing that changed the answer has to be visible, and the
// coverage line's searched-of-total figures are where it shows.
type filter struct {
	author schema.Author

	// authorFlag is the spelling the caller used, since --mine and
	// --author human are the same narrowing and the footer should quote back
	// the one that was typed.
	authorFlag string

	branch  string
	agent   string
	session string
	// sessions replaces the session prefix when --session named a RuCode thread.
	sessions map[string]bool
	since    time.Time
	until    time.Time

	// selves are the sessions doing the asking. Asking what happened before and
	// getting your own session back is worse than useless, so they are excluded
	// by default; --include-self clears this.
	selves []string

	// dropRecall drops recall's own recorded command lines and output. The tool
	// reads the transcripts it is itself recorded in, so its results rank top
	// for the query being asked, and it gets worse the more it is used.
	dropRecall bool

	// listed reports whether RuCode's database knows a session, nil when no
	// command asked for the count.
	listed func(session string) bool

	// dropped counts what each default exclusion actually removed, so the
	// coverage line reports a narrowing that happened rather than one that was
	// merely configured.
	dropped *dropCounts
}

// unlisted is the part of unknown whose session RuCode's database does not list.
type drops struct{ self, recall, unknown, unlisted int }

// dropCounts is drops as the scan's parallel workers bump it.
type dropCounts struct{ self, recall, unknown, unlisted atomic.Int64 }

// snapshot is what the exclusions have removed so far, from every search that was
// given keep.
func (f filter) snapshot() drops {
	if f.dropped == nil {
		return drops{}
	}
	return drops{
		self:     int(f.dropped.self.Load()),
		recall:   int(f.dropped.recall.Load()),
		unknown:  int(f.dropped.unknown.Load()),
		unlisted: int(f.dropped.unlisted.Load()),
	}
}

func (f filter) empty() bool {
	return f.author == "" && f.branch == "" && f.agent == "" && f.session == "" &&
		f.since.IsZero() && f.until.IsZero() && len(f.selves) == 0 && !f.dropRecall
}

// keep is the predicate handed to the scanner, or nil when nothing narrows. It
// counts what the default exclusions reject. again answers the same and counts
// nothing: it is for reading turns a second time, and for the wider probe, whose
// turns are not what the caller asked about.
func (f *filter) keep() func(*schema.Turn) bool {
	if f.empty() {
		return nil
	}
	if f.dropped == nil {
		f.dropped = &dropCounts{}
	}
	return f.accepts(f.dropped)
}

func (f *filter) again() func(*schema.Turn) bool {
	if f.empty() {
		return nil
	}
	return f.accepts(&dropCounts{})
}

func (f *filter) accepts(dropped *dropCounts) func(*schema.Turn) bool {
	return func(t *schema.Turn) bool {
		if f.author == "" || t.Author == f.author {
			return f.admits(t, dropped)
		}
		// A message of unknown sender may be the user's own, so leaving it out of
		// a human-only search is counted: only if nothing else would have.
		if f.author == schema.AuthorHuman && t.Author == schema.AuthorUnknown && f.admits(t, &dropCounts{}) {
			dropped.unknown.Add(1)
			if f.listed != nil && !f.listed(t.Session) {
				dropped.unlisted.Add(1)
			}
		}
		return false
	}
}

// admits is every test but the author's.
func (f *filter) admits(t *schema.Turn, dropped *dropCounts) bool {
	switch {
	case f.branch != "" && !strings.EqualFold(t.Branch, f.branch):
		return false
	case f.agent != "" && !strings.Contains(strings.ToLower(t.Agent), strings.ToLower(f.agent)):
		return false
	case f.session != "" && !f.inSession(t):
		return false
	case slices.Contains(f.selves, t.Session):
		dropped.self.Add(1)
		return false
	case f.dropRecall && isRecallOutput(t):
		dropped.recall.Add(1)
		return false
	}
	if (f.since.IsZero() && f.until.IsZero()) || t.TS == "" {
		return true
	}
	ts, err := time.Parse(time.RFC3339, t.TS)
	if err != nil {
		// An undated turn cannot be placed, and dropping it would be a
		// false negative produced by a filter it was never tested against.
		return true
	}
	if !f.since.IsZero() && ts.Before(f.since) {
		return false
	}
	return f.until.IsZero() || !ts.After(f.until)
}

// recallVerbs are the command words that make a shell line a recall invocation.
var recallVerbs = [...]string{"find ", "show ", "when ", "doctor", "guide", "turns "}

// isRecallOutput reports whether a turn is recall talking to itself: its own
// command line recorded as a tool call, or its own output recorded as a tool
// result. The coverage line is the fingerprint for the output, because it is
// emitted by every searching command and by nothing else on this machine.
func isRecallOutput(t *schema.Turn) bool {
	switch t.Tier {
	case schema.TierResult:
		return strings.Contains(t.Text, "── ") && strings.Contains(t.Text, " searched · ")
	case schema.TierInvocation:
		at := strings.Index(t.Text, "recall ")
		if at < 0 || (at > 0 && isShellWordByte(t.Text[at-1])) {
			return false
		}
		rest := t.Text[at+len("recall "):]
		for _, v := range recallVerbs {
			if strings.HasPrefix(rest, v) {
				return true
			}
		}
		return strings.HasPrefix(rest, "--")
	}
	return false
}

func isShellWordByte(c byte) bool {
	return c == '/' || c == '-' || c == '_' || c == '.' ||
		(c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
}

// limits are the filter's typed entries for the coverage line, so a caller
// reading JSON sees the same narrowing the text form prints. Every one of these
// can turn a real hit into a zero, so none is applied silently.
func (f filter) limits(scannedTurns, totalTurns int) []render.Limit {
	var named []string
	if f.author != "" {
		named = append(named, f.authorFlag)
	}
	if f.branch != "" {
		named = append(named, "--branch "+f.branch)
	}
	if f.agent != "" {
		named = append(named, "--agent "+f.agent)
	}
	if f.session != "" {
		named = append(named, "--session "+f.session)
	}
	if !f.since.IsZero() {
		named = append(named, "--since "+stamp(f.since))
	}
	if !f.until.IsZero() {
		named = append(named, "--until "+stamp(f.until))
	}
	if len(named) == 0 {
		return nil
	}
	return []render.Limit{{
		Flag:  strings.Join(named, " "),
		What:  "turns",
		Shown: scannedTurns,
		Total: totalTurns,
	}}
}

// narrowings are the turns left out that the flags do not name. They are
// reported as counts of what was skipped rather than as caps, because that
// is the number that tells a caller whether to re-run with them off.
func (d drops) narrowings() []string {
	var out []string
	if d.self > 0 {
		out = append(out, fmt.Sprintf(
			"%d turns of your own session were skipped (--include-self)", d.self))
	}
	if d.recall > 0 {
		out = append(out, fmt.Sprintf(
			"%d turns of recall's own commands and output were skipped (--include-recall)", d.recall))
	}
	if d.unknown > 0 {
		out = append(out, fmt.Sprintf(
			"left out %d %s of unknown sender (--author unknown shows them)",
			d.unknown, plural(d.unknown, "message", "messages")))
	}
	if d.unlisted > 0 {
		out = append(out, fmt.Sprintf(
			"%d of those are in sessions RuCode's database here does not list (another machine or login, or not RuCode's)",
			d.unlisted))
	}
	return out
}
