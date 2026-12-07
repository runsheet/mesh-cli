package nodev1

import (
	"context"
	"path"
	"slices"
	"time"

	"projectmesh.io/mesh-cli/internal/meshapi"
	"projectmesh.io/mesh-cli/internal/scheduler"
)

// The node's capacity through the scheduler (ADR-044, Mesh v1 PR 3.1):
// with Runtime.Scheduler set (`mesh node run --actors-scheduler`) every
// lease holds a scheduler lease for its brief's resources, one job slot,
// one session of its model account and a shared hold on the build
// cache, from its take to its end; the node reports what no lease holds
// as `free` on every take, takes again only while a job slot is free,
// and runs its leases side by side. Without it the node runs one lease
// at a time and reports its whole capacity, as wave 0 did.

// roomWait bounds how long a lease Mesh gave the node waits for the
// scheduler's room — Mesh's ledger and the node's can disagree for a
// moment (a trim holding the cache, a lease that has not yet lapsed) —
// before the node hands it back cannot_run.
const roomWait = 30 * time.Second

// freeOf is the scheduler's free capacity as Mesh's take reads it.
func freeOf(s *scheduler.Scheduler) *meshapi.Capacity {
	f := s.Free()
	return &meshapi.Capacity{CPUs: f.CPUs, MemGB: f.MemGB, Slots: f.Slots}
}

// askOf is what a lease holds of the node: its brief's resources, a job
// slot, a session of its model account and the build cache shared, for
// a TTL of three renewals.
func askOf(b *meshapi.Brief, lease *meshapi.Lease) scheduler.Ask {
	every := time.Duration(lease.RenewEveryS) * time.Second
	if every <= 0 {
		every = 30 * time.Second
	}
	return scheduler.Ask{
		Owner: lease.LeaseID, CPUs: b.Resources.CPUs, MemGB: b.Resources.MemGB, Slot: true,
		Account: b.CredentialRef, Cache: scheduler.CacheShared, TTL: 3 * every,
	}
}

// assistantKind is whether b is one of the kinds the node keeps its
// reserve for (Runtime.AssistantKinds).
func (r *Runtime) assistantKind(b *meshapi.Brief) bool {
	if b == nil {
		return false
	}
	if b.Dispatcher != nil {
		// a dispatcher answers the assistant's asks (dispatcher.go)
		return true
	}
	k := path.Base(b.Kind)
	return slices.ContainsFunc(r.AssistantKinds, func(a string) bool { return path.Base(a) == k })
}

// buildKind is whether b is an automated build (goal
// a-waiting-gate-validation-goes-ahead-of-new-builds-on-the-node-9):
// its lease's own ask, and every lane ask built for it (reserveAsk,
// adoptLanes), carries scheduler.Ask.Build, so the scheduler never
// grants it ahead of a gate validation already waiting for room
// (buildgate.go) however little room it asks for.
func buildKind(b *meshapi.Brief) bool {
	return b != nil && path.Base(b.Kind) == "build"
}

// gateValidationKind is whether b is a gate validation: a check that
// must run before any further build changes the subject it gates again
// (same goal, and goal
// a-waiting-gate-validation-goes-ahead-of-new-builds-on-the-node-3) —
// validate and evaluate, named here whether or not the node's own
// validation reserve (Runtime.ValidationKinds) is configured for them,
// so Ask.Gate's scheduler-level refusal of a new build holds even on a
// node with no reserve set up. Named gateValidationKind, not gateKind,
// to not collide with hostgate.go's unrelated gateKind(reason string).
func gateValidationKind(b *meshapi.Brief) bool {
	if b == nil {
		return false
	}
	k := path.Base(b.Kind)
	return k == "validate" || k == "evaluate"
}

