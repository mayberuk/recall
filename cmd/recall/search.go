package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"os"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/mayberuk/recall/internal/archive"
	"github.com/mayberuk/recall/internal/fperr"
	"github.com/mayberuk/recall/internal/rank"
	"github.com/mayberuk/recall/internal/render"
	"github.com/mayberuk/recall/internal/repo"
	"github.com/mayberuk/recall/internal/rucode"
	"github.com/mayberuk/recall/internal/scan"
	"github.com/mayberuk/recall/internal/schema"
	"github.com/mayberuk/recall/internal/style"
)

// statsSuppressed turns the stats footer off for both binaries the
// differential harness compares — a wall-clock figure cannot be
// byte-identical between two runs, so the harness sets RECALL_NO_STATS and
// reads nothing else here. Read once at process start, the way
// internal/scan reads minShardTurns.
var statsSuppressed = os.Getenv(render.NoStatsEnv) != ""

// Defaults for the declared caps. They are declared rather than silent: scan
// emits one hit per occurrence and puts no ceiling on it, so a query like "the"
// yields hundreds of thousands, and a list quietly cut to ten is
// indistinguishable from a corpus that held ten.
const (
	DefaultLimit          = 10
	DefaultHitsPerSession = 3
)

// searchFlags are the flags a searching verb accepts on top of the globals.
type searchFlags struct {
	SearchFlags
	Mine     bool
	Exact    bool
	AllTerms bool
	Not      stringList
	Limit    int
	Hits     int
	Sort     string
	NoUpdate bool

	Author  string
	Branch  string
	Agent   string
	Session string
	Since   string
	Until   string

	IncludeSelf   bool
	IncludeRecall bool

	Brief bool
	IDs   bool
	Words bool

	filter filter
}

func newSearchFlags() *searchFlags {
	return &searchFlags{Limit: DefaultLimit, Hits: DefaultHitsPerSession}
}

// bind attaches the search flags. unit is what this verb ranks — sessions for
// find and when, passages for turns — because a flag's help text is read before
// the first invocation and a wrong noun there costs the attempt it saves.
func (s *searchFlags) bind(fs *flag.FlagSet) { s.bindFor(fs, "sessions", "session ids") }

func (s *searchFlags) bindFor(fs *flag.FlagSet, unit, ids string) {
	s.SearchFlags.Bind(fs)
	fs.BoolVar(&s.Mine, "mine", s.Mine, "only turns you typed, in RuCode those its database records as typed (the same as --author human)")
	fs.BoolVar(&s.Exact, "exact", s.Exact, "match terms literally, without stem expansion")
	fs.BoolVar(&s.AllTerms, "all-terms", s.AllTerms, "require every term, returning nothing rather than the best partial match")
	fs.Var(&s.Not, "not", "skip turns carrying this term; repeatable")
	fs.IntVar(&s.Limit, "limit", s.Limit, "most "+unit+" to show")
	fs.IntVar(&s.Hits, "hits", s.Hits, "most matched turns to show per session")
	fs.StringVar(&s.Sort, "sort", s.Sort, "override the verb's order: recent")
	fs.BoolVar(&s.NoUpdate, "no-update", s.NoUpdate, "search the archive as it stands, skipping the refresh from disk")
	fs.StringVar(&s.Author, "author", s.Author, "only turns by human, assistant, agent, system or unknown")
	fs.StringVar(&s.Branch, "branch", s.Branch, "only turns recorded on this git branch")
	fs.StringVar(&s.Agent, "agent", s.Agent, "only turns from a subagent whose name contains this")
	fs.StringVar(&s.Session, "session", s.Session, "only this session, by id or unique prefix; or a RuCode thread id or link, for all its sessions")
	fs.StringVar(&s.Since, "since", s.Since, "only turns at or after this: 2w, 3d, 12h, 45min, a date, or a UTC time like 2026-08-01T09:30")
	fs.StringVar(&s.Until, "until", s.Until, "only turns at or before this: 2w, 3d, 12h, 45min, a date, or a UTC time like 2026-08-01T09:30")
	fs.BoolVar(&s.IncludeSelf, "include-self", s.IncludeSelf, "include the session asking the question")
	fs.BoolVar(&s.IncludeRecall, "include-recall", s.IncludeRecall, "include recall's own recorded commands and output")
	fs.BoolVar(&s.Brief, "brief", s.Brief, "one line per session, no snippets")
	fs.BoolVar(&s.IDs, "ids", s.IDs, "print "+ids+" only, one per line")
	fs.BoolVar(&s.Words, "words", s.Words, "also count the words scanned, and the lines with them — a second pass over the scanned bytes")
}

