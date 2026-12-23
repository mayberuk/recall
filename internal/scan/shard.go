package scan

import (
	"bytes"
	"slices"
	"strings"
	"sync/atomic"

	"github.com/mayberuk/recall/internal/hit"
	"github.com/mayberuk/recall/internal/schema"
)

// search is one query over one corpus, and what its passes share.
type search struct {
	src  Source
	q    Query
	want map[schema.Tier]bool
	m    matcher

	// keep is the query's Keep during the first pass, and its Again after it.
	keep func(*schema.Turn) bool

	// bucket makes an empty bucket. Each worker asks for two, one after the
	// other.
	bucket func() bucket

	bufs []*buffers

	// searched is how much text of each block the first pass read, which is what
	// the suggestion budget is measured in.
	searched []int64
}

func newSearch(src Source, q Query, newBucket func() bucket) *search {
	want := map[schema.Tier]bool{}
	for _, t := range normalize(q.Tiers) {
		want[t] = true
	}
	return &search{
		src: src, q: q, keep: q.Keep, want: want, m: compile(q), bucket: newBucket,
		searched: make([]int64, src.Len()),
	}
}

// inScope is whether a turn is searched at all. The predicate may count what it
// rejects, so it is asked once per turn and never of a turn whose tier already
// ruled it out.
func (s *search) inScope(t *schema.Turn) bool {
	return s.want[t.Tier] && (s.keep == nil || s.keep(t))
}

// run is the whole search: the pass that finds hits, and on a miss or a relaxed
// result the survey and the re-run it may lead to.
func (s *search) run() (Result, merged, error) {
	m := &s.m
	res := Result{Tiers: normalize(s.q.Tiers), WordsCounted: s.q.CountWords, Passes: 1}
	res.Match = Match{Total: len(m.terms), Dropped: m.dropped}
	for i := range m.terms {
		res.Match.Terms = append(res.Match.Terms, m.terms[i].text)
	}
	for i := range m.exclude {
		res.Match.Excluded = append(res.Match.Excluded, m.exclude[i].text)
	}

	found, err := s.pass(m, &res)
	if err != nil {
		return res, found, err
	}
	if s.q.Again != nil {
		s.keep = s.q.Again
	}
	res.Match.Required, res.Match.Carried = found.settle(m)
	// Table hits are read here; substitute below may still append its own.
	res.Match.Expanded = synonymExpansions(m, res.Match.Carried)

	// A full hit returns here, keeping the hit path at its one-pass cost. A
	// miss or a relaxed result goes on to the survey; --exact skips the pass
	// since it forecloses the substitution the pass exists for.
	miss := !found.any()
	partial := !miss && !s.q.Exact && slices.Contains(found.carried, false)
	if len(m.terms) == 0 || s.q.NearbyMax < 0 || !(miss || partial) {
		return res, found, nil
	}

	reports, w, err := s.survey(nearbyMax(s.q.NearbyMax))
	if err != nil {
		return res, found, err
	}
	res.spend(w)
	res.Passes++
	if miss {
		res.Terms = reports
	}
	if !s.q.Exact {
		found, err = s.substitute(&res, found, reports)
	}
	return res, found, err
}

func (r *Result) spend(w work) {
	r.BytesScanned += w.bytes
	r.LinesScanned += w.lines
	r.WordsScanned += w.words
}

// substitute re-runs the search with the corpus words closest to the terms
// nothing carried, keeping the re-run only if it reaches one of them.
func (s *search) substitute(res *Result, found merged, reports []TermReport) (merged, error) {
	exps := substitutions(reports)
	if len(exps) == 0 {
		return found, nil
	}
	wide := s.m.widen(exps)

	// again is a throwaway; only its scan cost is carried back to res.
	var again Result
	widened, err := s.pass(&wide, &again)
	if err != nil {
		return found, err
	}
	res.BytesScanned += again.BytesScanned
	res.LinesScanned += again.LinesScanned
	res.WordsScanned += again.WordsScanned
	res.Passes++

	// Kept only if it carries a term the first walk carried none of, else it
	// answered a different question for nothing.
	required, carried := widened.settle(&wide)
	if len(carried) <= len(res.Match.Carried) {
		return found, nil
	}
	res.Match.Required, res.Match.Carried = required, carried
	res.Match.Expanded = append(res.Match.Expanded, exps...)
	return widened, nil
}

// shard is one worker's share of the corpus and everything it found there.
//
// Nothing here is shared between goroutines: each worker forks the matcher,
// because the matcher carries scratch it rewrites for every turn.
type shard struct {
	m matcher

	// need is the term count this shard has settled on, and hits are its turns
	// carrying exactly that many. below are its turns carrying one fewer. The
	// merge needs both, because a shard that found nothing better than two terms
	// contributes its hits to the global below when another shard found three.
	need         int
	hits         bucket
	below        bucket
	carried      []bool
	belowCarried []bool

	turns    int
	scanned  int
	sessions map[string]*sessionState

	regions []region

	work
}

// work is how much text a walk read, in the units the coverage line reports.
// Every field merges by addition, which is what lets a corpus cut into ranges
// report the same figures as a single pass.
type work struct {
	bytes, lines, words int64
}

