//go:build e2e

package nodev1

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"projectmesh.io/mesh-cli/internal/meshapi"
	"projectmesh.io/mesh-cli/internal/sandbox"
	"projectmesh.io/mesh-cli/internal/scheduler"
)

// TestAnOfferDuringAnUpgradesHandOffWaitsForTheNextProcess: an upgrade
// stops the claim loop before it writes its hand-off (adr-044's
// amendment, 2026-12-14). With a lease running and a take in flight,
// Upgrade lets the take answer and starts no other; an offer then
// arrives while it is writing the running lease's hand-off: the old
// process never takes it -- Mesh leases it to no one -- and the process
// that starts after the swap, on the same work root, takes it and
// finishes it. No lease is handed back at all, so none node_restart.
func TestAnOfferDuringAnUpgradesHandOffWaitsForTheNextProcess(t *testing.T) {
	held := &stubSession{calls: []string{"conform/submit"}, hold: make(chan struct{})}
	g, _ := actorRig(t, held)
	// room for a second lease, so the claim loop is asking Mesh for one
	// while the first runs
	g.rt.Once = false
	g.rt.Scheduler = scheduler.New(scheduler.Capacity{CPUs: 4, MemGB: 8, Slots: 2})
	g.rt.Node.CapacityTotal = meshapi.Capacity{CPUs: 4, MemGB: 8, Slots: 2}
	// a take waits long enough to still be in flight when Upgrade
	// begins, which waits for it to answer before writing any hand-off
	g.fake.TakeWait = time.Second

	running := g.offer(t, nil)
	oldCtx, stopOld := context.WithCancel(context.Background())
	defer stopOld()
	oldDone := make(chan error, 1)
	go func() { oldDone <- g.rt.Run(oldCtx) }()
	waitFor(t, "the running lease's session", func() bool { return len(held.specsSoFar()) == 1 })
	runningLease := g.fake.LeaseOf(running)
	// the take after the one that leased it: waiting on the fake's
	// TakeWait, since nothing else is offered yet
	waitFor(t, "the claim loop's take in flight beside it", func() bool { return len(g.fake.Calls("take")) >= 2 })

	// the offer lands inside Upgrade, right after the running lease's
	// hand-off is written: disownEgress runs only there, under the lock
	// Upgrade holds for its whole body.
	var offered string
	l, ok := g.rt.leases.Get(runningLease)
	if !ok {
		t.Fatalf("lease %s is not live", runningLease)
	}
	g.rt.mu.Lock()
	l.disownEgress = func() { offered = g.offer(t, nil) }
	g.rt.mu.Unlock()

	if handedBack := g.rt.Upgrade("the node is updating"); len(handedBack) != 0 {
		t.Fatalf("Upgrade handed back %q, want the running lease handed off", handedBack)
	}
	if offered == "" {
		t.Fatal("the offer was not made during Upgrade's hand-off")
	}

	// the old process does not take it: give a claim loop that kept
	// asking several of the fake's answers to have it
	time.Sleep(500 * time.Millisecond)
	if lease := g.fake.LeaseOf(offered); lease != "" {
		t.Fatalf("the old process took the offer made during its upgrade (lease %s)", lease)
	}
	if n := len(held.specsSoFar()); n != 1 {
		t.Fatalf("%d sessions on the old process, want the running lease's alone", n)
	}

	// the old process ends -- its running lease finished, as a real one
	// would after the swap only in the pod the next process adopts; here
	// it finishes before the stand-in for that process starts, so the
	// adoption is not what this test is about
	close(held.hold)
	waitFor(t, "the running lease's finish", func() bool { return len(g.fake.Calls("finish")) == 1 })
	stopOld()
	select {
	case <-oldDone:
	case <-time.After(10 * time.Second):
		t.Fatal("the old process's Run did not end")
	}

	// the new process: a fresh Runtime on the same work root and the same
	// Mesh, its own session, as the swapped binary starts
	fresh := &stubSession{calls: []string{"conform/submit"}}
	next := &Runtime{
		ModelUpstreams: g.rt.ModelUpstreams,
		SigningKey:     g.rt.SigningKey,
		API:            g.rt.API,
		Node:           g.rt.Node,
		WorkRoot:       g.rt.WorkRoot,
		MeshBinary:     g.rt.MeshBinary,
		Session:        fresh,
		Once:           true,
		Logf:           t.Logf,
		Backoff:        10 * time.Millisecond,
		GitUpstream:    g.rt.GitUpstream,
		Actors:         true,
		Sandbox:        &sandbox.Fake{},
		PodWatchEvery:  10 * time.Millisecond,
		Scheduler:      scheduler.New(scheduler.Capacity{CPUs: 4, MemGB: 8, Slots: 2}),
	}
	g.fake.TakeWait = 0
	nextDone := make(chan error, 1)
	go func() { nextDone <- next.Run(context.Background()) }()
	select {
	case err := <-nextDone:
		if err != nil {
			t.Fatalf("the new process's Run = %v", err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("the new process did not take and finish the offer")
	}
	if g.fake.LeaseOf(offered) == "" || len(fresh.specsSoFar()) != 1 {
		t.Fatalf("the new process did not take the offer: lease %q, %d sessions", g.fake.LeaseOf(offered), len(fresh.specsSoFar()))
	}
	if n := len(g.fake.Calls("finish")); n != 2 {
		t.Fatalf("%d finishes, want the running lease's and the offer's", n)
	}

	for _, c := range g.fake.Calls("hand-back") {
		var hb meshapi.HandBackRequest
		json.Unmarshal(c.Body, &hb)
		if hb.Cause == meshapi.CauseNodeRestart {
			t.Fatalf("lease %s handed back node_restart: %+v", c.LeaseID, hb)
		}
	}
	if n := len(g.fake.Calls("hand-back")); n != 0 {
		t.Fatalf("%d hand-backs, want none: the offer was never leased to the old process", n)
	}
}
