package estimate

import (
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"
)

// VersionKind identifies how a version was produced.
type VersionKind string

const (
	KindInit       VersionKind = "init"
	KindPackage    VersionKind = "package"
	KindRetraction VersionKind = "retraction"
)

// VersionMeta is the immutable metadata of a stored version.
type VersionMeta struct {
	ID            int64       `json:"id"`
	Kind          VersionKind `json:"kind"`
	PackageID     string      `json:"packageId,omitempty"`
	Author        string      `json:"author,omitempty"`
	BaseVersion   int64       `json:"baseVersion"`
	EditIDs       []string    `json:"editIds,omitempty"`
	RetractedEdit string      `json:"retractedEdit,omitempty"`
	CreatedAt     time.Time   `json:"createdAt"`
	Stats         *MergeStats `json:"stats,omitempty"`
}

// Version is one immutable point in the quotation history.
type Version struct {
	Meta     VersionMeta `json:"meta"`
	Snapshot *Snapshot   `json:"snapshot"`
}

// Service is the concurrency-safe quotation service.
//
// The store is append-only: every accepted package and every executed
// retraction appends a new version with a full snapshot. Old versions are never
// mutated or removed, so pre-retraction views stay readable forever.
type Service struct {
	mu sync.RWMutex

	initial  *Snapshot
	versions []*Version
	byID     map[int64]*Version

	edits     map[string]*editRec
	editOrder []*editRec
	pkgs      map[string]bool
	nextSeq   int
}

// New creates a service seeded with the given initial quotation (version 0).
func New(initial *Snapshot) *Service {
	if initial == nil {
		initial = &Snapshot{Rows: []Item{}, Order: []string{}}
	}
	init := initial.Clone()
	init.Version = 0
	s := &Service{
		initial: init.Clone(),
		byID:    map[int64]*Version{},
		edits:   map[string]*editRec{},
		pkgs:    map[string]bool{},
	}
	v0 := &Version{
		Meta: VersionMeta{
			ID:        0,
			Kind:      KindInit,
			CreatedAt: time.Now().UTC(),
		},
		Snapshot: init,
	}
	s.versions = append(s.versions, v0)
	s.byID[0] = v0
	return s
}

// NewWithRows is a convenience constructor from ordered rows.
func NewWithRows(rows []Item) *Service {
	order := make([]string, 0, len(rows))
	cp := make([]Item, len(rows))
	for i, r := range rows {
		cp[i] = r.Clone()
		order = append(order, r.ID)
	}
	return New(&Snapshot{Rows: cp, Order: order})
}

// HeadID returns the current head version id.
func (s *Service) HeadID() int64 {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return int64(len(s.versions) - 1)
}

// Head returns a deep copy of the current head version.
func (s *Service) Head() *Version {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.cloneVersion(s.versions[len(s.versions)-1])
}

// GetVersion returns a deep copy of the requested version.
func (s *Service) GetVersion(id int64) (*Version, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	v, ok := s.byID[id]
	if !ok {
		return nil, fmt.Errorf("version %d not found", id)
	}
	return s.cloneVersion(v), nil
}

func (s *Service) cloneVersion(v *Version) *Version {
	m := v.Meta
	m.EditIDs = append([]string(nil), v.Meta.EditIDs...)
	if v.Meta.Stats != nil {
		st := *v.Meta.Stats
		m.Stats = &st
	}
	return &Version{Meta: m, Snapshot: v.Snapshot.Clone()}
}

// ListVersions returns metadata for every version in append order.
func (s *Service) ListVersions() []VersionMeta {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]VersionMeta, 0, len(s.versions))
	for _, v := range s.versions {
		m := v.Meta
		m.EditIDs = append([]string(nil), v.Meta.EditIDs...)
		out = append(out, m)
	}
	return out
}

