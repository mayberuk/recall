package archive

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"io"
	"os"

	"github.com/mayberuk/recall/internal/atomicfile"
	"github.com/mayberuk/recall/internal/fperr"
	"github.com/mayberuk/recall/internal/schema"
)

// tailCeiling is how large the tail files may grow before an update folds them
// into the base files. Every update rewrites the tail of each tier it touched,
// so this bounds what one call writes; a fold rewrites every base file, which
// measured 5 GB against about 50 MB of new turns a day.
var tailCeiling int64 = 32 << 20

// compactFloor is the base size below which every update folds its new turns
// straight in. Rewriting a small archive costs less than carrying a tail, and
// it keeps a small archive's files exactly those a cold build would write.
var compactFloor int64 = 64 << 20

// walkFrames visits every turn in a tier file with the bytes it was framed in.
// It reports false for a file that does not frame or ends mid-record; the turns
// before the break have still been visited.
func walkFrames(data []byte, fn func(e *entry, frame []byte)) bool {
	f, _, ok := openFrames(data)
	if !ok {
		return false
	}
	var e entry
	for !f.done() {
		lo := f.off
		f.turn(&e.Turn)
		e.Seq = f.num()
		if f.bad {
			return false
		}
		fn(&e, data[lo:f.off])
	}
	return true
}

// compactTier writes the base file for one tier as the sorted merge of what it
// holds and tail, which must already be sorted. The result is byte for byte what
// encodeTier makes of the two sorted together; the difference is that this
// copies the base frames straight from the old file instead of decoding them
// into memory, so a fold costs the tail plus a plan of byte ranges, not the
// archive.
func (s *Store) compactTier(tier schema.Tier, tail []entry) (tierState, error) {
	path := s.TierPath(tier)
	base, err := readTierFile(path)
	if err != nil && !os.IsNotExist(err) {
		return tierState{}, fperr.New(fperr.BadArchive, "cannot read the %s tier: %v", tier, err)
	}

	tailBuf := make([]byte, 0, 64*len(tail))
	tailOff := make([]int, len(tail)+1)
	for i, e := range tail {
		tailOff[i] = len(tailBuf)
		tailBuf = appendEntry(tailBuf, e)
	}
	tailOff[len(tail)] = len(tailBuf)

	type span struct {
		tail   bool
		lo, hi int
	}
	var (
		spans []span
		marks []block
		open  block
		body  int
		kept  int
		prev  []byte
	)
	emit := func(fromTail bool, src []byte, lo, hi int) {
		raw := src[lo:hi]
		if prev != nil && bytes.Equal(prev, raw) {
			return
		}
		if open.turns > 0 && body-open.off >= blockBytes {
			marks = append(marks, open)
			open = block{off: body}
		}
		if n := len(spans); n > 0 && spans[n-1].tail == fromTail && spans[n-1].hi == lo {
			spans[n-1].hi = hi
		} else {
			spans = append(spans, span{tail: fromTail, lo: lo, hi: hi})
		}
		body += hi - lo
		kept++
		open.turns++
		prev = raw
	}

	var f *frames
	if len(base) > 0 {
		if fr, _, ok := openFrames(base); ok {
			f = fr
		}
	}
	var be entry
	var bLo, bHi int
	haveBase := false
	nextBase := func() {
		haveBase = false
		if f == nil || f.done() {
			return
		}
		bLo = f.off
		f.turn(&be.Turn)
		be.Seq = f.num()
		if f.bad {
			f = nil
			return
		}
		bHi = f.off
		haveBase = true
	}

	nextBase()
	j := 0
	for haveBase || j < len(tail) {
		if haveBase && (j == len(tail) || compare(be, tail[j]) <= 0) {
			emit(false, base, bLo, bHi)
			nextBase()
			continue
		}
		emit(true, tailBuf, tailOff[j], tailOff[j+1])
		j++
	}
	if open.turns > 0 {
		marks = append(marks, open)
	}

	header := make([]byte, 0, len(tierMagic)+binary.MaxVarintLen64*(1+2*len(marks)))
	header = append(header, tierMagic...)
	header = binary.AppendUvarint(header, uint64(len(marks)))
	for _, m := range marks {
		header = binary.AppendUvarint(header, uint64(m.off))
		header = binary.AppendUvarint(header, uint64(m.turns))
	}

	sum := sha256.New()
	err = atomicfile.WriteStream(path, func(w io.Writer) error {
		out := io.MultiWriter(w, sum)
		if _, err := out.Write(header); err != nil {
			return err
		}
		for _, sp := range spans {
			src := base
			if sp.tail {
				src = tailBuf
			}
			if _, err := out.Write(src[sp.lo:sp.hi]); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return tierState{}, fperr.New(fperr.AtomicWriteFailed, "cannot write the %s tier: %v", tier, err)
	}
	return tierState{
		Checksum: hex.EncodeToString(sum.Sum(nil)),
		Bytes:    int64(len(header) + body),
		Turns:    kept,
	}, nil
}

// mergeTail interleaves a tier's base turns with its tail into the order one
// sorted file of both would have. seqs are the base turns' sequence numbers,
// which a decoded turn does not carry but the archive's order breaks ties on.
// A tail turn identical to a base turn is dropped, as encodeTier would drop it:
// a reader that opened the tail before a fold and the base after it sees both.
func mergeTail(base []schema.Turn, seqs []int32, tail []entry) []schema.Turn {
	out := make([]schema.Turn, 0, len(base)+len(tail))
	i, j := 0, 0
	for i < len(base) && j < len(tail) {
		c := compare(entry{Turn: base[i], Seq: int(seqs[i])}, tail[j])
		switch {
		case c < 0:
			out = append(out, base[i])
			i++
		case c > 0:
			out = append(out, tail[j].Turn)
			j++
		default:
			out = append(out, base[i])
			i++
			j++
		}
	}
	out = append(out, base[i:]...)
	for ; j < len(tail); j++ {
		out = append(out, tail[j].Turn)
	}
	return out
}

func isNotExist(err error) bool { return os.IsNotExist(err) }
