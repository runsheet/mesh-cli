package commands

import (
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"projectmesh.io/mesh-cli/internal/node"
	"projectmesh.io/mesh-cli/internal/nodev1"
	"projectmesh.io/mesh-cli/internal/sandbox"
)

// runNodeRunUpToBuild runs nodeRunCmd.RunE far enough to build its
// *nodev1.Runtime -- through every local, no-network step up to the
// --sandbox/--relay-sidecar decision -- and returns it, short-circuiting
// before Run ever reaches the (here, fake) network: RunE builds the
// Runtime as a local variable and never otherwise exposes it
// (nodeupgrade_v1_unix_test.go notes the same).
func runNodeRunUpToBuild(t *testing.T) (*nodev1.Runtime, error) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("MESH_TOKEN", "rs_test")

	savedRoot := nodeRunWorkRoot
	nodeRunWorkRoot = filepath.Join(home, "work")
	t.Cleanup(func() { nodeRunWorkRoot = savedRoot })
	savedActors := nodeRunActors
	nodeRunActors = true
	t.Cleanup(func() { nodeRunActors = savedActors })

	savedRT := nodeRunSandboxRuntime
	nodeRunSandboxRuntime = &sandbox.Fake{}
	t.Cleanup(func() { nodeRunSandboxRuntime = savedRT })

	var built *nodev1.Runtime
	savedHook := nodeRunBeforeRun
	nodeRunBeforeRun = func(rt *nodev1.Runtime) bool {
		built = rt
		return true
	}
	t.Cleanup(func() { nodeRunBeforeRun = savedHook })

	err := nodeRunCmd.RunE(nodeRunCmd, nil)
	return built, err
}

// --sandbox with no --relay-sidecar flag defaults the relay to a
// sidecar in the lease's pod: the one shape adoption can pick back up
// across a restart (adopt.go's "its hand-off named no relay sidecar to
// adopt").
func TestNodeRunSandboxDefaultsRelaySidecarOn(t *testing.T) {
	nodeRunCmd.Flags().Lookup("relay-sidecar").Changed = false
	savedSandbox := nodeRunSandbox
	nodeRunSandbox = true
	t.Cleanup(func() { nodeRunSandbox = savedSandbox })
	savedRelay := nodeRunRelaySidecar
	nodeRunRelaySidecar = false
	t.Cleanup(func() { nodeRunRelaySidecar = savedRelay })

	rt, err := runNodeRunUpToBuild(t)
	if err != nil {
		t.Fatalf("mesh node run --sandbox: %v", err)
	}
	if rt == nil {
		t.Fatal("the hook was never called; RunE never reached the --sandbox block")
	}
	if !rt.RelaySidecar {
		t.Fatal("RelaySidecar = false, want true (the default with --sandbox)")
	}
}

// --sandbox --relay-sidecar=false is honoured, never forced on.
func TestNodeRunSandboxRelaySidecarExplicitFalseIsHonoured(t *testing.T) {
	savedSandbox := nodeRunSandbox
	nodeRunSandbox = true
	t.Cleanup(func() { nodeRunSandbox = savedSandbox })
	if err := nodeRunCmd.Flags().Set("relay-sidecar", "false"); err != nil {
		t.Fatal(err)
	}
	savedRelay := nodeRunRelaySidecar
	t.Cleanup(func() {
		nodeRunRelaySidecar = savedRelay
		nodeRunCmd.Flags().Lookup("relay-sidecar").Changed = false
	})

	rt, err := runNodeRunUpToBuild(t)
	if err != nil {
		t.Fatalf("mesh node run --sandbox --relay-sidecar=false: %v", err)
	}
	if rt == nil {
		t.Fatal("the hook was never called; RunE never reached the --sandbox block")
	}
	if rt.RelaySidecar {
		t.Fatal("RelaySidecar = true, want false (explicitly asked for)")
	}
}

