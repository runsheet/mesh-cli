package nodev1

import (
	"context"

	"projectmesh.io/mesh-cli/internal/mcptool"
	"projectmesh.io/mesh-cli/internal/scheduler"
)

// Wiring harn's check-runner bridge (harn_check.go) to the node's own
// run_suite CLI (`mesh node run`, internal/nodev1.Runtime): a harn job
// names several checks, each its own run_suite call, and a node that
// runs them with no regard for its own room would let them run over
// its limit together exactly as a validate lease's lanes once did
// before admission (admit.go's "A validation is admitted for every
// lane it runs"). RunHarnChecksAdmitted gives each check the same
// kind of room: a flat ask of the node's scheduler, taken before the
// check's own run_suite call and given back when it ends, so two
// checks — in one call or across two calls sharing the same node —
// never both run past what the node holds; the second simply waits in
// the scheduler's own queue (Scheduler.Take) for the first's room to
// come back.
//
// The bridge's own parity holds: a node with no scheduler at all
// (r.Scheduler nil, as a node run with no --scheduler always is) runs
// every check exactly as RunHarnChecks already did, unadmitted; and an
// admitted check's own run_suite call, its evidence and its conclusion
// are RunHarnChecks' own runHarnCheck, untouched — admission only gates
// when a check's call starts, never what it answers.

// harnCheckCPUs is the flat room one harn check's run_suite call draws
// from the node's scheduler: a harn check names no lane of its own to
// size from the way a validate lease's lanes do (validate.AdmitSizes),
// so every check asks for the same one unit, just enough to keep the
// node from running more checks at once than it has room for.
const harnCheckCPUs = 1.0

// RunHarnChecksAdmitted is RunHarnChecks, each check's own run_suite
// call gated on its own room of r's scheduler first (harnCheckAsk,
// below), waited for exactly as any other holder waits
// (scheduler.Scheduler.Take). r nil, or built with no Scheduler, runs
// every check unadmitted, precisely as RunHarnChecks: nothing changes
// for a caller that never asked for admission at all.
func (r *Runtime) RunHarnChecksAdmitted(ctx context.Context, rs mcptool.Tool, checks []HarnCheck) []HarnCheckResult {
	if r == nil || r.Scheduler == nil {
		return RunHarnChecks(ctx, rs, checks)
	}
	out := make([]HarnCheckResult, len(checks))
	for i, c := range checks {
		out[i] = r.runHarnCheckAdmitted(ctx, rs, c)
	}
	return out
}

// runHarnCheckAdmitted takes c's own room of r.Scheduler, waiting for
// it as long as ctx allows, runs it through runHarnCheck, and gives the
// room back once the check ends. A scheduler that never grants the
// room — ctx done while still waiting — answers the check infra,
// naming why, exactly as a run_suite call the node itself could not
// start does (runHarnCheck's own ErrNoSuiteRunner case).
func (r *Runtime) runHarnCheckAdmitted(ctx context.Context, rs mcptool.Tool, c HarnCheck) HarnCheckResult {
	ask := scheduler.Ask{Owner: "harn-check/" + c.Name, CPUs: harnCheckCPUs}
	lease, err := r.Scheduler.Take(ctx, ask)
	if err != nil {
		return HarnCheckResult{Name: c.Name, Conclusion: HarnInfra, Error: err.Error(),
			Summary: "waiting for the node's own room to run this check: " + err.Error()}
	}
	defer lease.Release()
	return runHarnCheck(ctx, rs, c)
}
