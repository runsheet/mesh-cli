package nodev1

import (
	"context"
	"time"
)

// InProcessShape is the one shape report_run reports (mesh-specs ADR
// 022 §3): an in_process run is declared, not contained — it runs
// inside the parent's own harness and workspace, so its isolation is
// the harness's, not the node's, and the harness itself must say it
// exists. An isolated_subagent or child_job needs no such report: the
// node that starts either records it itself.
const InProcessShape = "in_process"

// ReportRunRequest is one report of a run's place in its tree
// (mesh-specs ADR 022 §4): RunID, ParentRunID, Kind, Model and Shape
// identify the run on every report of it; Start carries the run's
// first report, End and Outcome its last.
type ReportRunRequest struct {
	RunID       string     `json:"run_id"`
	ParentRunID string     `json:"parent_run_id"`
	Kind        string     `json:"kind"`
	Model       string     `json:"model"`
	Shape       string     `json:"shape"`
	Start       *time.Time `json:"start,omitempty"`
	End         *time.Time `json:"end,omitempty"`
	Outcome     string     `json:"outcome,omitempty"`
}

// RunReporter sends one ReportRunRequest for the lease's run tree
// (ADR 022 §4). An error is the report not reaching Mesh; the
// report_run tool answers it to the session rather than lose the
// run's place in the tree silently.
type RunReporter func(ctx context.Context, req ReportRunRequest) error
