package estimate_test

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"example.com/service-pilot/s08/internal/estimate"
)

// ---------------------------------------------------------------------------
// helpers
// ---------------------------------------------------------------------------

func rows(ids ...string) []estimate.Item {
	out := make([]estimate.Item, 0, len(ids))
	for _, id := range ids {
		out = append(out, estimate.Item{ID: id, Quantity: 1})
	}
	return out
}

func strPtr(s string) *string { return &s }
func int64Ptr(v int64) *int64 { return &v }

func applyOK(t *testing.T, svc *estimate.Service, pkg estimate.Package) *estimate.Version {
	t.Helper()
	v, cr, err := svc.ApplyPackage(pkg)
	if err != nil {
		t.Fatalf("ApplyPackage(%s) unexpected error: %v", pkg.PackageID(), err)
	}
	if cr != nil {
		t.Fatalf("ApplyPackage(%s) unexpected conflict: %s", pkg.PackageID(), cr.Error())
	}
	if v == nil {
		t.Fatalf("ApplyPackage(%s) returned nil version", pkg.PackageID())
	}
	return v
}

func applyConflict(t *testing.T, svc *estimate.Service, pkg estimate.Package, kind estimate.ConflictKind) *estimate.Conflict {
	t.Helper()
	v, cr, err := svc.ApplyPackage(pkg)
	if err != nil {
		t.Fatalf("ApplyPackage(%s) unexpected error: %v", pkg.PackageID(), err)
	}
	if cr == nil {
		t.Fatalf("ApplyPackage(%s) expected conflict %s, got accepted version %v", pkg.PackageID(), kind, v)
	}
	for i := range cr.Conflicts {
		if cr.Conflicts[i].Kind == kind {
			return &cr.Conflicts[i]
		}
	}
	t.Fatalf("ApplyPackage(%s) expected conflict kind %q, got: %+v", pkg.PackageID(), kind, cr.Conflicts)
	return nil
}

func orderOf(t *testing.T, svc *estimate.Service, version int64) []string {
	t.Helper()
	v, err := svc.GetVersion(version)
	if err != nil {
		t.Fatalf("GetVersion(%d): %v", version, err)
	}
	return append([]string(nil), v.Snapshot.Order...)
}

func itemOf(t *testing.T, svc *estimate.Service, version int64, id string) estimate.Item {
	t.Helper()
	v, err := svc.GetVersion(version)
	if err != nil {
		t.Fatalf("GetVersion(%d): %v", version, err)
	}
	it, ok := v.Snapshot.Index()[id]
	if !ok {
		t.Fatalf("row %q missing in version %d (order=%v)", id, version, v.Snapshot.Order)
	}
	return it
}

func assertOrder(t *testing.T, got []string, want ...string) {
	t.Helper()
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("order mismatch: got %v want %v", got, want)
	}
}

