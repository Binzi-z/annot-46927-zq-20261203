package estimate

import (
	"fmt"
	"strings"
)

// BenchmarkReport is the measured outcome of the large synthetic quotation
// scenario: one independent field edit plus the retraction of another change
// (a cross-row move), with engine counters and readability checks.
type BenchmarkReport struct {
	Rows int `json:"rows"`

	MoveEditID  string `json:"moveEditId"`
	FieldEditID string `json:"fieldEditId"`
	MoveRow     string `json:"moveRow"`
	MoveAnchor  string `json:"moveAnchor"`
	FieldRow    string `json:"fieldRow"`
	FieldName   string `json:"fieldName"`
	FieldValue  string `json:"fieldValue"`

	MoveApplyStats  MergeStats        `json:"moveApplyStats"`
	FieldApplyStats MergeStats        `json:"fieldApplyStats"`
	Retraction      *RetractionReport `json:"retraction"`

	// Headline counters requested by the task.
	RowsRead          int64 `json:"rowsRead"`
	RowsInSnapshot    int64 `json:"rowsInSnapshot"`
	FieldChanges      int64 `json:"fieldChanges"`
	OrderDepEdges     int64 `json:"orderDependencyEdges"`
	OrderGraphEdges   int64 `json:"orderGraphEdges"`
	RetractRowsRead   int64 `json:"retractRowsRead"`
	RetractGraphEdges int64 `json:"retractGraphEdges"`

	OldVersionReadable    bool          `json:"oldVersionReadable"`
	OldVersionRows        int           `json:"oldVersionRows"`
	PreRetractionViewKept bool          `json:"preRetractionViewKept"`
	IndependentFieldKept  bool          `json:"independentFieldKept"`
	OrderRestored         bool          `json:"orderRestored"`
	ReplayAllOK           bool          `json:"replayAllOk"`
	ReplayChecks          []ReplayCheck `json:"replayChecks"`
	Checks                []Check       `json:"checks"`
	OK                    bool          `json:"ok"`
}

// SyntheticRows builds n stable quotation rows with ids r-000000 ... in order.
func SyntheticRows(n int) []Item {
	rows := make([]Item, n)
	for i := 0; i < n; i++ {
		rows[i] = Item{
			ID:       fmt.Sprintf("r-%06d", i),
			Quantity: int64(i%100 + 1),
			Note:     "",
		}
	}
	return rows
}

