package estimate

import (
	"container/heap"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
)

const fieldKeySep = "\x00"

// Sentinel vertices for first/last placement constraints.
const (
	startSentinel = "\x00__start__"
	endSentinel   = "\x00__end__"
)

func fieldKey(row, field string) string { return row + fieldKeySep + field }

func splitFieldKey(k string) (row, field string) {
	i := strings.Index(k, fieldKeySep)
	return k[:i], k[i+1:]
}

func sortedKeys(m map[string]string) []string {
	ks := make([]string, 0, len(m))
	for k := range m {
		ks = append(ks, k)
	}
	sort.Strings(ks)
	return ks
}

func sortedIDs(a, b string) []string {
	if a <= b {
		return []string{a, b}
	}
	return []string{b, a}
}

func uniqueSortedStrings(in []string) []string {
	seen := map[string]bool{}
	out := make([]string, 0, len(in))
	for _, s := range in {
		if s == "" || seen[s] {
			continue
		}
		seen[s] = true
		out = append(out, s)
	}
	sort.Strings(out)
	return out
}

// editRec is an accepted-or-candidate edit enriched with the baseline it
// depends on: the field values and the full order of its package base version.
type editRec struct {
	norm      *NormEdit
	id        string
	author    string
	seq       int // global acceptance order (package order then edit index)
	pkgVer    int64
	pkgID     string
	index     int
	baseVer   int64
	baseVals  map[string]string // fieldKey(row,field) -> value at base version
	baseOrder []string          // order at base version
}

// concurrent reports whether two edits come from packages that were authored
// against versions that do not include each other's result. Packages in the
// same bundle are never concurrent (their listed order is authoritative).
func concurrent(a, b *editRec) bool {
	if a.pkgID == b.pkgID {
		return false
	}
	return a.baseVer < b.pkgVer && b.baseVer < a.pkgVer
}

// fieldWrite is one normalized field assignment with its recorded baseline.
type fieldWrite struct {
	rec   *editRec
	row   string
	field string
	value string
	base  string
}

// MergeResult is the outcome of a deterministic kernel run.
type MergeResult struct {
	Snapshot  *Snapshot
	Conflicts []Conflict
	Stats     MergeStats
	Edges     []OrderEdge
}

