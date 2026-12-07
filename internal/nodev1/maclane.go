package nodev1

import (
	"fmt"
	"os"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"

	"projectmesh.io/mesh-cli/internal/meshapi"
)

// The macOS native lane (ADR-021 "The macOS native lane"; goal
// a-mac-node-builds-ios-and-android-apps, item 2): a Mac mini has no
// rootless Podman (adr-007's darwin amendment, item 1 of this goal), so
// `mesh node run --mac-lane` opens each lease's pod on the darwin
// Runtime instead (internal/sandbox/darwin.go, wired in
// internal/commands/noderun.go's nodeRunMacLanePods): a lease's own
// short-lived macOS user, made and deleted with dscl and confined by a
// sandbox-exec profile, in place of Podman's rootless pod — narrower
// isolation, on purpose, per adr-007's darwin amendment. node.yaml's
// `v1.mac_lane.trusted_kinds` narrows which kinds this node ever claims
// onto it: a lease of a kind the list does not name is refused
// cannot_run before its lease directory or pod is made (the node has no
// other sandboxed fallback to run it in instead), naming that the kind
// is not a trusted build kind for the macOS lane. MacLane off, the gate
// never runs and every kind is unaffected by it.

// DefaultMacLaneTrustedKinds is MacLaneTrustedKinds with no
// v1.mac_lane.trusted_kinds configured: the mobile build kind ADR-021
// names (an iOS or Android build needing Xcode or the host's own
// toolchain directly).
var DefaultMacLaneTrustedKinds = []string{"mobile_build"}

type nodeYAMLMacLane struct {
	V1 struct {
		MacLane *struct {
			TrustedKinds []string `yaml:"trusted_kinds"`
		} `yaml:"mac_lane"`
	} `yaml:"v1"`
}

// ReadMacLaneTrustedKinds is node.yaml's v1.mac_lane.trusted_kinds:
// DefaultMacLaneTrustedKinds with no file, no v1.mac_lane block, or an
// empty list.
func ReadMacLaneTrustedKinds(path string) ([]string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return DefaultMacLaneTrustedKinds, nil
		}
		return nil, err
	}
	var cfg nodeYAMLMacLane
	if err := yaml.Unmarshal(b, &cfg); err != nil {
		return nil, fmt.Errorf("node.yaml: %w", err)
	}
	if cfg.V1.MacLane == nil || len(cfg.V1.MacLane.TrustedKinds) == 0 {
		return DefaultMacLaneTrustedKinds, nil
	}
	return cfg.V1.MacLane.TrustedKinds, nil
}

// macLaneTrustedKinds are the kinds MacLane admits now: MacLaneTrustedKinds
// as configured, else DefaultMacLaneTrustedKinds.
func (r *Runtime) macLaneTrustedKinds() []string {
	if len(r.MacLaneTrustedKinds) > 0 {
		return r.MacLaneTrustedKinds
	}
	return DefaultMacLaneTrustedKinds
}

// macLaneError is a lease the macOS native lane will not run: its kind
// is not one of the lane's trusted kinds.
type macLaneError struct {
	kind    string
	trusted []string
}

func (e *macLaneError) Error() string {
	return fmt.Sprintf("%s is not a trusted build kind for the macOS lane (trusted: %s)", e.kind, strings.Join(e.trusted, ", "))
}

// macLaneRefusal is the lease refused before its lease directory or pod
// is made: MacLane is on and b.Kind, short, is not one of
// macLaneTrustedKinds. nil when MacLane is off, or the kind is trusted.
func (r *Runtime) macLaneRefusal(b *meshapi.Brief) error {
	if !r.MacLane {
		return nil
	}
	trusted := r.macLaneTrustedKinds()
	if slices.Contains(trusted, shortKind(b.Kind)) {
		return nil
	}
	return &macLaneError{kind: shortKind(b.Kind), trusted: trusted}
}
