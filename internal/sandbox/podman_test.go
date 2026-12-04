package sandbox

import (
	"context"
	"errors"
	"io"
	"math"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// LimitEnv ceils a fractional CPU limit, floors at 1, and is empty for
// no limit, so Go, OpenMP and make fan out to the container's share of
// the host rather than its full core count.
func TestLimitEnv(t *testing.T) {
	for _, tc := range []struct {
		name string
		l    Limits
		want []string
	}{
		{"two cpus", Limits{CPUs: 2}, []string{"GOMAXPROCS=2", "OMP_NUM_THREADS=2", "MAKEFLAGS=-j2"}},
		{"fractional rounds up", Limits{CPUs: 1.5}, []string{"GOMAXPROCS=2", "OMP_NUM_THREADS=2", "MAKEFLAGS=-j2"}},
		{"no limit", Limits{}, nil},
	} {
		if got := LimitEnv(tc.l); !slices.Equal(got, tc.want) {
			t.Errorf("%s: LimitEnv(%+v) = %v, want %v", tc.name, tc.l, got, tc.want)
		}
	}
}

// LimitArgs sets memory.high from the request (l.Memory) and memory.max
// from the limit (l.Limit) directly, rather than the old
// MemoryGuardFactor guess, the moment a limit is given; a request with
// no limit still falls back to that guard. cpu.weight comes from
// l.Priority, PriorityMergePath above PriorityBuild, so a merge-queue
// validation is not starved of CPU by ordinary build work.
func TestLimitArgsSetsCgroupFromRequestLimitAndPriority(t *testing.T) {
	const sixGiB = 6 << 30
	const twelveGiBInMiB = "12288m"

	args := LimitArgs(Limits{Memory: "6g", Limit: "12g", Priority: PriorityMergePath})
	if got := flagValues(args, "--cgroup-conf"); !slices.Equal(got, []string{
		"memory.high=" + strconv.Itoa(sixGiB), "cpu.weight=200",
	}) {
		t.Fatalf("cgroup-conf = %v", got)
	}
	if got := flagValues(args, "--memory"); len(got) != 1 || got[0] != twelveGiBInMiB {
		t.Fatalf("--memory = %v, want the limit %s, not the old 2x guard", got, twelveGiBInMiB)
	}
	if got := flagValues(args, "--memory-swap"); len(got) != 1 || got[0] != twelveGiBInMiB {
		t.Fatalf("--memory-swap = %v, want %s", got, twelveGiBInMiB)
	}

	buildArgs := LimitArgs(Limits{Memory: "6g", Limit: "12g", Priority: PriorityBuild})
	mergeWeight := weightOf(t, flagValues(args, "--cgroup-conf")[1])
	buildWeight := weightOf(t, flagValues(buildArgs, "--cgroup-conf")[1])
	if mergeWeight <= buildWeight {
		t.Fatalf("cpu.weight: merge-path %d must outweigh build %d", mergeWeight, buildWeight)
	}

	// With no limit, the old 2x guard still applies.
	guardArgs := LimitArgs(Limits{Memory: "6g"})
	wantGuard := strconv.Itoa(sixGiB*MemoryGuardFactor>>20) + "m"
	if got := flagValues(guardArgs, "--memory"); len(got) != 1 || got[0] != wantGuard {
		t.Fatalf("no limit: --memory = %v, want the old guard %s", got, wantGuard)
	}
	if got := flagValues(guardArgs, "--memory-swap"); len(got) != 1 || got[0] != wantGuard {
		t.Fatalf("no limit: --memory-swap = %v, want %s", got, wantGuard)
	}

	// A limit that is not 2x the request proves the limit is used
	// literally, not just read back as the guard's own number: 6 GiB's
	// guard would be 12288m, but a 9 GiB limit must win.
	offRatioArgs := LimitArgs(Limits{Memory: "6g", Limit: "9g"})
	if got := flagValues(offRatioArgs, "--memory"); len(got) != 1 || got[0] != "9216m" {
		t.Fatalf("a 9 GiB limit on a 6 GiB request = %v, want 9216m (not the 2x guard 12288m)", got)
	}
}

// A device lane's spec — one naming /dev/kvm for an Android emulator's
// own hardware acceleration — gets a `--device` for it, and is sized
// from its own Memory and Limit, exactly as
// TestLimitArgsSetsCgroupFromRequestLimitAndPriority proves for an
// ordinary spec's Limits: never a build kind's own request and limit.
func TestAgentArgsDeviceLanePassesKVMAndOwnLimits(t *testing.T) {
	const sixGiB = 6 << 30
	const twelveGiBInMiB = "12288m"

	pod := Pod{Name: "p"}
	spec := AgentSpec{Name: "a", Image: "img", Devices: []string{"/dev/kvm"},
		Limits: Limits{Memory: "6g", Limit: "12g", Priority: PriorityMergePath}}
	args := AgentRunArgs(pod, spec)

	if got := flagValues(args, "--device"); !slices.Equal(got, []string{"/dev/kvm"}) {
		t.Fatalf("--device = %v, want [/dev/kvm]", got)
	}

	if got := flagValues(args, "--cgroup-conf"); !slices.Equal(got, []string{
		"memory.high=" + strconv.Itoa(sixGiB), "cpu.weight=200",
	}) {
		t.Fatalf("cgroup-conf = %v, want the device lane's own 6g/merge-path, not a build spec's", got)
	}
	if got := flagValues(args, "--memory"); len(got) != 1 || got[0] != twelveGiBInMiB {
		t.Fatalf("--memory = %v, want the device lane's own limit %s", got, twelveGiBInMiB)
	}

	// A build spec beside it, with no devices and a different size,
	// proves the device lane's args came from its own spec, not a
	// build kind's shared default.
	buildArgs := AgentRunArgs(pod, AgentSpec{Name: "b", Image: "img", Limits: Limits{Memory: "1g", Priority: PriorityBuild}})
	if got := flagValues(buildArgs, "--device"); got != nil {
		t.Fatalf("a build spec with no Devices got --device %v", got)
	}
	if got := flagValues(buildArgs, "--memory"); len(got) != 1 || got[0] == twelveGiBInMiB {
		t.Fatalf("--memory = %v, want the build spec's own 1g guard, not the device lane's 12g", got)
	}
}

// weightOf is the number in a "cpu.weight=<n>" --cgroup-conf value.
func weightOf(t *testing.T, conf string) int {
	t.Helper()
	n, ok := strings.CutPrefix(conf, "cpu.weight=")
	if !ok {
		t.Fatalf("%q is not a cpu.weight cgroup-conf value", conf)
	}
	w, err := strconv.Atoi(n)
	if err != nil {
		t.Fatal(err)
	}
	return w
}

// agentArgs (through AgentRunArgs) and SidecarRunArgs pass the derived
// env by name, `--env NAME`, its value in podman's own environment
// (AgentProcessEnv), and keep an explicitly set value over the derived
// one.
func TestLimitEnvInRunArgs(t *testing.T) {
	pod := Pod{Name: "p"}
	spec := AgentSpec{Name: "a", Image: "img", Limits: Limits{CPUs: 2}}
	args := AgentRunArgs(pod, spec)
	for _, name := range []string{"GOMAXPROCS", "OMP_NUM_THREADS", "MAKEFLAGS"} {
		if !slices.Contains(flagValues(args, "--env"), name) {
			t.Fatalf("AgentRunArgs = %v, missing --env %s", args, name)
		}
	}
	if joined := strings.Join(args, " "); strings.Contains(joined, "=2") || strings.Contains(joined, "=-j2") {
		t.Fatalf("AgentRunArgs = %v: a limit value is on the command line", args)
	}
	penv := AgentProcessEnv(nil, spec)
	for _, want := range []string{"GOMAXPROCS=2", "OMP_NUM_THREADS=2", "MAKEFLAGS=-j2"} {
		if !slices.Contains(penv, want) {
			t.Fatalf("AgentProcessEnv = %v, missing %s", penv, want)
		}
	}

	sargs := SidecarRunArgs(pod, SidecarSpec{Name: "s", Image: "img", Limits: Limits{CPUs: 2}})
	if !slices.Contains(flagValues(sargs, "--env"), "GOMAXPROCS") || strings.Contains(strings.Join(sargs, " "), "GOMAXPROCS=") {
		t.Fatalf("SidecarRunArgs = %v, want a bare --env GOMAXPROCS", sargs)
	}

	// an explicit GOMAXPROCS in the spec's env wins over the derived one:
	// one bare `--env GOMAXPROCS`, podman's environment carrying 8.
	explicit := AgentSpec{Name: "a", Image: "img", Limits: Limits{CPUs: 2}, Env: []string{"GOMAXPROCS=8"}}
	eargs := AgentRunArgs(pod, explicit)
	n := 0
	for _, v := range flagValues(eargs, "--env") {
		if v == "GOMAXPROCS" {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("args = %v: want GOMAXPROCS passed once", eargs)
	}
	epenv := AgentProcessEnv(nil, explicit)
	if slices.Contains(epenv, "GOMAXPROCS=2") || !slices.Contains(epenv, "GOMAXPROCS=8") {
		t.Fatalf("podman env = %v: the derived GOMAXPROCS=2 overrode the explicit one", epenv)
	}
}

// A session's agent is given every variable by name: for a job carrying
// CODEX_HOME, the Codex key, the account, a tool secret, the item token
// and a variable no list allows, each --env of AgentRunArgs is a bare
// name from BaseEnv, AllowedEnv, MESH_TOOL_* or LimitEnv — the limit
// variables included — the disallowed one absent, and the values in
// podman's own environment — HOME and PATH as much as any: the names
// are exactly the session's whole env (Session.Env, the limit variables
// added), with no --env-file. The job's CODEX_HOME is the session's
// CodexHome, under its HOME, never the host path.
func TestAgentEnvIsPassedByName(t *testing.T) {
	f := &Fake{}
	jobEnv := []string{
		"CODEX_HOME=/host/x", "OPENAI_API_KEY=sk-codex", "MESH_ACCOUNT=chatgpt-pro",
		"MESH_TOOL_FOO=foo-secret", "GH_TOKEN=ghs_item", "NODE_SECRET=node-only",
	}
	sess, spec, _ := runOnce(t, f, jobEnv)
	defer sess.Close()
	if spec.Limits.CPUs <= 0 {
		t.Fatalf("the test sandbox sets no --cpus: %+v", spec.Limits)
	}

	allowed := append(append([]string{}, BaseEnv...), AllowedEnv...)
	for _, kv := range LimitEnv(spec.Limits) {
		name, _, _ := strings.Cut(kv, "=")
		allowed = append(allowed, name)
	}
	args := AgentRunArgs(Pod{Name: "p"}, spec)
	names := flagValues(args, "--env")
	for _, name := range names {
		if strings.Contains(name, "=") {
			t.Errorf("--env %s: a value is on the command line", name)
		}
		if !slices.Contains(allowed, name) && !strings.HasPrefix(name, ToolEnvPrefix) {
			t.Errorf("--env %s is not in BaseEnv, AllowedEnv, MESH_TOOL_* or LimitEnv", name)
		}
	}
	for _, want := range []string{"CODEX_HOME", "OPENAI_API_KEY", "MESH_ACCOUNT", "MESH_TOOL_FOO", "GOMAXPROCS", "OMP_NUM_THREADS", "MAKEFLAGS", "MESH_ITEM", "MESH_SESSION_KIND"} {
		if !slices.Contains(names, want) {
			t.Errorf("--env %s missing: %v", want, names)
		}
	}
	// the job container holds no GitHub credential (HeldOutEnv)
	if slices.Contains(names, "GH_TOKEN") {
		t.Errorf("GH_TOKEN reached the pod: %v", names)
	}
	if slices.Contains(names, "NODE_SECRET") || strings.Contains(strings.Join(args, " "), "node-only") {
		t.Errorf("NODE_SECRET reached the pod: %v", args)
	}
	for _, a := range args {
		for _, secret := range []string{"sk-codex", "foo-secret", "ghs_item", "/host/x"} {
			if strings.Contains(a, secret) {
				t.Errorf("%q is on podman's command line: %v", secret, args)
			}
		}
	}
	if slices.Contains(args, "--env-file") {
		t.Errorf("--env-file in %v: every variable is passed by name", args)
	}
	var whole []string
	for _, kv := range ContainerEnv(spec.Limits, spec.Env) {
		name, _, _ := strings.Cut(kv, "=")
		whole = append(whole, name)
	}
	if !slices.Equal(names, whole) || !slices.Contains(names, "HOME") || !slices.Contains(names, "PATH") {
		t.Errorf("--env names = %v, want the session's whole env by name %v", names, whole)
	}

	penv := AgentProcessEnv([]string{"HOME=/home/node", "PATH=/usr/bin"}, spec)
	for _, kv := range ContainerEnv(spec.Limits, spec.Env) {
		name, want, _ := strings.Cut(kv, "=")
		if got, _ := lastValue(penv, name); got != want {
			t.Errorf("podman env %s = %q, want the session's %q for --env %s", name, got, want, name)
		}
	}
	if v, _ := lastValue(penv, "XDG_DATA_HOME"); v != "/home/node/.local/share" {
		t.Errorf("podman env XDG_DATA_HOME = %q: podman's store must stay the node's", v)
	}
	for _, want := range []string{"OPENAI_API_KEY=sk-codex", "MESH_TOOL_FOO=foo-secret", "GOMAXPROCS=" + strconv.Itoa(int(math.Ceil(spec.Limits.CPUs)))} {
		if !slices.Contains(penv, want) {
			t.Errorf("podman env lacks %s: %v", want, penv)
		}
	}
	if slices.Contains(penv, "GH_TOKEN=ghs_item") {
		t.Errorf("podman env carries the item's GitHub token: %v", penv)
	}

	codexHome, ok := lastValue(spec.Env, "CODEX_HOME")
	if !ok || codexHome != sess.CodexHome() {
		t.Fatalf("CODEX_HOME = %q, want the session's %q", codexHome, sess.CodexHome())
	}
	if codexHome != filepath.Join(sess.Home, ".codex") || !strings.HasPrefix(codexHome, sess.Home+string(filepath.Separator)) {
		t.Fatalf("CodexHome %q is not under the session HOME %q", codexHome, sess.Home)
	}
	if v, _ := lastValue(penv, "CODEX_HOME"); v != sess.CodexHome() {
		t.Fatalf("podman env CODEX_HOME = %q, want %q", v, sess.CodexHome())
	}
}

// CreatePod wraps a `pod create` refused for the rootless store or the
// user namespace as a *RuntimeError, never a bare error — the
// classifier (validate.IsRuntimeBroken) reads the same words podman
// wrote to stderr that p.output already folded into err.
func TestCreatePodWrapsARuntimeBrokenFailure(t *testing.T) {
	p := &Podman{Exec: func(_ context.Context, args, _ []string, _ io.Reader, _, stderr io.Writer) error {
		if len(args) > 1 && args[0] == "pod" && args[1] == "create" {
			_, _ = io.WriteString(stderr, "Error: database configuration mismatch: expected mount_program=, found mount_program=/usr/bin/fuse-overlayfs")
			return errors.New("exit status 125")
		}
		return nil
	}}
	_, err := p.CreatePod(context.Background(), PodSpec{Name: "p", Image: "img"})
	var re *RuntimeError
	if !errors.As(err, &re) || re.Op != "pod create" {
		t.Fatalf("CreatePod err = %v, want a *RuntimeError naming pod create", err)
	}
}

// CreatePod's network-rules init container is the same: refused for the
// runtime, its failure is a *RuntimeError naming "network rules", not
// the plain-wrapped error an unrelated nft failure would still get.
func TestCreatePodWrapsARuntimeBrokenNetworkRulesFailure(t *testing.T) {
	p := &Podman{Exec: func(_ context.Context, args, _ []string, _ io.Reader, _, stderr io.Writer) error {
		switch {
		case len(args) > 1 && args[0] == "pod" && args[1] == "create":
			return nil
		case len(args) > 0 && args[0] == "run":
			_, _ = io.WriteString(stderr, "Error: creating temporary storage: permission denied")
			return errors.New("exit status 125")
		}
		return nil
	}}
	_, err := p.CreatePod(context.Background(), PodSpec{Name: "p", Image: "img"})
	var re *RuntimeError
	if !errors.As(err, &re) || re.Op != "network rules" {
		t.Fatalf("CreatePod err = %v, want a *RuntimeError naming network rules", err)
	}
}

// An ordinary nft failure in the network rules — no runtime words — is
// still the unwrapped "network rules: …" error, not a *RuntimeError:
// only podman's own storage/namespace refusals are.
func TestCreatePodLeavesAnOrdinaryNetworkFailureUnwrapped(t *testing.T) {
	p := &Podman{Exec: func(_ context.Context, args, _ []string, _ io.Reader, _, stderr io.Writer) error {
		switch {
		case len(args) > 1 && args[0] == "pod" && args[1] == "create":
			return nil
		case len(args) > 0 && args[0] == "run":
			_, _ = io.WriteString(stderr, "Error: nft: syntax error")
			return errors.New("exit status 1")
		}
		return nil
	}}
	_, err := p.CreatePod(context.Background(), PodSpec{Name: "p", Image: "img"})
	var re *RuntimeError
	if errors.As(err, &re) {
		t.Fatalf("CreatePod err = %v, want no *RuntimeError for an ordinary nft failure", err)
	}
	if err == nil || !strings.HasPrefix(err.Error(), "network rules: ") {
		t.Fatalf("CreatePod err = %v, want it to still open \"network rules: \"", err)
	}
}

// RunAgent wraps a container create refused for the runtime's storage
// or namespace as a *RuntimeError, not the agent's own exit — when the
// failure comes back as podman's own exit, 125 (podmanExitFailedToRun),
// the one podman ends with when it never ran the command at all.
func TestRunAgentWrapsARuntimeBrokenFailure(t *testing.T) {
	p := &Podman{Exec: func(_ context.Context, _, _ []string, _ io.Reader, _, stderr io.Writer) error {
		_, _ = io.WriteString(stderr, "Error: error opening storage: layer not known")
		return exec.Command("sh", "-c", "exit 125").Run()
	}}
	_, err := p.RunAgent(context.Background(), Pod{Name: "p"}, AgentSpec{Name: "a", Image: "img"})
	var re *RuntimeError
	if !errors.As(err, &re) || re.Op != "agent run" {
		t.Fatalf("RunAgent err = %v, want a *RuntimeError naming agent run", err)
	}
}

// A podman that does not run at all — no *exec.ExitError, just podman
// itself never starting — is a *RuntimeError too.
func TestRunAgentWrapsAPodmanThatDoesNotRunAtAll(t *testing.T) {
	p := &Podman{Exec: func(context.Context, []string, []string, io.Reader, io.Writer, io.Writer) error {
		return errors.New(`exec: "podman": executable file not found in $PATH`)
	}}
	_, err := p.RunAgent(context.Background(), Pod{Name: "p"}, AgentSpec{Name: "a", Image: "img"})
	var re *RuntimeError
	if !errors.As(err, &re) || re.Op != "agent run" {
		t.Fatalf("RunAgent err = %v, want a *RuntimeError naming agent run", err)
	}
}

// An agent that merely exits non-zero for its own reasons — no runtime
// words on stderr — is still an *exec.ExitError the caller classifies
// itself (classify, in sandbox.go), never a *RuntimeError.
func TestRunAgentLeavesAnOrdinaryExitUnwrapped(t *testing.T) {
	p := &Podman{Exec: func(_ context.Context, _, _ []string, _ io.Reader, _, stderr io.Writer) error {
		_, _ = io.WriteString(stderr, "--- FAIL: TestX")
		return exec.Command("false").Run()
	}}
	exit, err := p.RunAgent(context.Background(), Pod{Name: "p"}, AgentSpec{Name: "a", Image: "img"})
	var re *RuntimeError
	if errors.As(err, &re) {
		t.Fatalf("RunAgent err = %v, want no *RuntimeError for an ordinary exit", err)
	}
	if err != nil {
		t.Fatalf("RunAgent err = %v, want nil with the exit in Exit", err)
	}
	if exit.Code == 0 {
		t.Fatalf("exit = %+v, want a non-zero code", exit)
	}
}

// An agent's own command exiting 1 is never runtime_broken even when its
// stderr happens to contain podman's own runtime words — this is the
// agent's own failing test output, say, printing "error opening
// storage" as part of what it was testing, not podman refusing to run
// it. Only podman's own exit, 125, is read for those words at all; an
// agent's ordinary non-zero exit is read from its code alone and the
// error is nil, the exit code preserved, exactly as an unrelated
// failure would be (ADR-030's amendment: runtime_broken is never the
// agent's own command failing inside a pod that started fine).
func TestRunAgentExitOneWithRuntimeWordsIsStillAnOrdinaryExit(t *testing.T) {
	p := &Podman{Exec: func(_ context.Context, _, _ []string, _ io.Reader, _, stderr io.Writer) error {
		_, _ = io.WriteString(stderr, "--- FAIL: TestIsRuntimeBroken: error opening storage: layer not known")
		return exec.Command("false").Run()
	}}
	exit, err := p.RunAgent(context.Background(), Pod{Name: "p"}, AgentSpec{Name: "a", Image: "img"})
	var re *RuntimeError
	if errors.As(err, &re) {
		t.Fatalf("RunAgent err = %v, want no *RuntimeError for the agent's own exit 1", err)
	}
	if err != nil {
		t.Fatalf("RunAgent err = %v, want nil with the exit in Exit", err)
	}
	if exit.Code != 1 {
		t.Fatalf("exit = %+v, want Code 1", exit)
	}
}

// StartAgent wraps a refusal for the runtime's storage or namespace the
// same way RunAgent does.
func TestStartAgentWrapsARuntimeBrokenFailure(t *testing.T) {
	p := &Podman{Exec: func(_ context.Context, _, _ []string, _ io.Reader, _, stderr io.Writer) error {
		_, _ = io.WriteString(stderr, `Error: cannot set up namespace using "/usr/bin/newuidmap": exit status 1`)
		return errors.New("exit status 1")
	}}
	err := p.StartAgent(context.Background(), Pod{Name: "p"}, AgentSpec{Name: "a", Image: "img"})
	var re *RuntimeError
	if !errors.As(err, &re) || re.Op != "agent start" {
		t.Fatalf("StartAgent err = %v, want a *RuntimeError naming agent start", err)
	}
}