// addFolded records one turn from the buffer fold has just written. That buffer
// is the same length as the text with every byte position preserved, so it
// gives the same counts as the original and is the copy already in cache.
//
// walk asks for the two counters that read the text again. Bytes are a single
// add and cost nothing measurable; a second pass over the buffer does cost,
// even a vectorized one against a buffer this hot — counting lines on every
// search measured +3.2% to +16.1% across the benchmark's query shapes, against
// a pre-registered ceiling of 3%. So lines went behind the same opt-in as
// words rather than being charged to searches that never asked for either.
func (w *work) addFolded(text string, folded []byte, walk bool) {
	w.bytes += int64(len(text))
	if !walk {
		return
	}
	w.lines += int64(bytes.Count(folded, []byte{'\n'}))
	w.words += countWords(folded)
}

// addText records one turn on the path where nothing folds it, so a query with
// no terms reports the same figures as one with them.
func (w *work) addText(text string, walk bool) {
	w.bytes += int64(len(text))
	if !walk {
		return
	}
	w.lines += int64(strings.Count(text, "\n"))
	w.words += countWords(text)
}

func (w *work) absorb(other work) {
	w.bytes += other.bytes
	w.lines += other.lines
	w.words += other.words
}

// countWords counts word starts: a non-whitespace byte whose predecessor is
// whitespace or the start of the text.
func countWords[T string | []byte](s T) int64 {
	var n int64
	// The start of the text is a boundary, so its first non-space byte opens a
	// word.
	boundary := true
	for i := 0; i < len(s); i++ {
		space := spaceByte(s[i])
		if boundary && !space {
			n++
		}
		boundary = space
	}
	return n
}

func spaceByte(c byte) bool {
	return c == ' ' || c == '\t' || c == '\n' || c == '\r'
}

// sessionsPerShard sizes a worker's session map: a session's turns sit close
// together, so a worker meets far fewer than the corpus holds, and the map grows
// if a corpus proves otherwise.
const sessionsPerShard = 16

// pass is one walk of the whole corpus for m's terms.
func (s *search) pass(m *matcher, res *Result) (merged, error) {
	need := 1
	if m.strict {
		need = len(m.terms)
	}
	// best is the highest count any worker has settled on. Sharing it is only a
	// saving: a worker behind it holds turns the merge would throw away.
	var best atomic.Int64
	best.Store(int64(need))
	shards, err := overBlocks(s.src, &s.bufs, nil, func() *shard {
		return &shard{
			m: m.fork(), need: need, hits: s.bucket(), below: s.bucket(),
			carried: make([]bool, len(m.terms)), belowCarried: make([]bool, len(m.terms)),
			sessions: make(map[string]*sessionState, sessionsPerShard),
		}
	}, func(sh *shard, i int, b *buffers) {
		was := sh.bytes
		s.scan(sh, i, b, &best)
		s.searched[i] = sh.bytes - was
	})
	if err != nil {
		return merged{}, err
	}
	return mergeShards(shards, res, len(m.terms)), nil
}

// scan searches one block.
//
// need is the term count a turn must carry to be kept, and it only ever rises:
// the first turn carrying more terms than anything before it makes every hit
// collected so far obsolete in one comparison, which is what turns "best partial
// match" into a single pass rather than one pass per relaxation level.
//
// A long turn carries more query terms by carrying more words, so keeping only
// the very best count hands a degraded query to whatever injected 20 KB summary
// happened to contain everything. One level of slack lets the short, dense turns
// compete, and ranking then decides between them. It applies only when the query
// could not be met in full: a satisfiable query keeps the strict all-terms
// result it has always had.
func (s *search) scan(sh *shard, block int, b *buffers, best *atomic.Int64) {
	m := &sh.m
	var last *sessionState
	lastID := ""
	for i := range b.batch.Turns {
		turn := &b.batch.Turns[i]
		sh.turns++

		if turn.Session != lastID || last == nil {
			lastID = turn.Session
			if last = sh.sessions[lastID]; last == nil {
				last = &sessionState{}
				sh.sessions[strings.Clone(lastID)] = last
			}
		}
		if turn.Tier == schema.TierConversation {
			last.conversation++
		}
		if !s.inScope(turn) {
			continue
		}
		last.scanned = true
		sh.scanned++

		if len(m.terms) == 0 {
			sh.addText(turn.Text, s.q.CountWords)
			if s.q.ListAll {
				sh.hits.Add(block, turn, b.batch.At[i], hit.Match{})
			}
			continue
		}
		b.folded = fold(b.folded, turn.Text)
		// A turn the exclusion below rejects was still read, so it is counted
		// before that test rather than after it.
		sh.addFolded(turn.Text, b.folded, s.q.CountWords)
		if m.excluded(b.folded) {
			continue
		}
		if n := int(best.Load()); n > sh.need {
			sh.raise(n)
		}
		found := m.mark(b.folded, sh.need-1)
		if found < sh.need-1 || found == 0 {
			continue
		}
		into, carried := sh.hits, sh.carried
		switch {
		case found == sh.need-1:
			// Held in case the query turns out not to be satisfiable at all.
			// Once one turn has carried every term it never will be used, and
			// holding it costs a hit per occurrence for the rest of the walk.
			if sh.need == len(m.terms) {
				continue
			}
			into, carried = sh.below, sh.belowCarried
		case found > sh.need:
			sh.raise(found)
			for now := best.Load(); int64(found) > now && !best.CompareAndSwap(now, int64(found)); {
				now = best.Load()
			}
			into, carried = sh.hits, sh.carried
		}
		or(carried, m.carried)
		walk := m.spansOf(b.folded, rawBytes(turn.Text))
		if s.q.PerTurn {
			if match := walk.summary(); match.Count > 0 {
				match.Terms = found
				if turn.Tier == schema.TierInvocation {
					sh.regions = searchRegions(turn.Text, sh.regions)
					match.SearchOnly = onlyInside(m.spansOf(b.folded, rawBytes(turn.Text)), sh.regions)
				}
				into.Add(block, turn, b.batch.At[i], match)
			}
			continue
		}
		for at, ok := walk.next(); ok; at, ok = walk.next() {
			into.Add(block, turn, b.batch.At[i], hit.Match{Offset: at.offset, Length: at.length, Kind: at.kind, Terms: found})
		}
	}
}

