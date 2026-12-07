package scheduler

import (
	"fmt"
	"time"
)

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
// A Build ask held back this way ages (item 4 of the same goal):
// Scheduler.BuildAging, when set, bounds how long any one owner's
// build may be refused "behind gate validation" before it is admitted
// anyway, however long the gate validation itself still waits, so a
// gate backlog that keeps growing can delay a build but never starve
// it outright. BuildAging zero (the default) is the item-3 behaviour
// unchanged: a Build ask waits behind the gate for as long as any Gate
// ask waits, however long that is.

// behindGateLocked is fitRestLocked's refusal for a Build ask while a
// Gate ask waits in Take for room; nil when ask may proceed, whether
// because nothing holds it back or because it has aged past
// Scheduler.BuildAging.
func (s *Scheduler) behindGateLocked(ask Ask) error {
	if !ask.Build || s.gateWaiting == 0 {
		return nil
	}
	err := fmt.Errorf("%w: behind gate validation (a gate validation waits for room)", ErrNoRoom)
	if s.BuildAging <= 0 {
		return err
	}
	now := s.now()
	since, waited := s.buildWaitSince[ask.Owner]
	if !waited {
		if s.buildWaitSince == nil {
			s.buildWaitSince = map[string]time.Time{}
		}
		s.buildWaitSince[ask.Owner] = now
		return err
	}
	if now.Sub(since) < s.BuildAging {
		return err
	}
	delete(s.buildWaitSince, ask.Owner)
	s.logf("scheduler: %s's build aged past %s behind a gate validation that still waits; admitted ahead of it", ask.Owner, s.BuildAging)
	return nil
}

// clearBuildAgingLocked drops every Build ask's aging clock: called
// once Scheduler.gateWaiting falls back to zero, since a later gate
// backlog's aging must start fresh rather than inherit a now-stale
// refusal time from one that already ended.
func (s *Scheduler) clearBuildAgingLocked() {
	s.buildWaitSince = nil
}
