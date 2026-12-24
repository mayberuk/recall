package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"

	"github.com/mayberuk/recall/internal/archive"
	"github.com/mayberuk/recall/internal/fperr"
	"github.com/mayberuk/recall/internal/render"
	"github.com/mayberuk/recall/internal/scan"
	"github.com/mayberuk/recall/internal/schema"
	"github.com/mayberuk/recall/internal/stats"
)

type statsCmd struct {
	fs *flag.FlagSet
	g  *Globals
}

func newStatsCmd() *statsCmd {
	c := &statsCmd{fs: newFlags("stats"), g: NewGlobals()}
	c.g.Bind(c.fs)
	return c
}

func init() {
	Register("stats", func(args []string) error { return sessionStats(args, os.Stdout) })
	Describe("stats", "<session>", "how one session behaved: tool calls and failures, tokens, compactions",
		newStatsCmd().fs,
		"recall stats 5fd86b00",
		"recall stats 5fd86b00 --json",
		"recall stats 019b2389 --provider codex")
}

// found is one transcript a session id prefix names, and the store it is in.
type found struct {
	agent   schema.Agent
	source  stats.Source
	session stats.Session
}

func sessionStats(args []string, out io.Writer) error {
	cmd := newStatsCmd()
	g := cmd.g
	words, err := parseArgs(cmd.fs, args)
	if err != nil {
		return err
	}
	if err := g.Check(); err != nil {
		return err
	}
	if len(words) != 1 || words[0] == "" {
		return fperr.New(fperr.ArgError, "stats takes one session id, e.g. `recall stats b5ddc1af`")
	}

	hit, err := locateTranscript(words[0])
	if err != nil {
		return err
	}
	report, err := stats.Read(hit.source, hit.session, hit.agent)
	if err != nil {
		return err
	}

	var body []byte
	if g.Format == FormatText {
		provider := ""
		if g.Provider != ProviderAuto {
			provider = string(hit.agent)
		}
		body = render.SessionStats(report, provider)
	} else if body, err = render.JSON(report); err != nil {
		return err
	}
	return render.Emit(out, body, g.MaxBytes)
}

// locateTranscript resolves a prefix against the transcripts of the selected
// agents, under the rule the other verbs use: an exact id wins, else the prefix
// has to name one session.
func locateTranscript(prefix string) (found, error) {
	sel, err := archive.Select()
	if err != nil {
		return found{}, err
	}
	var all []found
	for _, agent := range sel.Agents {
		p, _ := archive.ProviderFor(agent)
		src, ok := p.(stats.Source)
		if !ok {
			return found{}, fperr.New(fperr.ArgError, "stats cannot read %s transcripts", agent)
		}
		sessions, err := src.Sessions(prefix)
		if err != nil {
			return found{}, err
		}
		for _, s := range sessions {
			all = append(all, found{agent, src, s})
		}
	}
	// openCorpus says why a fallback happened, so it is not said twice.
	if len(all) == 0 {
		return found{}, noTranscript(prefix, sel.Agents)
	}
	if sel.Fallback {
		fmt.Fprintf(os.Stderr, "recall: %s\n", sel.Reason)
	}
	if i := slices.IndexFunc(all, func(f found) bool { return f.session.ID == prefix }); i >= 0 {
		return all[i], nil
	}
	if len(all) == 1 {
		return all[0], nil
	}
	ids := make([]string, len(all))
	for i, f := range all {
		ids[i] = f.session.ID
	}
	slices.Sort(ids)
	return found{}, fperr.New(fperr.ArgError, "%q matches %d sessions: %s", prefix, len(ids), strings.Join(head(ids, 5), " "))
}

// noTranscript tells a session whose transcript was deleted from one that never
// existed, which only the archive can. It is read as it stands: an update would
// be a write made for the sake of an error message.
func noTranscript(prefix string, agents []schema.Agent) error {
	c, err := openCorpus(true, scan.Tiers(true, true), nil)
	if err == nil {
		defer c.close()
		archived, err := resolveSession(c.src, prefix)
		var typed *fperr.Error
		switch {
		case err == nil:
			return fperr.New(fperr.SourceVanished,
				"session %s is in the archive but its transcript is gone, and stats reads only the transcript", archived.id)
		case errors.As(err, &typed) && typed.Code == fperr.ArgError:
			return fperr.New(fperr.SourceVanished, "no transcript is left for %q; in the archive, %s", prefix, typed.Msg)
		}
	}
	names := make([]string, len(agents))
	for i, a := range agents {
		names[i] = string(a)
	}
	return fperr.New(fperr.NotFound, "no %s transcript has a session id starting with %q — --provider all reads every agent's",
		strings.Join(names, " or "), prefix)
}
