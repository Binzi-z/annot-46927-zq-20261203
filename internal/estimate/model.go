// Package estimate implements a versioned quotation (估价单) merge service.
//
// Advisors work offline on the same quotation, each submitting an edit package
// based on a specific historical version. The package kernel merges edits
// deterministically, rejects whole packages when it detects concurrent
// delete/modify on one row, divergent writes to the same field, or a cycle in
// the merged order constraints.
//
// Every accepted package produces an immutable version with a full snapshot.
// Selective retraction of one earlier edit is computed by a full deterministic
// replay of the version prefix with that edit removed; edits that explicitly
// depend on the retracted row or position turn the retraction into a conflict
// without changing state.
package estimate

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
)

// Field names understood by the kernel. Quantity and note are the first-class
// fields of a quotation line; any other field (for example "price" under a new
// pricing policy) is carried in Item.Fields and tracked with the same
// field-level baseline/conflict rules.
const (
	FieldQuantity = "quantity"
	FieldNote     = "note"
)

// OpKind is the normalized operation type of one edit.
type OpKind string

const (
	OpAdd    OpKind = "add"
	OpDelete OpKind = "delete"
	OpUpdate OpKind = "update"
	OpMove   OpKind = "move"
)

// Place describes where a row is placed relative to an anchor.
type Place string

const (
	PlaceAfter  Place = "after"
	PlaceBefore Place = "before"
	PlaceFirst  Place = "first"
	PlaceLast   Place = "last"
)

// Item is one quotation line with a stable identity.
type Item struct {
	ID       string            `json:"id"`
	Quantity int64             `json:"quantity"`
	Note     string            `json:"note"`
	Fields   map[string]string `json:"fields,omitempty"`
}

// Clone returns a deep copy of the item.
func (i Item) Clone() Item {
	cp := i
	if i.Fields != nil {
		cp.Fields = make(map[string]string, len(i.Fields))
		for k, v := range i.Fields {
			cp.Fields[k] = v
		}
	}
	return cp
}

// FieldValue returns the canonical string encoding of a field. Quantity is
// encoded as a decimal integer so baselines and conflicts compare equal values
// regardless of JSON number formatting.
func (i Item) FieldValue(field string) string {
	switch field {
	case FieldQuantity:
		return strconv.FormatInt(i.Quantity, 10)
	case FieldNote:
		return i.Note
	default:
		if i.Fields != nil {
			return i.Fields[field]
		}
		return ""
	}
}

// SetField assigns a canonical string value to a field.
func (i *Item) SetField(field, value string) error {
	switch field {
	case FieldQuantity:
		n, err := strconv.ParseInt(strings.TrimSpace(value), 10, 64)
		if err != nil {
			return fmt.Errorf("quantity %q is not an integer: %w", value, err)
		}
		i.Quantity = n
	case FieldNote:
		i.Note = value
	default:
		if i.Fields == nil {
			i.Fields = map[string]string{}
		}
		i.Fields[field] = value
	}
	return nil
}

// Snapshot is a fully materialized quotation version. Rows is the ordered
// projection; Order is the same sequence of stable row IDs.
type Snapshot struct {
	Version int64    `json:"version"`
	Rows    []Item   `json:"rows"`
	Order   []string `json:"order"`
}

// Clone returns a deep copy of the snapshot.
func (s *Snapshot) Clone() *Snapshot {
	if s == nil {
		return nil
	}
	cp := &Snapshot{Version: s.Version, Order: append([]string(nil), s.Order...)}
	cp.Rows = make([]Item, len(s.Rows))
	for i, r := range s.Rows {
		cp.Rows[i] = r.Clone()
	}
	return cp
}

// Index builds an id -> item map.
func (s *Snapshot) Index() map[string]Item {
	m := make(map[string]Item, len(s.Rows))
	for _, r := range s.Rows {
		m[r.ID] = r
	}
	return m
}

// Position returns the index of a row in the order, or -1.
func (s *Snapshot) Position(id string) int {
	for i, rid := range s.Order {
		if rid == id {
			return i
		}
	}
	return -1
}

// Edit is the wire-level edit. It accepts both the canonical explicit shape
// (op/row/fields/anchor/where/item) and the compact fixture shape used by
// task/sample.json (id/row plus top-level quantity/note patches).
type Edit struct {
	ID     string `json:"id"`
	Author string `json:"author,omitempty"`
	Op     string `json:"op,omitempty"`
	Row    string `json:"row,omitempty"`
	// Compact field patches (sample.json compatibility).
	Quantity *int64            `json:"quantity,omitempty"`
	Note     *string           `json:"note,omitempty"`
	Fields   map[string]string `json:"fields,omitempty"`
	// Add payload alternatives.
	Item *Item `json:"item,omitempty"`
	// Placement for move / anchored add.
	Anchor string `json:"anchor,omitempty"`
	Where  string `json:"where,omitempty"`
	// Delete shorthand.
	Delete bool `json:"delete,omitempty"`
}

