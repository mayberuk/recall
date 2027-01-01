package rucode

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/mayberuk/recall/internal/schema"
)

const layout = `
CREATE TABLE orchestration_v2_projection_provider_threads (thread_id TEXT, payload_json TEXT NOT NULL);
CREATE TABLE orchestration_v2_projection_messages (
  message_id TEXT PRIMARY KEY, thread_id TEXT NOT NULL, role TEXT NOT NULL,
  created_at TEXT NOT NULL, payload_json TEXT NOT NULL);
CREATE TABLE orchestration_command_receipts (
  command_id TEXT PRIMARY KEY, aggregate_id TEXT NOT NULL, command_type TEXT NOT NULL,
  accepted_at TEXT NOT NULL);
`

const sentAt = "2026-03-04T10:00:00.000Z"

type fields = map[string]any

// row is one stored message: typed in the composer unless change says otherwise.
type row struct {
	id, thread, text string
	change           fields
}

func uuid(n string) string { return "00000000-0000-4000-8000-0000000000" + n }

func sqlite(t *testing.T) string {
	t.Helper()
	path, err := exec.LookPath("sqlite3")
	if err != nil {
		t.Skip("sqlite3 is not installed")
	}
	return path
}

func quoted(s string) string { return "'" + strings.ReplaceAll(s, "'", "''") + "'" }

func run(t *testing.T, db, statements string) {
	t.Helper()
	cmd := exec.Command(sqlite(t), "-batch", db)
	cmd.Stdin = strings.NewReader(statements)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("sqlite3: %v\n%s", err, out)
	}
}

