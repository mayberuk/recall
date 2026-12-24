package main

import (
	"cmp"
	"flag"
	"hash/maphash"
	"io"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/mayberuk/recall/internal/fperr"
	"github.com/mayberuk/recall/internal/hit"
	"github.com/mayberuk/recall/internal/rank"
	"github.com/mayberuk/recall/internal/render"
	"github.com/mayberuk/recall/internal/scan"
	"github.com/mayberuk/recall/internal/schema"
)

// list is turns without a query: every turn the filters keep, oldest first.
func (c *turnsCmd) list(out io.Writer, nextPage func(skip int) string) (err error) {
	g, f := c.g, c.f
	if f.Session == "" && f.filter.since.IsZero() && f.filter.until.IsZero() {
		return fperr.New(fperr.ArgError,
			"turns needs a query, or --session, --since or --until to list turns oldest first, e.g. `recall turns --session 5fd86b00 --mine`")
	}
	if len(f.Not) > 0 || f.Exact || f.AllTerms || f.Sort != "" {
		return fperr.New(fperr.ArgError, "--not, --exact, --all-terms and --sort need a query; a listing is every turn, oldest first")
	}

	sc := scopeOf(f)
	corp, err := openCorpus(f.NoUpdate, scan.Tiers(f.Results, f.Tools), &sc)
	if err != nil {
		return err
	}
	defer corp.close()
	defer corp.finish(&err)
	if err := corp.filterThread(f); err != nil {
		return err
	}

	res, set, err := scan.SearchSource(corp.src, scan.Query{
		Tiers: corp.tiers, ListAll: true, Keep: f.filter.keep(), CountWords: f.Words,
	})
	if err != nil {
		return err
	}
	corp.record(res)
	corp.unknown = corp.view.Unknown()
	// A listing has no terms, so there is nothing to report as carried.
	res.Match = scan.Match{}
	skipped := f.filter.snapshot()
	refs := inTimeOrder(set)

	view := render.Turns{Verb: "turns", Scope: sc, Hits: len(refs), Matched: len(refs), Listing: true, Skip: c.skip}
	if len(refs) == 0 {
		if view.Elsewhere, err = corp.listedElsewhere(f, sc); err != nil {
			return err
		}
	}

	pal := g.Palette(out)
	build := func(limit, chars int, shaped bool) ([]byte, error) {
		from := min(c.skip, len(refs))
		page := refs[from : from+min(limit, len(refs)-from)]
		view.Passages = view.Passages[:0]
		for _, ref := range page {
			r := set.Rec(ref)
			t, err := corp.view.Turn(r.At, int(r.TextLen))
			if err != nil {
				return nil, err
			}
			view.Passages = append(view.Passages,
				passageOf(t, rank.Passage{Session: &rank.Session{Repo: t.Repo, Branch: t.Branch}}, chars))
		}
		var limits []render.Limit
		if len(page) < len(refs) {
			limits = append(limits, render.Limit{Flag: "--limit", What: "turns", Shown: len(page), Total: len(refs)})
		}
		if shaped {
			limits = mergeBudgetLimit(limits, "turns", len(page), len(refs))
		}
		var notes []string
		if next := from + len(page); next < len(refs) {
			notes = append(notes, nextPage(next))
		}
		view.Coverage = corp.coverageOf(res, f, skipped, limits, notes...)
		return c.render(view, pal)
	}
	return c.emit(out, build, func() int { return len(view.Passages) })
}

// inTimeOrder is every turn oldest first and undated last, in the order show
// prints a session's turns. A copy is listed once: most archived turns carry no
// record id, so a turn's time and text are part of what identifies it.
func inTimeOrder(set *hit.Set) []hit.Ref {
	type turn struct {
		session uint32
		id      hit.ID
		voice   uint32
		at      time.Time
		text    uint64
		textLen uint32
	}
	tierOf := func(r *hit.Record) schema.Tier {
		_, tier := set.Voice(r.Voice)
		return tier
	}
	// A hash per turn, not the key: the whole window can be listed.
	seed, seen := maphash.MakeSeed(), make(map[uint64]struct{}, set.Len())
	refs := make([]hit.Ref, 0, set.Len())
	set.Each(func(ref hit.Ref, r *hit.Record) {
		at, _ := set.Time(r)
		key := turn{r.Session, r.ID(), r.Voice, at, r.Text, r.TextLen}
		h := maphash.Comparable(seed, key)
		if _, met := seen[h]; !met {
			seen[h] = struct{}{}
			refs = append(refs, ref)
		}
	})
	slices.SortStableFunc(refs, func(x, y hit.Ref) int {
		a, b := set.Rec(x), set.Rec(y)
		return cmp.Or(set.CompareTime(a, b), set.CompareUUID(a, b), cmp.Compare(tierRank(tierOf(a)), tierRank(tierOf(b))))
	})
	return refs
}

// listedElsewhere counts, by repo, the turns an empty repo-scoped listing
// would hold with --all.
func (c *corpus) listedElsewhere(f *searchFlags, sc render.Scope) ([]render.Elsewhere, error) {
	if sc.All || sc.Repo == "" {
		return nil, nil
	}
	every, err := c.everything()
	if err != nil {
		return nil, err
	}
	res, set, err := scan.SearchSource(every, scan.Query{
		Tiers: c.tiers, ListAll: true, Keep: f.filter.again(), CountWords: f.Words,
	})
	if err != nil {
		return nil, err
	}
	c.record(res)
	var out []render.Elsewhere
	for _, r := range rank.Rank(set, res.TurnsBySession, rank.Concentration).Facets.Repo {
		out = append(out, render.Elsewhere{Repo: displayRepo(r.Value), Hits: r.Hits, Sessions: r.Sessions})
	}
	return out, nil
}

// nextCommand is the command that prints a listing's next page. A relative
// --since or --until is pinned to the instant it meant, or the window would
// move between pages.
func (c *turnsCmd) nextCommand(skip int) string {
	parts := []string{"next page: recall turns"}
	c.fs.Visit(func(fl *flag.Flag) {
		v := fl.Value.String()
		switch fl.Name {
		case "skip":
			return
		case "since":
			v = pinned(v, c.f.filter.since)
		case "until":
			v = pinned(v, c.f.filter.until)
		}
		if b, ok := fl.Value.(interface{ IsBoolFlag() bool }); ok && b.IsBoolFlag() {
			if v == "true" {
				parts = append(parts, "--"+fl.Name)
			}
			return
		}
		parts = append(parts, "--"+fl.Name, render.ShellArg(v))
	})
	return strings.Join(append(parts, "--skip", strconv.Itoa(skip)), " ")
}

func pinned(v string, at time.Time) string {
	if _, ok := relative(strings.TrimSpace(v)); ok {
		return at.UTC().Format(time.RFC3339Nano)
	}
	return v
}
