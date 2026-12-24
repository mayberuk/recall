package strip

import (
	"fmt"
	"strings"
	"testing"

	"github.com/mayberuk/recall/internal/schema"
)

// queuedLine is a message sent while the agent was working, as Claude Code
// records it. extra is further top-level fields, attachment further attachment
// ones.
func queuedLine(mode, prompt, extra, attachment string) string {
	return fmt.Sprintf(`{"type":"attachment","uuid":"q1","sessionId":"s1","timestamp":"2026-12-20T10:00:00.000Z",`+
		`"cwd":"/w/app","gitBranch":"main"%s,"attachment":{"type":"queued_command","commandMode":%q,"prompt":%s%s}}`,
		extra, mode, prompt, attachment)
}

func TestAMessageSentWhileTheAgentWorksIsKept(t *testing.T) {
	for _, tc := range []struct {
		name, line string
		author     schema.Author
		text       string
	}{
		{"typed in a terminal", queuedLine("prompt", `"stop, wrong branch"`, `,"entrypoint":"cli"`, ""),
			schema.AuthorHuman, "stop, wrong branch"},
		{"sent through RuCode", queuedLine("prompt", `"stop, wrong branch"`, `,"entrypoint":"t3-code"`, ""),
			schema.AuthorUnknown, "stop, wrong branch"},
		{"sent by a script", queuedLine("prompt", `"stop, wrong branch"`, `,"entrypoint":"sdk-cli"`, ""),
			schema.AuthorSystem, "stop, wrong branch"},
		{"a terminal message naming a human origin", queuedLine("prompt", `"go on"`, `,"entrypoint":"cli"`, `,"origin":{"kind":"human"}`),
			schema.AuthorHuman, "go on"},
		{"from another agent", queuedLine("prompt", `"the build is red"`, `,"entrypoint":"cli"`, `,"origin":{"kind":"peer"}`),
			schema.AuthorAgent, "the build is red"},
		{"into a subagent", queuedLine("prompt", `"narrow it"`, `,"entrypoint":"cli","isSidechain":true,"agentId":"a7"`, ""),
			schema.AuthorAgent, "narrow it"},
		{"marked as the harness's", queuedLine("prompt", `"context"`, `,"entrypoint":"t3-code","isMeta":true`, ""),
			schema.AuthorSystem, "context"},
		{"with an image beside the words",
			queuedLine("prompt", `[{"type":"text","text":"look at this"},{"type":"image","source":{"data":"QUJD"}},{"type":"text","text":"and this"}]`, `,"entrypoint":"t3-code"`, ""),
			schema.AuthorUnknown, "look at this\n\nand this"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := stripLine(t, tc.line)
			if len(got) != 1 {
				t.Fatalf("got %d turns, want 1", len(got))
			}
			want := schema.Turn{
				Session: "s1", UUID: "q1", TS: "2026-12-20T10:00:00.000Z", Tier: schema.TierConversation,
				Author: tc.author, Branch: "main", CWD: "/w/app", Text: tc.text,
			}
			if got[0].Agent != "" {
				want.Agent = "a7"
			}
			if got[0] != want {
				t.Errorf("got %+v\nwant %+v", got[0], want)
			}
		})
	}
}

func TestOtherAttachmentsAreNotMessages(t *testing.T) {
	for name, line := range map[string]string{
		"a finished task's notice": queuedLine("task-notification", `"<task-notification>done</task-notification>"`, `,"entrypoint":"t3-code"`, ""),
		"no command mode":          queuedLine("", `"words"`, `,"entrypoint":"t3-code"`, ""),
		"nothing but an image":     queuedLine("prompt", `[{"type":"image","source":{"data":"QUJD"}}]`, `,"entrypoint":"t3-code"`, ""),
		"another attachment": `{"type":"attachment","uuid":"q1","sessionId":"s1","entrypoint":"t3-code",` +
			`"attachment":{"type":"todo_reminder","commandMode":"prompt","prompt":"words"}}`,
	} {
		t.Run(name, func(t *testing.T) {
			if got := stripLine(t, line); len(got) != 0 {
				t.Errorf("got %s", format(got))
			}
		})
	}
}

func TestAUserRecordsSenderIsUnknownOnlyWhenRuCodeDeliveredIt(t *testing.T) {
	record := func(fields string) string {
		return `{"type":"user","uuid":"u1","sessionId":"s1",` + fields + `,"message":{"role":"user","content":"ship it"}}`
	}
	for _, tc := range []struct {
		name, fields string
		want         schema.Author
	}{
		{"through RuCode", `"entrypoint":"t3-code","promptSource":"sdk"`, schema.AuthorUnknown},
		{"RuCode, marked system", `"entrypoint":"t3-code","promptSource":"system"`, schema.AuthorSystem},
		{"RuCode, marked meta", `"entrypoint":"t3-code","promptSource":"sdk","isMeta":true`, schema.AuthorSystem},
		{"RuCode, no source", `"entrypoint":"t3-code"`, schema.AuthorSystem},
		{"a script", `"entrypoint":"sdk-cli","promptSource":"sdk"`, schema.AuthorSystem},
		{"no entrypoint", `"promptSource":"sdk"`, schema.AuthorSystem},
		{"into a subagent", `"entrypoint":"t3-code","promptSource":"sdk","isSidechain":true`, schema.AuthorAgent},
		{"typed", `"entrypoint":"cli","promptSource":"typed"`, schema.AuthorHuman},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := stripLine(t, record(tc.fields))
			if len(got) != 1 || got[0].Author != tc.want {
				t.Errorf("got %s, want one turn by %s", strings.TrimSpace(format(got)), tc.want)
			}
		})
	}
}

// Codex files the instructions and environment it sends the model under the user
// role; only the content item kinds tell them from what was typed.
func TestACodexMessageTheHarnessWroteIsSystem(t *testing.T) {
	record := func(role, kinds string) string {
		return `{"type":"response_item","timestamp":"2026-12-20T10:00:00.000Z","payload":{"type":"message","role":"` + role +
			`","content":[{"type":"input_text","text":"<environment_context>typed by me</environment_context>"}]` + kinds + `}}`
	}
	labelled := func(kinds string) string {
		return `,"internal_chat_message_metadata_passthrough":{"content_item_kinds":[` + kinds + `]}`
	}
	for _, tc := range []struct {
		name, role, kinds string
		want              schema.Author
	}{
		{"project instructions", "user", labelled(`"agents_md.instructions","environments.environment_context"`), schema.AuthorSystem},
		{"a skill's body", "user", labelled(`"skills.selected_skill_instructions"`), schema.AuthorSystem},
		{"typed text, however it reads", "user", labelled(`"user.text"`), schema.AuthorHuman},
		{"an image beside its label", "user", labelled(`"user.image","user.text"`), schema.AuthorHuman},
		{"an unlabelled kind", "user", labelled(`"unknown"`), schema.AuthorHuman},
		{"a rollout without labels", "user", "", schema.AuthorHuman},
		{"the reply", "assistant", "", schema.AuthorAssistant},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, _ := Codex().Decoder("sessions/2026/12/20/rollout-2026-12-20T10-00-00-0198f0e4-1c2b-7a3d-9f10-5b6c7d8e9f00.jsonl").
				Turns(parseLine(t, record(tc.role, tc.kinds)))
			if len(got) != 1 || got[0].Author != tc.want {
				t.Errorf("got %s, want one turn by %s", strings.TrimSpace(format(got)), tc.want)
			}
		})
	}
}
