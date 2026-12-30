package archive

import (
	"cmp"
	"errors"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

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

// source is one file to archive. rel is its cursor key and inner its path
// within its own root, which differ only under an extra root.
type source struct {
	rel      string
	inner    string
	path     string
	size     int64
	mtime    int64
	folder   int
	document bool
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
func (s *Store) list() (out []source, unread []string, err error) {
	for folder, root := range append([]string{s.root}, s.extra...) {
		found, failed, err := s.listRoot(folder, root)
		if err != nil && folder == 0 {
			return nil, nil, err
		}
		out = append(out, found...)
		unread = append(unread, failed...)
	}
	slices.SortFunc(out, func(a, b source) int { return strings.Compare(a.rel, b.rel) })
	return out, unread, nil
}

// listRoot returns what it could walk even when it also returns an error, with
// the paths it could not.
func (s *Store) listRoot(folder int, root string) (out []source, failed []string, err error) {
	tops, err := os.ReadDir(root)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil, nil
		}
		return nil, []string{root}, fperr.New(fperr.CorpusUnreadable, "cannot read %s: %v", root, err)
	}

	found := make([][]source, len(tops))
	errs := make([]error, len(tops))
	eachIndex(len(tops), s.parallelism(), func(i int) {
		found[i], errs[i] = s.walkTop(folder, root, tops[i])
	})

	for i := range found {
		if errs[i] != nil {
			path := filepath.Join(root, tops[i].Name())
			failed = append(failed, path)
			if err == nil {
				err = fperr.New(fperr.CorpusUnreadable, "cannot walk %s: %v", path, errs[i])
			}
		}
		out = append(out, found[i]...)
	}
	return out, failed, err
}

// walkTop collects the files to archive under one immediate child of a root.
// Which paths those are is the provider's to say, since only it knows what
// else its own directory holds. Depth is not assumed: claude-code puts one
// directory per checkout directly under the root and codex nests a day at a
// time, and a deeper layout still walks whole, just with less of the
// concurrency.
func (s *Store) walkTop(folder int, root string, top fs.DirEntry) ([]source, error) {
	var out []source
	docs, _ := s.provider.(documenter)
	add := func(p string) error {
		src, err := s.sourceAt(folder, root, p)
		if err != nil {
			return err
		}
		switch {
		case s.provider.IsTranscript(src.inner):
		case docs != nil && docs.IsDocument(src.inner):
			src.document = true
		default:
			return nil
		}
		out = append(out, src)
		return nil
	}

	path := filepath.Join(root, top.Name())
	if !top.IsDir() {
		err := add(path)
		return out, err
	}
	var refused error
	err := filepath.WalkDir(path, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			// A directory that vanished mid-walk is a session store being cleaned
			// up underneath us, not a corrupt one.
			if os.IsNotExist(err) {
				return nil
			}
			// The rest of the project is still walked.
			refused = cmp.Or(refused, err)
			return nil
		}
		if d.IsDir() {
			return nil
		}
		return add(p)
	})
	return out, cmp.Or(err, refused)
}

func (s *Store) sourceAt(folder int, root, path string) (source, error) {
	rel, err := filepath.Rel(root, path)
	if err != nil {
		return source{}, err
	}
	src := source{rel: filepath.ToSlash(rel), inner: filepath.ToSlash(rel), path: path, folder: folder}
	if folder > 0 {
		src.rel = filepath.ToSlash(path)
	}
	return src, nil
}

// tailCeiling is how large the tail files may grow before an update folds them
// into the base files. Every update rewrites the tail of each tier it touched,
// so this bounds what one call writes; a fold rewrites every base file, which
// measured 5 GB against about 50 MB of new turns a day.
var tailCeiling int64 = 32 << 20

