package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/mayberuk/recall/internal/fperr"
	"github.com/mayberuk/recall/internal/mcp"
	"github.com/mayberuk/recall/internal/render"
	"github.com/mayberuk/recall/internal/schema"
	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	listSession  = "a1111111-1111-4111-8111-111111111111"
	otherSession = "b2222222-2222-4222-8222-222222222222"
)

// written is one record of an invented transcript. kind is "you", "reply",
// "call" (a tool call, text being its command) or "output".
type written struct{ at, kind, text string }

// transcripts points recall at a store of this test's own, outside any repo.
func transcripts(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	t.Setenv("RECALL_HOME", t.TempDir())
	t.Setenv("CLAUDE_PROJECTS_DIR", root)
	t.Setenv("RECALL_AGENT", "claude-code")
	t.Setenv("CLAUDE_CODE_SESSION_ID", "")
	t.Chdir(t.TempDir())
	return root
}

func writeSession(t *testing.T, root, session string, records ...written) {
	t.Helper()
	var b strings.Builder
	for i, r := range records {
		rec := map[string]any{
			"uuid":      session[:8] + "-0000-4000-8000-00000000000" + string(rune('a'+i)),
			"timestamp": r.at, "sessionId": session, "cwd": "/scratch/project", "gitBranch": "main", "isSidechain": false,
		}
		switch r.kind {
		case "you":
			rec["type"], rec["promptSource"] = "user", "typed"
			rec["message"] = map[string]any{"role": "user", "content": r.text}
		case "reply":
			rec["type"] = "assistant"
			rec["message"] = map[string]any{"role": "assistant", "content": []map[string]any{{"type": "text", "text": r.text}}}
		case "call":
			rec["type"] = "assistant"
			rec["message"] = map[string]any{"role": "assistant", "content": []map[string]any{
				{"type": "tool_use", "name": "Bash", "input": map[string]any{"command": r.text}}}}
		case "output":
			rec["type"] = "user"
			rec["message"] = map[string]any{"role": "user", "content": []map[string]any{{"type": "tool_result", "content": r.text}}}
		default:
			t.Fatalf("unknown record kind %q", r.kind)
		}
		line, err := json.Marshal(rec)
		if err != nil {
			t.Fatal(err)
		}
		b.Write(line)
		b.WriteByte('\n')
	}
	dir := filepath.Join(root, "-scratch-project")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, session+".jsonl"), []byte(b.String()), 0o600); err != nil {
		t.Fatal(err)
	}
}

// listStore holds two sessions whose turns interleave in time.
func listStore(t *testing.T) {
	t.Helper()
	root := transcripts(t)
	writeSession(t, root, listSession,
		written{"2026-08-01T09:00:00.000Z", "you", "first ask: sort the parcels"},
		written{"2026-08-01T09:01:00.000Z", "reply", "sorting them now"},
		written{"2026-08-01T09:05:00.000Z", "you", "second ask: weigh the crates"},
		written{"2026-08-01T09:20:00.000Z", "you", "third ask: label the bins"},
	)
	writeSession(t, root, otherSession,
		written{"2026-08-01T09:03:00.000Z", "you", "other ask: paint the shed"},
		written{"2026-08-01T11:00:00.000Z", "you", "late ask: lock the gate"},
	)
}

func listed(t *testing.T, args ...string) render.Turns {
	t.Helper()
	out, err := callTurns(t, append(args, "--json")...)
	if err != nil {
		t.Fatalf("turns %v: %v", args, err)
	}
	var view render.Turns
	if err := json.Unmarshal([]byte(out), &view); err != nil {
		t.Fatalf("turns %v: %v\n%s", args, err, out)
	}
	return view
}

func textsOf(view render.Turns) []string {
	out := []string{}
	for _, p := range view.Passages {
		out = append(out, p.Text)
	}
	return out
}

func TestTurnsWithoutAQueryListsASessionsTurnsOldestFirst(t *testing.T) {
	listStore(t)

	view := listed(t, "--session", listSession[:8], "--mine")

	want := []string{"first ask: sort the parcels", "second ask: weigh the crates", "third ask: label the bins"}
	if got := textsOf(view); !slices.Equal(got, want) {
		t.Errorf("listed %q, want %q", got, want)
	}
}