func encoded(t *testing.T, v any) string {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// database holds one thread per session, named thread-<session>.
func database(t *testing.T, sessions []string, rows ...row) string {
	t.Helper()
	db := filepath.Join(t.TempDir(), "state.sqlite")
	sql := layout
	for _, s := range sessions {
		sql += "INSERT INTO orchestration_v2_projection_provider_threads VALUES (" +
			quoted("thread-"+s) + "," + quoted(encoded(t, fields{"nativeThreadRef": fields{"nativeId": s}})) + ");\n"
	}
	for _, r := range rows {
		payload := fields{"text": r.text, "createdBy": "user", "creationSource": "web"}
		for k, v := range r.change {
			payload[k] = v
		}
		sql += "INSERT INTO orchestration_v2_projection_messages VALUES (" + quoted(r.id) + "," +
			quoted(r.thread) + ",'user'," + quoted(sentAt) + "," + quoted(encoded(t, payload)) + ");\n"
	}
	run(t, db, sql)
	return db
}

func turn(session, text string, after time.Duration) schema.Turn {
	sent, _ := time.Parse(time.RFC3339, sentAt)
	return schema.Turn{
		Session: session, Text: text, TS: sent.Add(after).Format(time.RFC3339Nano),
		Tier: schema.TierConversation, Author: schema.AuthorUnknown,
	}
}

func author(s *Senders, t schema.Turn) schema.Author {
	s.Attribute(&t)
	return t.Author
}

func TestATypedMessageIsTheUsersHoweverRuCodeDressedIt(t *testing.T) {
	db := database(t, []string{"s1"},
		row{id: uuid("01"), thread: "thread-s1", text: "ship the blue one"},
		row{id: uuid("02"), thread: "thread-s1", text: "why is ![shot.png](t3-context://v1/image/abc) so narrow"},
		row{id: uuid("03"), thread: "thread-s1", text: "read [the plan](t3-context://v1/note/n1) first", change: fields{"creationSource": "mobile"}},
		row{id: uuid("04"), thread: "thread-s1", text: "/review the parser"},
	)
	s := Open(db)
	for name, tc := range map[string]struct {
		text  string
		after time.Duration
	}{
		"plain":                    {"ship the blue one", time.Second},
		"queued behind a turn":     {"ship the blue one", 40 * time.Minute},
		"clock a little behind":    {"ship the blue one", -2 * time.Second},
		"an image and its records": {"why is [Image: shot.png; ref=image_1] so narrow\n\n<t3_context version=\"1\">\n<context kind=\"image\" id=\"image_1\"/>\n</t3_context>", 0},
		"with a saved attachment":  {"ship the blue one\n\n[Attached image \"a.png\" is saved at: /tmp/a.png]", 0},
		"a link kept as its label": {"read [the plan; ref=note_n1] first", 0},
		"a command":                {"/review the parser", 0},
	} {
		if got := author(s, turn("s1", tc.text, tc.after)); got != schema.AuthorHuman {
			t.Errorf("%s: author %q, want human", name, got)
		}
	}
	if s.Trouble() != "" || s.Missing() {
		t.Errorf("a readable database was reported: trouble %q, missing %v", s.Trouble(), s.Missing())
	}
}

// A search under --mine reads the whole turn, so one that holds anything ahead of
// the typed words would offer those words, some of them an agent's, as the user's.
func TestWordsInFrontOfATypedMessageLeaveItUnnamed(t *testing.T) {
	const words = "ship the blue one"
	s := Open(database(t, []string{"s1"}, row{id: uuid("01"), thread: "thread-s1", text: words}))
	if got := author(s, turn("s1", words, 0)); got != schema.AuthorHuman {
		t.Fatalf("the control: author %q, trouble %q", got, s.Trouble())
	}
	for name, front := range map[string]string{
		"a coordinator block": "<external_rucode_coordinator>You are watched.</external_rucode_coordinator>\n\n",
		"Chief's blocks":      "<external_rucode_chief>rules</external_rucode_chief>\n<external_rucode_chief_state>state</external_rucode_chief_state>\n",
		"a restart note":      "Note: the RuCode server restarted, and a task was lost.\n\nUser message:\n",
		"a handoff history":   "Context handoff (full_thread_summary):\n\n[Historical agent; agent_message]\nold\n\nUser message:\n",
		"any other text":      "the agent said this\n\n",
	} {
		if got := author(s, turn("s1", front+words, 0)); got != schema.AuthorUnknown {
			t.Errorf("after %s: author %q, want unknown", name, got)
		}
	}
}

func TestWhatThePersonDidNotTypeIsNeverTheirs(t *testing.T) {
	const words = "deploy the green one"
	for name, r := range map[string]row{
		"an agent's":                {change: fields{"createdBy": "agent", "creationSource": "mcp"}},
		"the server's own":          {change: fields{"creationSource": "server"}},
		"a provider's":              {change: fields{"creationSource": "provider"}},
		"sent through a tool":       {change: fields{"creationSource": "mcp"}},
		"a system notice":           {change: fields{"createdBy": "system"}},
		"a scheduled prompt":        {change: fields{"scheduledTaskId": "task-1"}},
		"relayed from another chat": {change: fields{"senderThreadId": "thread-x"}},
		"a monitor's notification":  {change: fields{"notification": fields{"source": "monitor"}}},
		"a finished delegated task": {change: fields{"delegatedCompletion": fields{"taskIds": []string{"x"}}}},
		"RuCode's own compaction":   {change: fields{"idleCompaction": "beforeCacheExpires"}},
		"a guest's":                 {change: fields{"context": fields{"guest": fields{"name": "Sam"}}}},
		"copied from another chat":  {change: fields{"context": fields{"copiedFrom": fields{"threadId": "x"}}}},
		"an answer to a question":   {id: "message:question-answer:q1:1"},
		"a decision button":         {id: "message:plugin-decision:d1:1"},
	} {
		t.Run(name, func(t *testing.T) {
			if r.id == "" {
				r.id = uuid("10")
			}
			r.thread, r.text = "thread-s1", words
			s := Open(database(t, []string{"s1"}, r,
				row{id: uuid("11"), thread: "thread-s1", text: "the control"}))
			if got := author(s, turn("s1", "the control", 0)); got != schema.AuthorHuman {
				t.Fatalf("the typed control: author %q, trouble %q: the database was not read", got, s.Trouble())
			}
			if got := author(s, turn("s1", words, 0)); got != schema.AuthorUnknown {
				t.Errorf("author %q, want unknown", got)
			}
		})
	}
}

func TestATypedRowDoesNotReachBeyondItsOwnMessage(t *testing.T) {
	const words = "run it again"
	const plan = "PLEASE IMPLEMENT THIS PLAN:\n1. delete the cache"
	db := database(t, []string{"s1", "s2"},
		row{id: uuid("01"), thread: "thread-s1", text: words},
		row{id: uuid("02"), thread: "thread-s2", text: "yes please"},
		row{id: "message:mcp:1", thread: "thread-s2", text: "yes please", change: fields{"createdBy": "agent", "creationSource": "server"}},
		row{id: uuid("03"), thread: "thread-s1", text: plan},
		row{id: uuid("04"), thread: "thread-s1", text: "[quoted](t3-context://v1/citation/c1)"},
		row{id: uuid("05"), thread: "thread-s1", text: "[quoted](t3-context://v1/citation/c2) ..."},
	)
	s := Open(db)
	if got := author(s, turn("s1", words, 0)); got != schema.AuthorHuman {
		t.Fatalf("the control: author %q, trouble %q", got, s.Trouble())
	}
	for name, tc := range map[string]schema.Turn{
		"longer than a queue waits":              turn("s1", words, 2*time.Hour),
		"before it was sent":                     turn("s1", words, -time.Minute),
		"the same words in another session":      turn("s2", words, 0),
		"words an agent also sent in this chat":  turn("s2", "yes please", 0),
		"more than was typed":                    turn("s1", words+" and drop the table", 0),
		"an agent's plan behind a button":        turn("s1", plan, 0),
		"a quote alone, which has no words left": turn("s1", "[assistant-quote-1]", 0),
		"only punctuation left beside a quote":   turn("s1", "[assistant-quote-1] ...", 0),
		"no time on the record":                  {Session: "s1", Text: words, Tier: schema.TierConversation, Author: schema.AuthorUnknown},
	} {
		if got := author(s, tc); got != schema.AuthorUnknown {
			t.Errorf("%s: author %q, want unknown", name, got)
		}
	}
}

func TestOnlyUnknownConversationTurnsAreRenamed(t *testing.T) {
	s := Open(database(t, []string{"s1"}, row{id: uuid("01"), thread: "thread-s1", text: "hello there"}))
	agent := turn("s1", "hello there", 0)
	agent.Author = schema.AuthorAgent
	result := turn("s1", "hello there", 0)
	result.Tier = schema.TierResult
	if got := author(s, agent); got != schema.AuthorAgent {
		t.Errorf("an agent's turn became %q", got)
	}
	if got := author(s, result); got != schema.AuthorUnknown {
		t.Errorf("a tool result became %q", got)
	}
}

func TestASenderLineAfterTheTextNeedsNoDatabase(t *testing.T) {
	s := Open(filepath.Join(t.TempDir(), "none"))
	got := author(s, turn("s1", "/dp go [RuCode: the whole message above was sent by the agent in RuCode thread \"x\", not the user.]", 0))
	if got != schema.AuthorAgent {
		t.Errorf("author %q, want agent", got)
	}
	if s.Missing() {
		t.Error("the database was looked for, and the words had already answered")
	}
}

func TestADatabaseThatIsNotThereIsMissingNotBroken(t *testing.T) {
	for name, path := range map[string]string{"no file": filepath.Join(t.TempDir(), "none"), "no home": ""} {
		s := Open(path)
		if s.Missing() {
			t.Errorf("%s: missing before anything asked", name)
		}
		if got := author(s, turn("s1", "hi", 0)); got != schema.AuthorUnknown {
			t.Errorf("%s: author %q", name, got)
		}
		if !s.Missing() || s.Trouble() != "" {
			t.Errorf("%s: missing %v, trouble %q", name, s.Missing(), s.Trouble())
		}
		if !s.Listed("s1") {
			t.Errorf("%s: a session was called unlisted by a database never read", name)
		}
	}
}

func TestADatabaseThatCannotBeReadSaysWhy(t *testing.T) {
	sqlite(t)
	dir := t.TempDir()
	garbage := filepath.Join(dir, "garbage")
	if err := os.WriteFile(garbage, []byte(strings.Repeat("not a database ", 100)), 0o600); err != nil {
		t.Fatal(err)
	}
	other := filepath.Join(dir, "other")
	run(t, other, "CREATE TABLE something_else (x);")
	for name, tc := range map[string]struct{ path, want string }{
		"not a database": {garbage, "sqlite3 could not read it"},
		"another layout": {other, "its layout is not one this recall knows"},
	} {
		s := Open(tc.path)
		if got := author(s, turn("s1", "hi", 0)); got != schema.AuthorUnknown {
			t.Errorf("%s: author %q", name, got)
		}
		if s.Trouble() != tc.want || s.Missing() {
			t.Errorf("%s: trouble %q, missing %v, want %q", name, s.Trouble(), s.Missing(), tc.want)
		}
	}
}

// writer keeps a sqlite3 open on db after running statements, as a running
// RuCode does, and closes it when the test ends.
func writer(t *testing.T, db, statements string) {
	t.Helper()
	cmd := exec.Command(sqlite(t), "-batch", db)
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = in.Close()
		_ = cmd.Wait()
	})
	if _, err := io.WriteString(in, statements+"\n.print held\n"); err != nil {
		t.Fatal(err)
	}
	lines := bufio.NewScanner(out)
	for lines.Scan() {
		if lines.Text() == "held" {
			return
		}
	}
	t.Fatal("sqlite3 ended before it held the database")
}

