package estimate

import (
	"encoding/json"
	"fmt"
	"strings"
)

// DemoScenarioResult bundles the checks and human-readable evidence for one
// mandated small-scale scenario.
type DemoScenarioResult struct {
	Name     string   `json:"name"`
	OK       bool     `json:"ok"`
	Checks   []Check  `json:"checks"`
	Evidence []string `json:"evidence,omitempty"`
}

// DemoReport is the full executable verification story.
type DemoReport struct {
	Scenarios []DemoScenarioResult `json:"scenarios"`
	Benchmark *BenchmarkReport     `json:"benchmark"`
	OK        bool                 `json:"ok"`
}

func demoRows(ids ...string) []Item {
	rows := make([]Item, 0, len(ids))
	for _, id := range ids {
		rows = append(rows, Item{ID: id, Quantity: 1, Note: ""})
	}
	return rows
}

func addCheck(cs *[]Check, name string, ok bool, detail string) {
	*cs = append(*cs, Check{Name: name, OK: ok, Detail: detail})
}

func conflictByKind(cr *ConflictReport, kind ConflictKind) *Conflict {
	if cr == nil {
		return nil
	}
	for i := range cr.Conflicts {
		if cr.Conflicts[i].Kind == kind {
			return &cr.Conflicts[i]
		}
	}
	return nil
}

// RunDemo executes all mandated small scenarios plus the 50k benchmark.
func RunDemo() *DemoReport {
	rep := &DemoReport{Scenarios: []DemoScenarioResult{}}

	rep.Scenarios = append(rep.Scenarios, demoCycleOfTwoLegalMoves())
	rep.Scenarios = append(rep.Scenarios, demoAnchorDeleted())
	rep.Scenarios = append(rep.Scenarios, demoRetainLaterSameRowField())
	rep.Scenarios = append(rep.Scenarios, demoMoveDependencyBlocksRetraction())

	rep.Benchmark = RunLargeBenchmark(50000)

	rep.OK = rep.Benchmark.OK
	for _, sc := range rep.Scenarios {
		if !sc.OK {
			rep.OK = false
		}
	}
	return rep
}

// 1) Two independently legal moves combine into an order cycle.
func demoCycleOfTwoLegalMoves() DemoScenarioResult {
	res := DemoScenarioResult{Name: "two-legal-moves-combine-into-cycle", Checks: []Check{}}
	cs := &res.Checks

	build := func() (*Service, Package, Package) {
		svc := NewWithRows(demoRows("a", "b", "c", "d"))
		p1 := Package{ID: "p-alice", Author: "Alice", BaseVersion: 0, Edits: []Edit{{
			ID: "e1-move-a-after-c", Op: "move", Row: "a", Anchor: "c", Where: "after",
		}}}
		p2 := Package{ID: "p-bob", Author: "Bob", BaseVersion: 0, Edits: []Edit{{
			ID: "e2-move-c-after-a", Op: "move", Row: "c", Anchor: "a", Where: "after",
		}}}
		return svc, p1, p2
	}

	// Arrival order Alice-then-Bob.
	svc, p1, p2 := build()
	v1, cr, err := svc.ApplyPackage(p1)
	addCheck(cs, "p1-applies", err == nil && cr == nil, errOrConflict(err, cr))
	addCheck(cs, "p1-order-is-b-c-a-d",
		v1 != nil && equalStringSlices([]string{"b", "c", "a", "d"}, v1.Snapshot.Order),
		fmt.Sprintf("order=%v", v1.Snapshot.Order))

	_, cr2, err := svc.ApplyPackage(p2)
	addCheck(cs, "p2-rejected", err == nil && cr2 != nil, errOrConflict(err, cr2))
	cc := conflictByKind(cr2, ConflictOrderCycle)
	addCheck(cs, "cycle-conflict-reported", cc != nil, conflictDetail(cr2))
	if cc != nil {
		addCheck(cs, "cycle-lists-rows-a-c",
			equalStringSlices([]string{"a", "c"}, cc.Rows), fmt.Sprintf("rows=%v", cc.Rows))
		addCheck(cs, "cycle-lists-both-edit-ids",
			equalStringSlices([]string{"e1-move-a-after-c", "e2-move-c-after-a"}, cc.Edits),
			fmt.Sprintf("edits=%v", cc.Edits))
		res.Evidence = append(res.Evidence, cc.Detail)
	}
	addCheck(cs, "head-unchanged-after-rejection", svc.HeadID() == 1, fmt.Sprintf("head=%d", svc.HeadID()))
	addCheck(cs, "replay-verifies", AllReplayChecksOK(svc.VerifyReplay()), replaySummary(svc))

	// Reverse arrival order must yield the same conflict identity.
	svc2, p1b, p2b := build()
	v2first, crFirst, err := svc2.ApplyPackage(p2b) // Bob first
	addCheck(cs, "reverse-p2-first-order-a-c-b-d",
		err == nil && crFirst == nil && v2first != nil &&
			equalStringSlices([]string{"a", "c", "b", "d"}, v2first.Snapshot.Order),
		fmt.Sprintf("order=%v err=%v conflict=%v", v2first.Snapshot.Order, err, crFirst))
	_, crSecond, err := svc2.ApplyPackage(p1b)
	cc2 := conflictByKind(crSecond, ConflictOrderCycle)
	addCheck(cs, "reverse-order-same-cycle-edits",
		err == nil && cc2 != nil &&
			equalStringSlices([]string{"e1-move-a-after-c", "e2-move-c-after-a"}, cc2.Edits),
		conflictDetail(crSecond))

	res.OK = allChecksOK(cs)
	return res
}

