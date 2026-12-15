package nodev1

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"projectmesh.io/mesh-cli/internal/meshapi"
)

// newFakeLease is a running lease record with its own fake cgroup
// directory (cgroup.freeze "0", memory.high memHigh when not "") under
// t.TempDir, for freeze.go's tests to freeze and thaw directly, with
// no real cgroup or pod behind it. The context freeze.go's
// endFrozenTooLong cancels is returned alongside it.
func newFakeLease(t *testing.T, kind string, started time.Time, memHigh string) (*running, context.Context) {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "cgroup.freeze"), []byte("0"), 0o644); err != nil {
		t.Fatal(err)
	}
	if memHigh != "" {
		if err := os.WriteFile(filepath.Join(dir, "memory.high"), []byte(memHigh), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithCancelCause(context.Background())
	l := &running{cancel: cancel, kind: kind, started: started, cgroupDir: dir}
	return l, ctx
}

func cgroupFile(t *testing.T, dir, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// Acceptance check 1: under sustained memory pressure (12% full
// avg10 for 35s, no Priority set so every non-validation kind ties
// for lowest and build and plan takes are both refused), among
// validate, build and librarian leases already running, only the
// librarian lease — the one v1.pressure.freezable names — is frozen
// (cgroup.freeze written 1); validate and build are left running.
func TestTickPressureFreezesOnlyTheFreezableLease(t *testing.T) {
	r := &Runtime{Pressure: &PressureGate{
		Settings:        PressureSettings{FreezableKinds: map[string]bool{"librarian": true}},
		ValidationKinds: []string{"validate", "evaluate"},
		Probe:           &fakePressureProbe{mem: PSIReading{FullAvg10: 12, Has: true}},
	}}
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	validateL, _ := newFakeLease(t, "validate", t0, "")
	buildL, _ := newFakeLease(t, "build", t0, "")
	librarianL, _ := newFakeLease(t, "librarian", t0, "")
	r.leases.Put("validate-1", validateL)
	r.leases.Put("build-1", buildL)
	r.leases.Put("librarian-1", librarianL)

	if got := r.Pressure.Refuse("build", t0); got != "" {
		t.Fatalf("Refuse(build, t0) = %q before the window, want open", got)
	}
	t1 := t0.Add(35 * time.Second)
	for _, kind := range []string{"build", "plan"} {
		if got := r.Pressure.Refuse(kind, t1); got == "" {
			t.Fatalf("Refuse(%q, t1) = open, want refused for sustained memory pressure", kind)
		}
	}

	r.tickPressure(t1)

	if got := cgroupFile(t, librarianL.cgroupDir, "cgroup.freeze"); got != "1" {
		t.Fatalf("librarian cgroup.freeze = %q, want frozen (1)", got)
	}
	if librarianL.frozen.IsZero() {
		t.Fatal("librarian lease not marked frozen")
	}
	if got := cgroupFile(t, validateL.cgroupDir, "cgroup.freeze"); got != "0" {
		t.Fatalf("validate cgroup.freeze = %q, want left running (0)", got)
	}
	if got := cgroupFile(t, buildL.cgroupDir, "cgroup.freeze"); got != "0" {
		t.Fatalf("build cgroup.freeze = %q, want left running (0)", got)
	}
	if !buildL.frozen.IsZero() || !validateL.frozen.IsZero() {
		t.Fatal("validate or build marked frozen, want only librarian")
	}
}

// Acceptance check 2 (admission half): once the reading has stayed
// calm — under half the default threshold — for twice the sustained
// window, a lease the watcher froze is thawed (cgroup.freeze written
// 0) and new admissions resume.
func TestTickPressureThawsOnceCalmAndAdmissionsResume(t *testing.T) {
	probe := &fakePressureProbe{mem: PSIReading{FullAvg10: 12, Has: true}}
	r := &Runtime{Pressure: &PressureGate{
		Settings:        PressureSettings{FreezableKinds: map[string]bool{"librarian": true}},
		ValidationKinds: []string{"validate", "evaluate"},
		Probe:           probe,
	}}
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	l, _ := newFakeLease(t, "librarian", t0, "")
	r.leases.Put("librarian-1", l)

	r.tickPressure(t0)
	t1 := t0.Add(35 * time.Second)
	r.tickPressure(t1)
	if got := cgroupFile(t, l.cgroupDir, "cgroup.freeze"); got != "1" {
		t.Fatalf("cgroup.freeze = %q after %s of pressure, want frozen (1)", got, t1.Sub(t0))
	}

	// the reading falls calm: under half the 5% default (2.5%)
	probe.mem = PSIReading{FullAvg10: 1, Has: true}
	t2 := t1.Add(time.Second) // seeds the calm window; not yet sustained
	r.tickPressure(t2)
	if got := cgroupFile(t, l.cgroupDir, "cgroup.freeze"); got != "1" {
		t.Fatalf("cgroup.freeze = %q right after calming, want still frozen (1): the calm window (double the 30s sustain, 60s) has not elapsed", got)
	}

	t3 := t2.Add(65 * time.Second) // past the doubled 60s thaw window
	r.tickPressure(t3)

	if got := cgroupFile(t, l.cgroupDir, "cgroup.freeze"); got != "0" {
		t.Fatalf("cgroup.freeze = %q once calm for the thaw window, want thawed (0)", got)
	}
	if !l.frozen.IsZero() {
		t.Fatal("lease still marked frozen after thaw")
	}
	if got := r.Pressure.Refuse("librarian", t3); got != "" {
		t.Fatalf("Refuse(librarian, t3) = %q once calm, want admissions resumed", got)
	}
}

// Acceptance check 2 (time-budget half): the lease's own time budget
// is paused across the freeze and resumed on thaw, so the time it
// spent frozen counts against none of its wall-clock allowance —
// confirmed here against real time, since timebudget.go's Pause and
// Resume read the wall clock, not freeze.go's own synthetic now.
func TestFreezeThawPausesTheTimeBudget(t *testing.T) {
	r := &Runtime{}
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	l, _ := newFakeLease(t, "librarian", t0, "")
	const id = "librarian-1"
	r.leases.Put(id, l)

	const d = 150 * time.Millisecond
	tb := newTimeBudget(context.Background(), d, nil)
	defer tb.Stop()
	r.setBudget(id, tb)

	r.freeze(id, t0)
	if got := cgroupFile(t, l.cgroupDir, "cgroup.freeze"); got != "1" {
		t.Fatalf("cgroup.freeze = %q after freeze, want 1", got)
	}

	// longer than d: if the budget were not paused, it would have
	// fired well before this sleep ends.
	const pause = 300 * time.Millisecond
	time.Sleep(pause)

	if err := tb.Err(); err != nil {
		t.Fatalf("budget Err() = %v while frozen past its own %s duration, want nil: a frozen lease's budget must not run out", err, d)
	}

	t1 := t0.Add(5 * time.Second) // freeze.go's own synthetic clock, unrelated to the real pause above
	r.thaw(id, t1)
	if got := cgroupFile(t, l.cgroupDir, "cgroup.freeze"); got != "0" {
		t.Fatalf("cgroup.freeze = %q after thaw, want 0", got)
	}

	deadline, ok := tb.Deadline()
	if !ok {
		t.Fatal("Deadline() answered none after thaw")
	}
	if wantNotBefore := time.Now().Add(d - tolerance); deadline.Before(wantNotBefore) {
		t.Fatalf("deadline = %v, too soon: want pushed out by about the %s spent frozen, none of it spent against the %s budget", deadline, pause, d)
	}
}

// Acceptance check 3 (max_frozen half): a build lease — marked
// freezable for this test — frozen past max_frozen is cancelled with
// a frozenTooLongError, whose cause (causes.go's infrastructureCause)
// is infrastructure: a hand-back, spending none of the job's
// retries, not a failure.
func TestEndFrozenTooLongCancelsWithInfrastructureCause(t *testing.T) {
	r := &Runtime{Pressure: &PressureGate{Settings: PressureSettings{
		FreezableKinds: map[string]bool{"build": true},
		MaxFrozen:      2 * time.Minute,
	}}}
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	l, ctx := newFakeLease(t, "build", t0, "")
	const id = "build-1"
	r.leases.Put(id, l)

	r.freeze(id, t0)
	if got := cgroupFile(t, l.cgroupDir, "cgroup.freeze"); got != "1" {
		t.Fatalf("cgroup.freeze = %q after freeze, want 1", got)
	}

	now := t0.Add(3 * time.Minute) // past the 2-minute max_frozen
	ids := r.frozenTooLong(now)
	if len(ids) != 1 || ids[0] != id {
		t.Fatalf("frozenTooLong(now) = %v, want [%s]", ids, id)
	}
	r.endFrozenTooLong(id, now)

	if got := cgroupFile(t, l.cgroupDir, "cgroup.freeze"); got != "0" {
		t.Fatalf("cgroup.freeze = %q after endFrozenTooLong, want thawed (0) first: a frozen cgroup's tasks do not see even SIGKILL until thawed", got)
	}
	if ctx.Err() == nil {
		t.Fatal("lease's context not cancelled after endFrozenTooLong")
	}
	var fe *frozenTooLongError
	if !errors.As(context.Cause(ctx), &fe) {
		t.Fatalf("context.Cause(ctx) = %v, want a *frozenTooLongError", context.Cause(ctx))
	}
	if got := infrastructureCause(context.Cause(ctx)); got != meshapi.CauseInfrastructure {
		t.Fatalf("infrastructureCause(...) = %q, want %q: a hand-back, spending none of the job's retries", got, meshapi.CauseInfrastructure)
	}
	if l.cancelled == "" {
		t.Fatal("lease.cancelled left empty after endFrozenTooLong")
	}
}

// Acceptance check 3 (never-freeze half): a lease of a kind
// v1.pressure.freezable does not name — even one sustained pressure
// would otherwise refuse as the lowest-ranked — is never frozen.
func TestFreezeCandidateSkipsANonFreezableKind(t *testing.T) {
	r := &Runtime{Pressure: &PressureGate{
		Settings: PressureSettings{Priority: []string{"librarian", "build"}},
		Probe:    &fakePressureProbe{mem: PSIReading{FullAvg10: 12, Has: true}},
	}}
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	l, _ := newFakeLease(t, "librarian", t0, "")
	r.leases.Put("librarian-1", l)

	if got := r.Pressure.Refuse("librarian", t0); got != "" {
		t.Fatalf("Refuse(librarian, t0) = %q before the window, want open", got)
	}
	r.tickPressure(t0)
	t1 := t0.Add(35 * time.Second)
	if got := r.Pressure.Refuse("librarian", t1); got == "" {
		t.Fatal("Refuse(librarian, t1) = open, want refused: it is the ranking's lowest priority kind under sustained memory pressure")
	}

	r.tickPressure(t1)

	if got := cgroupFile(t, l.cgroupDir, "cgroup.freeze"); got != "0" {
		t.Fatalf("cgroup.freeze = %q, want left running (0): librarian names no v1.pressure.freezable entry in this test's settings", got)
	}
	if !l.frozen.IsZero() {
		t.Fatal("lease marked frozen despite its kind not being freezable")
	}
}

// Acceptance check 2 (candidate-selection half): a lease whose cgroup
// directory has already gone (removed between an earlier scan and
// this tick, e.g. the lease ending on its own) is skipped by
// freezeCandidate rather than frozen into a directory nothing will
// ever thaw; the next-oldest freezable lease with a live cgroup is
// frozen instead.
func TestFreezeCandidateSkipsALeaseWhoseCgroupIsGone(t *testing.T) {
	r := &Runtime{Pressure: &PressureGate{
		Settings:        PressureSettings{FreezableKinds: map[string]bool{"librarian": true}},
		ValidationKinds: []string{"validate", "evaluate"},
		Probe:           &fakePressureProbe{mem: PSIReading{FullAvg10: 12, Has: true}},
	}}
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	older, _ := newFakeLease(t, "librarian", t0, "")
	younger, _ := newFakeLease(t, "librarian", t0.Add(time.Second), "")
	r.leases.Put("librarian-older", older)
	r.leases.Put("librarian-younger", younger)

	if err := os.RemoveAll(older.cgroupDir); err != nil {
		t.Fatal(err)
	}

	if got := r.Pressure.Refuse("librarian", t0); got != "" {
		t.Fatalf("Refuse(librarian, t0) = %q before the window, want open", got)
	}
	t1 := t0.Add(35 * time.Second)
	if got := r.Pressure.Refuse("librarian", t1); got == "" {
		t.Fatal("Refuse(librarian, t1) = open, want refused under sustained memory pressure")
	}

	r.tickPressure(t1)

	if !older.frozen.IsZero() {
		t.Fatal("older lease marked frozen despite its cgroup directory being gone")
	}
	if got := cgroupFile(t, younger.cgroupDir, "cgroup.freeze"); got != "1" {
		t.Fatalf("younger cgroup.freeze = %q, want frozen (1): it is the oldest freezable lease with a live cgroup", got)
	}
	if younger.frozen.IsZero() {
		t.Fatal("younger lease not marked frozen")
	}
}

// Acceptance check 4: freeze reads memory.high before dropping it — a
// reclaim step, forcing the kernel to reclaim the frozen cgroup's idle
// pages — and thaw restores it to the lease's own originally-requested
// value, verbatim.
func TestFreezeDropsMemoryHighThawRestoresIt(t *testing.T) {
	r := &Runtime{}
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	const originalHigh = "536870912" // 512 MiB
	l, _ := newFakeLease(t, "librarian", t0, originalHigh)
	const id = "librarian-1"
	r.leases.Put(id, l)

	r.freeze(id, t0)

	gotHigh := cgroupFile(t, l.cgroupDir, "memory.high")
	if gotHigh == originalHigh {
		t.Fatalf("memory.high = %q after freeze, want dropped from the original %q", gotHigh, originalHigh)
	}
	if gotHigh == "" {
		t.Fatal("memory.high empty after freeze, want a reclaim value written")
	}

	t1 := t0.Add(time.Minute)
	r.thaw(id, t1)

	if got := cgroupFile(t, l.cgroupDir, "memory.high"); got != originalHigh {
		t.Fatalf("memory.high = %q after thaw, want restored to the original %q", got, originalHigh)
	}
}
