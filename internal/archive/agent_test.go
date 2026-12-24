package archive

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/mayberuk/recall/internal/fperr"
	"github.com/mayberuk/recall/internal/jsonl"
	"github.com/mayberuk/recall/internal/schema"
)

type fakeProvider struct {
	agent   schema.Agent
	root    string
	rootErr error
}

func (f fakeProvider) Agent() schema.Agent          { return f.agent }
func (f fakeProvider) IsTranscript(rel string) bool { return strings.HasSuffix(rel, ".jsonl") }
func (f fakeProvider) NeedsHead() bool              { return false }
func (f fakeProvider) Decoder(rel string) Decoder   { return fakeDecoder{} }

// Root returns f.root even when f.rootErr is set, so a test can pin an
// existing root against an error path: real code must fall back on the
// error alone, without ever consulting whether that root happens to exist.
func (f fakeProvider) Root() (string, error) {
	return f.root, f.rootErr
}

type fakeDecoder struct{}

func (fakeDecoder) Turns(rec jsonl.Record) ([]schema.Turn, bool) { return nil, false }

// withProviders swaps in a fresh registry built directly from ps, bypassing
// Register so tests can set up conflicting or empty registries without
// tripping its duplicate panic, then restores the real one after the test.
func withProviders(t *testing.T, ps ...Provider) {
	t.Helper()
	orig := providers
	fresh := map[schema.Agent]Provider{}
	for _, p := range ps {
		fresh[p.Agent()] = p
	}
	providers = fresh
	t.Cleanup(func() { providers = orig })
}

// resetSelection isolates Select from both the real environment and any
// explicit spec left over from another test.
func resetSelection(t *testing.T) {
	t.Helper()
	origSpec, origHave := explicitSpec, haveExplicit
	explicitSpec, haveExplicit = "", false
	t.Cleanup(func() { explicitSpec, haveExplicit = origSpec, origHave })

	t.Setenv(envRecallAgent, "")
	t.Setenv("RECALL_HOME", t.TempDir())
}

func wantAgents(t *testing.T, sel Selection, want ...schema.Agent) {
	t.Helper()
	if !slices.Equal(sel.Agents, want) {
		t.Errorf("Agents = %v, want %v", sel.Agents, want)
	}
}

func TestSelectRejectsUnknownExplicitAgentAndSelectsNothing(t *testing.T) {
	resetSelection(t)
	withProviders(t,
		fakeProvider{agent: schema.AgentClaudeCode, root: t.TempDir()},
		fakeProvider{agent: schema.AgentCodex, root: t.TempDir()},
	)
	t.Setenv(envRecallAgent, "cursor")

	sel, err := Select()
	if err == nil {
		t.Fatal("Select() = nil error, want an argument error naming the registered agents")
	}
	var coded *fperr.Error
	if !errors.As(err, &coded) {
		t.Fatalf("Select() error is not an fperr.Error: %v", err)
	}
	if coded.Code != fperr.ArgError {
		t.Errorf("Code = %q, want %q", coded.Code, fperr.ArgError)
	}
	for _, name := range []string{"claude-code", "codex"} {
		if !strings.Contains(coded.Msg, name) {
			t.Errorf("error message %q does not name registered agent %q", coded.Msg, name)
		}
	}
	if len(sel.Agents) != 0 {
		t.Errorf("Agents = %v, want none selected on error", sel.Agents)
	}
}

func TestSelectRejectsUnknownExplicitAgentWithEmptyRegistry(t *testing.T) {
	resetSelection(t)
	withProviders(t)
	t.Setenv(envRecallAgent, "codex")

	_, err := Select()
	if err == nil {
		t.Fatal("Select() = nil error, want an argument error")
	}
	var coded *fperr.Error
	if !errors.As(err, &coded) {
		t.Fatalf("Select() error is not an fperr.Error: %v", err)
	}
	if !strings.Contains(coded.Msg, "(none registered)") {
		t.Errorf("error message %q does not report an empty registry", coded.Msg)
	}
}

// bothPresent is a machine with Claude Code and Codex sessions on it.
func bothPresent(t *testing.T) {
	t.Helper()
	withProviders(t,
		fakeProvider{agent: schema.AgentClaudeCode, root: t.TempDir()},
		fakeProvider{agent: schema.AgentCodex, root: t.TempDir()},
	)
}