// Merge runs the deterministic merge kernel over an edit set rooted at init.
// It performs all conflict checks first; when any conflict exists the whole
// set is rejected and no snapshot is returned. On a clean set it materializes
// the canonical merged snapshot. The function is pure apart from its arguments
// and is safe to call repeatedly with the same inputs.
func Merge(init *Snapshot, recs []*editRec) *MergeResult {
	st := MergeStats{RowsInSnapshot: int64(len(init.Order))}
	res := &MergeResult{}

	ordered := make([]*editRec, len(recs))
	copy(ordered, recs)
	sort.SliceStable(ordered, func(i, j int) bool { return ordered[i].seq < ordered[j].seq })

	conflicts := []Conflict{}
	byRow := map[string][]*editRec{}
	fieldWrites := map[string][]fieldWrite{}
	var orderRecs []*editRec

	for _, r := range ordered {
		n := r.norm
		byRow[n.RowID] = append(byRow[n.RowID], r)
		switch n.Op {
		case OpUpdate:
			for _, f := range sortedKeys(n.Fields) {
				v := n.Fields[f]
				key := fieldKey(n.RowID, f)
				fieldWrites[key] = append(fieldWrites[key], fieldWrite{
					rec: r, row: n.RowID, field: f, value: v, base: r.baseVals[key],
				})
				st.FieldWrites++
			}
		case OpMove, OpAdd:
			orderRecs = append(orderRecs, r)
			st.OrderEdits++
		}
	}

	// --- Rule 1: concurrent delete vs modify (or add/delete lifecycle). -----
	deleteRows := map[string][]*editRec{}
	for row, rs := range byRow {
		var dels, touches, adds []*editRec
		for _, r := range rs {
			switch r.norm.Op {
			case OpDelete:
				dels = append(dels, r)
				deleteRows[row] = append(deleteRows[row], r)
			case OpUpdate, OpMove:
				touches = append(touches, r)
			case OpAdd:
				adds = append(adds, r)
			}
		}
		for _, d := range dels {
			for _, t := range touches {
				if !concurrent(d, t) {
					continue
				}
				conflicts = append(conflicts, Conflict{
					Kind:  ConflictDeleteModify,
					Row:   row,
					Edits: sortedIDs(d.id, t.id),
					Detail: fmt.Sprintf(
						"row %q is deleted by edit %s (package %s based on v%d) while edit %s (package %s based on v%d) modifies it concurrently",
						row, d.id, d.pkgID, d.baseVer, t.id, t.pkgID, t.baseVer),
				})
			}
			for _, a := range adds {
				if !concurrent(d, a) {
					continue
				}
				conflicts = append(conflicts, Conflict{
					Kind:  ConflictRowLifecycle,
					Row:   row,
					Edits: sortedIDs(d.id, a.id),
					Detail: fmt.Sprintf(
						"row %q is added by edit %s and deleted by concurrent edit %s",
						row, a.id, d.id),
				})
			}
		}
		if len(adds) > 1 {
			for i := 0; i < len(adds); i++ {
				for j := i + 1; j < len(adds); j++ {
					if adds[i].pkgID == adds[j].pkgID {
						continue
					}
					conflicts = append(conflicts, Conflict{
						Kind:  ConflictRowLifecycle,
						Row:   row,
						Edits: sortedIDs(adds[i].id, adds[j].id),
						Detail: fmt.Sprintf("stable row id %q is added twice by edits %s and %s",
							row, adds[i].id, adds[j].id),
					})
				}
			}
		}
	}

	// --- Rule 2: same field written to different values concurrently. -----
	for key, ws := range fieldWrites {
		row, field := splitFieldKey(key)
		for i := 0; i < len(ws); i++ {
			for j := i + 1; j < len(ws); j++ {
				a, b := ws[i], ws[j]
				if !concurrent(a.rec, b.rec) || a.value == b.value {
					continue
				}
				// Three-way refinement: a write that leaves the baseline value
				// untouched is a no-op and cannot clash with a real change.
				aChanged := a.value != a.base
				bChanged := b.value != b.base
				if !aChanged || !bChanged {
					continue
				}
				ids := sortedIDs(a.rec.id, b.rec.id)
				valueByEdit := map[string]string{a.rec.id: a.value, b.rec.id: b.value}
				vals := []string{valueByEdit[ids[0]], valueByEdit[ids[1]]}
				conflicts = append(conflicts, Conflict{
					Kind:   ConflictFieldWrite,
					Row:    row,
					Field:  field,
					Edits:  ids,
					Values: vals,
					Detail: fmt.Sprintf(
						"field %s of row %q receives different values %q (%s, baseline %q) and %q (%s, baseline %q) from concurrent edits",
						field, row, vals[0], ids[0], a.base, vals[1], ids[1], b.base),
				})
			}
		}
	}

	// --- Rule 3a: placement whose anchor was concurrently deleted. ---------
	for _, o := range orderRecs {
		anchor := o.norm.Anchor
		if anchor == "" {
			continue
		}
		for _, d := range deleteRows[anchor] {
			if !concurrent(o, d) {
				continue
			}
			conflicts = append(conflicts, Conflict{
				Kind:  ConflictAnchorDeleted,
				Row:   anchor,
				Edits: sortedIDs(d.id, o.id),
				Detail: fmt.Sprintf(
					"order edit %s places row %s relative to anchor %q, but edit %s deletes that anchor concurrently",
					o.id, o.norm.RowID, anchor, d.id),
			})
		}
	}

	// --- Order constraint graph + cycle detection. ------------------------
	g := buildOrderGraph(init, ordered)
	conflicts = append(conflicts, g.cycleConflicts()...)

	sortConflicts(conflicts)

	edgeList := g.edgeList()
	st.OrderEdgesTotal = int64(len(g.edges))
	for _, e := range edgeList {
		if len(e.EditIDs) > 0 {
			st.OrderDepEdges++
		}
	}
	res.Edges = edgeList
	res.Stats = st

	if len(conflicts) > 0 {
		res.Conflicts = conflicts
		return res
	}

	snap, err := materialize(init, ordered, g, &st)
	if err != nil {
		// A validated bundle should never reach this; keep the error visible
		// as a synthetic conflict rather than panicking.
		res.Conflicts = []Conflict{{
			Kind:   ConflictRowLifecycle,
			Edits:  []string{},
			Detail: "materialization failed: " + err.Error(),
		}}
		sortConflicts(res.Conflicts)
		return res
	}
	res.Snapshot = snap
	res.Stats = st
	return res
}

