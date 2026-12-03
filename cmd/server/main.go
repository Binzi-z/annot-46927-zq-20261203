// Command server exposes the estimate merge/retraction service over HTTP as a
// local interface example. It uses only the Go standard library.
//
// Run:
//
//	go run ./cmd/server [-addr 127.0.0.1:8080]
//
// Then see README.md for curl walkthroughs, or try:
//
//	curl -s -X POST localhost:8080/api/scenario -d @task/sample.json
package main

import (
	"encoding/json"
	"errors"
	"flag"
	"log"
	"net/http"
	"strconv"
	"strings"
	"sync"

	"example.com/service-pilot/s08/internal/estimate"
)

// Registry holds named estimate services.
type Registry struct {
	mu   sync.RWMutex
	svcs map[string]*estimate.Service
}

func NewRegistry() *Registry {
	return &Registry{svcs: map[string]*estimate.Service{}}
}

func (r *Registry) Get(id string) (*estimate.Service, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	s, ok := r.svcs[id]
	return s, ok
}

func (r *Registry) Create(id string, rows []estimate.Item) *estimate.Service {
	r.mu.Lock()
	defer r.mu.Unlock()
	if s, ok := r.svcs[id]; ok {
		return s
	}
	s := estimate.NewWithRows(rows)
	r.svcs[id] = s
	return s
}

func (r *Registry) List() []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]string, 0, len(r.svcs))
	for id := range r.svcs {
		out = append(out, id)
	}
	return out
}

type server struct {
	reg *Registry
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]any{"error": msg})
}

func decodeBody(w http.ResponseWriter, r *http.Request, v any) bool {
	defer r.Body.Close()
	dec := json.NewDecoder(r.Body)
	if err := dec.Decode(v); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body: "+err.Error())
		return false
	}
	return true
}

