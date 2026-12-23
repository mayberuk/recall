package archive

import (
	"bufio"
	"os"

	"github.com/mayberuk/recall/internal/fperr"
	"github.com/mayberuk/recall/internal/schema"
)

// spillBytes is how much new text an update holds before it sorts what it has
// and writes it out. An everyday update never reaches it. A first build of a
// 1.3 GB archive makes about twenty runs, which merge in one pass at a block
// each. Tests shrink it to reach the merge; nothing else writes it.
var spillBytes = 64 << 20

// entryOverhead is what an entry costs in memory beyond its text: the struct
// and the short strings it points at.
const entryOverhead = 400

// gathered is the new turns of one update, per tier file, in memory up to
// spillBytes and in sorted runs on disk past it.
type gathered struct {
	dir   string
	held  map[schema.Tier][]entry
	bytes int
	file  *os.File
	left  bool
	off   int64
	runs  map[schema.Tier][][]block
}

func newGathered(dir string) *gathered {
	return &gathered{dir: dir, held: map[schema.Tier][]entry{}, runs: map[schema.Tier][][]block{}}
}

func (g *gathered) add(e entry) error {
	tier := fileFor(e.Tier)
	g.held[tier] = append(g.held[tier], e)
	g.bytes += len(e.Text) + entryOverhead
	if g.bytes < spillBytes {
		return nil
	}
	return g.spill()
}

func (g *gathered) spill() error {
	if g.file == nil {
		// Beside the archive, which has to have the room anyway, and not in the
		// system's temporary directory, which on many machines is memory.
		f, err := os.CreateTemp(g.dir, ".recall-spill-*")
		if err != nil {
			return fperr.New(fperr.AtomicWriteFailed, "cannot create a spill file in %s: %v", g.dir, err)
		}
		g.file = f
		// Unlinked while open, so a killed run leaves nothing behind. Where the
		// platform refuses that, close removes it.
		g.left = os.Remove(f.Name()) != nil
	}
	w := bufio.NewWriterSize(g.file, blockBytes)
	for _, tier := range tierFiles {
		list := g.held[tier]
		if len(list) == 0 {
			continue
		}
		sortEntries(list)
		var l layout
		in := listStream{list: list}
		var e entry
		for frame, ok := in.next(&e); ok; frame, ok = in.next(&e) {
			l.add(len(frame))
			if _, err := w.Write(frame); err != nil {
				return g.failed(err)
			}
		}
		l.close()
		for i := range l.marks {
			l.marks[i].off += g.off
			l.marks[i].end = g.off + l.body
			if i > 0 {
				l.marks[i-1].end = l.marks[i].off
			}
		}
		g.off += l.body
		g.runs[tier] = append(g.runs[tier], l.marks)
		clear(list)
		g.held[tier] = list[:0]
	}
	g.bytes = 0
	if err := w.Flush(); err != nil {
		return g.failed(err)
	}
	return nil
}

func (g *gathered) failed(err error) error {
	return fperr.New(fperr.AtomicWriteFailed, "cannot write the spill file in %s: %v", g.dir, err)
}

// settle sorts what is still in memory, after which streams may be asked for.
func (g *gathered) settle() {
	for _, list := range g.held {
		sortEntries(list)
	}
}

func (g *gathered) empty(tier schema.Tier) bool {
	return len(g.held[tier]) == 0 && len(g.runs[tier]) == 0
}

// streams is one tier's new turns from the start, as often as it is asked.
func (g *gathered) streams(tier schema.Tier) []stream {
	var out []stream
	for _, marks := range g.runs[tier] {
		out = append(out, &blockReader{r: g.file, marks: marks})
	}
	if len(g.held[tier]) > 0 {
		out = append(out, &listStream{list: g.held[tier]})
	}
	return out
}

func (g *gathered) close() {
	if g.file == nil {
		return
	}
	_ = g.file.Close()
	if g.left {
		_ = os.Remove(g.file.Name())
	}
}
