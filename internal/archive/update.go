package archive

import (
	"errors"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/mayberuk/recall/internal/atomicfile"
	"github.com/mayberuk/recall/internal/fperr"
	"github.com/mayberuk/recall/internal/jsonl"
	"github.com/mayberuk/recall/internal/schema"
)

type action int

const (
	actSkip action = iota
	actResume
	actWhole
)

type source struct {
	rel   string
	path  string
	size  int64
	mtime int64
}

type job struct {
	src  source
	from int64
}

// marksets is everything the store remembers per source file: where to resume,
// the mtime that resume decision is checked against, and the file's own oldest
// record, which the per-file skew is measured from.
type marksets struct {
	mark   map[string]int64
	mtime  map[string]int64
	oldest map[string]int64
}

func newMarksets() marksets {
	return marksets{mark: map[string]int64{}, mtime: map[string]int64{}, oldest: map[string]int64{}}
}

// plan is the freshness rule. Unchanged skips; grown resumes from the mark; new,
// shrank, or touched without growing is re-read whole. Every unknown lands on
// actWhole, which costs a pass and cannot lose a turn.
func plan(src source, marks, mtimes map[string]int64) action {
	mark, known := marks[src.rel]
	if !known {
		return actWhole
	}
	switch {
	case src.size < mark:
		return actWhole
	case src.size > mark:
		return actResume
	}
	prev, ok := mtimes[src.rel]
	if !ok || prev != src.mtime {
		return actWhole
	}
	return actSkip
}

// list finds every transcript under the root, in a fixed order.
//
// The root's immediate children are walked concurrently, because this is most of
// what a run with nothing to do costs: over the author's store the walk was
// 9.2 ms of a 13.4 ms no-op refresh, against 1.4 ms for statting the 1,199 files
// it finds. The store is one directory per checkout and a sequential walk waits
// on each of the 141 of them in turn.
//
// Sorting at the end is what makes the order a function of the corpus rather than
// of which goroutine finished first — and the archive's bytes depend on that
// order.
func (s *Store) list() ([]source, error) {
	tops, err := os.ReadDir(s.root)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fperr.New(fperr.CorpusUnreadable, "cannot read %s: %v", s.root, err)
	}

	found := make([][]source, len(tops))
	errs := make([]error, len(tops))
	eachIndex(len(tops), s.parallelism(), func(i int) {
		found[i], errs[i] = s.walkTop(tops[i])
	})

	var out []source
	for i := range found {
		if errs[i] != nil {
			return nil, fperr.New(fperr.CorpusUnreadable, "cannot walk %s: %v",
				filepath.Join(s.root, tops[i].Name()), errs[i])
		}
		out = append(out, found[i]...)
	}
	slices.SortFunc(out, func(a, b source) int { return strings.Compare(a.rel, b.rel) })
	return out, nil
}

// walkTop collects the transcripts under one immediate child of the root.
// Which paths those are is the provider's to say, since only it knows what
// else its own directory holds. Depth is not assumed: claude-code puts one
// directory per checkout directly under the root and codex nests a day at a
// time, and a deeper layout still walks whole, just with less of the
// concurrency.
func (s *Store) walkTop(top fs.DirEntry) ([]source, error) {
	path := filepath.Join(s.root, top.Name())
	if !top.IsDir() {
		src, err := s.sourceAt(path)
		if err != nil {
			return nil, err
		}
		if !s.provider.IsTranscript(src.rel) {
			return nil, nil
		}
		return []source{src}, nil
	}

	var out []source
	err := filepath.WalkDir(path, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			// A directory that vanished mid-walk is a session store being cleaned
			// up underneath us, not a corrupt one.
			if os.IsNotExist(err) {
				return nil
			}
			return err
		}
		if d.IsDir() {
			return nil
		}
		src, serr := s.sourceAt(p)
		if serr != nil {
			return serr
		}
		if !s.provider.IsTranscript(src.rel) {
			return nil
		}
		out = append(out, src)
		return nil
	})
	return out, err
}