func TestSelectSearchesEveryAgentWithSessionsByDefault(t *testing.T) {
	for _, env := range [][2]string{
		{}, {envRecallAgent, "auto"}, {envRecallAgent, "all"},
		// Which agent is asking does not narrow the search.
		{"CODEX_THREAD_ID", "thread-1"}, {"CLAUDECODE", "1"},
	} {
		resetSelection(t)
		bothPresent(t)
		if env[0] != "" {
			t.Setenv(env[0], env[1])
		}
		sel, err := Select()
		if err != nil {
			t.Fatalf("Select with %v: %v", env, err)
		}
		wantAgents(t, sel, schema.AgentClaudeCode, schema.AgentCodex)
		if len(sel.Skipped) != 0 {
			t.Errorf("Skipped = %v with %v, want none: nothing narrowed", sel.Skipped, env)
		}
	}
}

func TestSelectLeavesOutAnAgentWithNeitherSessionsNorArchive(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "does-not-exist")
	for name, codex := range map[string]fakeProvider{
		"no session folder": {agent: schema.AgentCodex, root: missing},
		"root errors":       {agent: schema.AgentCodex, root: t.TempDir(), rootErr: errors.New("no home")},
	} {
		t.Run(name, func(t *testing.T) {
			resetSelection(t)
			withProviders(t, fakeProvider{agent: schema.AgentClaudeCode, root: t.TempDir()}, codex)
			sel, err := Select()
			if err != nil {
				t.Fatalf("Select: %v", err)
			}
			wantAgents(t, sel, schema.AgentClaudeCode)
		})
	}
}

// An archive is the only copy once its transcripts are gone.
func TestSelectKeepsAnAgentWhoseSessionsAreGoneButArchived(t *testing.T) {
	resetSelection(t)
	withProviders(t,
		fakeProvider{agent: schema.AgentClaudeCode, root: filepath.Join(t.TempDir(), "gone")},
		fakeProvider{agent: schema.AgentCodex, root: t.TempDir()},
	)
	base, err := Dir()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(base, metaName), []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	sel, err := Select()
	if err != nil {
		t.Fatalf("Select: %v", err)
	}
	wantAgents(t, sel, schema.AgentClaudeCode, schema.AgentCodex)
}

func TestSelectDefaultsToClaudeCodeWithNothingOnDisk(t *testing.T) {
	resetSelection(t)
	withProviders(t)
	sel, err := Select()
	if err != nil {
		t.Fatalf("Select: %v", err)
	}
	wantAgents(t, sel, schema.AgentClaudeCode)
}

func TestSelectNamesWhatANarrowingLeftOut(t *testing.T) {
	resetSelection(t)
	bothPresent(t)
	t.Setenv(envRecallAgent, "codex")
	sel, err := Select()
	if err != nil {
		t.Fatalf("Select: %v", err)
	}
	wantAgents(t, sel, schema.AgentCodex)
	if want := []schema.Agent{schema.AgentClaudeCode}; !slices.Equal(sel.Skipped, want) {
		t.Errorf("Skipped = %v, want %v", sel.Skipped, want)
	}
}

func TestSelectExplicitAgentWithRegisteredProvider(t *testing.T) {
	resetSelection(t)
	withProviders(t, fakeProvider{agent: schema.AgentCodex, root: t.TempDir()})
	t.Setenv(envRecallAgent, "codex")

	sel, err := Select()
	if err != nil {
		t.Fatalf("Select: %v", err)
	}
	if len(sel.Agents) != 1 || sel.Agents[0] != schema.AgentCodex {
		t.Errorf("Agents = %v, want [codex]", sel.Agents)
	}
	if len(sel.Skipped) != 0 {
		t.Errorf("Skipped = %v, want none: no other agent has sessions here", sel.Skipped)
	}
}

func TestSelectExplicitAgentIgnoresMissingRoot(t *testing.T) {
	resetSelection(t)
	missing := filepath.Join(t.TempDir(), "does-not-exist")
	withProviders(t, fakeProvider{agent: schema.AgentCodex, root: missing})
	t.Setenv(envRecallAgent, "codex")

	sel, err := Select()
	if err != nil {
		t.Fatalf("Select: %v", err)
	}
	if len(sel.Agents) != 1 || sel.Agents[0] != schema.AgentCodex {
		t.Errorf("Agents = %v, want [codex]: an explicit request is honored whatever its root looks like", sel.Agents)
	}
	for _, a := range sel.Agents {
		if a == schema.AgentClaudeCode {
			t.Error("Agents contains claude-code: an explicit request must never be silently swapped for a different agent's corpus")
		}
	}
}