// clock is a variable so that a test can move the instant ages count back from.
var clock = time.Now

func (s *searchFlags) check() error {
	if s.Limit <= 0 {
		return fperr.New(fperr.ArgError, "--limit must be positive, got %d", s.Limit)
	}
	if s.Hits < 0 {
		return fperr.New(fperr.ArgError, "--hits cannot be negative, got %d", s.Hits)
	}
	switch s.Sort {
	case "", "recent", "concentration", "chronological":
	default:
		return fperr.New(fperr.ArgError, "--sort takes recent, concentration or chronological, got %q", s.Sort)
	}
	return s.buildFilter(clock())
}

// buildFilter resolves the flags into the one predicate the scanner applies.
// --mine is kept as the spelling for author == human that the contract pins.
func (s *searchFlags) buildFilter(now time.Time) error {
	author, err := parseAuthor(s.Author)
	if err != nil {
		return err
	}
	authorFlag := "--author " + string(author)
	if s.Mine {
		if author != "" && author != schema.AuthorHuman {
			return fperr.New(fperr.ArgError, "--mine and --author %s ask for different turns", author)
		}
		author, authorFlag = schema.AuthorHuman, "--mine"
	}
	since, err := parseWhen("--since", s.Since, now)
	if err != nil {
		return err
	}
	until, err := parseWhen("--until", s.Until, now)
	if err != nil {
		return err
	}
	if !since.IsZero() && !until.IsZero() && until.Before(since) {
		return fperr.New(fperr.ArgError, "--until %s is before --since %s", s.Until, s.Since)
	}
	// Naming a session outranks the default exclusion of it: asking for your own
	// session by id is unambiguous, and silently returning nothing for it would
	// be the worst kind of narrowing.
	selves := callingSessions(s.IncludeSelf)
	if s.Session != "" {
		selves = slices.DeleteFunc(selves, func(id string) bool { return strings.HasPrefix(id, s.Session) })
	}
	s.filter = filter{
		author:     author,
		authorFlag: authorFlag,
		branch:     s.Branch,
		agent:      s.Agent,
		session:    s.Session,
		since:      since,
		until:      until,
		selves:     selves,
		dropRecall: !s.IncludeRecall,
	}
	return nil
}

// callerEnv are the variables the agents set to their own session id.
var callerEnv = []string{"CLAUDE_CODE_SESSION_ID", "CODEX_THREAD_ID", "CODEX_SESSION_ID"}

// callingSessions is every session id the caller's environment names. A Codex
// process started from a Claude Code one inherits both ids, so one is not enough
// to leave the caller out.
func callingSessions(include bool) []string {
	if include {
		return nil
	}
	var ids []string
	for _, k := range callerEnv {
		if v := os.Getenv(k); v != "" && !slices.Contains(ids, v) {
			ids = append(ids, v)
		}
	}
	return ids
}

// parseArgs parses flags that appear after the query as well as before it.
// stdlib flag stops at the first non-flag argument, so `recall find agvtool
// --all` would otherwise search for the words "agvtool --all" — which is what
// an agent writes, and it fails silently by finding nothing.
func parseArgs(fs *flag.FlagSet, args []string) ([]string, error) {
	var positional []string
	for {
		if err := parseFlags(fs, args); err != nil {
			return nil, err
		}
		if fs.NArg() == 0 {
			return positional, nil
		}
		positional = append(positional, fs.Arg(0))
		args = fs.Args()[1:]
	}
}

func queryOf(words []string, verb string) (string, error) {
	q := strings.TrimSpace(strings.Join(words, " "))
	if q == "" {
		return "", fperr.New(fperr.ArgError,
			"%s needs something to look for, e.g. `recall %s agvtool` — to list turns without a search: `recall turns --session 5fd86b00 --mine`", verb, verb)
	}
	return q, nil
}