// leaseAsk is askOf for the node: an assistant kind's lease asks for the
// reserve (scheduler.Ask.Reserved), takes no job slot — the reserve is
// beside the slots — and does not hold the build cache, so neither a
// full node nor a cache trim keeps it waiting (goal
// one-assistant-dispatcher-per-org-answers-every-ask P1).
//
// A validation kind's lease draws the validation reserve first (P1 of
// goal a-v1-node-reserves-room-for-validations-and-sizes-its-reserves-from-use;
// reserveAsk), and keeps its slot and cache as before.
//
// What it holds of the node is its learned request (learnedrequest.go),
// not the brief's declared resources, once its kind has run enough
// measured leases to trust (goal a-job-is-sized-by-request-and-limit):
// the lease's own hard cap (the sandbox's limitsOf(b.Resources)) is
// unchanged either way.
//
// Which it holds is v1.admit_on (admiton.go): declared, the default,
// holds the brief's declared resources as before; requests holds the
// learned CPU request in their place. Memory is admitted on its declared
// size either way in this first cut (its headroom is goal
// a-jobs-memory-limit-keeps-burst-headroom).
func (r *Runtime) leaseAsk(b *meshapi.Brief, lease *meshapi.Lease) scheduler.Ask {
	ask := askOf(b, lease)
	if r.AdmitOn == AdmitOnRequests {
		req := r.leaseRequest(b)
		if req.CPUs != b.Resources.CPUs {
			r.logf("nodev1: lease %s (%s) is admitted on a learned request of %g cpus; its declared (and hard cap) is %g cpus",
				lease.LeaseID, path.Base(b.Kind), req.CPUs, b.Resources.CPUs)
		}
		ask.CPUs = req.CPUs
	}
	if r.assistantKind(b) {
		ask.Reserved, ask.Slot, ask.Cache = true, false, scheduler.CacheNone
		return ask
	}
	return r.reserveAsk(b, ask)
}

// reserveOpen is whether the node keeps a reserve for its assistant
// kinds with room left in it now.
func (r *Runtime) reserveOpen() bool {
	if r.Scheduler == nil || len(r.AssistantKinds) == 0 {
		return false
	}
	f := r.Scheduler.ReserveFree()
	return f.CPUs > 0 || f.MemGB > 0
}

// takeReserved names on tr the room the node keeps for its assistant
// kinds, when it keeps any with room left (Mesh places one of them that
// fits free and reserved together first); with reservedOnly — a hot
// host, or no job slot free — the take offers that room alone, its
// general free zero.
//
// The validation reserve is named beside it (goal
// a-v1-node-reserves-room-for-validations-and-sizes-its-reserves-from-use
// P1) while it has room and a job slot is free — a validation takes
// one — but never on a hot host's take. A take names one reserved room
// for all its kinds, so each reserve is named only while it has room
// for the largest lease of its kinds the node has held (reserveNeed):
// Mesh then never places one of them in the other's room.
func (r *Runtime) takeReserved(tr *meshapi.TakeRequest, reservedOnly bool) {
	noSlot := r.Scheduler != nil && r.Scheduler.Total().Slots > 0 && r.Scheduler.Free().Slots <= 0
	var room meshapi.Capacity
	var kinds []string
	if r.reserveOpen() && r.reserveFits(scheduler.AssistantReserve) {
		f := r.Scheduler.ReserveFree()
		room.CPUs, room.MemGB = room.CPUs+f.CPUs, room.MemGB+f.MemGB
		kinds = append(kinds, r.AssistantKinds...)
	}
	if !reservedOnly && !noSlot && len(r.ValidationKinds) > 0 && r.reserveFits(ValidationReserveName) {
		// the rest of it alone: its person share is for a person's
		// validation, and Mesh would place an automated one there too
		f := r.Scheduler.ReserveFreeFor(ValidationReserveName, false)
		room.CPUs, room.MemGB = room.CPUs+f.CPUs, room.MemGB+f.MemGB
		kinds = append(kinds, r.ValidationKinds...)
	}
	if len(kinds) == 0 {
		return
	}
	tr.Reserved = &room
	tr.ReservedKinds = kinds
	if reservedOnly || noSlot {
		tr.Free = &meshapi.Capacity{}
	}
}

// reserveFits is whether reserve name has room free now for the
// largest lease of its kinds the node has held (any room, before it has
// held one).
func (r *Runtime) reserveFits(name string) bool {
	if r.Scheduler == nil {
		return false
	}
	f := r.Scheduler.ReserveFreeFor(name, false)
	if f.CPUs <= 0 && f.MemGB <= 0 {
		return false
	}
	r.mu.Lock()
	need := r.reserveNeed[0]
	if name == ValidationReserveName {
		need = r.reserveNeed[1]
	}
	r.mu.Unlock()
	return f.CPUs+1e-9 >= need.CPUs && f.MemGB+1e-9 >= need.MemGB
}

