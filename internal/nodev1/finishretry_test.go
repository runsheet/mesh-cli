package nodev1

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"projectmesh.io/mesh-cli/internal/meshapi"
	"projectmesh.io/mesh-cli/internal/scheduler"
	"projectmesh.io/mesh-cli/internal/tripline"
	"projectmesh.io/mesh-cli/internal/tripline/triplinetest"
)

// A Finish Mesh refuses with an unknown field holds the lease — it is
// never released, and its one result is never lost — and gates every
// new lease of the same kind until the fake is fixed and the held
// lease's retry lands.
func TestAFinishRefusedAnUnknownFieldHoldsTheLeaseAndGatesTheKind(t *testing.T) {
	sess := &stubSession{calls: []string{"conform/submit"}, result: SessionResult{SessionID: "sess-held"}}
	g := newRig(t, sess)
	g.rt.Scheduler = scheduler.New(scheduler.Capacity{CPUs: 4, MemGB: 8, Slots: 2})
	g.rt.Once = false
	g.rt.FinishRetryEvery = 20 * time.Millisecond
	g.fake.SetRefuseFinishField("result")

	job1 := g.offer(t, nil)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- g.rt.Run(ctx) }()

	var lease1 string
	waitFor(t, "the first lease taken", func() bool {
		lease1 = g.fake.LeaseOf(job1)
		return lease1 != ""
	})
	waitFor(t, "the first finish refused and the kind gated", func() bool {
		return g.rt.finishGateReason("conform/echo") != ""
	})
	if ended := g.fake.Ended(lease1); ended != "" {
		t.Fatalf("lease %s ended %q while its finish stands refused", lease1, ended)
	}

	// a second lease of the same kind, offered while the first is held
	// refused, is handed back at once rather than taken
	job2 := g.offer(t, nil)
	waitFor(t, "the second lease's hand-back", func() bool {
		return len(g.fake.Calls("hand-back")) >= 1
	})
	hbCalls := g.fake.Calls("hand-back")
	if len(hbCalls) != 1 {
		t.Fatalf("%d hand-backs, want 1", len(hbCalls))
	}
	lease2 := g.fake.LeaseOf(job2)
	if hbCalls[0].LeaseID != lease2 {
		t.Fatalf("hand-back %+v is not of the second lease %s", hbCalls[0], lease2)
	}
	var hb meshapi.HandBackRequest
	json.Unmarshal(hbCalls[0].Body, &hb)
	if hb.Cause != meshapi.CauseCannotRun {
		t.Fatalf("hand-back cause %q, want cannot_run", hb.Cause)
	}
	if !strings.Contains(hb.Reason, "the node took no new lease of this kind: ") || !strings.Contains(hb.Reason, `unknown field "result"`) {
		t.Fatalf("hand-back reason %q", hb.Reason)
	}
	// the held lease's own finish is untouched by the second lease's
	// refusal: still not ended, still gated
	if ended := g.fake.Ended(lease1); ended != "" {
		t.Fatalf("lease %s ended %q while its finish still stands refused", lease1, ended)
	}

	// the same request is retried verbatim: no duplicated or altered
	// result across the refused attempts
	var firstResult json.RawMessage
	for _, c := range g.fake.Calls("finish") {
		var req meshapi.FinishRequest
		json.Unmarshal(c.Body, &req)
		if firstResult == nil {
			firstResult = req.Result
		} else if string(req.Result) != string(firstResult) {
			t.Fatalf("a retry's result %s differs from the first %s", req.Result, firstResult)
		}
	}

	g.fake.SetRefuseFinishField("")
	waitFor(t, "the held lease's finish to land and the gate to lift", func() bool {
		return g.fake.Ended(lease1) == "finish" && g.rt.finishGateReason("conform/echo") == ""
	})

	cancel()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the runtime did not stop")
	}
}

// Exactly one Tripline event fires for the whole refused episode, naming
// the refused field and the node, no matter how many attempts the retry
// loop makes before the fake is fixed.
func TestAFinishRefusedAnUnknownFieldFiresExactlyOneTriplineEvent(t *testing.T) {
	sess := &stubSession{calls: []string{"conform/submit"}, result: SessionResult{SessionID: "sess-tripline"}}
	g := newRig(t, sess)
	g.rt.FinishRetryEvery = 5 * time.Millisecond
	g.fake.SetRefuseFinishField("result")

	srv := triplinetest.NewServer(t)
	enabled := true
	rep, err := tripline.New(tripline.Config{DSN: srv.DSN(), Enabled: &enabled}, "test-node", "v-test")
	if err != nil {
		t.Fatalf("tripline.New: %v", err)
	}
	g.rt.Tripline = rep

	job := g.offer(t, nil)
	done := make(chan error, 1)
	go func() { done <- g.rt.Run(context.Background()) }()

	waitFor(t, "several retried finish attempts", func() bool {
		return len(g.fake.Calls("finish")) >= 3
	})

	g.fake.SetRefuseFinishField("")
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the runtime did not stop")
	}
	if ended := g.fake.Ended(g.fake.LeaseOf(job)); ended != "finish" {
		t.Fatalf("lease ended %q, want finish once the fake was fixed", ended)
	}

	if !srv.Wait(1, 2*time.Second) {
		t.Fatalf("no Tripline event arrived; got %d", len(srv.Events()))
	}
	events := srv.Events()
	if len(events) != 1 {
		t.Fatalf("%d Tripline events, want exactly 1", len(events))
	}
	ev := events[0]
	if !strings.Contains(ev.ExceptionValue, `unknown field "result"`) {
		t.Fatalf("event exception value %q does not name the refused field", ev.ExceptionValue)
	}
	if ev.Tags["node"] != "test-node" {
		t.Fatalf("event tags %+v do not name the node", ev.Tags)
	}
}

