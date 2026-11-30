package nodev1

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"projectmesh.io/mesh-cli/internal/meshapi"
	"projectmesh.io/mesh-cli/internal/nodetools"
	"projectmesh.io/mesh-cli/internal/sandbox"
	"projectmesh.io/mesh-cli/internal/scheduler"
)

// A required service dying mid-lease, at its own process cap, is named
// in the node's log and stops the lease's own open run_suite lane with
// its exit code and that the cap was reached — never ending the lease
// itself (ADR-007's amendment, a dead service names itself in the
// lease log and the suite's result).
func TestWatchServicesNamesADeadRequiredServiceAndStopsOpenLanes(t *testing.T) {
	f := &sandbox.Fake{}
	// the Fake runtime's own RunAgent (unlike a real podman) answers a
	// step instantly unless told otherwise: block until the step's own
	// ctx is cancelled, as stop_suite's lane stop already does, so the
	// lane stays open for watchServices to find and stop.
	f.Agent = func(ctx context.Context, _ sandbox.AgentSpec) (sandbox.Exit, error) {
		<-ctx.Done()
		return sandbox.Exit{}, nil
	}
	var logMu sync.Mutex
	var logLines []string
	logf := func(format string, args ...any) {
		line := strings.TrimSpace(fmt.Sprintf(format, args...))
		logMu.Lock()
		logLines = append(logLines, line)
		logMu.Unlock()
		t.Log(line)
	}

	rt := &Runtime{WorkRoot: t.TempDir(), Logf: logf, PodWatchEvery: 20 * time.Millisecond,
		Scheduler: scheduler.New(scheduler.Capacity{CPUs: 64, MemGB: 128, Slots: 30})}
	rt.Pods = &sandbox.Sandbox{Runtime: f, Logf: logf, Config: sandbox.Config{
		Image: "mesh-node:test", Limits: sandbox.Limits{CPUs: 1, Memory: "1g"},
		Registries: sandbox.DefaultRegistries, ServiceTimeout: 5 * time.Second,
	}}
	// Run() backfills this from Pods once it starts; the test drives
	// openLeasePod directly, so it must set it itself (watchServices,
	// like watchPod beside it, reads the lease's agents through it).
	rt.Sandbox = f

	ws := t.TempDir()
	if out, err := exec.Command("git", "-C", ws, "init", "-q").CombinedOutput(); err != nil {
		t.Fatalf("git init: %v %s", err, out)
	}
	if err := os.MkdirAll(filepath.Join(ws, ".runsheet"), 0o755); err != nil {
		t.Fatal(err)
	}
	validateYML := "suites:\n  - name: dbstep\n    kind: lint\n    command: \"sleep 5\"\n"
	if err := os.WriteFile(filepath.Join(ws, ".runsheet", "validate.yml"), []byte(validateYML), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(ws, ".mesh"), 0o755); err != nil {
		t.Fatal(err)
	}
	servicesYML := "db:\n  image: postgres:16\n  pids: 200\n"
	if err := os.WriteFile(filepath.Join(ws, ".mesh", "services.yml"), []byte(servicesYML), 0o644); err != nil {
		t.Fatal(err)
	}

	b := &meshapi.Brief{JobID: "job-1", LeaseID: "lease-1", LeaseN: 1, Kind: "validate", Product: "runsheet", Tenant: "acme",
		NodeTools: []string{nodetools.RunSuiteTool}, EvidenceRequired: []string{nodetools.RunSuiteTool},
		Resources: meshapi.Resources{CPUs: 4, MemGB: 8}}

	ctx, cancel := context.WithCancel(context.Background())
	var closers []func() error
	t.Cleanup(func() {
		cancel()
		for _, c := range closers {
			c()
		}
	})
	lp, err := rt.openLeasePod(ctx, b, ws, nil, func(_ string, c func() error) { closers = append(closers, c) })
	if err != nil {
		t.Fatalf("opening the lease's own pod: %v", err)
	}
	var sawDB bool
	for _, st := range lp.statuses {
		if st.Name == "db" {
			sawDB = true
			if !st.Required {
				t.Fatalf("db: want required by default, got not required")
			}
			if st.PidsCap != 200 {
				t.Fatalf("db: PidsCap = %d, want 200 (its own pids:)", st.PidsCap)
			}
		}
	}
	if !sawDB {
		t.Fatalf("the lease's pod statuses do not name db: %v", lp.statuses)
	}

	rt.leases.Put(b.LeaseID, &running{})

	laneCtx, end := context.WithCancelCause(ctx)
	t.Cleanup(func() { end(nil) })
	_, key, _ := ed25519.GenerateKey(rand.Reader)
	rec := &nodetools.Recorder{Lease: nodetools.Lease{JobID: b.JobID, LeaseID: b.LeaseID, LeaseN: 1, Product: b.Product, Tenant: b.Tenant},
		Signer: &nodetools.Signer{NodeKey: key}, Mesh: &evidenceMesh{}}
	suite := &nodetools.RunSuite{Workspace: ws, Recorder: rec, Run: watchSuites(lp.suites, end), Wait: 100 * time.Millisecond,
		Context: laneCtx, Began: time.Now(), Budget: rt.suiteBudget(b, ws)}
	rt.setRunSuite(b.LeaseID, suite)

	watchCtx, stopWatch := context.WithCancel(ctx)
	t.Cleanup(stopWatch)
	go rt.watchServices(watchCtx, b.LeaseID, lp)

	tool := suite.Tool()
	decode := func(args map[string]any) map[string]any {
		t.Helper()
		text, err := tool.Call(context.Background(), args)
		if err != nil {
			t.Fatalf("run_suite: %v", err)
		}
		var m map[string]any
		if jerr := json.Unmarshal([]byte(text), &m); jerr != nil {
			t.Fatalf("%q: %v", text, jerr)
		}
		return m
	}

	ans := decode(map[string]any{"suites": []any{"dbstep"}})

	pod := sandbox.Pod{Name: lp.name}
	f.EndAgent(sandbox.SidecarName(pod, "db"), sandbox.Exit{Code: 1, PidsPeak: 200})

	for i := 0; ans["status"] == "running" && i < 200; i++ {
		ans = decode(map[string]any{"run_id": ans["run_id"]})
	}
	if ans["status"] != "finished" {
		t.Fatalf("the run did not finish in time: %v", ans)
	}

	steps, _ := ans["steps"].([]any)
	if len(steps) != 1 {
		t.Fatalf("want 1 step, got %v", ans)
	}
	step := steps[0].(map[string]any)
	if stopped, _ := step["stopped"].(bool); !stopped {
		t.Fatalf("dbstep: want stopped, got %v", step)
	}
	reason, _ := step["stop_reason"].(string)
	for _, want := range []string{"db", "exited 1", "process cap reached"} {
		if !strings.Contains(reason, want) {
			t.Fatalf("stop_reason %q does not name %q", reason, want)
		}
	}

	logMu.Lock()
	defer logMu.Unlock()
	var found bool
	for _, line := range logLines {
		if strings.Contains(line, "db") && strings.Contains(line, "exited 1") && strings.Contains(line, "process cap reached") {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("the lease log does not name the dead service, its exit code and the cap reached: %v", logLines)
	}
}