// RunLargeBenchmark runs the 50k-row (or arbitrary n) scenario and returns a
// fully checked report. The scenario:
//
//	V0  : n synthetic rows in canonical order.
//	V1  : package A moves row moveIdx to immediately after anchorIdx
//	      ("the other change" that will later be retracted).
//	V2  : package B changes one independent field (note) of fieldRow.
//	V3  : retract the V1 move; the V2 field change must survive and the order
//	      must return to the V0 backbone.
//
// Every old version is verified readable after the retraction.
func RunLargeBenchmark(n int) *BenchmarkReport {
	br := &BenchmarkReport{
		Rows:        n,
		MoveEditID:  "e-move-policy-old-order",
		FieldEditID: "e-field-new-pricing-note",
		MoveRow:     fmt.Sprintf("r-%06d", n/2),
		MoveAnchor:  "r-000100",
		FieldRow:    "r-000000",
		FieldName:   FieldNote,
		FieldValue:  "new-pricing-policy-2026-12",
		Checks:      []Check{},
	}

	svc := NewWithRows(SyntheticRows(n))

	movePkg := Package{
		ID:          "pkg-move-old-policy",
		Author:      "advisor-a",
		BaseVersion: 0,
		Edits: []Edit{{
			ID:     br.MoveEditID,
			Op:     string(OpMove),
			Row:    br.MoveRow,
			Anchor: br.MoveAnchor,
			Where:  string(PlaceAfter),
		}},
	}
	mv, conflicts, err := svc.ApplyPackage(movePkg)
	if err != nil || conflicts != nil {
		br.Checks = append(br.Checks, Check{Name: "apply-move", OK: false, Detail: errOrConflict(err, conflicts)})
		return br
	}
	br.MoveApplyStats = *mv.Meta.Stats
	br.OrderDepEdges = mv.Meta.Stats.OrderDepEdges
	br.OrderGraphEdges = mv.Meta.Stats.OrderEdgesTotal

	fieldPkg := Package{
		ID:          "pkg-field-new-policy",
		Author:      "advisor-b",
		BaseVersion: 1,
		Edits: []Edit{{
			ID:   br.FieldEditID,
			Op:   string(OpUpdate),
			Row:  br.FieldRow,
			Note: strPtr(br.FieldValue),
		}},
	}
	fv, conflicts, err := svc.ApplyPackage(fieldPkg)
	if err != nil || conflicts != nil {
		br.Checks = append(br.Checks, Check{Name: "apply-field", OK: false, Detail: errOrConflict(err, conflicts)})
		return br
	}
	br.FieldApplyStats = *fv.Meta.Stats
	br.FieldChanges = fv.Meta.Stats.FieldChanges

	// The retraction is simulated twice to prove determinism, then executed.
	sim1, err := svc.SimulateRetraction(2, br.MoveEditID)
	if err != nil {
		br.Checks = append(br.Checks, Check{Name: "simulate-retract-1", OK: false, Detail: err.Error()})
		return br
	}
	sim2, err := svc.SimulateRetraction(2, br.MoveEditID)
	if err != nil {
		br.Checks = append(br.Checks, Check{Name: "simulate-retract-2", OK: false, Detail: err.Error()})
		return br
	}
	br.Checks = append(br.Checks, Check{
		Name:   "repeated-simulation-deterministic",
		OK:     sim1.OK && sim2.OK && sim1.PreviewHash == sim2.PreviewHash && sim1.PreviewHash != "",
		Detail: fmt.Sprintf("hash1=%s hash2=%s", sim1.PreviewHash, sim2.PreviewHash),
	})
	br.Checks = append(br.Checks, Check{
		Name:   "retraction-has-no-blockers",
		OK:     sim1.OK && sim1.Conflict == nil,
		Detail: revertSummary(sim1),
	})

	rv, rep, err := svc.Retract(2, br.MoveEditID)
	if err != nil || rep == nil || !rep.OK {
		br.Checks = append(br.Checks, Check{Name: "execute-retract", OK: false, Detail: errOrRetractErr(err, rep)})
		return br
	}
	br.Retraction = rep
	br.RetractRowsRead = rep.Stats.RowsRead
	br.RowsRead = rep.Stats.RowsRead
	br.RowsInSnapshot = rep.Stats.RowsInSnapshot
	br.RetractGraphEdges = rep.Stats.OrderEdgesTotal

	// --- Readability / semantic verification across old versions. ----------
	v0, err := svc.GetVersion(0)
	if err == nil && v0.Snapshot != nil && len(v0.Snapshot.Rows) == n {
		br.OldVersionReadable = true
		br.OldVersionRows = len(v0.Snapshot.Rows)
	}
	br.Checks = append(br.Checks, Check{
		Name: "old-version-v0-readable",
		OK:   br.OldVersionReadable && v0.Snapshot.Position(br.MoveRow) == n/2,
		Detail: fmt.Sprintf("v0 rows=%d moveRowPos=%d (want %d)",
			br.OldVersionRows, v0.Snapshot.Position(br.MoveRow), n/2),
	})

	v2, err := svc.GetVersion(2)
	preViewOK := false
	if err == nil && v2.Snapshot != nil {
		note := v2.Snapshot.Index()[br.FieldRow].Note
		movePos := v2.Snapshot.Position(br.MoveRow)
		preViewOK = note == br.FieldValue && movePos == 101
	}
	br.PreRetractionViewKept = preViewOK
	br.Checks = append(br.Checks, Check{
		Name: "pre-retraction-view-v2-preserved",
		OK:   preViewOK,
		Detail: fmt.Sprintf("v2 field note present=%v move position=%d (want 101)",
			v2 != nil && v2.Snapshot.Index()[br.FieldRow].Note == br.FieldValue,
			v2.Snapshot.Position(br.MoveRow)),
	})

	v3, err := svc.GetVersion(rv.Meta.ID)
	if err == nil && v3.Snapshot != nil {
		note := v3.Snapshot.Index()[br.FieldRow].Note
		restoredPos := v3.Snapshot.Position(br.MoveRow)
		br.IndependentFieldKept = note == br.FieldValue
		br.OrderRestored = restoredPos == n/2
		br.Checks = append(br.Checks, Check{
			Name:   "independent-field-survives-retraction",
			OK:     br.IndependentFieldKept,
			Detail: fmt.Sprintf("r-000000.note=%q", note),
		})
		br.Checks = append(br.Checks, Check{
			Name:   "move-effect-removed-order-restored",
			OK:     br.OrderRestored,
			Detail: fmt.Sprintf("moveRow position after retraction=%d (want %d)", restoredPos, n/2),
		})
	}

	// V1 (the move version) must still be readable and show the move.
	v1, err := svc.GetVersion(1)
	br.Checks = append(br.Checks, Check{
		Name: "move-version-v1-still-readable",
		OK:   err == nil && v1.Snapshot.Position(br.MoveRow) == 101,
		Detail: fmt.Sprintf("v1 moveRowPos=%d", func() int {
			if v1 != nil {
				return v1.Snapshot.Position(br.MoveRow)
			}
			return -1
		}()),
	})

	br.ReplayChecks = svc.VerifyReplay()
	br.ReplayAllOK = AllReplayChecksOK(br.ReplayChecks)
	br.Checks = append(br.Checks, Check{
		Name:   "full-prefix-replay-all-versions",
		OK:     br.ReplayAllOK,
		Detail: fmt.Sprintf("%d versions verified", len(br.ReplayChecks)),
	})

	br.OK = true
	for _, c := range br.Checks {
		if !c.OK {
			br.OK = false
		}
	}
	return br
}