// noteReserveNeed keeps ask's room as its reserve's largest lease yet
// (reserveFits).
func (r *Runtime) noteReserveNeed(ask scheduler.Ask) {
	i := -1
	if ask.Reserved {
		i = 0
	} else if ask.Reserve == ValidationReserveName {
		i = 1
	}
	if i < 0 {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	n := &r.reserveNeed[i]
	n.CPUs, n.MemGB = max(n.CPUs, ask.CPUs), max(n.MemGB, ask.MemGB)
}

// holdCapacity takes the lease's room in the scheduler, waiting at most
// roomWait; nil and no error when the node has no scheduler.
func (r *Runtime) holdCapacity(ctx context.Context, b *meshapi.Brief, lease *meshapi.Lease) (*scheduler.Lease, error) {
	if r.Scheduler == nil {
		return nil, nil
	}
	ask := r.leaseAsk(b, lease)
	r.noteReserveNeed(ask)
	l, err := r.Scheduler.TryTake(ask)
	if err == nil {
		return l, nil
	}
	r.logf("nodev1: lease %s (%s) waits for room in %s: %v", lease.LeaseID, path.Base(b.Kind), waiterOf(ask).Room(), err)
	wctx, cancel := context.WithTimeout(ctx, roomWait)
	defer cancel()
	return r.Scheduler.Take(wctx, ask)
}

// waiterOf is ask as the holding report names a waiter.
func waiterOf(ask scheduler.Ask) scheduler.Waiter {
	w := scheduler.Waiter{Owner: ask.Owner, Reserve: ask.Reserve, Person: ask.Person, Repo: ask.Repo, CPUs: ask.CPUs, MemGB: ask.MemGB}
	if ask.Reserved && w.Reserve == "" {
		w.Reserve = scheduler.AssistantReserve
	}
	return w
}

// waitForSlot waits until the scheduler has a job slot free, so the node
// takes no lease it has no slot for; at once without a scheduler. A
// trim of the build cache pending or running is no slot free, whatever
// the node's slots: the node asks Mesh for nothing it would hand back
// cannot_run (goal a-cache-trim-never-turns-work-away).
func (r *Runtime) waitForSlot(ctx context.Context) {
	if r.Scheduler == nil {
		return
	}
	for ctx.Err() == nil {
		ch := r.Scheduler.Changed()
		if !r.Scheduler.Trimming() && (r.Scheduler.Total().Slots <= 0 || r.Scheduler.Free().Slots > 0) {
			return
		}
		// no slot, or a trim: the reserve still takes an assistant's
		// lease, which holds neither (takeReserved offers it alone)
		if r.reserveOpen() {
			return
		}
		// a lease that lapses frees its slot without a change to wake on
		t := time.NewTimer(time.Second)
		select {
		case <-ctx.Done():
		case <-ch:
		case <-t.C:
		}
		t.Stop()
	}
}

// SetCapacity changes what the node offers, without ending any lease
// already held (ADR-044 amendment, 2026-11-03): it is the node's
// capacity setter. It updates the node's own registered total — what
// every heartbeat reports and, with no scheduler, what every take reads
// — and, with a scheduler, calls Scheduler.SetTotal, keeping the
// scheduler's own Accounts and AccountSlots as they stood. SetTotal
// wakes every waiter but touches no lease the scheduler already holds:
// a lease that no longer fits the new total stays held until it ends;
// the scheduler simply takes nothing new while what is held is at or
// over the new total. Logged once per call, so node.log records the
// change.
func (r *Runtime) SetCapacity(c meshapi.Capacity) {
	old := r.capacityTotal()
	r.mu.Lock()
	r.Node.CapacityTotal = c
	r.mu.Unlock()
	if r.Scheduler != nil {
		t := r.Scheduler.Total()
		t.CPUs, t.MemGB, t.Slots = c.CPUs, c.MemGB, c.Slots
		r.Scheduler.SetTotal(t)
	}
	r.logf("nodev1: capacity: cpus %g -> %g, mem_gb %g -> %g, slots %d -> %d", old.CPUs, c.CPUs, old.MemGB, c.MemGB, old.Slots, c.Slots)
}