// keepFinishing's own retry ticker renews the lease with Mesh alongside
// each Finish retry: the lease's own renew goroutine has already
// stopped by the time keepFinishing starts (runLease cancels it and
// waits for it before calling report), so with no renewal of its own
// an unbounded refused episode would let Mesh's lease TTL lapse during
// exactly the outage this retry loop is built to survive.
func TestKeepFinishingRenewsTheLeaseWhileRefused(t *testing.T) {
	sess := &stubSession{calls: []string{"conform/submit"}, result: SessionResult{SessionID: "sess-renew"}}
	g := newRig(t, sess)
	g.rt.FinishRetryEvery = 10 * time.Millisecond
	g.fake.SetRefuseFinishField("result")

	job := g.offer(t, nil)
	done := make(chan error, 1)
	go func() { done <- g.rt.Run(context.Background()) }()

	var lease string
	waitFor(t, "the lease taken", func() bool {
		lease = g.fake.LeaseOf(job)
		return lease != ""
	})
	waitFor(t, "the finish refused and the kind gated", func() bool {
		return g.rt.finishGateReason("conform/echo") != ""
	})
	before := len(g.fake.Calls("renew"))
	waitFor(t, "several more renewals while the finish stands refused", func() bool {
		return len(g.fake.Calls("renew")) >= before+3
	})
	if ended := g.fake.Ended(lease); ended != "" {
		t.Fatalf("lease %s ended %q while its finish stands refused", lease, ended)
	}

	g.fake.SetRefuseFinishField("")
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the runtime did not stop")
	}
	if ended := g.fake.Ended(lease); ended != "finish" {
		t.Fatalf("lease ended %q, want finish once the fake was fixed", ended)
	}
}

// A renewal that comes back saying the lease is gone — Mesh having
// already reassigned or expired it while keepFinishing held it —
// stops the retry loop at once, the same way a Finish saying so would:
// no further Finish calls, and the kind's gate lifts.
func TestKeepFinishingStopsWhenARenewalSaysTheLeaseIsGone(t *testing.T) {
	sess := &stubSession{calls: []string{"conform/submit"}, result: SessionResult{SessionID: "sess-gone"}}
	g := newRig(t, sess)
	g.rt.FinishRetryEvery = 10 * time.Millisecond
	g.fake.SetRefuseFinishField("result")

	job := g.offer(t, nil)
	done := make(chan error, 1)
	go func() { done <- g.rt.Run(context.Background()) }()

	var lease string
	waitFor(t, "the lease taken", func() bool {
		lease = g.fake.LeaseOf(job)
		return lease != ""
	})
	waitFor(t, "the finish refused and the kind gated", func() bool {
		return g.rt.finishGateReason("conform/echo") != ""
	})

	g.fake.ExpireLease(lease)

	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the runtime did not stop")
	}
	if reason := g.rt.finishGateReason("conform/echo"); reason != "" {
		t.Fatalf("the kind is still gated after the lease was gone: %q", reason)
	}
	finishCalls := len(g.fake.Calls("finish"))
	time.Sleep(50 * time.Millisecond)
	if n := len(g.fake.Calls("finish")); n != finishCalls {
		t.Fatalf("finish retried after the lease was gone: %d calls, then %d", finishCalls, n)
	}
}

// A Finish that fails because the lease is gone or its generation is
// stale ends the lease exactly as before this change: no retry, no
// gate on the kind, and no Tripline event — those two refusals are not
// the "node ahead of Mesh" case keepFinishing holds a lease for.
func TestAFinishThatFailsLeaseGoneOrGenerationRefusedIsNotRetriedOrGated(t *testing.T) {
	cases := []struct {
		name   string
		status int
	}{
		{"lease gone", http.StatusNotFound},
		{"stale generation", http.StatusConflict},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			sess := &stubSession{calls: []string{"conform/submit"}, result: SessionResult{SessionID: "sess-" + c.name}}
			g := newRig(t, sess)
			g.fake.RefuseFinish = func(meshapi.FinishRequest) int { return c.status }

			srv := triplinetest.NewServer(t)
			enabled := true
			rep, err := tripline.New(tripline.Config{DSN: srv.DSN(), Enabled: &enabled}, "test-node", "v-test")
			if err != nil {
				t.Fatalf("tripline.New: %v", err)
			}
			g.rt.Tripline = rep

			job := g.offer(t, nil)
			if err := run(t, g, context.Background()); err != nil {
				t.Fatal(err)
			}
			lease := g.fake.LeaseOf(job)
			if ended := g.fake.Ended(lease); ended != "" {
				t.Fatalf("lease %s ended %q; a refused finish never ends the lease at Mesh", lease, ended)
			}
			if n := len(g.fake.Calls("finish")); n != 1 {
				t.Fatalf("%d finish calls, want 1: the session stops at once and the call is not retried", n)
			}
			if reason := g.rt.finishGateReason("conform/echo"); reason != "" {
				t.Fatalf("the kind is gated: %q", reason)
			}
			if events := srv.Events(); len(events) != 0 {
				t.Fatalf("%d Tripline events, want 0", len(events))
			}
		})
	}
}