// NormEdit is the validated, normalized edit used by the kernel.
type NormEdit struct {
	ID     string
	Author string
	Op     OpKind
	// RowID is the target row for update/delete/move, and the new row id for add.
	RowID  string
	Fields map[string]string // update writes; add initial field values
	Item   *Item             // set when an add carries a full item
	Anchor string
	Where  Place
}

// Normalize validates the wire edit and returns its canonical form.
func (e Edit) Normalize() (*NormEdit, error) {
	n := &NormEdit{
		ID:     strings.TrimSpace(e.ID),
		Author: strings.TrimSpace(e.Author),
		Anchor: strings.TrimSpace(e.Anchor),
		Where:  Place(strings.ToLower(strings.TrimSpace(e.Where))),
		Fields: map[string]string{},
	}
	if n.ID == "" {
		return nil, fmt.Errorf("edit is missing id")
	}

	// Merge compact and generic field patches into canonical string values.
	for k, v := range e.Fields {
		n.Fields[k] = v
	}
	if e.Quantity != nil {
		n.Fields[FieldQuantity] = strconv.FormatInt(*e.Quantity, 10)
	}
	if e.Note != nil {
		n.Fields[FieldNote] = *e.Note
	}

	op := OpKind(strings.ToLower(strings.TrimSpace(e.Op)))
	if e.Delete {
		op = OpDelete
	}
	if op == "" {
		switch {
		case e.Item != nil:
			op = OpAdd
		case e.Anchor != "" || e.Where != "":
			op = OpMove
		case len(n.Fields) > 0 || e.Row != "":
			// Compact shape: a row plus field patches is an update.
			op = OpUpdate
		default:
			return nil, fmt.Errorf("edit %q has no recognizable operation", n.ID)
		}
	}
	n.Op = op

	switch op {
	case OpAdd:
		if e.Item != nil {
			it := e.Item.Clone()
			n.Item = &it
			if n.Item.ID == "" {
				n.Item.ID = strings.TrimSpace(e.Row)
			}
			n.RowID = n.Item.ID
			// Item fields become the initial field set.
			n.Fields = map[string]string{}
			n.Fields[FieldQuantity] = strconv.FormatInt(n.Item.Quantity, 10)
			n.Fields[FieldNote] = n.Item.Note
			for k, v := range n.Item.Fields {
				n.Fields[k] = v
			}
		} else {
			n.RowID = strings.TrimSpace(e.Row)
		}
		if n.RowID == "" {
			return nil, fmt.Errorf("add edit %q is missing new row id (row)", n.ID)
		}
		if n.Where == "" {
			if n.Anchor != "" {
				n.Where = PlaceAfter
			} else {
				n.Where = PlaceLast
			}
		}
		if err := validatePlace(n); err != nil {
			return nil, fmt.Errorf("edit %q: %w", n.ID, err)
		}
	case OpDelete:
		n.RowID = strings.TrimSpace(e.Row)
		if n.RowID == "" {
			return nil, fmt.Errorf("delete edit %q is missing row", n.ID)
		}
	case OpUpdate:
		n.RowID = strings.TrimSpace(e.Row)
		if n.RowID == "" {
			return nil, fmt.Errorf("update edit %q is missing row", n.ID)
		}
		if len(n.Fields) == 0 {
			return nil, fmt.Errorf("update edit %q writes no fields", n.ID)
		}
		for f, v := range n.Fields {
			if f == FieldQuantity {
				if _, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64); err != nil {
					return nil, fmt.Errorf("edit %q: bad quantity %q: %w", n.ID, v, err)
				}
			}
		}
	case OpMove:
		n.RowID = strings.TrimSpace(e.Row)
		if n.RowID == "" {
			return nil, fmt.Errorf("move edit %q is missing row", n.ID)
		}
		if n.Where == "" {
			if n.Anchor != "" {
				n.Where = PlaceAfter
			} else {
				return nil, fmt.Errorf("move edit %q needs anchor or where", n.ID)
			}
		}
		if err := validatePlace(n); err != nil {
			return nil, fmt.Errorf("edit %q: %w", n.ID, err)
		}
	default:
		return nil, fmt.Errorf("edit %q has unknown op %q", n.ID, op)
	}
	return n, nil
}

func validatePlace(n *NormEdit) error {
	switch n.Where {
	case PlaceAfter, PlaceBefore:
		if n.Anchor == "" {
			return fmt.Errorf("where=%s requires anchor", n.Where)
		}
		if n.Anchor == n.RowID {
			return fmt.Errorf("row cannot anchor to itself")
		}
	case PlaceFirst, PlaceLast:
		n.Anchor = ""
	default:
		return fmt.Errorf("unknown where %q", n.Where)
	}
	return nil
}

