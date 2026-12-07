package nodev1

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"projectmesh.io/mesh-cli/internal/mcptool"
	"projectmesh.io/mesh-cli/internal/meshapi"
)

// ReportRunTool is the report_run node tool's name, as a kind's
// node_tools names it (mesh-specs TRD "Run"): the harness calls it to
// open an in-process run — a Claude Code Task, a harn worker — and
// calls it again, with outcome, to close it; an in-process run's own
// isolation is the harness's, not the node's, so this is how it is
// known to the lease's run tree at all. An isolated sub-agent or a
// child job is reported by the node that starts it, not by this tool.
const ReportRunTool = "report_run"

// runReporter is the one piece of meshapi.Client report_run needs: a
// fake stands in for it in tests (tools_report_run_test.go).
type runReporter interface {
	ReportRun(ctx context.Context, leaseID string, req meshapi.ReportRunRequest) error
}

// reportRunTool is the lease's report_run tool: report_run {run_id,
// parent_run_id, kind, model, shape, start} to open a run, or
// report_run {run_id, parent_run_id, kind, model, shape, end, outcome}
// to close one already opened. run_id and shape are the only fields
// every call must carry; the rest are the run's own fields the lease
// already knows (ADR-022 §3), sent again on each call since Mesh keeps
// no state between them.
func reportRunTool(poster runReporter, leaseID string) mcptool.Tool {
	return mcptool.Tool{
		Name: ReportRunTool,
		Description: "Open an in-process run of this job's run tree (shape in_process), or close one already " +
			"opened with its outcome. Call it once at the start and once at the end of each in-process child " +
			"you run — a Task, a sub-agent you drive yourself — naming the same run_id both times.",
		Schema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"run_id":          map[string]any{"type": "string", "description": "this run's own id, the same on the opening and closing call"},
				"parent_run_id":   map[string]any{"type": "string", "description": "the run that started it; this job's own run_id at the top"},
				"kind":            map[string]any{"type": "string", "description": "the job kind that defines the run"},
				"kind_revision":   map[string]any{"type": "string", "description": "the publish the kind ran under"},
				"harness":         map[string]any{"type": "string", "description": "the adapter running the run"},
				"harness_version": map[string]any{"type": "string", "description": "the harness's own version"},
				"model":           map[string]any{"type": "string", "description": "what the run is on"},
				"account":         map[string]any{"type": "string", "description": "the model account the run is on"},
				"shape":           map[string]any{"type": "string", "description": "in_process, isolated_subagent or child_job"},
				"start":           map[string]any{"type": "string", "description": "RFC 3339, set to open the run"},
				"end":             map[string]any{"type": "string", "description": "RFC 3339, set with outcome to close the run"},
				"outcome":         map[string]any{"type": "string", "description": "how the run ended; set with end"},
			},
			"required": []string{"run_id", "shape"},
		},
		Call: func(ctx context.Context, args map[string]any) (string, error) {
			runID := strings.TrimSpace(strArg(args["run_id"]))
			if runID == "" {
				return "", fmt.Errorf("run_id is required")
			}
			shape := strings.TrimSpace(strArg(args["shape"]))
			if shape == "" {
				return "", fmt.Errorf("shape is required")
			}
			req := meshapi.ReportRunRequest{
				RunID:          runID,
				ParentRunID:    strArg(args["parent_run_id"]),
				Kind:           strArg(args["kind"]),
				KindRevision:   strArg(args["kind_revision"]),
				Harness:        strArg(args["harness"]),
				HarnessVersion: strArg(args["harness_version"]),
				Model:          strArg(args["model"]),
				Account:        strArg(args["account"]),
				Shape:          shape,
				Outcome:        strArg(args["outcome"]),
			}
			if s := strArg(args["start"]); s != "" {
				t, err := time.Parse(time.RFC3339, s)
				if err != nil {
					return "", fmt.Errorf("start: %w", err)
				}
				req.Start = &t
			}
			if s := strArg(args["end"]); s != "" {
				t, err := time.Parse(time.RFC3339, s)
				if err != nil {
					return "", fmt.Errorf("end: %w", err)
				}
				req.End = &t
			}
			if err := poster.ReportRun(ctx, leaseID, req); err != nil {
				return "", err
			}
			out, _ := json.Marshal(map[string]any{"reported": true})
			return string(out), nil
		},
	}
}

// strArg reads a string argument of a node tool call; any other shape,
// including absent, is "".
func strArg(v any) string {
	s, _ := v.(string)
	return strings.TrimSpace(s)
}
