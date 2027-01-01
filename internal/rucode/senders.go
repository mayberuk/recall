// Package rucode asks RuCode's database who wrote the messages it delivered,
// which a transcript does not record.
package rucode

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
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
	// cannot truncate its log: so one statement, and a limit. A warm lookup takes
	// a fraction of a second; a cold one took 1.5 s alone at load 23, and over 3 s
	// beside the search that asked for it.
	queryTimeout = 10 * time.Second
	// A locked database is given up on well inside the time a search takes.
	busyTimeout = ".timeout 100"

	// A message reaches the transcript after RuCode stores it: measured, nearly
	// always within minutes, but a queued one waits out the running turn, which
	// has no bound. One that waited longer than the window stays unknown.
	clockSlack  = 5 * time.Second
	queueWindow = time.Hour

	answerCap = 256 << 20
)

// createdBy "user" is also on what buttons, guests and schedules send, and survives an agent's edit
// of a queued message. An edit's receipt names only the chat, hence the whole day it rules out.
const query = `
WITH link AS MATERIALIZED (
  SELECT DISTINCT thread_id, json_extract(payload_json, '$.nativeThreadRef.nativeId') AS sid
  FROM orchestration_v2_projection_provider_threads WHERE json_valid(payload_json)),
edit AS MATERIALIZED (
  SELECT aggregate_id AS thread_id, accepted_at FROM orchestration_command_receipts
  WHERE command_type = 'queued-run.edit'),
typed AS MATERIALIZED (
  SELECT message_id, thread_id, created_at, json_extract(payload_json, '$.text') AS text,
    replace(replace(replace(replace(json_extract(payload_json, '$.text'), ' ', ''), char(10), ''), char(13), ''), char(9), '') AS flat
  FROM orchestration_v2_projection_messages AS message
  WHERE role = 'user' AND json_valid(payload_json)
    AND json_extract(payload_json, '$.updatedAt') IS json_extract(payload_json, '$.createdAt')
    AND NOT EXISTS (SELECT 1 FROM edit WHERE edit.thread_id = message.thread_id
      AND julianday(message.created_at) - julianday(edit.accepted_at) BETWEEN 0 AND 1)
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
    AND (replace(replace(replace(replace(json_extract(payload_json, '$.text'), ' ', ''), char(10), ''), char(13), ''), char(9), '')
        IN (SELECT flat FROM typed)
      OR instr(json_extract(payload_json, '$.text'), '](t3-') > 0)
    AND message_id NOT IN (SELECT message_id FROM typed)),
sent AS (
  SELECT thread_id, created_at, json_extract(payload_json, '$.text') AS text
  FROM orchestration_v2_projection_messages
  WHERE role = 'user' AND json_valid(payload_json)
    AND (json_extract(payload_json, '$.createdBy') = 'agent'
      OR json_extract(payload_json, '$.scheduledTaskId') IS NOT NULL)
    AND ltrim(json_extract(payload_json, '$.text'), char(32, 9, 10, 13)) LIKE '/%')
SELECT 'link' AS k, thread_id AS thread, sid AS v, NULL AS text FROM link WHERE sid IS NOT NULL
UNION ALL SELECT 'typed', thread_id, created_at, text FROM typed
UNION ALL SELECT 'other', thread_id, NULL, text FROM other
UNION ALL SELECT 'sent', thread_id, created_at, text FROM sent`

// The query reads every user message, scattered through a database of many gigabytes: 22 s from an
// empty file cache. This many readers side by side fetch them into it in about 1 s.
const readers = 8

// warmQuery reads one reader's share of those messages and answers with how many it read.
func warmQuery(share int) string {
	return fmt.Sprintf(`SELECT count(length(m.payload_json))
FROM (SELECT rowid AS r FROM orchestration_v2_projection_messages WHERE role = 'user') AS o
CROSS JOIN orchestration_v2_projection_messages AS m ON m.rowid = o.r
WHERE o.r %% %d = %d`, readers, share)
}

// buttonPrompts start messages RuCode words itself and sends when the person
// presses a button. The first of them carries the agent's own plan.
var buttonPrompts = []string{
	"PLEASE IMPLEMENT THIS PLAN:\n",
	"[User attached one or more files without additional text.",
}

// resumeText is all an older RuCode server's Resume button stores.
const resumeText = "Continue where you left off."

var (
	// RuCode's links to what a message quotes or attaches, and the labels it puts
	// in their place in the text it sends to the agent.
	contextLink  = regexp.MustCompile(`!?\[(?:[^\[\]\n]|\[[^\[\]\n]*\])*\]\(t3-[a-z-]+://[^)\s]*\)`)
	contextLabel = regexp.MustCompile(`\[[^\[\]\n]*; ref=[^\[\]\n]*\]|\[assistant-quote-\d+\]`)
)

type message struct {
	at  time.Time
	key string
	// shared marks typed words someone else also sent in the session.
	shared bool
	// linked marks a message whose transcript turn carries a label for its link.
	linked bool
}

