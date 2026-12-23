package strip

import (
	"hash/maphash"

	"github.com/mayberuk/recall/internal/jsonl"
	"github.com/mayberuk/recall/internal/schema"
)

// requestRecord is the type Claude Code writes a copy of each API request
// message under. Nearly all of its text is already in the transcript, under the
// record the message was first written as; what is not is what was injected on
// the way out, chiefly reminders.
const requestRecord = "api-request-blob"

// repeatWindow is how far back in the transcript a request's block is looked for.
// Over 586 MB of such text, 61% repeats something earlier in its file, and 93%
// of that within this distance. It is a distance and not the whole file so that
// a transcript read as it grows, which starts each time by looking back this
// far, decodes as one read in a single pass does.
const repeatWindow = 1 << 20

// block is one piece of a record's text: its session, the tier it belongs to and
// a fingerprint.
type block struct {
	session, text uint64
	size          int
	tier          uint8
}

var blockSeed = maphash.MakeSeed()

// recentBlocks is where in the file each block was last seen, kept for a little
// more than repeatWindow.
type recentBlocks struct {
	at    map[block]int64
	sweep int
}

func (r *recentBlocks) has(b block, now int64) bool {
	at, ok := r.at[b]
	return ok && now-at <= repeatWindow
}

func (r *recentBlocks) note(b block, now int64) {
	if r.at == nil {
		r.at = map[block]int64{}
	}
	r.at[b] = now
	if len(r.at) < r.sweep {
		return
	}
	for b, at := range r.at {
		if now-at > repeatWindow {
			delete(r.at, b)
		}
	}
	r.sweep = max(1024, 2*len(r.at))
}

// trim takes the blocks of a request record that earlier records hold out of p,
// and notes every block of the record as held from here on. It reports whether
// it took any.
func (r *recentBlocks) trim(p *parts, role string, h jsonl.Header, offset int64) bool {
	session := maphash.String(blockSeed, h.SessionID)
	took := false
	// A record that is a typed command is archived as that command alone, so
	// nothing else in it may be counted as held.
	_, command := p.command(role, h)
	var met []block
	for tier, blocks := range []*[]string{&p.conv, &p.inv, &p.res} {
		var kept []string
		for _, text := range *blocks {
			b := block{session: session, text: maphash.String(blockSeed, text), size: len(text), tier: uint8(tier)}
			if !r.has(b, offset) {
				kept = append(kept, text)
			}
			if _, typed := commandLine(text); !command || tier > 0 || typed {
				met = append(met, b)
			}
		}
		if h.Type == requestRecord && len(kept) < len(*blocks) {
			*blocks, took = kept, true
		}
	}
	for _, b := range met {
		r.note(b, offset)
	}
	return took
}

// claudeCodeDecoder decodes one transcript. It leaves out of a request record
// the blocks that transcript already holds, so what it makes of a record depends
// on the records just before it.
type claudeCodeDecoder struct {
	stripper *Stripper
	recent   recentBlocks
	whole    []schema.Turn
}

func (d *claudeCodeDecoder) Turns(rec jsonl.Record) ([]schema.Turn, bool) {
	turns, whole := d.stripper.strip(rec, &d.recent)
	d.whole = whole
	return turns, len(turns) > 0
}

// Lookback is how many bytes before a record the decoder must have been shown.
func (d *claudeCodeDecoder) Lookback() int64 { return repeatWindow }

// Remember shows the decoder a record that is not to be decoded again.
func (d *claudeCodeDecoder) Remember(rec jsonl.Record) {
	h := rec.Header()
	role := role(rec, h)
	if role == "" {
		return
	}
	var p parts
	p.gather(rec)
	d.recent.trim(&p, role, h, rec.Offset)
}

// Whole is the last record's turns as they were before anything was left out,
// nil when nothing was.
func (d *claudeCodeDecoder) Whole() []schema.Turn { return d.whole }