func TestTurnsWithoutAQueryListsAWindowAcrossSessionsInTimeOrder(t *testing.T) {
	listStore(t)

	view := listed(t, "--mine", "--since", "2026-08-01T09:02", "--until", "2026-08-01T09:10")

	want := []string{"other ask: paint the shed", "second ask: weigh the crates"}
	if got := textsOf(view); !slices.Equal(got, want) {
		t.Errorf("listed %q, want %q", got, want)
	}
}

// The footer's command is run as printed, so a command that drops a flag or
// repeats a turn shows up as a wrong second page.
func TestAListingPagesByRunningTheCommandItsFooterPrints(t *testing.T) {
	listStore(t)
	args := []string{"--since", "2026-08-01", "--mine", "--limit", "2"}

	var pages [][]string
	for len(pages) < 5 {
		out, err := callTurns(t, args...)
		if err != nil {
			t.Fatalf("turns %v: %v", args, err)
		}
		var page []string
		var next string
		for _, line := range strings.Split(out, "\n") {
			if text, ok := strings.CutPrefix(line, "    "); ok {
				page = append(page, text)
			}
			if _, cmd, ok := strings.Cut(line, "next page: recall turns "); ok {
				next = cmd
			}
		}
		pages = append(pages, page)
		if next == "" {
			break
		}
		args = strings.Fields(next)
	}

	want := [][]string{
		{"first ask: sort the parcels", "other ask: paint the shed"},
		{"second ask: weigh the crates", "third ask: label the bins"},
		{"late ask: lock the gate"},
	}
	if !slices.EqualFunc(pages, want, slices.Equal[[]string]) {
		t.Errorf("pages = %q, want %q", pages, want)
	}
}

func TestTurnsRefusesToListTheWholeCorpus(t *testing.T) {
	listStore(t)

	for name, args := range map[string][]string{"bare": nil, "mine only": {"--mine"}, "empty query": {""}} {
		_, err := callTurns(t, args...)
		var coded *fperr.Error
		if !errors.As(err, &coded) || coded.Code != fperr.ArgError {
			t.Errorf("%s: err = %v, want an arg error", name, err)
			continue
		}
		if !strings.Contains(err.Error(), "recall turns --session") {
			t.Errorf("%s: %q shows no working listing command", name, err)
		}
	}
}

func TestAListingRefusesFlagsThatOnlyMeanSomethingWithAQuery(t *testing.T) {
	listStore(t)

	for _, args := range [][]string{
		{"--since", "2026-08-01", "--not", "shed"},
		{"--since", "2026-08-01", "--sort", "recent"},
		{"shed", "--skip", "1"},
		{"--since", "2026-08-01", "--skip", "-1"},
	} {
		_, err := callTurns(t, args...)
		var coded *fperr.Error
		if !errors.As(err, &coded) || coded.Code != fperr.ArgError {
			t.Errorf("turns %v: err = %v, want an arg error", args, err)
		}
	}
}

func recallOverMCP(t *testing.T) *mcpsdk.ClientSession {
	t.Helper()
	server, err := mcp.NewServer(mcp.Options{Version: "test", Searcher: newVerbSearcher(nil)})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	serverSide, clientSide := mcpsdk.NewInMemoryTransports()
	ss, err := server.Connect(ctx, serverSide, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ss.Close() })
	cs, err := mcpsdk.NewClient(&mcpsdk.Implementation{Name: "test-client", Version: "0"}, nil).Connect(ctx, clientSide, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cs.Close() })
	return cs
}

// toolAnswer is the structured answer of one MCP call, or the error text.
func toolAnswer(t *testing.T, cs *mcpsdk.ClientSession, tool string, args map[string]any, into any) string {
	t.Helper()
	res, err := cs.CallTool(context.Background(), &mcpsdk.CallToolParams{Name: tool, Arguments: args})
	if err != nil {
		return err.Error()
	}
	if res.IsError {
		var b strings.Builder
		for _, c := range res.Content {
			if text, ok := c.(*mcpsdk.TextContent); ok {
				b.WriteString(text.Text)
			}
		}
		return b.String()
	}
	raw, err := json.Marshal(res.StructuredContent)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, into); err != nil {
		t.Fatal(err)
	}
	return ""
}

