package archive

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"slices"
	"sort"
	"time"
	"unsafe"

	"github.com/mayberuk/recall/internal/atomicfile"
	"github.com/mayberuk/recall/internal/fperr"
	"github.com/mayberuk/recall/internal/schema"
)

const keysMagic = "recall-keys-2\n"

// digest names a key by the first 16 bytes of its SHA-256. At 128 bits the chance
// that any of a few million keys collides with another is below 1e-25, which is
// what lets an update drop a record on a digest match alone.
type digest [16]byte

// digestString hashes s in place: the conversion to bytes would otherwise copy
// every key an update or a fold digests.
func digestString(s string) digest {
	sum := sha256.Sum256(unsafe.Slice(unsafe.StringData(s), len(s)))
	return digest(sum[:16])
}

func digestBytes(b []byte) digest {
	sum := sha256.Sum256(b)
	return digest(sum[:16])
}

func recordDigest(e *entry) digest {
	var stack [128]byte
	key := append(append(append(stack[:0], e.Session...), 0), e.UUID...)
	key = append(append(key, 0), fileFor(e.Tier)...)
	sum := sha256.Sum256(key)
	return digest(sum[:16])
}

// keyIndex is what an update needs to know about the base tier files without
// decoding them: which records they hold, which uuid-less turns, and which
// sessions. Decoding the base to learn this costs a read of every tier, which
// at 5 GB is the cost the tail exists to avoid.
type keyIndex struct {
	// records are the held keys of every base turn that has a uuid. They name
	// the tier file as well as the record: one record's turns land in several
	// files, each replaced by its own rename, so a crash between two renames
	// leaves the record in one file and not the next.
	records []digest

	// frames are the framed bytes of every base turn without one. Such a turn has
	// no dedup key, so a whole-file re-read adds it again, and only an identical
	// frame can say it is already held.
	frames []digest

	sessions []digest

	// span is filled only by a scan, because an index read from disk is paired
	// with metadata that already carries it.
	span contentSpan
}

// keySet names one of an index's three sets, in the order they are written.
type keySet int

const (
	recordKeys keySet = iota
	frameKeys
	sessionKeys
	keySets
)

func (k *keyIndex) set(which keySet) *[]digest {
	return [...]*[]digest{&k.records, &k.frames, &k.sessions}[which]
}

func (k *keyIndex) holds(which keySet, d digest) (bool, error) {
	_, ok := slices.BinarySearchFunc(*k.set(which), d, compareDigest)
	return ok, nil
}

func (k *keyIndex) count(which keySet) int { return len(*k.set(which)) }

func compareDigest(a, b digest) int { return bytes.Compare(a[:], b[:]) }

func (k *keyIndex) add(e *entry, frame []byte) {
	// Turns of one session sit together more often than not, and settle has to
	// sort whatever is appended here.
	if d := digestString(e.Session); len(k.sessions) == 0 || k.sessions[len(k.sessions)-1] != d {
		k.sessions = append(k.sessions, d)
	}
	if e.UUID != "" {
		k.records = append(k.records, recordDigest(e))
	} else {
		k.frames = append(k.frames, digestBytes(frame))
	}
	k.span.widen(e.TS)
}

// contentSpan is the earliest and latest parseable timestamps met.
type contentSpan struct{ from, to time.Time }

func (c *contentSpan) widen(ts string) {
	if ts == "" {
		return
	}
	t, err := time.Parse(time.RFC3339, ts)
	if err != nil {
		return
	}
	if c.from.IsZero() || t.Before(c.from) {
		c.from = t
	}
	if t.After(c.to) {
		c.to = t
	}
}

func (c *contentSpan) join(o contentSpan) {
	if c.from.IsZero() || (!o.from.IsZero() && o.from.Before(c.from)) {
		c.from = o.from
	}
	if o.to.After(c.to) {
		c.to = o.to
	}
}

// settle sorts and deduplicates every set, so it can be searched and written.
func (k *keyIndex) settle() {
	for _, set := range []*[]digest{&k.records, &k.frames, &k.sessions} {
		slices.SortFunc(*set, compareDigest)
		*set = slices.Compact(*set)
	}
}

func (s *Store) writeKeys(k *keyIndex) (tierState, error) {
	head := []byte(keysMagic)
	for w := range keySets {
		head = binary.AppendUvarint(head, uint64(k.count(w)))
	}
	sum, size := sha256.New(), int64(len(head))
	err := atomicfile.WriteStream(s.KeysPath(), func(w io.Writer) error {
		out := bufio.NewWriter(io.MultiWriter(w, sum))
		if _, err := out.Write(head); err != nil {
			return err
		}
		for w := range keySets {
			size += int64(k.count(w)) * int64(digestLen)
			for _, d := range *k.set(w) {
				if _, err := out.Write(d[:]); err != nil {
					return err
				}
			}
		}
		return out.Flush()
	})
	if err != nil {
		return tierState{}, fperr.New(fperr.AtomicWriteFailed, "cannot write the key index: %v", err)
	}
	return tierState{Checksum: hex.EncodeToString(sum.Sum(nil)), Bytes: size, Turns: len(k.records)}, nil
}

// scanBase derives the key index from the base tier files themselves, and says
// which of them are damaged. Of those it indexes what can still be read, which
// is exactly what the fold that follows keeps. note, if set, is shown every turn.
func (s *Store) scanBase(note func(*entry)) (keyIndex, map[schema.Tier]bool, error) {
	var k keyIndex
	torn := map[schema.Tier]bool{}
	for _, tier := range tierFiles {
		fr, err := openFramed(s.TierPath(tier))
		if err != nil && !errors.Is(err, errUnframed) {
			return k, nil, err
		}
		in, sound, err := fr.salvage()
		if err != nil {
			fr.close()
			return k, nil, err
		}
		torn[tier] = !sound
		var e entry
		for frame, ok := in.next(&e); ok; frame, ok = in.next(&e) {
			k.add(&e, frame)
			if note != nil {
				note(&e)
			}
		}
		err = in.fault()
		fr.close()
		if err != nil {
			return k, nil, err
		}
	}
	k.settle()
	return k, torn, nil
}

