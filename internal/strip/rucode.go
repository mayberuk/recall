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
// does. Only the words RuCode puts first count; anything else stays unknown.
func rucodeSender(text string) schema.Author {
	s := pastPreambles(text)
	switch {
	case strings.HasPrefix(s, `[RuCode: the agent in RuCode thread "`),
		strings.HasPrefix(s, `[RuCode: this message came through RuCode's tools`):
		return schema.AuthorAgent
	case rucodeNotice.MatchString(s):
		return schema.AuthorSystem
	}
	return schema.AuthorUnknown
}

// pastPreambles drops what RuCode puts in front of a message, which can be a
// person's: coordinator blocks, and restart or stop notes.
func pastPreambles(s string) string {
	for {
		s = strings.TrimLeft(s, " \t\r\n")
		if rest, ok := pastCoordinatorBlock(s); ok {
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
		return s
	}
}

func pastCoordinatorBlock(s string) (string, bool) {
	if !strings.HasPrefix(s, "<external_rucode_coordinator") {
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