// corpus is the archive as one command sees it: the turns of the tiers it
// asked for, both coverage boundaries, and whether the refresh from disk ran.
type corpus struct {
	group *archive.Group

	// view holds the tiers' files open until close, so that every pass, and every
	// turn read back to be printed, sees one state of the archive.
	view turnReader

	// src is what the search reads: the turns that can be in scope. wide is
	// every turn, for the probes that look past it, and is nil when src already
	// is. Neither holds turns: each pass reads them again.
	src  scan.Source
	wide func() (scan.Source, error)

	// scope is the repo scope the load was narrowed to, nil for a command that
	// does not search. The search reuses it rather than resolving the cwd again: a
	// remote changed in between would filter for a repo whose blocks were never
	// read.
	scope *render.Scope

	// agents are the stores this run reads. leftOut have sessions here that a
	// narrowing skipped, and unbuilt have no archive to read under --no-update.
	agents, leftOut, unbuilt []schema.Agent

	tiers     []schema.Tier
	unknown   []string
	coverage  archive.Coverage
	refreshed bool

	// refreshedAgo is how stale the archive is in words. With --no-update in the
	// mix a caller otherwise cannot tell whether it is reading current data.
	refreshedAgo string

	// threadNote says which sessions a RuCode thread id stood for.
	threadNote string

	// senders names who wrote what RuCode delivered.
	senders *rucode.Senders

	// startedAt is set on the first line of openCorpus, so the elapsed figure
	// the stats footer reports covers the archive refresh, the load, every
	// scan and every probe. It excludes flag parsing before it and the final
	// render-and-write after it: the latter cannot be included without the
	// fixpoint render.WithSize needs, which elapsed cannot converge on.
	startedAt time.Time

	// work is what every scan.Search call on this corpus has cost so far,
	// summed across however many passes one command makes.
	work searchWork

	// elsewhereCache memoises (*corpus).elsewhere by query, so the --budget
	// retry loop in fitToBudget cannot re-run — or re-count — the
	// whole-machine probe. A corpus is used by one goroutine per command:
	// fitToBudget's retries are a sequential loop, never concurrent calls, so
	// the map needs no lock.
	elsewhereCache map[string]elsewhereHit
}

// searchWork accumulates what every scan.Search call on one corpus actually
// cost: the scoped search, the wider probes, and the survey a zero-result
// Search runs on its own. Under-reporting work that happened is the same
// failure as overstating it, so every pass is added in rather than only the
// first.
type searchWork struct {
	bytes, lines, words int64
	turns, passes       int

	// wordsCounted is true once any recorded pass asked for CountWords. All
	// passes in one command carry the same --words value, so this only ever
	// flips once.
	wordsCounted bool
}

// record folds one scan's cost into the corpus's running total.
func (c *corpus) record(res scan.Result) {
	c.work.bytes += res.BytesScanned
	c.work.turns += res.TurnsScanned
	c.work.passes += res.Passes
	if res.WordsCounted {
		c.work.wordsCounted = true
		c.work.lines += res.LinesScanned
		c.work.words += res.WordsScanned
	}
}

// elsewhereHit is one query's memoised elsewhere result.
type elsewhereHit struct {
	repos []render.Elsewhere
	terms []render.Term
}

// openCorpus resolves which agents' transcripts this run reads, opens a store
// for each and in it only the tiers about to be searched — the conversation
// tier alone is 51 MB of the archive's 261 MB, and reading the rest is the
// whole difference between a 14 ms query and a 2.3 s one. The caller closes it.
//
// The group derives each store from the selection, so nothing here names a
// session root or hands over a decoder: either would pin the read to
// claude-code whatever the caller asked for. Resolve is still injected and
// still runs single-threaded, because resolving an identity reads git state.
//
// The stores decode through the registry's own provider instances rather than
// freshly built ones, the way `recall doctor` does. A registered provider
// accumulates what it has decoded across a process, which doctor reports and a
// search does not.
//
// sc, when set, is the scope every search on this corpus uses, and lets the
// group skip archive blocks that hold no turn in it.
func openCorpus(noUpdate bool, tiers []schema.Tier, sc *render.Scope) (*corpus, error) {
	startedAt := time.Now()
	sel, err := archive.Select()
	if err != nil {
		return nil, err
	}
	senders := rucode.Open(rucode.DefaultPath())
	group, err := archive.OpenGroup(sel, archive.Options{Resolve: repo.New().Repo, Attribute: senders.Attribute})
	if err != nil {
		return nil, err
	}
	c := &corpus{group: group, senders: senders, tiers: tiers, startedAt: startedAt, scope: sc, agents: sel.Agents, leftOut: sel.Skipped}
	if !noUpdate {
		announceSlowUpdate(os.Stderr, group)
	}
	if noUpdate {
		cov, err := group.Coverage()
		if err != nil {
			if len(group.Failed()) == 0 && len(group.Unbuilt()) == len(group.Stores()) {
				return nil, fperr.New(fperr.BadArchive,
					"there is no archive to search yet; run the same command without --no-update to build one")
			}
			return nil, err
		}
		c.coverage, c.unbuilt = cov, group.Unbuilt()
		c.refreshedAgo = ago(time.Since(oldestWrite(group)))
	} else {
		res, err := group.Update()
		if err != nil {
			return nil, stillSearchable(err, group)
		}
		c.coverage, c.refreshed = res.Coverage, true
		c.refreshedAgo = "just now"
	}
	view, err := group.Open(tiers...)
	if err != nil {
		return nil, err
	}
	c.view = view
	var keep func(string) bool
	if sc != nil {
		keep = repoMatcher(*sc)
	}
	src, err := view.Blocks(keep)
	if err != nil {
		c.close()
		return nil, err
	}
	c.src = src
	if keep != nil {
		c.wide = func() (scan.Source, error) { return view.Blocks(nil) }
	}
	return c, nil
}