func findTaskSample(t *testing.T) string {
	t.Helper()
	if p := os.Getenv("TASK_SAMPLE"); p != "" {
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 6; i++ {
		p := filepath.Join(dir, "task", "sample.json")
		if _, err := os.Stat(p); err == nil {
			return p
		}
		dir = filepath.Dir(dir)
	}
	t.Skip("task/sample.json not found")
	return ""
}

// ---------------------------------------------------------------------------
// shipped fixture
// ---------------------------------------------------------------------------

func TestSampleFixtureFile(t *testing.T) {
	path := findTaskSample(t)
	sc, err := estimate.LoadScenarioFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if sc.Revert != "e-1" || len(sc.Edits) != 2 {
		t.Fatalf("sample fixture shape changed: revert=%q edits=%d", sc.Revert, len(sc.Edits))
	}
	rep, err := estimate.RunScenario(*sc)
	if err != nil {
		t.Fatal(err)
	}
	if !rep.OK {
		for _, c := range rep.Checks {
			if !c.OK {
				t.Errorf("check %s failed: %s", c.Name, c.Detail)
			}
		}
		t.Fatal("sample scenario report not OK")
	}
	final := rep.Final.Index()["p-1"]
	if final.Quantity != 1 || final.Note != "pick up" {
		t.Fatalf("sample final row wrong: qty=%d note=%q", final.Quantity, final.Note)
	}
	if !rep.Revert.OK || rep.Revert.NewVersion == 0 {
		t.Fatalf("sample revert not executed: %+v", rep.Revert)
	}
}

// ---------------------------------------------------------------------------
// mandated scenario 1: two independent legal moves -> cycle
// ---------------------------------------------------------------------------

func TestCycleOfTwoLegalMoves(t *testing.T) {
	moveA := estimate.Package{
		ID: "p-alice", Author: "Alice", BaseVersion: 0,
		Edits: []estimate.Edit{{ID: "e1-move-a-after-c", Op: "move", Row: "a", Anchor: "c", Where: "after"}},
	}
	moveC := estimate.Package{
		ID: "p-bob", Author: "Bob", BaseVersion: 0,
		Edits: []estimate.Edit{{ID: "e2-move-c-after-a", Op: "move", Row: "c", Anchor: "a", Where: "after"}},
	}

	// Each move is independently legal.
	soloA := estimate.NewWithRows(rows("a", "b", "c", "d"))
	v := applyOK(t, soloA, moveA)
	assertOrder(t, v.Snapshot.Order, "b", "c", "a", "d")

	soloC := estimate.NewWithRows(rows("a", "b", "c", "d"))
	v = applyOK(t, soloC, moveC)
	assertOrder(t, v.Snapshot.Order, "a", "c", "b", "d")

	// Combined (Alice first) -> whole package rejected with rows + edit ids.
	svc := estimate.NewWithRows(rows("a", "b", "c", "d"))
	applyOK(t, svc, moveA)
	cf := applyConflict(t, svc, moveC, estimate.ConflictOrderCycle)
	if !reflect.DeepEqual(cf.Rows, []string{"a", "c"}) {
		t.Errorf("cycle rows = %v, want [a c]", cf.Rows)
	}
	if !reflect.DeepEqual(cf.Edits, []string{"e1-move-a-after-c", "e2-move-c-after-a"}) {
		t.Errorf("cycle edits = %v", cf.Edits)
	}
	if svc.HeadID() != 1 {
		t.Fatalf("head moved after rejected package: %d", svc.HeadID())
	}

	// Reverse arrival order gives the identical conflict identity.
	svc2 := estimate.NewWithRows(rows("a", "b", "c", "d"))
	applyOK(t, svc2, moveC)
	cf2 := applyConflict(t, svc2, moveA, estimate.ConflictOrderCycle)
	if !reflect.DeepEqual(cf2.Edits, cf.Edits) {
		t.Errorf("arrival-order asymmetry: %v vs %v", cf2.Edits, cf.Edits)
	}
	if !estimate.AllReplayChecksOK(svc.VerifyReplay()) || !estimate.AllReplayChecksOK(svc2.VerifyReplay()) {
		t.Fatal("replay verification failed")
	}
}

// ---------------------------------------------------------------------------
// mandated scenario 2: anchor deleted concurrently
// ---------------------------------------------------------------------------

func TestAnchorDeletedConcurrently(t *testing.T) {
	svc := estimate.NewWithRows(rows("a", "b", "c"))
	del := estimate.Package{
		ID: "p-del", BaseVersion: 0,
		Edits: []estimate.Edit{{ID: "e-del-a", Op: "delete", Row: "a"}},
	}
	applyOK(t, svc, del)
	assertOrder(t, orderOf(t, svc, 1), "b", "c")

	move := estimate.Package{
		ID: "p-move", BaseVersion: 0,
		Edits: []estimate.Edit{{ID: "e-move-b-after-a", Op: "move", Row: "b", Anchor: "a", Where: "after"}},
	}
	cf := applyConflict(t, svc, move, estimate.ConflictAnchorDeleted)
	if cf.Row != "a" || !reflect.DeepEqual(cf.Edits, []string{"e-del-a", "e-move-b-after-a"}) {
		t.Fatalf("anchor-deleted conflict wrong: %+v", cf)
	}
	if svc.HeadID() != 1 {
		t.Fatalf("state changed after rejection, head=%d", svc.HeadID())
	}

	// Based on the post-delete version the anchor is simply absent.
	late := estimate.Package{
		ID: "p-late", BaseVersion: 1,
		Edits: []estimate.Edit{{ID: "e-late", Op: "move", Row: "b", Anchor: "a", Where: "after"}},
	}
	if _, _, err := svc.ApplyPackage(late); err == nil || !strings.Contains(err.Error(), "anchor") {
		t.Fatalf("expected anchor validation error, got %v", err)
	}
}

// ---------------------------------------------------------------------------
// conflict rules: delete/modify and same-field divergent writes
// ---------------------------------------------------------------------------

func TestConcurrentDeleteModifySameRow(t *testing.T) {
	svc := estimate.NewWithRows(rows("p-1", "p-2"))
	del := estimate.Package{ID: "p-del", BaseVersion: 0, Edits: []estimate.Edit{
		{ID: "e-del", Op: "delete", Row: "p-1"},
	}}
	upd := estimate.Package{ID: "p-upd", BaseVersion: 0, Edits: []estimate.Edit{
		{ID: "e-upd", Op: "update", Row: "p-1", Note: strPtr("changed concurrently")},
	}}
	applyOK(t, svc, del)
	cf := applyConflict(t, svc, upd, estimate.ConflictDeleteModify)
	if cf.Row != "p-1" || !reflect.DeepEqual(cf.Edits, []string{"e-del", "e-upd"}) {
		t.Fatalf("delete-modify conflict wrong: %+v", cf)
	}
}

func TestConcurrentSameFieldDifferentValues(t *testing.T) {
	svc := estimate.NewWithRows([]estimate.Item{{ID: "p-1", Quantity: 1}})
	p1 := estimate.Package{ID: "p1", BaseVersion: 0, Edits: []estimate.Edit{
		{ID: "e1", Op: "update", Row: "p-1", Quantity: int64Ptr(2)},
	}}
	p2 := estimate.Package{ID: "p2", BaseVersion: 0, Edits: []estimate.Edit{
		{ID: "e2", Op: "update", Row: "p-1", Quantity: int64Ptr(3)},
	}}
	applyOK(t, svc, p1)
	cf := applyConflict(t, svc, p2, estimate.ConflictFieldWrite)
	if cf.Field != "quantity" || !reflect.DeepEqual(cf.Edits, []string{"e1", "e2"}) ||
		!reflect.DeepEqual(cf.Values, []string{"2", "3"}) {
		t.Fatalf("field-write conflict wrong: %+v", cf)
	}
}

func TestConcurrentSameFieldSameValueMerges(t *testing.T) {
	svc := estimate.NewWithRows([]estimate.Item{{ID: "p-1", Quantity: 1}})
	p1 := estimate.Package{ID: "p1", BaseVersion: 0, Edits: []estimate.Edit{
		{ID: "e1", Op: "update", Row: "p-1", Quantity: int64Ptr(2)},
	}}
	p2 := estimate.Package{ID: "p2", BaseVersion: 0, Edits: []estimate.Edit{
		{ID: "e2", Op: "update", Row: "p-1", Quantity: int64Ptr(2)},
	}}
	applyOK(t, svc, p1)
	v := applyOK(t, svc, p2)
	if got := itemOf(t, svc, v.Meta.ID, "p-1").Quantity; got != 2 {
		t.Fatalf("same-value concurrent writes merged to %d, want 2", got)
	}
}

// Generic (pricing-policy) fields obey the same conflict and retraction rules.
func TestGenericPriceFieldConflictAndRetraction(t *testing.T) {
	svc := estimate.NewWithRows([]estimate.Item{{ID: "p-1", Quantity: 1}})
	oldPrice := estimate.Package{ID: "p-old-price", BaseVersion: 0, Edits: []estimate.Edit{
		{ID: "e-price-old", Op: "update", Row: "p-1", Fields: map[string]string{"price": "1000"}},
	}}
	applyOK(t, svc, oldPrice)
	newPrice := estimate.Package{ID: "p-new-price", BaseVersion: 0, Edits: []estimate.Edit{
		{ID: "e-price-new", Op: "update", Row: "p-1", Fields: map[string]string{"price": "1200"}},
	}}
	applyConflict(t, svc, newPrice, estimate.ConflictFieldWrite)

	// A causal new-policy price edit after the old one, plus an independent note.
	policy := estimate.Package{ID: "p-policy", BaseVersion: 1, Edits: []estimate.Edit{
		{ID: "e-price-policy", Op: "update", Row: "p-1", Fields: map[string]string{"price": "900"}},
	}}
	applyOK(t, svc, policy)
	note := estimate.Package{ID: "p-note", BaseVersion: 2, Edits: []estimate.Edit{
		{ID: "e-note", Op: "update", Row: "p-1", Note: strPtr("policy note")},
	}}
	applyOK(t, svc, note)

	// Retract the old price edit e-price-old (v1) at head v3: later price write
	// e-price-policy is a fresh assignment and the note is independent.
	rv, rep, err := svc.Retract(3, "e-price-old")
	if err != nil || rep == nil || !rep.OK {
		t.Fatalf("retract old price: err=%v rep=%+v", err, rep)
	}
	it := itemOf(t, svc, rv.Meta.ID, "p-1")
	if it.Fields["price"] != "900" || it.Note != "policy note" {
		t.Fatalf("post-retraction row wrong: price=%q note=%q", it.Fields["price"], it.Note)
	}
	// Old views survive.
	old := itemOf(t, svc, 1, "p-1")
	if old.Fields["price"] != "1000" {
		t.Fatalf("v1 price not preserved: %q", old.Fields["price"])
	}
}

// ---------------------------------------------------------------------------
// ordering: same-anchor adds by row id and arrival independence
// ---------------------------------------------------------------------------

func TestSameAnchorAddsOrderedByRowID(t *testing.T) {
	svc := estimate.NewWithRows(rows("a", "b", "c"))
	// Insert in reverse id order at the same anchor; canonical order must sort
	// the new rows by stable row id.
	pZ := estimate.Package{ID: "p-z", BaseVersion: 0, Edits: []estimate.Edit{
		{ID: "e-add-z", Op: "add", Row: "z-9", Quantity: int64Ptr(1), Anchor: "a", Where: "after"},
	}}
	pA := estimate.Package{ID: "p-a", BaseVersion: 0, Edits: []estimate.Edit{
		{ID: "e-add-a", Op: "add", Row: "a-1", Quantity: int64Ptr(1), Anchor: "a", Where: "after"},
	}}
	applyOK(t, svc, pZ)
	applyOK(t, svc, pA)
	assertOrder(t, orderOf(t, svc, 2), "a", "a-1", "z-9", "b", "c")

	// Reverse arrival order yields the same canonical order.
	svc2 := estimate.NewWithRows(rows("a", "b", "c"))
	applyOK(t, svc2, pA)
	applyOK(t, svc2, pZ)
	assertOrder(t, orderOf(t, svc2, 2), "a", "a-1", "z-9", "b", "c")
}

func TestArrivalOrderIndependence(t *testing.T) {
	mk := func() (*estimate.Service, []estimate.Package) {
		svc := estimate.NewWithRows(rows("a", "b", "c"))
		pkgs := []estimate.Package{
			{ID: "p-field-a", BaseVersion: 0, Edits: []estimate.Edit{
				{ID: "e-note-a", Op: "update", Row: "a", Note: strPtr("A")},
			}},
			{ID: "p-qty-b", BaseVersion: 0, Edits: []estimate.Edit{
				{ID: "e-qty-b", Op: "update", Row: "b", Quantity: int64Ptr(7)},
			}},
			{ID: "p-add-z", BaseVersion: 0, Edits: []estimate.Edit{
				{ID: "e-add-z", Op: "add", Row: "z-9", Anchor: "a", Where: "after", Quantity: int64Ptr(1)},
			}},
			{ID: "p-add-a", BaseVersion: 0, Edits: []estimate.Edit{
				{ID: "e-add-a", Op: "add", Row: "a-1", Anchor: "a", Where: "after", Quantity: int64Ptr(1)},
			}},
			{ID: "p-move-c", BaseVersion: 0, Edits: []estimate.Edit{
				{ID: "e-move-c", Op: "move", Row: "c", Anchor: "a", Where: "after"},
			}},
		}
		return svc, pkgs
	}

	s1, pkgs1 := mk()
	for _, p := range pkgs1 {
		applyOK(t, s1, p)
	}
	h1, _ := json.Marshal(s1.Head().Snapshot)

	s2, pkgs2 := mk()
	for i := len(pkgs2) - 1; i >= 0; i-- {
		applyOK(t, s2, pkgs2[i])
	}
	h2, _ := json.Marshal(s2.Head().Snapshot)
	if !bytes.Equal(h1, h2) {
		t.Fatalf("merged snapshots depend on arrival order:\n%s\nvs\n%s", h1, h2)
	}
}

// ---------------------------------------------------------------------------
// retraction semantics
// ---------------------------------------------------------------------------

func TestRetractKeepsLaterIndependentFieldAndHistory(t *testing.T) {
	svc := estimate.NewWithRows([]estimate.Item{{ID: "p-1", Quantity: 1, Note: ""}})
	p1 := estimate.Package{ID: "p-e1", Author: "advisor-a", BaseVersion: 0, Edits: []estimate.Edit{
		{ID: "e-1", Row: "p-1", Quantity: int64Ptr(2)},
	}}
	p2 := estimate.Package{ID: "p-e2", Author: "advisor-b", BaseVersion: 1, Edits: []estimate.Edit{
		{ID: "e-2", Row: "p-1", Note: strPtr("pick up")},
	}}
	applyOK(t, svc, p1)
	applyOK(t, svc, p2)

	sim1, err := svc.SimulateRetraction(2, "e-1")
	if err != nil || !sim1.OK {
		t.Fatalf("simulate: err=%v rep=%+v", err, sim1)
	}
	sim2, _ := svc.SimulateRetraction(2, "e-1")
	j1, _ := json.Marshal(sim1)
	j2, _ := json.Marshal(sim2)
	if !bytes.Equal(j1, j2) {
		t.Fatal("repeated simulation produced different reports")
	}
	if sim1.PreviewHash == "" || sim1.PreviewHash != sim2.PreviewHash {
		t.Fatal("preview hash not stable")
	}

	rv, rep, err := svc.Retract(2, "e-1")
	if err != nil || rep == nil || !rep.OK || rv == nil {
		t.Fatalf("retract: err=%v rep=%+v", err, rep)
	}
	if rv.Meta.ID != 3 || rv.Meta.Kind != estimate.KindRetraction || rv.Meta.RetractedEdit != "e-1" {
		t.Fatalf("retraction version meta wrong: %+v", rv.Meta)
	}

	// The retracted field reverts to its baseline; the later independent field
	// change by another advisor survives.
	it := itemOf(t, svc, 3, "p-1")
	if it.Quantity != 1 || it.Note != "pick up" {
		t.Fatalf("post-retraction row = qty %d note %q", it.Quantity, it.Note)
	}
	// Pre-retraction views are still readable and untouched.
	v1 := itemOf(t, svc, 1, "p-1")
	if v1.Quantity != 2 || v1.Note != "" {
		t.Fatalf("v1 mutated: qty=%d note=%q", v1.Quantity, v1.Note)
	}
	v2 := itemOf(t, svc, 2, "p-1")
	if v2.Quantity != 2 || v2.Note != "pick up" {
		t.Fatalf("v2 mutated: qty=%d note=%q", v2.Quantity, v2.Note)
	}
	// Version list retains all four points.
	if vs := svc.ListVersions(); len(vs) != 4 {
		t.Fatalf("versions = %d, want 4", len(vs))
	}
	// Row history records both edits with their versions.
	hist := svc.RowHistory("p-1")
	if len(hist) != 2 || hist[0].EditID != "e-1" || hist[1].EditID != "e-2" {
		t.Fatalf("row history wrong: %+v", hist)
	}
	if !estimate.AllReplayChecksOK(svc.VerifyReplay()) {
		t.Fatal("replay verification failed after retraction")
	}
}

func TestRetractionBlockedByDependentMove(t *testing.T) {
	svc := estimate.NewWithRows(rows("r1", "r2", "r3", "r4"))
	move1 := estimate.Package{ID: "p-move-r2", BaseVersion: 0, Edits: []estimate.Edit{
		{ID: "e-move-r2-after-r4", Op: "move", Row: "r2", Anchor: "r4", Where: "after"},
	}}
	dep := estimate.Package{ID: "p-move-r3", BaseVersion: 1, Edits: []estimate.Edit{
		{ID: "e-move-r3-after-r2", Op: "move", Row: "r3", Anchor: "r2", Where: "after"},
	}}
	applyOK(t, svc, move1)
	applyOK(t, svc, dep)
	assertOrder(t, orderOf(t, svc, 2), "r1", "r4", "r2", "r3")

	sim, err := svc.SimulateRetraction(2, "e-move-r2-after-r4")
	if err != nil {
		t.Fatal(err)
	}
	if sim.OK || sim.Conflict == nil {
		t.Fatalf("expected blocked retraction, got %+v", sim)
	}
	if len(sim.Conflict.Blockers) != 1 {
		t.Fatalf("blockers = %d, want 1: %+v", len(sim.Conflict.Blockers), sim.Conflict.Blockers)
	}
	b := sim.Conflict.Blockers[0]
	if b.To != "e-move-r3-after-r2" || b.Kind != "order-position" || b.Row != "r2" {
		t.Fatalf("blocker evidence wrong: %+v", b)
	}
	if len(b.Witness) < 2 {
		t.Fatalf("minimal witness edges missing: %+v", b.Witness)
	}
	// Deterministic repeated simulation.
	simAgain, _ := svc.SimulateRetraction(2, "e-move-r2-after-r4")
	j1, _ := json.Marshal(sim)
	j2, _ := json.Marshal(simAgain)
	if !bytes.Equal(j1, j2) {
		t.Fatal("blocking simulation not deterministic")
	}
	// Execution keeps the old state and appends nothing.
	rv, rep, err := svc.Retract(2, "e-move-r2-after-r4")
	if err != nil || rv != nil || rep == nil || rep.OK {
		t.Fatalf("blocked retract should return conflict without version: rv=%v rep=%+v err=%v", rv, rep, err)
	}
	if svc.HeadID() != 2 || len(svc.ListVersions()) != 3 {
		t.Fatalf("state changed by blocked retraction: head=%d versions=%d", svc.HeadID(), len(svc.ListVersions()))
	}
	assertOrder(t, orderOf(t, svc, svc.HeadID()), "r1", "r4", "r2", "r3")
}

func TestRetractMoveWithoutDependentsRestoresOrderAndKeepsField(t *testing.T) {
	svc := estimate.NewWithRows(rows("r1", "r2", "r3", "r4"))
	move1 := estimate.Package{ID: "p-move-r2", BaseVersion: 0, Edits: []estimate.Edit{
		{ID: "e-move-r2", Op: "move", Row: "r2", Anchor: "r4", Where: "after"},
	}}
	fieldLater := estimate.Package{ID: "p-note-r2", BaseVersion: 1, Edits: []estimate.Edit{
		{ID: "e-note-r2", Op: "update", Row: "r2", Note: strPtr("later independent note")},
	}}
	applyOK(t, svc, move1)
	applyOK(t, svc, fieldLater)
	assertOrder(t, orderOf(t, svc, 2), "r1", "r3", "r4", "r2")

	rv, rep, err := svc.Retract(2, "e-move-r2")
	if err != nil || rep == nil || !rep.OK {
		t.Fatalf("retract move: err=%v rep=%+v", err, rep)
	}
	assertOrder(t, orderOf(t, svc, rv.Meta.ID), "r1", "r2", "r3", "r4")
	if it := itemOf(t, svc, rv.Meta.ID, "r2"); it.Note != "later independent note" {
		t.Fatalf("later field lost: %q", it.Note)
	}
	// The pre-retraction move view is still readable.
	assertOrder(t, orderOf(t, svc, 2), "r1", "r3", "r4", "r2")
}

func TestChainedRetractionsCompose(t *testing.T) {
	svc := estimate.NewWithRows([]estimate.Item{{ID: "p-1", Quantity: 1, Note: ""}})
	applyOK(t, svc, estimate.Package{ID: "p1", BaseVersion: 0, Edits: []estimate.Edit{
		{ID: "e-qty", Row: "p-1", Quantity: int64Ptr(2)},
	}})
	applyOK(t, svc, estimate.Package{ID: "p2", BaseVersion: 1, Edits: []estimate.Edit{
		{ID: "e-note", Row: "p-1", Note: strPtr("memo")},
	}})

	// First retraction at head v2 removes e-qty.
	_, rep1, err := svc.Retract(2, "e-qty")
	if err != nil || !rep1.OK {
		t.Fatalf("first retract: %+v err=%v", rep1, err)
	}
	v3 := svc.Head()
	if it := v3.Snapshot.Index()["p-1"]; it.Quantity != 1 || it.Note != "memo" {
		t.Fatalf("v3 wrong: %+v", it)
	}

	// Second retraction targets e-note against the retraction version v3; the
	// first retraction must stay in effect.
	_, rep2, err := svc.Retract(3, "e-note")
	if err != nil || rep2 == nil || !rep2.OK {
		t.Fatalf("second retract: err=%v rep=%+v", err, rep2)
	}
	v4 := svc.Head()
	if it := v4.Snapshot.Index()["p-1"]; it.Quantity != 1 || it.Note != "" {
		t.Fatalf("v4 wrong (chain did not compose): %+v", it)
	}
	// Retracting an already-retracted edit against v3 is an error.
	if _, err := svc.SimulateRetraction(3, "e-qty"); err == nil {
		t.Fatal("expected error retracting already-retracted edit")
	}
	if !estimate.AllReplayChecksOK(svc.VerifyReplay()) {
		t.Fatal("replay verification failed for chained retractions")
	}
}

// ---------------------------------------------------------------------------
// diff / history / validation / isolation
// ---------------------------------------------------------------------------

func TestDiffVersions(t *testing.T) {
	svc := estimate.NewWithRows([]estimate.Item{
		{ID: "a", Quantity: 1, Note: "old"},
		{ID: "b", Quantity: 1, Note: ""},
	})
	applyOK(t, svc, estimate.Package{ID: "p1", BaseVersion: 0, Edits: []estimate.Edit{
		{ID: "e1", Op: "update", Row: "a", Quantity: int64Ptr(5), Note: strPtr("new")},
	}})
	applyOK(t, svc, estimate.Package{ID: "p2", BaseVersion: 1, Edits: []estimate.Edit{
		{ID: "e2", Op: "move", Row: "b", Anchor: "a", Where: "after"},
		{ID: "e3", Op: "add", Row: "c", Quantity: int64Ptr(2), Note: strPtr("new line"), Anchor: "a", Where: "after"},
	}})

	d, err := svc.DiffVersions(0, 2)
	if err != nil {
		t.Fatal(err)
	}
	if len(d.Added) != 1 || d.Added[0].ID != "c" {
		t.Fatalf("added wrong: %+v", d.Added)
	}
	if len(d.Removed) != 0 {
		t.Fatalf("unexpected removed: %+v", d.Removed)
	}
	var aDiff *estimate.RowDiff
	for i := range d.Changed {
		if d.Changed[i].ID == "a" {
			aDiff = &d.Changed[i]
		}
	}
	if aDiff == nil || len(aDiff.FieldChanges) != 2 {
		t.Fatalf("a diff wrong: %+v", aDiff)
	}
	fields := map[string][2]string{}
	for _, fc := range aDiff.FieldChanges {
		fields[fc.Field] = [2]string{fc.Old, fc.New}
	}
	if fields["quantity"] != [2]string{"1", "5"} || fields["note"] != [2]string{"old", "new"} {
		t.Fatalf("field changes wrong: %+v", fields)
	}
	var bDiff *estimate.RowDiff
	for i := range d.Changed {
		if d.Changed[i].ID == "b" {
			bDiff = &d.Changed[i]
		}
	}
	if bDiff == nil || !bDiff.Moved || bDiff.FromPosition != 1 || bDiff.ToPosition != 2 {
		t.Fatalf("b move diff wrong: %+v", bDiff)
	}
}

func TestDuplicatePackageAndEditIDsRejected(t *testing.T) {
	svc := estimate.NewWithRows(rows("a"))
	pkg := estimate.Package{ID: "p1", BaseVersion: 0, Edits: []estimate.Edit{
		{ID: "e1", Row: "a", Note: strPtr("x")},
	}}
	applyOK(t, svc, pkg)
	if _, _, err := svc.ApplyPackage(pkg); err == nil || !strings.Contains(err.Error(), "already been applied") {
		t.Fatalf("duplicate package error wrong: %v", err)
	}
	dupEdit := estimate.Package{ID: "p2", BaseVersion: 1, Edits: []estimate.Edit{
		{ID: "e1", Row: "a", Note: strPtr("y")},
	}}
	if _, _, err := svc.ApplyPackage(dupEdit); err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Fatalf("duplicate edit id error wrong: %v", err)
	}
	badBase := estimate.Package{ID: "p3", BaseVersion: 99, Edits: []estimate.Edit{
		{ID: "e3", Row: "a", Note: strPtr("z")},
	}}
	if _, _, err := svc.ApplyPackage(badBase); err == nil {
		t.Fatal("expected unknown base error")
	}
}

