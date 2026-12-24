package main

import (
	"flag"
	"io"
	"os"
	"strings"

	"github.com/mayberuk/recall/internal/fperr"
	"github.com/mayberuk/recall/internal/rank"
	"github.com/mayberuk/recall/internal/render"
	"github.com/mayberuk/recall/internal/scan"
	"github.com/mayberuk/recall/internal/schema"
	"github.com/mayberuk/recall/internal/style"
)

// Defaults for `turns`. Five passages is what fits a reply without crowding
// out the caller's own work; 700 bytes is a long paragraph, which is the unit a
// conclusion is usually stated in.
const (
	DefaultPassages = 5
	DefaultChars    = 700
)

type turnsCmd struct {
	fs    *flag.FlagSet
	g     *Globals
	f     *searchFlags
	chars int
	skip  int
}

func newTurnsCmd() *turnsCmd {
	c := &turnsCmd{fs: newFlags("turns"), g: NewGlobals(), f: newSearchFlags(), chars: DefaultChars}
	c.g.Bind(c.fs)
	// Set before binding: flag captures the default it will print in --help at
	// bind time, so a later assignment leaves the help text quoting 10.
	c.f.Limit = DefaultPassages
	c.f.bindFor(c.fs, "passages", "session:uuid citations")
	c.fs.IntVar(&c.chars, "chars", c.chars, "most characters of each turn to quote; 0 for the whole turn")
	c.fs.IntVar(&c.skip, "skip", c.skip, "without a query: turns to skip, for the next page")
	return c
}

func init() {
	Register("turns", func(args []string) error { return turns(args, os.Stdout) })
	Describe("turns", "[query]", "the passages themselves, ranked across every session; without a query, turns oldest first",
		newTurnsCmd().fs,
		`recall turns "why did we pick bitrise"`,
		"recall turns agvtool --all --limit 3",
		"recall turns codepush --author human --since 1m",
		"recall turns --session 5fd86b00 --mine",
		"recall turns --mine --since 2026-08-01T09:00 --until 2026-08-01T12:00")
}

// turns answers with the passage instead of the session. find, then choosing,
// then show is three round trips for one question, and an agent that pays
// context per attempt abandons after about two.
func turns(args []string, out io.Writer) error { return turnsPaged(args, out, nil) }

// turnsPaged is turns with the caller's own wording for a listing's next page;
// nil names the CLI command.
func turnsPaged(args []string, out io.Writer, nextPage func(c *turnsCmd, skip int) string) (err error) {
	c := newTurnsCmd()
	g, f := c.g, c.f
	words, err := parseArgs(c.fs, args)
	if err != nil {
		return err
	}
	if err := g.Check(); err != nil {
		return err
	}
	if err := f.check(); err != nil {
		return err
	}
	if c.chars < 0 {
		return fperr.New(fperr.ArgError, "--chars cannot be negative, got %d", c.chars)
	}
	if c.skip < 0 {
		return fperr.New(fperr.ArgError, "--skip cannot be negative, got %d", c.skip)
	}
	q := strings.TrimSpace(strings.Join(words, " "))
	if q == "" {
		if nextPage == nil {
			nextPage = (*turnsCmd).nextCommand
		}
		return c.list(out, func(skip int) string { return nextPage(c, skip) })
	}
	if c.skip > 0 {
		return fperr.New(fperr.ArgError, "--skip pages a listing without a query; with one, raise --limit")
	}

	sc := scopeOf(f)
	corp, err := openCorpus(f.NoUpdate, scan.Tiers(f.Results, f.Tools), &sc)
	if err != nil {
		return err
	}

	defer corp.close()
	defer corp.finish(&err)

	s, err := corp.search(q, f, rank.Concentration)
	if err != nil {
		return err
	}
	ranked, matched := s.ranked.Best(f.Limit), s.ranked.Matched()

	view := render.Turns{
		Verb:    "turns",
		Query:   q,
		Scope:   s.scope,
		Hits:    s.ranked.HitCount,
		Matched: matched,
	}
	pal := g.Palette(out)
	// shaped marks a retry run only because the first attempt was too big for
	// --budget.
	build := func(limit, chars int, shaped bool) ([]byte, error) {
		var limits []render.Limit
		shown := ranked[:min(limit, len(ranked))]
		if matched > limit {
			limits = append(limits, render.Limit{Flag: "--limit", What: "matched turns", Shown: len(shown), Total: matched})
		}
		if shaped {
			limits = mergeBudgetLimit(limits, "matched turns", len(shown), matched)
		}
		view.Passages = view.Passages[:0]
		for _, p := range shown {
			t, err := corp.view.Turn(p.At, p.TextLen)
			if err != nil {
				return nil, err
			}
			psg := passageOf(t, p, chars)
			psg.Provider = corp.providerOf(t.Origin)
			view.Passages = append(view.Passages, psg)
		}
		if len(view.Passages) == 0 {
			if view.Elsewhere, view.Terms, err = corp.elsewhere(q, f, s.scope); err != nil {
				return nil, err
			}
			if len(view.Terms) == 0 && len(view.Elsewhere) == 0 {
				view.Terms = termViews(s.scan.Terms)
			}
		}
		view.Coverage = corp.coverageOf(s.scan, f, s.skipped, limits, s.notes...)
		return c.render(view, pal)
	}

	return c.emit(out, build, func() int { return len(view.Passages) })
}

