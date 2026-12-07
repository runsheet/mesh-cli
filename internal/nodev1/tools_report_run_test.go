package nodev1

import (
	"context"
	"sync"
	"testing"
	"time"

	"projectmesh.io/mesh-cli/internal/meshapi"
)

// fakeRunReporter is a runReporter recording every ReportRun call it
// gets, the way TestClientSpeaksTheContract checks the real
// meshapi.Client against a fixture instead.
type fakeRunReporter struct {
	mu     sync.Mutex
	leases []string
	reqs   []meshapi.ReportRunRequest
}

func (f *fakeRunReporter) ReportRun(_ context.Context, leaseID string, req meshapi.ReportRunRequest) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.leases = append(f.leases, leaseID)
	f.reqs = append(f.reqs, req)
	return nil
}

func (f *fakeRunReporter) calls() []meshapi.ReportRunRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]meshapi.ReportRunRequest(nil), f.reqs...)
}

// Calling report_run for one in-process child's start, then its end,
// sends two ReportRun requests: both carry run_id, parent_run_id,
// kind, model and shape, the first with start set, the second with
// end and outcome set (mesh-specs TRD "Run").
func TestReportRunToolOpensThenClosesAnInProcessChild(t *testing.T) {
	poster := &fakeRunReporter{}
	tool := reportRunTool(poster, "lse_1")

	start := "2026-01-01T00:00:00Z"
	if _, err := tool.Call(context.Background(), map[string]any{
		"run_id":        "run_child_1",
		"parent_run_id": "run_root",
		"kind":          "build",
		"model":         "sonnet",
		"shape":         meshapi.RunShapeInProcess,
		"start":         start,
	}); err != nil {
		t.Fatalf("the opening call: %v", err)
	}

	end := "2026-01-01T00:05:00Z"
	if _, err := tool.Call(context.Background(), map[string]any{
		"run_id":        "run_child_1",
		"parent_run_id": "run_root",
		"kind":          "build",
		"model":         "sonnet",
		"shape":         meshapi.RunShapeInProcess,
		"end":           end,
		"outcome":       "ok",
	}); err != nil {
		t.Fatalf("the closing call: %v", err)
	}

	calls := poster.calls()
	if len(calls) != 2 {
		t.Fatalf("got %d ReportRun calls, want 2: %+v", len(calls), calls)
	}
	for i, c := range calls {
		if c.RunID != "run_child_1" || c.ParentRunID != "run_root" || c.Kind != "build" || c.Model != "sonnet" || c.Shape != meshapi.RunShapeInProcess {
			t.Fatalf("call %d: %+v", i, c)
		}
	}
	opened, closed := calls[0], calls[1]
	wantStart, _ := time.Parse(time.RFC3339, start)
	if opened.Start == nil || !opened.Start.Equal(wantStart) {
		t.Fatalf("the opening call's start: %+v", opened.Start)
	}
	if opened.End != nil || opened.Outcome != "" {
		t.Fatalf("the opening call carried an end or outcome: %+v", opened)
	}
	wantEnd, _ := time.Parse(time.RFC3339, end)
	if closed.End == nil || !closed.End.Equal(wantEnd) || closed.Outcome != "ok" {
		t.Fatalf("the closing call's end/outcome: %+v", closed)
	}
	if closed.Start != nil {
		t.Fatalf("the closing call carried a start: %+v", closed)
	}
}

func TestReportRunToolRefusesAMissingRunIDOrShape(t *testing.T) {
	poster := &fakeRunReporter{}
	tool := reportRunTool(poster, "lse_1")

	if _, err := tool.Call(context.Background(), map[string]any{"shape": meshapi.RunShapeInProcess}); err == nil {
		t.Fatal("a call with no run_id was not refused")
	}
	if _, err := tool.Call(context.Background(), map[string]any{"run_id": "run_1"}); err == nil {
		t.Fatal("a call with no shape was not refused")
	}
	if len(poster.calls()) != 0 {
		t.Fatalf("a refused call still reached the poster: %+v", poster.calls())
	}
}
