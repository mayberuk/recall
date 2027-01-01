// Package rucode asks RuCode's database who wrote the messages it delivered,
// which a transcript does not record.
package rucode

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/tidwall/gjson"

	"github.com/mayberuk/recall/internal/schema"
	"github.com/mayberuk/recall/internal/strip"
)

const (
	// A WAL reader never blocks RuCode's writes, but while it reads, RuCode
	// cannot truncate its log: so one statement, and a short leash.
	queryTimeout = 3 * time.Second
	busyTimeout  = ".timeout 250"

	// A message reaches the transcript after RuCode stores it, later when it was
	// queued behind a running turn.
	clockSlack  = 5 * time.Second
	queueWindow = time.Hour

	answerCap = 256 << 20
)

// query lists each thread's sessions, the messages a person typed in RuCode's
// composer, and the other messages that repeat one of those word for word.
//
// createdBy "user" alone is not a person typing: RuCode writes it on what its
// server and its buttons send, on guests' messages and on scheduled ones. Only
// the composer's sources and its bare uuid ids count.
const query = `
WITH link AS MATERIALIZED (
  SELECT DISTINCT thread_id, json_extract(payload_json, '$.nativeThreadRef.nativeId') AS sid
  FROM orchestration_v2_projection_provider_threads WHERE json_valid(payload_json)),
typed AS MATERIALIZED (
  SELECT message_id, thread_id, created_at, json_extract(payload_json, '$.text') AS text
  FROM orchestration_v2_projection_messages
  WHERE role = 'user' AND json_valid(payload_json)
    AND json_extract(payload_json, '$.createdBy') = 'user'
    AND json_extract(payload_json, '$.scheduledTaskId') IS NULL
    AND json_extract(payload_json, '$.creationSource') IN ('web', 'mobile')
    AND message_id GLOB '????????-????-????-????-????????????'
    AND json_extract(payload_json, '$.senderThreadId') IS NULL
    AND json_extract(payload_json, '$.notification') IS NULL
    AND json_extract(payload_json, '$.delegatedCompletion') IS NULL
    AND json_extract(payload_json, '$.idleCompaction') IS NULL
    AND json_extract(payload_json, '$.context.guest') IS NULL
    AND json_extract(payload_json, '$.context.copiedFrom') IS NULL),
other AS (
  SELECT thread_id, json_extract(payload_json, '$.text') AS text
  FROM orchestration_v2_projection_messages
  WHERE role = 'user' AND json_valid(payload_json)
    AND thread_id IN (SELECT thread_id FROM link WHERE sid IN
      (SELECT sid FROM link WHERE thread_id IN (SELECT thread_id FROM typed)))
    AND json_extract(payload_json, '$.text') IN (SELECT text FROM typed)
    AND message_id NOT IN (SELECT message_id FROM typed))
SELECT 'link' AS k, thread_id AS thread, sid AS v, NULL AS text FROM link WHERE sid IS NOT NULL
UNION ALL SELECT 'typed', thread_id, created_at, text FROM typed
UNION ALL SELECT 'other', thread_id, NULL, text FROM other`

// buttonPrompts start messages RuCode words itself and sends when the person
// presses a button. The first of them carries the agent's own plan.
var buttonPrompts = []string{
	"PLEASE IMPLEMENT THIS PLAN:\n",
	"[User attached one or more files without additional text.",
}

var (
	// RuCode's links to what a message quotes or attaches, and the labels it puts
	// in their place in the text it sends to the agent.
	contextLink  = regexp.MustCompile(`!?\[(?:[^\[\]\n]|\[[^\[\]\n]*\])*\]\(t3-[a-z-]+://[^)\s]*\)`)
	contextLabel = regexp.MustCompile(`\[[^\[\]\n]*; ref=[^\[\]\n]*\]|\[assistant-quote-\d+\]`)
)

type message struct {
	at  time.Time
	key string
}

// Senders answers for one run. It reads the database at most once, when first
// asked about a message, and is safe for concurrent use. A nil one asks nothing.
type Senders struct {
	path    string
	timeout time.Duration
	once    sync.Once

	typed   map[string][]message // by session id
	listed  map[string]bool
	missing bool
	trouble string
}

// DefaultPath is where this login's RuCode keeps its database, "" when there is
// no home to look under.
func DefaultPath() string {
	home := os.Getenv("T3CODE_HOME")
	if home == "" {
		user, err := os.UserHomeDir()
		if err != nil {
			return ""
		}
		home = filepath.Join(user, ".t3")
	}
	return filepath.Join(home, "userdata", "statev2.sqlite")
}

// Open returns the senders recorded in the database at path. Nothing is read
// until a message of unknown sender asks.
func Open(path string) *Senders { return &Senders{path: path, timeout: queryTimeout} }

// Attribute names the sender of a turn filed as of unknown sender, and leaves it
// unknown when nothing proves one.
func (s *Senders) Attribute(t *schema.Turn) {
	if t.Author != schema.AuthorUnknown {
		return
	}
	if a := strip.RuCodeNote(t.Text); a != schema.AuthorUnknown {
		t.Author = a
		return
	}
	if t.Tier != schema.TierConversation {
		return
	}
	s.once.Do(s.load)
	if s.wasTyped(t) {
		t.Author = schema.AuthorHuman
	}
}