func (s *Store) sourceAt(path string) (source, error) {
	rel, err := filepath.Rel(s.root, path)
	if err != nil {
		return source{}, err
	}
	return source{rel: filepath.ToSlash(rel), path: path}, nil
}

// Update brings the archive level with the corpus and reports what it did.
//
// New turns go to the tail files, and only a tail past tailCeiling is folded
// into the base. Rewriting the base on every update was the cost of every
// search: the calling agent's own transcript has always grown, so every call
// decoded and re-encoded the whole archive.
func (s *Store) Update() (Result, error) {
	unlock, err := lockDir(s.dir)
	if err != nil {
		return Result{}, fperr.New(fperr.AtomicWriteFailed, "cannot lock %s: %v", s.dir, err)
	}
	defer unlock()
	res, err := s.update()
	if err == nil {
		s.summarize()
	}
	return res, err
}

func (s *Store) update() (Result, error) {
	var res Result

	prev, metaOK := s.loadMeta()
	marks, cursorOK := s.loadCursor()
	was := marksets{mark: marks, mtime: prev.MTimes, oldest: prev.Oldest}
	if s.force || !cursorOK || !metaOK || !s.archiveIntact(prev) {
		was = marksets{}
		res.Rebuilt = true
	}

	sources, err := s.list()
	if err != nil {
		return res, err
	}
	res.FilesSeen = len(sources)
	if s.onListed != nil {
		paths := make([]string, len(sources))
		for i, src := range sources {
			paths[i] = src.path
		}
		s.onListed(paths)
	}

	live, cov := s.stat(sources, &res)
	jobs, now := split(live, was)
	res.FilesSkipped = len(now.mark)

	rewrite := res.Rebuilt || len(jobs) > 0 || s.strayTail(prev)
	var st held
	if rewrite {
		var ok bool
		if st, ok, err = s.loadHeld(prev, res.Rebuilt); err != nil {
			return res, err
		}
		if !ok {
			// An index read from disk carries no content range, and a rebuild
			// takes the range from the index.
			if !st.scanned {
				if st, _, err = s.loadHeld(prev, true); err != nil {
					return res, err
				}
			}
			// A partial load means the marks describe turns the archive may not
			// hold, so every mark is re-derived from zero.
			res.Rebuilt = true
			was = marksets{}
			jobs, now = split(live, was)
			res.FilesSkipped = len(now.mark)
		}
	}

	var entries []entry
	seen := map[string]bool{}
	touched := map[schema.Tier]bool{}
	for i, rr := range s.readAll(jobs) {
		j := jobs[i]
		res.Tally.Merge(rr.tally)
		res.RecordsRead += rr.records
		if rr.err != nil {
			var fe *fperr.Error
			if errors.As(rr.err, &fe) && fe.Code == fperr.SourceVanished {
				res.Vanished = append(res.Vanished, j.src.rel)
				continue
			}
			res.Unreadable = append(res.Unreadable, j.src.rel)
		}
		if j.from == 0 {
			res.FilesWhole++
		} else {
			res.FilesAppended++
		}
		var added, collapsed int
		entries, added, collapsed = merge(entries, rr.entries, seen, st.holds, touched)
		res.TurnsAdded += added
		res.Collapsed += collapsed
		now.mark[j.src.rel] = rr.mark
		now.mtime[j.src.rel] = j.src.mtime
		// A resumed read only saw the bytes past the mark, so it cannot know the
		// file's oldest record; the earlier answer still can.
		oldest := rr.oldest
		if j.from > 0 {
			if o, ok := was.oldest[j.src.rel]; ok && (oldest == 0 || o < oldest) {
				oldest = o
			}
		}
		if oldest != 0 {
			now.oldest[j.src.rel] = oldest
		}
	}
	cov.MaxFileSkew, cov.MaxSkewFile = skew(now)

	// Repo resolution runs here, after the parallel reads, so the injected
	// resolver is only ever called from one goroutine: it shells out to git. A
	// turn that arrived with an identity keeps it — a decoder that read one
	// out of the transcript knows more than a walk from the cwd can.
	repos := map[string]string{}
	for i := range entries {
		if entries[i].Repo == "" {
			entries[i].Repo = s.repo(entries[i].CWD, repos)
		}
	}

	return s.commit(res, cov, prev, &st, entries, now, rewrite, touched)
}

