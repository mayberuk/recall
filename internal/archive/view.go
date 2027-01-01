package archive

import (
	"errors"
	"io"
	"os"
	"slices"
	"strings"
	"sync"

	"github.com/mayberuk/recall/internal/fperr"
	"github.com/mayberuk/recall/internal/schema"
)

// View is the tier files one command reads. They stay open until Close, so
// every pass over them, and every turn read back by position afterwards, sees
// the same bytes whatever an update renames into place meanwhile.
//
// Nothing here holds the archive: a pass costs one block per reader, and what a
// command keeps of a turn is its own business.
type View struct {
	files  []*tierFile
	stores int

	mu      sync.Mutex
	unknown map[schema.Tier]bool
}

// tierFile is one tier of one store: its base file, and the tail holding what
// was archived since the last fold into it. Either may be absent.
type tierFile struct {
	store *Store
	tier  schema.Tier

	base, tail   *os.File
	marks, later []block

	// head is the base's own header, which a repo summary is matched against.
	head  []byte
	id    fileID
	hasID bool
}

// Open opens the wanted tiers of every store, or every tier when none is named.
// A default `find` asks for the conversation tier alone and so never touches
// the result tier, which is four fifths of the bytes.
//
// It takes no lock. Each file is replaced by rename, so what is opened is always
// one update's whole file; the order openTier opens them in covers the rest.
func (g *Group) Open(want ...schema.Tier) (*View, error) {
	v := &View{files: make([]*tierFile, 0, len(g.stores)*len(tierFiles))}
	for i := 0; i < len(g.stores); {
		s := g.stores[i]
		// Metadata read before this is read again if it changed, so a tail another
		// process committed since is not skipped on the strength of an old hint.
		if s.tailsKnown && s.metaChanged() {
			s.loadMeta()
		}
		opened := len(v.files)
		if err := v.openStore(s, want); err != nil {
			if !g.drop(s, err) {
				_ = v.Close()
				return nil, err
			}
			for _, f := range v.files[opened:] {
				_ = f.close()
			}
			v.files = v.files[:opened]
			continue
		}
		v.stores++
		i++
	}
	return v, nil
}

func (v *View) openStore(s *Store, want []schema.Tier) error {
	for _, tier := range filesFor(want) {
		f, err := s.openTier(tier)
		if err != nil {
			return err
		}
		v.files = append(v.files, f)
	}
	return nil
}

// View is Open for this store alone.
func (s *Store) View(want ...schema.Tier) (*View, error) {
	return (&Group{stores: []*Store{s}}).Open(want...)
}

// Close releases the files. Turns read from the view stay valid: they are copies.
func (v *View) Close() error {
	var errs []error
	for _, f := range v.files {
		errs = append(errs, f.close())
	}
	v.files = nil
	return errors.Join(errs...)
}

func (f *tierFile) close() error {
	var errs []error
	for _, h := range []*os.File{f.base, f.tail} {
		if h != nil {
			errs = append(errs, h.Close())
		}
	}
	return errors.Join(errs...)
}

// openTier opens one tier's files.
//
// Only a tail the metadata names is read: one a crash left behind either
// repeats the base or holds turns the cursor never claimed, which the next
// update reads again. The tail is opened before the base. An update that folds
// the tail writes the new base before it removes the tail, so this order sees
// either the old pair, or the old tail with the new base, whose overlap a merged
// read drops, even where a reread gave the base another author; never the old
// base with the tail already gone.
func (s *Store) openTier(tier schema.Tier) (*tierFile, error) {
	f := &tierFile{store: s, tier: tier}
	fail := func() (*tierFile, error) {
		_ = f.close()
		return nil, s.unclean(tier)
	}
	if s.tailHint(tier) {
		t, err := openFramed(s.TailPath(tier))
		if err != nil {
			t.close()
			return fail()
		}
		f.tail, f.later = t.file, t.marks
	}
	b, err := openFramed(s.TierPath(tier))
	if err != nil {
		b.close()
		return fail()
	}
	f.base, f.marks, f.head, f.id, f.hasID = b.file, b.marks, b.head, b.id, b.hasID
	return f, nil
}

func (s *Store) unclean(file schema.Tier) error {
	return fperr.New(fperr.BadArchive,
		"archive at %s did not read cleanly; run `recall doctor`", s.TierPath(file))
}

// framed is one framed file, opened and with its header read.
type framed struct {
	file  *os.File
	size  int64
	marks []block
	head  []byte
	id    fileID
	hasID bool

	// framed is whether the header describes this file.
	framed bool
}

var errUnframed = errors.New("the file does not frame")