func TestSelectExplicitSpecTakesPriorityOverEnv(t *testing.T) {
	resetSelection(t)
	withProviders(t,
		fakeProvider{agent: schema.AgentClaudeCode, root: t.TempDir()},
		fakeProvider{agent: schema.AgentCodex, root: t.TempDir()},
	)
	t.Setenv(envRecallAgent, "codex")
	if err := SetSelection("claude-code"); err != nil {
		t.Fatalf("SetSelection: %v", err)
	}

	sel, err := Select()
	if err != nil {
		t.Fatalf("Select: %v", err)
	}
	if len(sel.Agents) != 1 || sel.Agents[0] != schema.AgentClaudeCode {
		t.Errorf("Agents = %v, want [claude-code]: SetSelection must win over RECALL_AGENT", sel.Agents)
	}
}

func TestSelectAllPicksRegisteredAgentsWhoseRootExists(t *testing.T) {
	resetSelection(t)
	missing := filepath.Join(t.TempDir(), "does-not-exist")
	withProviders(t,
		fakeProvider{agent: schema.AgentClaudeCode, root: t.TempDir()},
		fakeProvider{agent: schema.AgentCodex, root: missing},
	)
	t.Setenv(envRecallAgent, "all")

	sel, err := Select()
	if err != nil {
		t.Fatalf("Select: %v", err)
	}
	if len(sel.Agents) != 1 || sel.Agents[0] != schema.AgentClaudeCode {
		t.Errorf("Agents = %v, want [claude-code]: codex's root does not exist", sel.Agents)
	}
}

func TestSetSelectionRejectsEmptySpec(t *testing.T) {
	resetSelection(t)
	if err := SetSelection(""); err == nil {
		t.Fatal("SetSelection(\"\") = nil error, want an argument error")
	}
}

func TestRegisterPanicsOnDuplicateAgent(t *testing.T) {
	withProviders(t)

	Register(fakeProvider{agent: schema.AgentCodex, root: t.TempDir()})

	defer func() {
		r := recover()
		if r == nil {
			t.Fatal("Register did not panic on a duplicate agent registration")
		}
		msg, ok := r.(string)
		if !ok || !strings.Contains(msg, "duplicate provider registration") || !strings.Contains(msg, "codex") {
			t.Errorf("panic value = %v, want a message naming duplicate provider registration and codex", r)
		}
	}()
	Register(fakeProvider{agent: schema.AgentCodex, root: t.TempDir()})
}

func TestRegisterPanicsOnNilProvider(t *testing.T) {
	withProviders(t)

	defer func() {
		r := recover()
		if r == nil {
			t.Fatal("Register did not panic on a nil provider")
		}
		msg, ok := r.(string)
		if !ok || !strings.Contains(msg, "nil provider") {
			t.Errorf("panic value = %v, want a message naming a nil provider", r)
		}
	}()
	Register(nil)
}

func TestRegisterPanicsOnEmptyAgent(t *testing.T) {
	withProviders(t)

	defer func() {
		r := recover()
		if r == nil {
			t.Fatal("Register did not panic on a provider with no agent")
		}
		msg, ok := r.(string)
		if !ok || !strings.Contains(msg, "no agent") {
			t.Errorf("panic value = %v, want a message naming a provider with no agent", r)
		}
	}()
	Register(fakeProvider{agent: ""})
}

func TestRegisteredIsSortedByAgent(t *testing.T) {
	withProviders(t,
		fakeProvider{agent: schema.AgentCodex},
		fakeProvider{agent: schema.AgentClaudeCode},
		fakeProvider{agent: schema.AgentCursor},
	)

	got := Registered()
	if len(got) != 3 {
		t.Fatalf("Registered() returned %d providers, want 3", len(got))
	}
	for i := 1; i < len(got); i++ {
		if got[i-1].Agent() >= got[i].Agent() {
			t.Errorf("Registered() not sorted: %q before %q", got[i-1].Agent(), got[i].Agent())
		}
	}
}

func TestProviderForReportsAbsence(t *testing.T) {
	withProviders(t, fakeProvider{agent: schema.AgentClaudeCode})

	if _, ok := ProviderFor(schema.AgentCodex); ok {
		t.Error("ProviderFor(codex) = true, want false: no codex provider is registered")
	}
	if _, ok := ProviderFor(schema.AgentClaudeCode); !ok {
		t.Error("ProviderFor(claude-code) = false, want true")
	}
}