// ApplyPackage validates, merges and appends a package.
//
// Validation errors (unknown base, malformed edits, duplicate ids) return a
// non-nil error. Merge conflicts return a non-nil *ConflictReport and leave
// the service state untouched. On success the new version is returned.
func (s *Service) ApplyPackage(pkg Package) (*Version, *ConflictReport, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	pid := strings.TrimSpace(pkg.PackageID())
	if pid == "" {
		return nil, nil, errors.New("package is missing packageId/id")
	}
	if s.pkgs[pid] {
		return nil, nil, fmt.Errorf("package %q has already been applied", pid)
	}
	base, ok := s.byID[pkg.BaseVersion]
	if !ok {
		return nil, nil, fmt.Errorf("base version %d does not exist", pkg.BaseVersion)
	}

	norms := make([]*NormEdit, 0, len(pkg.Edits))
	seenInPkg := map[string]bool{}
	for i, e := range pkg.Edits {
		n, err := e.Normalize()
		if err != nil {
			return nil, nil, fmt.Errorf("package %s edit #%d: %w", pid, i+1, err)
		}
		if seenInPkg[n.ID] {
			return nil, nil, fmt.Errorf("package %s contains duplicate edit id %q", pid, n.ID)
		}
		seenInPkg[n.ID] = true
		if _, exists := s.edits[n.ID]; exists {
			return nil, nil, fmt.Errorf("edit id %q already exists in accepted history", n.ID)
		}
		norms = append(norms, n)
	}

	// Sequential precondition check against the declared base plus intra-bundle
	// adds/deletes, so bundles that reference rows introduced inside the same
	// package are accepted while genuinely missing targets are rejected.
	if err := validateBundle(norms, base.Snapshot); err != nil {
		return nil, nil, fmt.Errorf("package %s cannot be based on v%d: %w", pid, pkg.BaseVersion, err)
	}

	pkgVer := int64(len(s.versions))
	cand, err := s.enrichLocked(pkg, norms, pkgVer, base.Snapshot)
	if err != nil {
		return nil, nil, err
	}

	all := make([]*editRec, 0, len(s.editOrder)+len(cand))
	all = append(all, s.editOrder...)
	all = append(all, cand...)

	mr := Merge(s.initial, all)
	if len(mr.Conflicts) > 0 {
		return nil, &ConflictReport{
			PackageID: pid,
			Base:      pkg.BaseVersion,
			Conflicts: mr.Conflicts,
		}, nil
	}

	snap := mr.Snapshot
	snap.Version = pkgVer
	editIDs := make([]string, 0, len(cand))
	for _, r := range cand {
		editIDs = append(editIDs, r.id)
	}
	v := &Version{
		Meta: VersionMeta{
			ID:          pkgVer,
			Kind:        KindPackage,
			PackageID:   pid,
			Author:      pkg.Author,
			BaseVersion: pkg.BaseVersion,
			EditIDs:     editIDs,
			CreatedAt:   time.Now().UTC(),
			Stats:       &mr.Stats,
		},
		Snapshot: snap,
	}
	s.versions = append(s.versions, v)
	s.byID[pkgVer] = v
	s.pkgs[pid] = true
	for _, r := range cand {
		s.edits[r.id] = r
		s.editOrder = append(s.editOrder, r)
	}
	return s.cloneVersion(v), nil, nil
}

// validateBundle walks the package edits in listed order against the base
// snapshot to verify row/anchor existence and add-id uniqueness.
func validateBundle(norms []*NormEdit, base *Snapshot) error {
	present := map[string]bool{}
	for _, it := range base.Rows {
		present[it.ID] = true
	}
	for _, id := range base.Order {
		present[id] = true
	}
	for _, n := range norms {
		switch n.Op {
		case OpAdd:
			if present[n.RowID] {
				return fmt.Errorf("add row %q already exists", n.RowID)
			}
			present[n.RowID] = true
		case OpDelete:
			if !present[n.RowID] {
				return fmt.Errorf("delete targets missing row %q", n.RowID)
			}
			present[n.RowID] = false
		case OpUpdate, OpMove:
			if !present[n.RowID] {
				return fmt.Errorf("edit %s targets missing row %q", n.ID, n.RowID)
			}
		}
		if n.Anchor != "" && !present[n.Anchor] {
			return fmt.Errorf("edit %s anchors missing row %q", n.ID, n.Anchor)
		}
	}
	return nil
}

