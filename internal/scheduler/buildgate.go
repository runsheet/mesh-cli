package scheduler

import "fmt"

// A build goes behind a waiting gate validation (goal
// a-waiting-gate-validation-goes-ahead-of-new-builds-on-the-node-3): a
// gate validation (Ask.Gate) is a check that must run before any
// further build (Ask.Build) changes the subject it gates again. While
// one of its asks waits in Take for room — the node is full, and what
// has freed so far is not yet enough for it — no new Build ask is
// granted, however little room it asks for: TryTake refuses it, naming
// "behind gate validation", rather than hand a build the room a gate
// validation that only needs its own room to free once is already
// waiting on. A build already held when the gate starts waiting is not
// touched; only a new Build ask is held back, and only until the gate
// ask is granted (or gives up waiting) and Scheduler.gateWaiting falls
// back to zero.
//
// A Build ask does not wait behind a gate backlog forever (goal
// a-waiting-gate-validation-goes-ahead-of-new-builds-on-the-node-8):
// once it has itself waited in Take for Scheduler.BuildAging, it is
// granted even though a Gate ask still waits, so a gate backlog that
// never clears cannot starve every build behind it. Only the aged ask
// is let through; a newer Build ask waiting beside it that has not
// itself reached BuildAging is still refused.

// behindGateLocked is fitRestLocked's refusal for a Build ask while a
// Gate ask waits in Take for room; nil when ask may proceed. agedBuild
// is whether this particular Build ask has itself waited in Take past
// Scheduler.BuildAging, which lets it through regardless.
func (s *Scheduler) behindGateLocked(ask Ask, agedBuild bool) error {
	if ask.Build && s.gateWaiting > 0 && !agedBuild {
		return fmt.Errorf("%w: behind gate validation (a gate validation waits for room)", ErrNoRoom)
	}
	return nil
}