// 2) The anchor of a move is concurrently deleted.
func demoAnchorDeleted() DemoScenarioResult {
	res := DemoScenarioResult{Name: "anchor-deleted-concurrently", Checks: []Check{}}
	cs := &res.Checks

	svc := NewWithRows(demoRows("a", "b", "c"))
	del := Package{ID: "p-delete-a", Author: "Alice", BaseVersion: 0, Edits: []Edit{{
		ID: "e-del-a", Op: "delete", Row: "a",
	}}}
	v1, cr, err := svc.ApplyPackage(del)
	addCheck(cs, "delete-applies", err == nil && cr == nil && v1 != nil, errOrConflict(err, cr))
	addCheck(cs, "order-after-delete-is-b-c",
		v1 != nil && equalStringSlices([]string{"b", "c"}, v1.Snapshot.Order),
		fmt.Sprintf("order=%v", v1.Snapshot.Order))

	move := Package{ID: "p-move-b-anchor-a", Author: "Bob", BaseVersion: 0, Edits: []Edit{{
		ID: "e-move-b-after-a", Op: "move", Row: "b", Anchor: "a", Where: "after",
	}}}
	_, cr2, err := svc.ApplyPackage(move)
	addCheck(cs, "move-rejected", err == nil && cr2 != nil, errOrConflict(err, cr2))
	ac := conflictByKind(cr2, ConflictAnchorDeleted)
	addCheck(cs, "anchor-deleted-conflict", ac != nil, conflictDetail(cr2))
	if ac != nil {
		addCheck(cs, "conflict-row-is-a", ac.Row == "a", fmt.Sprintf("row=%s", ac.Row))
		addCheck(cs, "conflict-edits-are-delete-and-move",
			equalStringSlices([]string{"e-del-a", "e-move-b-after-a"}, ac.Edits),
			fmt.Sprintf("edits=%v", ac.Edits))
		res.Evidence = append(res.Evidence, ac.Detail)
	}
	addCheck(cs, "state-stays-at-v1", svc.HeadID() == 1, fmt.Sprintf("head=%d", svc.HeadID()))

	// A move based on the post-delete version fails baseline validation outright.
	moveLate := Package{ID: "p-move-late", Author: "Carol", BaseVersion: 1, Edits: []Edit{{
		ID: "e-move-b-anchor-a-late", Op: "move", Row: "b", Anchor: "a", Where: "after",
	}}}
	_, _, err = svc.ApplyPackage(moveLate)
	addCheck(cs, "post-delete-base-anchor-missing-is-error", err != nil && strings.Contains(err.Error(), "anchor"),
		fmt.Sprintf("err=%v", err))

	res.OK = allChecksOK(cs)
	return res
}

