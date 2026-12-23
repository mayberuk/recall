package rank

import (
	"math/bits"
	"slices"
)

// index finds which of one session's hits already hold a key. It is emptied
// between sessions at the cost of the next one's size, where clearing a map
// costs the size of the largest one it ever held.
type index struct{ slots []uint32 }

func (x *index) reset(n int) {
	size := 1 << bits.Len(uint(2*n))
	x.slots = slices.Grow(x.slots[:0], size)[:size]
	clear(x.slots)
}

// find returns the number already filed under the key hash stands for, or files
// v under it. same reports whether a filed number holds that very key.
func (x *index) find(hash uint64, v uint32, same func(uint32) bool) (uint32, bool) {
	mask := uint64(len(x.slots) - 1)
	for i := hash & mask; ; i = (i + 1) & mask {
		switch s := x.slots[i]; {
		case s == 0:
			x.slots[i] = v + 1
			return v, false
		case same(s - 1):
			return s - 1, true
		}
	}
}

// tally counts by number and remembers which it touched: the numbers run to
// thousands and one session uses a handful.
type tally struct {
	n    []int
	used []uint32
}

func (t *tally) add(id uint32, by int) {
	if int(id) >= len(t.n) {
		t.n = append(t.n, make([]int, int(id)+1-len(t.n))...)
	}
	if t.n[id] == 0 {
		t.used = append(t.used, id)
	}
	t.n[id] += by
}

func (t *tally) reset() {
	for _, id := range t.used {
		t.n[id] = 0
	}
	t.used = t.used[:0]
}

// top is the first n of what each offers, in the order compare gives, keeping
// at most a few times n of them at once. Equals stay in the order offered.
func top[T any](n int, compare func(a, b T) int, each func(offer func(T))) []T {
	var best []T
	each(func(v T) {
		if best = append(best, v); len(best)/2-topSlack > n {
			slices.SortStableFunc(best, compare)
			best = best[:n]
		}
	})
	slices.SortStableFunc(best, compare)
	return best[:min(n, len(best))]
}

// topSlack spaces out the sorts when n is small.
const topSlack = 64
