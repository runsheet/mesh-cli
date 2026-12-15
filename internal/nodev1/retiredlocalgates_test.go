package nodev1

import (
	"context"
	"testing"
	"time"

	"projectmesh.io/mesh-cli/internal/meshapi"
	"projectmesh.io/mesh-cli/internal/scheduler"
)

// Goal mesh-places-every-job-and-the-node-only-runs-it, item 8: the
// node's reserves and local take-gates for the lease it is given are
// retired, and Mesh's own take alone decides whether a lease is
// granted. A lease Mesh's take hands the node starts at once even
// when the scheduler's whole capacity is exactly the lease's own
// ask — what an old validation or assistant reserve would have
// carved a slice out of first, the slice this lease could never have
// drawn on — and even when Pressure is configured, and would itself
// answer, as the retired admission gate once would have refused this
// very kind outright: neither a reserve nor PressureGate is ever
// consulted on a take any more (lease.go, actorlease.go), so the
// lease starts with no local wait, no refusal and no reserve draw.
// Its hold still appears in the Scheduler's own ledger while it
// runs — the ledger run_suite's own lane admission
// (reserveLanes/TakeAllYielding, admit.go, lanes.go) reads, which
// this item leaves untouched.
func TestALeaseStartsAtOnceDespiteARetiredReserveAndPressureCondition(t *testing.T) {
	sess := &stubSession{calls: []string{"conform/submit"}, result: SessionResult{SessionID: "s"}}
	var g *rig
	var started time.Time
	var freeWhileRunning scheduler.Capacity
	var waitingWhileRunning int
	sess.inspect = func(SessionSpec) {
		started = time.Now()
		freeWhileRunning = g.rt.Scheduler.Free()
		waitingWhileRunning = len(g.rt.Scheduler.Waiting())
	}
	g = newRig(t, sess)
	// the whole node, not merely what is left once a reserve is carved
	// out of it: with no reserve ever configured any more (noderun.go),
	// this is simply the lease's own ask.
	g.rt.Scheduler = scheduler.New(scheduler.Capacity{CPUs: 2, MemGB: 4, Slots: 1})
	g.rt.Pressure = &PressureGate{
		Settings: PressureSettings{Priority: []string{"build"}},
		Probe:    &fakePressureProbe{mem: PSIReading{FullAvg10: 99, Has: true}},
	}
	// proof the gate itself still answers the way the retired
	// admission check once read it, grounded in the real wall clock
	// the production call (time.Now()) actually reads: priming
	// memSince at a timestamp already DefaultPressureSustained*2 in
	// the past, rather than at a synthetic "t0" close to real now,
	// means a later call with the real time.Now() — exactly what
	// lease.go's and actorlease.go's deleted admission call used —
	// lands well past the sustained window and still names this
	// lease's own kind.
	past := time.Now().Add(-2 * DefaultPressureSustained)
	if got := g.rt.Pressure.Pressured("build", past); got != "" {
		t.Fatalf("Pressured(build, past) = %q at the first over-threshold reading, want open", got)
	}
	if got := g.rt.Pressure.Pressured("build", time.Now()); got == "" {
		t.Fatal("Pressured(build, time.Now()) = open, want build named: this is the very condition the retired admission gate would once have refused a build take on")
	}

	before := time.Now()
	g.offer(t, func(b *meshapi.Brief) { b.Kind = "build"; b.Resources = meshapi.Resources{CPUs: 2, MemGB: 4} })
	if err := run(t, g, context.Background()); err != nil {
		t.Fatal(err)
	}

	if waited := started.Sub(before); waited > 2*time.Second {
		t.Fatalf("the session started %s after the offer, want at once: no local wait", waited)
	}
	if waitingWhileRunning != 0 {
		t.Fatalf("the scheduler had %d leases waiting for room while this one ran, want none: no reserve left it short", waitingWhileRunning)
	}
	if freeWhileRunning.CPUs != 0 || freeWhileRunning.MemGB != 0 {
		t.Fatalf("free room while the lease ran = %+v, want none: its own hold alone used the whole capacity, with no reserve drawn alongside it", freeWhileRunning)
	}
	if calls := g.fake.Calls("hand-back"); len(calls) != 0 {
		t.Fatalf("the lease was handed back: %v", calls)
	}
	if calls := g.fake.Calls("finish"); len(calls) != 1 {
		t.Fatalf("the lease did not finish normally: %d finish calls", len(calls))
	}
}
