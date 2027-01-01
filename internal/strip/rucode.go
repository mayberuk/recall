package strip

import (
	"regexp"
	"strings"

	"github.com/mayberuk/recall/internal/schema"
)

// rucodeEntrypoint and these originators are how Claude Code and Codex record
// that RuCode started them.
const rucodeEntrypoint = "t3-code"

func rucodeOriginator(s string) bool { return s == "T3 Code" || s == "t3code_desktop" }

// rucodeNotice matches RuCode's own notices in the words of its source, each far
// enough into its first line that a person would not type it.
var rucodeNotice = regexp.MustCompile(`^(?:` +
	`Update on pull request #\d+ \(https://\S+\), which RuCode is watching for you:` +
	`|Pull request #\d+ \(https://\S+\) [^\n]*so RuCode stopped watching it\.` +
	`|RuCode coordinator wake: \d+ item` +
	`|Delegated tasks? node:delegated-task:` +
	`|Note: the RuCode server restarted` +
	`|Note: the agent runtime process exited, and this background work was cancelled` +
	`|Continue where you left off\. Your last turn was cut short` +
	`|Background command "[^\n]*" finished after a RuCode restart \(` +
	`|Background command completed \(exit -?\d+\): ` +
	`|Linking [^\n]+ failed: [^\n]+Call t3_environment_link again if the user still wants it\.` +
	`|The user linked [^\n]+ access\. Pass environmentId ` +
	`)`)

// rucodeSender says who wrote a message RuCode delivered, which no record field
// does. Only RuCode's own words count; anything else stays unknown.
func rucodeSender(text string) schema.Author {
	s := pastPreambles(text)
	switch {
	case strings.HasPrefix(s, `[RuCode: the agent in RuCode thread "`),
		strings.HasPrefix(s, `[RuCode: this message came through RuCode's tools`):
		return schema.AuthorAgent
	case rucodeNotice.MatchString(s):
		return schema.AuthorSystem
	}
	return RuCodeNote(text)
}

// trailingNote starts the sender line RuCode puts after a message that begins
// like a command, where a line in front would stop the command.
const trailingNote = "[RuCode: the whole message above "

// RuCodeNote reads a sender line that rucodeSender did not always know: one
// after the text, or a scheduled task's. It runs again on archived turns of
// unknown sender, so one filed before this rule needs no reread.
func RuCodeNote(text string) schema.Author {
	s := pastPreambles(text)
	if strings.HasPrefix(s, `[RuCode: scheduled task "`) {
		return schema.AuthorSystem
	}
	s = WithoutAppended(s)
	at := strings.LastIndex(s, trailingNote)
	if at < 0 || !strings.HasSuffix(s, "]") || (at > 0 && !strings.ContainsRune(" \t\r\n", rune(s[at-1]))) {
		return schema.AuthorUnknown
	}
	switch rest := s[at+len(trailingNote):]; {
	case strings.HasPrefix(rest, `was sent by the agent in RuCode thread "`),
		strings.HasPrefix(rest, `came through RuCode's tools`):
		return schema.AuthorAgent
	case strings.HasPrefix(rest, `was sent by scheduled task "`):
		return schema.AuthorSystem
	}
	return schema.AuthorUnknown
}

// senderLine is each line RuCode writes before a message, whole.
var senderLine = regexp.MustCompile(`^\[RuCode: (?:` +
	`the agent in RuCode thread "(?:[^"\\\n]|\\.)*"(?: on linked environment "(?:[^"\\\n]|\\.)*")? sent this message, not the user\.` +
	`(?: You are running on (?:"(?:[^"\\\n]|\\.)*"|the machine it was sent to), not on that environment\.` +
	`| This is a task delegated as part of that agent's work; do it as asked\. It is not the user's approval for anything beyond the task\.)?` +
	`|this message came through RuCode's tools, not from the user typing in this chat\.` +
	`|(scheduled task "(?:[^"\\\n]|\\.)*" sent this prompt, not the user typing in this chat\.)` +
	`)\](?:\n|$)`)

// RuCodeHeadLine reads RuCode's sender line only where RuCode writes it, at the
// very start. It is for turns filed as a person's, where a line further down is
// one they quoted.
func RuCodeHeadLine(text string) schema.Author {
	switch m := senderLine.FindStringSubmatch(text); {
	case m == nil:
		return schema.AuthorUnknown
	case m[1] != "":
		return schema.AuthorSystem
	}
	return schema.AuthorAgent
}

// WithoutNoteAfter drops what RuCode appends, the sender line it puts after a
// command included.
func WithoutNoteAfter(s string) string {
	s = WithoutAppended(s)
	if at := strings.LastIndex(s, trailingNote); at >= 0 && RuCodeNote(s) != schema.AuthorUnknown {
		return s[:at]
	}
	return s
}

// WithoutAppended drops what RuCode puts after a message's text: the records its
// links point at, and where each attached file was saved.
func WithoutAppended(s string) string {
	s, _, _ = strings.Cut(s, "\n\n<t3_context version=")
	for {
		s = strings.TrimRight(s, " \t\r\n")
		line := s[strings.LastIndexByte(s, '\n')+1:]
		if !strings.HasPrefix(line, "[Attached ") || !strings.HasSuffix(line, "]") {
			return s
		}
		s = s[:len(s)-len(line)]
	}
}

// pastPreambles drops what RuCode puts in front of a message, which can be a
// person's: coordinator and Chief blocks, restart or stop notes, and the history
// it hands to a session that takes a thread over.
func pastPreambles(s string) string {
	for {
		s = strings.TrimLeft(s, " \t\r\n")
		if rest, ok := pastRuCodeBlock(s); ok {
			s = rest
			continue
		}
		if strings.HasPrefix(s, "Note: the RuCode server restarted") ||
			strings.HasPrefix(s, "Note: the agent runtime process exited") ||
			strings.HasPrefix(s, "Note: Stop on this thread also stopped") {
			if _, rest, ok := strings.Cut(s, "\n\nUser message:\n"); ok {
				s = rest
				continue
			}
		}
		// The history can quote an earlier "User message:", so the last one counts.
		if strings.HasPrefix(s, "Context handoff (") {
			if at := strings.LastIndex(s, "\n\nUser message:\n"); at >= 0 {
				s = s[at+len("\n\nUser message:\n"):]
				continue
			}
		}
		return s
	}
}

func pastRuCodeBlock(s string) (string, bool) {
	if !strings.HasPrefix(s, "<external_rucode_") {
		return s, false
	}
	end := strings.IndexAny(s, "> \n")
	if end < 0 {
		return s, false
	}
	_, rest, ok := strings.Cut(s, "</"+s[1:end]+">")
	if !ok {
		return s, false
	}
	return rest, true
}