//  3. Retracting an early field edit keeps a later same-row, independent-field
//     change by another advisor (this is exactly task/sample.json).
func demoRetainLaterSameRowField() DemoScenarioResult {
	res := DemoScenarioResult{Name: "retract-field-keeps-later-independent-field", Checks: []Check{}}
	cs := &res.Checks

	// Run the exact sample.json fixture shape through the scenario runner.
	sample := Scenario{
		Name: "task-sample-json",
		Base: 12,
		Rows: []Item{{ID: "p-1", Quantity: 1, Note: ""}},
		Edits: []Edit{
			{ID: "e-1", Row: "p-1", Quantity: int64Ptr(2)},
			{ID: "e-2", Row: "p-1", Note: strPtr("pick up")},
		},
		Revert: "e-1",
		Expect: &ScenarioExpect{
			RevertOK: true,
			FinalFields: map[string]map[string]string{
				"p-1": {FieldQuantity: "1", FieldNote: "pick up"},
			},
		},
	}
	rep, err := RunScenario(sample)
	addCheck(cs, "sample-scenario-runs", err == nil && rep != nil, fmt.Sprintf("err=%v", err))
	if rep != nil {
		for _, c := range rep.Checks {
			addCheck(cs, "sample/"+c.Name, c.OK, c.Detail)
		}
		res.Evidence = append(res.Evidence, fmt.Sprintf("final p-1: quantity=%d note=%q",
			rep.Final.Index()["p-1"].Quantity, rep.Final.Index()["p-1"].Note))
	}

	// Explicit version-level check + repeated simulation hash stability.
	svc := NewWithRows([]Item{{ID: "p-1", Quantity: 1, Note: ""}})
	p1 := Package{ID: "pkg-e1", Author: "advisor-a", BaseVersion: 0, Edits: []Edit{{
		ID: "e-1", Row: "p-1", Quantity: int64Ptr(2),
	}}}
	p2 := Package{ID: "pkg-e2", Author: "advisor-b", BaseVersion: 1, Edits: []Edit{{
		ID: "e-2", Row: "p-1", Note: strPtr("pick up"),
	}}}
	if _, cr, err := svc.ApplyPackage(p1); err != nil || cr != nil {
		addCheck(cs, "explicit-p1", false, errOrConflict(err, cr))
	}
	if _, cr, err := svc.ApplyPackage(p2); err != nil || cr != nil {
		addCheck(cs, "explicit-p2", false, errOrConflict(err, cr))
	}
	simA, _ := svc.SimulateRetraction(2, "e-1")
	simB, _ := svc.SimulateRetraction(2, "e-1")
	ja, _ := json.Marshal(simA)
	jb, _ := json.Marshal(simB)
	addCheck(cs, "duplicate-simulation-identical", string(ja) == string(jb) && simA.PreviewHash != "",
		fmt.Sprintf("hash=%s", simA.PreviewHash))

	rv, rr, err := svc.Retract(2, "e-1")
	addCheck(cs, "retract-e1-ok", err == nil && rr != nil && rr.OK && rv != nil, errOrRetractErr(err, rr))

	v1, _ := svc.GetVersion(1)
	v2, _ := svc.GetVersion(2)
	v3, _ := svc.GetVersion(3)
	addCheck(cs, "v1-pre-change-readable-qty2-note-empty",
		v1.Snapshot.Index()["p-1"].Quantity == 2 && v1.Snapshot.Index()["p-1"].Note == "",
		fmt.Sprintf("qty=%d note=%q", v1.Snapshot.Index()["p-1"].Quantity, v1.Snapshot.Index()["p-1"].Note))
	addCheck(cs, "v2-before-retraction-view-kept",
		v2.Snapshot.Index()["p-1"].Quantity == 2 && v2.Snapshot.Index()["p-1"].Note == "pick up",
		fmt.Sprintf("qty=%d note=%q", v2.Snapshot.Index()["p-1"].Quantity, v2.Snapshot.Index()["p-1"].Note))
	addCheck(cs, "v3-after-retract-qty-reverted-note-kept",
		v3.Snapshot.Index()["p-1"].Quantity == 1 && v3.Snapshot.Index()["p-1"].Note == "pick up",
		fmt.Sprintf("qty=%d note=%q", v3.Snapshot.Index()["p-1"].Quantity, v3.Snapshot.Index()["p-1"].Note))
	addCheck(cs, "replay-verifies", AllReplayChecksOK(svc.VerifyReplay()), replaySummary(svc))

	res.OK = allChecksOK(cs)
	return res
}

