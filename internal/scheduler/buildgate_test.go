package scheduler

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

// A new build is refused behind a gate validation already waiting for
// room: however little room it asks for, no Build ask is granted until
// the waiting Gate ask fits, so a stream of small builds can never
// starve a gate validation that only needs its room to free once (goal
// a-waiting-gate-validation-goes-ahead-of-new-builds-on-the-node-3).
func TestANewBuildIsRefusedBehindAWaitingGateValidation(t *testing.T) {
	s := New(Capacity{CPUs: 16})
	var builds []*Lease
	for i := 0; i < 4; i++ {
		l, err := s.TryTake(Ask{Owner: fmt.Sprintf("build-%d", i), Build: true, CPUs: 4})
		if err != nil {
			t.Fatalf("filling the general room: %v", err)
		}
		builds = append(builds, l)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	done := make(chan *Lease, 1)
	gateErr := make(chan error, 1)
	go func() {
		l, err := s.Take(ctx, Ask{Owner: "gate", Gate: true, CPUs: 16})
		if err != nil {
			gateErr <- err
			return
		}
		done <- l
	}()

	// let the gate's Take register as a waiter before freeing anything
	time.Sleep(50 * time.Millisecond)

	builds[0].Release()
	builds[1].Release()

	// 8 of 16 cpus are free now: not enough for the gate's own 16, so it
	// keeps waiting; let it notice before trying a build
	time.Sleep(50 * time.Millisecond)
	select {
	case <-done:
		t.Fatal("the gate was granted on only 8 of its 16 cpus")
	case err := <-gateErr:
		t.Fatalf("the gate's Take: %v", err)
	default:
	}

	if _, err := s.TryTake(Ask{Owner: "build-4", Build: true, CPUs: 1}); err == nil {
		t.Fatal("a new build was granted while a gate validation waits for room")
	} else if !errors.Is(err, ErrNoRoom) || !strings.Contains(err.Error(), "behind gate validation") {
		t.Fatalf("TryTake(build-4) = %v, want ErrNoRoom naming \"behind gate validation\"", err)
	}

	builds[2].Release()
	builds[3].Release()

	var gate *Lease
	select {
	case gate = <-done:
	case err := <-gateErr:
		t.Fatalf("the gate's Take: %v", err)
	case <-time.After(2 * time.Second):
		t.Fatal("the gate's Take did not get its room once the node freed it")
	}
	gate.Release()

	if _, err := s.TryTake(Ask{Owner: "build-5", Build: true, CPUs: 1}); err != nil {
		t.Fatalf("a build once the gate validation is no longer waiting: %v", err)
	}
}

// A build held behind a waiting gate validation is not held forever: once
// Scheduler.BuildAging has passed since it was first refused, it is
// admitted ahead of the gate anyway, however long the gate's own ask
// still waits (goal
// a-waiting-gate-validation-goes-ahead-of-new-builds-on-the-node-4).
func TestABuildPastItsAgingIsAdmittedAheadOfAWaitingGateValidation(t *testing.T) {
	now := time.Date(2026, 12, 7, 0, 0, 0, 0, time.UTC)
	var logged []string
	s := New(Capacity{CPUs: 17})
	s.BuildAging = 20 * time.Minute
	s.Now = func() time.Time { return now }
	s.Logf = func(format string, args ...any) { logged = append(logged, fmt.Sprintf(format, args...)) }

	build, err := s.TryTake(Ask{Owner: "build-0", Build: true, CPUs: 16})
	if err != nil {
		t.Fatalf("filling the node: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	done := make(chan *Lease, 1)
	gateErr := make(chan error, 1)
	go func() {
		l, err := s.Take(ctx, Ask{Owner: "gate", Gate: true, CPUs: 16})
		if err != nil {
			gateErr <- err
			return
		}
		done <- l
	}()

	// let the gate's Take register as a waiter before the build is tried
	deadline := time.Now().Add(2 * time.Second)
	for {
		s.mu.Lock()
		waiting := s.gateWaiting > 0
		s.mu.Unlock()
		if waiting {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the gate's Take never registered as waiting")
		}
		time.Sleep(time.Millisecond)
	}

	if _, err := s.TryTake(Ask{Owner: "build-1", Build: true, CPUs: 1}); err == nil {
		t.Fatal("a new build was granted while a gate validation waits for room")
	} else if !errors.Is(err, ErrNoRoom) || !strings.Contains(err.Error(), "behind gate validation") {
		t.Fatalf("TryTake(build-1) first try = %v, want ErrNoRoom naming \"behind gate validation\"", err)
	}

	// still short of BuildAging: refused the same way, naming nothing yet
	now = now.Add(19 * time.Minute)
	if _, err := s.TryTake(Ask{Owner: "build-1", Build: true, CPUs: 1}); err == nil {
		t.Fatal("a build was admitted before it aged past BuildAging")
	} else if !errors.Is(err, ErrNoRoom) || !strings.Contains(err.Error(), "behind gate validation") {
		t.Fatalf("TryTake(build-1) before aging = %v, want ErrNoRoom naming \"behind gate validation\"", err)
	}

	// past BuildAging now: admitted even though the gate still waits
	now = now.Add(2 * time.Minute)
	build1, err := s.TryTake(Ask{Owner: "build-1", Build: true, CPUs: 1})
	if err != nil {
		t.Fatalf("a build past its aging was still refused: %v", err)
	}
	build1.Release()

	found := false
	for _, line := range logged {
		if strings.Contains(line, "build-1") && strings.Contains(line, "20m0s") {
			found = true
		}
	}
	if !found {
		t.Fatalf("Logf never named build-1's aging past 20m0s; logged: %v", logged)
	}

	select {
	case <-done:
		t.Fatal("the gate was granted on only 16 of its 16 cpus while build-0 still holds them")
	case err := <-gateErr:
		t.Fatalf("the gate's Take: %v", err)
	default:
	}

	build.Release()
	gate := <-done
	gate.Release()
}
