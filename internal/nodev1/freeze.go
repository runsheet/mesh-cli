package nodev1

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"projectmesh.io/mesh-cli/internal/crash"
)

// freeze.go: the watcher that pauses and resumes a running lease under
// sustained host pressure (goal
// memory-pressure-freezes-the-lowest-priority-job), pressure.go's
// admission gate's own companion. Where Refuse (lease.go's runLease,
// actorlease.go's runActor) keeps a new lease of the lowest-priority
// kind from ever starting, watchPressure instead reaches into a lease
// already running: once Refuse would refuse that kind and
// PressureSettings.Freezable allows it, it freezes the oldest such
// lease's cgroup — cgroup.freeze written 1, the documented way to
// pause every task in it — rather than wait for the lease to finish on
// its own; once Calm says the reading has stayed well under the
// threshold for twice as long as it took to trip it, every lease the
// watcher froze is thawed (cgroup.freeze written 0) and the kind
// resumes taking new leases on the next Refuse. Freezing also drops
// the cgroup's memory.high for a cheap kernel reclaim of its idle
// pages while it is paused, restored to the lease's own value on thaw;
// its time budget is paused for exactly as long (timebudget.go's
// Pause/Resume), so the frozen span costs the session none of its own
// wall-clock allowance; and the supervisor's own stall watch is told
// the lease is not Running while frozen (supervise.go's fleet.Live),
// so a deliberate freeze is never read as a session that stalled on
// its own. A lease frozen past PressureSettings.MaxFrozen is thawed —
// a frozen cgroup's tasks do not see even SIGKILL until thawed — and
// then handed back cause infrastructure instead (endFrozenTooLong,
// causes.go's frozenTooLongError): the host never calmed enough to
// let it run, so the job keeps its place and none of its own retries,
// and is offered again, perhaps to a node under less pressure.
//
// A kind Settings.Freezable does not name true for (every kind an
// operator has not listed under v1.pressure.freezable, the default)
// is never frozen, whatever its priority: a kind that cannot survive
// a pause of its own process — most of them — must say so by staying
// off the list.

// DefaultPressurePoll is how often watchPressure reads Pressure to
// decide whether to freeze or thaw a lease, when Runtime.PressurePoll
// names none of its own.
const DefaultPressurePoll = 5 * time.Second

// minMemoryHigh is the lowest freeze ever drops a cgroup's memory.high
// to: low enough that the kernel actually reclaims a frozen (idle)
// cgroup's resident pages, never so low that thaw's first moment OOMs
// it before memory.high is restored.
const minMemoryHigh = 64 << 20 // 64 MiB

// watchPressure freezes and thaws the node's running leases under
// Pressure's reading until ctx ends.
func (r *Runtime) watchPressure(ctx context.Context) {
	defer crash.Guard()
	poll := r.PressurePoll
	if poll <= 0 {
		poll = DefaultPressurePoll
	}
	t := time.NewTicker(poll)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		r.tickPressure(time.Now())
	}
}

// tickPressure is one pass of the watcher: a lease frozen past
// Settings.maxFrozen is handed back first, whatever the reading now
// says; then, a calm reading thaws every lease the watcher froze, or
// else one more freezable candidate is frozen — never more than one a
// tick, so a pressure spell one freeze does not relieve gets the
// chance to show on the very next tick rather than freezing several
// leases on a single reading.
func (r *Runtime) tickPressure(now time.Time) {
	for _, id := range r.frozenTooLong(now) {
		r.endFrozenTooLong(id, now)
	}
	if r.Pressure.Calm(now) {
		for _, id := range r.frozenLeases() {
			r.thaw(id, now)
		}
		return
	}
	if id, kind := r.freezeCandidate(now); id != "" {
		r.freeze(id, now)
		r.logf("nodev1: lease %s (%s) frozen to relieve host pressure", id, kind)
	}
}

// freezeCandidate is the oldest running, unfrozen, not already ending
// lease of a kind Pressure currently refuses a new take of and
// Settings.Freezable allows pausing, with a cgroup to pause — "" when
// there is none. A lease whose cgroup directory has already gone (it
// ended, or its pod was torn down, between an earlier scan and this
// one) is skipped the same as one with no cgroup at all, rather than
// frozen into a directory nothing will ever thaw.
func (r *Runtime) freezeCandidate(now time.Time) (id, kind string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var bestID, bestKind string
	var bestStarted time.Time
	for _, e := range r.leases.All() {
		l := e.Value
		if !l.frozen.IsZero() || l.cancelled != "" || l.cgroupDir == "" {
			continue
		}
		if _, err := os.Stat(l.cgroupDir); err != nil {
			continue
		}
		if !r.Pressure.Settings.Freezable(l.kind) {
			continue
		}
		if r.Pressure.Refuse(l.kind, now) == "" {
			continue
		}
		if bestID == "" || l.started.Before(bestStarted) {
			bestID, bestKind, bestStarted = e.ID, l.kind, l.started
		}
	}
	return bestID, bestKind
}

// frozenLeases is every lease the watcher currently has frozen.
func (r *Runtime) frozenLeases() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []string
	for _, e := range r.leases.All() {
		if !e.Value.frozen.IsZero() {
			out = append(out, e.ID)
		}
	}
	return out
}

// frozenTooLong is every currently-frozen lease that has stayed frozen
// at least Settings.maxFrozen.
func (r *Runtime) frozenTooLong(now time.Time) []string {
	max := r.Pressure.Settings.maxFrozen()
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []string
	for _, e := range r.leases.All() {
		if f := e.Value.frozen; !f.IsZero() && now.Sub(f) >= max {
			out = append(out, e.ID)
		}
	}
	return out
}

