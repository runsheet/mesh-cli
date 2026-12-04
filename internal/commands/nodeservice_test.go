package commands

import (
	"strings"
	"testing"

	"projectmesh.io/mesh-cli/internal/node"
)

// runNodeServiceInstallUpToApply runs nodeServiceInstallCmd.RunE far
// enough to build its ServiceSpec -- through the credential gate and
// every local, no-OS step -- and returns it, short-circuiting before
// RunE ever reaches a real service manager (nodeServiceInstallBeforeApply,
// the same seam runNodeRunUpToBuild uses for nodeRunBeforeRun).
func runNodeServiceInstallUpToApply(t *testing.T) (node.ServiceSpec, error) {
	t.Helper()
	var built node.ServiceSpec
	savedHook := nodeServiceInstallBeforeApply
	nodeServiceInstallBeforeApply = func(spec node.ServiceSpec) bool {
		built = spec
		return true
	}
	t.Cleanup(func() { nodeServiceInstallBeforeApply = savedHook })
	err := nodeServiceInstallCmd.RunE(nodeServiceInstallCmd, nil)
	return built, err
}

// A machine that only ever ran `mesh node login` writes node.yaml's
// latchkey/latchkey_client keys alone (node.SaveLatchkey): no Slug,
// Name, NodeID, OrgLogin or Orgs, since only the legacy `mesh node
// register` writes those. `mesh node run` registers on the machine
// credential alone, so `mesh node service install` -- which only
// writes and loads a unit to run `mesh node run` -- must not refuse
// that machine as unregistered.
func TestNodeServiceInstallAcceptsALoginOnlyCredential(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("MESH_TOKEN", "rs_test")

	_, err := runNodeServiceInstallUpToApply(t)
	if err != nil {
		t.Fatalf("install refused a login-only credential: %v", err)
	}
}

// With no credential at all -- no ~/.mesh/token, no MESH_TOKEN -- the
// install still refuses, but on the actual v1 requirement (a machine
// credential), not the legacy v0 registration's.
func TestNodeServiceInstallRefusesWithNoCredential(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("MESH_TOKEN", "")

	_, err := runNodeServiceInstallUpToApply(t)
	if err == nil {
		t.Fatal("expected a refusal with no credential")
	}
	if !strings.Contains(err.Error(), "mesh node login") {
		t.Fatalf("expected the refusal to point at `mesh node login`, got: %v", err)
	}
	if strings.Contains(err.Error(), "mesh node register") {
		t.Fatalf("the refusal must not name the legacy `mesh node register`: %v", err)
	}
}
