package difftest

import "testing"

// TestDifferentialFixedSeed runs a compact fixed-seed campaign under go test.
// The full campaign (300 setups / thousands of statements) is run via
// `go run ./cmd/difftest`.
func TestDifferentialFixedSeed(t *testing.T) {
	rep := Run(Options{MasterSeed: 20261202, Setups: 40, Workload: 12})
	if len(rep.SetupFailures) > 0 {
		for _, f := range rep.SetupFailures {
			t.Error(f)
		}
	}
	if rep.Mismatch != nil {
		t.Fatalf("mismatch at setup %d phase %s stmt %d:\nSQL: %s\nengine: %s\nref: %s\nstate:\n%s",
			rep.Mismatch.Setup, rep.Mismatch.Phase, rep.Mismatch.StatementIdx,
			rep.Mismatch.SQL, rep.Mismatch.EngineErr, rep.Mismatch.RefErr, rep.Mismatch.StateDiff)
	}
	if rep.DemoMismatch != nil {
		t.Fatalf("demo mismatch: %+v\n%s", rep.DemoMismatch, rep.DemoMismatch.StateDiff)
	}
	t.Logf("campaign OK: %d setups, %d comparisons, %d rollbacks (%d depth)",
		rep.SetupsRun, rep.Comparisons, rep.RolledBack, rep.DepthRollbacks)
}
