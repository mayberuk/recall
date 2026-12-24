package scan

import (
	"slices"
	"strings"
)

// region is a byte range of a tool-call turn that is what a search was looking
// for, rather than something that ran.
type region struct{ from, to int }

type word struct {
	value    string
	from, to int
	// runs marks a word holding a command substitution inside double quotes.
	runs bool
}

// searchRegions appends the arguments of every search in a tool-call turn: the
// whole input of an agent's own search tool, and the arguments of a search
// command in each segment of a shell line.
//
// A turn is one `<tool> <argument>` per call, newline separated, and a shell
// argument spans lines too, so a line opens a new call only when its first word
// is shaped like a tool name. Whatever cannot be read as a search is left out,
// which only ever means a turn is not demoted.
func searchRegions(text string, out []region) []region {
	out = out[:0]
	shell := false
	var words []word
	line := 0
	for at := 0; at < len(text); {
		if at == 0 || text[at-1] == '\n' {
			line = len(out)
			name := firstWord(text[at:])
			if isToolName(name) {
				shell = name == "Bash"
				at += len(name)
				if !shell {
					end := nextCall(text, at)
					if isSearchTool(name) {
						out = append(out, region{at, end})
					}
					at = end
					continue
				}
			}
		}
		if !shell {
			at = nextCall(text, at)
			continue
		}
		var joined, ok bool
		if words, at, joined, ok = segment(text, at, words[:0]); !ok {
			// An unterminated quote swallows later calls, so nothing here is trusted.
			return out[:0]
		}
		if joined {
			out = out[:line]
			continue
		}
		if from, found := searchArgs(words); found && !substitutes(words, from) {
			out = append(out, region{from, words[len(words)-1].to})
		}
	}
	return out
}

func firstWord(s string) string {
	if i := strings.IndexAny(s, " \n"); i >= 0 {
		return s[:i]
	}
	return s
}

func isToolName(s string) bool {
	if strings.HasPrefix(s, "mcp__") {
		return true
	}
	if len(s) < 2 || s[0] < 'A' || s[0] > 'Z' {
		return false
	}
	lower := false
	for i := 1; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= 'a' && c <= 'z':
			lower = true
		case c < 'A' || c > 'Z':
			return false
		}
	}
	return lower
}

func isSearchTool(name string) bool {
	switch name {
	case "Grep", "Glob", "ToolSearch", "WebSearch":
		return true
	}
	if !strings.HasPrefix(name, "mcp__") {
		return false
	}
	return strings.Contains(name, "grep") || strings.Contains(name, "glob") ||
		strings.Contains(name, "search") || strings.Contains(name, "recall_")
}

// nextCall is where the next line that opens a tool call starts.
func nextCall(text string, at int) int {
	for {
		i := strings.IndexByte(text[at:], '\n')
		if i < 0 {
			return len(text)
		}
		at += i + 1
		if isToolName(firstWord(text[at:])) {
			return at
		}
	}
}

func substitutes(args []word, from int) bool {
	return slices.ContainsFunc(args, func(w word) bool { return w.runs && w.from >= from })
}

// segment reads one command of a shell line: its words, and where the next one
// starts. joined reports a separator met while a heredoc was pending, which
// leaves the next command among these words. ok is false for a quote that never
// closes.
func segment(text string, at int, words []word) (_ []word, next int, joined, ok bool) {
	var heredocs []string
	for at < len(text) {
		switch c := text[at]; c {
		case ' ', '\t', '\r':
			at++
		case '\\':
			if at+1 < len(text) && text[at+1] == '\n' {
				at += 2
				continue
			}
			w, end, ok := readWord(text, at)
			if !ok {
				return words, end, joined, false
			}
			words, at = append(words, w), end
		case '\n':
			return words, skipHeredocs(text, at+1, heredocs), joined, true
		case ';', '|', '&', '(', ')', '`':
			// A heredoc's body follows the line, not the command that opened it.
			if len(heredocs) == 0 {
				return words, at + 1, false, true
			}
			joined = true
			at++
		case '#':
			if i := strings.IndexByte(text[at:], '\n'); i >= 0 {
				at += i
				continue
			}
			at = len(text)
		case '<':
			if strings.HasPrefix(text[at:], "<<") && !strings.HasPrefix(text[at:], "<<<") {
				at += 2
				for at < len(text) && (text[at] == '-' || text[at] == ' ') {
					at++
				}
				w, end, ok := readWord(text, at)
				if !ok {
					return words, end, joined, false
				}
				heredocs, at = append(heredocs, w.value), end
				continue
			}
			at++
		case '>':
			at++
		default:
			w, end, ok := readWord(text, at)
			if !ok {
				return words, end, joined, false
			}
			words, at = append(words, w), end
		}
	}
	return words, at, joined, true
}

