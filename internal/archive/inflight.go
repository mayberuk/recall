package archive

import "sync"

// inflightBytes bounds the text read from transcripts and not yet folded in.
// The files are read in parallel and folded in order, so without a bound one
// long transcript at the front lets every other finish and wait in memory
// behind it: the whole store, on a first build.
var inflightBytes = 64 << 20

// batchBytes is how much of one file a worker hands over at a time.
const batchBytes = 1 << 20

// batch is part of one file's turns. The last of a file carries its result.
type batch struct {
	arrivals []arrival
	bytes    int
	done     *readResult
}

// inflight passes batches from many readers to one consumer that takes files in
// order.
type inflight struct {
	mu    sync.Mutex
	moved sync.Cond
	max   int
	bytes int

	// head is the file being consumed. Its reader may always have one batch
	// queued, or a full buffer of later files would hold up the only one that can
	// drain it.
	head  int
	queue [][]batch
	over  bool
}

func newInflight(files, limit int) *inflight {
	f := &inflight{max: limit, queue: make([][]batch, files)}
	f.moved.L = &f.mu
	return f
}

// push hands over a batch of file i, waiting while there is no room for it. It
// reports false once the consumer has stopped.
func (f *inflight) push(i int, b batch) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	for !f.over && f.bytes > 0 && f.bytes+b.bytes > f.max && (i != f.head || len(f.queue[i]) > 0) {
		f.moved.Wait()
	}
	if f.over {
		return false
	}
	f.bytes += b.bytes
	f.queue[i] = append(f.queue[i], b)
	f.moved.Broadcast()
	return true
}

// stop releases every waiting reader.
func (f *inflight) stop() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.over = true
	f.moved.Broadcast()
}

// pop is the next batch of file i, which must not be before one already popped.
func (f *inflight) pop(i int) batch {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.head != i {
		f.head = i
		f.moved.Broadcast()
	}
	for len(f.queue[i]) == 0 {
		f.moved.Wait()
	}
	b := f.queue[i][0]
	f.queue[i][0] = batch{}
	f.queue[i] = f.queue[i][1:]
	return b
}

// release returns a batch's bytes once the consumer is done with it.
func (f *inflight) release(b batch) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.bytes -= b.bytes
	f.moved.Broadcast()
}