// raise lifts the count a turn must reach. What was kept at one below it becomes
// the slack; anything lower is obsolete, and so is all slack once the query has
// been met in full.
func (sh *shard) raise(to int) {
	if to == sh.need+1 && to < len(sh.carried) {
		sh.hits, sh.below = sh.below, sh.hits
		sh.carried, sh.belowCarried = sh.belowCarried, sh.carried
	} else {
		sh.below.Drop()
		clear(sh.belowCarried)
	}
	sh.hits.Drop()
	clear(sh.carried)
	sh.need = to
}

// mergeShards folds the shards back into one answer.
//
// The rule rests on the walk being order-independent in what it ends up with:
// need only rises, and every rise clears the hits below it, so a completed walk
// holds exactly the turns carrying the most terms anything in its share carried,
// plus the turns one level below when the query was not satisfiable. Two shards
// that saw the same turns in a different order would finish in the same state,
// which is what makes sharing the corpus out safe.
//
// So the global answer is the best of the local bests. A shard that reached the
// global best contributes its hits to the hits and its below to the below; a
// shard that reached exactly one less contributes its hits to the below, because
// that is the same level; anything further down contributed nothing a single pass
// would have kept either.
func mergeShards(shards []*shard, res *Result, terms int) merged {
	out := merged{carried: make([]bool, terms), belowCarried: make([]bool, terms)}
	for _, sh := range shards {
		if sh.hits.Len() > 0 && sh.need > out.need {
			out.need = sh.need
		}
	}

	sessions := make(map[string]*sessionState, 128)
	for _, sh := range shards {
		res.Turns += sh.turns
		res.TurnsScanned += sh.scanned
		res.spend(sh.work)
		for id, state := range sh.sessions {
			merged := sessions[id]
			if merged == nil {
				merged = &sessionState{}
				sessions[id] = merged
			}
			merged.conversation += state.conversation
			merged.scanned = merged.scanned || state.scanned
		}
		switch {
		case out.need == 0:
		case sh.need == out.need:
			out.hits = append(out.hits, sh.hits)
			or(out.carried, sh.carried)
			if out.need < terms {
				out.below = append(out.below, sh.below)
				or(out.belowCarried, sh.belowCarried)
			}
		case sh.need == out.need-1 && out.need < terms:
			out.below = append(out.below, sh.hits)
			or(out.belowCarried, sh.carried)
		}
	}

	res.Sessions = len(sessions)
	res.TurnsBySession = make(map[string]int, len(sessions))
	for id, state := range sessions {
		res.TurnsBySession[id] = state.conversation
		if state.scanned {
			res.SessionsScanned++
		}
	}
	return out
}

// merged is what the shards add up to: the hits at the best term count anything
// reached, the hits one level below it, and which query terms each set carries.
type merged struct {
	hits, below           []bucket
	carried, belowCarried []bool
	need                  int
}

func (f *merged) any() bool { return f.need > 0 }

func size(list []bucket) int {
	n := 0
	for _, b := range list {
		n += b.Len()
	}
	return n
}

// settle keeps below-level hits only when the full query was unsatisfiable, and
// returns how many terms a kept turn carries and which.
func (f *merged) settle(m *matcher) (required int, carried []string) {
	if !f.any() {
		return 0, nil
	}
	required = f.need
	if f.need < len(m.terms) && size(f.below) > 0 {
		required = f.need - 1
		or(f.carried, f.belowCarried)
	} else {
		f.below = nil
	}
	for j := range f.carried {
		if f.carried[j] {
			carried = append(carried, m.terms[j].text)
		}
	}
	return required, carried
}

// groups is the kept hits in the order they are answered: the best, then the
// slack.
func (f *merged) groups() [][]bucket { return [][]bucket{f.hits, f.below} }

func or(dst, src []bool) {
	for i := range dst {
		if i < len(src) && src[i] {
			dst[i] = true
		}
	}
}
