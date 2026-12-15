package nodev1

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime/debug"
	"strings"
	"time"

	"projectmesh.io/mesh-cli/internal/actor"
	"projectmesh.io/mesh-cli/internal/meshapi"
	"projectmesh.io/mesh-cli/internal/nodetools"
	"projectmesh.io/mesh-cli/internal/sandbox"
	"projectmesh.io/mesh-cli/internal/scheduler"
	"projectmesh.io/mesh-cli/internal/secreport"
)

// The job actor (ADR-044, Mesh v1 PR 3.2; `mesh node run --actors`):
// each lease runs as an internal/actor.Actor that owns its job
// directory, its room in the scheduler, its pod, its relay grant and
// sessionproxy and its renewal, and writes actor.json before each state
// change. Whatever ends the lease — finish, failure, cancel, timeout or
// panic — the actor reports it and then releases everything it holds;
// a panic is recovered into that release. A session or pod ended by
// SIGTERM or SIGKILL (exit 143 or 137) that the actor did not cause is
// handed back pod_killed, never failed. A node that stops without
// releasing leaves actor.json behind, and the next start hands those
// leases back node_restart and releases what they held
// (releaseLeftovers).

// PodLeaseLabel labels a lease's pod with its lease, so the node can
// tell its own pods (and their actors) from any other.
const PodLeaseLabel = "mesh.v1.lease"

// errPodKilled is the lease's pod ending under the actor: its agent
// exited 137 or 143 and the actor had not stopped it.
var errPodKilled = errors.New("the lease's pod was killed")

// podWatchEvery is how often an actor reads its pod's agent; 5 s when
// Runtime.PodWatchEvery is zero.
func (r *Runtime) podWatchEvery() time.Duration {
	if r.PodWatchEvery > 0 {
		return r.PodWatchEvery
	}
	return 5 * time.Second
}

// leaseDir is a lease's job directory, keyed by the lease.
func (r *Runtime) leaseDir(id string) string { return filepath.Join(r.WorkRoot, "leases", id) }