func TestMCPTurnsListsWithoutAQueryAndPagesWithSkip(t *testing.T) {
	listStore(t)
	cs := recallOverMCP(t)

	var view render.Turns
	args := map[string]any{"session": listSession, "mine": true, "limit": 2, "skip": 2}
	if failed := toolAnswer(t, cs, "recall_turns", args, &view); failed != "" {
		t.Fatalf("recall_turns: %s", failed)
	}
	if got, want := textsOf(view), []string{"third ask: label the bins"}; !slices.Equal(got, want) {
		t.Errorf("listed %q, want %q", got, want)
	}

	view = render.Turns{}
	args["skip"] = 0
	if failed := toolAnswer(t, cs, "recall_turns", args, &view); failed != "" {
		t.Fatalf("recall_turns: %s", failed)
	}
	notes := strings.Join(view.Coverage.Notes, "\n")
	if !strings.Contains(notes, "next page: skip 2") || strings.Contains(notes, "--format") {
		t.Errorf("an MCP caller is told to page with %q, want the skip argument and no CLI flags", notes)
	}
}

// A fork or a resumed session can carry a record into a second file.
func TestAListingShowsACopiedRecordOnce(t *testing.T) {
	root := transcripts(t)
	ask := written{"2026-08-01T09:00:00.000Z", "you", "only ask: count the barrels"}
	writeSession(t, root, listSession, ask)
	// Archived before the copy exists, so the two arrive in separate updates.
	listed(t, "--since", "2026-08-01")
	dir := filepath.Join(root, "-scratch-project")
	data, err := os.ReadFile(filepath.Join(dir, listSession+".jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, otherSession+".jsonl"), data, 0o600); err != nil {
		t.Fatal(err)
	}

	if got, want := textsOf(listed(t, "--since", "2026-08-01")), []string{ask.text}; !slices.Equal(got, want) {
		t.Errorf("listed %q, want %q", got, want)
	}
}

func TestAnEmptyListingSaysWhichRepoHasTheTurns(t *testing.T) {
	listStore(t)

	out, err := callTurns(t, "--since", "2026-08-01", "--repo", "somewhere-else")
	if err != nil {
		t.Fatalf("turns: %v", err)
	}
	if !strings.Contains(out, "has 6 in 2 sessions — add --all") {
		t.Errorf("an empty listing does not point at the turns elsewhere:\n%s", out)
	}
}

// Without an id, only an identical time and text mark a record as a copy.
func TestAListingOfRecordsThatCarryNoIDDropsOnlyCopies(t *testing.T) {
	root := transcripts(t)
	var b strings.Builder
	// The branch differs on every record, so the archive keeps the copy too.
	for i, r := range []written{
		{"2026-08-01T09:00:00.000Z", "you", "ask without an id: one"},
		{"2026-08-01T09:00:00.000Z", "you", "ask without an id: two"},
		{"2026-08-01T09:00:00.000Z", "you", "ask without an id: two"},
		{"2026-08-01T09:05:00.000Z", "you", "ask without an id: one"},
	} {
		b.WriteString(`{"type":"user","promptSource":"typed","timestamp":"` + r.at + `","sessionId":"` +
			listSession + `","cwd":"/scratch/project","gitBranch":"b` + strconv.Itoa(i) + `","message":{"role":"user","content":"` + r.text + `"}}` + "\n")
	}
	if err := os.WriteFile(filepath.Join(root, listSession+".jsonl"), []byte(b.String()), 0o600); err != nil {
		t.Fatal(err)
	}

	got := textsOf(listed(t, "--session", listSession))
	slices.Sort(got)
	want := []string{"ask without an id: one", "ask without an id: one", "ask without an id: two"}
	if !slices.Equal(got, want) {
		t.Errorf("listed %q, want %q", got, want)
	}
}

func TestAListingLimitAsLargeAsItCanBeStillSkips(t *testing.T) {
	listStore(t)

	view := listed(t, "--session", listSession, "--skip", "1", "--limit", "9223372036854775807")

	want := []string{"sorting them now", "second ask: weigh the crates", "third ask: label the bins"}
	if got := textsOf(view); !slices.Equal(got, want) {
		t.Errorf("listed %q, want %q", got, want)
	}
}

func TestAListingKeepsTwoAuthorsOfTheSameTextAtTheSameTime(t *testing.T) {
	root := transcripts(t)
	const at = "2026-08-01T09:00:00.000Z"
	writeSession(t, root, listSession, written{at, "you", "ship it"}, written{at, "reply", "ship it"})
	path := filepath.Join(root, "-scratch-project", listSession+".jsonl")
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	b = regexp.MustCompile(`"uuid":"[^"]*",?`).ReplaceAll(b, nil)
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}

	view := listed(t, "--session", listSession)

	authors := []schema.Author{}
	for _, p := range view.Passages {
		authors = append(authors, p.Author)
	}
	slices.Sort(authors)
	if want := []schema.Author{schema.AuthorAssistant, schema.AuthorHuman}; !slices.Equal(authors, want) {
		t.Errorf("listed authors %q, want %q", authors, want)
	}
}

