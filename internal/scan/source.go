package scan

import (
	"os"
	"runtime"
	"strconv"
	"sync"
	"sync/atomic"

	"github.com/mayberuk/recall/internal/schema"
)

// Source is a corpus a search reads in blocks, as many times over as it takes.
// It may be read from several goroutines at once, each with a batch of its own.
type Source interface {
	// Len is how many blocks there are.
	Len() int

	// Size is how many bytes reading block i takes room for, 0 when it takes none.
	Size(i int) int64

	// Read fills dst with block i's turns, which hold until dst is next filled.
	Read(i int, dst *schema.Batch) error

	// Interleaved reports that corpus order runs across blocks. Otherwise the
	// blocks laid end to end are the corpus in order.
	Interleaved() bool

	// Walk visits every turn in corpus order until fn returns false, giving the
	// block and the index within it that Read would return the turn at.
	Walk(fn func(block, index int, t *schema.Turn) bool) error
}

// Slice is turns already in memory as a Source.
func Slice(turns []schema.Turn) Source { return slice(turns) }

type slice []schema.Turn

// RangeFloorEnv overrides how many turns a block of an in-memory corpus holds.
// It exists for a test that drives the built binary rather than calling into
// this package: on a session small enough for a fixture it would otherwise
// compare two single-worker scans and prove nothing about the concurrent path.
const RangeFloorEnv = "RECALL_TURNS_PER_RANGE"

// minShardTurns is how many turns of an in-memory corpus a worker takes at a
// time. Below it the scheduling costs more than the scan saves. Tests in this
// package shrink it directly; nothing else writes it.
var minShardTurns = rangeFloor(os.Getenv(RangeFloorEnv), 2048)

// rangeFloor takes the override only when it parses to a usable count, so a
// misspelt value leaves the measured default in place rather than turning the
// scan sequential behind the caller's back.
func rangeFloor(env string, dflt int) int {
	if n, err := strconv.Atoi(env); err == nil && n > 0 {
		return n
	}
	return dflt
}

func (s slice) Len() int { return (len(s) + minShardTurns - 1) / minShardTurns }

func (s slice) Size(int) int64 { return 0 }

func (s slice) Read(i int, dst *schema.Batch) error {
	lo := i * minShardTurns
	dst.Turns = s[lo:min(lo+minShardTurns, len(s))]
	dst.At = dst.At[:0]
	for j := range dst.Turns {
		dst.At = append(dst.At, int64(lo+j))
	}
	return nil
}

func (s slice) Interleaved() bool { return false }

func (s slice) Walk(fn func(block, index int, t *schema.Turn) bool) error {
	for i := range s {
		if !fn(i/minShardTurns, i%minShardTurns, &s[i]) {
			break
		}
	}
	return nil
}

// maxWorkers caps a pass over the corpus. Each worker holds a block and its
// folded copy, and past this many the memory grows and the time does not: over
// a 661 MB tier 4 workers took 91 ms and 24 MB, 8 took 53 ms and 39 MB, 12 took
// 42 ms and 47 MB, and 32 took 39 ms and 106 MB.
const maxWorkers = 12

func workersFor(blocks int) int { return min(runtime.GOMAXPROCS(0), maxWorkers, blocks) }

// largeBlock is the size past which blocks are read one at a time, into memory
// the workers share. A block holds whole turns, so a long message makes a long
// block, and every worker would otherwise keep room for the longest it had met:
// over an archive with messages of 5.8 MB, twelve of them held 135 MB.
const largeBlock = 1 << 20

// buffers is what reading and folding one block takes, to be used again.
type buffers struct {
	batch  schema.Batch
	folded []byte
}

// memory is what passes over a corpus reuse: a set of buffers for each worker,
// and one for the large blocks.
type memory struct {
	own []*buffers

	mu    sync.Mutex
	large buffers
}

// lend calls use with the buffers for a block of the given size.
func (m *memory) lend(w int, size int64, use func(b *buffers) error) error {
	if size <= largeBlock {
		return use(m.own[w])
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return use(&m.large)
}

// Over reads the blocks pick accepts, or all of them, on several goroutines, and
// returns what start made for each. The turns visit gets hold only until it
// returns, so whatever it keeps of one it copies.
//
// Which worker reads which block is a matter of scheduling, so visit may keep
// only what does not depend on it: sums, or results labelled with their block.
func Over[T any](src Source, pick func(i int) bool, start func() T, visit func(w T, i int, turns []schema.Turn)) ([]T, error) {
	return overBlocks(src, &memory{}, pick, start, func(w T, i int, b *buffers) { visit(w, i, b.batch.Turns) })
}

// overBlocks is Over with the workers' memory in the caller's hands, so that one
// pass after another can use the same.
func overBlocks[T any](src Source, mem *memory, pick func(i int) bool, start func() T, visit func(w T, i int, b *buffers)) ([]T, error) {
	n := src.Len()
	workers := workersFor(n)
	for len(mem.own) < workers {
		mem.own = append(mem.own, &buffers{})
	}
	out := make([]T, workers)
	for w := range out {
		out[w] = start()
	}
	var next atomic.Int64
	var fail failure
	fail.before.Store(int64(n))
	work := func(w int) {
		for {
			i := int(next.Add(1)) - 1
			if i >= int(fail.before.Load()) {
				return
			}
			if pick != nil && !pick(i) {
				continue
			}
			err := mem.lend(w, src.Size(i), func(b *buffers) error {
				if err := src.Read(i, &b.batch); err != nil {
					return err
				}
				visit(out[w], i, b)
				return nil
			})
			if err != nil {
				fail.at(i, err)
				return
			}
		}
	}
	// A corpus of one block runs on the caller's goroutine and pays for none of
	// this.
	if workers == 1 {
		work(0)
	} else {
		var wg sync.WaitGroup
		for w := range workers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				work(w)
			}()
		}
		wg.Wait()
	}
	if fail.err != nil {
		return nil, fail.err
	}
	return out, nil
}

// failure is the lowest block that could not be read, which is the one a single
// worker would have stopped at. Blocks are handed out in order, so every one
// below it has been taken and will be tried.
type failure struct {
	mu     sync.Mutex
	before atomic.Int64
	err    error
}

func (f *failure) at(block int, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if int64(block) < f.before.Load() {
		f.before.Store(int64(block))
		f.err = err
	}
}