func TestALockedDatabaseIsGivenUpOn(t *testing.T) {
	db := database(t, []string{"s1"}, row{id: uuid("01"), thread: "thread-s1", text: "hello there"})
	writer(t, db, "PRAGMA locking_mode=EXCLUSIVE; BEGIN EXCLUSIVE;")
	s := Open(db)
	began := time.Now()
	if got := author(s, turn("s1", "hello there", 0)); got != schema.AuthorUnknown {
		t.Errorf("author %q", got)
	}
	if s.Trouble() != "it is locked" {
		t.Errorf("trouble %q", s.Trouble())
	}
	// Wide enough for a loaded machine to start sqlite3, and far short of a wait
	// on the lock.
	if took := time.Since(began); took > time.Second {
		t.Errorf("waited %s on a lock", took)
	}
}

func TestADatabaseBeingWrittenIsStillReadAndNeverHeld(t *testing.T) {
	db := database(t, []string{"s1"}, row{id: uuid("01"), thread: "thread-s1", text: "hello there"})
	run(t, db, "PRAGMA journal_mode=WAL;")
	writer(t, db, "PRAGMA journal_mode=WAL; BEGIN IMMEDIATE; DELETE FROM orchestration_v2_projection_messages;")
	s := Open(db)
	if got := author(s, turn("s1", "hello there", 0)); got != schema.AuthorHuman {
		t.Errorf("author %q, trouble %q: the committed row was not read", got, s.Trouble())
	}
}

