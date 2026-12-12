package archive

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"slices"
	"time"
	"unsafe"

	"github.com/mayberuk/recall/internal/atomicfile"
	"github.com/mayberuk/recall/internal/fperr"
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

func recordDigest(e entry) digest {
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

	// from and to bound the parseable timestamps; they are filled only by a
	// scan, because an index read from disk is paired with metadata that already
	// carries them.
	from, to time.Time
}

func (k *keyIndex) holdsRecord(d digest) bool { return inSet(k.records, d) }
func (k *keyIndex) holdsFrame(d digest) bool  { return inSet(k.frames, d) }
func (k *keyIndex) holdsSession(d digest) bool {
	return inSet(k.sessions, d)
}

func inSet(set []digest, d digest) bool {
	_, ok := slices.BinarySearchFunc(set, d, compareDigest)
	return ok
}

func compareDigest(a, b digest) int { return bytes.Compare(a[:], b[:]) }

func (k *keyIndex) add(e entry, frame []byte) {
	k.sessions = append(k.sessions, digestString(e.Session))
	if e.UUID != "" {
		k.records = append(k.records, recordDigest(e))
	} else {
		k.frames = append(k.frames, digestBytes(frame))
	}
	if e.TS == "" {
		return
	}
	if t, err := time.Parse(time.RFC3339, e.TS); err == nil {
		if k.from.IsZero() || t.Before(k.from) {
			k.from = t
		}
		if t.After(k.to) {
			k.to = t
		}
	}
}

// settle sorts and deduplicates every set, so it can be searched and written.
func (k *keyIndex) settle() {
	for _, set := range []*[]digest{&k.records, &k.frames, &k.sessions} {
		slices.SortFunc(*set, compareDigest)
		*set = slices.Compact(*set)
	}
}

func (k *keyIndex) encode() []byte {
	n := len(k.records) + len(k.frames) + len(k.sessions)
	out := make([]byte, 0, len(keysMagic)+3*binary.MaxVarintLen64+16*n)
	out = append(out, keysMagic...)
	for _, set := range [][]digest{k.records, k.frames, k.sessions} {
		out = binary.AppendUvarint(out, uint64(len(set)))
	}
	for _, set := range [][]digest{k.records, k.frames, k.sessions} {
		for _, d := range set {
			out = append(out, d[:]...)
		}
	}
	return out
}

func decodeKeys(b []byte) (keyIndex, bool) {
	if !bytes.HasPrefix(b, []byte(keysMagic)) {
		return keyIndex{}, false
	}
	b = b[len(keysMagic):]
	var counts [3]int
	for i := range counts {
		n, w := binary.Uvarint(b)
		if w <= 0 || n > uint64(len(b))/16 {
			return keyIndex{}, false
		}
		counts[i] = int(n)
		b = b[w:]
	}
	if len(b) != 16*(counts[0]+counts[1]+counts[2]) {
		return keyIndex{}, false
	}
	var k keyIndex
	for i, set := range []*[]digest{&k.records, &k.frames, &k.sessions} {
		*set = make([]digest, counts[i])
		for j := range *set {
			copy((*set)[j][:], b[:16])
			b = b[16:]
		}
	}
	return k, true
}

// loadKeys reads the index and holds it to the metadata's record of it. An index
// that does not match is rebuilt by a scan rather than trusted: dropping a
// record because a stale index claimed it is the silent loss dedup must not
// cause.
func (s *Store) loadKeys(m meta) (keyIndex, bool) {
	if m.Keys == nil || m.Keys.Bytes == 0 {
		return keyIndex{}, false
	}
	data, err := readWhole(s.KeysPath())
	if err != nil || int64(len(data)) != m.Keys.Bytes || checksum(data) != m.Keys.Checksum {
		return keyIndex{}, false
	}
	return decodeKeys(data)
}

func (s *Store) writeKeys(k *keyIndex) (tierState, error) {
	blob := k.encode()
	if err := atomicfile.Write(s.KeysPath(), blob); err != nil {
		return tierState{}, fperr.New(fperr.AtomicWriteFailed, "cannot write the key index: %v", err)
	}
	return tierState{Checksum: checksum(blob), Bytes: int64(len(blob)), Turns: len(k.records)}, nil
}

// scanBase derives the key index from the base tier files themselves. ok is false
// when a tier did not frame cleanly; the turns before the break are still
// indexed, because they are still in the file and still searched.
func (s *Store) scanBase() (keyIndex, bool) {
	var k keyIndex
	clean := true
	for _, tier := range tierFiles {
		data, err := readTierFile(s.TierPath(tier))
		if err != nil {
			clean = clean && isNotExist(err)
			continue
		}
		if !walkFrames(data, func(e *entry, frame []byte) { k.add(*e, frame) }) {
			clean = false
		}
	}
	k.settle()
	return k, clean
}