// stillSearchable adds, to a failure to write, the way to search without
// writing.
func stillSearchable(err error, group *archive.Group) error {
	var fe *fperr.Error
	if !errors.As(err, &fe) || fe.Code != fperr.AtomicWriteFailed || len(group.Unbuilt()) == len(group.Stores()) {
		return err
	}
	out := *fe
	out.Msg += " — --no-update still searches what is archived"
	return &out
}

const rereadNotice = "recall: reading the transcripts still on disk once more, because this version keeps more messages and names senders differently — this run takes longer than usual"

// announceSlowUpdate says why a run is about to take longer. It runs before the
// work: a silent build reads as a hang.
func announceSlowUpdate(w io.Writer, group *archive.Group) {
	switch unbuilt := group.Unbuilt(); {
	case group.Stale():
		fmt.Fprintln(w, rereadNotice)
	case len(unbuilt) == len(group.Stores()):
		fmt.Fprintln(w, "recall: building the archive from the whole session store — this happens once and takes a second or two")
	case len(unbuilt) > 0:
		fmt.Fprintf(w, "recall: building the %s archive from its whole session store — this happens once and takes a second or two\n", agentList(unbuilt))
	}
}

// oldestWrite is the earliest write among the stores that have an archive.
func oldestWrite(group *archive.Group) time.Time {
	var out time.Time
	for _, s := range group.Stores() {
		if at := s.WrittenAt(); !at.IsZero() && (out.IsZero() || at.Before(out)) {
			out = at
		}
	}
	return out
}

func agentList(agents []schema.Agent) string {
	names := make([]string, len(agents))
	for i, a := range agents {
		names[i] = string(a)
	}
	return strings.Join(names, ", ")
}

// providerOf names the agent a result came from, or nothing when only one was
// searched.
func (c *corpus) providerOf(origin schema.Agent) string {
	if len(c.agents) < 2 {
		return ""
	}
	return string(origin)
}

// agentNotes are the footer lines for agents this run did not read.
func (c *corpus) agentNotes() []string {
	out := c.failureNotes()
	if len(c.leftOut) > 0 {
		out = append(out, fmt.Sprintf("narrowed to %s — %s sessions were NOT searched (--provider all)",
			agentList(c.agents), agentList(c.leftOut)))
	}
	if len(c.unbuilt) > 0 {
		out = append(out, fmt.Sprintf("%s has no archive yet and was NOT searched (run without --no-update)",
			agentList(c.unbuilt)))
	}
	return out
}

// turnReader is the open archive a corpus reads its printed turns back from.
type turnReader interface {
	Turn(at int64, textLen int) (schema.Turn, error)

	// Unknown names the tiers met so far that this build does not recognise.
	// internal/archive files such a turn in the conversation file, so every
	// search reads it — but internal/scan matches only the three it knows, so it
	// is read and not searched. That gap is exactly the shape of a silent false
	// negative, so the coverage line says so.
	Unknown() []string
	Close() error
}

// failureNotes name the agents that could not be read, and why.
func (c *corpus) failureNotes() []string {
	if c.group == nil {
		return nil
	}
	var out []string
	for _, f := range c.group.Failed() {
		how := "NOT all searched"
		if c.group.Lost(f.Agent) {
			how = "NOT searched"
		}
		out = append(out, fmt.Sprintf("%s sessions were %s — %v", f.Agent, how, f.Err))
	}
	return out
}