// held is what the archive already holds, as far as an update needs to know it
// to fold new turns in: the base files by digest, and the tails whole.
type held struct {
	keys     keyIndex
	tails    map[schema.Tier][]entry
	tailKeys map[digest]bool

	// dirty marks a tail that must be rewritten whether or not this run adds to
	// it: one the metadata does not describe, or one holding turns the base
	// already has, both of which a crash between a fold's steps leaves behind.
	dirty map[schema.Tier]bool

	// scanned is set when the key index was rebuilt from the base rather than
	// read, so it is written out with whatever this run commits.
	scanned bool

	// read is each tail file as loadHeld found it, so it is removed only if it
	// is still that file.
	read map[schema.Tier]os.FileInfo
}

// holds reports whether e's record is already archived in e's tier file.
func (h *held) holds(e entry) bool {
	d := recordDigest(e)
	return h.tailKeys[d] || h.keys.holdsRecord(d)
}

// loadHeld reads the tails and the key index. Every tail file that frames is
// read, whatever the metadata says: a tail only ever holds real turns, and the
// ones the base already has are dropped here by digest. A rebuild rescans the
// base rather than trust an index the metadata did not vouch for.
func (s *Store) loadHeld(m meta, rebuild bool) (held, bool, error) {
	h := held{tails: map[schema.Tier][]entry{}, tailKeys: map[digest]bool{}, dirty: map[schema.Tier]bool{}, read: map[schema.Tier]os.FileInfo{}}
	clean := true
	if k, ok := s.loadKeys(m); ok && !rebuild {
		h.keys = k
	} else {
		k, ok := s.scanBase()
		h.keys, h.scanned = k, true
		clean = ok
	}
	for _, tier := range tierFiles {
		fi, err := os.Stat(s.TailPath(tier))
		if err != nil {
			if m.Tails[string(tier)].Bytes != 0 {
				h.dirty[tier] = true
			}
			continue
		}
		if fi.Size() != m.Tails[string(tier)].Bytes {
			h.dirty[tier] = true
		}
		// A tail that will not read is not an empty tail: treating it as one
		// would fold without its turns and then delete it.
		tail, ok, err := s.readTail(tier)
		if err != nil {
			return h, false, fperr.New(fperr.BadArchive, "cannot read the %s tail: %v", tier, err)
		}
		h.read[tier] = fi
		clean = clean && ok
		kept := tail[:0]
		var frame []byte
		for _, e := range tail {
			if e.UUID != "" {
				if h.keys.holdsRecord(recordDigest(e)) {
					continue
				}
			} else {
				frame = appendEntry(frame[:0], e)
				if h.keys.holdsFrame(digestBytes(frame)) {
					continue
				}
			}
			kept = append(kept, e)
		}
		if len(kept) != len(tail) {
			h.dirty[tier] = true
		}
		h.tails[tier] = kept
		for _, e := range kept {
			if e.UUID != "" {
				h.tailKeys[recordDigest(e)] = true
			}
		}
	}
	return h, clean, nil
}

// strayTail reports a tail file the metadata does not name: one a fold was
// interrupted before removing, or one written before its metadata was. Only an
// update can reconcile it against the base, so an unchanged corpus still runs one.
func (s *Store) strayTail(m meta) bool {
	for _, tier := range tierFiles {
		if m.Tails[string(tier)].Bytes != 0 {
			continue
		}
		if _, err := os.Lstat(s.TailPath(tier)); err == nil {
			return true
		}
	}
	return false
}