// openFramed opens a framed file and reads its header. A file that is not there
// is the zero framed and no error; one that opens but does not frame is returned
// open alongside errUnframed.
func openFramed(path string) (framed, error) {
	file, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) {
			return framed{}, nil
		}
		return framed{}, err
	}
	info, err := file.Stat()
	if err != nil {
		_ = file.Close()
		return framed{}, err
	}
	// Identity and size come from the open file, not the name: a rename between
	// the two would pair one file's bytes with another's identity.
	fr := framed{file: file, size: info.Size()}
	fr.id, fr.hasID = identify(info)
	var ok bool
	fr.marks, fr.head, ok, err = readHeader(file, fr.size)
	switch {
	case err != nil:
		_ = file.Close()
		return framed{}, err
	case !ok || (len(fr.marks) == 0 && fr.size != int64(len(fr.head))):
		return fr, errUnframed
	}
	fr.framed = true
	return fr, nil
}

func (fr *framed) reader() *blockReader { return &blockReader{r: fr.file, marks: fr.marks} }

func (fr *framed) close() {
	if fr.file != nil {
		_ = fr.file.Close()
		fr.file = nil
	}
}

// Unknown is the tier names met so far that this build does not know, sorted.
func (v *View) Unknown() []string {
	v.mu.Lock()
	defer v.mu.Unlock()
	out := make([]string, 0, len(v.unknown))
	for t := range v.unknown {
		out = append(out, string(t))
	}
	slices.Sort(out)
	return out
}

func (v *View) meet(t schema.Tier) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.unknown[t] {
		return
	}
	if v.unknown == nil {
		v.unknown = map[schema.Tier]bool{}
	}
	v.unknown[schema.Tier(strings.Clone(string(t)))] = true
}

// segment is one unit of reading: a stretch of a base file, a stretch of its
// tail, or one of each to interleave.
type segment struct {
	file       int
	base, tail stretch
}

// stretch is a run of whole frames.
type stretch struct {
	off, end int64
	turns    int
}

// Blocks is a view's turns, or those of the repos keep accepts, cut into pieces
// a pass can read in any order. Joined in index order they are the turns in the
// archive's order, one store after another.
type Blocks struct {
	v    *View
	segs []segment
	keep func(repo string) bool
}

// Blocks plans a pass. keep nil takes every turn. Otherwise a block whose repo
// summary names no accepted repo is never read, so damage inside it goes
// unreported until a pass that needs it or `recall doctor`.
func (v *View) Blocks(keep func(repo string) bool) (*Blocks, error) {
	b := &Blocks{v: v, keep: keep}
	for i, f := range v.files {
		segs, err := f.plan(i, f.picked(keep))
		if err != nil {
			if !f.store.failures.setAside(f.store.agent, err) {
				return nil, err
			}
			continue
		}
		b.segs = append(b.segs, segs...)
	}
	return b, nil
}

// picked is the base blocks that can hold a turn keep accepts: all of them when
// there is no summary to trust for this very file.
func (f *tierFile) picked(keep func(string) bool) []block {
	if keep == nil || f.base == nil || !f.hasID {
		return f.marks
	}
	sm, ok := readSummary(f.store.reposPath(f.tier))
	if !ok || !sm.describes(f.head, len(f.marks), f.id) {
		return f.marks
	}
	pick, ok := sm.picks(keep)
	if !ok {
		return f.marks
	}
	out := make([]block, 0, len(f.marks))
	for i, m := range f.marks {
		if pick[i] {
			out = append(out, m)
		}
	}
	return out
}

// Len is how many blocks the pass has.
func (b *Blocks) Len() int { return len(b.segs) }

// Interleaved reports that corpus order runs across blocks rather than along
// them, which is so when several stores are read as one. Walk gives that order.
func (b *Blocks) Interleaved() bool { return b.v.stores > 1 }

// Size is how many bytes block i takes up in its files.
func (b *Blocks) Size(i int) int64 {
	seg := &b.segs[i]
	return seg.base.end - seg.base.off + seg.tail.end - seg.tail.off
}

// Read fills dst with block i's turns. A damaged block of a store the group can
// do without reads as empty.
func (b *Blocks) Read(i int, dst *schema.Batch) error {
	err := b.read(i, dst)
	if err == nil {
		return nil
	}
	if s := b.v.files[b.segs[i].file].store; !s.failures.setAside(s.agent, err) {
		return err
	}
	dst.Turns, dst.At = dst.Turns[:0], dst.At[:0]
	return nil
}

