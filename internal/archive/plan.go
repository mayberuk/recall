package archive

import "sort"

// plan cuts one tier into segments: a base block each, except where the tail
// falls inside or after one.
//
// marks is the base blocks to read. The tail's turns are placed among those
// alone, which gives the same order as placing them among all: a block left out
// holds no turn the pass wants.
func (f *tierFile) plan(file int, marks []block) ([]segment, error) {
	if len(f.later) == 0 {
		segs := make([]segment, len(marks))
		for i, m := range marks {
			segs[i] = wholeBlock(file, m)
		}
		return segs, nil
	}
	p := planner{f: f, marks: marks, cur: -1, segs: make([]segment, 0, len(marks)+len(f.later))}
	p.open = segment{file: file}
	tail := blockReader{r: f.tail, marks: f.later}
	p.open.tail.off = f.later[0].off
	var t entry
	for {
		frame, ok := tail.next(&t)
		if !ok {
			break
		}
		if err := p.add(&t, int64(len(frame))); err != nil {
			return nil, f.store.unclean(f.tier)
		}
	}
	if tail.bad || tail.err != nil {
		return nil, f.store.unclean(f.tier)
	}
	p.finish()
	return p.segs, nil
}

func wholeBlock(file int, m block) segment {
	return segment{file: file, base: stretch{off: m.off, end: m.end, turns: m.turns}}
}

// planner places a tail's turns, met in order, among a base's blocks.
//
// It reads a base block only where a tail turn lands: the first frames of a few
// blocks to find it, then that block. New turns are mostly the newest, so that
// is usually the last block alone.
type planner struct {
	f     *tierFile
	marks []block
	segs  []segment

	// cur is the block tail turns are being placed in, -1 before the first.
	// next is the first turn of the block after it, once read.
	cur     int
	next    entry
	hasNext bool

	// within walks cur's own turns; ahead is the one it has reached.
	within   blockReader
	ahead    entry
	aheadLen int64

	// open is the segment being built.
	open segment
}

func (p *planner) first(i int) (entry, error) {
	m := p.marks[i]
	return frameAt(p.f.base, m.off, m.end, frameGuess*4)
}

// add places the next tail turn, n bytes long.
func (p *planner) add(t *entry, n int64) error {
	if err := p.seek(t); err != nil {
		return err
	}
	if p.open.size() >= int64(blockBytes) {
		p.cut()
	}
	for p.aheadLen > 0 {
		c := compare(&p.ahead, t)
		if c > 0 {
			break
		}
		if err := p.step(); err != nil {
			return err
		}
		if c == 0 {
			break
		}
	}
	p.open.tail.end = p.open.tail.off + p.open.tailLen() + n
	p.open.tail.turns++
	return nil
}

// seek makes cur the last block starting at or before t.
func (p *planner) seek(t *entry) error {
	at := p.cur + 1
	if at >= len(p.marks) {
		return nil
	}
	if !p.hasNext {
		var err error
		if p.next, err = p.first(at); err != nil {
			return err
		}
		p.hasNext = true
	}
	if compare(&p.next, t) > 0 {
		return nil
	}
	// Doubling steps, then a binary search between the last two: near blocks are
	// found in a read or two, and the far end in a few tens.
	var err error
	starts := func(i int) bool {
		if err != nil {
			return true
		}
		var e entry
		if e, err = p.first(i); err != nil {
			return true
		}
		return compare(&e, t) > 0
	}
	lo, step := at, 1
	for lo+step < len(p.marks) && !starts(lo+step) {
		lo += step
		step *= 2
	}
	hi := min(lo+step, len(p.marks))
	dest := lo + sort.Search(hi-lo-1, func(i int) bool { return starts(lo + 1 + i) })
	if err != nil {
		return err
	}
	p.leave()
	for i := at; i < dest; i++ {
		p.segs = append(p.segs, wholeBlock(p.open.file, p.marks[i]))
	}
	return p.enter(dest)
}

// leave closes the current block: what of it no tail turn reached, then on.
func (p *planner) leave() {
	if p.cur >= 0 {
		m := p.marks[p.cur]
		p.open.base.turns += p.within.turns
		if p.aheadLen > 0 {
			p.open.base.turns++
		}
		p.open.base.end = m.end
	}
	p.cut()
}

func (p *planner) enter(i int) error {
	p.cur, p.hasNext = i, false
	m := p.marks[i]
	p.open.base = stretch{off: m.off, end: m.off}
	p.within = blockReader{r: p.f.base, marks: p.marks[i : i+1], buf: p.within.buf}
	return p.reach()
}

// reach decodes the following turn of the current block into ahead.
func (p *planner) reach() error {
	frame, ok := p.within.next(&p.ahead)
	if !ok && (p.within.bad || p.within.err != nil) {
		return errUnframed
	}
	p.aheadLen = int64(len(frame))
	return nil
}

// step moves ahead into the open segment.
func (p *planner) step() error {
	p.open.base.end += p.aheadLen
	p.open.base.turns++
	return p.reach()
}

func (p *planner) finish() {
	last := p.cur
	p.leave()
	for i := last + 1; i < len(p.marks); i++ {
		p.segs = append(p.segs, wholeBlock(p.open.file, p.marks[i]))
	}
}

// cut closes the open segment and starts the next where it ended.
func (p *planner) cut() {
	if p.open.base.turns+p.open.tail.turns > 0 {
		p.segs = append(p.segs, p.open)
	}
	b, t := p.open.base.end, p.open.tail.off+p.open.tailLen()
	p.open.base = stretch{off: b, end: b}
	p.open.tail = stretch{off: t, end: t}
}

func (s *segment) tailLen() int64 { return max(s.tail.end-s.tail.off, 0) }

func (s *segment) size() int64 { return s.base.end - s.base.off + s.tailLen() }