// removeTail deletes tier's tail only if it is still the file loadHeld read.
// Where no lock serialises updates, another one may have written a tail since,
// and deleting it would drop turns that update's cursor already claims.
func (s *Store) removeTail(tier schema.Tier, h *held) error {
	path := s.TailPath(tier)
	now, err := os.Stat(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	if was, ok := h.read[tier]; !ok || !os.SameFile(was, now) || was.Size() != now.Size() {
		return nil
	}
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

// dropHeldFrames removes the uuid-less turns the base already holds. Such a
// turn has no dedup key, so a whole-file re-read archives it again, and in one
// sorted file encodeTier would drop the copy as identical to its neighbour.
func dropHeldFrames(tail []entry, k *keyIndex) []entry {
	if len(k.frames) == 0 {
		return tail
	}
	kept := tail[:0]
	var frame []byte
	for _, e := range tail {
		if e.UUID == "" {
			frame = appendEntry(frame[:0], e)
			if k.holdsFrame(digestBytes(frame)) {
				continue
			}
		}
		kept = append(kept, e)
	}
	return kept
}

// archiveIntact is the corruption check the unchanged-corpus path can afford: a
// truncated tier file has a size the metadata does not agree with. Recomputing
// the checksums belongs to Verify, which `recall doctor` runs.
func (s *Store) archiveIntact(m meta) bool {
	if !s.sidecarAgrees() {
		return false
	}
	for _, tier := range tierFiles {
		want := m.Tiers[string(tier)].Bytes
		fi, err := os.Stat(s.TierPath(tier))
		if err != nil {
			if !os.IsNotExist(err) || want != 0 {
				return false
			}
			continue
		}
		if fi.Size() != want {
			return false
		}
	}
	// A tail the metadata does not name is a fold's leftover, which loadHeld
	// clears; one it names but cannot find holds turns the cursor has already
	// passed, which only a re-read from zero recovers.
	for _, tier := range tierFiles {
		want := m.Tails[string(tier)].Bytes
		if want == 0 {
			continue
		}
		fi, err := os.Stat(s.TailPath(tier))
		if err != nil || fi.Size() != want {
			return false
		}
	}
	return true
}

// sidecarAgrees checks the two files the tier checksums cannot cover. It hashes
// 350 KB, not the 260 MB of turns, so the unchanged-corpus path can afford it;
// a mismatch rebuilds rather than trusting a store that cannot show its own
// integrity.
func (s *Store) sidecarAgrees() bool {
	want, ok := s.checksums()
	if !ok {
		return false
	}
	for _, name := range sidecarNames {
		got, present := s.digestOf(name)
		if !present || got != want[name] {
			return false
		}
	}
	return true
}

// stat sizes and dates every source. It is the whole cost of a run that finds
// nothing to do: one stat per transcript, 1,195 of them over the author's store,
// and each one waits on the filesystem rather than on a core. Issuing them
// concurrently took that pass from 17 ms to about 3 ms.
//
// The results are folded back in source order, which is what keeps Vanished,
// Unreadable and the file the coverage line names a function of the corpus rather
// than of how the scheduler happened to interleave.
func (s *Store) stat(sources []source, res *Result) ([]source, Coverage) {
	infos := make([]os.FileInfo, len(sources))
	errs := make([]error, len(sources))
	eachIndex(len(sources), s.parallelism(), func(i int) {
		infos[i], errs[i] = os.Stat(sources[i].path)
	})

	var cov Coverage
	live := make([]source, 0, len(sources))
	for i, src := range sources {
		if errs[i] != nil {
			if os.IsNotExist(errs[i]) {
				res.Vanished = append(res.Vanished, src.rel)
				continue
			}
			res.Unreadable = append(res.Unreadable, src.rel)
			continue
		}
		fi := infos[i]
		src.size = fi.Size()
		src.mtime = fi.ModTime().UnixNano()
		if cov.LiveFrom.IsZero() || fi.ModTime().Before(cov.LiveFrom) {
			cov.LiveFrom = fi.ModTime()
		}
		cov.LiveFiles++
		live = append(live, src)
	}
	return live, cov
}

func split(live []source, prev marksets) ([]job, marksets) {
	var jobs []job
	now := newMarksets()
	for _, src := range live {
		switch plan(src, prev.mark, prev.mtime) {
		case actSkip:
			now.mark[src.rel] = src.size
			now.mtime[src.rel] = src.mtime
			if o, ok := prev.oldest[src.rel]; ok {
				now.oldest[src.rel] = o
			}
		case actResume:
			jobs = append(jobs, job{src: src, from: prev.mark[src.rel]})
		case actWhole:
			jobs = append(jobs, job{src: src, from: 0})
		}
	}
	return jobs, now
}

// skew is the largest gap between a live file's mtime and its own oldest
// record, with the file that carries it. Keys are visited in order so a tie
// resolves the same way on every run; the result is written to the metadata.
func skew(now marksets) (time.Duration, string) {
	var widest time.Duration
	var file string
	for _, rel := range slices.Sorted(maps.Keys(now.mtime)) {
		oldest, ok := now.oldest[rel]
		if !ok {
			continue
		}
		if gap := time.Duration(now.mtime[rel] - oldest); gap > widest {
			widest, file = gap, rel
		}
	}
	return widest, file
}

type readResult struct {
	entries []entry
	mark    int64
	oldest  int64
	records int
	tally   jsonl.Tally
	err     error
}

// readAll strips the files in parallel and returns their results in job order.
// The corpus is 1.29 GB and stripping it is CPU-bound, so this is the lever that
// keeps the cold pass inside its gate; the merge below is sequential, which is
// what keeps the archive bytes a function of the corpus and not of scheduling.
func (s *Store) readAll(jobs []job) []readResult {
	out := make([]readResult, len(jobs))
	eachIndex(len(jobs), s.parallelism(), func(i int) {
		out[i] = s.read(jobs[i].src, jobs[i].from)
	})
	return out
}

// parallelism is how many goroutines a whole-corpus pass gets.
//
// It used to be capped at eight. Nothing recorded why, and the measurement says
// the cap was costing 17%: a cold build of the author's 1.3 GB store took 1.169 s
// on eight workers and 0.972 s on sixteen, which is GOMAXPROCS on that machine.
// Past GOMAXPROCS it stops mattering — 24 and 32 workers measured 1.011 s and
// 0.956 s, inside the run-to-run spread — because the pass is roughly half
// syscall-wait and half parsing, so it saturates the cores rather than the disk.
func (s *Store) parallelism() int {
	if s.workers > 0 {
		return s.workers
	}
	return runtime.GOMAXPROCS(0)
}

// eachIndex runs fn for every index below n on at most workers goroutines. fn
// must write only to its own index: the caller reads the results back in index
// order, which is what makes a parallel pass produce the same archive a serial
// one would.
func eachIndex(n, workers int, fn func(i int)) {
	if workers > n {
		workers = n
	}
	if workers <= 1 {
		for i := range n {
			fn(i)
		}
		return
	}

	next := make(chan int)
	var wg sync.WaitGroup
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range next {
				fn(i)
			}
		}()
	}
	for i := range n {
		next <- i
	}
	close(next)
	wg.Wait()
}