// runActor runs one lease as a job actor: taken, preparing (its room,
// its pod, then work's session tokens, grant, checkout and proxy),
// running (the session), reporting, releasing, done.
func (r *Runtime) runActor(ctx context.Context, tk *meshapi.Take, room *scheduler.Lease, roomErr error) {
	b, lease := tk.Brief, tk.Lease
	id := lease.LeaseID
	r.logf("nodev1: took lease %s of job %s (%s, %s/%s) as a job actor", id, b.JobID, b.Kind, b.Subject.Type, b.Subject.ID)
	// the macOS native lane admits only its trusted kinds: a lease of any
	// other kind is refused before its lease directory or pod is made
	// (maclane.go)
	if err := r.macLaneRefusal(b); err != nil {
		room.Release()
		r.handBack(id, meshapi.CauseCannotRun, err.Error(), "")
		return
	}
	a, err := actor.Start(r.leaseDir(id), actor.Record{LeaseID: id, JobID: b.JobID, Kind: b.Kind})
	if err != nil {
		room.Release()
		r.handBack(id, meshapi.CauseCannotRun, err.Error(), "")
		return
	}
	a.Logf = r.Logf
	// what the lease's relay sees is flushed to Mesh after the release,
	// once the relay has closed (security.go)
	var sec *secreport.Reporter
	defer func() { r.closeSecurity(sec) }()
	// releasing is the only exit: it runs last, whatever came before
	defer a.Release()
	if room != nil {
		a.Hold("room", func() error { room.Release(); return nil })
	}
	leaseCtx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	mb := NewMailbox()
	mb.turns = newTurnLedger(b)
	asks := r.newLeaseAsks(b)
	if asks != nil {
		// a dispatcher's asks are its ledger (dispatcher.go)
		mb.turns = nil
	}
	if !r.admitLease(id, &running{cancel: cancel, progressAt: time.Now(), mailbox: mb, turnTool: turnToolFor(b), jobID: b.JobID, kind: b.Kind, started: time.Now(), actor: a, brief: b, asks: asks}) {
		// an upgrade already in flight took its hand-off snapshot
		// before this lease could join it: refused outright, clean,
		// rather than left running with no hand-off for the next
		// process to ever pick up (handoff.go's admitLease).
		end := actor.End{Report: actor.ReportHandBack, Cause: meshapi.CauseNodeUpdate, Reason: "the node is restarting for an upgrade; a later node takes this lease"}
		r.endActor(a, id, end, func() { r.handBack(id, end.Cause, end.Reason, "") })
		return
	}
	r.usageBegan(b.Kind)
	r.publishStatus()
	sec = r.openSecurity(id)
	// the values the relay injects stay redacted until the lease is
	// reported and released (canary.go)
	defer r.closeInjected(r.openInjected(id))
	defer func() {
		r.usageEnded(id)
		r.mu.Lock()
		r.leases.Delete(id)
		r.mu.Unlock()
		r.publishStatus()
	}()
	// a panic anywhere in the lease is recovered into its report and
	// then its release
	defer func() {
		if p := recover(); p != nil {
			r.logf("nodev1: lease %s panicked: %v\n%s", id, p, debug.Stack())
			end := actor.End{Report: actor.ReportHandBack, Cause: meshapi.CausePanic, Reason: fmt.Sprintf("the node panicked: %v", p)}
			r.endActor(a, id, end, func() { r.handBack(id, end.Cause, end.Reason, "") })
		}
	}()
	if roomErr != nil {
		end := actor.End{Report: actor.ReportHandBack, Cause: meshapi.CauseCannotRun, Reason: "the node had no room for the lease: " + roomErr.Error()}
		r.endActor(a, id, end, func() { r.handBack(id, end.Cause, end.Reason, "") })
		return
	}
	if r.Pressure != nil {
		if reason := r.Pressure.Refuse(b.Kind, time.Now()); reason != "" {
			end := actor.End{Report: actor.ReportHandBack, Cause: meshapi.CauseCannotRun, Reason: "the node took no new lease of this kind: " + reason}
			r.endActor(a, id, end, func() { r.handBack(id, end.Cause, end.Reason, "") })
			return
		}
	}
	if reason := r.finishGateReason(b.Kind); reason != "" {
		end := actor.End{Report: actor.ReportHandBack, Cause: meshapi.CauseCannotRun, Reason: "the node took no new lease of this kind: " + reason}
		r.endActor(a, id, end, func() { r.handBack(id, end.Cause, end.Reason, "") })
		return
	}

	renewDone := make(chan struct{})
	go func() {
		defer close(renewDone)
		r.renew(leaseCtx, lease, cancel, room)
	}()
	var out outcome
	if err := a.Enter(actor.Preparing); err != nil {
		out = outcome{err: err, cause: context.Cause(leaseCtx)}
	} else {
		pod, err := r.openPod(leaseCtx, b, a)
		if err != nil {
			out = outcome{err: fmt.Errorf("the lease's pod: %w", err), cause: context.Cause(leaseCtx)}
		} else {
			if pod != "" {
				r.setPod(id, pod)
				go r.watchPod(leaseCtx, pod, cancel)
			}
			out = r.work(leaseCtx, b, mb, a, pod)
		}
	}
	cancel(nil)
	<-renewDone
	out.nodeEnding = ctx.Err() != nil
	// the session's way out ends before Mesh hears the lease is over: the
	// proxy closes and the grant's capability answers 404, its git tokens
	// revoked (the spec's first layer of tokens ending with the lease)
	a.ReleaseNow(holdProxy, holdGrant)
	// before Mesh hears the end and revokes the session (release.go)
	r.releaseCarried(id)
	out.access = r.takeAccess(id)
	reportSandbox(sec, out.err)
	if err := a.Enter(actor.Reporting); err != nil {
		r.logf("nodev1: lease %s: %v", id, err)
	}
	end := r.report(id, b, out)
	a.Ended(end)
	a.Reported()
	r.settleThread(b, out.result.SessionID, end.Cause == meshapi.CauseParked)
}

// endActor reports an end the actor reached before its session ran.
func (r *Runtime) endActor(a *actor.Actor, id string, end actor.End, report func()) {
	if a.State() != actor.Reporting {
		if err := a.Enter(actor.Reporting); err != nil {
			r.logf("nodev1: lease %s: %v", id, err)
		}
	}
	a.Ended(end)
	report()
	a.Reported()
}

// podSpec is one of the brief's pods: a service its session needs
// beside it (a database), run as a sidecar in the lease's pod.
type podSpec struct {
	Name    string   `json:"name"`
	Image   string   `json:"image"`
	Env     []string `json:"env,omitempty"`
	Command []string `json:"command,omitempty"`
}

var unsafePodName = regexp.MustCompile(`[^a-z0-9-]+`)

// PodName is a lease's pod.
func PodName(leaseID string) string {
	return "mesh-v1-" + strings.Trim(unsafePodName.ReplaceAllString(strings.ToLower(leaseID), "-"), "-")
}