// Package is an edit bundle based on a specified version. JSON accepts both
// "base" (fixture/sample style) and "baseVersion".
type Package struct {
	ID          string `json:"packageId"`
	LegacyID    string `json:"id,omitempty"`
	Author      string `json:"author,omitempty"`
	BaseVersion int64  `json:"baseVersion"`
	LegacyBase  *int64 `json:"base,omitempty"`
	Edits       []Edit `json:"edits"`
}

// UnmarshalJSON implements the flexible package decoding.
func (p *Package) UnmarshalJSON(data []byte) error {
	type plain Package
	var raw struct {
		*plain
		ID          string `json:"id"`
		Base        *int64 `json:"base"`
		BaseVersion *int64 `json:"baseVersion"`
	}
	raw.plain = (*plain)(p)
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	if p.ID == "" {
		p.ID = raw.ID
	}
	if raw.BaseVersion != nil {
		p.BaseVersion = *raw.BaseVersion
	} else if raw.Base != nil {
		p.BaseVersion = *raw.Base
	}
	return nil
}

// PackageID returns the effective package id (packageId or legacy id).
func (p *Package) PackageID() string {
	if p.ID != "" {
		return p.ID
	}
	return p.LegacyID
}

// ConflictKind enumerates the whole-package rejection reasons.
type ConflictKind string

const (
	ConflictDeleteModify  ConflictKind = "delete-modify"
	ConflictFieldWrite    ConflictKind = "field-write"
	ConflictOrderCycle    ConflictKind = "order-cycle"
	ConflictAnchorDeleted ConflictKind = "anchor-deleted"
	ConflictRowLifecycle  ConflictKind = "row-lifecycle"
)

// Conflict describes one detected merge conflict. Edits is the sorted list of
// edit ids that form the conflict; Row/Field/Rows carry the implicated lines.
type Conflict struct {
	Kind   ConflictKind `json:"kind"`
	Row    string       `json:"row,omitempty"`
	Field  string       `json:"field,omitempty"`
	Rows   []string     `json:"rows,omitempty"`
	Edits  []string     `json:"edits"`
	Values []string     `json:"values,omitempty"`
	Detail string       `json:"detail"`
}

// ConflictReport is the set of conflicts that caused a package to be rejected.
type ConflictReport struct {
	PackageID string     `json:"packageId,omitempty"`
	Base      int64      `json:"baseVersion"`
	Conflicts []Conflict `json:"conflicts"`
}

func (r *ConflictReport) Error() string {
	var b strings.Builder
	fmt.Fprintf(&b, "package %s rejected with %d conflict(s):", r.PackageID, len(r.Conflicts))
	for _, c := range r.Conflicts {
		fmt.Fprintf(&b, "\n  - [%s] %s", c.Kind, c.Detail)
	}
	return b.String()
}

// OrderEdge is one directed precedence constraint in the merged order graph.
type OrderEdge struct {
	From    string   `json:"from"`
	To      string   `json:"to"`
	Kind    string   `json:"kind"` // backbone | anchor | closure
	EditIDs []string `json:"editIds,omitempty"`
}

// MergeStats are the deterministic counters reported by a kernel run.
type MergeStats struct {
	RowsInSnapshot  int64 `json:"rowsInSnapshot"`
	RowPasses       int64 `json:"rowPasses"`       // number of full row/order scans
	RowsRead        int64 `json:"rowsRead"`        // sum of row records inspected across passes
	FieldWrites     int64 `json:"fieldWrites"`     // normalized field writes processed
	FieldChanges    int64 `json:"fieldChanges"`    // writes that actually changed a value
	OrderEdits      int64 `json:"orderEdits"`      // move/anchored-add edits in the set
	OrderEdgesTotal int64 `json:"orderEdgesTotal"` // unique directed graph edges
	OrderDepEdges   int64 `json:"orderDepEdges"`   // edges contributed by order edits
}

// FieldChange is one old->new field value in a version diff.
type FieldChange struct {
	Field string `json:"field"`
	Old   string `json:"old"`
	New   string `json:"new"`
}

// RowDiff is the per-row comparison between two versions.
type RowDiff struct {
	ID           string        `json:"id"`
	FieldChanges []FieldChange `json:"fieldChanges,omitempty"`
	FromPosition int           `json:"fromPosition"`
	ToPosition   int           `json:"toPosition"`
	Moved        bool          `json:"moved"`
}

// Diff is the structured comparison of two snapshots.
type Diff struct {
	FromVersion int64     `json:"fromVersion"`
	ToVersion   int64     `json:"toVersion"`
	Added       []Item    `json:"added"`
	Removed     []Item    `json:"removed"`
	Changed     []RowDiff `json:"changed"`
}
