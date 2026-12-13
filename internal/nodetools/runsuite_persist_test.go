package nodetools

import (
	"context"
	"strings"
	"testing"

	"projectmesh.io/mesh-cli/internal/validate"
)

// A run's record survives a node swap with no process restart needed:
// a fresh *RunSuite built against the same lease directory (PersistTo's
// Dir, ADR-044's hand-off) answers run_suite and stop_suite for the
// same run_id the identical bytes the RunSuite that ran it served,
// never "no run on this lease".
func TestRunSuitePersistsAcrossAFreshRunSuite(t *testing.T) {
	dir := suiteCheckout(t, "suites:\n  - name: unit\n    kind: unit\n    command: go test ./...\n")
	m := &fakeMesh{}
	rec, _ := recorder(t, m, RunSuiteTool)
	run := func(_ context.Context, _ string, steps []validate.Step, _ []string) ([]validate.StepResult, error) {
		return []validate.StepResult{{Name: steps[0].Name, Command: steps[0].Command, ExitCode: 0, TestsRun: 1, TestsPassed: 1}}, nil
	}
	leaseDir := t.TempDir()
	original := &RunSuite{Workspace: dir, Recorder: rec, Run: run, Dir: leaseDir}
	tool := original.Tool()

	firstRaw, err := tool.Call(context.Background(), map[string]any{})
	if err != nil {
		t.Fatal(err)
	}
	first := decodeAnswer(t, firstRaw, nil)
	id, _ := first["run_id"].(string)
	if id == "" || first["status"] == "running" {
		t.Fatalf("first answer %v, want a finished run", first)
	}

	// no process restart: a fresh RunSuite against the same directory,
	// as a node swap's new process would build (handoff.go's
	// writeHandoff -> RunSuite.PersistTo -> adopt.go's reconstruction).
	fresh := &RunSuite{Dir: leaseDir}
	freshTool := fresh.Tool()

	againRaw, err := freshTool.Call(context.Background(), map[string]any{"run_id": id})
	if err != nil {
		t.Fatalf("the fresh RunSuite answered run_suite %v, want %s's own result", err, id)
	}
	if againRaw != firstRaw {
		t.Fatalf("the fresh RunSuite answered run_suite %q, want the identical %q the original served", againRaw, firstRaw)
	}

	// stop_suite for the ended run: neither instance ever opened a lane
	// (the fake runner above opens none), so both refuse "no lane",
	// never "no run on this lease" -- the fresh instance behaves exactly
	// as the original does for a run already ended.
	stopArgs := map[string]any{"run_id": id, "step": "unit", "reason": "swap"}
	_, origErr := (&StopSuite{Runs: original}).Tool().Call(context.Background(), stopArgs)
	_, freshErr := (&StopSuite{Runs: fresh}).Tool().Call(context.Background(), stopArgs)
	if origErr == nil || freshErr == nil {
		t.Fatalf("stop_suite for an ended run answered original %v, fresh %v, want both refused", origErr, freshErr)
	}
	if strings.Contains(origErr.Error(), "no run") || strings.Contains(freshErr.Error(), "no run") {
		t.Fatalf("stop_suite answered original %v, fresh %v, want \"no lane\" rather than \"no run on this lease\"", origErr, freshErr)
	}
	if origErr.Error() != freshErr.Error() {
		t.Fatalf("stop_suite answered original %v, fresh %v, want the identical refusal", origErr, freshErr)
	}
}