func strPtr(s string) *string { return &s }

func errOrConflict(err error, cr *ConflictReport) string {
	if err != nil {
		return err.Error()
	}
	if cr != nil {
		return cr.Error()
	}
	return ""
}

func errOrRetractErr(err error, rep *RetractionReport) string {
	if err != nil {
		return err.Error()
	}
	if rep != nil && rep.Conflict != nil {
		var parts []string
		for _, b := range rep.Conflict.Blockers {
			parts = append(parts, b.Detail)
		}
		return "retraction blocked: " + strings.Join(parts, "; ")
	}
	return ""
}

// FormatBenchmarkReport renders the human-readable metric report used by cmd/demo.
func FormatBenchmarkReport(b *BenchmarkReport) string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "=== 50k-row benchmark (n=%d) ===\n", b.Rows)
	fmt.Fprintf(&sb, "scenario: apply move %s (%s after %s) at v1; apply independent field %s.%s=%q at v2; retract %s at v2 -> v3\n",
		b.MoveEditID, b.MoveRow, b.MoveAnchor, b.FieldRow, b.FieldName, b.FieldValue, b.MoveEditID)
	fmt.Fprintf(&sb, "rows read (retraction kernel, all passes): %d  (snapshot rows=%d, passes counted)\n", b.RowsRead, b.RowsInSnapshot)
	fmt.Fprintf(&sb, "field changes by independent edit: %d (stats: writes=%d)\n", b.FieldChanges, b.FieldApplyStats.FieldWrites)
	fmt.Fprintf(&sb, "order dependency edges contributed by move: %d; total graph edges at move version: %d\n", b.OrderDepEdges, b.OrderGraphEdges)
	fmt.Fprintf(&sb, "retraction replay graph edges (move removed): %d; retract rows-read counter: %d\n", b.RetractGraphEdges, b.RetractRowsRead)
	fmt.Fprintf(&sb, "old v0 readable: %v (rows=%d); pre-retraction v2 view kept: %v\n", b.OldVersionReadable, b.OldVersionRows, b.PreRetractionViewKept)
	fmt.Fprintf(&sb, "independent field kept after retraction: %v; order restored to V0: %v; replay all OK: %v\n",
		b.IndependentFieldKept, b.OrderRestored, b.ReplayAllOK)
	sb.WriteString("checks:\n")
	for _, c := range b.Checks {
		mark := "PASS"
		if !c.OK {
			mark = "FAIL"
		}
		fmt.Fprintf(&sb, "  [%s] %s -- %s\n", mark, c.Name, c.Detail)
	}
	if !b.OK {
		sb.WriteString("BENCHMARK RESULT: FAIL\n")
	} else {
		sb.WriteString("BENCHMARK RESULT: PASS\n")
	}
	return sb.String()
}