func sortConflicts(cs []Conflict) {
	sort.SliceStable(cs, func(i, j int) bool {
		if cs[i].Kind != cs[j].Kind {
			return cs[i].Kind < cs[j].Kind
		}
		if cs[i].Row != cs[j].Row {
			return cs[i].Row < cs[j].Row
		}
		return strings.Join(cs[i].Edits, ",") < strings.Join(cs[j].Edits, ",")
	})
}

// ---------------------------------------------------------------------------
// Order constraint graph
// ---------------------------------------------------------------------------

type orderGraph struct {
	edges     map[string]*OrderEdge
	adj       map[string]map[string]bool
	sortedAdj map[string][]string
	vertices  map[string]bool
}

func newOrderGraph() *orderGraph {
	return &orderGraph{
		edges:    map[string]*OrderEdge{},
		vertices: map[string]bool{},
	}
}

func edgeKey(from, to string) string { return from + fieldKeySep + to }

func (g *orderGraph) addVertex(v string) {
	if v == "" {
		return
	}
	g.vertices[v] = true
}

// addEdge adds a directed precedence constraint from -> to. editID is the edit
// that contributed it ("" for the backbone) and kind is backbone/anchor/closure.
// Adjacency is materialized once via rebuildAdj after the graph is complete,
// which keeps construction allocation-light for long backbone chains.
func (g *orderGraph) addEdge(from, to, kind, editID string) {
	if from == "" || to == "" || from == to {
		return
	}
	g.addVertex(from)
	g.addVertex(to)
	k := edgeKey(from, to)
	e, ok := g.edges[k]
	if !ok {
		e = &OrderEdge{From: from, To: to, Kind: kind}
		g.edges[k] = e
	}
	if editID != "" {
		already := false
		for _, id := range e.EditIDs {
			if id == editID {
				already = true
				break
			}
		}
		if !already {
			e.EditIDs = append(e.EditIDs, editID)
			sort.Strings(e.EditIDs)
		}
		if e.Kind == "backbone" && kind != "backbone" {
			e.Kind = kind
		}
	}
}

// rebuildAdj builds the adjacency maps and deterministically sorted neighbor
// lists from the final edge set.
func (g *orderGraph) rebuildAdj() {
	g.adj = make(map[string]map[string]bool, len(g.edges))
	g.sortedAdj = make(map[string][]string, len(g.vertices))
	for _, e := range g.edges {
		if g.adj[e.From] == nil {
			g.adj[e.From] = map[string]bool{}
		}
		g.adj[e.From][e.To] = true
	}
	for v := range g.vertices {
		ns := make([]string, 0, len(g.adj[v]))
		for w := range g.adj[v] {
			ns = append(ns, w)
		}
		sort.Strings(ns)
		g.sortedAdj[v] = ns
	}
}

func (g *orderGraph) edgeList() []OrderEdge {
	out := make([]OrderEdge, 0, len(g.edges))
	for _, e := range g.edges {
		cp := *e
		cp.EditIDs = append([]string(nil), e.EditIDs...)
		out = append(out, cp)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].From != out[j].From {
			return out[i].From < out[j].From
		}
		return out[i].To < out[j].To
	})
	return out
}