// read decodes one file from offset. The returned mark is where the next run
// resumes: it stops short of a trailing malformed line, because a transcript
// being appended to ends mid-record and advancing past that line would skip the
// record for good once it is complete.
//
// The decoder is built per file and never shared: a provider whose records
// only make sense in sequence needs somewhere to hold that state, and the
// files around this one are being read on other goroutines.
func (s *Store) read(src source, from int64) readResult {
	if s.onStatted != nil {
		s.onStatted(src.path)
	}
	res := readResult{mark: from}
	dec := s.provider.Decoder(src.rel)
	if from > 0 && s.provider.NeedsHead() {
		if err := primeHead(dec, src.path); err != nil {
			res.err = err
			return res
		}
	}
	r, err := jsonl.OpenAt(src.path, from)
	if err != nil {
		res.err = err
		return res
	}
	defer func() { _ = r.Close() }()

	trailingBad := int64(-1)
	for r.Next() {
		line := r.Line()
		rec, ok := r.Record()
		res.mark = r.Offset()
		if !ok {
			res.tally.ObserveMalformed()
			trailingBad = line.Offset
			continue
		}
		trailingBad = -1
		res.tally.Observe(rec)
		res.records++

		turns, keep := dec.Turns(rec)
		if !keep {
			continue
		}
		for i, t := range turns {
			t.Origin = s.agent
			res.entries = append(res.entries, entry{Turn: t, Seq: i})
			if t.TS == "" {
				continue
			}
			if when, terr := time.Parse(time.RFC3339, t.TS); terr == nil {
				if n := when.UnixNano(); res.oldest == 0 || n < res.oldest {
					res.oldest = n
				}
			}
		}
	}
	if trailingBad >= 0 {
		res.mark = trailingBad
	}
	res.err = r.Err()
	return res
}