func (srv *server) routes() http.Handler {
	mux := http.NewServeMux()

	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, map[string]string{"status": "ok"})
	})

	mux.HandleFunc("GET /", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			writeError(w, http.StatusNotFound, "not found")
			return
		}
		writeJSON(w, 200, map[string]any{
			"service": "estimate-merge-retraction",
			"endpoints": []string{
				"GET  /healthz",
				"POST /api/estimates",
				"GET  /api/estimates",
				"GET  /api/estimates/{id}",
				"POST /api/estimates/{id}/packages",
				"GET  /api/estimates/{id}/versions",
				"GET  /api/estimates/{id}/versions/{v}",
				"GET  /api/estimates/{id}/diff?a=0&b=2",
				"POST /api/estimates/{id}/retract/simulate",
				"POST /api/estimates/{id}/retract",
				"GET  /api/estimates/{id}/rows/{row}/history",
				"POST /api/scenario",
			},
			"example": "curl -s -X POST localhost:8080/api/scenario -d @task/sample.json",
		})
	})

	mux.HandleFunc("POST /api/estimates", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID   string          `json:"id"`
			Rows []estimate.Item `json:"rows"`
		}
		if !decodeBody(w, r, &req) {
			return
		}
		id := strings.TrimSpace(req.ID)
		if id == "" {
			id = "quote-demo"
		}
		svc := srv.reg.Create(id, req.Rows)
		writeJSON(w, 201, map[string]any{"id": id, "head": svc.Head()})
	})

	mux.HandleFunc("GET /api/estimates", func(w http.ResponseWriter, r *http.Request) {
		ids := srv.reg.List()
		out := []map[string]any{}
		for _, id := range ids {
			if svc, ok := srv.reg.Get(id); ok {
				out = append(out, map[string]any{"id": id, "headVersion": svc.HeadID(), "versions": len(svc.ListVersions())})
			}
		}
		writeJSON(w, 200, map[string]any{"estimates": out})
	})

	mux.HandleFunc("GET /api/estimates/{id}", func(w http.ResponseWriter, r *http.Request) {
		svc, ok := srv.reg.Get(r.PathValue("id"))
		if !ok {
			writeError(w, 404, "estimate not found; create it with POST /api/estimates")
			return
		}
		writeJSON(w, 200, svc.Head())
	})

	mux.HandleFunc("POST /api/estimates/{id}/packages", func(w http.ResponseWriter, r *http.Request) {
		svc, ok := srv.reg.Get(r.PathValue("id"))
		if !ok {
			writeError(w, 404, "estimate not found")
			return
		}
		var pkg estimate.Package
		if !decodeBody(w, r, &pkg) {
			return
		}
		v, cr, err := svc.ApplyPackage(pkg)
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		if cr != nil {
			writeJSON(w, http.StatusConflict, map[string]any{"rejected": true, "report": cr})
			return
		}
		writeJSON(w, 201, map[string]any{"accepted": true, "version": v})
	})

	mux.HandleFunc("GET /api/estimates/{id}/versions", func(w http.ResponseWriter, r *http.Request) {
		svc, ok := srv.reg.Get(r.PathValue("id"))
		if !ok {
			writeError(w, 404, "estimate not found")
			return
		}
		writeJSON(w, 200, map[string]any{"versions": svc.ListVersions()})
	})

	mux.HandleFunc("GET /api/estimates/{id}/versions/{v}", func(w http.ResponseWriter, r *http.Request) {
		svc, ok := srv.reg.Get(r.PathValue("id"))
		if !ok {
			writeError(w, 404, "estimate not found")
			return
		}
		v, err := strconv.ParseInt(r.PathValue("v"), 10, 64)
		if err != nil {
			writeError(w, 400, "version path must be an integer")
			return
		}
		ver, err := svc.GetVersion(v)
		if err != nil {
			writeError(w, 404, err.Error())
			return
		}
		writeJSON(w, 200, ver)
	})

	mux.HandleFunc("GET /api/estimates/{id}/diff", func(w http.ResponseWriter, r *http.Request) {
		svc, ok := srv.reg.Get(r.PathValue("id"))
		if !ok {
			writeError(w, 404, "estimate not found")
			return
		}
		a, errA := strconv.ParseInt(r.URL.Query().Get("a"), 10, 64)
		b, errB := strconv.ParseInt(r.URL.Query().Get("b"), 10, 64)
		if errA != nil || errB != nil {
			writeError(w, 400, "query parameters a and b must be integer versions")
			return
		}
		d, err := svc.DiffVersions(a, b)
		if err != nil {
			writeError(w, 404, err.Error())
			return
		}
		writeJSON(w, 200, d)
	})

	retractHandler := func(execute bool) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			svc, ok := srv.reg.Get(r.PathValue("id"))
			if !ok {
				writeError(w, 404, "estimate not found")
				return
			}
			var req struct {
				Version *int64 `json:"version"`
				EditID  string `json:"editId"`
			}
			if !decodeBody(w, r, &req) {
				return
			}
			if strings.TrimSpace(req.EditID) == "" {
				writeError(w, 400, "editId is required")
				return
			}
			ver := svc.HeadID()
			if req.Version != nil {
				ver = *req.Version
			}
			if !execute {
				rep, err := svc.SimulateRetraction(ver, req.EditID)
				if err != nil {
					writeError(w, 400, err.Error())
					return
				}
				status := 200
				if !rep.OK {
					status = http.StatusConflict
				}
				writeJSON(w, status, map[string]any{"simulation": true, "report": rep})
				return
			}
			v, rep, err := svc.Retract(ver, req.EditID)
			if err != nil {
				writeError(w, 400, err.Error())
				return
			}
			status := 201
			if !rep.OK {
				status = http.StatusConflict
			}
			writeJSON(w, status, map[string]any{"executed": rep.OK, "version": v, "report": rep})
		}
	}
	mux.HandleFunc("POST /api/estimates/{id}/retract/simulate", retractHandler(false))
	mux.HandleFunc("POST /api/estimates/{id}/retract", retractHandler(true))

	mux.HandleFunc("GET /api/estimates/{id}/rows/{row}/history", func(w http.ResponseWriter, r *http.Request) {
		svc, ok := srv.reg.Get(r.PathValue("id"))
		if !ok {
			writeError(w, 404, "estimate not found")
			return
		}
		writeJSON(w, 200, map[string]any{"row": r.PathValue("row"), "history": svc.RowHistory(r.PathValue("row"))})
	})

	// Stateless scenario runner: accepts the task/sample.json superset directly.
	mux.HandleFunc("POST /api/scenario", func(w http.ResponseWriter, r *http.Request) {
		var sc estimate.Scenario
		if !decodeBody(w, r, &sc) {
			return
		}
		rep, err := estimate.RunScenario(sc)
		if err != nil {
			writeError(w, 400, err.Error())
			return
		}
		status := 200
		if !rep.OK {
			status = http.StatusUnprocessableEntity
		}
		writeJSON(w, status, rep)
	})

	return logging(mux)
}

func logging(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		log.Printf("%s %s", r.Method, r.URL.RequestURI())
		next.ServeHTTP(w, r)
	})
}

func seedDemo(reg *Registry) {
	reg.Create("quote-demo", []estimate.Item{
		{ID: "p-1", Quantity: 2, Note: "standard inspection"},
		{ID: "p-2", Quantity: 1, Note: "replace seal"},
		{ID: "p-3", Quantity: 4, Note: ""},
	})
}

func main() {
	addr := flag.String("addr", "127.0.0.1:8080", "listen address")
	flag.Parse()

	reg := NewRegistry()
	seedDemo(reg)
	srv := &server{reg: reg}

	httpSrv := &http.Server{Addr: *addr, Handler: srv.routes()}
	log.Printf("estimate service listening on http://%s (seeded estimate: quote-demo)", *addr)
	log.Printf("try: curl -s -X POST http://%s/api/scenario -d @task/sample.json", *addr)
	if err := httpSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatal(err)
	}
}
