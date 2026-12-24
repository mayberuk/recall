package archive

import (
	"bytes"
	"encoding/binary"
	"io"
	"math"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/mayberuk/recall/internal/fperr"
	"github.com/mayberuk/recall/internal/schema"
)

// mender reads every whole turn a damaged tier file still holds. Archived turns
// may have no other copy, so it goes by the turns themselves and not by the
// block table, which may be what is damaged.
type mender struct {
	r    io.ReaderAt
	size int64

	// buf is the file from off on, as far as it has been needed.
	buf []byte
	off int64

	// at is where in buf the next turn is looked for. due says one must start
	// right there, because a whole one ended there. head is where in the file one
	// would start by the block table, if that is to be believed.
	at   int
	due  bool
	head int64

	err error
}

// oldMagic heads a file of the format before this one: the same turns, right
// after it, with no block table.
const oldMagic = "recall-turns-2\n"

// mendWindow is how much of the file is read at a time. A turn longer than that
// takes as much as it needs.
const mendWindow = 256 << 10

// mender starts at the top of the file, not where the block table ends: a table
// with its count damaged can read on into the first turn and still look right.
func (fr *framed) mender() *mender {
	m := &mender{r: fr.file, size: fr.size, head: int64(len(fr.head))}
	if m.have(int64(len(oldMagic))) && string(m.buf[:len(oldMagic)]) == oldMagic {
		m.head = int64(len(oldMagic))
	}
	return m
}

// salvage is the turns that can be read from the file: all of them when it is
// sound, and otherwise what a mender finds.
func (fr *framed) salvage() (in stream, sound bool, err error) {
	r := fr.reader()
	var e entry
	garbled := false
	for _, ok := r.next(&e); ok; _, ok = r.next(&e) {
		garbled = garbled || !printable(e.Session) || !printable(e.UUID) || !printable(e.TS)
	}
	if r.err != nil {
		return nil, false, r.err
	}
	sound = fr.file == nil || (fr.framed && !r.bad && !garbled)
	return fr.turns(!sound), sound, nil
}

// turns is the file's turns from the start, as often as it is asked.
func (fr *framed) turns(torn bool) stream {
	if torn {
		return fr.mender()
	}
	return fr.reader()
}

func (m *mender) fault() error { return m.err }

func (m *mender) next(e *entry) ([]byte, bool) {
	for m.err == nil && m.off+int64(m.at) < m.size {
		m.slide()
		end, past, ok := m.turn(m.at, m.due || (m.head > 0 && m.off+int64(m.at) == m.head))
		if !ok {
			m.at, m.due = m.at+1, false
			continue
		}
		follows := m.off+int64(end) == m.size
		if !follows {
			_, _, follows = m.turn(end, true)
		}
		if in, ok := m.inside(past, end, follows); ok {
			m.at, m.due = in, false
			continue
		}
		if m.err != nil {
			break
		}
		frame := m.buf[m.at:end]
		m.at, m.due = end, true
		f := frames{b: frame}
		if f.entry(e) {
			return frame, true
		}
	}
	return nil, false
}

// slide drops what has been read once it is half of what is held. Going by the
// window alone would copy the rest of a long buffer over and over: a damaged
// length can make it as long as the file.
func (m *mender) slide() {
	if m.at < max(mendWindow, len(m.buf)/2) {
		return
	}
	m.buf = m.buf[:copy(m.buf, m.buf[m.at:])]
	m.off += int64(m.at)
	m.at = 0
}

// inside looks for the turns a damaged length made part of the text before them,
// in what a turn holds from past to end, and returns where the first starts.
//
// Such a length mostly ends the turn where no other starts, and then any turn
// inside it tells. When it happens to end where one does, whole turns have to
// fill it to its very end.
func (m *mender) inside(past, end int, follows bool) (int, bool) {
	// Spares every sound turn the search below.
	if follows && !slices.ContainsFunc(tierFiles[:], func(t schema.Tier) bool {
		return bytes.Contains(m.buf[past:end], appendStr(nil, string(t)))
	}) {
		return 0, false
	}
	for from := past; from < end && m.err == nil; from++ {
		at, _, ok := m.turn(from, false)
		for ok && follows && at < end {
			at, _, ok = m.turn(at, true)
		}
		if ok && (!follows || at == end) {
			return from, true
		}
	}
	return 0, false
}

