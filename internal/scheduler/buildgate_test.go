package scheduler

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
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
	// a TTL long past every clock jump below, so a lease never lapses on
	// the fake clock alone
	const ttl = time.Hour

	var builds []*Lease
	for i := 0; i < 4; i++ {
		l, err := s.TryTake(Ask{Owner: fmt.Sprintf("build-%d", i), Build: true, CPUs: 4, TTL: ttl})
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
	} else if !errors.Is(err, ErrNoRoom) || !strings.Contains(err.Error(), "behind gate validation gate") {
		// "gate" is the waiting Gate ask's own Owner (goal
		// a-waiting-gate-validation-goes-ahead-of-new-builds-on-the-node-9):
		// the refusal names which lease a refused build is behind, not
		// just that one waits.
		t.Fatalf("TryTake(build-4) = %v, want ErrNoRoom naming \"behind gate validation gate\"", err)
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

// logSpy collects Logf's calls, safe for a goroutine to write to while
// the test reads them.
type logSpy struct {
	mu   sync.Mutex
	logs []string
}

func (l *logSpy) Logf(format string, args ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.logs = append(l.logs, fmt.Sprintf(format, args...))
}

func (l *logSpy) contains(sub string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, line := range l.logs {
		if strings.Contains(line, sub) {
			return true
		}
	}
	return false
}

// A Build ask that itself ages past Scheduler.BuildAging while waiting
// in Take behind a gate validation's own wait is granted anyway, so a
// gate backlog that never clears cannot starve every build behind it
// forever (goal
// a-waiting-gate-validation-goes-ahead-of-new-builds-on-the-node-8). A
// second, newer Build ask waiting beside it that has not itself reached
// BuildAging stays refused.
func TestABuildAgedPastAGateBacklogIsAdmittedAnyway(t *testing.T) {
	s, c := newTest(Capacity{CPUs: 16})
	spy := &logSpy{}
	s.Logf = spy.Logf
	s.BuildAging = 20 * time.Minute

	// a TTL long past every clock jump below, so a lease never lapses on
	// the fake clock alone
	const ttl = time.Hour

	var builds []*Lease
	for i := 0; i < 4; i++ {
		l, err := s.TryTake(Ask{Owner: fmt.Sprintf("build-%d", i), Build: true, CPUs: 4, TTL: ttl})
		if err != nil {
			t.Fatalf("filling the general room: %v", err)
		}
		builds = append(builds, l)
	}

	gateCtx, gateCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer gateCancel()
	gateDone := make(chan *Lease, 1)
	gateErr := make(chan error, 1)
	go func() {
		l, err := s.Take(gateCtx, Ask{Owner: "gate", Gate: true, CPUs: 16, TTL: ttl})
		if err != nil {
			gateErr <- err
			return
		}
		gateDone <- l
	}()
	time.Sleep(50 * time.Millisecond) // let the gate's Take register as a waiter

	builds[0].Release()
	builds[1].Release()
	time.Sleep(50 * time.Millisecond) // 8 of 16 free: not enough for the gate's 16

	// a further Build ask, waiting in Take with BuildAging set
	build4Ctx, build4Cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer build4Cancel()
	build4Done := make(chan *Lease, 1)
	build4Err := make(chan error, 1)
	go func() {
		l, err := s.Take(build4Ctx, Ask{Owner: "build-4", Build: true, CPUs: 1, TTL: ttl})
		if err != nil {
			build4Err <- err
			return
		}
		build4Done <- l
	}()
	time.Sleep(50 * time.Millisecond) // let build-4 register as a waiter, since = now

	assertStillWaiting := func(label string, done chan *Lease, errc chan error) {
		select {
		case <-done:
			t.Fatalf("%s was granted while short of BuildAging behind the gate", label)
		case err := <-errc:
			t.Fatalf("%s's Take: %v", label, err)
		default:
		}
	}
	assertStillWaiting("build-4", build4Done, build4Err)

	// 10 of the 20 minutes pass: still short of BuildAging
	c.add(10 * time.Minute)
	s.SetTotal(s.Total()) // wake the waiters to look again
	time.Sleep(50 * time.Millisecond)
	assertStillWaiting("build-4", build4Done, build4Err)

	// a second, newer Build ask starts waiting now, 10 minutes behind build-4
	build5Ctx, build5Cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer build5Cancel()
	build5Done := make(chan *Lease, 1)
	build5Err := make(chan error, 1)
	go func() {
		l, err := s.Take(build5Ctx, Ask{Owner: "build-5", Build: true, CPUs: 1, TTL: ttl})
		if err != nil {
			build5Err <- err
			return
		}
		build5Done <- l
	}()
	time.Sleep(50 * time.Millisecond) // let build-5 register as a waiter, since = now

	// another 10 minutes pass: build-4 has now waited the full 20 minutes,
	// build-5 only 10 of them
	c.add(10 * time.Minute)
	s.SetTotal(s.Total())

	var build4 *Lease
	select {
	case build4 = <-build4Done:
	case err := <-build4Err:
		t.Fatalf("build-4's Take: %v", err)
	case <-time.After(2 * time.Second):
		t.Fatal("build-4 was not granted once it aged past BuildAging")
	}
	build4.Release()

	assertStillWaiting("build-5", build5Done, build5Err)

	if !spy.contains("build-4") || !spy.contains(s.BuildAging.String()) {
		t.Fatalf("Logf was not called naming build-4's aging (%s); got %+v", s.BuildAging, spy.logs)
	}

	// the gate still waits throughout: it never got its own 16 cpus
	select {
	case <-gateDone:
		t.Fatal("the gate was granted on only 8 of its 16 cpus")
	case err := <-gateErr:
		t.Fatalf("the gate's Take: %v", err)
	default:
	}
}