// enrichLocked records the baseline each edit depends on: canonical field
// values and the full base order. Caller holds the write lock.
func (s *Service) enrichLocked(pkg Package, norms []*NormEdit, pkgVer int64, base *Snapshot) ([]*editRec, error) {
	idx := base.Index()
	recs := make([]*editRec, 0, len(norms))
	for i, n := range norms {
		r := &editRec{
			norm:      n,
			id:        n.ID,
			author:    pkg.Author,
			seq:       s.nextSeq + i,
			pkgVer:    pkgVer,
			pkgID:     strings.TrimSpace(pkg.PackageID()),
			index:     i,
			baseVer:   pkg.BaseVersion,
			baseVals:  map[string]string{},
			baseOrder: append([]string(nil), base.Order...),
		}
		if n.Op == OpUpdate {
			it, ok := idx[n.RowID]
			if !ok {
				return nil, fmt.Errorf("package %s edit %s: base v%d has no row %q",
					pkg.PackageID(), n.ID, pkg.BaseVersion, n.RowID)
			}
			for f := range n.Fields {
				r.baseVals[fieldKey(n.RowID, f)] = it.FieldValue(f)
			}
		}
		recs = append(recs, r)
	}
	s.nextSeq += len(norms)
	return recs, nil
}

// RowEvent is one edit touching a row.
type RowEvent struct {
	Version   int64             `json:"version"`
	Seq       int               `json:"seq"`
	EditID    string            `json:"editId"`
	PackageID string            `json:"packageId"`
	Author    string            `json:"author,omitempty"`
	Op        string            `json:"op"`
	Fields    map[string]string `json:"fields,omitempty"`
	Anchor    string            `json:"anchor,omitempty"`
	Where     string            `json:"where,omitempty"`
}

// RowHistory returns all accepted edits that target the given stable row id,
// in acceptance order.
func (s *Service) RowHistory(rowID string) []RowEvent {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := []RowEvent{}
	for _, r := range s.editOrder {
		if r.norm.RowID != rowID {
			continue
		}
		ev := RowEvent{
			Version:   r.pkgVer,
			Seq:       r.seq,
			EditID:    r.id,
			PackageID: r.pkgID,
			Author:    r.author,
			Op:        string(r.norm.Op),
			Anchor:    r.norm.Anchor,
			Where:     string(r.norm.Where),
		}
		if len(r.norm.Fields) > 0 {
			ev.Fields = map[string]string{}
			for k, v := range r.norm.Fields {
				ev.Fields[k] = v
			}
		}
		out = append(out, ev)
	}
	return out
}

// DiffVersions compares two stored versions.
func (s *Service) DiffVersions(a, b int64) (*Diff, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	va, ok := s.byID[a]
	if !ok {
		return nil, fmt.Errorf("version %d not found", a)
	}
	vb, ok := s.byID[b]
	if !ok {
		return nil, fmt.Errorf("version %d not found", b)
	}
	return DiffSnapshots(va.Snapshot, vb.Snapshot), nil
}