func (b *Blocks) read(i int, dst *schema.Batch) error {
	seg := &b.segs[i]
	f := b.v.files[seg.file]
	nb, nt := int(seg.base.end-seg.base.off), int(seg.tail.end-seg.tail.off)
	dst.Buf = grow(dst.Buf, nb+nt)
	if err := readFull(f.base, dst.Buf[:nb], seg.base.off); err != nil {
		return f.store.unclean(f.tier)
	}
	if err := readFull(f.tail, dst.Buf[nb:], seg.tail.off); err != nil {
		return f.store.unclean(f.tier)
	}
	dst.Turns, dst.At = dst.Turns[:0], dst.At[:0]

	in := intake{b: b, dst: dst, origin: f.store.agent, attribute: f.store.attribute}
	base := decoder{f: frames{b: dst.Buf[:nb]}, left: seg.base.turns, at: place(seg.file, false, seg.base.off)}
	tail := decoder{f: frames{b: dst.Buf[nb:]}, left: seg.tail.turns, at: place(seg.file, true, seg.tail.off)}
	if nb == 0 || nt == 0 {
		only := &base
		if nb == 0 {
			only = &tail
		}
		for only.left > 0 {
			t := in.slot()
			at := only.next(t)
			if only.f.bad {
				return f.store.unclean(f.tier)
			}
			in.take(at)
		}
	} else if !in.interleave(&base, &tail) {
		return f.store.unclean(f.tier)
	}
	if !base.clean() || !tail.clean() {
		return f.store.unclean(f.tier)
	}
	return nil
}

func readFull(f *os.File, dst []byte, off int64) error {
	if len(dst) == 0 {
		return nil
	}
	n, err := f.ReadAt(dst, off)
	if n == len(dst) {
		return nil
	}
	if err == nil {
		err = io.ErrUnexpectedEOF
	}
	return err
}

// decoder yields the turns of one stretch and where each is stored.
type decoder struct {
	f    frames
	left int
	at   int64
}

func (d *decoder) next(t *schema.Turn) int64 {
	at := d.at + int64(d.f.off)
	d.f.turn(t)
	d.f.num()
	d.left--
	return at
}

func (d *decoder) nextEntry(e *entry) (int64, bool) {
	if d.left == 0 {
		return 0, false
	}
	at := d.at + int64(d.f.off)
	d.f.entry(e)
	d.left--
	return at, !d.f.bad
}

// clean reports that the stretch held exactly the turns it was said to.
func (d *decoder) clean() bool { return !d.f.bad && d.left == 0 && d.f.off == len(d.f.b) }

// intake puts decoded turns in a batch, leaving out those outside the scope.
type intake struct {
	b      *Blocks
	dst    *schema.Batch
	origin schema.Agent

	attribute func(*schema.Turn)

	// last remembers keep's answer for the previous repo: neighbouring turns
	// share one far more often than not.
	last   string
	lastOK bool
	asked  bool
}

func (in *intake) slot() *schema.Turn {
	in.dst.Turns = append(in.dst.Turns, schema.Turn{})
	return &in.dst.Turns[len(in.dst.Turns)-1]
}

// take keeps the turn just decoded into the last slot, or gives the slot back.
func (in *intake) take(at int64) {
	t := &in.dst.Turns[len(in.dst.Turns)-1]
	if fileFor(t.Tier) != t.Tier {
		in.b.v.meet(t.Tier)
	}
	if in.b.keep != nil {
		if !in.asked || t.Repo != in.last {
			in.last, in.lastOK, in.asked = t.Repo, in.b.keep(t.Repo), true
		}
		if !in.lastOK {
			in.dst.Turns = in.dst.Turns[:len(in.dst.Turns)-1]
			return
		}
	}
	t.Origin = in.origin
	if in.attribute != nil {
		in.attribute(t)
	}
	in.dst.At = append(in.dst.At, at)
}

// interleave merges a base stretch and a tail stretch into the order one sorted
// file of both would have. A tail turn the base also holds is dropped, as a fold
// would drop it: a view that opened the tail before a fold and the base after it
// holds both.
func (in *intake) interleave(base, tail *decoder) bool {
	var x, y entry
	atX, okX := base.nextEntry(&x)
	atY, okY := tail.nextEntry(&y)
	for okX || okY {
		c := 0
		switch {
		case !okX:
			c = 1
		case !okY:
			c = -1
		default:
			c = compare(&x, &y)
			if c != 0 && authorApart(&x, &y) {
				c = 0
			}
		}
		if c <= 0 {
			*in.slot() = x.Turn
			in.take(atX)
			atX, okX = base.nextEntry(&x)
		} else {
			*in.slot() = y.Turn
			in.take(atY)
		}
		if c >= 0 {
			atY, okY = tail.nextEntry(&y)
		}
	}
	return !base.f.bad && !tail.f.bad
}

