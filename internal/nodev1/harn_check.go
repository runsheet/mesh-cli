package nodev1

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"projectmesh.io/mesh-cli/internal/mcptool"
)

// Harn's check-runner bridge: a harn job has no session, so the node
// drives run_suite itself, exactly as a no-session validate lease does
// (validatelease.go's validateByMachine, ADR-044 amendment
// 2026-11-25) — rs is the lease's own run_suite tool (nodeTools' built
// for the kind), called directly, in process, never over a socket or a
// subprocess of its own. Every step run_suite runs for it still runs
// inside the lease's pod, as any run_suite call's do (podsuites.go);
// nothing here runs as the node. There is no key to hold here at all:
// the Signer and the signing token that make run_suite's own evidence
// live in the node's Runtime alone (tools.go's recorderFor), never
// reached from this file, which sees only rs — a plain
// mcptool.Tool.Call closure — and answers harn's own check-runner JSON
// back.

// HarnCheck is one check harn's check-runner names: its own name, and
// the suite (validate.yml's) it runs. A name run_suite does not
// declare is refused by run_suite itself and comes back as that
// check's own infra conclusion, never a panic or a silent drop.
type HarnCheck struct {
	Name  string `json:"name"`
	Suite string `json:"suite"`
}

// Harn's own conclusions (its check-runner JSON, never run_suite's own
// wire shape, which this file never lets through unread).
const (
	HarnSuccess = "success"
	HarnFailure = "failure"
	HarnInfra   = "infra"
)

// HarnCheckResult is harn's check-runner JSON for one check: success
// when the check's own code passed, failure when it ran and its own
// code was red, and infra when run_suite could not run the check at
// all, or ran it but broke before any of its code could be judged —
// never the check's own failure. Evidence is run_suite's own evidence
// id for this check's run: a reader checks it against the node's
// Fulcio/Rekor log, or its own key when neither could be reached
// (nodetools.Signer) — never a key of this call's, which holds none.
type HarnCheckResult struct {
	Name       string `json:"name"`
	Conclusion string `json:"conclusion"`
	Evidence   string `json:"evidence,omitempty"`
	Summary    string `json:"summary,omitempty"`
	Error      string `json:"error,omitempty"`
}

// RunHarnChecks runs each of checks through rs (run_suite) and answers
// harn's check-runner JSON for each, in order: two checks naming the
// same suite are two separate run_suite calls, each its own evidence,
// never read as one.
func RunHarnChecks(ctx context.Context, rs mcptool.Tool, checks []HarnCheck) []HarnCheckResult {
	out := make([]HarnCheckResult, len(checks))
	for i, c := range checks {
		out[i] = runHarnCheck(ctx, rs, c)
	}
	return out
}

// harnSuiteAnswer is the part of run_suite's own JSON answer a harn
// check reads: enough to tell the check's own result from the node's.
type harnSuiteAnswer struct {
	Status        string `json:"status"`
	RunID         string `json:"run_id"`
	Exit          int    `json:"exit"`
	Summary       string `json:"summary"`
	OutOfTime     bool   `json:"out_of_time"`
	Error         string `json:"error"`
	EvidenceID    string `json:"evidence_id"`
	EvidenceError string `json:"evidence_error"`
	Tests         []struct {
		Outcome string `json:"outcome"`
	} `json:"tests"`
}

// runHarnCheck runs one check to its own end.
func runHarnCheck(ctx context.Context, rs mcptool.Tool, c HarnCheck) HarnCheckResult {
	args := map[string]any{}
	if c.Suite != "" {
		args["suite"] = c.Suite
	}
	a, err := awaitHarnSuite(ctx, rs, args)
	if err != nil {
		return HarnCheckResult{Name: c.Name, Conclusion: HarnInfra, Error: err.Error(),
			Summary: "run_suite could not run this check: " + err.Error()}
	}
	r := HarnCheckResult{Name: c.Name, Conclusion: harnConclusion(a), Evidence: a.EvidenceID, Summary: a.Summary}
	switch {
	case a.EvidenceError != "":
		// the run itself answered, but the node could not keep its own
		// record of it: no evidence to carry, and never the check's own
		// failure to post one
		r.Conclusion, r.Error = HarnInfra, a.EvidenceError
	case a.Error != "":
		r.Error = a.Error
	}
	return r
}

// awaitHarnSuite is run_suite's own call, polled by run_id while it is
// still going, exactly as a session polling run_suite {run_id} would.
func awaitHarnSuite(ctx context.Context, rs mcptool.Tool, args map[string]any) (harnSuiteAnswer, error) {
	text, err := rs.Call(ctx, args)
	for {
		if err != nil {
			return harnSuiteAnswer{}, fmt.Errorf("run_suite: %w", err)
		}
		var a harnSuiteAnswer
		if jsonErr := json.Unmarshal([]byte(text), &a); jsonErr != nil {
			return harnSuiteAnswer{}, fmt.Errorf("run_suite answered %q: %w", clip(text, 200), jsonErr)
		}
		if a.Status != "running" {
			return a, nil
		}
		if a.RunID == "" {
			return harnSuiteAnswer{}, errors.New("run_suite answered a running run with no run_id")
		}
		if ctx.Err() != nil {
			return harnSuiteAnswer{}, ctx.Err()
		}
		text, err = rs.Call(ctx, map[string]any{"run_id": a.RunID})
	}
}

// harnConclusion is a's own conclusion: a pass is success; a red
// naming a failing or still-running test of its own is failure; a red
// naming neither — out of time, or an answer carrying run_suite's own
// error with no failing test (the same infra signals
// validatelease.go's machineTriage reads for a whole validation) — is
// the node's own failure, infra, never the check's.
func harnConclusion(a harnSuiteAnswer) string {
	if a.Exit == 0 {
		return HarnSuccess
	}
	failing := false
	for _, t := range a.Tests {
		if t.Outcome == "fail" || t.Outcome == "timeout" {
			failing = true
			break
		}
	}
	if a.OutOfTime || (a.Error != "" && !failing) {
		return HarnInfra
	}
	return HarnFailure
}