// Senders answers for one run. It reads the database at most once, when first
// asked about a message, and is safe for concurrent use. A nil one asks nothing.
type Senders struct {
	path    string
	timeout time.Duration
	once    sync.Once

	typed   map[string][]message // by session id
	sent    map[string][]message // commands agents and schedules sent, likewise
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

// Attribute names the sender of a turn filed as of unknown sender, leaving it
// unknown when nothing proves one, and takes a turn off the person when RuCode
// shows someone else sent it.
func (s *Senders) Attribute(t *schema.Turn) {
	switch {
	case t.Author == schema.AuthorUnknown:
		s.name(t)
	case t.Author == schema.AuthorHuman && t.Tier == schema.TierConversation:
		s.correct(t)
	}
}

func (s *Senders) name(t *schema.Turn) {
	if a := strip.RuCodeNote(t.Text); a != schema.AuthorUnknown {
		t.Author = a
		return
	}
	if t.Tier != schema.TierConversation {
		return
	}
	s.once.Do(s.load)
	if _, alone := match(s.typed[t.Session], t.TS, strip.WithoutAppended(t.Text)); alone {
		t.Author = schema.AuthorHuman
	}
}

// correct undoes two ways a message someone else sent reads as the person's: an
// older recall filed it before it knew RuCode's sender line, and a slash command
// counts as typed whoever sent it.
func (s *Senders) correct(t *schema.Turn) {
	if a := strip.RuCodeHeadLine(t.Text); a != schema.AuthorUnknown {
		t.Author = a
		return
	}
	if !strings.HasPrefix(t.Text, "/") {
		return
	}
	s.once.Do(s.load)
	words := strip.WithoutNoteAfter(t.Text)
	if sent, _ := match(s.sent[t.Session], t.TS, words); !sent {
		return
	}
	if typed, _ := match(s.typed[t.Session], t.TS, words); typed {
		t.Author = schema.AuthorUnknown
		return
	}
	t.Author = schema.AuthorAgent
}

// match reports whether rows hold these words, sent at a time the turn can
// answer to, and whether one of those rows is nobody else's.
func match(rows []message, ts, words string) (found, alone bool) {
	if len(rows) == 0 {
		return false, false
	}
	at, err := time.Parse(time.RFC3339, ts)
	if err != nil {
		return false, false
	}
	var key string
	labeled := contextLabel.MatchString(words)
	for _, m := range rows {
		if d := at.Sub(m.at); d < -clockSlack || d > queueWindow {
			continue
		}
		if key == "" {
			if key = squeeze(contextLabel.ReplaceAllString(words, "")); key == "" {
				return false, false
			}
		}
		if m.key == key && (labeled || !m.linked) {
			found, alone = true, alone || !m.shared
		}
	}
	return found, alone
}

// spacing is what the query's comparison drops. Dropping more here would match
// words it had told apart.
var spacing = strings.NewReplacer(" ", "", "\n", "", "\r", "", "\t", "")

// squeeze drops the spacing, which RuCode's rewriting of a message moves, and
// returns "" for what has no word left to compare.
func squeeze(s string) string {
	s = spacing.Replace(s)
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
	flags := []string{"-batch", "-readonly", "-init", os.DevNull, "-cmd", busyTimeout}
	// A reader that fails only leaves the query slower, and the query reports what is wrong.
	var warm sync.WaitGroup
	for share := range readers {
		warm.Go(func() {
			cmd := exec.CommandContext(ctx, sqlite, append(slices.Clip(flags), uri, warmQuery(share))...)
			cmd.WaitDelay = time.Second
			_ = cmd.Run()
		})
	}
	warm.Wait()
	cmd := exec.CommandContext(ctx, sqlite, append(slices.Clip(flags), "-json", uri, query)...)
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
	var typed, other, sent []gjson.Result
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
		case "sent":
			sent = append(sent, row)
		}
		return true
	})

	// Words someone else also sent in a session cannot be told apart there.
	repeated := map[[2]string]bool{}
	for _, row := range other {
		for _, sid := range sessions[row.Get("thread").String()] {
			repeated[[2]string{sid, keyOf(row.Get("text").String())}] = true
		}
	}

	file := func(rows []gjson.Result, into map[string][]message, shared func(sid, text string) bool) {
		for _, row := range rows {
			text := row.Get("text").String()
			at, err := time.Parse(time.RFC3339, row.Get("v").String())
			if err != nil || pressed(text) {
				continue
			}
			key := keyOf(text)
			if key == "" {
				continue
			}
			for _, sid := range sessions[row.Get("thread").String()] {
				into[sid] = append(into[sid], message{at: at, key: key, shared: shared(sid, key), linked: contextLink.MatchString(text)})
			}
		}
	}
	s.typed, s.sent = map[string][]message{}, map[string][]message{}
	file(typed, s.typed, func(sid, key string) bool { return repeated[[2]string{sid, key}] })
	file(sent, s.sent, func(string, string) bool { return false })
}

// keyOf is what a stored message and a transcript turn are compared by.
func keyOf(text string) string { return squeeze(contextLink.ReplaceAllString(text, "")) }

func pressed(text string) bool {
	if text == resumeText {
		return true
	}
	for _, p := range buttonPrompts {
		if strings.HasPrefix(text, p) {
			return true
		}
	}
	return false
}