// authorApart reports one turn with a uuid held under two authors, which a
// reread leaves in a new base and an old tail.
func authorApart(a, b *entry) bool {
	if a.UUID == "" || a.Author == b.Author {
		return false
	}
	other := *b
	other.Author = a.Author
	return compare(a, &other) == 0
}

// Walk visits every turn in corpus order on the calling goroutine, until fn
// returns false. block and index place the turn among what Read returns.
//
// Stores are interleaved by always taking the lowest turn at the front of any,
// so nothing is reordered within a store: the turns stripped from one record
// share a timestamp and a uuid and are separated only by a sequence number the
// tier file frames but a turn does not carry.
func (b *Blocks) Walk(fn func(block, index int, t *schema.Turn) bool) error {
	fronts := make([]*front, 0, b.v.stores)
	for i := range b.segs {
		s := b.v.files[b.segs[i].file].store
		if n := len(fronts); n == 0 || fronts[n-1].store != s {
			fronts = append(fronts, &front{b: b, store: s, block: i, end: i})
		}
		fronts[len(fronts)-1].end = i + 1
	}
	for _, f := range fronts {
		if err := f.load(); err != nil {
			return err
		}
	}
	for {
		var pick *front
		for _, f := range fronts {
			if f.turn != nil && (pick == nil || compareTurns(f.turn, pick.turn) < 0) {
				pick = f
			}
		}
		if pick == nil || !fn(pick.block, pick.index, pick.turn) {
			return nil
		}
		pick.index++
		if err := pick.load(); err != nil {
			return err
		}
	}
}

// front is how far Walk has got through one store.
type front struct {
	b          *Blocks
	store      *Store
	batch      schema.Batch
	block, end int
	index      int
	loaded     bool
	turn       *schema.Turn
}

// load points turn at the next unvisited turn, nil once the store is exhausted.
func (f *front) load() error {
	for {
		if f.loaded && f.index < len(f.batch.Turns) {
			f.turn = &f.batch.Turns[f.index]
			return nil
		}
		if f.loaded {
			f.block++
		}
		f.index, f.loaded, f.turn = 0, true, nil
		if f.block >= f.end {
			return nil
		}
		if err := f.b.Read(f.block, &f.batch); err != nil {
			return err
		}
	}
}

// A place packs which file a turn is in above where its frame starts. Seven
// bits of file is 63 tier files with their tails, against three per agent.
const placeShift = 56

func place(file int, tail bool, off int64) int64 {
	n := int64(file) << 1
	if tail {
		n |= 1
	}
	return n<<placeShift | off
}

// frameGuess is how much past its text a frame is expected to take: ten length
// prefixes, and an id, a timestamp, a repo, a branch and a directory.
const frameGuess = 1 << 10

// Turn reads one turn back by the place a pass reported for it. textLen sizes
// the read; a wrong one costs another read and nothing else. Keeping any field
// but the text does not keep the text alive.
func (v *View) Turn(at int64, textLen int) (schema.Turn, error) {
	n := int(at >> placeShift)
	f := v.files[n>>1]
	file, marks := f.base, f.marks
	if n&1 != 0 {
		file, marks = f.tail, f.later
	}
	off := at & (1<<placeShift - 1)
	e, err := frameAt(file, off, blockEnd(marks, off), textLen+frameGuess)
	if err != nil {
		return schema.Turn{}, f.store.unclean(f.tier)
	}
	e.Origin = f.store.agent
	t := e.Clone()
	if f.store.attribute != nil {
		f.store.attribute(&t)
	}
	return t, nil
}

func blockEnd(marks []block, off int64) int64 {
	i, found := slices.BinarySearchFunc(marks, off, func(m block, off int64) int {
		switch {
		case m.off < off:
			return -1
		case m.off > off:
			return 1
		}
		return 0
	})
	if !found {
		i--
	}
	if i < 0 {
		return off
	}
	return marks[i].end
}

// frameAt decodes the frame starting at off, which ends at or before end, into
// memory of its own.
func frameAt(r io.ReaderAt, off, end int64, guess int) (entry, error) {
	for n := min(int64(guess), end-off); n > 0; n = min(2*n, end-off) {
		buf := make([]byte, n)
		if got, err := r.ReadAt(buf, off); int64(got) != n {
			return entry{}, err
		}
		var e entry
		f := frames{b: buf}
		if f.entry(&e) {
			return e, nil
		}
		if n == end-off {
			break
		}
	}
	return entry{}, errUnframed
}
