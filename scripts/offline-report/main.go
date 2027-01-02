// Command offline-report summarizes one explicitly selected session without modifying it.
package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/session"
)

type report struct {
	TopLevel, Nested, InvalidRecords           int
	SuccessfulEdits, FailedEdits, UnknownEdits int
	Comparable, SamePathReads                  int
}

// Comparable counts successful edits with a known path and an observed next
// top-level call in the same run. Read paths must be known. Compare literal
// arguments only: never open paths named by the session.
func analyze(r io.Reader) (report, error) {
	var stats report
	var run, handle, path string
	var succeeded bool
	scan := bufio.NewScanner(r)
	scan.Buffer(nil, 64<<20)
	for scan.Scan() {
		rec, err := (session.JSONLCodec{}).Decode(scan.Bytes())
		if err != nil {
			stats.InvalidRecords++
			handle = ""
			succeeded = false
			continue
		}
		switch v := rec.(type) {
		case *core.ToolCallRecord:
			if v.Parent != "" {
				stats.Nested++
				continue
			}
			stats.TopLevel++
			var args struct {
				Path string `json:"path"`
			}
			if json.Unmarshal(v.Arguments, &args) != nil {
				args.Path = ""
			}
			if succeeded && run == v.RunID && path != "" && v.Tool != "" && (v.Tool != "read" || args.Path != "") {
				stats.Comparable++
				if v.Tool == "read" && args.Path == path {
					stats.SamePathReads++
				}
			}
			succeeded = false
			handle = ""
			if v.Tool == "edit" {
				stats.UnknownEdits++
				run, handle, path = v.RunID, v.Handle, args.Path
			}
		case *core.ToolResultRecord:
			if handle == "" || run == "" || v.Handle != handle || v.RunID != run || v.Tool != "edit" {
				continue
			}
			handle = ""
			if v.Redacted {
				continue
			}
			switch v.Outcome {
			case core.OutcomeOK:
				if !v.IsError {
					stats.SuccessfulEdits++
					stats.UnknownEdits--
					succeeded = true
				}
			case core.OutcomeError, core.OutcomeDenied, core.OutcomeCancelled, core.OutcomeInterrupted, core.OutcomeSkipped:
				stats.UnknownEdits--
				stats.FailedEdits++
			}
		}
	}
	return stats, scan.Err()
}

func main() {
	if len(os.Args) != 2 {
		fmt.Fprintln(os.Stderr, "usage: offline-report SESSION.jsonl")
		os.Exit(2)
	}
	f, err := os.Open(os.Args[1])
	if err != nil {
		fmt.Fprintln(os.Stderr, "cannot open session")
		os.Exit(1)
	}
	stats, err := analyze(f)
	f.Close()
	if err != nil {
		fmt.Fprintln(os.Stderr, "cannot read session")
		os.Exit(1)
	}
	if json.NewEncoder(os.Stdout).Encode(stats) != nil {
		os.Exit(1)
	}
}
