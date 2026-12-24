package main

import (
	"flag"
	"io"
	"os"
	"time"

	"github.com/mayberuk/recall/internal/rank"
	"github.com/mayberuk/recall/internal/render"
	"github.com/mayberuk/recall/internal/scan"
)

type whenCmd struct {
	fs *flag.FlagSet
	g  *Globals
	f  *searchFlags
}

func newWhenCmd() *whenCmd {
	c := &whenCmd{fs: newFlags("when"), g: NewGlobals(), f: newSearchFlags()}
	c.g.Bind(c.fs)
	c.f.bind(c.fs)
	return c
}

func init() {
	Register("when", func(args []string) error { return when(args, os.Stdout) })
	Describe("when", "<query>", "place a topic in time: first said, last said, and the months between",
		newWhenCmd().fs,
		"recall when codepush",
		"recall when wallet --all --brief")
}

func when(args []string, out io.Writer) (err error) {
	cmd := newWhenCmd()
	fs, g, f := cmd.fs, cmd.g, cmd.f
	words, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if err := g.Check(); err != nil {
		return err
	}
	if err := f.check(); err != nil {
		return err
	}
	q, err := queryOf(words, "when")
	if err != nil {
		return err
	}

	sc := scopeOf(f)
	c, err := openCorpus(f.NoUpdate, scan.Tiers(f.Results, f.Tools), &sc)
	if err != nil {
		return err
	}

	defer c.close()
	defer c.finish(&err)

	s, err := c.search(q, f, rank.Chronological)
	if err != nil {
		return err
	}
	sessions, limits, err := c.sessionViews(s.ranked.Sessions, f.Limit, f.Hits)
	if err != nil {
		return err
	}

	first, last := span(s.ranked.Sessions)
	view := render.When{
		Verb:     "when",
		Query:    q,
		Scope:    s.scope,
		Hits:     s.ranked.HitCount,
		First:    render.Day(first),
		Last:     render.Day(last),
		Buckets:  buckets(s.ranked.Facets.Month),
		Sessions: sessions,
	}
	if len(sessions) == 0 {
		if view.Elsewhere, view.Terms, err = c.elsewhere(q, f, s.scope); err != nil {
			return err
		}
		if len(view.Terms) == 0 && len(view.Elsewhere) == 0 {
			view.Terms = termViews(s.scan.Terms)
		}
	}
	view.Coverage = c.coverageOf(s.scan, f, s.skipped, limits, s.notes...)

	pal := g.Palette(out)
	body := render.WithSize(view.WithPalette(pal).Text())
	if f.Brief {
		body = render.WithSize(view.WithPalette(pal).Brief())
	}
	if f.IDs {
		body = view.IDs()
	}
	if err := emit(out, g, body, view); err != nil {
		return err
	}
	return foundSomething(view.Sessions)
}

// span is the earliest and latest dated hit across every ranked session, not
// only the ones the --limit cut kept: the question is when the topic ran, and a
// display cap must not shorten the answer.
func span(sessions []rank.Session) (first, last time.Time) {
	for _, s := range sessions {
		if !s.Dated {
			continue
		}
		if first.IsZero() || s.First.Before(first) {
			first = s.First
		}
		if s.Last.After(last) {
			last = s.Last
		}
	}
	return first, last
}

// buckets is the timeline, by month. Months rather than days because the corpus
// spans weeks and a daily histogram is mostly empty rows.
func buckets(months []rank.Facet) []render.Bucket {
	out := make([]render.Bucket, 0, len(months))
	for _, m := range months {
		out = append(out, render.Bucket{Month: m.Value, Hits: m.Hits, Sessions: m.Sessions})
	}
	return out
}