// compactFloor is the base size below which every update folds its new turns
// straight in. Rewriting a small archive costs less than carrying a tail, and
// it keeps a small archive's files exactly those a cold build would write.
var compactFloor int64 = 64 << 20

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
	sweep(s.dir)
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
	older := prev.Decoder < decoderVersion && s.holdsTurns()
	if older {
		was = marksets{}
	}

	sources, unread, err := s.list()
	if err != nil {
		return res, err
	}
	res.Unreadable = unread
	for _, src := range sources {
		if !src.document {
			res.FilesSeen++
		}
	}
	if s.onListed != nil {
		paths := make([]string, len(sources))
		for i, src := range sources {
			paths[i] = src.path
		}
		s.onListed(paths)
	}

	live, cov := s.stat(sources, &res)
	owed := owedFiles(prev, older, marks, sources)
	reread := older && len(live) > 0
	if !older {
		// A file still owed and still unreadable is left out, so that it does
		// not cost every run a write.
		live = slices.DeleteFunc(live, func(src source) bool {
			if !owed[src.rel] {
				return false
			}
			if !readable(src.path) {
				res.Unreadable = append(res.Unreadable, src.rel)
				return true
			}
			delete(was.mark, src.rel)
			reread = true
			return false
		})
	}
	jobs, now := split(live, was)
	res.FilesSkipped = skipped(live, now)

	rewrite := res.Rebuilt || reread || len(jobs) > 0 || s.strayTail(prev)
	st := &held{}
	defer func() { st.close() }()
	var places map[sessionDir]string
	var note func(*entry)
	if reread {
		places = map[sessionDir]string{}
		note = func(e *entry) { notePlace(places, e) }
	}
	if rewrite {
		var ok bool
		if st, ok, err = s.loadHeld(prev, res.Rebuilt || reread, note); err != nil {
			return res, err
		}
		if !ok {
			// An index read from disk carries no content range, and a rebuild
			// takes the range from the index.
			if !st.scanned {
				st.close()
				if st, _, err = s.loadHeld(prev, true, note); err != nil {
					return res, err
				}
			}
			// A partial load means the marks describe turns the archive may not
			// hold, so every mark is re-derived from zero.
			res.Rebuilt = true
			was = marksets{}
			jobs, now = split(live, was)
			res.FilesSkipped = skipped(live, now)
		}
	}

	in := s.intake(st)
	in.reread, in.places, in.owed = reread, places, owed
	defer in.fresh.close()
	err = s.readAll(jobs, func(i int, b batch) error {
		in.whole, in.document = jobs[i].from == 0, jobs[i].src.document
		if err := in.take(b.arrivals); err != nil {
			return err
		}
		if b.done == nil {
			return nil
		}
		rr, j := b.done, jobs[i]
		res.Tally.Merge(rr.tally)
		res.RecordsRead += rr.records
		if rr.err != nil {
			var fe *fperr.Error
			if errors.As(rr.err, &fe) && fe.Code == fperr.SourceVanished {
				res.Vanished = append(res.Vanished, j.src.rel)
				return nil
			}
			res.Unreadable = append(res.Unreadable, j.src.rel)
			// A failed output gets no mark: an empty one would then count as read.
			if in.owed[j.src.rel] || j.src.document {
				return nil
			}
		} else if in.reread && j.from == 0 {
			delete(in.owed, j.src.rel)
		}
		switch {
		case j.src.document:
		case j.from == 0:
			res.FilesWhole++
		default:
			res.FilesAppended++
		}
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
		return nil
	})
	if err != nil {
		return res, err
	}
	res.TurnsAdded, res.Collapsed = in.added, in.collapsed
	res.Folders = s.folders(sources, now, res.Unreadable)
	s.carry(was, now)
	cov.MaxFileSkew, cov.MaxSkewFile = skew(now)

	return s.commit(res, cov, prev, in, now, rewrite)
}

// intakeOf folds what the transcripts yield into one update's new turns.
type intakeOf struct {
	s     *Store
	held  *held
	fresh *gathered

	// seen is the records met in this run, by session and uuid, which is what
	// makes the collapsed count mean the same thing on a cold build and on a
	// forced re-read: meeting an already-archived record again is the same copy,
	// not another one. Digests, because the keys themselves are 73 bytes a
	// record and a first build meets every record there is. Each carries the
	// author read, as authorCode gives it.
	seen map[digest]uint8

	// reread is set when an older decoder wrote what is held. places is then
	// where each archived session was filed, by the directory it ran in.
	reread bool
	places map[sessionDir]string

	// owed is what meta.Owed becomes.
	owed map[string]bool

	// whole is set while the file being folded in is read from its start.
	whole bool

	// document is set while that file is not a transcript. archived is filled by
	// placeFromArchive.
	document bool
	archived map[sessionDir]string

	// repos memoizes the injected resolver, which shells out to git: 144
	// distinct cwd values carry about 266,000 records between them.
	repos map[string]string

	touched          map[schema.Tier]bool
	sessions         map[digest]bool
	span             contentSpan
	added, collapsed int
	frame            []byte
}