// finish runs on a command's way out. It names on stderr the agents that could
// not be read, and does not let "nothing found" stand for them.
func (c *corpus) finish(err *error) {
	notes := c.failureNotes()
	if len(notes) == 0 {
		return
	}
	for _, n := range notes {
		fmt.Fprintln(os.Stderr, "recall: "+n)
	}
	var fe *fperr.Error
	if errors.As(*err, &fe) && (fe.Code == fperr.NoHits || fe.Code == fperr.NotFound) {
		*err = c.group.Failed()[0].Err
	}
}

// close lets go of the archive's files. The turns already read stay valid.
func (c *corpus) close() { _ = c.view.Close() }

// everything is every turn whatever the scope.
func (c *corpus) everything() (scan.Source, error) {
	if c.wide == nil {
		return c.src, nil
	}
	return c.wide()
}

func knownTier(t schema.Tier) bool {
	switch t {
	case schema.TierConversation, schema.TierInvocation, schema.TierResult:
		return true
	}
	return false
}

// scopeOf is the repo the query runs against. The default is the repo the
// caller is standing in, because that is the common case; a cwd that belongs to
// no repo falls back to machine-wide rather than to a scope that would match
// only the sessions run outside a repo.
func scopeOf(f *searchFlags) render.Scope {
	cwd, _ := os.Getwd()
	sc := render.Scope{CWD: cwd, All: f.All}
	switch {
	case f.All:
		return sc
	case f.Repo != "":
		sc.Repo = f.Repo
		return sc
	}
	id := repo.New().Resolve(cwd)
	if id.Kind == repo.KindNone {
		sc.All = true
		return sc
	}
	sc.Repo = id.ID
	return sc
}

// repoMatcher is the scope's test for one turn's repo, or nil for a search with
// no repo scope. The match is a substring fallback so a caller can pass `--repo
// api-server` rather than the whole normalized remote, which is what the
// identity actually is.
func repoMatcher(sc render.Scope) func(string) bool {
	if sc.All || sc.Repo == "" {
		return nil
	}
	needle := strings.ToLower(sc.Repo)
	return func(r string) bool {
		return r == sc.Repo || strings.Contains(strings.ToLower(r), needle)
	}
}

// searched is one query's outcome, plus the raw scan the coverage line needs
// for the counts it states.
type searched struct {
	scan   scan.Result
	ranked rank.Result
	scope  render.Scope

	// skipped is what the default exclusions removed from this search.
	skipped drops

	// notes are the coverage lines this search alone can state — chiefly that
	// another checkout answers the query better than this one does. They live
	// here so every verb that searches gets them from one place.
	notes []string
}

// search runs one query and returns the ranked sessions plus the raw scan,
// which the coverage line needs for the counts it states.
//
// The nearby-terms survey always runs here, even when a whole-machine probe
// is coming behind it, because it is where a misspelling's own-repo answer
// comes from — skipping it would report an answer the caller's own repo
// holds as merely "found elsewhere".
func (c *corpus) search(q string, f *searchFlags, mode rank.Mode) (searched, error) {
	if err := c.filterThread(f); err != nil {
		return searched{}, err
	}
	res, hits, err := scan.SearchSource(c.src, scan.Query{
		Text:       q,
		Tiers:      c.tiers,
		Exact:      f.Exact,
		AllTerms:   f.AllTerms,
		Not:        f.Not,
		Keep:       c.keep(f),
		Again:      f.filter.again(),
		CountWords: f.Words,
	})
	if err != nil {
		return searched{}, err
	}
	c.record(res)
	c.unknown = c.view.Unknown()
	if f.Sort == "recent" {
		mode = rank.Recent
	}
	out := searched{
		scan:    res,
		ranked:  rank.Rank(hits, res.TurnsBySession, mode),
		scope:   *c.scope,
		skipped: f.filter.snapshot(),
	}
	out.notes, err = c.betterElsewhere(q, f, out)
	return out, err
}