// emit renders at the caller's limits and, over --budget, at smaller ones.
// Quoted passages are the bulkiest thing recall prints, so a budget buys
// shorter quotes first and fewer of them second — a caller that named a budget
// wants an answer that fits, not a refusal.
func (c *turnsCmd) emit(out io.Writer, build func(limit, chars int, shaped bool) ([]byte, error), shown func() int) error {
	g, limit := c.g, c.f.Limit
	body, err := build(limit, c.chars, false)
	if err != nil {
		return err
	}
	if g.Budget > 0 {
		for _, attempt := range []struct{ limit, chars int }{
			{limit, DefaultChars / 2},
			{max(limit/2, 1), DefaultChars / 2},
			{1, DefaultChars / 2},
		} {
			if int64(len(body)) <= g.Cap() {
				break
			}
			if body, err = build(attempt.limit, attempt.chars, true); err != nil {
				return err
			}
		}
	}
	warnIfLarge(body, g, "--chars, --limit or --budget")
	if err := render.Emit(out, body, g.MaxBytes); err != nil {
		return err
	}
	if shown() == 0 {
		return fperr.New(fperr.NoHits, "no turns")
	}
	return nil
}

func (c *turnsCmd) render(view render.Turns, pal style.Palette) ([]byte, error) {
	switch {
	case c.g.Format == FormatJSON:
		return render.JSON(view)
	case c.g.Format == FormatJSONL:
		return view.JSONL()
	case c.f.IDs:
		return view.IDs(), nil
	case c.f.Brief:
		return render.WithSize(view.WithPalette(pal).Brief()), nil
	default:
		return render.WithSize(view.WithPalette(pal).Text()), nil
	}
}

func passageOf(t schema.Turn, p rank.Passage, chars int) render.Passage {
	text, truncated := quoteAround(t.Text, p.Offset, p.Length, chars)
	return render.Passage{
		Session:     t.Session,
		UUID:        t.UUID,
		Cite:        t.Session + ":" + t.UUID,
		TS:          t.TS,
		Repo:        displayRepo(p.Session.Repo),
		Branch:      p.Session.Branch,
		Tier:        t.Tier,
		Author:      t.Author,
		Agent:       t.Agent,
		Occurrences: p.Occurrences,
		Terms:       p.Terms,
		Text:        text,
		Truncated:   truncated,
		Length:      len(t.Text),
	}
}

// quoteAround keeps the passage centred on the match rather than starting at
// the top of a turn that can be tens of kilobytes. A cut says so in the output
// and names the command that returns the rest: nothing here is truncated
// silently.
func quoteAround(text string, offset, length, chars int) (string, bool) {
	if chars <= 0 || len(text) <= chars {
		return text, false
	}
	return render.Excerpt(text, offset, length, chars), true
}
