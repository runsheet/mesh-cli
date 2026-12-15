package nodev1

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"runtime/debug"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"projectmesh.io/mesh-cli/internal/actor"
	"projectmesh.io/mesh-cli/internal/escalate"
	"projectmesh.io/mesh-cli/internal/gitrelay"
	"projectmesh.io/mesh-cli/internal/harness"
	"projectmesh.io/mesh-cli/internal/mcptool"
	"projectmesh.io/mesh-cli/internal/meshapi"
	"projectmesh.io/mesh-cli/internal/nodetools"
	"projectmesh.io/mesh-cli/internal/sandbox"
	"projectmesh.io/mesh-cli/internal/scheduler"
	"projectmesh.io/mesh-cli/internal/sessionproxy"
	"projectmesh.io/mesh-cli/internal/tripline"
)

// What a job actor holds of work's, by name.
const (
	holdGrant = "the relay grant"
	holdProxy = "the sessionproxy"
)

// reportTimeout bounds each report to Mesh after the session ends: the
// node's own ctx may be over (a restart's hand-back) and the report must
// still go.
const reportTimeout = 30 * time.Second

// maxReason bounds a hand-back's or failure's reason.
const maxReason = 2000

// outcome is how a lease's work ended, before it is reported.
type outcome struct {
	result SessionResult
	// budgetSpent is a validation its repository's budget stopped: its
	// finish is the node's report of it (validatebudget.go)
	budgetSpent bool
	// finish is what the product's finish tool answered, or the node's
	// result tool kept, nil when the session never had either answer. A
	// one-shot session's settle fills it from the session's last message
	// when that fits the kind's finish_schema (settle.go).
	finish json.RawMessage
	// handBack is the hand-back the session asked for with the node's
	// hand_back tool, nil when it asked none.
	handBack *meshapi.HandBackRequest
	// noFinish is why a one-shot session ended with no finish: the lease
	// fails no_finish, never finishes with prose.
	noFinish   string
	err        error
	cause      error // the lease ctx's cause when it was cancelled
	nodeEnding bool
	// parked is a thread's session that ended after its park_after of
	// quiet: the lease is handed back parked with its session_ref.
	parked bool
	// access are the relay's AccessRecords of the lease.
	access []meshapi.AccessRecord
	// escalations are the model steps the session took.
	escalations []meshapi.Escalation
	// evidence are the ids of every ToolRecord the lease's node tools
	// posted, which the finish names.
	evidence []string
	// account is what the session ran on: the job's model account or
	// the node's own login.
	account *sessionAccount
	// harness, provider and model are the session's harness, the model
	// provider it ran on (its account's vendor, else the harness's own)
	// and the model it ended on, for the usage report: the lease's
	// provenance (harnessroute.go). harnessVersion is the harness
	// binary's own version (SessionResult.HarnessVersion), and route is
	// the route that placed the lease on its harness, "" when none did
	// (routeOf, harnessroute.go) — the finish's own provenance (goal
	// a-mesh-job-reports-its-harness-model-and-route-at-finish).
	harness, provider, model, harnessVersion, route string
	// counts are the session's content-free counts and stopped the stop
	// rule that ended it, nil when none did (stoprules.go).
	counts  meshapi.Counts
	stopped *ruleStop
	// exposed is an injected value seen where it must not go: the job
	// ends credential_exposed (canary.go)
	exposed *credentialExposed
	// notNeeded is the precondition of the job that no longer held when
	// the node came to start it: the lease's work never started, and the
	// job ends no_longer_needed (needed.go)
	notNeeded string
}

// runLease runs one lease to its report: the lease's directory and
// sessionproxy, the renewals, the session, then finish, hand-back or
// nothing (the lease is no longer this node's). A panic hands the lease
// back with cause panic. room is the lease's hold on the scheduler (nil
// without one); roomErr, why the scheduler had no room, hands the lease
// back cannot_run.
func (r *Runtime) runLease(ctx context.Context, tk *meshapi.Take, room *scheduler.Lease, roomErr error) {
	if r.Actors {
		r.runActor(ctx, tk, room, roomErr)
		return
	}
	b, lease := tk.Brief, tk.Lease
	id := lease.LeaseID
	r.logf("nodev1: took lease %s of job %s (%s, %s/%s)", id, b.JobID, b.Kind, b.Subject.Type, b.Subject.ID)
	leaseCtx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	mb := NewMailbox()
	mb.turns = newTurnLedger(b)
	asks := r.newLeaseAsks(b)
	if asks != nil {
		// a dispatcher's asks are its ledger (dispatcher.go)
		mb.turns = nil
	}
	if !r.admitLease(id, &running{cancel: cancel, progressAt: time.Now(), mailbox: mb, turnTool: turnToolFor(b), jobID: b.JobID, kind: b.Kind, started: time.Now(), brief: b, asks: asks}) {
		// an upgrade already in flight took its hand-off snapshot
		// before this lease could join it: refused outright, clean,
		// rather than left running with no hand-off for the next
		// process to ever pick up (handoff.go's admitLease).
		room.Release()
		r.handBack(id, meshapi.CauseNodeUpdate, "the node is restarting for an upgrade; a later node takes this lease", "")
		return
	}
	r.usageBegan(b.Kind)
	r.publishStatus()
	// the values the relay injects stay redacted until the lease is
	// reported (canary.go); a well-known secret shape that is not one of
	// them is reported as it is seen, never an exposure
	vals := r.openInjected(id)
	vals.onSecretSeen(func(kind, host string) { r.reportSecretSeen(id, kind, host) })
	defer r.closeInjected(vals)
	defer func() {
		r.usageEnded(id)
		r.mu.Lock()
		r.leases.Delete(id)
		r.mu.Unlock()
		r.publishStatus()
	}()
	defer func() {
		if p := recover(); p != nil {
			r.logf("nodev1: lease %s panicked: %v\n%s", id, p, debug.Stack())
			r.handBack(id, meshapi.CausePanic, fmt.Sprintf("the node panicked: %v", p), "")
		}
	}()

	defer room.Release()
	if roomErr != nil {
		r.handBack(id, meshapi.CauseCannotRun, "the node had no room for the lease: "+roomErr.Error(), "")
		return
	}
	if r.Pressure != nil {
		if reason := r.Pressure.Refuse(b.Kind, time.Now()); reason != "" {
			r.handBack(id, meshapi.CauseCannotRun, "the node took no new lease of this kind: "+reason, "")
			return
		}
	}
	if reason := r.finishGateReason(b.Kind); reason != "" {
		r.handBack(id, meshapi.CauseCannotRun, "the node took no new lease of this kind: "+reason, "")
		return
	}

	// what the lease's relay sees reaches Mesh, flushed once the lease
	// has released (security.go)
	sec := r.openSecurity(id)
	defer r.closeSecurity(sec)
	renewDone := make(chan struct{})
	go func() {
		defer close(renewDone)
		r.renew(leaseCtx, lease, cancel, room)
	}()
	out := r.work(leaseCtx, b, mb, nil, "")
	cancel(nil)
	<-renewDone
	out.nodeEnding = ctx.Err() != nil
	// before Mesh hears the end and revokes the session (release.go)
	r.releaseCarried(id)
	out.access = r.takeAccess(id)
	reportSandbox(sec, out.err)
	end := r.report(id, b, out)
	r.settleThread(b, out.result.SessionID, end.Cause == meshapi.CauseParked)
	// the account's standing as the session last read it reaches Mesh now,
	// before the node's next take, not a heartbeat period later
	if len(r.unsentAccounts()) > 0 && ctx.Err() == nil {
		r.heartbeat(ctx)
	}
}

// work prepares the lease and runs its session: the lease's Latchkey
// session (its DPoP key, request credential and session tokens, held
// here alone), its git grant on the node's relay and the checkout
// through it, its sessionproxy, then the session. Leaving, it closes the
// proxy, then the grant — which revokes the git tokens it minted — and
// removes the lease's directory.
//
// The session streams (PR 2.10): the prompt is its first message, the
// lease's mailbox feeds it while it runs, every event of its output is
// the lease's progress, and the product's answer to the finish tool
// closes its input. Its model walks the kind's ladder (PR 2.11).
//
// Under a job actor (a non-nil; ADR-044, PR 3.2) the actor holds what
// work opens — the grant and the proxy — and releases them, with the
// lease's directory, in its releasing state after the report; work
// enters running as the session starts and runs it in the lease's pod
// when the actor opened one. Without, work closes them as it leaves.
// promoteLeaseCache merges b's finished lease's overlay cache writes
// (cachemount.go's leaseCacheMounts, upper dirs under leaseDir) into
// its tenant's shared cache (cache.go), then trims that cache back
// under budget: so a sibling or later lease of the same tenant starts
// from what this one downloaded. A tenant with no cache mounted (no
// overlay ever wrote anything, or the tenant cache could not be made)
// promotes nothing. Logged, never failed: a lease's directory is
// removed whether or not promoting its cache succeeds.
func (r *Runtime) promoteLeaseCache(b *meshapi.Brief, leaseDir string) {
	tc := r.TenantCache
	if tc == nil {
		tc = NewTenantCache(r.WorkRoot, CacheConfig{})
	}
	results, err := tc.PromoteAll(b.Tenant, leaseDir)
	if err != nil {
		r.logf("nodev1: lease %s: tenant cache: promoting writes: %v", b.LeaseID, err)
	}
	for name, res := range results {
		if res.Promoted > 0 || len(res.Trim.Removed) > 0 {
			r.logf("nodev1: lease %s: tenant cache %s: promoted %d file(s) (%d removed trimming to %d bytes)",
				b.LeaseID, name, res.Promoted, len(res.Trim.Removed), res.Trim.After)
		}
	}
}

