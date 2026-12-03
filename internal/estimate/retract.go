package estimate

import (
	"fmt"
	"sort"
	"time"
)

// DependencyEdge is one minimal evidence link explaining why a retraction is
// blocked: the retracted edit (From) is explicitly relied upon by a later edit
// (To) through a row existence or order-position dependency.
type DependencyEdge struct {
	From    string      `json:"from"`
	To      string      `json:"to"`
	Kind    string      `json:"kind"` // row-exists | order-position
	Row     string      `json:"row,omitempty"`
	Detail  string      `json:"detail"`
	Witness []OrderEdge `json:"witness,omitempty"`
}

// RetractionConflict is returned when a retraction cannot be applied because
// later edits explicitly depend on the retracted row or position.
type RetractionConflict struct {
	Target   string           `json:"targetEdit"`
	Version  int64            `json:"version"`
	Blockers []DependencyEdge `json:"blockers"`
}

// RetractionReport is the deterministic result of a retraction simulation or
// execution.
type RetractionReport struct {
	Version     int64               `json:"version"`
	Target      string              `json:"targetEdit"`
	OK          bool                `json:"ok"`
	Preview     *Snapshot           `json:"preview,omitempty"`
	PreviewHash string              `json:"previewHash,omitempty"`
	Conflict    *RetractionConflict `json:"conflict,omitempty"`
	Evidence    []DependencyEdge    `json:"evidence,omitempty"`
	Stats       *MergeStats         `json:"stats,omitempty"`
	NewVersion  int64               `json:"newVersion,omitempty"`
}

// SimulateRetraction computes the retraction result without mutating the
// service. Repeated calls with the same (version, editID) return identical
// reports, including the minimal dependency evidence.
func (s *Service) SimulateRetraction(version int64, editID string) (*RetractionReport, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.retractionPlanLocked(version, editID)
}

// Retract executes a selective retraction at the given version. If the
// retraction is blocked by dependencies the service state is left unchanged
// and the returned report carries the conflict evidence. On success a new
// retraction version is appended; all prior versions remain readable.
func (s *Service) Retract(version int64, editID string) (*Version, *RetractionReport, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	rep, err := s.retractionPlanLocked(version, editID)
	if err != nil {
		return nil, nil, err
	}
	if !rep.OK {
		return nil, rep, nil
	}

	newID := int64(len(s.versions))
	snap := rep.Preview.Clone()
	snap.Version = newID
	v := &Version{
		Meta: VersionMeta{
			ID:            newID,
			Kind:          KindRetraction,
			BaseVersion:   version,
			RetractedEdit: editID,
			CreatedAt:     time.Now().UTC(),
			Stats:         rep.Stats,
		},
		Snapshot: snap,
	}
	s.versions = append(s.versions, v)
	s.byID[newID] = v
	rep.NewVersion = newID
	return s.cloneVersion(v), rep, nil
}