func (s *Store) intake(st *held) *intakeOf {
	return &intakeOf{
		s: s, held: st, fresh: newGathered(s.dir),
		seen: map[digest]uint8{}, repos: map[string]string{},
		touched: map[schema.Tier]bool{}, sessions: map[digest]bool{},
	}
}

// take folds one file's turns in, dropping any record already held for that
// session: 9,473 uuids appear in more than one file because resumed sessions
// carry prior records forward. A record's turns are contiguous, and a second sighting
// inside one run skips the record whole — otherwise a record yielding a
// conversation turn and an invocation turn would lose the second. Whether a turn
// is archived is asked per turn, because each tier file is replaced by its own
// rename and a crash between two can leave a record in one file only.
//
// It is called from one goroutine, because the injected resolver shells out.
func (in *intakeOf) take(list []arrival) error {
	skip := false
	for i := range list {
		e := &list[i].entry
		if list[i].first {
			skip = false
			if e.UUID != "" {
				key := dedupDigest(e)
				if _, met := in.seen[key]; met {
					in.collapsed++
					skip = true
				} else {
					in.seen[key] = authorCode(e.Author)
				}
			}
		}
		if skip {
			continue
		}
		if e.UUID != "" {
			got, err := in.held.holdsRecord(recordDigest(e))
			if err != nil {
				return err
			}
			if got {
				continue
			}
		}
		in.touched[fileFor(e.Tier)] = true
		in.added++
		// A turn that arrived with an identity keeps it: a decoder that read one
		// out of the transcript knows more than a walk from the cwd can.
		placed := false
		if e.Repo == "" {
			e.Repo = in.places[sessionDir{e.Session, e.CWD}]
			placed = e.Repo != ""
		}
		if e.Repo == "" && in.document && (e.CWD == "" || !dirExists(e.CWD)) {
			repo, err := in.placeFromArchive(e.Session, e.CWD)
			if err != nil {
				return err
			}
			e.Repo = repo
		}
		if e.Repo == "" {
			e.Repo = in.repo(e.CWD)
		}
		if e.UUID == "" {
			got, err := in.holdsFrame(&list[i])
			// A session filed under two repos keeps each turn's own.
			if placed && !got && err == nil {
				if was, now := e.Repo, in.repo(e.CWD); now != was {
					e.Repo = now
					got, err = in.holdsFrame(&list[i])
					e.Repo = was
				}
			}
			if err != nil {
				return err
			}
			if got {
				continue
			}
		}
		in.span.widen(e.TS)
		in.sessions[digestString(e.Session)] = true
		if err := in.fresh.add(*e); err != nil {
			return err
		}
	}
	return nil
}

// holdsFrame reports whether a uuid-less turn is already archived. Such a turn
// has no dedup key, so a whole-file re-read yields it again, and only an
// identical frame can say so. An archive written before its decoder left
// repeated text out holds the turn with that text in, and that counts too:
// otherwise the shorter copy would be archived beside it.
func (in *intakeOf) holdsFrame(a *arrival) (bool, error) {
	got, err := in.holdsAs(a.entry)
	if got || err != nil || a.whole == nil {
		return got, err
	}
	a.whole.Repo = a.Repo
	return in.holdsAs(*a.whole)
}

// holdsAs reports whether the frame of e is archived. On a whole read it also
// counts under another author: an earlier decoder may have archived the turn,
// and a turn with no uuid cannot be updated in place.
func (in *intakeOf) holdsAs(e entry) (bool, error) {
	in.frame = appendEntry(in.frame[:0], &e)
	got, err := in.held.holdsFrame(digestBytes(in.frame))
	if got || err != nil || !in.whole {
		return got, err
	}
	// No archived turn of the session means no frame to find, which spares a
	// first build the other five.
	if had, err := in.held.holdsSession(digestString(e.Session)); !had {
		return false, err
	}
	for _, a := range authorCodes[1:] {
		e.Author = a
		in.frame = appendEntry(in.frame[:0], &e)
		if got, err = in.held.holdsFrame(digestBytes(in.frame)); got || err != nil {
			return got, err
		}
	}
	return false, nil
}