func (r *Runtime) work(ctx context.Context, b *meshapi.Brief, mb *Mailbox, a *actor.Actor, pod string) outcome {
	began := time.Now()
	var closers []func()
	keep := func(name string, release func() error) {
		if a != nil {
			a.Hold(name, release)
			return
		}
		closers = append(closers, func() { release() })
	}
	defer func() {
		for i := len(closers) - 1; i >= 0; i-- {
			closers[i]()
		}
	}()
	// the macOS native lane admits only its trusted kinds: a lease of
	// any other kind is refused before anything is minted (maclane.go)
	if err := r.macLaneRefusal(b); err != nil {
		return outcome{err: err}
	}
	// the session the brief's harness names: a lease on a harness outside
	// its route, or one this node cannot start, is handed back naming the
	// harness before anything is minted (harnessroute.go)
	sess, err := r.sessionFor(b)
	if err != nil {
		return outcome{err: err}
	}
	// a node tool the kind names that this node does not have is handed
	// back tool_unavailable before anything is minted (causes.go)
	if name := unservedTool(b); name != "" {
		return outcome{err: &toolUnavailableError{tool: name, why: "this node does not have the node tool"}}
	}
	// the kind's tool slots: a required one the node cannot fill is
	// handed back tool_unavailable here too (slots.go)
	sl, slotErr := slotsOf(b)
	if slotErr != nil {
		return outcome{err: slotErr}
	}
	dir := filepath.Join(r.WorkRoot, "leases", b.LeaseID)
	workspace := filepath.Join(dir, "work")
	if err := os.MkdirAll(workspace, 0o700); err != nil {
		return outcome{err: fmt.Errorf("the lease's directory: %w", err)}
	}
	// a thread's workspace is its job's, kept across a park so its
	// session resumes where it ran (thread.go)
	var resume string
	if b.Thread != nil {
		var err error
		if workspace, resume, err = r.threadWorkspace(b); err != nil {
			return outcome{err: err}
		}
	}
	if a == nil {
		keep("the lease's directory", func() error {
			r.promoteLeaseCache(b, dir)
			return os.RemoveAll(dir)
		})
	}

	var tokens *sessionTokens
	// a relay sidecar holds the lease's session key and token whatever the
	// brief names (relaypod.go); a transcript's chunks go on its token
	// (stoprules.go)
	if (b.Transcript != nil && b.Transcript.UploadURL != "") || len(b.Servers) > 0 || b.Git != nil || len(apiRules(b)) > 0 || b.CredentialRef != "" || b.Registry != nil || sl.hasConnections() || r.sidecarMode() || signsRegistries(b) || macSigningNeeded(b) {
		var err error
		if tokens, err = openSession(ctx, r.API, b.LeaseID, r.LatchkeyHTTP); err != nil {
			return outcome{err: credentialFailed(err), cause: context.Cause(ctx)}
		}
	}
	// the macOS lane's own signing material (macsigning.go): asked of
	// Latchkey, and written under the lease's own directory, before any
	// checkout — a ref Latchkey will not give hands the lease back here,
	// before anything else is minted
	if err := r.fetchMacSigning(ctx, b, tokens, dir, keep); err != nil {
		return outcome{err: err, cause: context.Cause(ctx)}
	}
	// the job's model account, when Mesh picked one: read now, so a lease
	// whose account Latchkey refuses is handed back before any checkout
	account, err := openAccount(ctx, b.CredentialRef, tokens, os.Environ())
	if err != nil {
		return outcome{err: credentialFailed(err), cause: context.Cause(ctx)}
	}
	// a routed lease whose account the node last read as limited is
	// handed back model_rate_limited, naming its harness, before any
	// checkout (harnessroute.go)
	if err := r.noHeadroom(b, account.ref(), time.Now()); err != nil {
		return outcome{err: err, cause: context.Cause(ctx)}
	}
	if len(r.Sessions) > 0 {
		r.logf("nodev1: lease %s runs on %s (%s, %s)", b.LeaseID, cmp.Or(b.Harness.Name, "the node's own harness"), providerOf(account, b.Harness.Name), cmp.Or(b.Harness.Model.Default, "the CLI's own model"))
	}
	// the values the relay injects: redacted, and canaries in every model
	// request and through the tunnel (canary.go)
	vals := r.injectedOf(b.LeaseID)
	if vals != nil {
		account.inspect = vals.inspectModel
	}
	var grant *gitrelay.Grant
	var resumed *resumePoint
	// checkpointResume, set when the checkout moves onto the brief's own
	// checkpoint and this lease's own harness still matches the one that
	// made it, is the session ref SessionSpec.Resume runs on, same as a
	// thread's own resume (above) — the two never both apply, since only
	// a non-thread brief ever carries a checkpoint.
	var checkpointResume string
	adapter := cmp.Or(b.Harness.Name, HarnessClaudeCode)
	// pushHeads are where the job found its push_to, which a leased push
	// replaces from (gitrelay/lease.go)
	var pushHeads map[string]string
	var alsoResults []alsoCheckoutResult
	if b.Git != nil && b.Git.Repo != "" {
		policy := policyOf(b.Git)
		if r.sidecarMode() {
			// every push and every read repo's fetch goes through the
			// relay sidecar: the node's own grant, for the checkout and
			// apply_onto, only reads the job's repository
			policy.Access, policy.Push, policy.ReadRepos = gitrelay.Read, nil, nil
		}
		// also_checkout's fetches are the node's own, never the
		// session's: they reach their repositories through this grant
		// whichever mode the lease runs in, so they are never dropped by
		// the sidecar-mode zeroing above
		for _, ac := range alsoCheckoutRepos(b) {
			if !slices.Contains(policy.ReadRepos, ac.Repo) {
				policy.ReadRepos = append(policy.ReadRepos, ac.Repo)
			}
		}
		// a checkout that failed because its git token was not minted is
		// credential_timeout, not the checkout's own failure
		var mintMu sync.Mutex
		var mintErr error
		mint := func(ctx context.Context, repo string, access gitrelay.Access) (gitrelay.Token, error) {
			tok, err := tokens.MintSource(ctx, sourceRequestFor(b.Git, repo, access))
			if err == nil {
				// redacted and a canary before the relay first sends it
				vals.addGitToken(b.Git, repo, tok)
			} else {
				// in full, on its own line: the checkout's reason is clipped
				// and git's own stderr says only "no such relay"
				r.logf("nodev1: lease %s: minting its git token for %s (%s access) failed: %v", b.LeaseID, repo, access, err)
			}
			mintMu.Lock()
			mintErr = err
			mintMu.Unlock()
			return tok, err
		}
		g, err := r.relay.Open(b.LeaseID, policy, mint, tokens.RevokeSource)
		if err != nil {
			return outcome{err: fmt.Errorf("the lease's git relay: %w", err)}
		}
		grant = g
		keep(holdGrant, func() error {
			if err := grant.Close(); err != nil {
				r.logf("nodev1: lease %s: %v", b.LeaseID, err)
			}
			return nil
		})
		// what the job said must still be true is checked now, through
		// the grant, before the checkout, the pod and the session: a job
		// whose pull request's head moved never starts (needed.go)
		if why := r.notNeeded(ctx, grant, b, dir); why != "" {
			return outcome{notNeeded: why}
		}
		if resume != "" {
			if err := reattach(ctx, grant, b, workspace); err != nil {
				r.logf("nodev1: lease %s: the parked thread's checkout is not reused (%v); starting afresh", b.LeaseID, err)
				resume = ""
				_ = os.RemoveAll(workspace)
				_ = os.MkdirAll(workspace, 0o700)
			}
		}
		if resume == "" {
			if resumed, err = checkout(ctx, grant, b, workspace, r.mirrors, r.logf); err != nil {
				mintMu.Lock()
				var gone *refGoneError
				if mintErr == nil && validationKind(b) && errors.As(err, &gone) {
					// a validation of a ref the code host no longer has —
					// a branch never pushed, a candidate deleted while the
					// job was queued — can never run: it ends
					// no_longer_needed, as a precondition that no longer
					// holds does, not a cannot_run Mesh offers again
					// (ADR-052 amendment 2026-11-16)
					mintMu.Unlock()
					return outcome{notNeeded: gone.reason()}
				}
				if mintErr != nil {
					// the mint error first: the reason is clipped from its
					// end (maxReason), and git's stderr is the long part
					err = credentialFailed(mintFailedCheckout(b.Git.Repo, mintErr, err))
				} else {
					err = fmt.Errorf("checking out %s: %w", b.Git.Repo, err)
				}
				mintMu.Unlock()
				return outcome{err: err, cause: context.Cause(ctx)}
			}
		}
		// A checkout that moved onto the brief's own checkpoint also
		// resumes that checkpoint's session — but only when this lease's
		// own harness still matches the one that made it: a harness's
		// --resume is its own session ID in its own format, meaningless to
		// the other one. A checkpoint whose adapter differs starts a fresh
		// session instead, and says so once, in the lease's own progress
		// note, for whoever is watching the job
		// (goal a-build-session-checkpoints-after-each-push-and-carries-its-generation,
		// item 2).
		if resumed != nil && resumed.FromCheckpoint && b.Checkpoint.SessionRef != "" {
			switch {
			case b.Checkpoint.Adapter == "" || b.Checkpoint.Adapter == adapter:
				checkpointResume = b.Checkpoint.SessionRef
			default:
				r.logf("nodev1: lease %s: the checkpoint's session is not resumed: it ran on %s, this lease on %s", b.LeaseID, b.Checkpoint.Adapter, adapter)
				if _, perr := r.API.Progress(ctx, b.LeaseID, meshapi.ProgressRequest{Note: "session not resumed (adapter changed)"}); perr != nil {
					r.logf("nodev1: lease %s: the adapter-change note did not reach Mesh: %v", b.LeaseID, perr)
				}
			}
		}
		// the relay proves a fast-forward-only push in this checkout
		grant.SetCheckout(workspace)
		// and replaces push_to under a lease only from where the job
		// found it; a head not found leaves push_to fast-forward only
		if ref, sha, err := pushHead(leaseGitRun(ctx), b, workspace); err != nil {
			r.logf("nodev1: lease %s: where %s is was not read, so it takes no lease: %v", b.LeaseID, b.Code.PushTo, err)
		} else if ref != "" {
			pushHeads = map[string]string{ref: sha}
			grant.SetHead(ref, sha)
		}
		// and reads every push's content for the lease's injected
		// values (canary.go), when its access carries any
		if vals != nil && carriesCredentials(b) {
			grant.SetScan(vals.Scan)
		}
		// also_checkout's own partner repositories, each fetched at its
		// own pinned sha into a sibling directory of workspace, read-only
		// on a token minted for that repository alone (alsocheckout.go);
		// a token not minted is the same credential_timeout a failed
		// checkout is
		if alsoResults, err = fetchAlsoCheckout(ctx, grant, b, dir, r.logf); err != nil {
			return outcome{err: fmt.Errorf("also_checkout: %w", err), cause: context.Cause(ctx)}
		}
		for _, res := range alsoResults {
			r.keepAccess(b.LeaseID, alsoCheckoutAccess(res))
		}
	}
	r.setPushHeads(b.LeaseID, pushHeads)
	// the lease's relay sidecar, named here, before its pod: its egress
	// process (ADR-051), started later once rs.open runs, is held before
	// the pod's hold so Release's reverse-of-order stops it after the
	// pod (ADR-051 decision 3). A lease that never starts one (no
	// sidecar, or the tunnel runs in process) releases nothing here.
	var rs *relaySidecar
	keep("the lease's egress process", func() error { return rs.stopEgress() })
	// the lease's pod, with --sandbox: its services start once the
	// checkout declares them, before the session (podsession.go)
	var lp *leasePod
	if r.Pods != nil {
		var podCancel context.CancelCauseFunc
		ctx, podCancel = context.WithCancelCause(ctx)
		defer podCancel(nil)
		lp, err = r.openLeasePod(ctx, b, workspace, a, keep)
		if lp != nil {
			r.setPod(b.LeaseID, lp.name)
			go r.watchPod(ctx, lp.name, podCancel)
		}
		if err != nil {
			return outcome{err: fmt.Errorf("the lease's pod: %w", err), cause: context.Cause(ctx)}
		}
	}
	// the hosts the lease's tunnel terminates, and the pod's trust in
	// the lease's CA (intercept.go)
	// the lease's end drops what is held and releases what was minted,
	// whatever happens from here (release.go)
	var ic *interception
	if (injects(b) || federates(b)) && tokens != nil {
		rel := &releaser{held: func() []*heldCredential {
			if ic == nil {
				return nil
			}
			return ic.held
		}, fed: func() []*heldFederation {
			if ic == nil {
				return nil
			}
			return ic.fed
		}}
		if b.Access != nil && len(b.Access.Mint) > 0 {
			rel.release = tokens.ReleaseForJob
		}
		if b.Access != nil && len(b.Access.Secrets) > 0 {
			rel.secrets, rel.exposed = b.Access.Secrets, tokens.SecretExposed
		}
		vals.setReleaser(rel)
	}
	ic, err = r.leaseInterception(ctx, b, tokens, vals)
	if err != nil {
		return outcome{err: err, cause: context.Cause(ctx)}
	}
	r.setIntercepts(b.LeaseID, ic != nil && ic.ca != nil)
	// a lease whose relay runs as a process of its own (ADR-051) mints
	// its own CA there: the pod trusts it once rs.open returns with
	// rs.caPEM, below, never the CA leaseInterception minted here, which
	// that process never receives.
	outOfProcess := r.sidecarMode() && lp != nil && !injects(b) && !federates(b)
	if ic != nil && lp != nil {
		if !outOfProcess {
			if err := lp.trust(ic.ca, r.logf, b.LeaseID); err != nil {
				return outcome{err: fmt.Errorf("the lease's pod: trusting its relay: %w", err), cause: context.Cause(ctx)}
			}
		}
		// the placeholders the injected credentials' tools read
		lp.proxyEnv = append(lp.proxyEnv, ic.env...)
	}
	// the lease's relay as a sidecar in its pod (relaypod.go)
	if r.sidecarMode() && lp != nil {
		if rs, err = r.prepareRelaySidecar(ctx, b, lp, tokens); err != nil {
			return outcome{err: fmt.Errorf("the lease's relay sidecar: %w", err), cause: context.Cause(ctx)}
		}
		rs.ic = ic
		rs.pushHeads = pushHeads
		r.setSidecarDir(b.LeaseID, rs.dir)
		keep("the relay sidecar", rs.close)
	}

	ladder := escalate.New(b.Harness.Model)
	// a validation the node runs itself (validatelease.go): its session,
	// when it has one, only diagnoses a red, and works to sb — the
	// diagnosis brief (diagnoseBrief) — never to the validation's own
	machine := r.machineValidates(b)
	sb := b
	if machine {
		sb = diagnoseBrief(b)
	}
	fin := &finishCapture{tool: sb.FinishTool, learningsTool: sb.LearningsTool, onFinish: mb.Finish}
	// the lease's taint lockdown (taint.go, ADR-046's 2026-11 amendment):
	// a tool answer marked result._meta["mesh/untrusted"] taints it, and
	// its push and egress are refused for the rest of the lease
	tnt := newTaintState(b.LeaseID, r.logf)
	// run_suite's steps run in the lease's pod, never on a sandboxed
	// node's host (podsuites.go)
	suites := r.suiteRunner(b, pod, alsoCheckoutDirs(b, dir))
	if lp != nil {
		// the session's own pod, beside its services (podsession.go)
		suites = lp.suites
	}
	// run_suite with nowhere to run its steps is handed back
	// tool_unavailable before the session; a step killed under it, or its
	// runner failing, ends the lease as the infrastructure's (causes.go)
	if err := r.unservedSuites(b, suites); err != nil {
		return outcome{err: err}
	}
	ctx, endLease := context.WithCancelCause(ctx)
	defer endLease(nil)
	suites = watchSuites(suites, endLease)
	// the job's account refused by its vendor ends the lease at once: it
	// is handed back account_refused (accountrefused.go)
	account.onRefused = func(err error) { endLease(err) }
	var pusher nodetools.Pusher
	if rs != nil {
		pusher = rs.pusher()
	}
	// the lease's own time budget (timebudget.go), built here so
	// request_time (nodeTools, below) can extend the very context the
	// session goes on to run under
	var tb *timeBudget
	var admissionWait time.Duration
	if lp != nil {
		admissionWait = lp.admissionWait
	}
	clock := leaseClock{ctx: ctx, began: budgetBegan(began, admissionWait), budget: r.suiteBudget(b, workspace), coverage: &coverageNote{}}
	length := time.Duration(b.Harness.Budget.Minutes) * time.Minute
	// a validation's session ends with its repository's budget, counted
	// from the lease's start less its admission wait (validatebudget.go),
	// when that comes first
	held := false
	if clock.budget > 0 {
		left := budgetLeft(clock.budget, began, admissionWait, time.Now())
		if admissionWait > 0 {
			r.logf("nodev1: lease %s: validation budget of %s counted from admission: the %s admission wait is not held against it, %s left", b.LeaseID, clock.budget, admissionWait.Round(time.Second), left.Round(time.Second))
		}
		if length <= 0 || left < length {
			length, held = left, true
			clock.answers = &suiteAnswers{}
		}
	}
	if length > 0 {
		tb = newTimeBudget(ctx, length, mb)
		tb.fixed = held
		defer tb.Stop()
		r.setBudget(b.LeaseID, tb)
	}
	// a validation the node runs itself (validatelease.go) calls the
	// node's own tools; its tools escalate no model, and a session on it
	// (a red's diagnosis) is served none of them
	toolLadder := ladder
	if machine {
		toolLadder = nil
	}
	liveSession := &sessionRefNote{}
	tools, rec := r.nodeTools(b, grant, workspace, tokens, toolLadder, mb, suites, pusher, clock, tb, tnt.Tainted, liveSession.get, alsoCheckoutEnv(b, dir))
	if lp != nil {
		// a required service dying mid-lease names itself and stops
		// the lease's own open suite lanes, never the lease (watchPod,
		// above, is the one that ends it, on its agent's own death)
		go r.watchServices(ctx, b.LeaseID, lp)
	}
	var machineTools map[string]mcptool.Tool
	if machine {
		r.setMachine(b.LeaseID)
		machineTools = map[string]mcptool.Tool{}
		for _, t := range tools {
			machineTools[t.Name] = t
		}
		tools = withoutMachineTools(tools)
	}
	hb := &sessionHandBack{}
	if machine {
		// the diagnosis's one tool is the node's result, taking it
		tools = append(tools, r.endTools(sb, fin, hb, mb)...)
	} else {
		tools = sl.nodeTools(append(tools, r.endTools(b, fin, hb, mb)...))
	}
	var (
		servers map[string]any
		sock    string
		gate    *stopGate
		msgGate *messageGate
	)
	if rs != nil {
		nodeSock := filepath.Join(rs.dir, relayNodeSocket)
		gate = r.openStopGate(sb, nodeSock, fin, hb, rec)
		if gate != nil {
			keep("the stop gate", func() error { gate.close(); return nil })
		}
		msgGate = r.openMessageGate(b.LeaseID, nodeSock)
		if msgGate != nil {
			keep("the message gate", func() error { msgGate.close(); return nil })
		}
		// the egress process is named to the actor and the supervisor the
		// moment it starts, not once rs.open returns (relaypod.go)
		rs.onEgressStart = func(pid int, control string) {
			if a != nil {
				a.NoteEgress(pid, control)
			}
			r.setEgressStarting(b.LeaseID, pid)
		}
		if servers, err = rs.open(ctx, tools, observeBoth(fin.observe, tnt.observe), gate, msgGate, account, sl, workspace, tnt.Tainted); err != nil {
			return outcome{err: fmt.Errorf("the lease's relay sidecar: %w", err), cause: context.Cause(ctx)}
		}
		if rs.egressCmd != nil && rs.egressCmd.Process != nil {
			control := filepath.Join(rs.egressDir, egressControlSocket)
			if a != nil {
				a.NoteEgress(rs.egressCmd.Process.Pid, control)
			}
			r.setEgress(b.LeaseID, rs.egressCmd.Process.Pid, control)
			r.setDisownEgress(b.LeaseID, rs.disownEgress)
			// the lease's egress process dying on its own, never stopped by
			// the actor, ends the lease pod_killed (leaseegress.go)
			go rs.watchEgress(ctx, endLease)
		}
		if outOfProcess && len(rs.caPEM) > 0 {
			if err := lp.trustPEM(rs.caPEM, r.logf, b.LeaseID); err != nil {
				return outcome{err: fmt.Errorf("the lease's pod: trusting its relay: %w", err), cause: context.Cause(ctx)}
			}
		}
		// the node's own product proxy, for the finish's learnings
		sock = rs.ownSock
		// run_suite's lanes reach the lease's egress on a socket of
		// their own (lanes.go)
		laneSock, err := rs.openLaneTunnel()
		if err != nil {
			return outcome{err: fmt.Errorf("the lease's relay sidecar: its lanes' tunnel: %w", err), cause: context.Cause(ctx)}
		}
		lp.setLaneSocket(laneSock)
	} else {
		var closeProxy func()
		servers, sock, closeProxy, err = r.openProxy(ctx, b, tokens, grant, tools, observeBoth(fin.observe, tnt.observe), account, sl, ic, tnt.Tainted)
		if err != nil {
			return outcome{err: fmt.Errorf("the lease's sessionproxy: %w", err), cause: context.Cause(ctx)}
		}
		keep(holdProxy, func() error { closeProxy(); return nil })
		if lp != nil {
			// run_suite's lanes reach the relay as the lease's pod
			// does, on its socket (lanes.go)
			lp.setLaneSocket(sock)
		}
		gate = r.openStopGate(sb, sock, fin, hb, rec)
		if gate != nil {
			keep("the stop gate", func() error { gate.close(); return nil })
		}
		msgGate = r.openMessageGate(b.LeaseID, sock)
		if msgGate != nil {
			keep("the message gate", func() error { msgGate.close(); return nil })
		}
	}
	mb.msgGate = msgGate
	r.setSock(b.LeaseID, sock)
	env := []string{"GIT_TERMINAL_PROMPT=0"}
	if len(apiRules(b)) > 0 && rs == nil {
		env = append(env, RelaySocketEnv+"="+sock)
	}
	prompt := promptWithRelay(b, sock, resumed)
	settings := mergeHookSettings(gate.sessionSettings(r.MeshBinary), msgGate.sessionSettings(r.MeshBinary))
	var inPod PodRun
	if rs != nil {
		// the relay is the sidecar on the pod's loopback: the Stop hook,
		// the message hook, the servers, git, the model and the vendor
		// API are all there
		prompt = relayPrompt(b, leasePrompt(b, resumed))
		var stopSettings, msgSettings map[string]any
		if stopSettings, err = lp.stopSettingsSidecar(gate); err != nil {
			return outcome{err: err, cause: context.Cause(ctx)}
		}
		if msgSettings, err = lp.messageSettingsSidecar(msgGate); err != nil {
			return outcome{err: err, cause: context.Cause(ctx)}
		}
		settings = mergeHookSettings(stopSettings, msgSettings)
		gitBase := ""
		if grant != nil {
			gitBase = grant.Base()
		}
		inPod = lp.runSidecar(workspace, gitBase)
		if line := sandbox.ServicesLine(lp.statuses); line != "" {
			prompt += "\n" + line + "\n"
		}
		pod = lp.name
	} else if lp != nil {
		// the pod has no mesh binary: its Stop and message hooks are the
		// node image's node on shims in the HOME, on the gates' sockets,
		// which are in the mounted socket directory at their own paths
		var stopSettings, msgSettings map[string]any
		if stopSettings, err = lp.stopSettings(gate); err != nil {
			return outcome{err: err, cause: context.Cause(ctx)}
		}
		if msgSettings, err = lp.messageSettings(msgGate); err != nil {
			return outcome{err: err, cause: context.Cause(ctx)}
		}
		settings = mergeHookSettings(stopSettings, msgSettings)
		if servers, err = lp.podServers(servers, filepath.Dir(sock)); err != nil {
			return outcome{err: err, cause: context.Cause(ctx)}
		}
		gitBase := ""
		if grant != nil {
			gitBase = grant.Base()
		}
		// a harn pod dials the gate directly, with no hook or MCP shim of
		// its own (harnsession.go); claude-code and codex reach it only
		// through the settings hook and the proxied node tools already
		// wired above, so they carry none of these addresses
		addrGate := gate
		if _, harn := sess.(*HarnSession); !harn {
			addrGate = nil
		}
		if inPod, err = lp.run(workspace, gitBase, sock, account.relays(), addrGate, b.LeaseN); err != nil {
			return outcome{err: err, cause: context.Cause(ctx)}
		}
		if line := sandbox.ServicesLine(lp.statuses); line != "" {
			prompt += "\n" + line + "\n"
		}
		pod = lp.name
	}

	spec := SessionSpec{
		Label:     b.LeaseID,
		Workspace: workspace,
		Prompt:    threadPrompt(b, prompt, resume),
		Resume:    cmp.Or(resume, checkpointResume),
		Model:     b.Harness.Model.Default,
		BudgetUSD: b.Harness.Budget.USD,
		Servers:   servers,
		Env:       env,
		Unset:     gitEnvUnset,
		Mailbox:   mb,
		Ladder:    ladder,
		Thread:    b.Thread != nil,
		Settings:  settings,
		OnEvent: func(ev harness.Event) {
			r.touch(b.LeaseID)
			r.readAccount(account.ref(), ev)
			liveSession.set(ev.SessionID)
		},
		Pod:   pod,
		InPod: inPod,
	}
	if b.Thread != nil {
		spec.ParkAfter = time.Duration(b.Thread.ParkAfterS) * time.Second
	}
	if resume != "" {
		r.logf("nodev1: lease %s resumes the thread's parked session %s", b.LeaseID, resume)
	}
	if checkpointResume != "" {
		r.logf("nodev1: lease %s resumes the checkpoint's session %s", b.LeaseID, checkpointResume)
	}
	account.apply(&spec)
	if b.Egress != nil && lp == nil {
		r.logf("nodev1: lease %s: the kind declares its egress, but this node runs sessions on the host (no --sandbox): nothing confines the session to its relay", b.LeaseID)
	}
	if lp != nil {
		// the pod reaches the model relay through its bridge, not the
		// host's loopback the account was served on
		spec.Env = account.podEnv(spec.Env, lp.bridgeBase())
	}
	sctx := ctx
	if tb != nil {
		sctx = tb
	}
	if a != nil {
		if err := a.Enter(actor.Running); err != nil {
			// a cancelled actor does not run its session
			return outcome{err: err, cause: context.Cause(ctx)}
		}
	}
	var frozen *machineValidation
	if machine {
		// the node validates the lease itself, and no session runs
		// (validatelease.go)
		mv, err := r.validateByMachine(ctx, b, machineTools, rec, sock, workspace)
		o := outcome{err: err, evidence: rec.IDs()}
		if err != nil {
			o.cause = context.Cause(ctx)
			return o
		}
		if !r.diagnoses(b, mv) {
			if o.finish, o.err = finishFor(b.FinishSchema, mv.finish); o.err != nil {
				return o
			}
			o.finish = r.finalPin(ctx, b, grant, pusher, workspace, o.finish)
			o.finish = withCoverage(o.finish, clock.coverage.get())
			return o
		}
		// a red: its result is frozen now, and one session on the kind's
		// cheapest model reads the evidence and diagnoses it; whatever it
		// does, the finish is this result, with its diagnosis or without
		frozen = mv
		if r.onFrozen != nil {
			if raw, err := finishFor(b.FinishSchema, mv.finish); err == nil {
				r.onFrozen(raw)
			}
		}
		spec.Prompt = diagnosePrompt(b, mv)
		spec.Servers = onlyNodeTools(spec.Servers)
		r.logf("nodev1: lease %s: the validation is red: one session on %s diagnoses it", b.LeaseID, spec.Model)
	}
	sctx, watch := r.watchLease(sctx, b, workspace, mb, ladder, &spec, tokens, grant, account, vals)
	// an injected value seen where it must not go ends the session
	// (canary.go)
	vals.onExposed(watch.stop)
	var res SessionResult
	if isDispatcher(b) {
		// the node is the dispatcher: each ask is a sub-agent of its own,
		// and the lease runs no session (dispatcher.go)
		res, err = r.serveDispatcher(sctx, b, spec, lp)
	} else {
		res, err = sess.Run(sctx, spec)
		// a routed session that never started is its harness's failure,
		// named in the hand-back (harnessroute.go)
		err = r.harnessDidNotStart(b, res, err, sctx)
	}
	o := outcome{result: res, err: err, finish: fin.result(), handBack: hb.asked(), escalations: taken(ladder.Steps()), evidence: rec.IDs(),
		account: account, harness: b.Harness.Name, provider: providerOf(account, b.Harness.Name), model: ladder.Model(), parked: res.Parked, counts: watch.close(),
		harnessVersion: res.HarnessVersion, route: r.routeOf(b)}
	o.counts.Tools = sl.usage(o.counts.Tools)
	if e := vals.exposure(); e != nil {
		o.exposed, o.err = e, nil
	} else if se := vals.modelSecretSeen(); se != nil {
		// a well-known secret shape in a model request's body: unlike an
		// exposure, this is not an injected value crossing a boundary, so
		// the lease is handed back (its generic cannot_run path, below),
		// never failed (canary.go's stopOnModelSecret).
		o.err = se
	} else if ctx.Err() != nil {
		o.cause = context.Cause(ctx)
	} else if rs := stoppedBy(sctx); rs != nil {
		o.stopped, o.err = rs, nil
	} else if held && tb.spent() {
		// the validation's budget is spent: the node reports it with
		// what run_suite answered, triaged infra — the session's own
		// finish when it had made one — and releases (validatebudget.go)
		o.err = nil
		if o.finish == nil {
			o.finish = clock.answers.budgetFinish(clock.budget, o.evidence)
		}
		o.budgetSpent = true
		r.logf("nodev1: lease %s: the repository's validation budget of %s is spent: the session is stopped and the validation reported as it stands", b.LeaseID, clock.budget)
	} else if errors.Is(err, context.DeadlineExceeded) || sctx.Err() != nil {
		o.err = fmt.Errorf("the session ran past its %d-minute budget", b.Harness.Budget.Minutes)
	}
	if o.err == nil && o.cause == nil && o.stopped == nil && o.exposed == nil && b.Thread == nil && !res.Parked && o.handBack == nil && !o.budgetSpent {
		// a one-shot session's finish is its finish tool's answer, or its
		// last message when that fits the kind's finish_schema, or none
		// (settle.go); the learnings the finish carried go to the
		// product's learnings tool while the proxy is still open
		st := settle(sb, fin, res.Text, gate.refused())
		o.finish, o.noFinish = st.result, st.noFinish
		r.handInLearnings(ctx, sb, sock, fin, st.learnings)
		if o.noFinish == "" {
			o.finish = r.finalPin(ctx, b, grant, pusher, workspace, o.finish)
			o.finish = withCoverage(o.finish, clock.coverage.get())
		}
	}
	if frozen != nil && o.exposed == nil && ctx.Err() == nil {
		// the diagnosis session ended, however it ended: the finish is
		// the node's frozen result, its diagnosis added when it gave one
		diag := ""
		if o.err == nil && o.noFinish == "" && o.stopped == nil && o.handBack == nil && !o.budgetSpent {
			diag = diagnosisOf(o.finish)
		}
		if diag == "" {
			r.logf("nodev1: lease %s: the red's diagnosis gave none (%v); the result finishes as the node made it", b.LeaseID, cmpOr(o.noFinish, fmt.Sprint(o.err)))
		}
		o.err, o.noFinish, o.stopped, o.handBack, o.budgetSpent = nil, "", nil, nil, false
		if o.finish, o.err = finishFor(b.FinishSchema, withDiagnosis(frozen.finish, diag)); o.err == nil {
			o.finish = r.finalPin(ctx, b, grant, pusher, workspace, o.finish)
			o.finish = withCoverage(o.finish, clock.coverage.get())
		}
	}
	return o
}