func (g *orderGraph) sortedNeighbors(v string) []string {
	if ns, ok := g.sortedAdj[v]; ok {
		return ns
	}
	ns := make([]string, 0, len(g.adj[v]))
	for n := range g.adj[v] {
		ns = append(ns, n)
	}
	sort.Strings(ns)
	return ns
}

// buildOrderGraph constructs the merged precedence graph:
//
//   - the V0 backbone chain encodes the canonical relative order of untouched
//     rows;
//   - a row with an effective placement (its last order edit in replay order)
//     has the backbone edges incident to its V0 slot removed, because the
//     move relocates it;
//   - each effective placement contributes an anchor edge plus an adjacency
//     closure edge derived from the baseline order that edit depended on, so
//     "move R after A" means insertion into the gap adjacent to A in that
//     baseline.
func buildOrderGraph(init *Snapshot, recs []*editRec) *orderGraph {
	g := newOrderGraph()

	// Backbone chain of the initial order.
	for i := 0; i+1 < len(init.Order); i++ {
		g.addEdge(init.Order[i], init.Order[i+1], "backbone", "")
	}
	for _, id := range init.Order {
		g.addVertex(id)
	}

	// Effective placement per target row: later replay order wins.
	effective := map[string]*editRec{}
	for _, r := range recs {
		n := r.norm
		if n.Op == OpMove || n.Op == OpAdd {
			effective[n.RowID] = r
		}
	}

	// Remove the old V0 slot edges of relocated rows.
	initPos := map[string]int{}
	for i, id := range init.Order {
		initPos[id] = i
	}
	for row := range effective {
		pos, inInit := initPos[row]
		if !inInit {
			continue
		}
		if pos > 0 {
			delete(g.edges, edgeKey(init.Order[pos-1], row))
		}
		if pos+1 < len(init.Order) {
			delete(g.edges, edgeKey(row, init.Order[pos+1]))
		}
	}

	// Add placement constraints with baseline-derived gap closure.
	for _, r := range effective {
		addPlacementEdges(g, r)
	}

	// Materialize adjacency once from the final edge set.
	g.rebuildAdj()
	return g
}

// addPlacementEdges records the anchor and closure constraints for one edit.
func addPlacementEdges(g *orderGraph, r *editRec) {
	n := r.norm
	target := n.RowID
	bo := r.baseOrder
	basePos := map[string]int{}
	for i, id := range bo {
		basePos[id] = i
	}

	switch n.Where {
	case PlaceAfter:
		g.addEdge(n.Anchor, target, "anchor", r.id)
		if i, ok := basePos[n.Anchor]; ok && i+1 < len(bo) {
			if succ := bo[i+1]; succ != target {
				g.addEdge(target, succ, "closure", r.id)
			}
		}
	case PlaceBefore:
		g.addEdge(target, n.Anchor, "anchor", r.id)
		if i, ok := basePos[n.Anchor]; ok && i > 0 {
			if pred := bo[i-1]; pred != target {
				g.addEdge(pred, target, "closure", r.id)
			}
		}
	case PlaceFirst:
		g.addEdge(startSentinel, target, "anchor", r.id)
		if len(bo) > 0 && bo[0] != target {
			g.addEdge(target, bo[0], "closure", r.id)
		}
	case PlaceLast:
		if len(bo) > 0 && bo[len(bo)-1] != target {
			g.addEdge(bo[len(bo)-1], target, "closure", r.id)
		}
		g.addEdge(target, endSentinel, "anchor", r.id)
	}
}