func (in *intakeOf) repo(cwd string) string {
	if v, ok := in.repos[cwd]; ok {
		return v
	}
	v := in.s.resolve(cwd)
	in.repos[cwd] = v
	return v
}

// dedupDigest identifies one record inside one session. Session is part of the
// key because a fork keeps the record uuid and writes a new sessionId: 3,402
// uuids carry more than one session over the real store, and keying on uuid
// alone deletes those turns from every session but the first one walked, which
// is the silent false negative the dedup rule exists to avoid causing.
func dedupDigest(e *entry) digest {
	var stack [128]byte
	return digestBytes(append(append(append(stack[:0], e.Session...), 0), e.UUID...))
}

// held is what the archive already holds, as far as an update needs to know it
// to fold new turns in: the base and the tails by digest, and the tail files
// themselves, open.
type held struct {
	base  baseKeys
	tails map[schema.Tier]*heldTail

	// inTails is the record and frame digests the tails hold, less what the base
	// also has.
	inTails map[digest]bool

	// newer is the sessions the tails hold that the base does not.
	newer map[digest]bool

	// span is the tails' content range.
	span contentSpan

	// dirty marks a tail that must be rewritten whether or not this run adds to
	// it: one the metadata does not describe, or one holding turns the base
	// already has, both of which a crash between a fold's steps leaves behind.
	dirty map[schema.Tier]bool

	// index is the base's keys in memory, filled by a rebuild's scan or by a
	// fold. scanned is set by the first, so it is written out with whatever this
	// run commits.
	index   *keyIndex
	scanned bool

	// torn is the base files that scan found damaged.
	torn map[schema.Tier]bool

	// read is each tail file as loadHeld found it, so it is removed only if it
	// is still that file.
	read map[schema.Tier]os.FileInfo
}

// heldTail is one tail file and which of its turns the base already holds.
type heldTail struct {
	framed
	torn    bool
	repeats map[digest]bool
	kept    int
}

func (t *heldTail) stream() stream {
	in := t.turns(t.torn)
	if len(t.repeats) == 0 {
		return in
	}
	return without{in, func(e *entry, frame []byte) bool { return t.repeats[heldDigest(e, frame)] }}
}

// heldDigest is what an archived turn is recognised by: its record when it has
// a uuid, its exact frame when it does not.
func heldDigest(e *entry, frame []byte) digest {
	if e.UUID != "" {
		return recordDigest(e)
	}
	return digestBytes(frame)
}

func (h *held) holdsRecord(d digest) (bool, error) {
	if h.inTails[d] {
		return true, nil
	}
	return h.base.holds(recordKeys, d)
}

func (h *held) holdsSession(d digest) (bool, error) {
	if h.newer[d] {
		return true, nil
	}
	return h.base.holds(sessionKeys, d)
}

func (h *held) holdsFrame(d digest) (bool, error) {
	if h.inTails[d] {
		return true, nil
	}
	return h.base.holds(frameKeys, d)
}

func (h *held) close() {
	if h == nil {
		return
	}
	for _, t := range h.tails {
		t.close()
	}
	if k, ok := h.base.(*keyFile); ok {
		k.close()
	}
}

