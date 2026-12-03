// Command scenario runs a JSON edit/retraction fixture against the estimate
// service and prints a deterministic JSON report.
//
// Usage:
//
//	go run ./cmd/scenario [path/to/scenario.json]
//
// With no path it defaults to task/sample.json relative to the current working
// directory. The fixture format is a superset of task/sample.json:
//
//	{
//	  "rows": [{"id":"p-1","quantity":1,"note":""}],
//	  "edits": [{"id":"e-1","row":"p-1","quantity":2},
//	            {"id":"e-2","row":"p-1","note":"pick up"}],
//	  "revert": "e-1",
//	  "base": 12
//	}
package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"

	"example.com/service-pilot/s08/internal/estimate"
)

func main() {
	path := "task/sample.json"
	if len(os.Args) > 1 {
		path = os.Args[1]
	}
	if _, err := os.Stat(path); err != nil {
		// Also try relative to the module root when invoked from cmd/scenario.
		if alt := filepath.Join("..", "..", "task", "sample.json"); len(os.Args) == 1 {
			if _, e2 := os.Stat(alt); e2 == nil {
				path = alt
			}
		}
	}

	sc, err := estimate.LoadScenarioFile(path)
	if err != nil {
		fmt.Fprintln(os.Stderr, "load scenario:", err)
		os.Exit(2)
	}
	rep, err := estimate.RunScenario(*sc)
	if err != nil {
		fmt.Fprintln(os.Stderr, "run scenario:", err)
		os.Exit(2)
	}

	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	enc.SetEscapeHTML(false)
	if err := enc.Encode(rep); err != nil {
		fmt.Fprintln(os.Stderr, "encode report:", err)
		os.Exit(2)
	}

	if !rep.OK {
		fmt.Fprintln(os.Stderr, "scenario checks failed")
		os.Exit(1)
	}
	fmt.Fprintf(os.Stderr, "scenario %q (%s): %d checks passed; final head v%d\n",
		rep.Name, path, len(rep.Checks), rep.Final.Version)
}
