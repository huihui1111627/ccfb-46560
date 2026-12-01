package difftest

import "math/rand"

// newRand builds the fixed-seed master RNG. The campaign is fully
// reproducible: same MasterSeed => same setups, triggers and workloads.
func newRand(seed int64) *rand.Rand {
	return rand.New(rand.NewSource(seed))
}