// openProxy serves the brief's servers on a sessionproxy of the lease's
// own — one per lease, a unix socket in a short directory of the lease's
// own (leaseSocketDir) — and answers the session's MCP config (each
// server a `mesh mcp-relay --socket` entry naming it) and the socket.
// Each product server is reached on the lease's mesh-session token with
// a DPoP proof signed for the server's own URL; the node's own tools,
// when the kind names any, are served in process at NodeToolsServer; the
// grant, when there is one, serves the proxy's /git/ route; with sl, the
// product servers serve only the kind's tools (slots.go); and when the
// brief's access names vendor APIs, the proxy's /latchkey/<vendor>/
// route reaches Latchkey's proxy on the session token (wave 2.7). It
// answers only once the socket does (waitListening).
func (r *Runtime) openProxy(ctx context.Context, b *meshapi.Brief, tokens *sessionTokens, grant *gitrelay.Grant, tools []mcptool.Tool, observe func(string, []byte, []byte), account *sessionAccount, sl *slots, ic *interception, tainted func() bool) (map[string]any, string, func(), error) {
	ups := map[string]sessionproxy.Upstream{}
	for _, s := range b.Servers {
		if s.Name == "" || s.URL == "" {
			return nil, "", nil, fmt.Errorf("the brief names a server without a name or url: %+v", s)
		}
		if s.Name == NodeToolsServer {
			return nil, "", nil, fmt.Errorf("the brief names a server %q, the node's own tools' name", s.Name)
		}
		if !mcpAllowed(b, s.Name) {
			r.logf("nodev1: lease %s: the kind's egress names no MCP of %s; server %s is not served", b.LeaseID, b.Product, s.Name)
			continue
		}
		ups[s.Name] = sessionproxy.Product{URL: s.URL, Bearer: tokens.Token, Key: tokens.Key()}
	}
	if len(tools) > 0 {
		ups[NodeToolsServer] = sessionproxy.InProcess{Handler: &mcptool.Handler{Name: NodeToolsServer, Tools: tools}}
	}
	// the kind's filled tool slots, each through Latchkey's proxy for its
	// binding (slots.go)
	if sl.hasConnections() {
		if tokens == nil {
			return nil, "", nil, errors.New("the lease's tool slots need its Latchkey session")
		}
		iss, err := tokens.issuer()
		if err != nil {
			return nil, "", nil, err
		}
		for name, u := range sl.connectionUpstreams(iss, tokens.Token, tokens.Key()) {
			ups[name] = u
		}
	}
	sockDir, err := r.leaseSocketDir(b.LeaseID)
	if err != nil {
		return nil, "", nil, err
	}
	sock := filepath.Join(sockDir, leaseSocketName)
	p := sessionproxy.New(ups)
	p.Logf = r.Logf
	p.Observe = observe
	p.EgressRefused = r.egressReporter(b.LeaseID)
	// the lease's injected values are canaries on its MCP and vendor
	// API calls, and redacted from their answers (canary.go)
	p.Canary = r.injectedOf(b.LeaseID).canary()
	// the kind's registry, on the lease's session token (registry.go)
	p.Registry = r.registryRelay(b, tokens, nil)
	// the kind's product tools alone, under its descriptions (slots.go)
	if sl != nil {
		p.Tools, sl.proxy = sl.filter(), p
	}
	// the kind's egress: the relay is the session's only exit (egress.go)
	tunnel := r.egressTunnel(b, ic, tainted)
	if tunnel != nil {
		// the harness always reaches the lease's model through the relay:
		// every job is harnessed, so egress.model never closes the route
		// the session's own harness runs on (a model provider's host is
		// reached directly only when egress.hosts names it)
		p.Egress = tunnel
		r.logf("nodev1: lease %s: egress %s", b.LeaseID, egressLine(b.Egress))
	}
	closeAll := func() {
		p.Close()
		if tunnel != nil {
			tunnel.Close()
		}
	}
	if grant != nil {
		p.Git = grant
	}
	if rules := apiRules(b); len(rules) > 0 && tokens != nil {
		iss, err := tokens.issuer()
		if err != nil {
			os.RemoveAll(sockDir)
			return nil, "", nil, err
		}
		p.Latchkey = &sessionproxy.Latchkey{
			URL: iss, Token: tokens.Token, Key: tokens.Key(),
			Allow: apiAllows(rules),
			Audit: func(c sessionproxy.APICall) { r.auditAPI(b.LeaseID, c) },
		}
	}
	// the lease's model account, held here and never by the session
	// (modelrelay.go)
	models := r.ModelUpstreams
	if models == nil {
		models = modelUpstreams()
	}
	if err := account.serve(p, models, r.logf, b.LeaseID); err != nil {
		closeAll()
		os.RemoveAll(sockDir)
		return nil, "", nil, err
	}
	if err := p.Listen(sock); err != nil {
		closeAll()
		os.RemoveAll(sockDir)
		return nil, "", nil, err
	}
	if err := waitListening(ctx, sock, socketReadyWait); err != nil {
		closeAll()
		os.RemoveAll(sockDir)
		return nil, "", nil, err
	}
	servers := map[string]any{}
	for name := range ups {
		servers[name] = harness.ProxyRelay(r.MeshBinary, sock, name)
	}
	return servers, sock, func() { closeAll(); os.RemoveAll(sockDir) }, nil
}