func (s *Senders) wasTyped(t *schema.Turn) bool {
	rows := s.typed[t.Session]
	if len(rows) == 0 {
		return false
	}
	at, err := time.Parse(time.RFC3339, t.TS)
	if err != nil {
		return false
	}
	var key string
	for _, m := range rows {
		if d := at.Sub(m.at); d < -clockSlack || d > queueWindow {
			continue
		}
		if key == "" {
			if key = squeeze(contextLabel.ReplaceAllString(strip.WithoutAppended(t.Text), "")); key == "" {
				return false
			}
		}
		if m.key == key {
			return true
		}
	}
	return false
}

// squeeze drops the spacing, which RuCode's rewriting of a message moves, and
// returns "" for what has no word left to compare.
func squeeze(s string) string {
	s = strings.Join(strings.Fields(s), "")
	if strings.IndexFunc(s, func(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) }) < 0 {
		return ""
	}
	return s
}

// Listed reports whether the database knows a session, and true when it could
// not be asked, so nothing is claimed about a session it never looked for.
func (s *Senders) Listed(session string) bool {
	if s == nil {
		return true
	}
	s.once.Do(s.load)
	return s.listed == nil || s.listed[session]
}

// Missing reports that a sender was looked for and there is no database here.
// Read it, and Trouble, only once the search has finished.
func (s *Senders) Missing() bool { return s != nil && s.missing }

// Trouble says why the database that is here could not be read, "" when it was
// read or never needed.
func (s *Senders) Trouble() string {
	if s == nil {
		return ""
	}
	return s.trouble
}

func (s *Senders) load() {
	if s.path == "" {
		s.missing = true
		return
	}
	if _, err := os.Stat(s.path); errors.Is(err, fs.ErrNotExist) {
		s.missing = true
		return
	}
	out, trouble := s.ask()
	if trouble != "" {
		s.trouble = trouble
		return
	}
	// sqlite3 prints nothing at all for no rows.
	if len(bytes.TrimSpace(out)) > 0 && !gjson.ValidBytes(out) {
		s.trouble = "sqlite3 answered with something other than JSON"
		return
	}
	s.index(gjson.ParseBytes(out))
}

type capped struct{ bytes.Buffer }

func (c *capped) Write(p []byte) (int, error) {
	if c.Len()+len(p) > answerCap {
		return 0, errors.New("answer too large")
	}
	return c.Buffer.Write(p)
}

func (s *Senders) ask() (out []byte, trouble string) {
	sqlite, err := exec.LookPath("sqlite3")
	if err != nil {
		return nil, "the sqlite3 program is not installed"
	}
	ctx, cancel := context.WithTimeout(context.Background(), s.timeout)
	defer cancel()
	uri := "file:" + (&url.URL{Path: filepath.ToSlash(s.path)}).EscapedPath() + "?mode=ro"
	// -init keeps a ~/.sqliterc from changing how the answer is printed.
	cmd := exec.CommandContext(ctx, sqlite, "-batch", "-readonly", "-init", os.DevNull, "-cmd", busyTimeout, "-json", uri, query)
	var stdout capped
	var stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	cmd.WaitDelay = time.Second
	err = cmd.Run()
	said := stderr.String()
	switch {
	case ctx.Err() != nil:
		return nil, "sqlite3 did not answer within " + s.timeout.String()
	case err == nil:
		return stdout.Bytes(), ""
	case strings.Contains(said, "locked") || strings.Contains(said, "busy"):
		return nil, "it is locked"
	case strings.Contains(said, "no such "):
		return nil, "its layout is not one this recall knows"
	case strings.Contains(said, "unknown option"):
		return nil, "this sqlite3 is too old"
	}
	return nil, "sqlite3 could not read it"
}

func (s *Senders) index(rows gjson.Result) {
	sessions := map[string][]string{} // by thread
	var typed, other []gjson.Result
	s.listed = map[string]bool{}
	rows.ForEach(func(_, row gjson.Result) bool {
		switch row.Get("k").String() {
		case "link":
			sid := row.Get("v").String()
			thread := row.Get("thread").String()
			sessions[thread] = append(sessions[thread], sid)
			s.listed[sid] = true
		case "typed":
			typed = append(typed, row)
		case "other":
			other = append(other, row)
		}
		return true
	})

	// A text someone else also sent in a session cannot be told apart there.
	repeated := map[[2]string]bool{}
	for _, row := range other {
		for _, sid := range sessions[row.Get("thread").String()] {
			repeated[[2]string{sid, row.Get("text").String()}] = true
		}
	}

	s.typed = map[string][]message{}
	for _, row := range typed {
		text := row.Get("text").String()
		at, err := time.Parse(time.RFC3339, row.Get("v").String())
		if err != nil || pressed(text) {
			continue
		}
		key := squeeze(contextLink.ReplaceAllString(text, ""))
		if key == "" {
			continue
		}
		for _, sid := range sessions[row.Get("thread").String()] {
			if !repeated[[2]string{sid, text}] {
				s.typed[sid] = append(s.typed[sid], message{at: at, key: key})
			}
		}
	}
}

func pressed(text string) bool {
	for _, p := range buttonPrompts {
		if strings.HasPrefix(text, p) {
			return true
		}
	}
	return false
}
