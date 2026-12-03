package estimate_test

import (
	"testing"

	"example.com/service-pilot/s08/internal/estimate"
)

// new50kService builds the benchmark fixture service with the move at v1 and
// the independent field edit at v2, so benchmarks exercise the retraction
// simulation hot path on 50,000 rows.
func new50kService(b *testing.B) *estimate.Service {
	b.Helper()
	svc := estimate.NewWithRows(estimate.SyntheticRows(50000))
	if _, cr, err := svc.ApplyPackage(estimate.Package{
		ID: "pkg-move", BaseVersion: 0,
		Edits: []estimate.Edit{{
			ID: "e-move", Op: "move", Row: "r-025000", Anchor: "r-000100", Where: "after",
		}},
	}); err != nil || cr != nil {
		b.Fatalf("setup move: err=%v conflict=%+v", err, cr)
	}
	if _, cr, err := svc.ApplyPackage(estimate.Package{
		ID: "pkg-field", BaseVersion: 1,
		Edits: []estimate.Edit{{
			ID: "e-field", Op: "update", Row: "r-000000", Note: strPtr("policy note"),
		}},
	}); err != nil || cr != nil {
		b.Fatalf("setup field: err=%v conflict=%+v", err, cr)
	}
	return svc
}

// BenchmarkSimulateRetraction50k measures the deterministic repeated
// simulation of the same (version, target) pair on a 50k-row quotation.
func BenchmarkSimulateRetraction50k(b *testing.B) {
	svc := new50kService(b)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		rep, err := svc.SimulateRetraction(2, "e-move")
		if err != nil || rep == nil || !rep.OK {
			b.Fatalf("simulate failed: err=%v rep=%+v", err, rep)
		}
	}
}

// BenchmarkVerifyReplay50k measures full-prefix replay verification across the
// four versions of the 50k scenario.
func BenchmarkVerifyReplay50k(b *testing.B) {
	svc := new50kService(b)
	if _, rep, err := svc.Retract(2, "e-move"); err != nil || rep == nil || !rep.OK {
		b.Fatalf("setup retraction: err=%v rep=%+v", err, rep)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		checks := svc.VerifyReplay()
		if !estimate.AllReplayChecksOK(checks) {
			b.Fatal("replay verification failed")
		}
	}
}