// openPod makes the lease's pod when the brief names pods and the node
// has a sandbox runtime, with each pod a sidecar in it, and has the
// actor hold it; "" when there is none to make. A node with the sandbox
// (Pods, `--sandbox`) makes none here: its lease's pod runs the session
// too, and work opens it once the checkout says what services it needs
// (podsession.go).
func (r *Runtime) openPod(ctx context.Context, b *meshapi.Brief, a *actor.Actor) (string, error) {
	if r.Pods != nil || r.Sandbox == nil || len(b.Pods) == 0 {
		return "", nil
	}
	specs := make([]podSpec, 0, len(b.Pods))
	for i, raw := range b.Pods {
		var p podSpec
		if err := json.Unmarshal(raw, &p); err != nil || p.Name == "" || p.Image == "" {
			return "", fmt.Errorf("the brief's pod %d is not {name, image, env?, command?}: %s", i, raw)
		}
		specs = append(specs, p)
	}
	pod, err := r.Sandbox.CreatePod(ctx, sandbox.PodSpec{Name: PodName(b.LeaseID), Labels: map[string]string{PodLeaseLabel: b.LeaseID}, Image: r.PodImage})
	if err != nil {
		return "", err
	}
	a.HoldPod(pod.Name, func() error {
		ctx, cancel := context.WithTimeout(context.Background(), reportTimeout)
		defer cancel()
		return r.Sandbox.Remove(ctx, pod)
	})
	for _, p := range specs {
		if err := r.Sandbox.AddSidecar(ctx, pod, sandbox.SidecarSpec{Name: p.Name, Image: p.Image, Env: p.Env, Command: p.Command}); err != nil {
			return "", fmt.Errorf("the pod's %s: %w", p.Name, err)
		}
	}
	return pod.Name, nil
}

// setPod records the lease's pod in its record, for the supervisor.
func (r *Runtime) setPod(id, pod string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if l := r.lease(id); l != nil {
		l.pod = pod
	}
}

// setIntercepts records whether the lease's tunnel terminates TLS: such
// a lease is handed back node_update on an upgrade, never left running
// past it with its CA held nowhere but this process's memory
// (handoff.go).
func (r *Runtime) setIntercepts(id string, v bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if l := r.lease(id); l != nil {
		l.intercepts = v
	}
}

// setPushHeads records where the lease's job found its push_to, for its
// hand-off file (handoff.go).
func (r *Runtime) setPushHeads(id string, heads map[string]string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if l := r.lease(id); l != nil {
		l.pushHeads = heads
	}
}

// setSock records the lease's own sessionproxy socket, for its hand-off
// file (handoff.go).
func (r *Runtime) setSock(id, sock string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if l := r.lease(id); l != nil {
		l.sock = sock
	}
}

// setSidecarDir records the lease's relay sidecar's socket directory,
// for its hand-off file (handoff.go) and a later node's adoption of it
// (adopt.go).
func (r *Runtime) setSidecarDir(id, dir string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if l := r.lease(id); l != nil {
		l.sidecarDir = dir
	}
}

// setMachine marks the lease a validation the node runs itself.
func (r *Runtime) setMachine(id string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if l := r.lease(id); l != nil {
		l.machine = true
	}
}

// setRunSuite records the lease's own run_suite RunSuite (nodeTools),
// for watchServices to stop its open lanes when a required service
// dies.
func (r *Runtime) setRunSuite(id string, rs *nodetools.RunSuite) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if l := r.lease(id); l != nil {
		l.runSuite = rs
	}
}

// runSuiteFor is the lease's RunSuite, set by setRunSuite; nil for a
// lease with none yet, or whose kind names no run_suite.
func (r *Runtime) runSuiteFor(id string) *nodetools.RunSuite {
	r.mu.Lock()
	defer r.mu.Unlock()
	if l := r.lease(id); l != nil {
		return l.runSuite
	}
	return nil
}

// setEgress records the lease's egress process (ADR-051 decision 1),
// for its hand-off file beside SidecarDir (handoff.go, decision 3) and
// for Status to report once adopted (decision 4, adopt.go): adoptOne
// calls it only once it has pushed the egress process fresh
// credentials and wired its node socket's tunnel onto it.
func (r *Runtime) setEgress(id string, pid int, control string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if l := r.lease(id); l != nil {
		l.egressPID = pid
		l.egressControl = control
	}
}

// setEgressStarting records the lease's egress process from the moment
// it starts (relaySidecar.onEgressStart), 0 once it is stopped before
// its start finished: the supervisor counts it held (fleet.Live) while
// the rest of the relay sidecar starts, before setEgress names it for
// the hand-off file. It is kept apart from egressPID so a lease still
// preparing reads no differently to an upgrade's adoptability or
// hand-off (drain.go, handoff.go).
func (r *Runtime) setEgressStarting(id string, pid int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if l := r.lease(id); l != nil {
		l.egressStarting = pid
	}
}

// setDisownEgress records how Upgrade lets go of the lease's egress
// process once its hand-off is written (handoff.go).
func (r *Runtime) setDisownEgress(id string, disown func()) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if l := r.lease(id); l != nil {
		l.disownEgress = disown
	}
}