// cycleConflicts runs deterministic iterative DFS cycle extraction and returns
// one conflict per distinct directed cycle found. Iteration (rather than
// recursion) keeps a long backbone chain (tens of thousands of rows) from
// growing a deep goroutine stack.
func (g *orderGraph) cycleConflicts() []Conflict {
	var conflicts []Conflict
	reported := map[string]bool{} // canonical edge-set key

	color := map[string]int{} // 0 white, 1 gray, 2 black

	vertices := make([]string, 0, len(g.vertices))
	for v := range g.vertices {
		vertices = append(vertices, v)
	}
	sort.Strings(vertices)

	type frame struct {
		v    string
		next int
	}

	for _, root := range vertices {
		if color[root] != 0 {
			continue
		}
		color[root] = 1
		stack := []frame{{v: root}}
		path := []string{root}
		pathPos := map[string]int{root: 0}

		for len(stack) > 0 {
			top := &stack[len(stack)-1]
			neighbors := g.sortedNeighbors(top.v)
			if top.next < len(neighbors) {
				w := neighbors[top.next]
				top.next++
				switch color[w] {
				case 0:
					color[w] = 1
					pathPos[w] = len(path)
					path = append(path, w)
					stack = append(stack, frame{v: w})
				case 1:
					// Back edge from top.v to the gray vertex w closes a cycle.
					start := pathPos[w]
					cycleNodes := append(append([]string(nil), path[start:]...), w)
					key := cycleEdgeKey(cycleNodes, g)
					if !reported[key] {
						reported[key] = true
						conflicts = append(conflicts, cycleConflict(cycleNodes, g))
					}
				}
			} else {
				color[top.v] = 2
				delete(pathPos, top.v)
				path = path[:len(path)-1]
				stack = stack[:len(stack)-1]
			}
		}
	}
	return conflicts
}

func cycleEdgeKey(cycleNodes []string, g *orderGraph) string {
	keys := []string{}
	for i := 0; i+1 < len(cycleNodes); i++ {
		keys = append(keys, edgeKey(cycleNodes[i], cycleNodes[i+1]))
	}
	sort.Strings(keys)
	return strings.Join(keys, "|")
}

func cycleConflict(cycleNodes []string, g *orderGraph) Conflict {
	rowSet := map[string]bool{}
	editSet := map[string]bool{}
	var edgeDesc []string
	for i := 0; i+1 < len(cycleNodes); i++ {
		u, v := cycleNodes[i], cycleNodes[i+1]
		if u != startSentinel && u != endSentinel {
			rowSet[u] = true
		}
		if v != startSentinel && v != endSentinel {
			rowSet[v] = true
		}
		if e, ok := g.edges[edgeKey(u, v)]; ok {
			for _, id := range e.EditIDs {
				editSet[id] = true
			}
			edgeDesc = append(edgeDesc, u+"→"+v)
		}
	}
	rows := uniqueSortedStrings(mapKeys(rowSet))
	edits := uniqueSortedStrings(mapKeys(editSet))
	return Conflict{
		Kind:  ConflictOrderCycle,
		Rows:  rows,
		Edits: edits,
		Detail: fmt.Sprintf("merged order contains a cycle (%s) involving rows %s and edits %s",
			strings.Join(edgeDesc, ", "), strings.Join(rows, ", "), strings.Join(edits, ", ")),
	}
}

func mapKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

// topoNode is a Kahn heap item with the canonical deterministic priority:
// V0 rows by initial position, then new rows by stable id, sentinels last.
type topoNode struct {
	id    string
	group int
	pos   int
	index int
}

type topoHeap []topoNode

func (h topoHeap) Len() int { return len(h) }
func (h topoHeap) Less(i, j int) bool {
	if h[i].group != h[j].group {
		return h[i].group < h[j].group
	}
	if h[i].pos != h[j].pos {
		return h[i].pos < h[j].pos
	}
	return h[i].id < h[j].id
}
func (h topoHeap) Swap(i, j int) { h[i], h[j] = h[j], h[i] }
func (h *topoHeap) Push(x any)   { *h = append(*h, x.(topoNode)) }
func (h *topoHeap) Pop() any {
	old := *h
	n := len(old)
	x := old[n-1]
	*h = old[:n-1]
	return x
}

