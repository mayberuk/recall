package archive

import (
	"errors"
	"slices"
	"sync"
	"time"

	"github.com/mayberuk/recall/internal/fperr"
	"github.com/mayberuk/recall/internal/schema"
)

// Group is several agents' stores read as one corpus. Each keeps its own
// directory, cursor and coverage — nothing is pooled on disk — and the Group
// only joins what a caller asked for across all of them.
type Group struct {
	stores []*Store
}

// failures is what a pass over a group could not read, shared by its stores. A
// store opened on its own has none and can be set aside by nobody.
type failures struct {
	agents []schema.Agent

	mu     sync.Mutex
	failed []Failure
}

// Failure is an agent this run could not read, or could not read all of.
type Failure struct {
	Agent schema.Agent
	Err   error
}

// Failed lists them, in the order they were met.
func (g *Group) Failed() []Failure {
	if len(g.stores) == 0 || g.stores[0].failures == nil {
		return nil
	}
	f := g.stores[0].failures
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.failed)
}

// Lost reports an agent set aside whole, as against one read in part.
func (g *Group) Lost(agent schema.Agent) bool {
	return !slices.ContainsFunc(g.stores, func(s *Store) bool { return s.agent == agent })
}

// setAside records a failure to read one agent's corpus and reports that the
// run can go on without it, which takes another agent still sound: a run with
// one agent, named or alone on the machine, ends on its failure. A write that
// failed is not a corpus that cannot be read.
func (f *failures) setAside(agent schema.Agent, err error) bool {
	var fe *fperr.Error
	if f == nil || !errors.As(err, &fe) {
		return false
	}
	switch fe.Code {
	case fperr.CorpusUnreadable, fperr.SourceVanished, fperr.BadArchive:
	default:
		return false
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	lost := func(a schema.Agent) bool {
		return slices.ContainsFunc(f.failed, func(x Failure) bool { return x.Agent == a })
	}
	if !slices.ContainsFunc(f.agents, func(a schema.Agent) bool { return a != agent && !lost(a) }) {
		return false
	}
	if !lost(agent) {
		f.failed = append(f.failed, Failure{agent, err})
	}
	return true
}

// drop is setAside for a store nothing more is read from.
func (g *Group) drop(s *Store, err error) bool {
	if !s.failures.setAside(s.agent, err) {
		return false
	}
	// Built anew: deleting in place reads to escape analysis as g's array
	// reaching the heap, which costs the one-store group of a single read.
	kept := make([]*Store, 0, len(g.stores))
	for _, x := range g.stores {
		if x != s {
			kept = append(kept, x)
		}
	}
	g.stores = kept
	return true
}

// OpenGroup opens one store per selected agent.
//
// A selection naming no agent is refused rather than opened empty. It is
// reachable: asking for every agent on a machine that has none of them
// resolves to nothing, and a group of no stores answers every search with no
// matches, which reads exactly like a search that ran and found nothing.
func OpenGroup(sel Selection, opt Options) (*Group, error) {
	if len(sel.Agents) == 0 {
		return nil, fperr.New(fperr.CorpusUnreadable,
			"no agent has a session store to read (%s)", sel.Reason)
	}
	g := &Group{stores: make([]*Store, 0, len(sel.Agents))}
	shared := &failures{agents: sel.Agents}
	for _, agent := range sel.Agents {
		// Root and Provider name one agent's session store, so they cannot
		// travel across a selection; Dir can, because each store takes its own
		// subdirectory of it.
		each := opt
		each.Agent = agent
		each.Provider = nil
		each.Root = ""

		s, err := Open(each)
		if err != nil {
			return nil, err
		}
		s.failures = shared
		g.stores = append(g.stores, s)
	}
	return g, nil
}

// Stores are the group's stores, in selection order.
func (g *Group) Stores() []*Store { return g.stores }

// Refresh is what one pass over a group did: what each store did, in the
// group's order, and the coverage the group can claim afterwards.
//
// The coverage travels with the results because the pass already computed it.
// Reading it back with Coverage would re-parse every store's metadata, which
// carries an mtime and an oldest-record timestamp per source file — about
// 1.5 ms a store against a 14 ms warm query.
type Refresh struct {
	Stores   []Result
	Coverage Coverage
}

// Update refreshes every store and reports what each one did, in the same
// order. A store that cannot be read is dropped and listed by Failed. Any other
// failure stops there and returns the results already gathered: those
// stores really were updated, and reporting nothing would misstate the disk.
// The coverage returned alongside a failure widens only over those, for the
// same reason.
func (g *Group) Update() (Refresh, error) {
	out := Refresh{Stores: make([]Result, 0, len(g.stores))}
	for _, s := range slices.Clone(g.stores) {
		res, err := s.Update()
		if err != nil {
			if !g.drop(s, err) {
				return out, err
			}
			continue
		}
		out.Stores = append(out.Stores, res)
		out.Coverage = widen(out.Coverage, res.Coverage)
	}
	return out, nil
}

// WrittenAt is when the group was last written: the earliest write among its
// stores, and the zero time if any of them has never been written at all. A
// group is only as current as its stalest store, so the newest write would
// state a freshness the corpus as a whole does not have — and a store with no
// metadata yet is not stale, it is absent, which is what the zero time means
// for a single store too.
func (g *Group) WrittenAt() time.Time {
	var out time.Time
	for _, s := range g.stores {
		at := s.WrittenAt()
		if at.IsZero() {
			return time.Time{}
		}
		if out.IsZero() || at.Before(out) {
			out = at
		}
	}
	return out
}

// Coverage is what the group as a whole can claim. The boundaries widen to the
// outermost any store reaches and the tallies add up, but the per-file skew
// does not combine: it is one file's own measurement, so the group reports the
// widest one and the file that carries it.
//
// A store never built adds nothing, and Unbuilt names it; a group with no built
// store has no coverage to claim.
func (g *Group) Coverage() (Coverage, error) {
	var out Coverage
	var missing error
	built := 0
	for _, s := range slices.Clone(g.stores) {
		if !fileExists(s.MetaPath()) {
			_, missing = s.Coverage()
			continue
		}
		cov, err := s.Coverage()
		if err != nil {
			if !g.drop(s, err) {
				return Coverage{}, err
			}
			continue
		}
		out = widen(out, cov)
		built++
	}
	if built == 0 {
		if failed := g.Failed(); len(failed) > 0 {
			return Coverage{}, failed[0].Err
		}
		return Coverage{}, missing
	}
	return out, nil
}

// Unbuilt are the agents whose archive has never been written.
func (g *Group) Unbuilt() []schema.Agent {
	var out []schema.Agent
	for _, s := range g.stores {
		if !fileExists(s.MetaPath()) {
			out = append(out, s.agent)
		}
	}
	return out
}

// Stale reports that an older decoder wrote one of the stores, so the next
// Update rereads its transcripts.
func (g *Group) Stale() bool {
	for _, s := range g.stores {
		if s.Stale() {
			return true
		}
	}
	return false
}

func widen(out, cov Coverage) Coverage {
	if out.LiveFrom.IsZero() || (!cov.LiveFrom.IsZero() && cov.LiveFrom.Before(out.LiveFrom)) {
		out.LiveFrom = cov.LiveFrom
	}
	if out.ContentFrom.IsZero() || (!cov.ContentFrom.IsZero() && cov.ContentFrom.Before(out.ContentFrom)) {
		out.ContentFrom = cov.ContentFrom
	}
	if cov.ContentTo.After(out.ContentTo) {
		out.ContentTo = cov.ContentTo
	}
	out.LiveFiles += cov.LiveFiles
	out.Turns += cov.Turns
	out.Sessions += cov.Sessions
	if cov.MaxFileSkew > out.MaxFileSkew {
		out.MaxFileSkew, out.MaxSkewFile = cov.MaxFileSkew, cov.MaxSkewFile
	}
	return out
}