// DiffSnapshots computes the structured comparison of two snapshots.
func DiffSnapshots(a, b *Snapshot) *Diff {
	da := a.Index()
	db := b.Index()
	d := &Diff{FromVersion: a.Version, ToVersion: b.Version}

	for id, ib := range db {
		if _, ok := da[id]; !ok {
			d.Added = append(d.Added, ib.Clone())
		}
	}
	for id, ia := range da {
		if _, ok := db[id]; !ok {
			d.Removed = append(d.Removed, ia.Clone())
		}
	}
	for id, ib := range db {
		ia, ok := da[id]
		if !ok {
			continue
		}
		rd := RowDiff{ID: id, FromPosition: a.Position(id), ToPosition: b.Position(id)}
		fieldSet := map[string]bool{FieldQuantity: true, FieldNote: true}
		for f := range ia.Fields {
			fieldSet[f] = true
		}
		for f := range ib.Fields {
			fieldSet[f] = true
		}
		fields := make([]string, 0, len(fieldSet))
		for f := range fieldSet {
			fields = append(fields, f)
		}
		// Canonical field order: quantity, note, then alphabetical extras.
		sort.Slice(fields, func(i, j int) bool {
			rank := func(f string) int {
				switch f {
				case FieldQuantity:
					return 0
				case FieldNote:
					return 1
				default:
					return 2
				}
			}
			ri, rj := rank(fields[i]), rank(fields[j])
			if ri != rj {
				return ri < rj
			}
			return fields[i] < fields[j]
		})
		for _, f := range fields {
			ov := ia.FieldValue(f)
			nv := ib.FieldValue(f)
			if ov != nv {
				rd.FieldChanges = append(rd.FieldChanges, FieldChange{Field: f, Old: ov, New: nv})
			}
		}
		rd.Moved = rd.FromPosition != rd.ToPosition
		if len(rd.FieldChanges) > 0 || rd.Moved {
			d.Changed = append(d.Changed, rd)
		}
	}
	sort.Slice(d.Added, func(i, j int) bool { return d.Added[i].ID < d.Added[j].ID })
	sort.Slice(d.Removed, func(i, j int) bool { return d.Removed[i].ID < d.Removed[j].ID })
	sort.Slice(d.Changed, func(i, j int) bool { return d.Changed[i].ID < d.Changed[j].ID })
	return d
}

// ReplayCheck is the result of recomputing one stored version from the edit log.
type ReplayCheck struct {
	Version int64  `json:"version"`
	Kind    string `json:"kind"`
	OK      bool   `json:"ok"`
	Detail  string `json:"detail,omitempty"`
}

// effectiveRecsLocked returns the edit set whose replay materializes the given
// version. Package versions contain every package edit with result version <=
// their id; retraction versions inherit their base version's effective set
// with the retracted edit removed (so chained retractions compose). Caller
// holds the read or write lock.
func (s *Service) effectiveRecsLocked(v *Version) []*editRec {
	switch v.Meta.Kind {
	case KindInit:
		return nil
	case KindPackage:
		out := make([]*editRec, 0, len(s.editOrder))
		for _, r := range s.editOrder {
			if r.pkgVer <= v.Meta.ID {
				out = append(out, r)
			}
		}
		return out
	case KindRetraction:
		base, ok := s.byID[v.Meta.BaseVersion]
		if !ok {
			return nil
		}
		baseRecs := s.effectiveRecsLocked(base)
		out := make([]*editRec, 0, len(baseRecs))
		for _, r := range baseRecs {
			if r.id != v.Meta.RetractedEdit {
				out = append(out, r)
			}
		}
		return out
	}
	return nil
}

// VerifyReplay recomputes every stored version from its effective edit prefix
// using the same deterministic kernel and compares it with the stored snapshot.
func (s *Service) VerifyReplay() []ReplayCheck {
	s.mu.RLock()
	defer s.mu.RUnlock()
	checks := make([]ReplayCheck, 0, len(s.versions))
	for _, v := range s.versions {
		chk := ReplayCheck{Version: v.Meta.ID, Kind: string(v.Meta.Kind)}
		if v.Meta.Kind == KindInit {
			chk.OK = true
			chk.Detail = "initial snapshot"
			checks = append(checks, chk)
			continue
		}
		recs := s.effectiveRecsLocked(v)
		mr := Merge(s.initial, recs)
		if len(mr.Conflicts) > 0 {
			chk.OK = false
			chk.Detail = fmt.Sprintf("replay produced %d conflict(s): %s",
				len(mr.Conflicts), mr.Conflicts[0].Detail)
			checks = append(checks, chk)
			continue
		}
		mr.Snapshot.Version = v.Meta.ID
		if snapshotContentHash(mr.Snapshot) == snapshotContentHash(v.Snapshot) {
			chk.OK = true
			chk.Detail = "full-prefix replay matches stored snapshot"
		} else {
			chk.OK = false
			chk.Detail = "replay snapshot differs from stored version"
		}
		checks = append(checks, chk)
	}
	return checks
}

// AllReplayChecksOK reports whether every version replay matches.
func AllReplayChecksOK(checks []ReplayCheck) bool {
	for _, c := range checks {
		if !c.OK {
			return false
		}
	}
	return true
}