// renew extends the lease every renew_every_s until ctx ends. Mesh
// saying the lease is gone cancels the lease's work; a renewal that
// cannot reach Mesh is tried again until the lease's own expiry passes,
// which cancels it too.
//
// Each tick also renews the lease's room in the scheduler, when it
// holds one: a room that lapsed (the renewals stalled past its TTL) is
// taken again, and logged, since the lease runs on whatever it holds.
func (r *Runtime) renew(ctx context.Context, lease *meshapi.Lease, cancel context.CancelCauseFunc, room *scheduler.Lease) {
	every := time.Duration(lease.RenewEveryS) * time.Second
	if every <= 0 {
		every = 30 * time.Second
	}
	expires := lease.ExpiresAt
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		if room != nil && !room.Renew() {
			r.logf("nodev1: lease %s: its room in the scheduler lapsed; the node counts it again", lease.LeaseID)
			if again, err := r.Scheduler.TryTake(room.Ask()); err == nil {
				defer again.Release()
				room = again
			} else {
				r.logf("nodev1: lease %s runs past the scheduler: %v", lease.LeaseID, err)
				room = nil
			}
		}
		resp, err := r.renewLease(ctx, lease.LeaseID)
		switch {
		case err == nil:
			expires = resp.ExpiresAt
			if resp.RenewEveryS > 0 && time.Duration(resp.RenewEveryS)*time.Second != every {
				every = time.Duration(resp.RenewEveryS) * time.Second
				t.Reset(every)
			}
		case meshapi.LeaseGone(err):
			r.logf("nodev1: lease %s: %v", lease.LeaseID, err)
			cancel(errLeaseGone)
			return
		case ctx.Err() != nil:
			return
		default:
			r.logf("nodev1: renewing lease %s: %v", lease.LeaseID, err)
			if !expires.IsZero() && time.Now().After(expires) {
				cancel(errLeaseGone)
				return
			}
		}
	}
}