// watchPod reads the lease's pod's agent until ctx ends: an agent that
// exited 137 or 143 while the actor still ran it was killed from
// outside, and the lease ends pod_killed.
func (r *Runtime) watchPod(ctx context.Context, pod string, cancel context.CancelCauseFunc) {
	t := time.NewTicker(r.podWatchEvery())
	defer t.Stop()
	agent := sandbox.AgentName(sandbox.Pod{Name: pod})
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		st, err := r.Sandbox.AgentState(ctx, agent)
		if err != nil || st.Running || !actor.KilledExit(st.Exit.Code) {
			continue
		}
		if ctx.Err() == nil {
			cancel(&killedError{code: st.Exit.Code, why: fmt.Sprintf("%v: its agent %s exited %d", errPodKilled, agent, st.Exit.Code)})
		}
		return
	}
}

// podKilled is why the lease ended pod_killed, when it did, and the exit
// code it was killed with (0 when none is known): its pod's agent or a
// run_suite step killed under it, or its session ended by SIGTERM or
// SIGKILL with nothing of the actor's stopping it.
func podKilled(o outcome) (string, int, bool) {
	var ke *killedError
	if errors.As(o.cause, &ke) {
		return ke.Error(), ke.code, true
	}
	if errors.Is(o.cause, errPodKilled) {
		return o.cause.Error(), 0, true
	}
	if o.cause != nil || o.nodeEnding {
		return "", 0, false
	}
	// a pod session's agent killed by its sandbox's limit (the OOM
	// killer, the pids cap) is the node's sizing, never the work's
	var le *sandbox.LimitError
	if errors.As(o.err, &le) {
		code, ok := actor.Killed(o.err)
		if !ok && le.Limit != "timeout" {
			code = 137
		}
		return fmt.Sprintf("the session's pod was killed by its %s limit (%s): %v", le.Limit, le.Value, o.err), code, true
	}
	if code, ok := actor.Killed(o.err); ok {
		return fmt.Sprintf("the session was killed (exit %d), not by the node: %v", code, o.err), code, true
	}
	return "", 0, false
}

// releaseLeftovers finishes what a node that stopped left behind: each
// actor.json not done is a lease the node no longer runs. One not yet
// reported is handed back node_restart (or with the cause it had
// decided), its pods are removed and its job directory with them.
func (r *Runtime) releaseLeftovers(adopting map[string]bool) {
	left, err := actor.Leftovers(filepath.Join(r.WorkRoot, "leases"))
	if err != nil {
		r.logf("nodev1: reading leftover actors: %v", err)
		return
	}
	for _, l := range left {
		rec := l.Record
		if _, ok := r.leases.Get(rec.LeaseID); ok {
			// an earlier pass of this same start-up already adopted it
			// (adopt.go): it is not a leftover.
			continue
		}
		if adopting[rec.LeaseID] {
			// adoptHandoffs is adopting it right now, on its own
			// goroutine (adopt.go): its hand-off is still unread by
			// releaseLeftovers's eyes -- actor.json names it Running,
			// Reported: false, same as a lease the node truly lost --
			// but it is not a leftover either.
			continue
		}
		r.logf("nodev1: lease %s was %s when the node stopped; releasing it", rec.LeaseID, rec.State)
		if !rec.Reported {
			cause, reason := meshapi.CauseNodeRestart, fmt.Sprintf("the node restarted while the lease was %s", rec.State)
			if e := rec.End; e != nil && e.Report == actor.ReportHandBack && e.Cause != "" {
				cause, reason = e.Cause, e.Reason
			}
			r.handBack(rec.LeaseID, cause, reason, "")
		}
		for _, p := range rec.Pods {
			if r.Sandbox == nil {
				r.logf("nodev1: lease %s left pod %s and the node has no sandbox runtime to remove it", rec.LeaseID, p)
				continue
			}
			ctx, cancel := context.WithTimeout(context.Background(), reportTimeout)
			if err := r.Sandbox.Remove(ctx, sandbox.Pod{Name: p}); err != nil {
				r.logf("nodev1: lease %s: removing pod %s: %v", rec.LeaseID, p, err)
			}
			cancel()
		}
		if rec.EgressPID != 0 {
			// decision 5: the egress process is released after the
			// pods, as the actor's own holds release it.
			if err := stopLeftoverEgress(rec.EgressPID); err != nil {
				r.logf("nodev1: lease %s: stopping its egress process %d: %v", rec.LeaseID, rec.EgressPID, err)
			}
		}
		if err := os.RemoveAll(l.Dir); err != nil {
			r.logf("nodev1: lease %s: removing %s: %v", rec.LeaseID, l.Dir, err)
		}
	}
}