// elsewhere probes the whole machine after a repo-scoped miss. Reporting a bare
// zero when the answer sits in another checkout is the failure this tool exists
// to invert, and it is acceptance case a5.
func (c *corpus) elsewhere(q string, f *searchFlags, sc render.Scope) ([]render.Elsewhere, []render.Term, error) {
	if sc.All || sc.Repo == "" {
		return nil, nil, nil
	}
	if hit, ok := c.elsewhereCache[q]; ok {
		return hit.repos, hit.terms, nil
	}
	repos, terms, err := c.elsewhereUncached(q, f, sc)
	if err != nil {
		return nil, nil, err
	}
	if c.elsewhereCache == nil {
		c.elsewhereCache = map[string]elsewhereHit{}
	}
	c.elsewhereCache[q] = elsewhereHit{repos: repos, terms: terms}
	return repos, terms, nil
}

// elsewhereUncached runs the whole-machine probe elsewhere memoises. It scans
// the corpus that costs a search this footer has to account for — the caller
// records it into the corpus's work exactly once, by way of the cache.
func (c *corpus) elsewhereUncached(q string, f *searchFlags, sc render.Scope) ([]render.Elsewhere, []render.Term, error) {
	every, err := c.everything()
	if err != nil {
		return nil, nil, err
	}
	res, hits, err := scan.SearchSource(every, scan.Query{
		Text:       q,
		Tiers:      c.tiers,
		Exact:      f.Exact,
		AllTerms:   f.AllTerms,
		Not:        f.Not,
		Keep:       f.filter.again(),
		CountWords: f.Words,
	})
	if err != nil {
		return nil, nil, err
	}
	c.record(res)
	if hits.Len() == 0 {
		return nil, termViews(res.Terms), nil
	}

	inScope := repoMatcher(sc)
	out := []render.Elsewhere{}
	for _, r := range rank.Rank(hits, res.TurnsBySession, rank.Concentration).Facets.Repo {
		if !inScope(r.Value) {
			out = append(out, render.Elsewhere{Repo: displayRepo(r.Value), Hits: r.Hits, Sessions: r.Sessions})
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Hits != out[j].Hits {
			return out[i].Hits > out[j].Hits
		}
		return out[i].Repo < out[j].Repo
	})
	return out, nil, nil
}

// betterElsewhere is the repo-scoped half of the failure this tool exists to
// invert, re-armed for relaxed matching. The wider probe fires only on a bare
// zero, and a query that could not be met in full no longer returns zero — it
// returns weak local partial matches, which look answered. So when the machine
// carries more of the query than this repo does, the footer says so.
func (c *corpus) betterElsewhere(q string, f *searchFlags, s searched) ([]string, error) {
	if s.scope.All || s.scope.Repo == "" || !s.scan.Match.Relaxed() || len(s.ranked.Sessions) == 0 {
		return nil, nil
	}
	every, err := c.everything()
	if err != nil {
		return nil, err
	}
	wide, err := scan.Measure(every, scan.Query{
		Text:       q,
		Tiers:      c.tiers,
		Exact:      f.Exact,
		AllTerms:   f.AllTerms,
		Not:        f.Not,
		Keep:       f.filter.again(),
		NearbyMax:  -1,
		CountWords: f.Words,
	})
	if err != nil {
		return nil, err
	}
	c.record(wide)
	if wide.Match.Required <= s.scan.Match.Required {
		return nil, nil
	}
	return []string{fmt.Sprintf(
		"turns elsewhere on this machine carry %d of the %d terms, against %d here — run: recall find %s --all",
		wide.Match.Required, wide.Match.Total, s.scan.Match.Required, render.ShellArg(q))}, nil
}

func displayRepo(id string) string {
	if id == "" {
		return "(no repo recorded)"
	}
	return id
}