// loadHeld reads the tails and the key index. Every tail file is
// read, whatever the metadata says: a tail only ever holds real turns, and the
// ones the base already has are passed over by digest. A rebuild rescans the
// base rather than trust an index the metadata did not vouch for. note, if set,
// is shown every turn read, which a rebuild makes every turn held.
func (s *Store) loadHeld(m meta, rebuild bool, note func(*entry)) (*held, bool, error) {
	h := &held{
		tails: map[schema.Tier]*heldTail{}, inTails: map[digest]bool{}, newer: map[digest]bool{},
		dirty: map[schema.Tier]bool{}, read: map[schema.Tier]os.FileInfo{},
	}
	clean := true
	type key struct {
		set keySet
		d   digest
	}
	keys := map[schema.Tier][]key{}
	var ask [keySets][]digest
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
		h.read[tier] = fi
		// A tail that will not read is not an empty tail: treating it as one
		// would fold without its turns and then delete it.
		unread := func(err error) (*held, bool, error) {
			h.close()
			return nil, false, fperr.New(fperr.BadArchive, "cannot read the %s tail: %v", tier, err)
		}
		fr, err := openFramed(s.TailPath(tier))
		t := &heldTail{framed: fr, repeats: map[digest]bool{}}
		h.tails[tier] = t
		if err != nil && !errors.Is(err, errUnframed) {
			return unread(err)
		}
		in, sound, err := t.salvage()
		if err != nil {
			return unread(err)
		}
		t.torn = !sound
		clean = clean && sound
		var e entry
		for frame, ok := in.next(&e); ok; frame, ok = in.next(&e) {
			d := heldDigest(&e, frame)
			set := recordKeys
			if e.UUID == "" {
				set = frameKeys
			}
			keys[tier] = append(keys[tier], key{set, d})
			ask[set] = append(ask[set], d)
			if sd := digestString(e.Session); !h.newer[sd] {
				h.newer[sd] = true
				ask[sessionKeys] = append(ask[sessionKeys], sd)
			}
			h.span.widen(e.TS)
			if note != nil {
				note(&e)
			}
		}
		if err := in.fault(); err != nil {
			return unread(err)
		}
	}

	var found foundKeys
	if !rebuild {
		if kf, got, ok := s.openKeys(m, ask); ok {
			h.base, found = kf, got
		}
	}
	if h.base == nil {
		k, torn, err := s.scanBase(note)
		if err != nil {
			h.close()
			return nil, false, fperr.New(fperr.BadArchive, "cannot read the archive: %v", err)
		}
		for _, bad := range torn {
			clean = clean && !bad
		}
		h.base, h.index, h.scanned, h.torn = &k, &k, true, torn
		for set, ds := range ask {
			found[set] = map[digest]bool{}
			for _, d := range ds {
				if ok, _ := k.holds(keySet(set), d); ok {
					found[set][d] = true
				}
			}
		}
	}
	for tier, ks := range keys {
		t := h.tails[tier]
		for _, k := range ks {
			if found[k.set][k.d] {
				t.repeats[k.d] = true
				continue
			}
			t.kept++
			h.inTails[k.d] = true
		}
		if len(t.repeats) > 0 {
			h.dirty[tier] = true
		}
	}
	for d := range h.newer {
		if found[sessionKeys][d] {
			delete(h.newer, d)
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
		live = append(live, src)
		if src.document {
			continue
		}
		if cov.LiveFrom.IsZero() || fi.ModTime().Before(cov.LiveFrom) {
			cov.LiveFrom = fi.ModTime()
		}
		cov.LiveFiles++
	}
	return live, cov
}

// skipped is how many transcripts a run leaves unread.
func skipped(live []source, now marksets) int {
	n := 0
	for _, src := range live {
		if _, ok := now.mark[src.rel]; ok && !src.document {
			n++
		}
	}
	return n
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

// readResult is what reading one file established, apart from its turns.
type readResult struct {
	mark    int64
	oldest  int64
	records int
	tally   jsonl.Tally
	err     error
}

// arrival is a turn as its decoder gave it. first marks the first of a record's
// turns. whole is the turn with nothing left out of it, set only when the decoder
// left something out.
type arrival struct {
	entry
	first bool
	whole *entry
}

// readAll strips the files in parallel and hands their turns to fold in job
// order, a batch at a time. The corpus is 1.29 GB and stripping it is CPU-bound,
// so this is the lever that keeps the cold pass inside its gate; fold runs on
// this goroutine alone, which is what keeps the archive bytes a function of the
// corpus and not of scheduling.
func (s *Store) readAll(jobs []job, fold func(i int, b batch) error) error {
	if len(jobs) == 0 {
		return nil
	}
	pipe := newInflight(len(jobs), inflightBytes)
	var next atomic.Int64
	var wg sync.WaitGroup
	for range min(s.parallelism(), len(jobs)) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			// Taken in order, so the file fold is waiting for is always one some
			// reader has already started.
			for i := int(next.Add(1)) - 1; i < len(jobs); i = int(next.Add(1)) - 1 {
				if !s.read(jobs[i].src, jobs[i].from, func(b batch) bool { return pipe.push(i, b) }) {
					return
				}
			}
		}()
	}
	defer wg.Wait()
	defer pipe.stop()
	for i := range jobs {
		for last := false; !last; {
			b := pipe.pop(i)
			if err := fold(i, b); err != nil {
				return err
			}
			last = b.done != nil
			pipe.release(b)
		}
	}
	return nil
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

