package nodetools

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// A node swap rebuilds a lease's tools — a fresh *RunSuite, its runs map
// empty — without stopping the lease's pod or the validation already
// running in it (ADR-044). A run that finished before the swap, or
// finishes after it, must still answer a repeat run_suite{run_id} and a
// stop_suite call the same way the process that ran it would, as long as
// both *RunSuite instances share the lease's own directory (Dir).
func TestRunSuitePersistsAcrossANodeSwap(t *testing.T) {
	dir := suiteCheckout(t, "suites:\n  - name: unit\n    kind: unit\n    command: go test ./...\n")
	leaseDir := t.TempDir()
	m := &fakeMesh{}
	rec, _ := recorder(t, m, RunSuiteTool)
	var opens atomic.Int32
	release := make(chan struct{})
	rs := &RunSuite{Workspace: dir, Dir: leaseDir, Recorder: rec, Run: laneRunner(&opens, release), Wait: 50 * time.Millisecond}
	tool := rs.Tool()

	first := answerOf(t)(tool.Call(context.Background(), map[string]any{"suite": "unit"}))
	id, _ := first["run_id"].(string)
	if id == "" {
		t.Fatalf("first answer %v, want a run id", first)
	}
	close(release)
	<-rs.find(id).done

	want, wantErr := tool.Call(context.Background(), map[string]any{"run_id": id})
	if wantErr != nil {
		t.Fatalf("the original RunSuite's own repeat poll: %v", wantErr)
	}

	// simulating the swap: a fresh *RunSuite against the same lease
	// directory, with no process restart of its own needed
	fresh := &RunSuite{Workspace: dir, Dir: leaseDir, Wait: 50 * time.Millisecond}
	got, gotErr := fresh.Tool().Call(context.Background(), map[string]any{"run_id": id})
	if gotErr != nil || got != want {
		t.Fatalf("the fresh RunSuite's run_suite{run_id: %q} = %q, %v, want %q, nil", id, got, gotErr, want)
	}

	stop := &StopSuite{Runs: fresh}
	_, err := stop.Tool().Call(context.Background(), map[string]any{"run_id": id, "step": "unit", "reason": "swap test"})
	if err == nil || strings.Contains(err.Error(), "no run") || !strings.Contains(err.Error(), "no lane") {
		t.Fatalf("stop_suite on the fresh RunSuite for the ended run = %v, want a \"names no lane\" error, never \"no run ... on this lease\"", err)
	}
}
