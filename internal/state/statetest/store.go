// Package statetest provides a store with deterministic host sub-ID ranges for Tier 1 tests.
package statetest

import "github.com/benalbrecht/sublet/internal/state"

func Open(dir string) (*state.Store, error) {
	s, err := state.Open(dir)
	if err == nil {
		s.SubIDProvider = func() (int, int, bool) { return 1000000, 1000000, true }
	}
	return s, err
}
