package archive

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/mayberuk/recall/internal/fperr"
	"github.com/mayberuk/recall/internal/schema"
)

const (
	envRecallAgent = "RECALL_AGENT"

	specAll  = "all"
	specAuto = "auto"
)

var (
	explicitSpec string
	haveExplicit bool
)

// Selection is the resolved agent scope for a run: which agents' corpora to
// read, and why. Skipped are the agents with sessions here that a narrowing
// left out, so a caller can say what it did not search.
type Selection struct {
	Agents  []schema.Agent
	Reason  string
	Skipped []schema.Agent
}

// SetSelection records an explicit agent spec — the CLI flag's spelling of
// RECALL_AGENT. It takes priority over the environment variable when Select
// runs.
func SetSelection(spec string) error {
	if spec == "" {
		return fperr.New(fperr.ArgError, "archive: refusing to set an empty agent selection")
	}
	explicitSpec = spec
	haveExplicit = true
	return nil
}

// Select resolves which agents' corpora a run should read.
//
// First match wins: an explicit spec set by SetSelection, else RECALL_AGENT,
// else every agent with sessions on this machine. Which agent is asking does
// not narrow it: the answer may be in another one's session.
//
// An explicit spec naming an agent with no registered provider is an error —
// answering from a different agent's corpus than the one asked for would be
// a silent wrong answer.
func Select() (Selection, error) {
	spec, explicit := explicitInput()
	found := present()
	switch {
	case !explicit || spec == specAuto:
		if len(found) == 0 {
			found = []schema.Agent{schema.AgentClaudeCode}
		}
		return Selection{Agents: found, Reason: "every agent with sessions on this machine"}, nil
	case spec == specAll:
		return Selection{Agents: found, Reason: "explicit selection: every agent with sessions on this machine"}, nil
	}

	agent := schema.Agent(spec)
	if _, ok := ProviderFor(agent); !ok {
		return Selection{}, fperr.New(fperr.ArgError,
			"unknown agent %q; registered agents are %s", spec, registeredAgentNames())
	}
	return Selection{
		Agents:  []schema.Agent{agent},
		Reason:  fmt.Sprintf("explicit selection: %s", agent),
		Skipped: slices.DeleteFunc(found, func(a schema.Agent) bool { return a == agent }),
	}, nil
}

func explicitInput() (spec string, ok bool) {
	if haveExplicit {
		return explicitSpec, true
	}
	if v := os.Getenv(envRecallAgent); v != "" {
		return v, true
	}
	return "", false
}

// present is every registered agent with a session folder, or that
// already has an archive: once its transcripts are gone the archive is the
// only copy, and leaving it out would hide it.
func present() []schema.Agent {
	base, baseErr := Dir()
	var out []schema.Agent
	for _, p := range Registered() {
		root, err := p.Root()
		switch {
		case err == nil && dirExists(root):
		case len(ExtraRoots(p)) > 0:
		case baseErr == nil && fileExists(filepath.Join(agentDir(base, p.Agent()), metaName)):
		default:
			continue
		}
		out = append(out, p.Agent())
	}
	return out
}

func dirExists(path string) bool {
	fi, err := os.Stat(path)
	return err == nil && fi.IsDir()
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func registeredAgentNames() string {
	ps := Registered()
	if len(ps) == 0 {
		return "(none registered)"
	}
	names := make([]string, len(ps))
	for i, p := range ps {
		names[i] = string(p.Agent())
	}
	return strings.Join(names, ", ")
}