// primeHead hands a resumed decoder the file's first record. A provider that
// files sessions by date rather than by encoded cwd carries the project
// identity in that record alone, so a read that starts at a byte cursor would
// otherwise decode the rest of the file without knowing whose session it is.
//
// Whatever it decodes from that record is discarded. Those turns were archived
// by the pass that first read the file, and keeping them would leave dedup to
// notice rather than never making them.
func primeHead(dec Decoder, path string) error {
	r, err := jsonl.OpenAt(path, 0)
	if err != nil {
		return err
	}
	defer func() { _ = r.Close() }()
	for r.Next() {
		if rec, ok := r.Record(); ok {
			dec.Turns(rec)
			break
		}
	}
	return r.Err()
}

// dedupKey identifies one record inside one session. Session is part of the key
// because a fork keeps the record uuid and writes a new sessionId: 3,402 uuids
// carry more than one session over the real store, and keying on uuid alone
// deletes those turns from every session but the first one walked, which is the
// silent false negative the dedup rule exists to avoid causing.
func dedupKey(e entry) string { return e.Session + "\x00" + e.UUID }

// merge folds one file's turns into the archive, dropping any record already
// held for that session: 9,473 uuids appear in more than one file because
// resumed sessions carry prior records forward. A record's turns are contiguous
// and numbered from zero, so Seq == 0 is where one record's turns begin, and a
// second sighting inside one run skips the record whole — otherwise a record
// yielding a conversation turn and an invocation turn would lose the second.
// archived is asked per turn, because each tier file is replaced by its own
// rename and a crash between two can leave a record in one file only.
// seen is the records met in this run, which is what makes the collapsed count
// mean the same thing on a cold build and on a forced re-read: meeting an
// already-archived record again is the same copy, not another one.
func merge(dst, src []entry, seen map[string]bool, archived func(e entry) bool, touched map[schema.Tier]bool) (out []entry, added, collapsed int) {
	skip := false
	for _, e := range src {
		if e.Seq == 0 {
			skip = false
			if e.UUID != "" {
				key := dedupKey(e)
				if seen[key] {
					collapsed++
					skip = true
				}
				seen[key] = true
			}
		}
		if skip || (e.UUID != "" && archived(e)) {
			continue
		}
		dst = append(dst, e)
		touched[fileFor(e.Tier)] = true
		added++
	}
	return dst, added, collapsed
}

// repo memoizes the injected resolver, which shells out to git. 144 distinct cwd
// values carry ~266,000 records between them.
func (s *Store) repo(cwd string, cache map[string]string) string {
	if v, ok := cache[cwd]; ok {
		return v
	}
	v := s.resolve(cwd)
	cache[cwd] = v
	return v
}

