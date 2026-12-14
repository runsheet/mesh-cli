//go:build !windows

package commands

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"projectmesh.io/mesh-cli/internal/meshapi"
	"projectmesh.io/mesh-cli/internal/meshapi/meshapitest"
	"projectmesh.io/mesh-cli/internal/node"
	"projectmesh.io/mesh-cli/internal/nodev1"
	"projectmesh.io/mesh-cli/internal/sandbox"
	"projectmesh.io/mesh-cli/internal/scheduler"
)

// TestNodeUpdateDrainWithADeadlineHandsBackANeverEndingLease is the
// acceptance check for this item: `mesh node update`, against a lease
// that never ends, run with the new deadline setting -- the drain stops
// waiting once the deadline passes and hands the still-open lease back
// with cause node_update, rather than blocking indefinitely.
//
// It drives the real path `mesh node update` now calls: drainV1IfRunning
// (nodev1state.go) with a non-zero wait, which writes node.drain-wait and
// signals the real pid (the test's own, node.RunState.Started as `mesh
// node run` leaves it) with SIGUSR1 -- the real onDrainSignal handler
// noderun.go registers is wired here by hand, since constructing
// nodev1.Runtime directly bypasses nodeRunCmd.RunE's own wiring (the
// upgrade test's same pattern, nodeupgrade_v1_unix_test.go), reading
// takeV1DrainWait before calling rt.Drain -- never rt.Drain called
// directly.
func TestNodeUpdateDrainWithADeadlineHandsBackANeverEndingLease(t *testing.T) {
	fake := meshapitest.NewFake(t)
	mesh := httptest.NewServer(fake)
	t.Cleanup(mesh.Close)

	_, nodeKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}

	// a lease that never ends: hold is never closed.
	sess := &stubUpgradeSession{hold: make(chan struct{})}
	rt := &nodev1.Runtime{
		SigningKey: nodeKey,
		API:        &meshapi.Client{BaseURL: mesh.URL, Token: func(context.Context) (string, error) { return "machine", nil }},
		Node: meshapi.RegisterRequest{
			Name: "test-node", Version: "v0.0.0-test",
			CapacityTotal: meshapi.Capacity{CPUs: 4, MemGB: 8, Slots: 1},
			SigningKey:    "ed25519:AAAA",
		},
		WorkRoot:       t.TempDir(),
		MeshBinary:     "/usr/local/bin/mesh",
		Session:        sess,
		Once:           false,
		Logf:           t.Logf,
		Backoff:        10 * time.Millisecond,
		Actors:         true,
		Sandbox:        &sandbox.Fake{},
		PodWatchEvery:  10 * time.Millisecond,
		HeartbeatEvery: time.Hour,
		DrainTick:      10 * time.Millisecond,
		Scheduler:      scheduler.New(scheduler.Capacity{CPUs: 4, MemGB: 8, Slots: 1}),
	}

	job := fake.Offer(func(b *meshapi.Brief) {
		b.Git = nil
		b.Servers = nil
		b.CredentialRef = ""
		b.Access = nil
		b.FinishTool = ""
		b.FinishSchema = nil
	})

	state := node.RunState{Dir: t.TempDir()}
	pid := os.Getpid()
	if err := v1Started(state, pid); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { v1Stopped(state, pid) })

	// mirrors noderun.go's own drain handler exactly: read and clear
	// the wait drainV1Node wrote before it signals, then call
	// rt.Drain with it -- never rt.Drain called directly.
	stop := onDrainSignal(func() {
		wait := takeV1DrainWait(state)
		rt.Drain("`mesh node drain` asked", wait)
	})
	defer stop()

	done := make(chan error, 1)
	go func() { done <- rt.Run(context.Background()) }()

	deadline := time.Now().Add(10 * time.Second)
	for sess.started() == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if n := sess.started(); n != 1 {
		t.Fatalf("session starts %d, want exactly one before the drain", n)
	}

	var out strings.Builder
	// the exact call `mesh node update` now makes (nodeupdate.go's
	// run(), through u.drainWait()): a short deadline stands in for
	// node.yaml's update.drain_wait / DefaultUpdateDrainWait.
	running, err := drainV1IfRunning(state, 150*time.Millisecond, &out)
	if err != nil {
		t.Fatalf("drainV1IfRunning: %v", err)
	}
	if !running {
		t.Fatal("drainV1IfRunning says nothing was running")
	}
	if !strings.Contains(out.String(), "handed back node_update") {
		t.Fatalf("drain message %q, want it to say what passing the deadline does", out.String())
	}

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run = %v, want nil once the deadline hands the lease back", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the drain waited past its deadline instead of handing the lease back")
	}

	hbCalls := fake.Calls("hand-back")
	if len(hbCalls) != 1 {
		t.Fatalf("hand-back calls %d, want exactly one for the never-ending lease", len(hbCalls))
	}
	var hb meshapi.HandBackRequest
	if err := json.Unmarshal(hbCalls[0].Body, &hb); err != nil {
		t.Fatalf("hand-back body: %v", err)
	}
	if hb.Cause != meshapi.CauseNodeUpdate {
		t.Fatalf("hand-back cause %q, want %q", hb.Cause, meshapi.CauseNodeUpdate)
	}
	if hbCalls[0].LeaseID == "" {
		t.Fatal("hand-back names no lease")
	}

	// the lease never finished on its own: it was handed back while
	// still held open.
	select {
	case <-sess.hold:
		t.Fatal("the session's hold was closed: the lease ended on its own, not on the deadline")
	default:
	}
	if n := len(fake.Calls("finish")); n != 0 {
		t.Fatalf("finish calls %d, want none: the never-ending lease should have been handed back, not finished", n)
	}
	_ = job
}