// --relay-sidecar with no --sandbox still errors, unchanged.
func TestNodeRunRelaySidecarWithoutSandboxStillErrors(t *testing.T) {
	savedSandbox := nodeRunSandbox
	nodeRunSandbox = false
	t.Cleanup(func() { nodeRunSandbox = savedSandbox })
	savedRelay := nodeRunRelaySidecar
	nodeRunRelaySidecar = true
	t.Cleanup(func() { nodeRunRelaySidecar = savedRelay })

	rt, err := runNodeRunUpToBuild(t)
	if err == nil {
		t.Fatal("--relay-sidecar with no --sandbox: want an error, got nil")
	}
	if !strings.Contains(err.Error(), "--relay-sidecar runs each lease's relay in its pod: it needs --sandbox") {
		t.Fatalf("error = %v, want it to name --sandbox", err)
	}
	if rt != nil {
		t.Fatal("the hook was called; RunE should have returned before the --sandbox block")
	}
}

// --mac-lane opens the lease's pod on the darwin Runtime (ADR-007's
// darwin amendment), not the plain unsandboxed host path: Pods is set
// and HostSuites is false, same shape as --sandbox wires onto podman,
// just a different runtime underneath.
func TestNodeRunMacLaneOpensSandboxOnDarwinRuntime(t *testing.T) {
	savedMacLane := nodeRunMacLane
	nodeRunMacLane = true
	t.Cleanup(func() { nodeRunMacLane = savedMacLane })
	savedRT := nodeRunMacLaneRuntime
	nodeRunMacLaneRuntime = &sandbox.Fake{}
	t.Cleanup(func() { nodeRunMacLaneRuntime = savedRT })

	rt, err := runNodeRunUpToBuild(t)
	if err != nil {
		t.Fatalf("mesh node run --mac-lane: %v", err)
	}
	if rt == nil {
		t.Fatal("the hook was never called; RunE never reached the --mac-lane block")
	}
	if rt.Pods == nil {
		t.Fatal("Pods = nil, want it set: a --mac-lane lease should run through the sandboxed pod path, not the plain host path")
	}
	if rt.HostSuites {
		t.Fatal("HostSuites = true, want false: a --mac-lane lease's run_suite steps run in its pod, never on the host")
	}
}

// --mac-lane and --sandbox both wire Runtime.Pods, to different
// runtimes (the darwin Runtime, rootless podman): passing both is
// refused before any lease directory or pod is made, never silently
// picking one.
func TestNodeRunMacLaneRefusesWithSandbox(t *testing.T) {
	savedMacLane := nodeRunMacLane
	nodeRunMacLane = true
	t.Cleanup(func() { nodeRunMacLane = savedMacLane })
	savedSandbox := nodeRunSandbox
	nodeRunSandbox = true
	t.Cleanup(func() { nodeRunSandbox = savedSandbox })

	rt, err := runNodeRunUpToBuild(t)
	if err == nil {
		t.Fatal("--mac-lane --sandbox: want an error, got nil")
	}
	if !strings.Contains(err.Error(), "--mac-lane and --sandbox") {
		t.Fatalf("error = %v, want it to name both --mac-lane and --sandbox", err)
	}
	if rt != nil {
		t.Fatal("the hook was called; RunE should have returned before building the Runtime's pod")
	}
}

// mesh node run wires the live build-cache watcher by default -- no
// flag needed -- at the same node.yaml path it already resolves for
// capacity, retiring the exclusive --cache-trim (goal
// a-nodes-build-cache-stays-under-its-size).
func TestNodeRunWiresBuildCacheWatcherByDefault(t *testing.T) {
	rt, err := runNodeRunUpToBuild(t)
	if err != nil {
		t.Fatalf("mesh node run: %v", err)
	}
	if rt == nil {
		t.Fatal("the hook was never called; RunE never built the Runtime")
	}
	want, err := node.ConfigPath()
	if err != nil {
		t.Fatalf("node.ConfigPath: %v", err)
	}
	if rt.BuildCacheConfigPath != want {
		t.Fatalf("BuildCacheConfigPath = %q, want %q (the same node.yaml capacity resolves)", rt.BuildCacheConfigPath, want)
	}
	if rt.BuildCacheReload == nil {
		t.Fatal("BuildCacheReload = nil, want a channel so mesh node set wakes the watcher")
	}
	for _, name := range []string{"cache-trim", "cache-dir", "cache-max-gb"} {
		if f := nodeRunCmd.Flags().Lookup(name); f != nil {
			t.Fatalf("flag %q is still registered; the exclusive --cache-trim should be retired", name)
		}
	}
}

