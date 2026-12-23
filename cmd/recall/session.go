package main

import (
	"cmp"
	"slices"
	"strings"
	"time"

	"github.com/mayberuk/recall/internal/fperr"
	"github.com/mayberuk/recall/internal/scan"
	"github.com/mayberuk/recall/internal/schema"
)

// located is one session and the blocks of the archive that hold its turns.
type located struct {
	id string
	in map[int]bool
}

func (l located) holds(block int) bool { return l.in[block] }

// locate is every session match accepts, with the blocks that hold its turns.
func locate(src scan.Source, match func(id string) bool) (map[string]map[int]bool, error) {
	type found map[string]map[int]bool
	parts, err := scan.Over(src, nil, func() found { return found{} }, func(f found, block int, turns []schema.Turn) {
		last := ""
		for i := range turns {
			id := turns[i].Session
			if id == last || !match(id) {
				continue
			}
			in := f[id]
			if in == nil {
				id = strings.Clone(id)
				in = map[int]bool{}
				f[id] = in
			}
			in[block], last = true, id
		}
	})
	if err != nil {
		return nil, err
	}
	all := found{}
	for _, part := range parts {
		for id, in := range part {
			if all[id] == nil {
				all[id] = map[int]bool{}
			}
			for b := range in {
				all[id][b] = true
			}
		}
	}
	return all, nil
}

// resolveSession accepts a unique prefix, because a session id is 36 characters
// and every one of them comes off another command's output. An id that is the
// prefix itself wins over any longer one.
func resolveSession(src scan.Source, prefix string) (located, error) {
	if prefix == "" {
		return located{}, fperr.New(fperr.ArgError, "show needs a session id")
	}
	all, err := locate(src, func(id string) bool { return strings.HasPrefix(id, prefix) })
	if err != nil {
		return located{}, err
	}
	if in, ok := all[prefix]; ok {
		return located{id: prefix, in: in}, nil
	}
	ids := make([]string, 0, len(all))
	for id := range all {
		ids = append(ids, id)
	}
	slices.Sort(ids)

	switch len(ids) {
	case 0:
		return located{}, fperr.New(fperr.NotFound,
			"no session matches %q — pass a session id or a unique prefix of one, a RuCode thread id (full UUID) or a t3-thread:// link", prefix)
	case 1:
		return located{id: ids[0], in: all[ids[0]]}, nil
	default:
		return located{}, fperr.New(fperr.ArgError, "%q matches %d sessions: %s", prefix, len(ids), strings.Join(head(ids, 5), " "))
	}
}

func head(ids []string, n int) []string {
	if len(ids) <= n {
		return ids
	}
	return append(ids[:n:n], "…")
}

// sessionTurns is one session's turns in the order they were written, out of
// the blocks pick accepts or every block. The archive keeps a file per tier and
// returns them file by file, so a multi-tier read arrives grouped by tier;
// without re-interleaving, show would print every reply before any of the tool
// output that produced it.
func sessionTurns(src scan.Source, id string, pick func(block int) bool) ([]schema.Turn, error) {
	type piece struct {
		block int
		turns []schema.Turn
	}
	parts, err := scan.Over(src, pick, func() *[]piece { return &[]piece{} }, func(out *[]piece, block int, turns []schema.Turn) {
		var mine []schema.Turn
		for i := range turns {
			if turns[i].Session == id {
				mine = append(mine, turns[i].Clone())
			}
		}
		if len(mine) > 0 {
			*out = append(*out, piece{block, mine})
		}
	})
	if err != nil {
		return nil, err
	}
	var pieces []piece
	for _, p := range parts {
		pieces = append(pieces, *p...)
	}
	slices.SortFunc(pieces, func(a, b piece) int { return cmp.Compare(a.block, b.block) })
	out := []schema.Turn{}
	for _, p := range pieces {
		out = append(out, p.turns...)
	}
	slices.SortStableFunc(out, func(a, b schema.Turn) int {
		if c := strings.Compare(a.TS, b.TS); c != 0 {
			return c
		}
		if c := strings.Compare(a.UUID, b.UUID); c != 0 {
			return c
		}
		return tierRank(a.Tier) - tierRank(b.Tier)
	})
	return out, nil
}

// tierRank is the order internal/strip emits one record's turns in, which is
// the order the archive's own sort recorded and the only way to put a record's
// prose back in front of the call it made.
func tierRank(t schema.Tier) int {
	switch t {
	case schema.TierInvocation:
		return 1
	case schema.TierResult:
		return 2
	default:
		return 0
	}
}

// newestSession is the session whose main thread spoke last, other than the
// callers' own: recapping the session that asked would answer "where are we"
// with itself. A session with no conversation turn is passed over.
func newestSession(src scan.Source, selves ...string) (string, error) {
	type latest map[string]*time.Time
	parts, err := scan.Over(src, nil, func() latest { return latest{} }, func(l latest, _ int, turns []schema.Turn) {
		for i := range turns {
			t := &turns[i]
			if t.Session == "" || slices.Contains(selves, t.Session) || !isDialogue(*t) {
				continue
			}
			// A turn stamped with the zero time was never dated.
			at, ok := instant(t.TS)
			if !ok || !at.After(time.Time{}) {
				continue
			}
			// Assigning to a key a map already holds swaps in the new string, which
			// here is a view of a buffer about to be reused.
			if last := l[t.Session]; last == nil {
				l[strings.Clone(t.Session)] = &at
			} else if at.After(*last) {
				*last = at
			}
		}
	})
	if err != nil {
		return "", err
	}
	best, bestAt := "", time.Time{}
	for _, l := range parts {
		for id, at := range l {
			if at.After(bestAt) || (at.Equal(bestAt) && id > best) {
				best, bestAt = id, *at
			}
		}
	}
	return best, nil
}
