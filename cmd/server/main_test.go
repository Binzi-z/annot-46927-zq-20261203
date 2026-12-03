package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"example.com/service-pilot/s08/internal/estimate"
)

// newTestHandler builds the routed handler backed by a seeded registry. Tests
// drive it through httptest.ResponseRecorder so no TCP port is required.
func newTestHandler(t *testing.T) http.Handler {
	t.Helper()
	reg := NewRegistry()
	reg.Create("quote-demo", []estimate.Item{{ID: "p-1", Quantity: 1, Note: ""}})
	srv := &server{reg: reg}
	return srv.routes()
}

func serveJSON(t *testing.T, h http.Handler, method, target string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var rdr io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		rdr = bytes.NewReader(b)
	} else {
		rdr = bytes.NewReader(nil)
	}
	req := httptest.NewRequest(method, target, rdr)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func decodeRec(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode response (code %d): %v body=%s", rec.Code, err, rec.Body.String())
	}
	return out
}

func findTaskSampleDir(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 5; i++ {
		p := filepath.Join(dir, "task", "sample.json")
		if _, err := os.Stat(p); err == nil {
			return p
		}
		dir = filepath.Dir(dir)
	}
	return ""
}

func TestHTTPHealthAndScenarioSample(t *testing.T) {
	h := newTestHandler(t)

	rec := serveJSON(t, h, http.MethodGet, "/healthz", nil)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"ok"`) {
		t.Fatalf("health response code=%d body=%s", rec.Code, rec.Body.String())
	}

	samplePath := findTaskSampleDir(t)
	if samplePath == "" {
		t.Skip("task/sample.json not found")
	}
	raw, err := os.ReadFile(samplePath)
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/scenario", bytes.NewReader(raw))
	req.Header.Set("Content-Type", "application/json")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != 200 {
		t.Fatalf("scenario endpoint code=%d body=%s", rec.Code, rec.Body.String())
	}
	rep := decodeRec(t, rec)
	if rep["ok"] != true {
		t.Fatalf("scenario report not ok: %v", rep)
	}
	final := rep["final"].(map[string]any)
	rows := final["rows"].([]any)
	row := rows[0].(map[string]any)
	if row["note"] != "pick up" || row["quantity"].(float64) != 1 {
		t.Fatalf("scenario final row wrong: %v", row)
	}
}

func TestHTTPPackageRetractAndConflict(t *testing.T) {
	h := newTestHandler(t)

	// Apply a field update to the seeded quote.
	rec := serveJSON(t, h, http.MethodPost, "/api/estimates/quote-demo/packages", map[string]any{
		"packageId": "p1",
		"base":      0,
		"edits": []map[string]any{
			{"id": "e-note", "op": "update", "row": "p-1", "note": "via http"},
		},
	})
	if rec.Code != 201 {
		t.Fatalf("apply package code=%d body=%s", rec.Code, rec.Body.String())
	}
	out := decodeRec(t, rec)
	if out["accepted"] != true {
		t.Fatalf("apply not accepted: %v", out)
	}

	// Read the produced version.
	rec = serveJSON(t, h, http.MethodGet, "/api/estimates/quote-demo/versions/1", nil)
	if rec.Code != 200 {
		t.Fatalf("get version code=%d body=%s", rec.Code, rec.Body.String())
	}
	ver := decodeRec(t, rec)
	snap := ver["snapshot"].(map[string]any)
	rows := snap["rows"].([]any)
	if rows[0].(map[string]any)["note"] != "via http" {
		t.Fatalf("version read wrong: %v", ver)
	}

	// Simulate retraction -> applicable.
	rec = serveJSON(t, h, http.MethodPost, "/api/estimates/quote-demo/retract/simulate",
		map[string]any{"version": 1, "editId": "e-note"})
	if rec.Code != 200 {
		t.Fatalf("simulate code=%d body=%s", rec.Code, rec.Body.String())
	}
	sim := decodeRec(t, rec)
	report := sim["report"].(map[string]any)
	if report["ok"] != true {
		t.Fatalf("simulation not ok: %v", report)
	}

	// Execute retraction.
	rec = serveJSON(t, h, http.MethodPost, "/api/estimates/quote-demo/retract",
		map[string]any{"version": 1, "editId": "e-note"})
	if rec.Code != 201 {
		t.Fatalf("retract code=%d body=%s", rec.Code, rec.Body.String())
	}
	done := decodeRec(t, rec)
	if done["executed"] != true {
		t.Fatalf("retract not executed: %v", done)
	}

	// Head now shows the reverted note.
	rec = serveJSON(t, h, http.MethodGet, "/api/estimates/quote-demo", nil)
	head := decodeRec(t, rec)
	headSnap := head["snapshot"].(map[string]any)
	headRows := headSnap["rows"].([]any)
	if note := headRows[0].(map[string]any)["note"]; note != "" {
		t.Fatalf("head note after retract = %v, want empty", note)
	}

	// Diff endpoint.
	rec = serveJSON(t, h, http.MethodGet, "/api/estimates/quote-demo/diff?a=0&b=1", nil)
	if rec.Code != 200 {
		t.Fatalf("diff code=%d body=%s", rec.Code, rec.Body.String())
	}
	diff := decodeRec(t, rec)
	changed := diff["changed"].([]any)
	if len(changed) != 1 {
		t.Fatalf("diff changed = %v", diff["changed"])
	}

	// Row history endpoint.
	rec = serveJSON(t, h, http.MethodGet, "/api/estimates/quote-demo/rows/p-1/history", nil)
	if rec.Code != 200 {
		t.Fatalf("history code=%d body=%s", rec.Code, rec.Body.String())
	}
	hist := decodeRec(t, rec)
	if len(hist["history"].([]any)) != 1 {
		t.Fatalf("history entries = %v", hist["history"])
	}

	// Conflict path on a fresh estimate: delete anchor then move against it.
	rec = serveJSON(t, h, http.MethodPost, "/api/estimates", map[string]any{
		"id": "conf",
		"rows": []map[string]any{
			{"id": "a", "quantity": 1},
			{"id": "b", "quantity": 1},
			{"id": "c", "quantity": 1},
		},
	})
	if rec.Code != 201 {
		t.Fatalf("create conf code=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = serveJSON(t, h, http.MethodPost, "/api/estimates/conf/packages", map[string]any{
		"packageId": "del", "baseVersion": 0,
		"edits": []map[string]any{{"id": "e-del-a", "op": "delete", "row": "a"}},
	})
	if rec.Code != 201 {
		t.Fatalf("delete apply code=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = serveJSON(t, h, http.MethodPost, "/api/estimates/conf/packages", map[string]any{
		"packageId": "move", "baseVersion": 0,
		"edits": []map[string]any{
			{"id": "e-mv", "op": "move", "row": "b", "anchor": "a", "where": "after"},
		},
	})
	if rec.Code != http.StatusConflict {
		t.Fatalf("expected 409 conflict, got %d body=%s", rec.Code, rec.Body.String())
	}
	conflict := decodeRec(t, rec)
	confReport := conflict["report"].(map[string]any)
	crs := confReport["conflicts"].([]any)
	c0 := crs[0].(map[string]any)
	if c0["kind"] != "anchor-deleted" {
		t.Fatalf("unexpected conflict kind: %v", c0["kind"])
	}
	edits := c0["edits"].([]any)
	if len(edits) != 2 {
		t.Fatalf("conflict edits = %v", edits)
	}
}
