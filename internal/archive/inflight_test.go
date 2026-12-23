package archive

import (
	"math/rand/v2"
	"sync"
	"testing"
	"time"
)

// The bound is what keeps a first build from holding the whole store: files
// behind the one being folded may fill the buffer and then wait.
func TestFilesReadAheadStayWithinTheBound(t *testing.T) {
	const files, limit, most = 40, 1000, 90 // files, bytes, bytes in a batch
	f := newInflight(files, limit)
	want := make([][]int, files)
	rnd := rand.New(rand.NewPCG(2, 2))
	for i := range want {
		for range 1 + rnd.IntN(60) {
			want[i] = append(want[i], 1+rnd.IntN(most))
		}
	}
	var readers sync.WaitGroup
	for w := range 8 {
		readers.Add(1)
		go func() {
			defer readers.Done()
			for i := w; i < files; i += 8 {
				for n, size := range want[i] {
					b := batch{bytes: size}
					if n == len(want[i])-1 {
						b.done = &readResult{}
					}
					if !f.push(i, b) {
						t.Error("push gave up while the consumer was still taking")
						return
					}
				}
			}
		}()
	}
	for i := range files {
		for n := 0; ; n++ {
			b := f.pop(i)
			if n >= len(want[i]) || b.bytes != want[i][n] {
				t.Fatalf("file %d: batch %d is %d bytes, not the one pushed", i, n, b.bytes)
			}
			f.mu.Lock()
			held := f.bytes
			f.mu.Unlock()
			// The file at the front may always queue one batch, and may have done so
			// again since this one was taken.
			if held > limit+2*most {
				t.Fatalf("file %d: %d bytes are held, over the %d allowed", i, held, limit+2*most)
			}
			f.release(b)
			if b.done != nil {
				break
			}
		}
	}
	readers.Wait()
	if f.bytes != 0 {
		t.Errorf("%d bytes are still counted with nothing left to take", f.bytes)
	}
}

// A file longer than the bound is the one the consumer waits for, and still may
// not be read into memory whole while the consumer is busy.
func TestALongFileAtTheFrontWaitsForTheConsumer(t *testing.T) {
	const batches, size, limit = 200, 10, 45
	f := newInflight(1, limit)
	go func() {
		for i := range batches {
			b := batch{bytes: size}
			if i == batches-1 {
				b.done = &readResult{}
			}
			f.push(0, b)
		}
	}()
	taken := 0
	for last := false; !last; taken++ {
		time.Sleep(50 * time.Microsecond)
		f.mu.Lock()
		held := f.bytes
		f.mu.Unlock()
		if held > limit+size {
			t.Fatalf("after %d batches %d bytes are held, over the %d allowed", taken, held, limit+size)
		}
		b := f.pop(0)
		last = b.done != nil
		f.release(b)
	}
	if taken != batches {
		t.Errorf("%d batches came through of %d", taken, batches)
	}
}

func TestStoppingReleasesEveryWaitingReader(t *testing.T) {
	f := newInflight(4, 10)
	f.push(1, batch{bytes: 10})
	gaveUp := make(chan bool, 2)
	for i := range 2 {
		go func() { gaveUp <- !f.push(2+i, batch{bytes: 5}) }()
	}
	select {
	case <-gaveUp:
		t.Fatal("a reader did not wait for room")
	case <-time.After(20 * time.Millisecond):
	}
	f.stop()
	for range 2 {
		select {
		case ok := <-gaveUp:
			if !ok {
				t.Error("a batch was taken after the consumer stopped")
			}
		case <-time.After(5 * time.Second):
			t.Fatal("a reader is still waiting for a consumer that has stopped")
		}
	}
}
