package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/mayberuk/recall/internal/archive"
)

const (
	mainChat  = "11111111-1111-4111-8111-111111111111"
	otherChat = "22222222-2222-4222-8222-222222222222"
)

type stores struct {
	t            *testing.T
	main, second string
	links        string
}

// accounts is a main store and a second one that two links also lead to, the
// shape several accounts sharing one folder have.
func accounts(t *testing.T) stores {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	s := stores{t: t, main: filepath.Join(dir, "projects"), second: filepath.Join(dir, "homes", "b", "projects"), links: filepath.Join(dir, "homes")}
	for _, d := range []string{s.main, s.second, filepath.Join(s.links, "a"), filepath.Join(s.links, "c")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(s.main, filepath.Join(s.links, "a", "projects")); err != nil {
		t.Skipf("no symlinks here: %v", err)
	}
	if err := os.Symlink(s.second, filepath.Join(s.links, "c", "projects")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("RECALL_HOME", filepath.Join(dir, "archive"))
	t.Setenv("CLAUDE_PROJECTS_DIR", s.main)
	t.Setenv("RECALL_CLAUDE_EXTRA_DIRS", filepath.Join(s.links, "*", "projects"))
	t.Setenv("RECALL_AGENT", "claude-code")
	return s
}

func (s stores) write(path, content string) {
	s.t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		s.t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		s.t.Fatal(err)
	}
}

func said(session, uuid, text string) string {
	return fmt.Sprintf(`{"type":"user","uuid":%q,"sessionId":%q,"timestamp":"2026-12-20T10:00:00.000Z",`+
		`"cwd":"/w/app","promptSource":"typed","message":{"role":"user","content":%q}}`+"\n", uuid, session, text)
}

func runIngest(t *testing.T) (ingestView, error) {
	t.Helper()
	var out bytes.Buffer
	err := ingest([]string{"--json"}, &out)
	var v ingestView
	if jerr := json.Unmarshal(out.Bytes(), &v); jerr != nil {
		t.Fatalf("%v (%v)\n%s", jerr, err, out.String())
	}
	return v, err
}

func folders(v ingestView) []archive.Folder {
	var out []archive.Folder
	for _, s := range v.Stores {
		out = append(out, s.Folders...)
	}
	return out
}

func TestIngestTakesEveryFolderAndAChatInTwoOfThemOnce(t *testing.T) {
	s := accounts(t)
	both := said(mainChat, "a0000000-0000-4000-8000-000000000001", "okapi in both folders") +
		// A request copy has no uuid, so only its bytes can say it is the same.
		`{"type":"api-request-blob","sessionId":"` + mainChat + `","message":{"role":"user","content":"okapi reminder"}}` + "\n"
	s.write(filepath.Join(s.main, "-w-app", mainChat+".jsonl"), both)
	s.write(filepath.Join(s.second, "-w-app", mainChat+".jsonl"), both)
	s.write(filepath.Join(s.second, "-w-app", otherChat+".jsonl"), said(otherChat, "a0000000-0000-4000-8000-000000000002", "okapi elsewhere"))
	s.write(filepath.Join(s.second, "-w-app", otherChat, "subagents", "agent-x.jsonl"),
		strings.Replace(said(otherChat, "a0000000-0000-4000-8000-000000000003", "quokka from a helper"), `"cwd"`, `"isSidechain":true,"agentId":"x","cwd"`, 1))

	v, err := runIngest(t)
	if err != nil {
		t.Fatalf("ingest: %v", err)
	}
	want := []archive.Folder{
		{Path: s.main, Chats: 1, ChatsIn: 1},
		{Path: s.second, Chats: 2, ChatsIn: 2, Helpers: 1, HelpersIn: 1},
	}
	if got := folders(v); !slices.Equal(got, want) {
		t.Errorf("folders = %+v, want %+v", got, want)
	}

	found := findJSON(t, "okapi")
	hits := map[string]int{}
	for _, sess := range found.Sessions {
		hits[sess.ID] += sess.Hits
	}
	if hits[mainChat] != 2 || hits[otherChat] != 1 || len(hits) != 2 {
		t.Errorf("hits = %v, want the copied chat's two turns once each and the other's one", hits)
	}
	if got := findJSON(t, "quokka").Sessions; len(got) != 1 || got[0].ID != otherChat {
		t.Errorf("the helper's words: %+v", got)
	}
}

func TestARunWithoutTheExtraFoldersKeepsTheirMarks(t *testing.T) {
	s := accounts(t)
	s.write(filepath.Join(s.second, "-w-app", otherChat+".jsonl"), said(otherChat, "a0000000-0000-4000-8000-000000000004", "okapi"))
	if _, err := runIngest(t); err != nil {
		t.Fatal(err)
	}
	cursor := filepath.Join(os.Getenv("RECALL_HOME"), "cursor")
	before, err := os.ReadFile(cursor)
	if err != nil {
		t.Fatal(err)
	}

	t.Setenv("RECALL_CLAUDE_EXTRA_DIRS", "")
	findJSON(t, "okapi")
	after, err := os.ReadFile(cursor)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) || !strings.Contains(string(after), otherChat) {
		t.Errorf("cursor changed by a run without the setting:\n%s\nwas\n%s", after, before)
	}
}