func TestFollowingTheMCPNextPageNoteUnderARelativeSinceMissesNoTurn(t *testing.T) {
	root := transcripts(t)
	now := time.Date(2026, 8, 1, 10, 0, 0, 0, time.UTC)
	was := clock
	clock = func() time.Time { return now }
	t.Cleanup(func() { clock = was })
	ago := func(d time.Duration) string { return now.Add(-d).Format("2006-01-02T15:04:05.000Z") }
	writeSession(t, root, listSession,
		written{ago(57 * time.Second), "you", "first ask: sort the parcels"},
		written{ago(30 * time.Second), "you", "second ask: weigh the crates"},
		written{ago(20 * time.Second), "you", "third ask: label the bins"},
	)
	cs := recallOverMCP(t)
	page := func(args map[string]any) (texts []string, next string) {
		var view render.Turns
		if failed := toolAnswer(t, cs, "recall_turns", args, &view); failed != "" {
			t.Fatalf("recall_turns %v: %s", args, failed)
		}
		for _, n := range view.Coverage.Notes {
			if strings.HasPrefix(n, "next page: ") {
				next = n
			}
		}
		return textsOf(view), next
	}
	args := map[string]any{"since": "1min", "until": "0min", "limit": 1}

	got, next := page(args)
	// A minute on, every turn is older than the relative since.
	now = now.Add(time.Minute)
	for range 3 {
		if next == "" {
			break
		}
		skip := regexp.MustCompile(`skip (\d+)`).FindStringSubmatch(next)
		if skip == nil {
			t.Fatalf("note %q names no skip", next)
		}
		args["skip"], _ = strconv.Atoi(skip[1])
		for _, m := range regexp.MustCompile(`(since|until) (\S+Z) in place of`).FindAllStringSubmatch(next, -1) {
			args[m[1]] = m[2]
		}
		var more []string
		more, next = page(args)
		got = append(got, more...)
	}

	want := []string{"first ask: sort the parcels", "second ask: weigh the crates", "third ask: label the bins"}
	if !slices.Equal(got, want) {
		t.Errorf("the pages held %q, want %q", got, want)
	}

	if _, next := page(map[string]any{"since": "2026-08-01", "limit": 1}); next != "next page: skip 1" {
		t.Errorf("an absolute since gave the note %q, want only the skip", next)
	}
}

func TestTheNextPageCommandSurvivesTheShell(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("runs the command through sh")
	}
	for name, branch := range map[string]string{
		"parentheses": "topic(1)", "semicolon": "a;b", "ampersand": "a&b", "pipe": "a|b",
		"quote": "it's", "substitution": "$(id)", "redirect": "a>b", "newline": "one\ntwo", "empty": "",
	} {
		t.Run(name, func(t *testing.T) {
			listStore(t)
			root := os.Getenv("CLAUDE_PROJECTS_DIR")
			path := filepath.Join(root, "-scratch-project", listSession+".jsonl")
			b, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if branch != "" {
				quoted, err := json.Marshal(branch)
				if err != nil {
					t.Fatal(err)
				}
				b = bytes.ReplaceAll(b, []byte(`"gitBranch":"main"`), append([]byte(`"gitBranch":`), quoted...))
				if err := os.WriteFile(path, b, 0o600); err != nil {
					t.Fatal(err)
				}
			}

			view := listed(t, "--since", "2026-08-01", "--limit", "1", "--branch", branch)
			command := ""
			for _, n := range view.Coverage.Notes {
				if c, ok := strings.CutPrefix(n, "next page: "); ok {
					command = c
				}
			}
			if command == "" {
				t.Fatalf("no next-page command in %q", view.Coverage.Notes)
			}
			got, err := exec.Command("sh", "-c", "recall() { printf '%s\\000' \"$@\"; }\n"+command).Output()
			if err != nil {
				t.Fatalf("sh refused %q: %v", command, err)
			}
			want := []string{"turns", "--branch", branch, "--json", "--limit", "1", "--since", "2026-08-01", "--skip", "1", ""}
			if args := strings.Split(string(got), "\x00"); !slices.Equal(args, want) {
				t.Errorf("%q ran with %q, want %q", command, args, want)
			}
		})
	}
}
