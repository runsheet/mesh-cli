package nodev1

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"projectmesh.io/mesh-cli/internal/mcptool"
)

// ReportRunTool is the report_run node tool's name, as a kind's
// node_tools names it (mesh-specs ADR 022 §4): an in_process run is
// reported by the harness itself, since it runs inside the parent's
// own harness and workspace rather than something the node starts and
// can record on its own (ADR 022 §3). The harness calls it once at
// the run's start and again at its end; the relay also tags the run's
// own model calls with its run_id header, so its spend is attributed
// even if the harness never calls this tool at all.
const ReportRunTool = "report_run"

// ReportRun is the lease's report_run tool.
type ReportRun struct {
	Report RunReporter
	// Now, set in tests, answers a report's own timestamp; time.Now
	// otherwise.
	Now func() time.Time
}

func (r *ReportRun) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

// Tool is report_run {run_id, parent_run_id, kind, model, shape?,
// outcome?}. Called with no outcome it reports the run's start;
// called again with one, naming the same run_id, it reports the run's
// end.
func (r *ReportRun) Tool() mcptool.Tool {
	return mcptool.Tool{
		Name: ReportRunTool,
		Description: "Report an in-process sub-agent's place in this job's run tree, so its spend and time roll up it. " +
			"Call it once when the sub-agent starts, naming run_id, parent_run_id, kind and model; " +
			"call it again with the same run_id and an outcome when it ends.",
		Schema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"run_id":        map[string]any{"type": "string", "description": "this run's own id, unique in the job's tree"},
				"parent_run_id": map[string]any{"type": "string", "description": "the run that started it"},
				"kind":          map[string]any{"type": "string", "description": "the sub-agent's job kind"},
				"model":         map[string]any{"type": "string", "description": "the model it runs on"},
				"shape":         map[string]any{"type": "string", "description": "the run's shape; in_process when absent, the only shape this tool reports"},
				"outcome":       map[string]any{"type": "string", "description": "the run's outcome; its presence says this report is the run's end"},
			},
			"required": []string{"run_id", "parent_run_id", "kind", "model"},
		},
		Call: r.call,
	}
}

func (r *ReportRun) call(ctx context.Context, args map[string]any) (string, error) {
	if r.Report == nil {
		return "", errors.New("this job has no run tree to report to")
	}
	runID, _ := args["run_id"].(string)
	parentRunID, _ := args["parent_run_id"].(string)
	kind, _ := args["kind"].(string)
	model, _ := args["model"].(string)
	shape, _ := args["shape"].(string)
	outcome, _ := args["outcome"].(string)
	runID = strings.TrimSpace(runID)
	parentRunID = strings.TrimSpace(parentRunID)
	kind = strings.TrimSpace(kind)
	model = strings.TrimSpace(model)
	shape = strings.TrimSpace(shape)
	outcome = strings.TrimSpace(outcome)
	if runID == "" {
		return "", errors.New("run_id is required")
	}
	if parentRunID == "" {
		return "", errors.New("parent_run_id is required")
	}
	if kind == "" {
		return "", errors.New("kind is required")
	}
	if model == "" {
		return "", errors.New("model is required")
	}
	if shape == "" {
		shape = InProcessShape
	}
	req := ReportRunRequest{RunID: runID, ParentRunID: parentRunID, Kind: kind, Model: model, Shape: shape}
	now := r.now()
	ended := outcome != ""
	if ended {
		req.End, req.Outcome = &now, outcome
	} else {
		req.Start = &now
	}
	if err := r.Report(ctx, req); err != nil {
		return "", fmt.Errorf("reporting run %s: %w", runID, err)
	}
	out, _ := json.Marshal(map[string]any{"reported": true, "run_id": runID, "ended": ended})
	return string(out), nil
}
