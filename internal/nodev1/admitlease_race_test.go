package nodev1

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"projectmesh.io/mesh-cli/internal/meshapi"
)

// TestAdmitLeaseRefusesALeaseWhoseTakeAnsweredDuringUpgradesSnapshot is the
// one invariant the amendment of 2026-12-14 (adr-044) rests on: a lease
// whose take answers once Upgrade has set r.upgrading -- racing Upgrade's
// own re-lock of r.mu for its snapshot-and-write loop -- is refused by
// admitLease outright, never added to r.leases with neither a hand-off nor
// a hand-back for the next process to pick up. Unlike the e2e test of the
// same amendment (upgrade_stop_e2e_test.go), whose "take in flight" never
// answers with a lease admitLease has not already seen, this calls
// beginTake/endTake/admitLease directly -- the same sequence runActor and
// runLease follow once their own take answers -- so deleting the guard in
// admitLease (the `if r.upgrading { return false }`) still builds and
// still passes the e2e test, but fails this one.
func TestAdmitLeaseRefusesALeaseWhoseTakeAnsweredDuringUpgradesSnapshot(t *testing.T) {
	r := &Runtime{WorkRoot: t.TempDir(), Logf: t.Logf}
	const runningID = "running-lease"
	r.leases.Put(runningID, &running{
		cancel: func(error) {},
		brief:  &meshapi.Brief{JobID: "job-1", LeaseID: runningID},
	})

	// the take in flight, exactly as the claim loop gates it (runtime.go's
	// own call before it asks Mesh for a lease).
	if !r.beginTake() {
		t.Fatal("beginTake refused with no upgrade in flight")
	}

	upgradeDone := make(chan []string, 1)
	go func() { upgradeDone <- r.Upgrade("the node is updating") }()
	waitFor(t, "Upgrade to set upgrading and wait for the take in flight", r.isUpgrading)

	// the take "answers" now, with a real lease to admit: endTake is what
	// frees Upgrade to take r.mu for its snapshot, so admitLease's own
	// lock below genuinely races Upgrade's for it.
	r.endTake()
	const arrivedID = "arrived-lease"
	admitted := r.admitLease(arrivedID, &running{
		cancel: func(error) {},
		brief:  &meshapi.Brief{JobID: "job-2", LeaseID: arrivedID},
	})

	if admitted {
		t.Fatal("admitLease admitted a lease whose take answered once Upgrade had begun")
	}
	if _, ok := r.leases.Get(arrivedID); ok {
		t.Fatal("the refused lease was still added to r.leases")
	}

	select {
	case handedBack := <-upgradeDone:
		if len(handedBack) != 0 {
			t.Fatalf("Upgrade handed back %v, want none: only the running lease, written off", handedBack)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Upgrade did not return")
	}
	if _, err := os.Stat(filepath.Join(r.leaseDir(runningID), handoffFile)); err != nil {
		t.Fatalf("no hand-off file for the running lease: %v", err)
	}
}
