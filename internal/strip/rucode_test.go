package strip

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/mayberuk/recall/internal/schema"
)

func quoted(t *testing.T, s string) string {
	t.Helper()
	b, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

const (
	standing  = "<external_rucode_coordinator>\nstanding rules\n</external_rucode_coordinator>\n"
	mandate   = "<external_rucode_coordinator_mandate>\nthe mandate\n</external_rucode_coordinator_mandate>\n"
	threadOne = `[RuCode: the agent in RuCode thread "0af1" sent this message, not the user.]`
	restarted = "Note: the RuCode server restarted, and this background work was cancelled before it finished:\n- command: sleep"
)

// delivered is every message RuCode can deliver and who the rule says wrote it.
var delivered = []struct {
	name, text string
	want       schema.Author
}{
	{"an agent in another thread", threadOne + "\n\ncheck the build", schema.AuthorAgent},
	{"an agent on a linked environment",
		`[RuCode: the agent in RuCode thread "0af1" on linked environment "vps" sent this message, not the user.]` + "\n\ncheck", schema.AuthorAgent},
	{"an agent through the tools",
		"[RuCode: this message came through RuCode's tools, not from the user typing in this chat.]\n\ncheck", schema.AuthorAgent},
	{"a scheduled prompt",
		`[RuCode: scheduled task "nightly" sent this prompt, not the user typing in this chat.]` + "\n\ncheck", schema.AuthorSystem},

	{"an agent's command with its line after",
		`/dp go [RuCode: the whole message above was sent by the agent in RuCode thread "0af1", not the user.]`, schema.AuthorAgent},
	{"a linked agent's line on its own paragraph",
		`/goal ship` + "\n\n" + `[RuCode: the whole message above was sent by the agent in RuCode thread "0af1" on linked environment "vps", not the user. You are running on "desk", not on that environment.]`, schema.AuthorAgent},
	{"the tools' line after",
		"/compact [RuCode: the whole message above came through RuCode's tools, not from the user typing in this chat.]", schema.AuthorAgent},
	{"a scheduled command",
		`/sweep [RuCode: the whole message above was sent by scheduled task "nightly", not the user typing in this chat.]`, schema.AuthorSystem},
	{"a line after, then what RuCode appends",
		`/dp go [RuCode: the whole message above was sent by the agent in RuCode thread "0af1", not the user.]` +
			"\n\n<t3_context version=\"1\">\n</t3_context>\n\n[Attached image \"a.png\" is saved at: /tmp/a.png]", schema.AuthorAgent},
	{"an agent behind Chief's blocks",
		"<external_rucode_chief>\nrules\n</external_rucode_chief>\n" + threadOne + "\n\ncheck", schema.AuthorAgent},
	{"an agent behind a handoff history",
		"Context handoff (full_thread_summary):\n\nUser message:\nold\n\nUser message:\n" + threadOne + "\n\ncheck", schema.AuthorAgent},

	{"the trailing line quoted mid-message",
		`why does it end [RuCode: the whole message above was sent by the agent in RuCode thread "0af1", not the user.] here?`, schema.AuthorUnknown},
	{"the trailing line glued to a word",
		`x[RuCode: the whole message above was sent by the agent in RuCode thread "0af1", not the user.]`, schema.AuthorUnknown},
	{"another bracket after the words", "[RuCode: the whole message above was lost]", schema.AuthorUnknown},
	{"a person's message after a handoff history",
		"Context handoff (full_thread_summary):\n\n" + threadOne + "\n\nUser message:\ncarry on", schema.AuthorUnknown},

	{"a watched pull request", "Update on pull request #7 (https://github.com/a/b/pull/7), which RuCode is watching for you:\n- checks passed", schema.AuthorSystem},
	{"a merged pull request", "Pull request #7 (https://github.com/a/b/pull/7) was merged into main, so RuCode stopped watching it.", schema.AuthorSystem},
	{"a wake digest", "RuCode coordinator wake: 3 items since 10:00Z (urgent)\n- one", schema.AuthorSystem},
	{"one delegated task", "Delegated task node:delegated-task:abc (driver) in child thread thread:x [completed]:\ndone", schema.AuthorSystem},
	{"several delegated tasks", "Delegated tasks node:delegated-task:a, node:delegated-task:b reached terminal states.", schema.AuthorSystem},
	{"work cancelled by a restart", restarted, schema.AuthorSystem},
	{"work surviving a restart", "Note: the RuCode server restarted. This background work is still running; do not restart it:\n- x", schema.AuthorSystem},
	{"work cancelled by a runtime exit", "Note: the agent runtime process exited, and this background work was cancelled before it finished.", schema.AuthorSystem},
	{"a cut-short turn", "Continue where you left off. Your last turn was cut short, so a command may still be running.", schema.AuthorSystem},
	{"a command that outlived a restart", `Background command "wait for CI" finished after a RuCode restart (exit code not recorded). Output: /tmp/o`, schema.AuthorSystem},
	{"a Codex command that finished", "Background command completed (exit 1): make test", schema.AuthorSystem},
	{"a failed link", "Linking vps.example failed: That pairing code is unknown.. Call t3_environment_link again if the user still wants it.", schema.AuthorSystem},

	{"a finished link", "The user linked vps with full access. Pass environmentId env-1 to act there.", schema.AuthorSystem},

	{"a notice behind coordinator blocks", standing + mandate + "RuCode coordinator wake: 1 items since 10:00Z (urgent)", schema.AuthorSystem},
	{"an agent behind a coordinator block", standing + threadOne + "\n\ncheck", schema.AuthorAgent},
	{"a user's message behind a coordinator block", standing + "what did we decide?", schema.AuthorUnknown},
	{"a block with nothing after it", standing, schema.AuthorUnknown},
	{"a block that never closes", "<external_rucode_coordinator>\nRuCode coordinator wake: 1 items", schema.AuthorUnknown},

	{"a user's message behind a restart note", restarted + "\n\nUser message:\nwhat did we decide?", schema.AuthorUnknown},
	{"an agent behind a restart note", restarted + "\n\nUser message:\n" + threadOne + "\n\ncheck", schema.AuthorAgent},
	{"a user's message behind a stop note",
		"Note: Stop on this thread also stopped these delegated tasks:\n- x\n\nUser message:\ncarry on", schema.AuthorUnknown},

	{"agent words later in the message", "why does it say " + threadOne, schema.AuthorUnknown},
	{"notice words later in the message", "what is a RuCode coordinator wake: 3 items line?", schema.AuthorUnknown},
	{"a person's own note", "Note: the server restarted, check it", schema.AuthorUnknown},
	{"a person naming a pull request", "Pull request #7 (https://github.com/a/b/pull/7) is failing", schema.AuthorUnknown},
	{"a person naming a command", `Background command "make" keeps failing`, schema.AuthorUnknown},
	{"a person reporting a link", "The user linked their account, please check it", schema.AuthorUnknown},
	{"a bare resume", "Continue where you left off.", schema.AuthorUnknown},
}

func TestADeliveredMessagesAuthorIsReadFromRuCodesOwnWords(t *testing.T) {
	for _, tc := range delivered {
		t.Run(tc.name, func(t *testing.T) {
			record := func(fields string) string {
				return `{"type":"user","uuid":"u1","sessionId":"s1",` + fields + `,"message":{"role":"user","content":` + quoted(t, tc.text) + `}}`
			}
			for route, line := range map[string]string{
				"sent":   record(`"entrypoint":"t3-code","promptSource":"sdk"`),
				"queued": queuedLine("prompt", quoted(t, tc.text), `,"entrypoint":"t3-code"`, ""),
			} {
				got := stripLine(t, line)
				if len(got) != 1 || got[0].Author != tc.want || got[0].Text != tc.text {
					t.Errorf("%s: got %s, want the words as written, by %s", route, strings.TrimSpace(format(got)), tc.want)
				}
			}
			// A message typed in a terminal is never judged by its words.
			for route, line := range map[string]string{
				"typed":        record(`"entrypoint":"cli","promptSource":"typed"`),
				"queued typed": queuedLine("prompt", quoted(t, tc.text), `,"entrypoint":"cli"`, ""),
			} {
				if got := stripLine(t, line); len(got) != 1 || got[0].Author != schema.AuthorHuman {
					t.Errorf("%s: got %s, want the user's", route, strings.TrimSpace(format(got)))
				}
			}
		})
	}
}

func TestACodexRolloutRuCodeStartedReadsItsUserMessagesTheSameWay(t *testing.T) {
	const rel = "sessions/2026/12/20/rollout-2026-12-20T10-00-00-0198f0e4-1c2b-7a3d-9f10-5b6c7d8e9f00.jsonl"
	turn := func(t *testing.T, meta, role, kinds, text string) schema.Turn {
		t.Helper()
		dec := Codex().Decoder(rel)
		dec.Turns(parseLine(t, `{"type":"session_meta","payload":{"id":"c1",`+meta+`}}`))
		got, _ := dec.Turns(parseLine(t, `{"type":"response_item","timestamp":"2026-12-20T10:00:00.000Z","payload":{"type":"message","role":"`+
			role+`","content":[{"type":"input_text","text":`+quoted(t, text)+`}]`+kinds+`}}`))
		if len(got) != 1 {
			t.Fatalf("got %s, want one turn", format(got))
		}
		return got[0]
	}
	for _, originator := range []string{"T3 Code", "t3code_desktop"} {
		for _, tc := range delivered {
			if got := turn(t, `"originator":"`+originator+`"`, "user", "", tc.text); got.Author != tc.want {
				t.Errorf("%s, %s: by %s, want %s", originator, tc.name, got.Author, tc.want)
			}
		}
	}
	for _, tc := range []struct {
		name, meta, role, kinds string
		want                    schema.Author
	}{
		{"the Codex terminal", `"originator":"codex-tui"`, "user", "", schema.AuthorHuman},
		{"a headless run", `"originator":"codex_exec"`, "user", "", schema.AuthorHuman},
		{"no originator", `"cwd":"/w"`, "user", "", schema.AuthorHuman},
		{"a reply", `"originator":"T3 Code"`, "assistant", "", schema.AuthorAssistant},
		{"what the harness wrote", `"originator":"T3 Code"`, "user",
			`,"internal_chat_message_metadata_passthrough":{"content_item_kinds":["agents_md.instructions"]}`, schema.AuthorSystem},
		{"into a subagent", `"originator":"T3 Code","agent_nickname":"Ada"`, "user", "", schema.AuthorAgent},
	} {
		if got := turn(t, tc.meta, tc.role, tc.kinds, "RuCode coordinator wake: 2 items"); got.Author != tc.want {
			t.Errorf("%s: by %s, want %s", tc.name, got.Author, tc.want)
		}
	}
}

// A name is what tells a subagent's turns from an agent writing to the session.
func TestOnlyASubagentsTurnsCarryAName(t *testing.T) {
	record := func(fields string) string {
		return `{"type":"assistant","uuid":"u1","sessionId":"s1",` + fields + `,"message":{"role":"assistant","content":"done"}}`
	}
	peer := queuedLine("prompt", `"from a peer"`, `,"entrypoint":"cli"`, `,"origin":{"kind":"peer"}`)
	for _, tc := range []struct{ name, line, agent string }{
		{"a named subagent", record(`"isSidechain":true,"agentId":"a1"`), "a1"},
		{"a subagent with no id", record(`"isSidechain":true`), "unnamed"},
		{"its queued message", queuedLine("prompt", `"x"`, `,"isSidechain":true`, ""), "unnamed"},
		{"the main agent", record(`"isSidechain":false`), ""},
		{"an agent writing to the session", peer, ""},
	} {
		if got := stripLine(t, tc.line); len(got) != 1 || got[0].Agent != tc.agent {
			t.Errorf("%s: got %+v, want one turn named %q", tc.name, got, tc.agent)
		}
	}
}