// report tells Mesh how the lease ended: usage then finish on success; a
// hand-back with its cause when the session could not run or the node
// is ending; nothing when the lease is no longer the node's.
//
// A lease that failed after an irreversible write (landedWrites) is not
// handed back cannot_run, which says the job never started and has Mesh
// offer it to run again from scratch: it fails with cause
// infrastructure, a reason naming every write, and a log line that says
// so. Mesh counts infrastructure as a hand-back too (Mesh v1 spec, "Job
// and Lease"): the job keeps its place, the kind breaker hears a node
// fault rather than a red verdict, and max_handbacks still bounds it. A
// work failure would end the job instead, but would charge the work
// with the node's fault. What makes the retry safe is that it builds on
// the writes: Mesh records the lease's pushes from its AccessRecords,
// and the next lease's checkout starts from the most recent of them (the
// brief's pushed; checkout).
func (r *Runtime) report(id string, b *meshapi.Brief, o outcome) (end actor.End) {
	defer func() { r.recordAskEnd(b, end) }()
	writes := landedWrites(o.access)
	switch {
	case errors.Is(o.cause, errLeaseGone):
		r.logf("nodev1: lease %s ended without a report: %v", id, o.cause)
		return actor.End{Report: actor.ReportNone, Reason: o.cause.Error()}
	case o.notNeeded != "":
		// a precondition of the job no longer held before its work
		// started: the job ends no_longer_needed, which is neither a
		// hand-back nor a failure, whatever else was happening to the
		// node (needed.go; ADR-052)
		r.postAccess(id, o.access)
		r.noLongerNeeded(id, o.notNeeded)
		return actor.End{Report: actor.ReportNoLongerNeeded, Reason: o.notNeeded}
	case errors.Is(o.cause, errNodeUpdate):
		r.postAccess(id, o.access)
		r.postUsage(id, o)
		reason := afterWrites(r.cancelReason(id), writes)
		r.handBack(id, meshapi.CauseNodeUpdate, reason, o.result.SessionID)
		return actor.End{Report: actor.ReportHandBack, Cause: meshapi.CauseNodeUpdate, Reason: reason}
	case errors.Is(o.cause, errStalled):
		r.postAccess(id, o.access)
		r.postUsage(id, o)
		reason := afterWrites(r.cancelReason(id), writes)
		r.handBack(id, meshapi.CauseStalled, reason, o.result.SessionID)
		return actor.End{Report: actor.ReportHandBack, Cause: meshapi.CauseStalled, Reason: reason}
	case errors.Is(o.cause, errCancelled):
		r.postAccess(id, o.access)
		r.postUsage(id, o)
		reason := afterWrites(r.cancelReason(id), writes)
		r.handBack(id, meshapi.CauseCancelled, reason, o.result.SessionID)
		return actor.End{Report: actor.ReportHandBack, Cause: meshapi.CauseCancelled, Reason: reason}
	case o.nodeEnding:
		r.postAccess(id, o.access)
		r.postUsage(id, o)
		reason := afterWrites("the node stopped while the session ran", writes)
		r.handBack(id, meshapi.CauseNodeRestart, reason, o.result.SessionID)
		return actor.End{Report: actor.ReportHandBack, Cause: meshapi.CauseNodeRestart, Reason: reason}
	case infrastructureCause(o.cause) != "":
		// a node tool's runner failed under the session (causes.go)
		r.postAccess(id, o.access)
		r.postUsage(id, o)
		cause, reason := infrastructureCause(o.cause), afterWrites(o.cause.Error(), writes)
		r.logf("nodev1: lease %s: %s", id, reason)
		r.handBack(id, cause, reason, o.result.SessionID)
		return actor.End{Report: actor.ReportHandBack, Cause: cause, Reason: reason}
	}
	// an injected value seen where it must not go fails the job
	// credential_exposed, the ref and host in the reason (canary.go)
	if o.exposed != nil {
		r.postAccess(id, o.access)
		r.postUsage(id, o)
		r.reportExposed(id, o.exposed)
		reason := afterWrites(o.exposed.Error(), writes)
		cause := r.failExposed(id, reason)
		return actor.End{Report: actor.ReportFail, Cause: cause, Reason: reason}
	}
	// a stop rule's end fails the job, the rule named first in the
	// reason (projectmesh-io/api adr-001-amendment-learnings-and-
	// transcripts.md)
	if o.stopped != nil {
		r.postAccess(id, o.access)
		r.postUsage(id, o)
		reason := afterWrites(o.stopped.fired.Reason(), writes)
		r.fail(id, meshapi.CauseStoppedByRule, reason)
		return actor.End{Report: actor.ReportFail, Cause: meshapi.CauseStoppedByRule, Reason: reason}
	}
	// the job's model account refused by its vendor is the account's
	// fault: handed back account_refused, which Mesh does not count, and
	// the job is offered again on another account (accountrefused.go),
	// writes or not, since the next lease builds on what was pushed
	if refused := o.accountRefused(); refused != nil {
		r.postAccess(id, o.access)
		r.postUsage(id, o)
		reason := afterWrites(refused.Error(), writes)
		cause := r.handBackRefused(id, refused, reason, o.result.SessionID)
		return actor.End{Report: actor.ReportHandBack, Cause: cause, Reason: reason}
	}
	// a thread quiet for its park_after hands back parked, keeping its
	// session for the next turn (projectmesh-io/api ADR 001, Threads)
	if o.parked && o.err == nil && o.cause == nil {
		r.postAccess(id, o.access)
		r.postUsage(id, o)
		reason := "the thread was quiet for its park_after"
		r.handBack(id, meshapi.CauseParked, reason, o.result.SessionID)
		return actor.End{Report: actor.ReportHandBack, Cause: meshapi.CauseParked, Reason: reason}
	}
	// the lease's egress process dying on its own is the node's condition
	// too, never the work's (ADR-051 decision 3): handed back pod_killed —
	// Mesh's cause for a lease's process killed under it, which it counts
	// as the node's, not the work's — the egress process named in the
	// reason, writes or not (ADR-044 amendment, 2026-11-16)
	if why, ok := egressDied(o); ok && r.Actors {
		r.postAccess(id, o.access)
		r.postUsage(id, o)
		reason := afterWrites(why, writes)
		r.logf("nodev1: lease %s: %s", id, reason)
		r.handBack(id, meshapi.CausePodKilled, reason, o.result.SessionID)
		return actor.End{Report: actor.ReportHandBack, Cause: meshapi.CausePodKilled, Reason: reason}
	}
	// a job actor's session, its pod or a run_suite step killed from
	// outside is the node's condition, never the work's (ADR-044): handed
	// back pod_killed with the exit code it was killed with (mesh-specs
	// gap 14), writes or not, since the next lease builds on what was
	// pushed
	if why, code, ok := podKilled(o); ok && r.Actors {
		r.postAccess(id, o.access)
		r.postUsage(id, o)
		reason := afterWrites(why, writes)
		r.logf("nodev1: lease %s: %s", id, reason)
		r.handBackExit(id, meshapi.CausePodKilled, reason, o.result.SessionID, code)
		return actor.End{Report: actor.ReportHandBack, Cause: meshapi.CausePodKilled, Reason: reason}
	}
	// a session that gave the job back with the node's hand_back tool is
	// handed back with the cause it claimed, however its session then
	// exited (projectmesh-io/api ADR 001 amendment, node tools); a
	// cannot_run after an irreversible write fails infrastructure, as the
	// node's own would below
	if hb := o.handBack; hb != nil {
		r.postAccess(id, o.access)
		r.postUsage(id, o)
		reason := afterWrites(hb.Reason, writes)
		if hb.Cause == meshapi.CauseCannotRun && len(writes) > 0 {
			r.logf("nodev1: lease %s: the session handed back cannot_run AFTER IRREVERSIBLE WRITES (%s)", id, strings.Join(writes, "; "))
			r.fail(id, meshapi.CauseInfrastructure, reason)
			return actor.End{Report: actor.ReportFail, Cause: meshapi.CauseInfrastructure, Reason: reason}
		}
		r.logf("nodev1: lease %s: the session handed the job back (%s): %s", id, hb.Cause, clip(hb.Reason, 200))
		r.handBack(id, hb.Cause, reason, o.result.SessionID)
		return actor.End{Report: actor.ReportHandBack, Cause: hb.Cause, Reason: reason}
	}
	ctx, cancel := context.WithTimeout(context.Background(), reportTimeout)
	defer cancel()
	r.postAccess(id, o.access)
	r.postUsage(id, o)
	if o.err != nil && len(writes) > 0 {
		r.logf("nodev1: lease %s failed AFTER IRREVERSIBLE WRITES (%s): %v", id, strings.Join(writes, "; "), o.err)
		reason := afterWrites(o.err.Error(), writes)
		r.fail(id, meshapi.CauseInfrastructure, reason)
		return actor.End{Report: actor.ReportFail, Cause: meshapi.CauseInfrastructure, Reason: reason}
	}
	if o.err != nil {
		// a credential not minted or a node tool not served before the
		// session started says so (causes.go); anything else could not run
		cause := cmp.Or(infrastructureCause(o.err), meshapi.CauseCannotRun)
		r.handBack(id, cause, o.err.Error(), o.result.SessionID)
		return actor.End{Report: actor.ReportHandBack, Cause: cause, Reason: o.err.Error()}
	}
	if o.noFinish != "" {
		r.logf("nodev1: lease %s: no finish: %s", id, o.noFinish)
		r.fail(id, meshapi.CauseNoFinish, o.noFinish)
		return actor.End{Report: actor.ReportFail, Cause: meshapi.CauseNoFinish, Reason: o.noFinish}
	}
	result := o.finish
	if result == nil {
		result, _ = json.Marshal(map[string]string{"text": clip(o.result.Text, 16<<10)})
	}
	result = withinBodyLimit(result, func(format string, args ...any) { r.logf("nodev1: lease %s: "+format, append([]any{id}, args...)...) })
	req := meshapi.FinishRequest{
		Result: result, SessionRef: o.result.SessionID, Evidence: o.evidence,
		Harness: cmp.Or(o.harness, "claude-code"), HarnessVersion: o.harnessVersion, Model: o.model,
		Route: o.route, MeshCLIVersion: r.Node.Version, ImageDigest: r.imageDigestOf(ctx), Tools: b.NodeTools,
		Generation: b.LeaseN,
	}
	st, err := r.API.Finish(ctx, id, req)
	switch {
	case meshapi.GenerationRefused(err):
		r.logf("nodev1: lease %s: finish refused: generation %d is no longer the lease's; not retried", id, b.LeaseN)
		return actor.End{Report: actor.ReportFinish, Reason: err.Error()}
	case meshapi.LeaseGone(err):
		r.logf("nodev1: lease %s: finish: %v", id, err)
		return actor.End{Report: actor.ReportFinish, Reason: err.Error()}
	case err != nil:
		st, err = r.keepFinishing(id, b, req, err)
		if err != nil {
			r.logf("nodev1: lease %s: finish: %v; not retried", id, err)
			return actor.End{Report: actor.ReportFinish, Reason: err.Error()}
		}
	}
	r.logf("nodev1: lease %s finished; job %s is %s", id, st.JobID, st.Status)
	return actor.End{Report: actor.ReportFinish}
}