func TestReturnedSnapshotsAreIndependentCopies(t *testing.T) {
	svc := estimate.NewWithRows([]estimate.Item{{ID: "a", Quantity: 1, Note: "x"}})
	h := svc.Head()
	h.Snapshot.Rows[0].Note = "mutated"
	h.Snapshot.Order[0] = "tampered"
	h2 := svc.Head()
	if h2.Snapshot.Rows[0].Note != "x" || h2.Snapshot.Order[0] != "a" {
		t.Fatal("returned snapshot aliases internal state")
	}
}

// ---------------------------------------------------------------------------
// independent sequential replay cross-check for causal chains
// ---------------------------------------------------------------------------

func TestSequentialReplayMatchesKernelForCausalChain(t *testing.T) {
	pkgs := []estimate.Package{
		{ID: "p1", BaseVersion: 0, Edits: []estimate.Edit{
			{ID: "e1", Op: "move", Row: "r2", Anchor: "r4", Where: "after"},
		}},
		{ID: "p2", BaseVersion: 1, Edits: []estimate.Edit{
			{ID: "e2", Op: "move", Row: "r3", Anchor: "r2", Where: "after"},
			{ID: "e3", Op: "update", Row: "r1", Note: strPtr("chain note")},
		}},
	}

	svc := estimate.NewWithRows(rows("r1", "r2", "r3", "r4"))
	for _, p := range pkgs {
		applyOK(t, svc, p)
	}
	seq, err := estimate.SequentialReplay(estimate.NewWithRows(rows("r1", "r2", "r3", "r4")).Head().Snapshot, pkgs)
	if err != nil {
		t.Fatal(err)
	}
	if len(seq) != 3 {
		t.Fatalf("sequential replay snapshots = %d", len(seq))
	}
	for i, want := range seq {
		got := orderOf(t, svc, int64(i))
		if !reflect.DeepEqual(got, want.Order) {
			t.Fatalf("version %d order kernel=%v sequential=%v", i, got, want.Order)
		}
	}
	if it := itemOf(t, svc, 2, "r1"); it.Note != "chain note" {
		t.Fatalf("sequential field effect missing: %q", it.Note)
	}
}