// topoOrder returns the canonical total order of live rows. Graph vertices that
// are not live (deleted rows / sentinels) are still processed so constraints
// through them stay consistent, but are omitted from the result.
func (g *orderGraph) topoOrder(initOrder []string, live map[string]bool, st *MergeStats) ([]string, error) {
	initPos := map[string]int{}
	for i, id := range initOrder {
		initPos[id] = i
	}
	indeg := map[string]int{}
	for v := range g.vertices {
		indeg[v] = 0
	}
	for _, e := range g.edges {
		indeg[e.To]++
	}

	h := &topoHeap{}
	for v := range g.vertices {
		if indeg[v] != 0 {
			continue
		}
		node := topoNode{id: v}
		switch {
		case v == startSentinel || v == endSentinel:
			node.group = 2
		default:
			if p, ok := initPos[v]; ok {
				node.group = 0
				node.pos = p
			} else {
				node.group = 1
				node.pos = 0
			}
		}
		heap.Push(h, node)
	}

	emitted := 0
	var order []string
	for h.Len() > 0 {
		n := heap.Pop(h).(topoNode)
		emitted++
		if live[n.id] {
			order = append(order, n.id)
		}
		for w := range g.adj[n.id] {
			indeg[w]--
			if indeg[w] == 0 {
				wn := topoNode{id: w}
				switch {
				case w == startSentinel || w == endSentinel:
					wn.group = 2
				default:
					if p, ok := initPos[w]; ok {
						wn.group = 0
						wn.pos = p
					} else {
						wn.group = 1
					}
				}
				heap.Push(h, wn)
			}
		}
	}
	st.RowPasses++
	st.RowsRead += int64(len(g.vertices))
	if emitted != len(g.vertices) {
		return nil, fmt.Errorf("order graph cycle prevented topological sort")
	}
	// Safety net: any live row missing from the graph output is appended by id.
	have := map[string]bool{}
	for _, id := range order {
		have[id] = true
	}
	missing := []string{}
	for id := range live {
		if !have[id] {
			missing = append(missing, id)
		}
	}
	sort.Strings(missing)
	order = append(order, missing...)
	return order, nil
}

// ---------------------------------------------------------------------------
// Materialization
// ---------------------------------------------------------------------------

func materialize(init *Snapshot, recs []*editRec, g *orderGraph, st *MergeStats) (*Snapshot, error) {
	st.RowPasses += 2
	st.RowsRead += int64(len(init.Rows)) + int64(len(init.Order))

	live := map[string]*Item{}
	for _, it := range init.Rows {
		cp := it.Clone()
		live[cp.ID] = &cp
	}

	for _, r := range recs {
		n := r.norm
		switch n.Op {
		case OpAdd:
			it := &Item{ID: n.RowID}
			for _, f := range sortedKeys(n.Fields) {
				if err := it.SetField(f, n.Fields[f]); err != nil {
					return nil, err
				}
			}
			live[n.RowID] = it
		case OpDelete:
			delete(live, n.RowID)
		case OpUpdate:
			it, ok := live[n.RowID]
			if !ok {
				return nil, fmt.Errorf("update targets missing row %q", n.RowID)
			}
			for _, f := range sortedKeys(n.Fields) {
				nv := n.Fields[f]
				if it.FieldValue(f) != nv {
					st.FieldChanges++
				}
				if err := it.SetField(f, nv); err != nil {
					return nil, err
				}
			}
		case OpMove:
			// Order is resolved by the graph; no field/membership effect.
		}
	}

	liveSet := make(map[string]bool, len(live))
	for id := range live {
		liveSet[id] = true
		g.addVertex(id)
	}

	order, err := g.topoOrder(init.Order, liveSet, st)
	if err != nil {
		return nil, err
	}
	st.RowPasses++
	st.RowsRead += int64(len(order))

	snap := &Snapshot{Order: order}
	snap.Rows = make([]Item, 0, len(order))
	for _, id := range order {
		if it, ok := live[id]; ok {
			snap.Rows = append(snap.Rows, it.Clone())
		}
	}
	return snap, nil
}

// snapshotContentHash returns a deterministic hash of the row/order content
// (version-independent), used to prove repeated simulations agree.
func snapshotContentHash(s *Snapshot) string {
	type content struct {
		Rows  []Item   `json:"rows"`
		Order []string `json:"order"`
	}
	b, _ := json.Marshal(content{Rows: s.Rows, Order: s.Order})
	return fmt.Sprintf("%x", hashBytes(b))
}