// keepFinishing retries a Finish Mesh refused for a reason other than a
// stale generation or the lease being gone — most often a 400 naming a
// field Mesh's own schema does not know yet, the node ahead of a Mesh
// deploy. It holds the lease (the caller, report, is still running, so
// nothing releases it) and gates b.Kind from a new take
// (setFinishGate/clearFinishGate) until Mesh accepts the same request,
// retrying every finishRetryEvery with no deadline of its own: losing
// the session's one result would be worse than a node that looks stuck.
// Exactly one Tripline event fires for the whole refused episode,
// naming the refused field (when Mesh named one) and this node, never
// once an attempt. A retry that comes back with a stale generation or
// the lease gone stops retrying at once, same as the first attempt
// would have.
//
// By the time keepFinishing starts, the lease's own renew goroutine has
// already stopped (runLease/runActor cancel it and wait for it before
// calling report): with no renewal, Mesh's own lease TTL would lapse
// during exactly the unbounded outage this loop is built to survive,
// and a later retry would come back lease-gone or generation-refused —
// losing the result anyway. So each tick renews the lease with Mesh
// alongside its Finish retry, keeping it live at Mesh for as long as
// this loop holds it; a renewal that says the lease is gone ends the
// loop the same way a Finish saying so would.
func (r *Runtime) keepFinishing(id string, b *meshapi.Brief, req meshapi.FinishRequest, err error) (*meshapi.JobState, error) {
	reason := fmt.Sprintf("lease %s: finish refused: %v", id, err)
	if field, ok := meshapi.RefusedField(err); ok {
		reason = fmt.Sprintf("lease %s: finish refused an unknown field %q", id, field)
	}
	r.setFinishGate(b.Kind, reason)
	defer r.clearFinishGate(b.Kind)
	if r.Tripline != nil {
		r.Tripline.Report(tripline.FinishRefused, err, tripline.Fields{ItemID: b.JobID})
		r.Tripline.Flush(5 * time.Second)
	}
	t := time.NewTicker(r.finishRetryEvery())
	defer t.Stop()
	for {
		<-t.C
		rctx, rcancel := context.WithTimeout(context.Background(), reportTimeout)
		_, rerr := r.renewLease(rctx, id)
		rcancel()
		if meshapi.LeaseGone(rerr) {
			r.logf("nodev1: lease %s: finish retry: renewing while refused: %v", id, rerr)
			return nil, rerr
		}
		if rerr != nil {
			r.logf("nodev1: lease %s: finish retry: renewing while refused: %v", id, rerr)
		}
		ctx, cancel := context.WithTimeout(context.Background(), reportTimeout)
		st, err := r.API.Finish(ctx, id, req)
		cancel()
		switch {
		case err == nil:
			r.logf("nodev1: lease %s: finish retried; no longer refused", id)
			return st, nil
		case meshapi.GenerationRefused(err), meshapi.LeaseGone(err):
			return st, err
		default:
			r.logf("nodev1: lease %s: finish retry: %v", id, err)
		}
	}
}