//  4. A later edit that explicitly depends on a prior move result blocks the
//     retraction; an independent field edit on the moved row does not.
func demoMoveDependencyBlocksRetraction() DemoScenarioResult {
	res := DemoScenarioResult{Name: "later-edit-depending-on-move-blocks-retraction", Checks: []Check{}}
	cs := &res.Checks

	movePkg := func() Package {
		return Package{ID: "p-move-r2", Author: "Alice", BaseVersion: 0, Edits: []Edit{{
			ID: "e-move-r2-after-r4", Op: "move", Row: "r2", Anchor: "r4", Where: "after",
		}}}
	}

	// Blocking variant: later move anchors on the moved row r2.
	svc := NewWithRows(demoRows("r1", "r2", "r3", "r4"))
	v1, cr, err := svc.ApplyPackage(movePkg())
	addCheck(cs, "move-r2-applies", err == nil && cr == nil && v1 != nil, errOrConflict(err, cr))
	addCheck(cs, "v1-order-r1-r3-r4-r2",
		v1 != nil && equalStringSlices([]string{"r1", "r3", "r4", "r2"}, v1.Snapshot.Order),
		fmt.Sprintf("order=%v", v1.Snapshot.Order))

	depPkg := Package{ID: "p-move-r3-after-r2", Author: "Bob", BaseVersion: 1, Edits: []Edit{{
		ID: "e-move-r3-after-r2", Op: "move", Row: "r3", Anchor: "r2", Where: "after",
	}}}
	v2, cr, err := svc.ApplyPackage(depPkg)
	addCheck(cs, "dependent-move-applies-on-causal-base", err == nil && cr == nil && v2 != nil, errOrConflict(err, cr))
	addCheck(cs, "v2-order-r1-r4-r2-r3",
		v2 != nil && equalStringSlices([]string{"r1", "r4", "r2", "r3"}, v2.Snapshot.Order),
		fmt.Sprintf("order=%v", v2.Snapshot.Order))

	simA, err := svc.SimulateRetraction(2, "e-move-r2-after-r4")
	addCheck(cs, "simulate-retract-move-blocked", err == nil && simA != nil && !simA.OK && simA.Conflict != nil,
		fmt.Sprintf("err=%v report=%s", err, revertSummary(simA)))
	if simA != nil && simA.Conflict != nil {
		b := simA.Conflict.Blockers
		addCheck(cs, "exactly-one-blocker-to-dependent-edit",
			len(b) == 1 && b[0].To == "e-move-r3-after-r2" && b[0].Kind == "order-position",
			fmt.Sprintf("blockers=%+v", b))
		addCheck(cs, "minimal-witness-edges-present", len(b) > 0 && len(b[0].Witness) >= 2,
			fmt.Sprintf("witness=%v", b[0].Witness))
		res.Evidence = append(res.Evidence, b[0].Detail)
	}
	simB, _ := svc.SimulateRetraction(2, "e-move-r2-after-r4")
	ja, _ := json.Marshal(simA)
	jb, _ := json.Marshal(simB)
	addCheck(cs, "blocking-simulation-deterministic", string(ja) == string(jb), "reports identical")
	addCheck(cs, "state-unchanged-after-blocked-simulation", svc.HeadID() == 2 && len(svc.ListVersions()) == 3,
		fmt.Sprintf("head=%d versions=%d", svc.HeadID(), len(svc.ListVersions())))

	rv, rr, err := svc.Retract(2, "e-move-r2-after-r4")
	addCheck(cs, "execute-blocked-retraction-appends-nothing",
		err == nil && rv == nil && rr != nil && !rr.OK && svc.HeadID() == 2,
		errOrRetractErr(err, rr))
	addCheck(cs, "replay-verifies", AllReplayChecksOK(svc.VerifyReplay()), replaySummary(svc))

	// Contrast: a later independent FIELD edit on the moved row must not block.
	svc2 := NewWithRows(demoRows("r1", "r2", "r3", "r4"))
	if _, cr, err := svc2.ApplyPackage(movePkg()); err != nil || cr != nil {
		addCheck(cs, "contrast-move", false, errOrConflict(err, cr))
	}
	fieldPkg := Package{ID: "p-note-r2", Author: "Carol", BaseVersion: 1, Edits: []Edit{{
		ID: "e-note-r2", Op: "update", Row: "r2", Note: strPtr("independent note on moved row"),
	}}}
	if _, cr, err := svc2.ApplyPackage(fieldPkg); err != nil || cr != nil {
		addCheck(cs, "contrast-field", false, errOrConflict(err, cr))
	}
	rv2, rr2, err := svc2.Retract(2, "e-move-r2-after-r4")
	addCheck(cs, "retract-move-with-only-later-field-succeeds",
		err == nil && rv2 != nil && rr2 != nil && rr2.OK, errOrRetractErr(err, rr2))
	v3, _ := svc2.GetVersion(3)
	addCheck(cs, "order-restored-to-v0-and-note-kept",
		v3 != nil && equalStringSlices([]string{"r1", "r2", "r3", "r4"}, v3.Snapshot.Order) &&
			v3.Snapshot.Index()["r2"].Note == "independent note on moved row",
		fmt.Sprintf("order=%v note=%q", v3.Snapshot.Order, func() string {
			if v3 != nil {
				return v3.Snapshot.Index()["r2"].Note
			}
			return ""
		}()))
	addCheck(cs, "contrast-replay-verifies", AllReplayChecksOK(svc2.VerifyReplay()), replaySummary(svc2))

	res.OK = allChecksOK(cs)
	return res
}