// setBudget records the lease's own time budget, for the watcher to
// pause and resume across a freeze.
func (r *Runtime) setBudget(id string, tb *timeBudget) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if l := r.lease(id); l != nil {
		l.budget = tb
	}
}

// freeze pauses id's cgroup (cgroup.freeze, 1), pauses its time
// budget, and drops its memory.high to reclaim its idle pages while
// it is paused, remembering the value read just before so thaw can
// put it back verbatim. Logged, not failed, on an error writing
// either file: a lease whose cgroup has already gone (it ended
// between freezeCandidate's read and this call) is simply not frozen.
func (r *Runtime) freeze(id string, now time.Time) {
	r.mu.Lock()
	l := r.lease(id)
	if l == nil || !l.frozen.IsZero() {
		r.mu.Unlock()
		return
	}
	dir, budget := l.cgroupDir, l.budget
	r.mu.Unlock()

	high, _ := readCgroupFile(dir, "memory.high")
	if err := writeCgroupFile(dir, "cgroup.freeze", "1"); err != nil {
		r.logf("nodev1: lease %s: freezing its cgroup: %v", id, err)
		return
	}
	if reclaim := reclaimMemoryHigh(high); reclaim != "" {
		if err := writeCgroupFile(dir, "memory.high", reclaim); err != nil {
			r.logf("nodev1: lease %s: dropping memory.high to reclaim: %v", id, err)
		}
	}
	if budget != nil {
		budget.Pause()
	}
	r.mu.Lock()
	if l := r.lease(id); l != nil {
		l.frozen, l.frozenMemHigh = now, high
	}
	r.mu.Unlock()
}

// thaw resumes id's cgroup (cgroup.freeze, 0), restores its
// memory.high to what freeze read just before freezing, and resumes
// its time budget, pushing its deadline out by exactly how long it
// was frozen. A lease not currently frozen is unchanged.
func (r *Runtime) thaw(id string, now time.Time) {
	r.mu.Lock()
	l := r.lease(id)
	if l == nil || l.frozen.IsZero() {
		r.mu.Unlock()
		return
	}
	dir, high, budget, frozenFor := l.cgroupDir, l.frozenMemHigh, l.budget, now.Sub(l.frozen)
	r.mu.Unlock()

	if err := writeCgroupFile(dir, "cgroup.freeze", "0"); err != nil {
		r.logf("nodev1: lease %s: thawing its cgroup: %v", id, err)
	}
	if high != "" {
		if err := writeCgroupFile(dir, "memory.high", high); err != nil {
			r.logf("nodev1: lease %s: restoring memory.high: %v", id, err)
		}
	}
	if budget != nil {
		budget.Resume()
	}
	r.mu.Lock()
	if l := r.lease(id); l != nil {
		l.frozen, l.frozenMemHigh = time.Time{}, ""
	}
	r.mu.Unlock()
	r.logf("nodev1: lease %s thawed after %s frozen", id, frozenFor.Round(time.Second))
}

// endFrozenTooLong is a frozen lease kept past Settings.maxFrozen: it
// is thawed first — a frozen cgroup's tasks do not see even SIGKILL
// until thawed — then cancelled with a frozenTooLongError, the same
// l.cancel(sentinel) pattern fleet.Stall's errStalled and handoff.go's
// errNodeUpdate use (supervise.go, handoff.go), so report (lease.go)
// reads the cancelled context's cause through its own existing
// infrastructureCause branch (causes.go) and hands the lease back
// cause infrastructure, spending none of the job's own retries.
func (r *Runtime) endFrozenTooLong(id string, now time.Time) {
	r.mu.Lock()
	l := r.lease(id)
	if l == nil {
		r.mu.Unlock()
		return
	}
	kind, frozenFor := l.kind, now.Sub(l.frozen)
	r.mu.Unlock()

	r.thaw(id, now)
	why := fmt.Sprintf("the lease was frozen %s past max_frozen", frozenFor.Round(time.Second))
	r.logf("nodev1: lease %s: %s; handing it back", id, why)

	r.mu.Lock()
	defer r.mu.Unlock()
	l = r.lease(id)
	if l == nil {
		return
	}
	if l.cancelled == "" {
		l.cancelled = why
	}
	if l.actor != nil {
		l.actor.Cancel(why)
	}
	l.cancel(&frozenTooLongError{kind: kind, frozenFor: frozenFor})
}

// reclaimMemoryHigh is the memory.high freeze writes while a lease is
// frozen: half its own current value, forcing the kernel to reclaim
// the frozen cgroup's resident pages, floored at minMemoryHigh so
// thaw's first moment is never OOM-killed before the original is
// restored. "" (write nothing) when high is empty (nothing read to
// reclaim against) or already at or under the floor.
func reclaimMemoryHigh(high string) string {
	high = strings.TrimSpace(high)
	if high == "" {
		return ""
	}
	n, err := strconv.ParseUint(high, 10, 64)
	if err != nil {
		// "max", or any other value a kernel's memory.high can hold that
		// is not a byte count: reclaim to the floor alone.
		return strconv.FormatUint(minMemoryHigh, 10)
	}
	half := n / 2
	if half < minMemoryHigh {
		half = minMemoryHigh
	}
	if half >= n {
		return ""
	}
	return strconv.FormatUint(half, 10)
}

// readCgroupFile reads one of dir's cgroup v2 files, trimmed.
func readCgroupFile(dir, name string) (string, error) {
	b, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(b)), nil
}

// writeCgroupFile writes value to one of dir's cgroup v2 files, the
// same way `echo value > file` — the kernel's own documented way to
// drive cgroup.freeze, memory.high and the rest — does.
func writeCgroupFile(dir, name, value string) error {
	return os.WriteFile(filepath.Join(dir, name), []byte(value), 0o644)
}