// finishGateReason is "" when kind may take a new lease, else why a
// held lease's Finish is refused and not yet retried successfully
// (keepFinishing, above).
func (r *Runtime) finishGateReason(kind string) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.finishGates[kind]
}

// setFinishGate keeps kind from taking a new lease while reason stands.
func (r *Runtime) setFinishGate(kind, reason string) {
	r.mu.Lock()
	if r.finishGates == nil {
		r.finishGates = map[string]string{}
	}
	r.finishGates[kind] = reason
	r.mu.Unlock()
	r.logf("nodev1: %s; taking no new lease of this kind until it is retried", reason)
}

// clearFinishGate lifts kind's gate once keepFinishing's retry succeeds.
func (r *Runtime) clearFinishGate(kind string) {
	r.mu.Lock()
	delete(r.finishGates, kind)
	r.mu.Unlock()
	r.logf("nodev1: kind %s: finish no longer refused; taking new leases of it again", kind)
}

// postAccess posts the relay's AccessRecords of the lease to Mesh.
func (r *Runtime) postAccess(id string, records []meshapi.AccessRecord) {
	if len(records) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), reportTimeout)
	defer cancel()
	// Mesh takes at most MaxAccessPost records a post: a lease whose
	// relay signed every request of an npm ci has thousands
	for len(records) > 0 {
		n := min(len(records), meshapi.MaxAccessPost)
		if err := r.API.Access(ctx, id, records[:n]); err != nil {
			r.logf("nodev1: lease %s: access records: %v", id, err)
			return
		}
		records = records[n:]
	}
}