// baseKeys is what an update asks about the base: which records, uuid-less
// frames and sessions it holds. keyIndex answers from memory and keyFile from
// disk.
type baseKeys interface {
	holds(which keySet, d digest) (bool, error)
	count(which keySet) int
}

const digestLen = len(digest{})

// keyFile answers from the index as it lies on disk. An update that adds a few
// turns asks a few hundred questions of it, and at 16 bytes a turn loading it
// to answer them would make every search's memory grow with the archive.
type keyFile struct {
	f  *os.File
	at [keySets]int64
	n  [keySets]int
}

// openKeys opens the index and holds it to the metadata's record of it. An index
// that does not match is rebuilt by a scan rather than trusted: dropping a
// record because a stale index claimed it is the silent loss dedup must not
// cause.
//
// The whole file is read once to check it, which is also when asked, a list of
// digests per set, is answered: found holds those the index has.
func (s *Store) openKeys(m meta, asked [keySets][]digest) (kf *keyFile, found foundKeys, ok bool) {
	if m.Keys == nil || m.Keys.Bytes == 0 {
		return nil, found, false
	}
	f, err := os.Open(s.KeysPath())
	if err != nil {
		return nil, found, false
	}
	kf = &keyFile{f: f}
	found, ok = kf.check(*m.Keys, asked)
	if !ok {
		kf.close()
		return nil, found, false
	}
	return kf, found, true
}

func (k *keyFile) close() { _ = k.f.Close() }

// foundKeys is kept per set, because a digest says nothing of what it is of: a
// session's name can be the very bytes another record is recognised by.
type foundKeys [keySets]map[digest]bool

func (k *keyFile) check(want tierState, asked [keySets][]digest) (found foundKeys, ok bool) {
	sum := sha256.New()
	r := bufio.NewReaderSize(io.TeeReader(io.LimitReader(k.f, want.Bytes+1), sum), 64<<10)
	magic := make([]byte, len(keysMagic))
	if _, err := io.ReadFull(r, magic); err != nil || string(magic) != keysMagic {
		return found, false
	}
	at := int64(len(keysMagic))
	for w := range keySets {
		n, err := binary.ReadUvarint(r)
		if err != nil || n > uint64(want.Bytes)/uint64(digestLen) {
			return found, false
		}
		k.n[w] = int(n)
		at += int64(len(binary.AppendUvarint(nil, n)))
	}
	for w := range keySets {
		k.at[w] = at
		at += int64(k.n[w]) * int64(digestLen)
	}
	if at != want.Bytes {
		return found, false
	}
	for w := range keySets {
		found[w] = map[digest]bool{}
		ask := asked[w]
		slices.SortFunc(ask, compareDigest)
		var d digest
		for range k.n[w] {
			if _, err := io.ReadFull(r, d[:]); err != nil {
				return found, false
			}
			for len(ask) > 0 && compareDigest(ask[0], d) < 0 {
				ask = ask[1:]
			}
			if len(ask) > 0 && ask[0] == d {
				found[w][d] = true
			}
		}
	}
	if _, err := r.ReadByte(); err != io.EOF {
		return found, false
	}
	return found, hex.EncodeToString(sum.Sum(nil)) == want.Checksum
}

func (k *keyFile) count(which keySet) int { return k.n[which] }

// lookupWindow is how many digests one probe reads. A digest is uniform, so its
// own value predicts its rank to within about half the square root of the set:
// 650 places in 1.7 million.
const lookupWindow = 512

func (k *keyFile) holds(which keySet, d digest) (bool, error) {
	lo, hi := 0, k.n[which]
	guess := int(float64(binary.BigEndian.Uint64(d[:8])) / (1 << 64) * float64(hi))
	var buf [lookupWindow * digestLen]byte
	for lo < hi {
		from := min(max(guess-lookupWindow/2, lo), max(hi-lookupWindow, lo))
		n := min(lookupWindow, hi-from)
		page := buf[:n*digestLen]
		if err := readFull(k.f, page, k.at[which]+int64(from)*int64(digestLen)); err != nil {
			return false, fperr.New(fperr.BadArchive, "cannot read the key index: %v", err)
		}
		i := sort.Search(n, func(i int) bool { return bytes.Compare(page[i*digestLen:][:digestLen], d[:]) >= 0 })
		switch {
		case i < n && bytes.Equal(page[i*digestLen:][:digestLen], d[:]):
			return true, nil
		case i == 0:
			hi = from
		case i == n:
			lo = from + n
		default:
			return false, nil
		}
		guess = (lo + hi) / 2
	}
	return false, nil
}

// load reads the whole index into memory, for a fold, which extends it.
func (k *keyFile) load() (keyIndex, error) {
	var out keyIndex
	for w := range keySets {
		set := make([]digest, k.n[w])
		r := bufio.NewReaderSize(io.NewSectionReader(k.f, k.at[w], int64(k.n[w])*int64(digestLen)), 64<<10)
		for i := range set {
			if _, err := io.ReadFull(r, set[i][:]); err != nil {
				return keyIndex{}, fperr.New(fperr.BadArchive, "cannot read the key index: %v", err)
			}
		}
		*out.set(w) = set
	}
	return out, nil
}
