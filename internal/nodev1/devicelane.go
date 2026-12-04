package nodev1

import (
	"context"
	"encoding/json"
	"fmt"

	"projectmesh.io/mesh-cli/internal/meshapi"
	"projectmesh.io/mesh-cli/internal/nodetools"
)

// A device lane's own job kind (goal
// the-app-is-tested-on-an-emulator-lane-and-eas-from-mesh): no model
// drives the emulator, so the node runs the kind's Maestro flows itself,
// exactly as a no-session validate lease runs its own suites
// (validatelease.go's validateByMachine, ADR-044 amendment
// 2026-11-25) — and signs what it found the way every other lease's
// evidence is signed, through the lease's own nodetools.Signer, so the
// result is the node's own signed claim, never a session's. Routing an
// emulator job kind's brief onto a device-lane AgentSpec with its own
// /dev/kvm (adr-007's amendment of 2026-12-04) is a later item's wiring;
// this is the lane's own run, Maestro and the signing alone.

// MaestroFlowResult is one Maestro flow's own outcome.
type MaestroFlowResult struct {
	Flow   string `json:"flow"`
	Passed bool   `json:"passed"`
	Error  string `json:"error,omitempty"`
}

// MaestroReport is every flow a device lane ran, in the order
// MaestroRunner answered them.
type MaestroReport struct {
	Flows []MaestroFlowResult `json:"flows"`
}

// MaestroRunner runs a device lane's own Maestro flows on its emulator
// session, answering their report and the path of the one recording it
// made of the run.
type MaestroRunner func(ctx context.Context, flows []string) (MaestroReport, string, error)

// DeviceLaneResult is a device lane's finish payload: Maestro's own
// report and its recording's reference, exactly as DeviceLane.Run signs
// them.
type DeviceLaneResult struct {
	Report    MaestroReport `json:"report"`
	Recording string        `json:"recording"`
}

// DeviceLane runs a device lane's own Maestro flows and signs the
// result.
type DeviceLane struct {
	// Runner runs the flows; required.
	Runner MaestroRunner
	// Signer signs the result the same way every other lease's evidence
	// is signed: keyless, through the node's Sigstore as the lease's
	// session, when it has one, else by the node's own key.
	Signer *nodetools.Signer
}

// Run runs flows through Runner and signs the finish payload they make
// — Maestro's report and the recording's reference — answering that
// payload and the signed bundle a lease's finish carries as its
// evidence. gating holds the sign out for a Fulcio and Rekor that
// cannot yet be reached (nodetools.SignWait) rather than falling back to
// the node's key at once, exactly as a kind's evidence_required does for
// any other tool's record.
func (d *DeviceLane) Run(ctx context.Context, flows []string, gating bool) (DeviceLaneResult, meshapi.EvidencePost, error) {
	if d.Runner == nil {
		return DeviceLaneResult{}, meshapi.EvidencePost{}, fmt.Errorf("the device lane has no MaestroRunner to run its flows")
	}
	if d.Signer == nil {
		return DeviceLaneResult{}, meshapi.EvidencePost{}, fmt.Errorf("the device lane has no Signer to sign its result")
	}
	report, recording, err := d.Runner(ctx, flows)
	if err != nil {
		return DeviceLaneResult{}, meshapi.EvidencePost{}, fmt.Errorf("running the device lane's Maestro flows: %w", err)
	}
	result := DeviceLaneResult{Report: report, Recording: recording}
	payload, err := json.Marshal(result)
	if err != nil {
		return DeviceLaneResult{}, meshapi.EvidencePost{}, err
	}
	post, err := d.Signer.Sign(ctx, payload, gating)
	if err != nil {
		return DeviceLaneResult{}, meshapi.EvidencePost{}, fmt.Errorf("signing the device lane's result: %w", err)
	}
	return result, post, nil
}
