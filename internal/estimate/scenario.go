package estimate

import (
	"encoding/json"
	"fmt"
	"os"
)

// Check is one named, repeatable assertion produced by a scenario run.
type Check struct {
	Name   string `json:"name"`
	OK     bool   `json:"ok"`
	Detail string `json:"detail,omitempty"`
}

// ScenarioExpect declares optional expected outcomes for a fixture run.
type ScenarioExpect struct {
	RevertOK       bool                         `json:"revertOk"`
	RevertConflict bool                         `json:"revertConflict"`
	FinalFields    map[string]map[string]string `json:"finalFields"` // row -> field -> canonical value
	FinalOrder     []string                     `json:"finalOrder"`
	ConflictKinds  []string                     `json:"conflictKinds"`
}

// Scenario is the JSON fixture shape accepted by cmd/scenario and POST /scenario.
//
// It is a superset of task/sample.json: the compact top-level "rows" + flat
// "edits" + "revert" form is interpreted as a causal chain of single-edit
// packages rooted at the supplied rows (the declared "base" is recorded for
// compatibility but a fresh fixture store has only version 0). Rich scenarios
// can supply explicit "packages" with base versions and full op shapes.
type Scenario struct {
	Name          string          `json:"name"`
	Base          int64           `json:"base"`
	Rows          []Item          `json:"rows"`
	Edits         []Edit          `json:"edits"`
	Packages      []Package       `json:"packages"`
	Revert        string          `json:"revert"`
	RevertVersion *int64          `json:"revertVersion,omitempty"`
	ExecuteRevert *bool           `json:"executeRevert,omitempty"`
	Expect        *ScenarioExpect `json:"expect,omitempty"`
}

// ScenarioReport is the deterministic result of running a Scenario.
type ScenarioReport struct {
	Name             string            `json:"name"`
	DeclaredBase     int64             `json:"declaredBase"`
	FlatEditsAsChain bool              `json:"flatEditsAsCausalPackages"`
	Checks           []Check           `json:"checks"`
	OK               bool              `json:"ok"`
	Versions         []VersionMeta     `json:"versions"`
	AppliedPackages  []string          `json:"appliedPackages"`
	PackageConflicts []ConflictReport  `json:"packageConflicts,omitempty"`
	Revert           *RetractionReport `json:"revert,omitempty"`
	Final            *Snapshot         `json:"final,omitempty"`
	ReplayChecks     []ReplayCheck     `json:"replayChecks"`
}

// LoadScenarioFile reads and decodes a scenario JSON file.
func LoadScenarioFile(path string) (*Scenario, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var sc Scenario
	if err := json.Unmarshal(b, &sc); err != nil {
		return nil, fmt.Errorf("parse scenario %s: %w", path, err)
	}
	return &sc, nil
}

// RunScenario executes a fixture against a fresh in-memory service and returns
// a full report including replay verification.
func RunScenario(sc Scenario) (*ScenarioReport, error) {
	svc := NewWithRows(sc.Rows)
	rep := &ScenarioReport{
		Name:         sc.Name,
		DeclaredBase: sc.Base,
		Checks:       []Check{},
	}

	applyPkg := func(pkg Package) {
		v, conflicts, err := svc.ApplyPackage(pkg)
		if err != nil {
			rep.Checks = append(rep.Checks, Check{
				Name:   "apply:" + pkg.PackageID(),
				OK:     false,
				Detail: "validation error: " + err.Error(),
			})
			return
		}
		if conflicts != nil {
			rep.PackageConflicts = append(rep.PackageConflicts, *conflicts)
			rep.Checks = append(rep.Checks, Check{
				Name:   "apply-conflict:" + pkg.PackageID(),
				OK:     true,
				Detail: conflicts.Error(),
			})
			return
		}
		rep.AppliedPackages = append(rep.AppliedPackages, pkg.PackageID())
		_ = v
	}

	for _, pkg := range sc.Packages {
		applyPkg(pkg)
	}

	if len(sc.Edits) > 0 {
		rep.FlatEditsAsChain = true
		for i, e := range sc.Edits {
			pid := "chain-" + e.ID
			if e.ID == "" {
				pid = fmt.Sprintf("chain-edit-%d", i+1)
			}
			author := e.Author
			if author == "" {
				author = "offline-advisor"
			}
			applyPkg(Package{
				ID:          pid,
				Author:      author,
				BaseVersion: svc.HeadID(),
				Edits:       []Edit{e},
			})
		}
	}

	if sc.Revert != "" {
		ver := svc.HeadID()
		if sc.RevertVersion != nil {
			ver = *sc.RevertVersion
		}
		sim, err := svc.SimulateRetraction(ver, sc.Revert)
		if err != nil {
			return nil, fmt.Errorf("simulate revert %q: %w", sc.Revert, err)
		}
		execute := true
		if sc.ExecuteRevert != nil {
			execute = *sc.ExecuteRevert
		}
		if execute {
			_, rr, err := svc.Retract(ver, sc.Revert)
			if err != nil {
				return nil, fmt.Errorf("retract %q: %w", sc.Revert, err)
			}
			rep.Revert = rr
		} else {
			rep.Revert = sim
		}
	}

	rep.Versions = svc.ListVersions()
	rep.Final = svc.Head().Snapshot
	rep.ReplayChecks = svc.VerifyReplay()
	rep.Checks = append(rep.Checks, Check{
		Name:   "full-prefix-replay",
		OK:     AllReplayChecksOK(rep.ReplayChecks),
		Detail: fmt.Sprintf("%d version(s) replayed", len(rep.ReplayChecks)),
	})

	if sc.Expect != nil {
		addExpectations(rep, sc.Expect)
	}

	rep.OK = true
	for _, c := range rep.Checks {
		if !c.OK {
			rep.OK = false
		}
	}
	return rep, nil
}