// read decodes one file from offset and pushes its turns on in batches, each of
// whole records. The mark in the last one is where the next run resumes: it
// stops short of a trailing malformed line, because a transcript being appended
// to ends mid-record and advancing past that line would skip the record for good
// once it is complete. It reports false once push has.
//
// The decoder is built per file and never shared: a provider whose records
// only make sense in sequence needs somewhere to hold that state, and the
// files around this one are being read on other goroutines.
func (s *Store) read(src source, from int64, push func(batch) bool) bool {
	if s.onStatted != nil {
		s.onStatted(src.path)
	}
	if src.document {
		return s.readDocument(src, push)
	}
	res := &readResult{mark: from}
	dec := s.provider.Decoder(src.inner)
	back, _ := dec.(lookback)
	if from > 0 {
		if err := s.prime(dec, back, src.path, from); err != nil {
			res.err = err
			return push(batch{done: res})
		}
	}
	r, err := jsonl.OpenAt(src.path, from)
	if err != nil {
		res.err = err
		return push(batch{done: res})
	}
	defer func() { _ = r.Close() }()

	var out batch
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
		var whole []schema.Turn
		if back != nil {
			whole = back.Whole()
		}
		for i, t := range turns {
			t.Origin = s.agent
			a := arrival{entry: entry{Turn: t, Seq: i}, first: i == 0}
			out.bytes += len(t.Text) + entryOverhead
			if w := turnOf(whole, t.Tier); w != nil {
				// The place it has in the record as written: two records alike but
				// for what was left out of them are still two.
				a.Seq = w.Seq
				if w.Text != t.Text {
					a.whole = w
					out.bytes += len(w.Text) + entryOverhead
				}
			}
			out.arrivals = append(out.arrivals, a)
			if t.TS == "" {
				continue
			}
			if when, terr := time.Parse(time.RFC3339, t.TS); terr == nil {
				if n := when.UnixNano(); res.oldest == 0 || n < res.oldest {
					res.oldest = n
				}
			}
		}
		if out.bytes >= batchBytes {
			if !push(out) {
				return false
			}
			out = batch{}
		}
	}
	if trailingBad >= 0 {
		res.mark = trailingBad
	}
	res.err = r.Err()
	out.done = res
	return push(out)
}

// readDocument is read for a file that is not a transcript. It is always read
// from the start: its turns are keyed by their content, so what is already
// archived is dropped.
func (s *Store) readDocument(src source, push func(batch) bool) bool {
	res := &readResult{mark: src.size}
	var out batch
	more := true
	err := s.provider.(documenter).Document(s.rootOf(src.folder), src.inner, func(t schema.Turn) bool {
		t.Origin = s.agent
		out.arrivals = append(out.arrivals, arrival{entry: entry{Turn: t}, first: true})
		out.bytes += len(t.Text) + entryOverhead
		if when, terr := time.Parse(time.RFC3339, t.TS); terr == nil {
			if n := when.UnixNano(); res.oldest == 0 || n < res.oldest {
				res.oldest = n
			}
		}
		if out.bytes >= batchBytes {
			more = push(out)
			out = batch{}
		}
		return more
	})
	if !more {
		return false
	}
	switch {
	case errors.Is(err, fs.ErrNotExist):
		res.err = fperr.New(fperr.SourceVanished, "no such file: %s", src.path)
	case err != nil:
		res.err = err
	}
	out.done = res
	return push(out)
}

// lookback is a Decoder whose answer for one record depends on the records just
// before it. Lookback is how far back in the file, in bytes, that reaches: fixed,
// so that a file read in one go and the same file read as it grew decode alike.
type lookback interface {
	Lookback() int64

	// Remember takes note of an earlier record without decoding it.
	Remember(rec jsonl.Record)

	// Whole is the last record's turns with nothing left out of them, nil when
	// nothing was.
	Whole() []schema.Turn
}

// turnOf is a record's turn for one tier, nil when it has none.
func turnOf(turns []schema.Turn, tier schema.Tier) *entry {
	for i, t := range turns {
		if t.Tier == tier {
			return &entry{Turn: t, Seq: i}
		}
	}
	return nil
}

