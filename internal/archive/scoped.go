package archive

import (
	"runtime"

	"github.com/mayberuk/recall/internal/fperr"
	"github.com/mayberuk/recall/internal/schema"
)

// tierRead is one tier file as a scoped read found it. The mapped base and the
// tail are kept so the rest of the tier can be decoded later from the same
// bytes, not from whatever an update has renamed into place since.
type tierRead struct {
	tier   schema.Tier
	data   []byte
	tail   []entry
	tailOK bool
	whole  bool
	turns  []schema.Turn
}

// TurnsWhere is Turns narrowed to the turns that can carry a repo keep accepts:
// every tail turn, and the turns of each base block whose repo summary names
// such a repo. The result is a superset of the accepted turns in the archive's
// order, so filtering it gives exactly what filtering Turns would. all returns
// what Turns would have returned from the same files. A tier whose summary is
// missing or does not match its mapped file is read whole.
//
// The blocks skipped are never decoded, so damage inside them goes unreported
// until all is called or `recall doctor` verifies the archive.
func (s *Store) TurnsWhere(keep func(repo string) bool, want ...schema.Tier) (turns []schema.Turn, all func() ([]schema.Turn, error), err error) {
	if s.served && s.metaChanged() {
		s.loadMeta()
	}
	s.served = true
	files, _ := s.filesFor(want)
	reads := make([]*tierRead, 0, len(files))
	partial := false
	for _, file := range files {
		r, ok := s.readScoped(file, keep)
		if !ok {
			return nil, nil, s.unclean(file)
		}
		reads = append(reads, r)
		turns = append(turns, r.turns...)
		partial = partial || !r.whole
	}
	if !partial {
		return turns, func() ([]schema.Turn, error) { return turns, nil }, nil
	}
	var whole []schema.Turn
	var wholeErr error
	done := false
	return turns, func() ([]schema.Turn, error) {
		if !done {
			whole, wholeErr = s.wholeOf(reads)
			done = true
		}
		return whole, wholeErr
	}, nil
}

func (s *Store) unclean(file schema.Tier) error {
	return fperr.New(fperr.BadArchive,
		"archive at %s did not read cleanly; run `recall doctor`", s.TierPath(file))
}

// readScoped reads one tier file for TurnsWhere.
func (s *Store) readScoped(file schema.Tier, keep func(string) bool) (*tierRead, bool) {
	if keep == nil {
		turns, ok := s.tierTurns(file, nil)
		return &tierRead{tier: file, whole: true, turns: turns}, ok
	}
	r := &tierRead{tier: file}
	r.tail, r.tailOK = s.hintedTail(file)
	data, id, mapped := mapIdentified(s.TierPath(file))
	if !mapped {
		// Missing, empty or unmappable: the whole read decides which, and reads
		// the tail again, which is the order tierTurns reads in.
		turns, ok := s.tierTurns(file, nil)
		return &tierRead{tier: file, whole: true, turns: turns}, ok
	}
	r.data = data
	if turns, ok := s.decodePicked(file, data, id, keep, r.tail); ok {
		r.turns = turns
		return r, r.tailOK
	}
	r.whole = true
	turns, ok := s.mergedTier(data, r.tail, r.tailOK)
	r.turns = turns
	return r, ok
}

// decodePicked decodes the blocks of a mapped base file that its summary says
// can hold an accepted repo, and merges the tail in. ok is false whenever the
// whole file should be read instead: no trustworthy summary, or a block that
// does not decode to what the table declares.
func (s *Store) decodePicked(file schema.Tier, data []byte, id fileID, keep func(string) bool, tail []entry) ([]schema.Turn, bool) {
	sm, ok := readSummary(s.reposPath(file))
	if !ok || !sm.describes(data, id) {
		return nil, false
	}
	pick, ok := sm.picks(keep)
	if !ok {
		return nil, false
	}
	_, marks, _ := openFrames(data)
	sub := make([]block, 0, len(marks))
	total := 0
	for i, m := range marks {
		if pick[i] {
			sub = append(sub, m)
			total += m.turns
		}
	}

	var seqs []int32
	if len(tail) > 0 {
		seqs = make([]int32, total)
	}
	turns, ok := decodeBlocks(data, sub, make([]schema.Turn, 0, total), seqs)
	if !ok {
		if len(sub) >= 2 && runtime.GOMAXPROCS(0) >= 2 {
			return nil, false
		}
		turns = make([]schema.Turn, total)
		at := 0
		for _, m := range sub {
			var bs []int32
			if seqs != nil {
				bs = seqs[at : at+m.turns]
			}
			if !decodeBlock(data, m, turns[at:at+m.turns], bs) {
				return nil, false
			}
			at += m.turns
		}
	}
	turns = s.stampOrigin(turns, 0)
	if len(tail) > 0 {
		turns = mergeTail(turns, seqs, tail)
	}
	return turns, true
}

// wholeOf is every turn of the tiers a scoped read covered, decoded from the
// bytes that read held, in the order Turns returns them.
func (s *Store) wholeOf(reads []*tierRead) ([]schema.Turn, error) {
	var out []schema.Turn
	for _, r := range reads {
		if r.whole {
			out = append(out, r.turns...)
			continue
		}
		turns, ok := s.mergedTier(r.data, r.tail, r.tailOK)
		if !ok {
			return nil, s.unclean(r.tier)
		}
		out = append(out, turns...)
	}
	return out, nil
}
