package hit

import (
	"encoding/binary"
	"encoding/hex"
	"hash/maphash"
	"strings"
	"sync"
	"time"

	"github.com/mayberuk/recall/internal/schema"
)

// names numbers the strings many turns share.
type names struct {
	mu   sync.Mutex
	ids  map[string]uint32
	list []string
}

func (n *names) id(s string) (uint32, string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if id, ok := n.ids[s]; ok {
		return id, n.list[id]
	}
	if n.ids == nil {
		n.ids = map[string]uint32{}
	}
	// A copy, because s points into a buffer about to be reused.
	s = strings.Clone(s)
	id := uint32(len(n.list))
	n.ids[s] = id
	n.list = append(n.list, s)
	return id, s
}

type voice struct {
	author schema.Author
	tier   schema.Tier
	// subagent is here and not in Record, which stays 80 bytes: an agent's
	// message can also come into the main session.
	subagent bool
}

type voices struct {
	mu   sync.Mutex
	list []voice
}

func (v *voices) id(author schema.Author, tier schema.Tier, subagent bool) uint32 {
	v.mu.Lock()
	defer v.mu.Unlock()
	for i, have := range v.list {
		if have.author == author && have.tier == tier && have.subagent == subagent {
			return uint32(i)
		}
	}
	v.list = append(v.list, voice{
		author: schema.Author(strings.Clone(string(author))), tier: schema.Tier(strings.Clone(string(tier))),
		subagent: subagent,
	})
	return uint32(len(v.list) - 1)
}

// Interner is one goroutine's way into a set's names: it remembers what it has
// asked, so the shared table is locked once per name and not once per turn.
type Interner struct {
	set *Set
	ids map[string]known

	session, repo, branch recent

	author   schema.Author
	tier     schema.Tier
	subagent bool
	voice    uint32
	spoken   bool
}

// known is a name's number and the set's own copy of it.
type known struct {
	id uint32
	s  string
}

// recent is the last name asked for in one field: neighbouring turns share it.
type recent struct {
	known
	ok bool
}

// NewInterner returns an interner for one goroutine.
func (s *Set) NewInterner() *Interner { return &Interner{set: s, ids: map[string]known{}} }

func (in *Interner) name(s string) known {
	k, ok := in.ids[s]
	if !ok {
		k.id, k.s = in.set.names.id(s)
		in.ids[k.s] = k
	}
	return k
}

func (in *Interner) field(last *recent, s string) uint32 {
	if !last.ok || last.s != s {
		*last = recent{known: in.name(s), ok: true}
	}
	return last.id
}

func (in *Interner) pack(r *Record, t *schema.Turn, at int64, m Match) {
	*r = Record{
		At:      at,
		Text:    maphash.String(in.set.seed, t.Text),
		Session: in.field(&in.session, t.Session),
		Repo:    in.field(&in.repo, t.Repo),
		Branch:  in.field(&in.branch, t.Branch),
		Voice:   in.voiceOf(t.Author, t.Tier, t.Agent != ""),
		TextLen: uint32(len(t.Text)),
		Offset:  uint32(m.Offset),
		Length:  uint32(m.Length),
		Count:   uint32(m.Count),
		First:   uint32(m.First),
		Terms:   uint16(min(m.Terms, 1<<16-1)),
	}
	r.SetKind(m.Kind)
	if m.SearchOnly {
		r.flags |= searchOnly
	}
	if !packUUID(&r.id, t.UUID) {
		r.flags |= namedID
		r.id = [16]byte{}
		binary.BigEndian.PutUint32(r.id[:], in.name(t.UUID).id)
	}
	ms, ok := packStamp(t.TS)
	if !ok {
		r.flags |= namedStamp
		ms = int64(in.name(t.TS).id)
	}
	r.stamp = ms
}

func (in *Interner) voiceOf(a schema.Author, t schema.Tier, subagent bool) uint32 {
	if in.spoken && in.author == a && in.tier == t && in.subagent == subagent {
		return in.voice
	}
	in.voice, in.spoken, in.subagent = in.set.voices.id(a, t, subagent), true, subagent
	in.author, in.tier = schema.Author(strings.Clone(string(a))), schema.Tier(strings.Clone(string(t)))
	return in.voice
}

func nameOf(id [16]byte) uint32 { return binary.BigEndian.Uint32(id[:]) }

const uuidLen = 36

// packUUID packs a canonical lower-case uuid. Anything else is refused, however
// near: the packed form must give back the exact string, and must sort as it.
func packUUID(dst *[16]byte, s string) bool {
	if len(s) != uuidLen || s[8] != '-' || s[13] != '-' || s[18] != '-' || s[23] != '-' {
		return false
	}
	n := 0
	for i := 0; i < uuidLen; i++ {
		c := s[i]
		switch {
		case c == '-' && (i == 8 || i == 13 || i == 18 || i == 23):
			continue
		case c >= '0' && c <= '9':
			c -= '0'
		case c >= 'a' && c <= 'f':
			c -= 'a' - 10
		default:
			return false
		}
		if n%2 == 0 {
			dst[n/2] = c << 4
		} else {
			dst[n/2] |= c
		}
		n++
	}
	return n == 32
}

func appendUUID(dst []byte, id [16]byte) []byte {
	from := 0
	for _, to := range [...]int{4, 6, 8, 10, 16} {
		if from > 0 {
			dst = append(dst, '-')
		}
		dst = hex.AppendEncode(dst, id[from:to])
		from = to
	}
	return dst
}

const milliLayout = "2006-01-02T15:04:05.000Z"

// packStamp packs a UTC timestamp written to the millisecond, the form both
// agents write. Anything else is refused, because the text itself is compared.
func packStamp(s string) (int64, bool) {
	if len(s) != len(milliLayout) {
		return 0, false
	}
	for i := 0; i < len(s); i++ {
		switch c := milliLayout[i]; c {
		case '-', 'T', ':', '.', 'Z':
			if s[i] != c {
				return 0, false
			}
		default:
			if s[i] < '0' || s[i] > '9' {
				return 0, false
			}
		}
	}
	num := func(lo, hi int) int {
		n := 0
		for _, c := range []byte(s[lo:hi]) {
			n = n*10 + int(c-'0')
		}
		return n
	}
	year, month, day := num(0, 4), time.Month(num(5, 7)), num(8, 10)
	hour, minute, sec, ms := num(11, 13), num(14, 16), num(17, 19), num(20, 23)
	t := time.Date(year, month, day, hour, minute, sec, ms*int(time.Millisecond), time.UTC)
	// Date carries an impossible field into the next, where a parse refuses it.
	if t.Month() != month || t.Day() != day || t.Hour() != hour || t.Minute() != minute || t.Second() != sec {
		return 0, false
	}
	return t.UnixMilli(), true
}