// mesh node run wires node.yaml's tripline.dsn onto the Runtime it
// builds (tripline.Build, wired through nodeRunTripline), the same
// fail-soft construction every Reporter-wiring runtime shares: with a
// dsn set, Runtime.Tripline reports; with none, it is the disabled
// Reporter mesh node status's existing "reporting: off" semantics
// already treat an empty dsn as (tripline.Config.On).
func TestNodeRunWiresTriplineFromNodeYAML(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("MESH_TOKEN", "rs_test")
	if err := os.MkdirAll(filepath.Join(home, ".mesh"), 0o700); err != nil {
		t.Fatal(err)
	}
	yaml := "tripline:\n  dsn: https://key@tripline.example/1\n"
	if err := os.WriteFile(filepath.Join(home, ".mesh", "node.yaml"), []byte(yaml), 0o600); err != nil {
		t.Fatal(err)
	}

	savedRoot := nodeRunWorkRoot
	nodeRunWorkRoot = filepath.Join(home, "work")
	t.Cleanup(func() { nodeRunWorkRoot = savedRoot })
	savedActors := nodeRunActors
	nodeRunActors = true
	t.Cleanup(func() { nodeRunActors = savedActors })

	var built *nodev1.Runtime
	savedHook := nodeRunBeforeRun
	nodeRunBeforeRun = func(rt *nodev1.Runtime) bool {
		built = rt
		return true
	}
	t.Cleanup(func() { nodeRunBeforeRun = savedHook })

	if err := nodeRunCmd.RunE(nodeRunCmd, nil); err != nil {
		t.Fatalf("mesh node run: %v", err)
	}
	if built == nil {
		t.Fatal("the hook was never called; RunE never built the Runtime")
	}
	if !built.Tripline.Enabled() {
		t.Fatal("Tripline.Enabled() = false, want true: node.yaml named a tripline dsn")
	}
}

// With no tripline.dsn in node.yaml (the common case, no file at all),
// Runtime.Tripline is the disabled Reporter: every method on it is
// safe and sends nothing.
func TestNodeRunWithNoTriplineDSNDisablesTheReporter(t *testing.T) {
	rt, err := runNodeRunUpToBuild(t)
	if err != nil {
		t.Fatalf("mesh node run: %v", err)
	}
	if rt == nil {
		t.Fatal("the hook was never called; RunE never built the Runtime")
	}
	if rt.Tripline.Enabled() {
		t.Fatal("Tripline.Enabled() = true, want false: no node.yaml names a tripline dsn")
	}
}

