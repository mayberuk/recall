package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/mayberuk/recall/internal/fperr"
	"github.com/mayberuk/recall/internal/scan"
	"github.com/mayberuk/recall/internal/schema"
)

// RuCode runs agents in threads, and one thread can hold several provider
// sessions. Only `t3 thread show` knows which.

const (
	threadLinkPrefix = "t3-thread://v2/"
	t3Timeout        = 5 * time.Second
	// t3AnswerCap bounds output recall does not control.
	t3AnswerCap = 8 << 20
	// maxThreadID bounds what t3 is given; maxThreadRef adds room for a link's title.
	maxThreadID  = 1024
	maxThreadRef = 4096
	elsewhere    = "it may be on another machine, where RuCode's t3_thread_read can read it"
)

// threadIDPrefixes start the ids RuCode builds that are not UUIDs.
var threadIDPrefixes = []string{"thread:", "mcp:", "import:", "codex-run:", "workflow:"}

// parseThreadRef reads a thread id or a link to one. An id is a full UUID or
// has one of RuCode's prefixes, so that a session prefix is never sent to t3.
func parseThreadRef(ref string) (string, bool) {
	if len(ref) > maxThreadRef {
		return "", false
	}
	target, wrapped := unwrapLink(ref)
	rest, link := strings.CutPrefix(target, threadLinkPrefix)
	if !link {
		return ref, !wrapped && isThreadID(ref)
	}
	env, id, ok := strings.Cut(rest, "/")
	return id, ok && isPlain(env) && isThreadID(id)
}

// unwrapLink takes the destination out of <link>, [title](link) and
// [title](<link>), the ways RuCode writes a link in Markdown.
func unwrapLink(ref string) (target string, wrapped bool) {
	target = ref
	if i := strings.LastIndex(ref, "]("); i >= 0 && strings.HasPrefix(ref, "[") && strings.HasSuffix(ref, ")") {
		target, wrapped = ref[i+2:len(ref)-1], true
	}
	if len(target) > 1 && target[0] == '<' && target[len(target)-1] == '>' {
		return target[1 : len(target)-1], true
	}
	return target, wrapped
}

func isThreadID(id string) bool {
	if isUUID(id) {
		return true
	}
	return len(id) <= maxThreadID && isPlain(id) && slices.ContainsFunc(threadIDPrefixes, func(p string) bool {
		return len(id) > len(p) && strings.HasPrefix(id, p)
	})
}

// isPlain allows what encodeURIComponent leaves, its escapes and the colons
// that join an id's parts. A leading "-" would read to t3 as a flag.
func isPlain(s string) bool {
	if s == "" || s[0] == '-' {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') && strings.IndexByte("-._~!*'()%:", c) < 0 {
			return false
		}
	}
	return true
}

func isUUID(s string) bool {
	if len(s) != 36 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i] | 0x20
		switch i {
		case 8, 13, 18, 23:
			if s[i] != '-' {
				return false
			}
		default:
			if (s[i] < '0' || s[i] > '9') && (c < 'a' || c > 'f') {
				return false
			}
		}
	}
	return true
}

// capped keeps the first t3AnswerCap bytes and remembers that there were more.
// It reports every write as taken, so t3 is not killed by a closed pipe.
type capped struct {
	b    []byte
	over bool
}

func (c *capped) Write(p []byte) (int, error) {
	room := t3AnswerCap - len(c.b)
	if len(p) > room {
		c.over = true
		c.b = append(c.b, p[:room]...)
		return len(p), nil
	}
	c.b = append(c.b, p...)
	return len(p), nil
}

