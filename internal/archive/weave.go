package archive

import (
	"crypto/sha256"
	"encoding/hex"
	"io"
	"slices"

	"github.com/mayberuk/recall/internal/atomicfile"
	"github.com/mayberuk/recall/internal/fperr"
)

// stream is sorted entries one at a time, with the bytes each is framed in.
// What next returns may be overwritten by the call after it. No stream holds
// two identical entries in a row: every file was written with them dropped.
type stream interface {
	next(e *entry) (frame []byte, ok bool)
	fault() error
}

func (b *blockReader) fault() error {
	if b.err == nil && b.bad {
		return errUnframed
	}
	return b.err
}

// without is a stream less the entries drop accepts.
type without struct {
	stream
	drop func(e *entry, frame []byte) bool
}

func (w without) next(e *entry) ([]byte, bool) {
	for {
		frame, ok := w.stream.next(e)
		if !ok || !w.drop(e, frame) {
			return frame, ok
		}
	}
}

// listStream is a sorted slice as a stream.
type listStream struct {
	list  []entry
	frame []byte
	i     int
}

func (l *listStream) next(e *entry) ([]byte, bool) {
	for l.i > 0 && l.i < len(l.list) && compare(&l.list[l.i], &l.list[l.i-1]) == 0 {
		l.i++
	}
	if l.i == len(l.list) {
		return nil, false
	}
	*e = l.list[l.i]
	l.i++
	l.frame = appendEntry(l.frame[:0], e)
	return l.frame, true
}

func (l *listStream) fault() error { return nil }

// lane is one stream and the entry at its front.
type lane struct {
	stream
	e     entry
	frame []byte
	n     int
}

func (l *lane) advance() (bool, error) {
	var ok bool
	l.frame, ok = l.next(&l.e)
	if !ok {
		return false, l.fault()
	}
	return true, nil
}

// weave merges streams into the archive's order and hands each entry to emit,
// with the index of the stream it came from. An entry several streams hold is
// emitted once, from the first of them. Every front is in memory at once, which
// is what lets it be compared rather than remembered.
func weave(streams []stream, emit func(e *entry, frame []byte, from int) error) error {
	lanes := make([]*lane, 0, len(streams))
	for i, s := range streams {
		l := &lane{stream: s, n: i}
		ok, err := l.advance()
		if err != nil {
			return err
		}
		if ok {
			lanes = append(lanes, l)
			sift(lanes, len(lanes)-1)
		}
	}
	for len(lanes) > 0 {
		low := lanes[0]
		if err := emit(&low.e, low.frame, low.n); err != nil {
			return err
		}
		lanes[0] = lanes[len(lanes)-1]
		lanes = lanes[:len(lanes)-1]
		sink(lanes, 0)
		for len(lanes) > 0 && compare(&lanes[0].e, &low.e) == 0 {
			ok, err := lanes[0].advance()
			if err != nil {
				return err
			}
			if !ok {
				lanes[0] = lanes[len(lanes)-1]
				lanes = lanes[:len(lanes)-1]
			}
			sink(lanes, 0)
		}
		ok, err := low.advance()
		if err != nil {
			return err
		}
		if ok {
			lanes = append(lanes, low)
			sift(lanes, len(lanes)-1)
		}
	}
	return nil
}

func before(a, b *lane) bool {
	c := compare(&a.e, &b.e)
	return c < 0 || (c == 0 && a.n < b.n)
}

func sift(h []*lane, i int) {
	for i > 0 {
		up := (i - 1) / 2
		if !before(h[i], h[up]) {
			return
		}
		h[i], h[up] = h[up], h[i]
		i = up
	}
}

func sink(h []*lane, i int) {
	for {
		c := 2*i + 1
		if c >= len(h) {
			return
		}
		if c+1 < len(h) && before(h[c+1], h[c]) {
			c++
		}
		if !before(h[c], h[i]) {
			return
		}
		h[i], h[c] = h[c], h[i]
		i = c
	}
}

// measure is the first of a write's two passes: where the blocks fall and how
// long the file will be. met, when set, is shown every entry.
func measure(streams []stream, met func(e *entry, frame []byte, from int)) (*layout, error) {
	var l layout
	err := weave(streams, func(e *entry, frame []byte, from int) error {
		l.add(len(frame))
		if met != nil {
			met(e, frame, from)
		}
		return nil
	})
	l.close()
	return &l, err
}

func (l *layout) size() int64 { return int64(len(l.header())) + l.body }

// write is the second pass: the same streams again, behind the header the first
// pass settled. The result is byte for byte what encoding every entry in one
// sorted slice would give. release is called once the streams are read and
// before path is replaced: some platforms refuse to replace an open file.
func (l *layout) write(path string, streams []stream, release func()) (tierState, error) {
	sum := sha256.New()
	head := l.header()
	kept, body := 0, int64(0)
	err := atomicfile.WriteStream(path, func(w io.Writer) error {
		out := io.MultiWriter(w, sum)
		if _, err := out.Write(head); err != nil {
			return err
		}
		err := weave(streams, func(_ *entry, frame []byte, _ int) error {
			kept++
			body += int64(len(frame))
			_, err := out.Write(frame)
			return err
		})
		if err == nil && (kept != l.kept || body != l.body) {
			// The header is already written, so a pass that saw different entries
			// would leave a block table that lies about the body under it.
			err = fperr.New(fperr.Internal, "the archive changed between the two passes that write it")
		}
		release()
		return err
	})
	if err != nil {
		return tierState{}, err
	}
	return tierState{Checksum: hex.EncodeToString(sum.Sum(nil)), Bytes: int64(len(head)) + body, Turns: kept}, nil
}

func sortEntries(list []entry) {
	slices.SortFunc(list, func(a, b entry) int { return compare(&a, &b) })
}
