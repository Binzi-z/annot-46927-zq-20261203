// Command demo runs the mandated small-scale replay/merge/retraction scenarios
// and the 50k-row benchmark, printing a human-readable verification report.
//
// Usage:
//
//	go run ./cmd/demo
package main

import (
	"fmt"
	"os"

	"example.com/service-pilot/s08/internal/estimate"
)

func main() {
	report := estimate.RunDemo()
	fmt.Print(estimate.FormatDemoReport(report))
	if !report.OK {
		os.Exit(1)
	}
}