// threadSessions asks RuCode for a thread's session ids, oldest first. What t3
// prints is untrusted: none of it reaches an error, and only values shaped like
// session ids are accepted.
//
// A bare UUID may only be an unknown session id, and most users have no RuCode,
// so every failure for one is not_found, and without t3 it is miss unchanged.
// Any other ref can only mean a thread.
func threadSessions(ref, thread string, miss error) ([]string, error) {
	bare := isUUID(ref)
	fail := func(code fperr.Code, why string, args ...any) error {
		if bare {
			code = fperr.NotFound
		}
		return fperr.New(code, "no session matches %q, and as a RuCode thread: "+why, append([]any{ref}, args...)...)
	}
	path, ok := findT3()
	if !ok {
		if bare {
			return nil, miss
		}
		return nil, fail(fperr.ToolMissing, "t3 is not installed (not on PATH or under ~/.t3/runtime/versions)")
	}

	ctx, cancel := context.WithTimeout(context.Background(), t3Timeout)
	defer cancel()
	out := &capped{}
	cmd := exec.CommandContext(ctx, path, "thread", "show", thread, "--json")
	cmd.Stdout = out
	cmd.WaitDelay = time.Second
	err := cmd.Run()

	look := fmt.Sprintf("run `t3 thread show %s --json` to see why", thread)
	switch {
	case ctx.Err() != nil:
		return nil, fail(fperr.ToolMissing, "t3 did not answer within %s; %s", t3Timeout, look)
	case errors.As(err, new(*exec.ExitError)):
		return nil, fail(fperr.NotFound, "thread not found, or RuCode could not be reached; %s; %s", elsewhere, look)
	case err != nil:
		return nil, fail(fperr.ToolMissing, "t3 could not be run: %v", err)
	case out.over:
		return nil, fail(fperr.ToolMissing, "t3's answer is too large to read")
	}

	var answer struct {
		Thread *struct {
			SessionIDs *[]string `json:"sessionIds"`
		} `json:"thread"`
	}
	if json.Unmarshal(out.b, &answer) != nil {
		return nil, fail(fperr.ToolMissing, "t3 printed something that is not JSON; %s", look)
	}
	switch {
	case answer.Thread == nil:
		return nil, fail(fperr.NotFound, "thread not found; %s", elsewhere)
	case answer.Thread.SessionIDs == nil:
		return nil, fail(fperr.ToolMissing,
			"this RuCode is too old to list a thread's sessions (no sessionIds); update it, or pass a session id")
	}
	var ids []string
	seen := map[string]bool{}
	for _, id := range *answer.Thread.SessionIDs {
		if isUUID(id) && !seen[id] {
			seen[id] = true
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		return nil, fail(fperr.NotFound, "it lists no session ids")
	}
	return ids, nil
}

// findT3 is a variable so that the tests never run the host's own t3.
var findT3 = installedT3

// installedT3 is the t3 on PATH, or else the newest RuCode runtime's own.
func installedT3() (string, bool) {
	if path, err := exec.LookPath("t3"); err == nil {
		return path, true
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", false
	}
	found, _ := filepath.Glob(filepath.Join(home, ".t3", "runtime", "versions", "*", "t3"))
	found = slices.DeleteFunc(found, func(p string) bool {
		info, err := os.Stat(p)
		return err != nil || info.IsDir() || info.Mode()&0o111 == 0
	})
	if len(found) == 0 {
		return "", false
	}
	return slices.MaxFunc(found, func(a, b string) int {
		return compareVersions(filepath.Base(filepath.Dir(a)), filepath.Base(filepath.Dir(b)))
	}), true
}

// compareVersions orders version names with their digit runs read as numbers,
// so 0.0.10 is newer than 0.0.9.
func compareVersions(a, b string) int {
	for a != "" && b != "" {
		x, restA := versionPart(a)
		y, restB := versionPart(b)
		n, errA := strconv.Atoi(x)
		m, errB := strconv.Atoi(y)
		d := strings.Compare(x, y)
		if errA == nil && errB == nil {
			d = cmp.Compare(n, m)
		}
		if d != 0 {
			return d
		}
		a, b = restA, restB
	}
	return cmp.Compare(len(a), len(b))
}

func versionPart(s string) (part, rest string) {
	digit := func(c byte) bool { return c >= '0' && c <= '9' }
	i := 1
	for i < len(s) && digit(s[i]) == digit(s[0]) {
		i++
	}
	return s[:i], s[i:]
}

// thread is the sessions of one RuCode thread that the archive holds, oldest
// first, and how many of the thread's it does not.
type thread struct {
	id      string
	held    []located
	missing int
}

func (t thread) ids() []string {
	out := make([]string, len(t.held))
	for i, l := range t.held {
		out[i] = l.id
	}
	return out
}

func (t thread) absent() string {
	if t.missing == 0 {
		return ""
	}
	return fmt.Sprintf("; %d not in this machine's archive", t.missing)
}

// lookupThread resolves ref, which no session matched, as a RuCode thread.
// notFound is returned when ref is not shaped like one.
func lookupThread(src scan.Source, ref string, notFound error) (thread, error) {
	id, ok := parseThreadRef(ref)
	if !ok {
		return thread{}, notFound
	}
	ids, err := threadSessions(ref, id, notFound)
	if err != nil {
		return thread{}, err
	}
	wanted := make(map[string]bool, len(ids))
	for _, session := range ids {
		wanted[session] = true
	}
	all, err := locate(src, func(session string) bool { return wanted[session] })
	if err != nil {
		return thread{}, err
	}
	t := thread{id: id}
	for _, session := range ids {
		if in, ok := all[session]; ok {
			t.held = append(t.held, located{id: session, in: in})
		}
	}
	t.missing = len(ids) - len(t.held)
	if len(t.held) == 0 {
		return thread{}, fperr.New(fperr.NotFound,
			"RuCode thread %s: none of its sessions (%d) is in this machine's archive", id, len(ids))
	}
	return t, nil
}

func isNotFound(err error) bool {
	var coded *fperr.Error
	return errors.As(err, &coded) && coded.Code == fperr.NotFound
}

// lookupSession is resolveSession, falling back to a RuCode thread's newest
// session.
func (c *corpus) lookupSession(ref string) (located, error) {
	found, err := resolveSession(c.src, ref)
	if err == nil || !isNotFound(err) {
		return found, err
	}
	t, err := lookupThread(c.src, ref, err)
	if err != nil {
		return located{}, err
	}
	newest := t.held[len(t.held)-1]
	note := fmt.Sprintf("RuCode thread %s: this is its newest archived session", t.id)
	if others := t.ids()[:len(t.held)-1]; len(others) > 0 {
		note += "; also in the thread: " + strings.Join(others, " ")
	}
	c.threadNote = note + t.absent()
	return newest, nil
}

// filterThread widens a --session that names a thread to each of its sessions.
func (c *corpus) filterThread(f *searchFlags) error {
	ref := f.filter.session
	if _, ok := parseThreadRef(ref); !ok {
		return nil
	}
	every, err := c.everything()
	if err != nil {
		return err
	}
	_, err = resolveSession(every, ref)
	if err == nil || !isNotFound(err) {
		return err
	}
	t, err := lookupThread(every, ref, err)
	if err != nil {
		return err
	}
	f.filter.sessions = map[string]bool{}
	for _, id := range t.ids() {
		f.filter.sessions[id] = true
	}
	// Naming your own thread outranks the default exclusion, as naming your own
	// session does.
	f.filter.selves = slices.DeleteFunc(f.filter.selves, func(id string) bool { return f.filter.sessions[id] })
	c.threadNote = fmt.Sprintf("RuCode thread %s: --session matches its %d archived sessions%s",
		t.id, len(t.held), t.absent())
	return nil
}

func (f filter) inSession(t *schema.Turn) bool {
	if f.sessions != nil {
		return f.sessions[t.Session]
	}
	return strings.HasPrefix(t.Session, f.session)
}