// postUsage reports what the lease's session spent, when it spent
// anything: the lease's whole usage so far, which replaces any earlier
// report at Mesh. A hand-back's spend is the job's too.
func (r *Runtime) postUsage(id string, o outcome) {
	u := usageOf(o)
	if u == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), reportTimeout)
	defer cancel()
	if r.noProvider.Load() {
		u.Provider = ""
	}
	err := r.API.Usage(ctx, id, *u)
	if u.Provider != "" && providerRefused(err) {
		// a Mesh that does not take provider yet refuses the field
		// (its strict decoding): the report goes again without it, and
		// the node leaves it out from now on, so no usage is lost
		r.noProvider.Store(true)
		r.logf("nodev1: lease %s: Mesh does not take a usage report's provider yet; reporting without it", id)
		u.Provider = ""
		err = r.API.Usage(ctx, id, *u)
	}
	if err != nil {
		r.logf("nodev1: lease %s: usage: %v", id, err)
	}
}

// imageDigestOf is the digest of the image a sandboxed lease's session
// ran on (`--sandbox`, Pods.Config.Image), for the finish's image_digest:
// "" for a lease that ran unsandboxed, else the real podman inspect
// (sandbox.ImageDigest) or ImageDigestOf when a test set one, its answer
// cached per image so a lease's finish does not wait on a fresh podman
// exec; a failed inspect is "" and asked again next time.
func (r *Runtime) imageDigestOf(ctx context.Context) string {
	if r.Pods == nil || r.Pods.Config.Image == "" {
		return ""
	}
	ref := r.Pods.Config.Image
	r.mu.Lock()
	if r.digestRef == ref {
		d := r.digest
		r.mu.Unlock()
		return d
	}
	r.mu.Unlock()
	probe := r.ImageDigestOf
	if probe == nil {
		probe = func(ctx context.Context, ref string) (string, error) {
			return sandbox.ImageDigest(ctx, sandbox.ExecRunner, ref)
		}
	}
	d, err := probe(ctx, ref)
	if err != nil {
		r.logf("nodev1: image digest: %v", err)
		return ""
	}
	r.mu.Lock()
	r.digestRef, r.digest = ref, d
	r.mu.Unlock()
	return d
}

// providerRefused is whether err is Mesh refusing a usage report's
// provider field as one it does not know.
func providerRefused(err error) bool {
	field, ok := meshapi.RefusedField(err)
	return ok && field == "provider"
}

// fail reports the lease failed with cause: work ends the job, any
// other cause Mesh takes as a hand-back.
func (r *Runtime) fail(id, cause, reason string) {
	ctx, cancel := context.WithTimeout(context.Background(), reportTimeout)
	defer cancel()
	st, err := r.API.Fail(ctx, id, meshapi.FailRequest{Cause: cause, Reason: clip(r.redact(reason), maxReason)})
	if err != nil && meshapi.LeaseGone(err) {
		r.logf("nodev1: lease %s was no longer the node's to fail (%s)", id, cause)
		return
	}
	if err != nil {
		r.logf("nodev1: lease %s: fail (%s): %v", id, cause, err)
		return
	}
	r.logf("nodev1: lease %s failed (%s); job %s is %s", id, cause, st.JobID, st.Status)
}

func (r *Runtime) handBack(id, cause, reason, sessionRef string) {
	r.handBackExit(id, cause, reason, sessionRef, 0)
}

// handBackExit is handBack carrying the exit code (137, 143) the
// session, its pod or a step was killed with; 0 is none. Not every
// hand-back path logs its reason before calling this (a cause the
// code does not otherwise classify, like cannot_run found while
// preparing the lease, names it nowhere else): the success line below
// always carries it, so the node's own log never has a hand-back with
// no reason to show for it.
func (r *Runtime) handBackExit(id, cause, reason, sessionRef string, exitCode int) {
	ctx, cancel := context.WithTimeout(context.Background(), reportTimeout)
	defer cancel()
	clipped := clip(r.redact(reason), maxReason)
	cause = meshapi.MeshCause(cause)
	st, err := r.API.HandBack(ctx, id, meshapi.HandBackRequest{Cause: cause, Reason: clipped, SessionRef: sessionRef, ExitCode: exitCode})
	if err != nil && meshapi.LeaseGone(err) {
		r.logf("nodev1: lease %s was no longer the node's to hand back (%s)", id, cause)
		return
	}
	if err != nil {
		r.logf("nodev1: lease %s: hand-back (%s): %v", id, cause, err)
		return
	}
	r.logf("nodev1: lease %s handed back (%s): %s; job %s is %s", id, cause, clip(clipped, 200), st.JobID, st.Status)
}

// usageOf is what the session spent — summed, by model, and the
// escalations it took — in Mesh's JobUsage shape (projectmesh-io/api
// contracts/v1/lease-usage.json); nil when it reported nothing. A
// streaming session names its spend by model; a session that did not
// (an older CLI) has one model's. Input tokens count the cached ones
// too. The list cost is the CLI's; the actual cost is the list cost on
// an api-key account and nothing on a subscription or the node's own
// login.
func usageOf(o outcome) *meshapi.UsageRequest {
	res := o.result
	c := o.counts
	if res.Usage == nil && res.CostUSD == 0 && len(res.Models) == 0 && len(o.escalations) == 0 &&
		c.ToolCalls == 0 && len(c.Tools) == 0 && len(c.StopRules) == 0 && c.Transcript == nil {
		return nil
	}
	apiKey := o.account.apiKey()
	actual := func(list int64) int64 {
		if apiKey {
			return list
		}
		return 0
	}
	u := &meshapi.UsageRequest{
		Harness: o.harness, Provider: o.provider, Model: o.model, AccountRef: o.account.ref(),
		Turns: int64(res.Turns), DurationMS: res.Duration.Milliseconds(),
		Models: []meshapi.ModelUsage{}, Escalations: o.escalations, Counts: o.counts,
	}
	if u.Harness == "" {
		u.Harness = "claude-code"
	}
	if u.Provider == "" {
		u.Provider = providerOf(o.account, u.Harness)
	}
	if u.Escalations == nil {
		u.Escalations = []meshapi.Escalation{}
	}
	if len(res.Models) > 0 {
		names := make([]string, 0, len(res.Models))
		for name := range res.Models {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			m := res.Models[name]
			list := cents(m.CostUSD)
			u.Models = append(u.Models, meshapi.ModelUsage{
				Model:            name,
				TokensInput:      m.InputTokens + m.CacheReadInputTokens + m.CacheCreationInputTokens,
				TokensOutput:     m.OutputTokens,
				TokensCacheRead:  m.CacheReadInputTokens,
				TokensCacheWrite: m.CacheCreationInputTokens,
				CostListCents:    list,
				CostActualCents:  actual(list),
				Turns:            int64(res.ModelTurns[name]),
			})
		}
	} else if r := res.Usage; r != nil || res.CostUSD > 0 {
		m := meshapi.ModelUsage{CostListCents: cents(res.CostUSD), Turns: int64(res.Turns)}
		if r != nil {
			m.Model = r.Model
			m.TokensInput, m.TokensCacheRead, m.TokensCacheWrite = r.InputTokens, r.CachedInputTokens, r.CacheWriteInputTokens
			m.TokensOutput = r.OutputTokens
		}
		m.CostActualCents = actual(m.CostListCents)
		if m.Model == "" {
			m.Model = cmp.Or(o.model, "unknown")
		}
		u.Models = []meshapi.ModelUsage{m}
	}
	for _, m := range u.Models {
		u.TokensInput += m.TokensInput
		u.TokensOutput += m.TokensOutput
		u.TokensCacheRead += m.TokensCacheRead
		u.TokensCacheWrite += m.TokensCacheWrite
		u.CostListCents += m.CostListCents
		u.CostActualCents += m.CostActualCents
	}
	if u.Model == "" && len(u.Models) == 1 {
		u.Model = u.Models[0].Model
	}
	return u
}

// cents is a dollar amount in whole cents, rounded.
func cents(usd float64) int64 {
	return int64(math.Round(usd * 100))
}

// taken are the escalations the session took, leaving those it refused.
func taken(steps []meshapi.Escalation) []meshapi.Escalation {
	var out []meshapi.Escalation
	for _, e := range steps {
		if e.Failed == "" {
			out = append(out, e)
		}
	}
	return out
}

func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}

// mintFailedCheckout is a checkout that failed because its git token was
// not minted: the mint's error leads, git's after it, so a reason
// clipped to maxReason still says why the token was not minted.
func mintFailedCheckout(repo string, mintErr, gitErr error) error {
	return fmt.Errorf("checking out %s: its git token was not minted: %v; git: %w", repo, mintErr, gitErr)
}
