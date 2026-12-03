package estimate

import "fmt"

// SequentialReplay applies packages one after another with direct primitive
// operations against a mutable state. It is an independent, straightforward
// replay path used to cross-check the constraint kernel for strictly causal
// sequences (each package based on the previous result). It is not the
// arrival-independent merge path: for concurrent packages use Service/Merge.
func SequentialReplay(init *Snapshot, pkgs []Package) ([]*Snapshot, error) {
	state := init.Clone()
	state.Version = 0
	out := []*Snapshot{state.Clone()}
	for pi, pkg := range pkgs {
		for ei, e := range pkg.Edits {
			n, err := e.Normalize()
			if err != nil {
				return nil, fmt.Errorf("package %d edit %d: %w", pi, ei, err)
			}
			if err := applyPrimitive(state, n); err != nil {
				return nil, fmt.Errorf("package %s edit %s: %w", pkg.PackageID(), n.ID, err)
			}
		}
		state.Version = int64(pi + 1)
		out = append(out, state.Clone())
	}
	return out, nil
}

func rowPtr(st *Snapshot, id string) *Item {
	for i := range st.Rows {
		if st.Rows[i].ID == id {
			return &st.Rows[i]
		}
	}
	return nil
}

func removeID(order []string, id string) []string {
	out := order[:0]
	for _, x := range order {
		if x != id {
			out = append(out, x)
		}
	}
	return out
}

func indexOfID(order []string, id string) int {
	for i, x := range order {
		if x == id {
			return i
		}
	}
	return -1
}

// placeOrder inserts target according to the normalized placement. For moves
// the target is first removed from its old slot; for adds it is absent.
func placeOrder(order []string, n *NormEdit) []string {
	order = removeID(order, n.RowID)
	switch n.Where {
	case PlaceFirst:
		return append([]string{n.RowID}, order...)
	case PlaceLast:
		return append(order, n.RowID)
	case PlaceBefore:
		if i := indexOfID(order, n.Anchor); i >= 0 {
			out := make([]string, 0, len(order)+1)
			out = append(out, order[:i]...)
			out = append(out, n.RowID)
			out = append(out, order[i:]...)
			return out
		}
		return append(order, n.RowID)
	case PlaceAfter:
		fallthrough
	default:
		if i := indexOfID(order, n.Anchor); i >= 0 {
			out := make([]string, 0, len(order)+1)
			out = append(out, order[:i+1]...)
			out = append(out, n.RowID)
			out = append(out, order[i+1:]...)
			return out
		}
		return append(order, n.RowID)
	}
}

func applyPrimitive(st *Snapshot, n *NormEdit) error {
	switch n.Op {
	case OpAdd:
		it := Item{ID: n.RowID}
		for _, f := range sortedKeys(n.Fields) {
			if err := it.SetField(f, n.Fields[f]); err != nil {
				return err
			}
		}
		st.Rows = append(st.Rows, it)
		st.Order = placeOrder(st.Order, n)
	case OpDelete:
		st.Order = removeID(st.Order, n.RowID)
		rows := st.Rows[:0]
		for _, r := range st.Rows {
			if r.ID != n.RowID {
				rows = append(rows, r)
			}
		}
		st.Rows = rows
	case OpUpdate:
		it := rowPtr(st, n.RowID)
		if it == nil {
			return fmt.Errorf("row %q not found", n.RowID)
		}
		for _, f := range sortedKeys(n.Fields) {
			if err := it.SetField(f, n.Fields[f]); err != nil {
				return err
			}
		}
	case OpMove:
		if rowPtr(st, n.RowID) == nil {
			return fmt.Errorf("moved row %q not found", n.RowID)
		}
		if n.Anchor != "" && indexOfID(st.Order, n.Anchor) < 0 {
			return fmt.Errorf("anchor %q not found", n.Anchor)
		}
		st.Order = placeOrder(st.Order, n)
	}
	return nil
}