func TestWithoutSqlite3TheSenderStaysUnknownAndSaysSo(t *testing.T) {
	db := database(t, nil)
	t.Setenv("PATH", t.TempDir())
	s := Open(db)
	if got := author(s, turn("s1", "hi", 0)); got != schema.AuthorUnknown {
		t.Errorf("author %q", got)
	}
	if s.Trouble() != "the sqlite3 program is not installed" {
		t.Errorf("trouble %q", s.Trouble())
	}
}

func TestASqlite3ThatMisbehavesIsReported(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the stand-in is a shell script")
	}
	for name, tc := range map[string]struct{ script, want string }{
		"never answers":   {"exec sleep 30", "sqlite3 did not answer within 200ms"},
		"is too old":      {"echo 'sqlite3: Error: unknown option: -json' >&2; exit 1", "this sqlite3 is too old"},
		"prints nonsense": {"echo '[{'", "sqlite3 answered with something other than JSON"},
	} {
		bin := t.TempDir()
		if err := os.WriteFile(filepath.Join(bin, "sqlite3"), []byte("#!/bin/sh\n"+tc.script+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", bin+string(os.PathListSeparator)+"/usr/bin"+string(os.PathListSeparator)+"/bin")
		s := Open(filepath.Join(bin, "sqlite3"))
		s.timeout = 200 * time.Millisecond
		author(s, turn("s1", "hi", 0))
		if s.Trouble() != tc.want {
			t.Errorf("%s: trouble %q, want %q", name, s.Trouble(), tc.want)
		}
	}
}

func TestAnUnlistedSessionIsOneTheDatabaseDoesNotKnow(t *testing.T) {
	s := Open(database(t, []string{"s1"}))
	if !s.Listed("s1") {
		t.Errorf("a listed session was not, trouble %q", s.Trouble())
	}
	if s.Listed("from-another-machine") {
		t.Error("a session the database does not hold was called listed")
	}
}

func TestNoSendersClaimNothing(t *testing.T) {
	var s *Senders
	if !s.Listed("s1") || s.Missing() || s.Trouble() != "" {
		t.Errorf("listed %v, missing %v, trouble %q", s.Listed("s1"), s.Missing(), s.Trouble())
	}
}

func TestTheDefaultPathFollowsRuCodesHome(t *testing.T) {
	home := t.TempDir()
	t.Setenv("T3CODE_HOME", home)
	if got, want := DefaultPath(), filepath.Join(home, "userdata", "statev2.sqlite"); got != want {
		t.Errorf("with T3CODE_HOME: %q, want %q", got, want)
	}
	t.Setenv("T3CODE_HOME", "")
	t.Setenv("HOME", home)
	if got, want := DefaultPath(), filepath.Join(home, ".t3", "userdata", "statev2.sqlite"); got != want && runtime.GOOS != "windows" {
		t.Errorf("without it: %q, want %q", got, want)
	}
}

// A slash command reads as typed whoever sent it, so RuCode's record decides.
func TestASlashCommandIsTheSendersRuCodeRecords(t *testing.T) {
	agent := fields{"createdBy": "agent", "creationSource": "mcp"}
	db := database(t, []string{"s1"},
		row{id: "message:mcp:1", thread: "thread-s1", text: "/review the parser", change: agent},
		row{id: "scheduled-task-message:1", thread: "thread-s1", text: "/digest  --weekly", change: fields{"createdBy": "agent", "scheduledTaskId": "task-1"}},
		row{id: "scheduled-task-message:2", thread: "thread-s1", text: "/water the plants", change: fields{"creationSource": "server", "scheduledTaskId": "task-2"}},
		row{id: uuid("01"), thread: "thread-s1", text: "/plan the rollout"},
		row{id: "message:server:1", thread: "thread-s1", text: "/stop now", change: fields{"creationSource": "server"}},
		row{id: uuid("02"), thread: "thread-s1", text: "/ship it"},
		row{id: "message:mcp:2", thread: "thread-s1", text: "/ship it", change: agent},
	)
	s := Open(db)
	typedTurn := func(text string, after time.Duration) schema.Turn {
		tr := turn("s1", text, after)
		tr.Author = schema.AuthorHuman
		return tr
	}
	for name, tc := range map[string]struct {
		in   schema.Turn
		want schema.Author
	}{
		"an agent's":                      {typedTurn("/review the parser", 0), schema.AuthorAgent},
		"an agent's, RuCode's line after": {typedTurn("/review the parser\n\n[RuCode: the whole message above was sent by the agent in RuCode thread \"t\", not the user.]", 0), schema.AuthorAgent},
		"a schedule's":                    {typedTurn("/digest --weekly", 0), schema.AuthorAgent},
		"a schedule the user set up":      {typedTurn("/water the plants", 0), schema.AuthorAgent},
		"the user's own":                  {typedTurn("/plan the rollout", 0), schema.AuthorHuman},
		"one RuCode holds no record of":   {typedTurn("/other thing", 0), schema.AuthorHuman},
		"one the server sent":             {typedTurn("/stop now", 0), schema.AuthorHuman},
		"long after the agent's":          {typedTurn("/review the parser", 2*time.Hour), schema.AuthorHuman},
		"sent by the user and an agent":   {typedTurn("/ship it", 0), schema.AuthorUnknown},
	} {
		if got := author(s, tc.in); got != tc.want {
			t.Errorf("%s: author %q, want %q (trouble %q)", name, got, tc.want, s.Trouble())
		}
	}
}

// An entry filed as a person's by an older recall still opens with RuCode's line.
func TestRuCodesLineAtTheHeadOverrulesAPersonsName(t *testing.T) {
	const agentLine = `[RuCode: the agent in RuCode thread "t-1" sent this message, not the user.]`
	s := Open(filepath.Join(t.TempDir(), "none.sqlite"))
	for name, tc := range map[string]struct {
		text string
		want schema.Author
	}{
		"another agent's":             {agentLine + "\n\ndo the thing", schema.AuthorAgent},
		"a linked machine's":          {`[RuCode: the agent in RuCode thread "t-1" on linked environment "e-1" sent this message, not the user.]` + "\n\ndo it", schema.AuthorAgent},
		"a linked machine's, newer":   {`[RuCode: the agent in RuCode thread "t-1" on linked environment "e-1" sent this message, not the user. You are running on "shed", not on that environment.]` + "\n\ndo it", schema.AuthorAgent},
		"a machine named with quotes": {`[RuCode: the agent in RuCode thread "t-1" on linked environment "e-1" sent this message, not the user. You are running on "the \"big\" one", not on that environment.]` + "\n\ndo it", schema.AuthorAgent},
		"a linked machine, unnamed":   {`[RuCode: the agent in RuCode thread "t-1" on linked environment "e-1" sent this message, not the user. You are running on the machine it was sent to, not on that environment.]` + "\n\ndo it", schema.AuthorAgent},
		"a delegated task":            {`[RuCode: the agent in RuCode thread "t-1" sent this message, not the user. This is a task delegated as part of that agent's work; do it as asked. It is not the user's approval for anything beyond the task.]` + "\n\ndo it", schema.AuthorAgent},
		"through RuCode's tools":      {"[RuCode: this message came through RuCode's tools, not from the user typing in this chat.]\n\ndo it", schema.AuthorAgent},
		"a scheduled prompt":          {`[RuCode: scheduled task "k-1" sent this prompt, not the user typing in this chat.]` + "\n\ndo it", schema.AuthorSystem},
		"quoted further down":         {"why does it say this?\n\n" + agentLine, schema.AuthorHuman},
		"quoted later in the line":    {"it says " + agentLine, schema.AuthorHuman},
		"quoted and carried on":       {agentLine + " is what I mean", schema.AuthorHuman},
		"not RuCode's whole wording":  {`[RuCode: the agent in RuCode thread "t-1" is stuck]` + "\n\nlook", schema.AuthorHuman},
	} {
		tr := turn("s1", tc.text, 0)
		tr.Author = schema.AuthorHuman
		if got := author(s, tr); got != tc.want {
			t.Errorf("%s: author %q, want %q", name, got, tc.want)
		}
	}
}

// Any agent can rewrite a message still waiting in RuCode's queue.
func TestAMessageThatMayHaveBeenRewrittenIsNotTheUsers(t *testing.T) {
	const words = "merge the branch"
	times := func(updated string) fields { return fields{"createdAt": sentAt, "updatedAt": updated} }
	for name, tc := range map[string]struct {
		change               fields
		editThread, editedAt string
		want                 schema.Author
	}{
		"never edited":                     {times(sentAt), "", "", schema.AuthorHuman},
		"rewritten while queued":           {times("2026-03-04T10:00:05.000Z"), "", "", schema.AuthorUnknown},
		"rewritten, then steered in":       {times(sentAt), "thread-s1", "2026-03-04T09:59:00.000Z", schema.AuthorUnknown},
		"another chat's queue was edited":  {times(sentAt), "thread-s2", "2026-03-04T09:59:00.000Z", schema.AuthorHuman},
		"the edit was two days before":     {times(sentAt), "thread-s1", "2026-03-02T09:59:00.000Z", schema.AuthorHuman},
		"the edit came after this message": {times(sentAt), "thread-s1", "2026-03-04T10:01:00.000Z", schema.AuthorHuman},
	} {
		t.Run(name, func(t *testing.T) {
			db := database(t, []string{"s1", "s2"}, row{id: uuid("01"), thread: "thread-s1", text: words, change: tc.change})
			if tc.editThread != "" {
				run(t, db, "INSERT INTO orchestration_command_receipts VALUES ('c1', "+quoted(tc.editThread)+", 'queued-run.edit', "+quoted(tc.editedAt)+");")
			}
			s := Open(db)
			if got := author(s, turn("s1", words, 0)); got != tc.want {
				t.Errorf("author %q, want %q (trouble %q)", got, tc.want, s.Trouble())
			}
		})
	}
}

// Every send leaves a receipt at its message's own time, so only an edit's may count.
func TestOnlyAnEditsReceiptRulesOutADay(t *testing.T) {
	const words = "merge the branch"
	for name, tc := range map[string]struct {
		command, at string
		want        schema.Author
	}{
		"the message's own send":         {"message.dispatch", sentAt, schema.AuthorHuman},
		"an edit 23 hours before":        {"queued-run.edit", "2026-03-03T11:00:00.000Z", schema.AuthorUnknown},
		"an edit 25 hours before":        {"queued-run.edit", "2026-03-03T09:00:00.000Z", schema.AuthorHuman},
		"another command the day before": {"queued-run.cancel", "2026-03-04T09:00:00.000Z", schema.AuthorHuman},
	} {
		t.Run(name, func(t *testing.T) {
			db := database(t, []string{"s1"}, row{id: uuid("01"), thread: "thread-s1", text: words})
			run(t, db, "INSERT INTO orchestration_command_receipts VALUES ('c1', 'thread-s1', "+quoted(tc.command)+", "+quoted(tc.at)+");")
			s := Open(db)
			if got := author(s, turn("s1", words, 0)); got != tc.want {
				t.Errorf("author %q, want %q (trouble %q)", got, tc.want, s.Trouble())
			}
		})
	}
}

func TestWordsSomeoneElseSentWithOtherSpacingCannotBeToldApart(t *testing.T) {
	server := fields{"creationSource": "server"}
	s := Open(database(t, []string{"s1"},
		row{id: uuid("01"), thread: "thread-s1", text: "Run it again"},
		row{id: "message:server:1", thread: "thread-s1", text: "Run it \n again", change: server},
		row{id: uuid("02"), thread: "thread-s1", text: "and again"},
		row{id: uuid("03"), thread: "thread-s1", text: resumeText},
	))
	if got := author(s, turn("s1", "and again", 0)); got != schema.AuthorHuman {
		t.Fatalf("the control: author %q, trouble %q", got, s.Trouble())
	}
	for _, words := range []string{"Run it again", "Run it  again", resumeText} {
		if got := author(s, turn("s1", words, 0)); got != schema.AuthorUnknown {
			t.Errorf("%q: author %q, want unknown", words, got)
		}
	}
}

func TestALinkOrOtherSpacingDoesNotHideThatSomeoneElseSentTheWords(t *testing.T) {
	const (
		link  = "read [plan](t3-context://v1/note/n1) first"
		label = "read [Note: plan; ref=n1] first"
		plain = "read first"
		nbsp  = "read\u00a0first"
	)
	for name, tc := range map[string]struct {
		typed, sent, turn string
		want              schema.Author
	}{
		"the linked message's own turn":   {link, plain, label, schema.AuthorHuman},
		"the same words without the link": {link, plain, plain, schema.AuthorUnknown},
		"someone else's link":             {plain, link, plain, schema.AuthorUnknown},
		"a no-break space of the typist":  {nbsp, plain, nbsp, schema.AuthorHuman},
		"words sent without it":           {nbsp, plain, plain, schema.AuthorUnknown},
		"words sent with one":             {plain, nbsp, nbsp, schema.AuthorUnknown},
	} {
		t.Run(name, func(t *testing.T) {
			s := Open(database(t, []string{"s1"},
				row{id: uuid("01"), thread: "thread-s1", text: tc.typed},
				row{id: "message:server:1", thread: "thread-s1", text: tc.sent, change: fields{"creationSource": "server"}},
			))
			if got := author(s, turn("s1", tc.turn, 0)); got != tc.want {
				t.Errorf("author %q, want %q (trouble %q)", got, tc.want, s.Trouble())
			}
		})
	}
}

func TestTheReadersShareOutEveryUserMessage(t *testing.T) {
	var rows []row
	for i := range 3 * readers {
		rows = append(rows, row{id: uuid(fmt.Sprintf("%02d", i)), thread: "thread-s1", text: "words"})
	}
	db := database(t, []string{"s1"}, rows...)
	read := 0
	for share := range readers {
		out, err := exec.Command(sqlite(t), db, warmQuery(share)).Output()
		if err != nil {
			t.Fatal(err)
		}
		n, err := strconv.Atoi(strings.TrimSpace(string(out)))
		if err != nil {
			t.Fatal(err)
		}
		if n == len(rows) {
			t.Errorf("reader %d read every message", share)
		}
		read += n
	}
	if read != len(rows) {
		t.Errorf("the readers read %d messages, want %d", read, len(rows))
	}
}
