package soak_test

import (
	"math/rand/v2"
	"testing"
)

func TestShuffleBagCompleteCoveragePerCycle(t *testing.T) {
	t.Parallel()
	const n = 19
	bag := newShuffleBag(rand.New(rand.NewPCG(42, 99)), n)

	for cycle := range 3 {
		seen := make([]int, n)
		for range n {
			v := bag.Next()
			if v < 0 || v >= n {
				t.Fatalf("cycle %d: draw %d out of [0,%d)", cycle, v, n)
			}
			seen[v]++
		}
		for i, c := range seen {
			if c != 1 {
				t.Fatalf("cycle %d: value %d drawn %d times, want 1", cycle, i, c)
			}
		}
	}
}

func TestShuffleBagDeterministicFromSeed(t *testing.T) {
	t.Parallel()
	b1 := newShuffleBag(rand.New(rand.NewPCG(1234, 5678)), 7)
	b2 := newShuffleBag(rand.New(rand.NewPCG(1234, 5678)), 7)
	for i := range 50 {
		if v1, v2 := b1.Next(), b2.Next(); v1 != v2 {
			t.Fatalf("step %d: non-deterministic draw %d != %d", i, v1, v2)
		}
	}
}

func TestShuffleBagRequeueGuaranteesEventualHitWithoutImmediateRepeat(t *testing.T) {
	t.Parallel()
	const n = 19
	bag := newShuffleBag(rand.New(rand.NewPCG(7, 13)), n)

	// Simulate item 11 failing its precondition the first 2 times it is drawn.
	const gated = 11
	requeued := 0
	executed := make([]int, n)
	prev := -1
	for step := range 2*n + 2 {
		v := bag.Next()
		if v == gated && requeued < 2 {
			if prev == gated {
				t.Fatalf("step %d: requeued item %d repeated immediately", step, gated)
			}
			requeued++
			bag.Requeue(v)
			prev = v
			continue
		}
		executed[v]++
		prev = v
	}
	if requeued != 2 {
		t.Fatalf("expected 2 requeues of %d, got %d", gated, requeued)
	}
	if executed[gated] < 1 {
		t.Fatalf("expected requeued item %d to eventually execute after requeues, got %d", gated, executed[gated])
	}
}