// coverageOf assembles the line every searching command emits. Both boundaries
// come from the archive and neither is derived from the other.
func (c *corpus) coverageOf(res scan.Result, f *searchFlags, skipped drops, limits []render.Limit, notes ...string) render.Coverage {
	cov := render.Coverage{
		Sessions:         res.Sessions,
		SessionsSearched: res.SessionsScanned,
		Turns:            res.Turns,
		TurnsSearched:    res.TurnsScanned,
		Searched:         res.Tiers,
		Unsearched:       res.Unsearched(),
		LiveFrom:         c.coverage.LiveFrom,
		ContentFrom:      c.coverage.ContentFrom,
		ContentTo:        c.coverage.ContentTo,
		LiveFromAt:       render.Stamp(c.coverage.LiveFrom),
		ContentFromAt:    render.Stamp(c.coverage.ContentFrom),
		ContentToAt:      render.Stamp(c.coverage.ContentTo),
		ArchiveReaches:   c.coverage.ReachesBeforeLive(),
		Refreshed:        c.refreshed,
		RefreshedAgo:     c.refreshedAgo,
		Query: render.Query{
			Terms:    res.Match.Terms,
			Dropped:  res.Match.Dropped,
			Excluded: res.Match.Excluded,
			Required: res.Match.Required,
			Total:    res.Match.Total,
			Carried:  res.Match.Carried,
			Expanded: expansionViews(res.Match.Expanded),
		},
		Limits: append(limits, filterLimits(f, res)...),
		Notes:  append(notes, c.notes(f, skipped)...),
	}
	if !statsSuppressed {
		cov.Stats = &render.Stats{
			Bytes:      c.work.bytes,
			Lines:      c.work.lines,
			LinesKnown: c.work.wordsCounted,
			Words:      c.work.words,
			WordsKnown: c.work.wordsCounted,
			Turns:      c.work.turns,
			Passes:     c.work.passes,
			ElapsedMS:  elapsedMS(c.startedAt),
		}
	}
	return cov
}

// elapsedMS is the time since startedAt in milliseconds, rounded to one
// decimal place so the figure a caller times a search by is stable rather
// than a float with as many digits as the clock happened to return.
func elapsedMS(startedAt time.Time) float64 {
	return math.Round(float64(time.Since(startedAt).Microseconds())/100) / 10
}

// keep is the filter's predicate, which also counts the left-out messages of
// sessions RuCode's database here does not list.
func (c *corpus) keep(f *searchFlags) func(*schema.Turn) bool {
	f.filter.listed = c.senders.Listed
	return f.filter.keep()
}

// senderNotes says what RuCode's database could not be asked, and why.
func (c *corpus) senderNotes() []string {
	why := c.senders.Trouble()
	if why == "" {
		return nil
	}
	return []string{fmt.Sprintf(
		"RuCode's database could not be read (%s), so who sent the messages it delivered was not looked up", why)}
}

func (c *corpus) notes(f *searchFlags, skipped drops) []string {
	out := c.agentNotes()
	if f != nil {
		narrowings := skipped.narrowings()
		if skipped.unknown > 0 && c.senders.Missing() {
			narrowings = append(narrowings, "there is no RuCode database here to look up who sent them")
		}
		out = append(out, narrowings...)
	}
	out = append(out, c.senderNotes()...)
	if c.threadNote != "" {
		out = append(out, c.threadNote)
	}
	if len(c.unknown) > 0 {
		out = append(out, fmt.Sprintf(
			"a tier this build does not know is present (%s) and was read but not matched — run `recall doctor`",
			strings.Join(c.unknown, ", ")))
	}
	return out
}

// ago puts a duration in the words a reader skims, coarsening as it grows: the
// question is whether the archive is current, not how many seconds old it is.
func ago(d time.Duration) string {
	switch {
	case d < 2*time.Second:
		return "just now"
	case d < time.Minute:
		return fmt.Sprintf("%d s ago", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%d min ago", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%d h ago", int(d.Hours()))
	default:
		return fmt.Sprintf("%d days ago", int(d.Hours()/24))
	}
}

// sessionViews cuts the ranked sessions down to what will be printed and
// reports the caps it applied, which the coverage line then declares.
func (c *corpus) sessionViews(sessions []rank.Session, limit, perSession int) ([]render.Session, []render.Limit, error) {
	var limits []render.Limit
	shown := sessions
	if len(shown) > limit {
		shown = shown[:limit]
		limits = append(limits, render.Limit{Flag: "--limit", What: "sessions", Shown: limit, Total: len(sessions)})
	}

	out := make([]render.Session, 0, len(shown))
	cutHits, allHits := 0, 0
	for i := range shown {
		s := &shown[i]
		matched := s.Best(perSession)
		allHits += s.Matched()
		cutHits += len(matched)
		view := render.Session{
			ID:         s.ID,
			Repo:       displayRepo(s.Repo),
			Branch:     s.Branch,
			Hits:       s.HitCount,
			HitTurns:   s.Matched(),
			Turns:      s.Turns,
			TurnsKnown: s.TurnsKnown,
			AgentHits:  s.AgentHits,
			Score:      s.Score,
			First:      render.Day(s.First),
			Last:       render.Day(s.Last),
			Shown:      make([]render.Hit, 0, len(matched)),
		}
		for _, m := range matched {
			t, err := c.view.Turn(m.At, m.TextLen)
			if err != nil {
				return nil, nil, err
			}
			view.Shown = append(view.Shown, hitView(t, m))
			view.Provider = c.providerOf(t.Origin)
		}
		if len(matched) == 0 && len(c.agents) > 1 {
			for _, m := range s.Best(1) {
				t, err := c.view.Turn(m.At, m.TextLen)
				if err != nil {
					return nil, nil, err
				}
				view.Provider = c.providerOf(t.Origin)
			}
		}
		out = append(out, view)
	}
	if cutHits < allHits {
		limits = append(limits, render.Limit{Flag: "--hits", What: "matched turns", Shown: cutHits, Total: allHits})
	}
	return out, limits, nil
}