func allChecksOK(cs *[]Check) bool {
	for _, c := range *cs {
		if !c.OK {
			return false
		}
	}
	return true
}

func conflictDetail(cr *ConflictReport) string {
	if cr == nil {
		return "no conflict report"
	}
	var parts []string
	for _, c := range cr.Conflicts {
		parts = append(parts, fmt.Sprintf("%s(row=%s edits=%v): %s", c.Kind, c.Row, c.Edits, c.Detail))
	}
	return strings.Join(parts, "; ")
}

func replaySummary(svc *Service) string {
	cs := svc.VerifyReplay()
	bad := 0
	for _, c := range cs {
		if !c.OK {
			bad++
		}
	}
	return fmt.Sprintf("%d versions, %d replay mismatch(es)", len(cs), bad)
}

func int64Ptr(v int64) *int64 { return &v }

// FormatDemoReport renders the full demo report as text for cmd/demo.
func FormatDemoReport(d *DemoReport) string {
	var sb strings.Builder
	for _, sc := range d.Scenarios {
		mark := "PASS"
		if !sc.OK {
			mark = "FAIL"
		}
		fmt.Fprintf(&sb, "### scenario %s [%s] (%d checks)\n", sc.Name, mark, len(sc.Checks))
		for _, c := range sc.Checks {
			cm := "  PASS"
			if !c.OK {
				cm = "  FAIL"
			}
			fmt.Fprintf(&sb, "%s %s -- %s\n", cm, c.Name, c.Detail)
		}
		for _, e := range sc.Evidence {
			fmt.Fprintf(&sb, "  evidence: %s\n", e)
		}
	}
	sb.WriteString(FormatBenchmarkReport(d.Benchmark))
	if d.OK {
		sb.WriteString("\nDEMO RESULT: ALL SCENARIOS PASS\n")
	} else {
		sb.WriteString("\nDEMO RESULT: FAILURES PRESENT\n")
	}
	return sb.String()
}