// commit writes and reports. The write order is load-bearing: turns, then key
// index, then metadata, then cursor. A crash before the cursor lands leaves marks
// that under-report what was read, so the next run re-reads and dedup absorbs
// it; a cursor written first would claim turns the archive does not hold. A
// folded tail is removed last, and until then a reader sees its turns twice and
// mergeTail drops the copy.
func (s *Store) commit(res Result, cov Coverage, prev meta, h *held, entries []entry, now marksets, rewrite bool, touched map[schema.Tier]bool) (Result, error) {
	next := prev
	next.Version = formatVersion
	var folded []schema.Tier
	if rewrite {
		tails := map[schema.Tier][]entry{}
		for _, tier := range tierFiles {
			tails[tier] = h.tails[tier]
		}
		for _, e := range entries {
			file := fileFor(e.Tier)
			tails[file] = append(tails[file], e)
		}
		for _, tier := range tierFiles {
			if touched[tier] || h.dirty[tier] {
				slices.SortFunc(tails[tier], compare)
				tails[tier] = dropHeldFrames(tails[tier], &h.keys)
			}
		}

		from, to := unstamp(prev.ContentFrom), unstamp(prev.ContentTo)
		if res.Rebuilt {
			from, to = h.keys.from, h.keys.to
			for _, tier := range tierFiles {
				from, to = widenContent(from, to, tails[tier])
			}
		} else {
			from, to = widenContent(from, to, entries)
		}
		cov.ContentFrom, cov.ContentTo = from, to

		var baseBytes int64
		for _, tier := range tierFiles {
			baseBytes += prev.Tiers[string(tier)].Bytes
		}
		fold := res.Rebuilt || baseBytes < compactFloor
		blobs := map[schema.Tier][]byte{}
		kept := map[schema.Tier]int{}
		if !fold {
			var tailBytes int64
			for _, tier := range tierFiles {
				if touched[tier] || h.dirty[tier] {
					blobs[tier], kept[tier] = encodeTier(tails[tier])
					tailBytes += int64(len(blobs[tier]))
				} else {
					tailBytes += prev.Tails[string(tier)].Bytes
				}
			}
			fold = tailBytes > tailCeiling
		}

		var err error
		if fold {
			folded, err = s.fold(&next, prev, h, tails, res.Rebuilt)
		} else {
			err = s.writeTails(&next, prev, h, tails, blobs, kept)
		}
		if err != nil {
			return res, err
		}

		next.Turns = 0
		for _, tier := range tierFiles {
			next.Turns += next.Tiers[string(tier)].Turns + next.Tails[string(tier)].Turns
		}
		next.Sessions = sessionCount(&h.keys, tails)
		next.ContentFrom = stamp(cov.ContentFrom)
		next.ContentTo = stamp(cov.ContentTo)
		res.Wrote = true
	} else {
		cov.ContentFrom = unstamp(next.ContentFrom)
		cov.ContentTo = unstamp(next.ContentTo)
	}
	cov.Turns = next.Turns
	cov.Sessions = next.Sessions
	res.Coverage = cov

	next.LiveFrom = stamp(cov.LiveFrom)
	next.LiveFiles = cov.LiveFiles
	next.MaxFileSkew = int64(cov.MaxFileSkew)
	next.MaxSkewFile = cov.MaxSkewFile
	next.MTimes = now.mtime
	next.Oldest = now.oldest

	if !res.Wrote && sameMeta(prev, next) {
		return res, nil
	}
	if err := s.writeMeta(next); err != nil {
		return res, err
	}
	if err := s.writeCursor(now.mark); err != nil {
		return res, err
	}
	if err := s.writeChecksums(); err != nil {
		return res, err
	}
	for _, tier := range folded {
		if err := s.removeTail(tier, h); err != nil {
			return res, fperr.New(fperr.AtomicWriteFailed, "cannot remove the folded %s tail: %v", tier, err)
		}
	}
	res.Wrote = true
	return res, nil
}