func TestMovedToolOutputIsFoundPastItsPreview(t *testing.T) {
	s := accounts(t)
	preview := `{"type":"user","uuid":"a0000000-0000-4000-8000-000000000005","sessionId":"` + mainChat + `",` +
		`"timestamp":"2026-12-20T10:00:00.000Z","cwd":"/w/app","message":{"role":"user","content":[{"type":"tool_result",` +
		`"content":"<persisted-output> Preview: line one </persisted-output>"}]}}` + "\n"
	s.write(filepath.Join(s.main, "-w-app", mainChat+".jsonl"), preview)
	if _, err := runIngest(t); err != nil {
		t.Fatal(err)
	}

	// Added after the chat was taken in, as in an archive an older recall built.
	// Over one turn's bound, so the last word is in a later piece.
	long := "axolotl at the start\n" + strings.Repeat("filler line\n", 60_000) + "narwhal at the very end\n"
	results := filepath.Join(s.main, "-w-app", mainChat, "tool-results")
	s.write(filepath.Join(results, "out.txt"), long)
	s.write(filepath.Join(results, "shot.png"), "pangolin")

	for range 2 {
		v, err := runIngest(t)
		if err != nil {
			t.Fatal(err)
		}
		if f := folders(v)[0]; f.Outputs != 1 || f.OutputsIn != 1 {
			t.Errorf("outputs %d/%d, want 1/1: the image holds no text", f.OutputsIn, f.Outputs)
		}
	}
	for _, word := range []string{"axolotl", "narwhal"} {
		got := findJSON(t, word, "--results").Sessions
		if len(got) != 1 || got[0].ID != mainChat || got[0].Hits != 1 {
			t.Errorf("%s: %+v, want one hit in the chat that ran the tool", word, got)
		}
	}
	if got := findJSON(t, "narwhal").Sessions; len(got) != 0 {
		t.Errorf("tool output answered a conversation search: %+v", got)
	}
	if got := findJSON(t, "pangolin", "--results").Sessions; len(got) != 0 {
		t.Errorf("an image was read: %+v", got)
	}
}

func TestIngestFailsWhenAFileCannotBeRead(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("running as root, which ignores the file mode")
	}
	s := accounts(t)
	path := filepath.Join(s.second, "-w-app", otherChat+".jsonl")
	s.write(path, said(otherChat, "a0000000-0000-4000-8000-000000000006", "okapi"))
	if err := os.Chmod(path, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(path, 0o644) })

	v, err := runIngest(t)
	if err == nil || v.OK || len(v.Unreadable) != 1 {
		t.Fatalf("err = %v, view = %+v, want one unreadable file and a failure", err, v)
	}
	if f := folders(v); f[len(f)-1].ChatsIn != 0 || f[len(f)-1].Chats != 1 {
		t.Errorf("folder = %+v, want the chat counted and not archived", f[len(f)-1])
	}
}

func TestAChatInAnExtraFolderHasStatsAndTakesNoWrites(t *testing.T) {
	s := accounts(t)
	s.write(filepath.Join(s.second, "-w-app", otherChat+".jsonl"), said(otherChat, "a0000000-0000-4000-8000-000000000007", "okapi"))

	hit, err := locateTranscript(otherChat)
	if err != nil || hit.session.ID != otherChat {
		t.Errorf("locate = %+v, %v", hit.session, err)
	}
	if err := outsideEveryCorpus(filepath.Join(s.second, "export")); err == nil {
		t.Error("a destination inside an extra session store was accepted")
	}
}

func TestToolOutputReadAfterItsCheckoutIsGoneKeepsTheChatsRepo(t *testing.T) {
	s := accounts(t)
	checkout := filepath.Join(filepath.Dir(s.main), "giraffe-tools")
	s.write(filepath.Join(checkout, ".git", "HEAD"), "ref: refs/heads/main\n")
	s.write(filepath.Join(checkout, ".git", "config"), "[remote \"origin\"]\n\turl = https://example.com/demo/giraffe-tools.git\n")
	chat := strings.Replace(said(mainChat, "a0000000-0000-4000-8000-000000000008", "okapi"), "/w/app", filepath.ToSlash(checkout), 1)
	s.write(filepath.Join(s.main, "-w-app", mainChat+".jsonl"), chat)
	if _, err := runIngest(t); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(checkout); err != nil {
		t.Fatal(err)
	}
	s.write(filepath.Join(s.main, "-w-app", mainChat, "tool-results", "out.txt"), "narwhal\n")
	if _, err := runIngest(t); err != nil {
		t.Fatal(err)
	}

	out, errOut, err := callFind(t, "narwhal", "--results", "--repo", "giraffe-tools", "--json")
	if err != nil {
		t.Fatalf("%v\n%s", err, errOut)
	}
	var got found
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Sessions) != 1 || got.Sessions[0].ID != mainChat {
		t.Errorf("searching the chat's repo for its tool output: %+v", got.Sessions)
	}
}