// mesh node run wires node.yaml's v1.pressure block onto the Runtime's
// pressure gate (nodev1.ReadPressureSettings), built on every run
// (pressure.go's own Refuse/Calm do nothing with a nil Probe, but a
// live node always has one to read): the Probe is a live
// *nodev1.ProcPressureProbe, never a test fake, and Settings carries
// the file's own values across.
func TestNodeRunWiresPressureFromNodeYAML(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("MESH_TOKEN", "rs_test")
	if err := os.MkdirAll(filepath.Join(home, ".mesh"), 0o700); err != nil {
		t.Fatal(err)
	}
	yaml := "v1:\n  pressure:\n    memory_full_avg10_max: 7.5\n    cpu_some_avg10_max: 55\n" +
		"    sustained: 45s\n    priority: [goal-chat, build]\n    freezable:\n      goal-chat: true\n"
	if err := os.WriteFile(filepath.Join(home, ".mesh", "node.yaml"), []byte(yaml), 0o600); err != nil {
		t.Fatal(err)
	}

	savedRoot := nodeRunWorkRoot
	nodeRunWorkRoot = filepath.Join(home, "work")
	t.Cleanup(func() { nodeRunWorkRoot = savedRoot })
	savedActors := nodeRunActors
	nodeRunActors = true
	t.Cleanup(func() { nodeRunActors = savedActors })

	var built *nodev1.Runtime
	savedHook := nodeRunBeforeRun
	nodeRunBeforeRun = func(rt *nodev1.Runtime) bool {
		built = rt
		return true
	}
	t.Cleanup(func() { nodeRunBeforeRun = savedHook })

	if err := nodeRunCmd.RunE(nodeRunCmd, nil); err != nil {
		t.Fatalf("mesh node run: %v", err)
	}
	if built == nil {
		t.Fatal("the hook was never called; RunE never built the Runtime")
	}
	if built.Pressure == nil {
		t.Fatal("Pressure = nil, want a gate built on every run")
	}
	if _, ok := built.Pressure.Probe.(*nodev1.ProcPressureProbe); !ok {
		t.Fatalf("Pressure.Probe = %T, want a live *nodev1.ProcPressureProbe", built.Pressure.Probe)
	}
	got := built.Pressure.Settings
	want := nodev1.PressureSettings{
		MemoryFullAvg10Max: 7.5, CPUSomeAvg10Max: 55, Sustained: 45 * time.Second,
		Priority: []string{"goal-chat", "build"}, FreezableKinds: map[string]bool{"goal-chat": true},
	}
	if got.MemoryFullAvg10Max != want.MemoryFullAvg10Max || got.CPUSomeAvg10Max != want.CPUSomeAvg10Max ||
		got.Sustained != want.Sustained || !slices.Equal(got.Priority, want.Priority) ||
		!maps.Equal(got.FreezableKinds, want.FreezableKinds) {
		t.Fatalf("Pressure.Settings = %+v, want %+v", got, want)
	}
}

// With no node.yaml, or none naming a v1.pressure block (the common
// case on dl360), the Runtime still gets a pressure gate with a live
// probe, but Settings is the zero PressureSettings{}: every threshold
// falls back to pressure.go's own defaults, Priority is empty so
// Refuse ties every kind but the validation ones for lowest, and
// FreezableKinds is nil so Freezable(kind) is false for every kind --
// no kind is ever frozen on this node until an operator says one may
// be.
func TestNodeRunWiresPressureWithDefaultsWhenNodeYAMLHasNoPressureBlock(t *testing.T) {
	rt, err := runNodeRunUpToBuild(t)
	if err != nil {
		t.Fatalf("mesh node run: %v", err)
	}
	if rt == nil {
		t.Fatal("the hook was never called; RunE never built the Runtime")
	}
	if rt.Pressure == nil {
		t.Fatal("Pressure = nil, want a gate built on every run")
	}
	if _, ok := rt.Pressure.Probe.(*nodev1.ProcPressureProbe); !ok {
		t.Fatalf("Pressure.Probe = %T, want a live *nodev1.ProcPressureProbe", rt.Pressure.Probe)
	}
	s := rt.Pressure.Settings
	if s.MemoryFullAvg10Max != 0 || s.CPUSomeAvg10Max != 0 || s.Sustained != 0 || s.MaxFrozen != 0 ||
		len(s.Priority) != 0 || len(s.FreezableKinds) != 0 {
		t.Fatalf("Pressure.Settings = %+v, want the zero value", s)
	}
	for _, kind := range []string{"build", "claude-code", "codex", "goal-chat"} {
		if rt.Pressure.Settings.Freezable(kind) {
			t.Fatalf("Settings.Freezable(%q) = true, want false: no v1.pressure.freezable entry names it", kind)
		}
	}
}