func readWord(text string, at int) (word, int, bool) {
	from := at
	var b strings.Builder
	runs := false
	for at < len(text) {
		switch c := text[at]; c {
		case ' ', '\t', '\r', '\n', ';', '|', '&', '(', ')', '<', '>', '`':
			return word{b.String(), from, at, runs}, at, true
		case '\\':
			if at+1 < len(text) {
				b.WriteByte(text[at+1])
			}
			at += 2
		case '\'', '"':
			end := closing(text, at+1, c)
			if end < 0 {
				return word{}, len(text), false
			}
			runs = runs || c == '"' && substitution(text[at+1:end])
			b.WriteString(text[at+1 : end])
			at = end + 1
		default:
			b.WriteByte(c)
			at++
		}
	}
	at = min(at, len(text))
	return word{b.String(), from, at, runs}, at, true
}

// substitution reports an unescaped $( or backtick in a double-quoted string.
func substitution(quoted string) bool {
	for i := 0; i < len(quoted); i++ {
		switch {
		case quoted[i] == '\\':
			i++
		case quoted[i] == '`' || strings.HasPrefix(quoted[i:], "$("):
			return true
		}
	}
	return false
}

func closing(text string, at int, quote byte) int {
	for ; at < len(text); at++ {
		switch {
		case text[at] == quote:
			return at
		case text[at] == '\\' && quote == '"':
			at++
		}
	}
	return -1
}

func skipHeredocs(text string, at int, delimiters []string) int {
	for _, d := range delimiters {
		for at < len(text) {
			line, _, more := strings.Cut(text[at:], "\n")
			at += len(line)
			if more {
				at++
			}
			if strings.TrimLeft(line, "\t") == d {
				break
			}
		}
	}
	return at
}

// searchArgs is where a command's search arguments start, if it is a search.
func searchArgs(words []word) (int, bool) {
	wrapped := false
	i := 0
	for ; i < len(words); i++ {
		v := words[i].value
		switch {
		case isAssignment(v):
		case v == "sudo" || v == "env" || v == "time" || v == "nice" || v == "nohup" ||
			v == "command" || v == "timeout" || v == "xargs" || v == "exec":
			wrapped = true
		case v == "if" || v == "then" || v == "else" || v == "elif" || v == "while" ||
			v == "until" || v == "do" || v == "!" || v == "{":
		case wrapped && (strings.HasPrefix(v, "-") || isDuration(v)):
		default:
			return commandArgs(words[i:])
		}
	}
	return 0, false
}

func commandArgs(words []word) (int, bool) {
	name := words[0].value
	name = name[strings.LastIndexByte(name, '/')+1:]
	switch name {
	case "rg", "grep", "egrep", "fgrep", "zgrep", "ag", "ack", "ast-grep", "recall":
		return words[0].to, true
	case "find":
		if findsByName(words[1:]) {
			return words[0].to, true
		}
	case "git":
		i := 1
		for i < len(words) && strings.HasPrefix(words[i].value, "-") {
			if v := words[i].value; v == "-C" || v == "-c" {
				i++
			}
			i++
		}
		if i >= len(words) {
			break
		}
		switch words[i].value {
		case "grep":
			return words[i].to, true
		case "log":
			for _, w := range words[i+1:] {
				if strings.HasPrefix(w.value, "-S") || strings.HasPrefix(w.value, "-G") || strings.HasPrefix(w.value, "--grep") {
					return words[i].to, true
				}
			}
		}
	}
	return 0, false
}

// findsByName reports a find by name whose -exec commands, if any, are all
// searches too.
func findsByName(args []word) bool {
	named := false
	for i := 0; i < len(args); i++ {
		switch args[i].value {
		case "-name", "-iname":
			named = true
		case "-exec", "-execdir", "-ok", "-okdir":
			end := i + 1
			for end < len(args) && args[end].value != ";" && args[end].value != "+" {
				end++
			}
			if _, search := searchArgs(args[i+1 : end]); !search {
				return false
			}
			i = end
		}
	}
	return named
}

func isAssignment(v string) bool {
	name, _, ok := strings.Cut(v, "=")
	if !ok || name == "" {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		if c != '_' && (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') && (i == 0 || c < '0' || c > '9') {
			return false
		}
	}
	return true
}

func isDuration(v string) bool {
	return v != "" && v[0] >= '0' && v[0] <= '9'
}

// onlyInside reports whether every match of the walk lies in one of the regions,
// which are in order.
func onlyInside(w *spans, regions []region) bool {
	if len(regions) == 0 {
		return false
	}
	i := 0
	for s, ok := w.next(); ok; s, ok = w.next() {
		for i < len(regions) && s.offset >= regions[i].to {
			i++
		}
		if i == len(regions) || s.offset < regions[i].from || s.offset+s.length > regions[i].to {
			return false
		}
	}
	return true
}
