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

// transcript is one session a prefix names, and the store it is in.
type transcript struct {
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

// locateTranscript resolves a session id prefix, or a RuCode thread id or link,
// against the transcripts of the selected agents. An agent whose store cannot be
// read is named and left out, and then nothing found is that failure.
func locateTranscript(ref string) (hit transcript, err error) {
	sel, err := archive.Select()
	if err != nil {
		return transcript{}, err
	}
	all, failed, err := listTranscripts(sel, ref)
	if err != nil {
		return transcript{}, err
	}
	for _, f := range failed {
		fmt.Fprintf(os.Stderr, "recall: %s sessions were NOT searched — %v\n", f.Agent, f.Err)
	}
	defer func() {
		if len(failed) > 0 && isNotFound(err) {
			err = failed[0].Err
		}
	}()
	if len(all) == 0 {
		return threadTranscript(sel, ref)
	}
	return onlyTranscript(ref, all)
}

// listTranscripts is every session of the selected agents whose id starts with
// prefix, and the agents that could not be read while another one could.
func listTranscripts(sel archive.Selection, prefix string) (all []transcript, failed []archive.Failure, err error) {
	for _, agent := range sel.Agents {
		p, _ := archive.ProviderFor(agent)
		src, ok := p.(stats.Source)
		if !ok {
			return nil, nil, fperr.New(fperr.ArgError, "stats cannot read %s transcripts", agent)
		}
		sessions, err := src.Sessions(prefix)
		if err != nil {
			failed = append(failed, archive.Failure{Agent: agent, Err: err})
			continue
		}
		for _, s := range sessions {
			all = append(all, transcript{agent, src, s})
		}
	}
	if len(failed) > 0 && len(failed) == len(sel.Agents) {
		return nil, nil, failed[0].Err
	}
	return all, failed, nil
}

// onlyTranscript is the one session ref names: an exact id wins, else ref has to
// name one.
func onlyTranscript(ref string, all []transcript) (transcript, error) {
	if i := slices.IndexFunc(all, func(f transcript) bool { return f.session.ID == ref }); i >= 0 {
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
	return transcript{}, fperr.New(fperr.ArgError, "%q matches %d sessions: %s", ref, len(ids), strings.Join(head(ids, 5), " "))
}

// threadTranscript reads ref, which no session matched, as a RuCode thread and
// picks its newest session that still has a transcript.
func threadTranscript(sel archive.Selection, ref string) (transcript, error) {
	miss := noTranscript(ref, sel)
	thread, ok := parseThreadRef(ref)
	if !ok {
		return transcript{}, miss
	}
	ids, err := threadSessions(ref, thread, miss)
	if err != nil {
		return transcript{}, err
	}
	all, _, err := listTranscripts(sel, "")
	if err != nil {
		return transcript{}, err
	}
	for i := len(ids) - 1; i >= 0; i-- {
		at := slices.IndexFunc(all, func(f transcript) bool { return f.session.ID == ids[i] })
		if at < 0 {
			continue
		}
		note := fmt.Sprintf("recall: RuCode thread %s: this is its newest session with a transcript", thread)
		if others := slices.Delete(slices.Clone(ids), i, i+1); len(others) > 0 {
			note += "; also in the thread: " + strings.Join(others, " ")
		}
		fmt.Fprintln(os.Stderr, note)
		return all[at], nil
	}
	return transcript{}, fperr.New(fperr.NotFound,
		"RuCode thread %s: none of its sessions (%d) has a transcript on this machine", thread, len(ids))
}

// noTranscript tells a session whose transcript was deleted from one that never
// existed, which only the archive can. It is read as it stands: an update would
// be a write made for the sake of an error message.
func noTranscript(prefix string, sel archive.Selection) (err error) {
	c, openErr := openCorpus(true, scan.Tiers(true, true), nil)
	if openErr == nil {
		defer c.close()
		defer c.finish(&err)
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
	names := make([]string, len(sel.Agents))
	for i, a := range sel.Agents {
		names[i] = string(a)
	}
	msg := fmt.Sprintf("no %s transcript has a session id starting with %q", strings.Join(names, " or "), prefix)
	if len(sel.Skipped) > 0 {
		msg += " — --provider all reads every agent's"
	}
	return fperr.New(fperr.NotFound, "%s", msg)
}