// prime readies a decoder to start part-way through a file.
func (s *Store) prime(dec Decoder, back lookback, path string, from int64) error {
	if s.provider.NeedsHead() {
		if err := primeHead(dec, path); err != nil {
			return err
		}
	}
	if back == nil {
		return nil
	}
	start := max(from-back.Lookback(), 0)
	// One byte early, so that a start on a line boundary is told from one inside
	// a line, whose remainder is not a record.
	r, err := jsonl.OpenAt(path, max(start-1, 0))
	if err != nil {
		return err
	}
	defer func() { _ = r.Close() }()
	for r.Next() && r.Line().Offset < from {
		if r.Line().Offset < start {
			continue
		}
		if rec, ok := r.Record(); ok {
			back.Remember(rec)
		}
	}
	return r.Err()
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

// commit writes and reports. The write order is load-bearing: turns, then key
// index, then metadata, then cursor. A crash before the cursor lands leaves marks
// that under-report what was read, so the next run re-reads and dedup absorbs
// it; a cursor written first would claim turns the archive does not hold. A
// folded tail is removed last, and until then a reader sees its turns twice and
// drops the copy.
func (s *Store) commit(res Result, cov Coverage, prev meta, in *intakeOf, now marksets, rewrite bool) (Result, error) {
	h := in.held
	next := prev
	next.Version = formatVersion
	next.Decoder = decoderVersion
	next.Owed = slices.Sorted(maps.Keys(in.owed))
	var folded []schema.Tier
	if rewrite {
		in.fresh.settle()

		span := contentSpan{from: unstamp(prev.ContentFrom), to: unstamp(prev.ContentTo)}
		if res.Rebuilt {
			span = h.index.span
			span.join(h.span)
		}
		span.join(in.span)
		cov.ContentFrom, cov.ContentTo = span.from, span.to

		var baseBytes int64
		for _, tier := range tierFiles {
			baseBytes += prev.Tiers[string(tier)].Bytes
		}
		fold := res.Rebuilt || in.reread || baseBytes < compactFloor
		plans := map[schema.Tier]*layout{}
		if !fold {
			var tailBytes int64
			for _, tier := range tierFiles {
				if !in.touched[tier] && !h.dirty[tier] {
					tailBytes += prev.Tails[string(tier)].Bytes
					continue
				}
				l, err := measure(in.later(tier), nil)
				if err != nil {
					return res, fperr.New(fperr.BadArchive, "cannot read the %s tail: %v", tier, err)
				}
				plans[tier] = l
				tailBytes += l.size()
			}
			fold = tailBytes > tailCeiling
		}

		var err error
		if fold {
			folded, err = s.fold(&next, prev, in, res.Rebuilt)
		} else {
			err = s.writeTails(&next, prev, in, plans)
		}
		if err != nil {
			return res, err
		}

		next.Turns = 0
		for _, tier := range tierFiles {
			next.Turns += next.Tiers[string(tier)].Turns + next.Tails[string(tier)].Turns
		}
		if next.Sessions, err = in.sessionCount(fold); err != nil {
			return res, err
		}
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

// later is what one tier gained since its last fold: its tail, then this
// update's new turns.
func (in *intakeOf) later(tier schema.Tier) []stream {
	var out []stream
	if t := in.held.tails[tier]; t != nil {
		out = append(out, t.stream())
	}
	return append(out, in.fresh.streams(tier)...)
}

func (in *intakeOf) nothingLater(tier schema.Tier) bool {
	t := in.held.tails[tier]
	return (t == nil || t.kept == 0) && in.fresh.empty(tier)
}

// sessionCount is how many sessions the archive now holds.
func (in *intakeOf) sessionCount(folded bool) (int, error) {
	if folded {
		return in.held.index.count(sessionKeys), nil
	}
	n := in.held.base.count(sessionKeys) + len(in.held.newer)
	for d := range in.sessions {
		if in.held.newer[d] {
			continue
		}
		got, err := in.held.base.holds(sessionKeys, d)
		if err != nil {
			return 0, err
		}
		if !got {
			n++
		}
	}
	return n, nil
}

// writeTails writes the tail of every tier that changed and leaves the base
// files and the key index as they are, except for an index a scan had to
// rebuild, which is written so the next update need not scan again.
func (s *Store) writeTails(next *meta, prev meta, in *intakeOf, plans map[schema.Tier]*layout) error {
	next.Tails = map[string]tierState{}
	for _, tier := range tierFiles {
		l, changed := plans[tier]
		switch {
		case !changed:
			if st, ok := prev.Tails[string(tier)]; ok && st.Bytes > 0 {
				next.Tails[string(tier)] = st
			}
		case l.kept == 0:
			if err := s.removeTail(tier, in.held); err != nil {
				return fperr.New(fperr.AtomicWriteFailed, "cannot remove the empty %s tail: %v", tier, err)
			}
		default:
			st, err := l.write(s.TailPath(tier), in.later(tier), func() { in.held.closeTail(tier) })
			if err != nil {
				return fperr.New(fperr.AtomicWriteFailed, "cannot write the %s tail: %v", tier, err)
			}
			next.Tails[string(tier)] = st
		}
	}
	if len(next.Tails) == 0 {
		next.Tails = nil
	}
	if in.held.scanned {
		st, err := s.writeKeys(in.held.index)
		if err != nil {
			return err
		}
		next.Keys = &st
	}
	return nil
}

func (h *held) closeTail(tier schema.Tier) {
	if t := h.tails[tier]; t != nil {
		t.close()
	}
}

// fold merges each tail into its base file and extends the key index over what
// was folded. A rebuild folds every tier, re-framing whatever of the base still
// reads, which is what brings a truncated tier back level with its metadata; a
// reread folds every tier so that each turn's author can be brought up to date.
//
// Every stream is read twice, once to place the blocks and once to write behind
// them, so a fold of any size costs a block per stream and not the archive.
func (s *Store) fold(next *meta, prev meta, in *intakeOf, rebuilt bool) ([]schema.Tier, error) {
	h := in.held
	all := rebuilt || in.reread
	if h.index == nil {
		k, err := h.base.(*keyFile).load()
		if err != nil {
			return nil, err
		}
		h.index = &k
	}
	next.Tiers = map[string]tierState{}
	var folded []schema.Tier
	for _, tier := range tierFiles {
		if !all && in.nothingLater(tier) {
			if st, ok := prev.Tiers[string(tier)]; ok {
				if fi, err := os.Stat(s.TierPath(tier)); err == nil && fi.Size() == st.Bytes {
					next.Tiers[string(tier)] = st
					continue
				}
			}
		}
		st, err := s.foldTier(tier, in, rebuilt)
		if err != nil {
			return nil, err
		}
		next.Tiers[string(tier)] = st
		folded = append(folded, tier)
	}
	h.index.settle()
	st, err := s.writeKeys(h.index)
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

func (s *Store) foldTier(tier schema.Tier, in *intakeOf, rebuild bool) (tierState, error) {
	unread := func(err error) (tierState, error) {
		if errors.Is(err, errUnframed) {
			return tierState{}, s.unclean(tier)
		}
		return tierState{}, fperr.New(fperr.BadArchive, "cannot read the %s tier: %v", tier, err)
	}
	base, err := openFramed(s.TierPath(tier))
	defer base.close()
	if err != nil && !(rebuild && errors.Is(err, errUnframed)) {
		return unread(err)
	}
	streams := func() []stream {
		archived := []stream{base.turns(in.held.torn[tier])}
		if t := in.held.tails[tier]; t != nil {
			archived = append(archived, t.stream())
		}
		if in.reread {
			for i := range archived {
				archived[i] = &reauthored{stream: archived[i], seen: in.seen}
			}
		}
		return append(archived, in.fresh.streams(tier)...)
	}
	l, err := measure(streams(), func(e *entry, frame []byte, from int) {
		if from > 0 {
			in.held.index.add(e, frame)
		}
	})
	if err != nil {
		return unread(err)
	}
	st, err := l.write(s.TierPath(tier), streams(), func() {
		base.close()
		in.held.closeTail(tier)
	})
	if err != nil {
		return tierState{}, fperr.New(fperr.AtomicWriteFailed, "cannot write the %s tier: %v", tier, err)
	}
	return st, nil
}

func sameMeta(a, b meta) bool {
	if a.Version != b.Version || a.Decoder != b.Decoder || a.LiveFrom != b.LiveFrom || a.LiveFiles != b.LiveFiles ||
		a.MaxFileSkew != b.MaxFileSkew || a.MaxSkewFile != b.MaxSkewFile ||
		!maps.Equal(a.Tiers, b.Tiers) {
		return false
	}
	return slices.Equal(a.Owed, b.Owed) && maps.Equal(a.MTimes, b.MTimes) && maps.Equal(a.Oldest, b.Oldest)
}