// ---------------------------------------------------------------------------
// 50k synthetic benchmark
// ---------------------------------------------------------------------------

func TestFiftyThousandScenario(t *testing.T) {
	br := estimate.RunLargeBenchmark(50000)
	if !br.OK {
		for _, c := range br.Checks {
			if !c.OK {
				t.Errorf("check %s failed: %s", c.Name, c.Detail)
			}
		}
		t.Fatal("50k benchmark report not OK")
	}
	if br.Rows != 50000 || br.OldVersionRows != 50000 || !br.OldVersionReadable {
		t.Fatalf("rows/readability wrong: rows=%d oldRows=%d readable=%v", br.Rows, br.OldVersionRows, br.OldVersionReadable)
	}
	if br.FieldChanges != 1 {
		t.Errorf("field changes = %d, want 1", br.FieldChanges)
	}
	if br.OrderDepEdges != 2 {
		t.Errorf("order dependency edges = %d, want 2 (anchor+closure)", br.OrderDepEdges)
	}
	if br.OrderGraphEdges != 49999 {
		t.Errorf("graph edges at move version = %d, want 49999", br.OrderGraphEdges)
	}
	if br.RowsRead < 50000 {
		t.Errorf("rowsRead counter too small: %d", br.RowsRead)
	}
	if !br.IndependentFieldKept || !br.OrderRestored || !br.PreRetractionViewKept || !br.ReplayAllOK {
		t.Fatalf("semantic checks failed: field=%v order=%v preView=%v replay=%v",
			br.IndependentFieldKept, br.OrderRestored, br.PreRetractionViewKept, br.ReplayAllOK)
	}
	t.Logf("\n%s", estimate.FormatBenchmarkReport(br))
}

func TestDemoReportAllScenariosPass(t *testing.T) {
	d := estimate.RunDemo()
	if !d.OK {
		for _, sc := range d.Scenarios {
			for _, c := range sc.Checks {
				if !c.OK {
					t.Errorf("scenario %s check %s failed: %s", sc.Name, c.Name, c.Detail)
				}
			}
		}
		if d.Benchmark != nil && !d.Benchmark.OK {
			t.Error("benchmark failed inside demo")
		}
		t.Fatal("demo report has failures")
	}
}