func addExpectations(rep *ScenarioReport, ex *ScenarioExpect) {
	if rep.Revert != nil {
		if ex.RevertOK {
			rep.Checks = append(rep.Checks, Check{
				Name: "expect:revert-ok", OK: rep.Revert.OK,
				Detail: revertSummary(rep.Revert),
			})
		}
		if ex.RevertConflict {
			rep.Checks = append(rep.Checks, Check{
				Name: "expect:revert-conflict", OK: !rep.Revert.OK && rep.Revert.Conflict != nil,
				Detail: revertSummary(rep.Revert),
			})
		}
	}
	if len(ex.FinalFields) > 0 && rep.Final != nil {
		idx := rep.Final.Index()
		for row, fields := range ex.FinalFields {
			it, ok := idx[row]
			if !ok {
				rep.Checks = append(rep.Checks, Check{
					Name: fmt.Sprintf("expect:field:%s", row), OK: false, Detail: "row missing"})
				continue
			}
			for f, want := range fields {
				got := it.FieldValue(f)
				rep.Checks = append(rep.Checks, Check{
					Name:   fmt.Sprintf("expect:field:%s.%s", row, f),
					OK:     got == want,
					Detail: fmt.Sprintf("want %q got %q", want, got),
				})
			}
		}
	}
	if len(ex.FinalOrder) > 0 && rep.Final != nil {
		ok := equalStringSlices(ex.FinalOrder, rep.Final.Order)
		rep.Checks = append(rep.Checks, Check{
			Name:   "expect:final-order",
			OK:     ok,
			Detail: fmt.Sprintf("want %v got %v", ex.FinalOrder, rep.Final.Order),
		})
	}
	if len(ex.ConflictKinds) > 0 {
		got := map[string]bool{}
		for _, cr := range rep.PackageConflicts {
			for _, c := range cr.Conflicts {
				got[string(c.Kind)] = true
			}
		}
		for _, k := range ex.ConflictKinds {
			rep.Checks = append(rep.Checks, Check{
				Name:   "expect:conflict-kind:" + k,
				OK:     got[k],
				Detail: fmt.Sprintf("kinds present: %v", mapKeysBool(got)),
			})
		}
	}
}

func revertSummary(r *RetractionReport) string {
	if r == nil {
		return "no revert"
	}
	if r.OK {
		if r.NewVersion > 0 {
			return fmt.Sprintf("retraction of %s succeeded (new version %d, hash %s)", r.Target, r.NewVersion, r.PreviewHash)
		}
		return fmt.Sprintf("simulated retraction of %s is applicable (preview hash %s)", r.Target, r.PreviewHash)
	}
	if r.Conflict != nil {
		return fmt.Sprintf("retraction of %s blocked by %d dependency edge(s)", r.Target, len(r.Conflict.Blockers))
	}
	return "retraction report without outcome"
}

func equalStringSlices(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func mapKeysBool(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}