// writeTails writes the tail of every tier that changed and leaves the base
// files and the key index as they are, except for an index a scan had to
// rebuild, which is written so the next update need not scan again.
func (s *Store) writeTails(next *meta, prev meta, h *held, tails map[schema.Tier][]entry, blobs map[schema.Tier][]byte, kept map[schema.Tier]int) error {
	next.Tails = map[string]tierState{}
	for _, tier := range tierFiles {
		blob, changed := blobs[tier]
		switch {
		case !changed:
			if st, ok := prev.Tails[string(tier)]; ok && st.Bytes > 0 {
				next.Tails[string(tier)] = st
			}
		case kept[tier] == 0:
			if err := s.removeTail(tier, h); err != nil {
				return fperr.New(fperr.AtomicWriteFailed, "cannot remove the empty %s tail: %v", tier, err)
			}
		default:
			if err := atomicfile.Write(s.TailPath(tier), blob); err != nil {
				return fperr.New(fperr.AtomicWriteFailed, "cannot write the %s tail: %v", tier, err)
			}
			next.Tails[string(tier)] = tierState{Checksum: checksum(blob), Bytes: int64(len(blob)), Turns: kept[tier]}
		}
	}
	if len(next.Tails) == 0 {
		next.Tails = nil
	}
	if h.scanned {
		st, err := s.writeKeys(&h.keys)
		if err != nil {
			return err
		}
		next.Keys = &st
	}
	return nil
}

// fold merges each tail into its base file and extends the key index over what
// was folded. A rebuild folds every tier, re-framing whatever of the base still
// reads, which is what brings a truncated tier back level with its metadata.
func (s *Store) fold(next *meta, prev meta, h *held, tails map[schema.Tier][]entry, all bool) ([]schema.Tier, error) {
	next.Tiers = map[string]tierState{}
	var folded []schema.Tier
	for _, tier := range tierFiles {
		if !all && len(tails[tier]) == 0 {
			if st, ok := prev.Tiers[string(tier)]; ok {
				if fi, err := os.Stat(s.TierPath(tier)); err == nil && fi.Size() == st.Bytes {
					next.Tiers[string(tier)] = st
					continue
				}
			}
		}
		st, err := s.compactTier(tier, tails[tier])
		if err != nil {
			return nil, err
		}
		next.Tiers[string(tier)] = st
		folded = append(folded, tier)
		var frame []byte
		for _, e := range tails[tier] {
			frame = appendEntry(frame[:0], e)
			h.keys.add(e, frame)
		}
	}
	h.keys.settle()
	st, err := s.writeKeys(&h.keys)
	if err != nil {
		return nil, err
	}
	next.Keys = &st
	next.Tails = nil
	for _, tier := range tierFiles {
		if _, err := os.Stat(s.TailPath(tier)); err == nil && !slices.Contains(folded, tier) {
			folded = append(folded, tier)
		}
	}
	return folded, nil
}

// sessionCount is how many sessions the base and the tails hold between them.
func sessionCount(k *keyIndex, tails map[schema.Tier][]entry) int {
	n := len(k.sessions)
	extra := map[string]bool{}
	for _, tier := range tierFiles {
		for _, e := range tails[tier] {
			if !extra[e.Session] && !k.holdsSession(digestString(e.Session)) {
				extra[e.Session] = true
				n++
			}
		}
	}
	return n
}

func widenContent(from, to time.Time, entries []entry) (time.Time, time.Time) {
	for _, e := range entries {
		if e.TS == "" {
			continue
		}
		t, err := time.Parse(time.RFC3339, e.TS)
		if err != nil {
			continue
		}
		if from.IsZero() || t.Before(from) {
			from = t
		}
		if t.After(to) {
			to = t
		}
	}
	return from, to
}

func sameMeta(a, b meta) bool {
	if a.Version != b.Version || a.LiveFrom != b.LiveFrom || a.LiveFiles != b.LiveFiles ||
		a.MaxFileSkew != b.MaxFileSkew || a.MaxSkewFile != b.MaxSkewFile ||
		!maps.Equal(a.Tiers, b.Tiers) {
		return false
	}
	return maps.Equal(a.MTimes, b.MTimes) && maps.Equal(a.Oldest, b.Oldest)
}
