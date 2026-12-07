package nodev1

import (
	"context"
	"testing"
	"time"
)

// Calling report_run for one in-process child's start, then its end,
// sends the client two ReportRunRequests: both carry run_id,
// parent_run_id, kind, model and shape, the first with Start set and
// no End or Outcome, the second with End and Outcome set and no Start
// (mesh-specs ADR 022 §4, "reported by the harness through the node
// tool report_run (start and end)").
func TestReportRunSendsStartThenEnd(t *testing.T) {
	var got []ReportRunRequest
	now := time.Date(2026, 12, 7, 15, 0, 0, 0, time.UTC)
	tool := (&ReportRun{
		Report: func(_ context.Context, req ReportRunRequest) error {
			got = append(got, req)
			return nil
		},
		Now: func() time.Time { return now },
	}).Tool()

	if _, err := tool.Call(context.Background(), map[string]any{
		"run_id": "run-1", "parent_run_id": "run-0", "kind": "research", "model": "claude-opus",
	}); err != nil {
		t.Fatalf("reporting the start: %v", err)
	}
	if _, err := tool.Call(context.Background(), map[string]any{
		"run_id": "run-1", "parent_run_id": "run-0", "kind": "research", "model": "claude-opus", "outcome": "done",
	}); err != nil {
		t.Fatalf("reporting the end: %v", err)
	}

	if len(got) != 2 {
		t.Fatalf("got %d ReportRunRequests, want 2: %+v", len(got), got)
	}
	start, end := got[0], got[1]

	for _, req := range []ReportRunRequest{start, end} {
		if req.RunID != "run-1" || req.ParentRunID != "run-0" || req.Kind != "research" || req.Model != "claude-opus" || req.Shape != InProcessShape {
			t.Fatalf("request %+v does not carry run_id, parent_run_id, kind, model and shape", req)
		}
	}

	if start.Start == nil || !start.Start.Equal(now) {
		t.Fatalf("the start report's Start = %v, want %v", start.Start, now)
	}
	if start.End != nil || start.Outcome != "" {
		t.Fatalf("the start report carries End or Outcome: %+v", start)
	}

	if end.End == nil || !end.End.Equal(now) {
		t.Fatalf("the end report's End = %v, want %v", end.End, now)
	}
	if end.Outcome != "done" {
		t.Fatalf("the end report's Outcome = %q, want %q", end.Outcome, "done")
	}
	if end.Start != nil {
		t.Fatalf("the end report carries Start: %+v", end)
	}
}

// A call missing run_id, parent_run_id, kind or model is refused
// before Report is ever called.
func TestReportRunRequiresIdentifyingFields(t *testing.T) {
	calls := 0
	tool := (&ReportRun{Report: func(_ context.Context, _ ReportRunRequest) error { calls++; return nil }}).Tool()

	cases := []map[string]any{
		{"parent_run_id": "p", "kind": "research", "model": "claude-opus"},
		{"run_id": "r", "kind": "research", "model": "claude-opus"},
		{"run_id": "r", "parent_run_id": "p", "model": "claude-opus"},
		{"run_id": "r", "parent_run_id": "p", "kind": "research"},
	}
	for _, args := range cases {
		if _, err := tool.Call(context.Background(), args); err == nil {
			t.Fatalf("call %+v was not refused", args)
		}
	}
	if calls != 0 {
		t.Fatalf("a refused call reached Report %d time(s)", calls)
	}
}

// A call with no Report to send to is refused, naming why.
func TestReportRunRefusedWithNoReporter(t *testing.T) {
	tool := (&ReportRun{}).Tool()
	if _, err := tool.Call(context.Background(), map[string]any{
		"run_id": "run-1", "parent_run_id": "run-0", "kind": "research", "model": "claude-opus",
	}); err == nil {
		t.Fatal("a call with no reporter was not refused")
	}
}