// have reads on until buf holds n bytes, and reports false when the file ends
// before that.
func (m *mender) have(n int64) bool {
	left := m.size - m.off
	if n <= int64(len(m.buf)) || n > left || m.err != nil {
		return n <= int64(len(m.buf))
	}
	was := len(m.buf)
	to := int(min(max(n, int64(was)+mendWindow), left))
	if to > cap(m.buf) {
		m.buf = append(make([]byte, 0, to+to/8), m.buf...)
	}
	m.buf = m.buf[:to]
	if _, err := io.ReadFull(io.NewSectionReader(m.r, m.off+int64(was), int64(to-was)), m.buf[was:]); err != nil {
		m.buf = m.buf[:was]
		m.err = fperr.New(fperr.BadArchive, "cannot read a damaged tier file: %v", err)
		return false
	}
	return true
}

// turn reports whether what starts at p reads as a turn, where that ends, and
// where its tier does, which is past everything that is checked.
//
// Text read as lengths frames into nonsense, so the short fields have to look
// right before the long one is believed. One found by searching must carry ids
// made of what ids are made of, or the length before one passes for part of it,
// a time that is one, and a tier and an author this build knows. One that is due
// may carry another tier, if it is a word and the time beside it is one: nonsense
// has the lengths of printable characters, 32 and up, or lands on another field.
func (m *mender) turn(p int, due bool) (end, past int, ok bool) {
	const tier, author, fields = 3, 4, 10
	var short [tier][]byte
	for i := range fields + 1 {
		m.have(min(int64(p)+binary.MaxVarintLen64, m.size-m.off))
		if p >= len(m.buf) {
			return 0, 0, false
		}
		n, w := binary.Uvarint(m.buf[p:])
		// recall writes every number as short as it goes, so a longer one is damage.
		if w <= 0 || n > math.MaxInt || (w > 1 && m.buf[p+w-1] == 0) {
			return 0, 0, false
		}
		p += w
		if i == fields {
			break
		}
		if n > uint64(m.size) || (i <= tier && n > 1<<10) || !m.have(int64(p)+int64(n)) {
			return 0, 0, false
		}
		field := m.buf[p : p+int(n)]
		p += int(n)
		switch {
		case i < tier:
			short[i] = field
		case i == tier:
			past = p
			t := schema.Tier(field)
			if fileFor(t) != t && !(due && word(string(t)) && dated(string(short[tier-1]))) {
				return 0, 0, false
			}
			// Last, because a search asks this of every byte it passes.
			for _, f := range short {
				if bytes.ContainsFunc(f, unicode.IsControl) || (!due && !plain(f)) {
					return 0, 0, false
				}
			}
			if !due && !dated(string(short[tier-1])) {
				return 0, 0, false
			}
		case i == author:
			if !due && !slices.Contains(authors, schema.Author(field)) {
				return 0, 0, false
			}
		}
	}
	return p, past, true
}

var authors = []schema.Author{
	schema.AuthorHuman, schema.AuthorAssistant, schema.AuthorAgent, schema.AuthorSystem, schema.AuthorUnknown,
}

func printable(s string) bool { return !strings.ContainsFunc(s, unicode.IsControl) }

// plain is whether b could be a session, a uuid or a time.
func plain(b []byte) bool {
	return !bytes.ContainsFunc(b, func(r rune) bool {
		return (r < '0' || r > '9') && (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') && !strings.ContainsRune("-_.:+", r)
	})
}

func word(s string) bool {
	return s != "" && len(s) < 32 && !strings.ContainsFunc(s, func(r rune) bool {
		return (r < 'a' || r > 'z') && r != '-' && r != '_'
	})
}

func dated(ts string) bool {
	_, err := time.Parse(time.RFC3339, ts)
	return ts == "" || err == nil
}
