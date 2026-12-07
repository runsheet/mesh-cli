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
// A build held back this way ages (goal
// a-waiting-gate-validation-goes-ahead-of-new-builds-on-the-node-6,
// docs/adr/adr-044-a-v1-node-runs-each-lease-as-a-job-actor.md's
// amendment): once a Build ask's owner has been refused behind the
// gate for Scheduler.BuildAging, it is admitted anyway — even though
// the gate ask still waits — so a gate validation that itself never
// gets enough room can never starve every build forever.
// Scheduler.BuildAging of 0 disables aging: the ask waits behind the
// gate for as long as the gate waits, as before. No job kind sets
// BuildAging yet.

// behindGateLocked is fitRestLocked's refusal for a Build ask while a
// Gate ask waits in Take for room; nil when ask may proceed.
func (s *Scheduler) behindGateLocked(ask Ask) error {
	if !ask.Build {
		return nil
	}
	if s.gateWaiting == 0 {
		delete(s.buildBlockedSince, ask.Owner)
		return nil
	}
	if s.BuildAging > 0 {
		now := s.now()
		since, blocked := s.buildBlockedSince[ask.Owner]
		if !blocked {
			if s.buildBlockedSince == nil {
				s.buildBlockedSince = map[string]time.Time{}
			}
			s.buildBlockedSince[ask.Owner] = now
		} else if age := now.Sub(since); age >= s.BuildAging {
			delete(s.buildBlockedSince, ask.Owner)
			s.logf("scheduler: %s's build (%s) aged past BuildAging (%s, refused for %s): admitted ahead of a waiting gate validation", ask.Owner, describe(ask), s.BuildAging, age)
			return nil
		}
	}
	return fmt.Errorf("%w: behind gate validation (a gate validation waits for room)", ErrNoRoom)
}
