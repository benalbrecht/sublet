package soak_test

import (
	"math/rand/v2"
	"slices"
)

// shuffleBag draws integers in [0, n) without replacement in seeded random order,
// refilling and reshuffling once exhausted. Requeue returns an unexecuted draw
// (e.g. when a nemesis precondition is not yet satisfied in the current batch)
// to a random remaining slot so coverage-gated features cannot be starved by
// unlucky random sampling in shorter soak profiles.
type shuffleBag struct {
	n   int
	rng *rand.Rand
	buf []int
}

func newShuffleBag(rng *rand.Rand, n int) *shuffleBag {
	return &shuffleBag{n: n, rng: rng}
}

func (b *shuffleBag) Next() int {
	if len(b.buf) == 0 {
		b.buf = b.rng.Perm(b.n)
	}
	last := len(b.buf) - 1
	v := b.buf[last]
	b.buf = b.buf[:last]
	return v
}

// Requeue puts v back into the remaining cycle if not already present, choosing
// a position strictly below the next draw so at least one other item runs before
// retrying v. When the current cycle is already empty, it starts a fresh shuffled
// cycle (which includes v).
func (b *shuffleBag) Requeue(v int) {
	if v < 0 || v >= b.n {
		return
	}
	if len(b.buf) == 0 {
		b.buf = b.rng.Perm(b.n)
		return
	}
	if slices.Contains(b.buf, v) {
		return
	}
	idx := b.rng.IntN(len(b.buf))
	b.buf = append(b.buf, 0)
	copy(b.buf[idx+1:], b.buf[idx:])
	b.buf[idx] = v
}