func hitView(t schema.Turn, m rank.Matched) render.Hit {
	return render.Hit{
		UUID:        t.UUID,
		TS:          t.TS,
		Tier:        t.Tier,
		Author:      t.Author,
		Agent:       t.Agent,
		Offset:      m.Offset,
		Length:      m.Length,
		Occurrences: m.Occurrences,
		Match:       m.Kind,
		Terms:       m.Terms,
		Snippet:     render.Snippet(t.Text, m.Offset, m.Length, render.DefaultSnippet),
	}
}

func facetViews(facets []rank.Facet) []render.Facet {
	out := make([]render.Facet, 0, len(facets))
	for _, f := range facets {
		out = append(out, render.Facet{Value: f.Value, Hits: f.Hits, Sessions: f.Sessions})
	}
	return out
}

func expansionViews(exps []scan.Expansion) []render.Expansion {
	if len(exps) == 0 {
		return nil
	}
	out := make([]render.Expansion, 0, len(exps))
	for _, e := range exps {
		view := render.Expansion{Term: e.Term, Variants: e.Variants, Distance: e.Distance, Synonym: e.Synonym}
		if e.Synonym {
			view.Version = scan.SynonymsVersion
		}
		out = append(out, view)
	}
	return out
}

func termViews(reports []scan.TermReport) []render.Term {
	out := make([]render.Term, 0, len(reports))
	for _, r := range reports {
		t := render.Term{Term: r.Term, Turns: r.Turns}
		for _, n := range r.Nearby {
			t.Nearby = append(t.Nearby, n.Text)
		}
		out = append(out, t)
	}
	return out
}

// lined is a view that can emit one object per line. Everything that accepts
// --format jsonl implements it, so accepting the flag and printing prose is a
// compile error rather than a silent disappointment.
type lined interface{ JSONL() ([]byte, error) }

func emit(out io.Writer, g *Globals, human []byte, machine lined) error {
	body := human
	switch g.Format {
	case FormatJSON:
		b, err := render.JSON(machine)
		if err != nil {
			return err
		}
		body = b
	case FormatJSONL:
		b, err := machine.JSONL()
		if err != nil {
			return err
		}
		body = b
	}
	return render.Emit(out, body, g.MaxBytes)
}

// filterLimits is the narrowing the caller asked for, stated in the same footer
// as every other one.
func filterLimits(f *searchFlags, res scan.Result) []render.Limit {
	if f == nil {
		return nil
	}
	return f.filter.limits(res.TurnsScanned, res.Turns)
}

// LargeAnswer is the size past which a text answer is worth warning about. It
// is a fraction of --max-bytes on purpose: the cap is the point of refusal, and
// a caller that has to page an answer out to a file has already lost, at a size
// well under it.
const LargeAnswer = 16 << 10

// warnIfLarge tells a caller how to ask for less, before it has to work out for
// itself why its context just filled up. It goes to stderr so the answer on
// stdout is unchanged, and it stays quiet for a caller that already set a
// budget or asked for a machine format.
func warnIfLarge(body []byte, g *Globals, levers string) {
	n := plainLen(body)
	if g.Format != FormatText || g.Budget > 0 || n < LargeAnswer {
		return
	}
	fmt.Fprintf(os.Stderr, "recall: this answer is %.1f KB (~%d tokens) — narrow it with %s\n",
		float64(n)/1024, n/render.BytesPerToken, levers)
}

// plainLen is what an answer weighs to whoever reads it. Every size the CLI
// reports or compares goes through here, because colour is bytes the terminal
// eats: counting them would shrink answers, trip the large-answer warning, and
// spend a caller's budget on escape sequences it never sees.
func plainLen(body []byte) int { return len(style.Strip(string(body))) }