func (s *Service) retractionPlanLocked(version int64, editID string) (*RetractionReport, error) {
	v, ok := s.byID[version]
	if !ok {
		return nil, fmt.Errorf("version %d not found", version)
	}

	// The effective edit set of the target version already accounts for any
	// earlier retractions in its ancestry, so chained retractions compose.
	prefix := s.effectiveRecsLocked(v)
	var target *editRec
	for _, r := range prefix {
		if r.id == editID {
			target = r
			break
		}
	}
	if target == nil {
		return nil, fmt.Errorf("edit %q is not part of version %d (it may already have been retracted)", editID, version)
	}

	rep := &RetractionReport{Version: version, Target: editID}

	blockers := findRetractionBlockers(target, prefix)
	if len(blockers) > 0 {
		// Build the order graph only when positional evidence is needed.
		g := buildOrderGraph(s.initial, prefix)
		for i := range blockers {
			if blockers[i].Kind == "order-position" {
				blockers[i].Witness = witnessEdges(g, target.id, blockers[i].To)
			}
		}
		rep.OK = false
		rep.Evidence = blockers
		rep.Conflict = &RetractionConflict{
			Target:   editID,
			Version:  version,
			Blockers: blockers,
		}
		return rep, nil
	}

	kept := make([]*editRec, 0, len(prefix)-1)
	for _, r := range prefix {
		if r.id != editID {
			kept = append(kept, r)
		}
	}
	mr := Merge(s.initial, kept)
	if len(mr.Conflicts) > 0 {
		// Defensive: an accepted prefix was clean, so removing an edit can only
		// remove constraints. If the kernel still reports something, surface it
		// as a blocking conflict and keep state.
		rep.OK = false
		ev := []DependencyEdge{{
			From:   editID,
			To:     "",
			Kind:   "kernel-conflict",
			Detail: mr.Conflicts[0].Detail,
		}}
		rep.Evidence = ev
		rep.Conflict = &RetractionConflict{Target: editID, Version: version, Blockers: ev}
		return rep, nil
	}

	snap := mr.Snapshot
	snap.Version = version
	rep.OK = true
	rep.Preview = snap.Clone()
	rep.PreviewHash = snapshotContentHash(snap)
	st := mr.Stats
	rep.Stats = &st
	return rep, nil
}

// findRetractionBlockers returns the minimal direct dependency edges from the
// retracted edit to later edits that explicitly rely on its row or position.
//
// Field writes are independent at field granularity: later writes to other
// fields (or even the same field as a fresh assignment) replay without the
// retracted edit, so they never block. Only row existence (add/delete effects)
// and order position (a later order edit anchoring on the moved row) block.
func findRetractionBlockers(target *editRec, prefix []*editRec) []DependencyEdge {
	var out []DependencyEdge

	for _, r := range prefix {
		if r.seq <= target.seq || r.id == target.id {
			continue
		}
		n := r.norm
		var kind, row, detail string

		switch target.norm.Op {
		case OpAdd:
			switch {
			case n.RowID == target.norm.RowID:
				kind = "row-exists"
				row = target.norm.RowID
				detail = fmt.Sprintf(
					"later edit %s (%s) operates on row %q that only exists because retracted edit %s added it",
					r.id, n.Op, row, target.id)
			case n.Anchor == target.norm.RowID:
				kind = "row-exists"
				row = target.norm.RowID
				detail = fmt.Sprintf(
					"later order edit %s anchors on row %q created by retracted add %s",
					r.id, row, target.id)
			}
		case OpDelete:
			if n.RowID == target.norm.RowID || n.Anchor == target.norm.RowID {
				kind = "row-exists"
				row = target.norm.RowID
				detail = fmt.Sprintf(
					"later edit %s references row %q whose deletion by %s is being retracted",
					r.id, row, target.id)
			}
		case OpMove:
			R := target.norm.RowID
			if (n.Op == OpMove || n.Op == OpAdd) && n.Anchor == R {
				kind = "order-position"
				row = R
				detail = fmt.Sprintf(
					"later order edit %s places %s relative to row %q; that anchor position is the result of retracted move %s",
					r.id, n.RowID, R, target.id)
			}
		}

		if kind == "" {
			continue
		}
		de := DependencyEdge{From: target.id, To: r.id, Kind: kind, Row: row, Detail: detail}
		out = append(out, de)
	}

	sort.SliceStable(out, func(i, j int) bool {
		if out[i].To != out[j].To {
			return out[i].To < out[j].To
		}
		if out[i].Kind != out[j].Kind {
			return out[i].Kind < out[j].Kind
		}
		return out[i].Row < out[j].Row
	})
	return out
}

// witnessEdges returns the order graph edges contributed by either edit, which
// are the minimal concrete evidence of the positional dependency.
func witnessEdges(g *orderGraph, editA, editB string) []OrderEdge {
	var out []OrderEdge
	for _, e := range g.edgeList() {
		hit := false
		for _, id := range e.EditIDs {
			if id == editA || id == editB {
				hit = true
				break
			}
		}
		if hit {
			out = append(out, e)
		}
	}
	return out
}
