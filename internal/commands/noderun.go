package commands

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"projectmesh.io/mesh-cli/internal/meshapi"
	"projectmesh.io/mesh-cli/internal/node"
	"projectmesh.io/mesh-cli/internal/nodev1"
	"projectmesh.io/mesh-cli/internal/paths"
	"projectmesh.io/mesh-cli/internal/resources"
	"projectmesh.io/mesh-cli/internal/sandbox"
	"projectmesh.io/mesh-cli/internal/scheduler"
	"projectmesh.io/mesh-cli/internal/selfupdate"
	"projectmesh.io/mesh-cli/internal/sigstore"
	"projectmesh.io/mesh-cli/internal/supervisor"
	"projectmesh.io/mesh-cli/internal/tripline"
	"projectmesh.io/mesh-cli/internal/version"
)

var (
	nodeRunURL        string
	nodeRunName       string
	nodeRunWorkRoot   string
	nodeRunHarness    string
	nodeRunOnce       bool
	nodeRunUnattended bool
	nodeRunCPUs       float64
	nodeRunMemGB      float64
	nodeRunSlots      int
	nodeRunGitHost    string
	nodeRunNoMirrors  bool
	nodeRunConnect    []string
	nodeRunFulcioURL  string
	nodeRunRekorURL   string
	// The actor node's flags (ADR-044), each off by default.
	nodeRunScheduler    bool
	nodeRunAccountSlots int
	// the room kept for the assistant kinds (goal
	// one-assistant-dispatcher-per-org-answers-every-ask P1)
	nodeRunAssistantCPUs  float64
	nodeRunAssistantMemGB float64
	nodeRunAssistantKinds []string
	// the room kept for validations and evaluations, and its person
	// share (goal
	// a-v1-node-reserves-room-for-validations-and-sizes-its-reserves-from-use
	// P1, P2)
	nodeRunValidationCPUs        float64
	nodeRunValidationMemGB       float64
	nodeRunValidationPersonCPUs  float64
	nodeRunValidationPersonMemGB float64
	nodeRunValidationKinds       []string
	// what a lease's own hold is admitted on (goal
	// a-job-is-sized-by-request-and-limit): declared or requests
	nodeRunAdmitOn             string
	nodeRunDispatcherCap       int
	nodeRunActors              bool
	nodeRunSupervisor          string
	nodeRunQuietAfter          time.Duration
	nodeRunSelfUpdate          bool
	nodeRunSandbox             bool
	nodeRunRelaySidecar        bool
	nodeRunValidateWithSession bool
	nodeRunValidateNoDiagnosis bool
	// the macOS native lane (ADR-021, goal
	// a-mac-node-builds-ios-and-android-apps item 2): off by default
	nodeRunMacLane bool
	// nodeRunSandboxRuntime is the runtime --sandbox opens its pods on:
	// rootless podman, substituted for a test double (sandbox.Fake) so a
	// test can exercise --sandbox with no podman installed.
	nodeRunSandboxRuntime sandbox.Runtime = &sandbox.Podman{}
	// nodeRunMacLaneRuntime is the runtime --mac-lane opens its pods on:
	// nil by default, so nodeRunMacLanePods makes the real one
	// (sandbox.NewDarwinRuntime, ADR-007's darwin amendment) lazily --
	// it refuses off darwin, and needs root, so this var cannot simply
	// hold one from the start the way nodeRunSandboxRuntime holds its
	// Podman. A test substitutes a double (sandbox.Fake) to exercise
	// --mac-lane with no macOS and no root.
	nodeRunMacLaneRuntime sandbox.Runtime
	// nodeRunBeforeRun, when set, is called with the fully-built Runtime
	// right before RunE calls its Run: a test seam letting a test inspect
	// what RunE built (which it otherwise never exposes) without ever
	// reaching the network. Returning true stops RunE there, with nil.
	nodeRunBeforeRun func(*nodev1.Runtime) bool
)

// nodeRunCmd is the Mesh v1 node runtime (internal/nodev1): it speaks
// only Mesh's v1 node API, on the
// machine credential `mesh node login` saved.
var nodeRunCmd = &cobra.Command{
	Use:   "run",
	Short: "Run this machine as a Mesh v1 node",
	Long: `Run this machine as a Mesh v1 node: register with Mesh (api.projectmesh.io),
take one lease at a time, run its claude-code session with the brief's product
MCP servers through a sessionproxy of the lease's own, renew the lease while it
runs, and finish or hand back.`,
	Args: cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		src, err := tokenSource()
		if err != nil {
			return fmt.Errorf("mesh node run: no machine credential (run `mesh node login`): %w", err)
		}
		dir, err := paths.MeshDir()
		if err != nil {
			return err
		}
		root := nodeRunWorkRoot
		if root == "" {
			root = filepath.Join(dir, "v1")
		}
		key, err := nodev1.LoadSigningKey(filepath.Join(root, "signing.key"))
		if err != nil {
			return err
		}
		name := nodeRunName
		if name == "" {
			name, _ = os.Hostname()
		}
		cpus := nodeRunCPUs
		if cpus <= 0 {
			cpus = float64(runtime.NumCPU())
		}
		capPath, err := node.ConfigPath()
		if err != nil {
			return err
		}
		capOverride, err := nodev1.ReadCapacityOverride(capPath)
		if err != nil {
			return err
		}
		capacity := capOverride.Apply(nodeRunCapacity(cpus, nodeRunMemGB, nodeRunSlots))
		connect, err := connectionsOf(nodeRunConnect)
		if err != nil {
			return err
		}
		logger := log.New(os.Stderr, "mesh node v1: ", log.LstdFlags)
		harnesses, sess, err := nodeRunSessionOf(nodeRunHarness, nodeRunUnattended, os.Stderr, logger.Printf)
		if err != nil {
			return err
		}
		// the harness registry: both harnesses' sessions, the --harness
		// one shared, for the leases node.yaml's v1.harness_routes route
		// (nodev1/harnessroute.go); with no route set every lease runs
		// on the --harness session, as before
		sessions := nodeRunSessions(harnesses[0], sess, nodeRunUnattended, os.Stderr, logger.Printf)
		routes, err := nodev1.ReadHarnessRoutes(capPath)
		if err != nil {
			return err
		}
		harnesses = nodeRunRegistered(harnesses, routes)
		capacityReload := make(chan struct{}, 1)
		sandboxLimitsReload := make(chan struct{}, 1)
		buildCacheReload := make(chan struct{}, 1)
		supervisorReload := make(chan struct{}, 1)
		rt := &nodev1.Runtime{
			API: &meshapi.Client{BaseURL: meshAPIURL(), Token: src.Token},
			Node: meshapi.RegisterRequest{
				Name: name, Version: version.Resolved(), Harnesses: harnesses,
				CapacityTotal: capacity,
				SigningKey:    nodev1.PublicKey(key),
			},
			LookPath:           exec.LookPath,
			CapacityConfigPath: capPath,
			CapacityReload:     capacityReload,
			// SandboxLimitsConfigPath names the same node.yaml; the
			// watcher itself (runtime.go) only starts once Pods is set
			// below, under --sandbox.
			SandboxLimitsConfigPath: capPath,
			SandboxLimitsReload:     sandboxLimitsReload,
			// the build-cache watcher (cachewatch.go) runs on every node
			BuildCacheConfigPath: capPath,
			BuildCacheReload:     buildCacheReload,
			// SupervisorConfigPath names the same node.yaml; the watcher
			// itself (supervise.go) only starts once the supervisor
			// already runs (--actors with --supervisor not off).
			SupervisorConfigPath: capPath,
			SupervisorReload:     supervisorReload,
			SigningKey:           key,
			Sigstore:             nodeRunSigstore(logger),
			Connect:              connect,
			WorkRoot:             root,
			MeshBinary:           meshBinary(),
			GitUpstream:          gitUpstream(),
			NoMirrors:            nodeRunNoMirrors,
			Session:              sess,
			Sessions:             sessions,
			HarnessRoutesPath:    capPath,
			// the pin this binary's own embedded node image names for
			// this machine's architecture (harnpin_image.go); nil, and
			// every harn lease refused at claim, when the image names
			// none for it
			HarnPin: nodev1.HarnPinFromImage(),
			// the session runs on the host here, so run_suite's steps
			// may too; a sandboxed node never runs them there
			HostSuites:          true,
			ValidateWithSession: nodeRunValidateWithSession,
			NoValidateDiagnosis: nodeRunValidateNoDiagnosis,
			Once:                nodeRunOnce,
			Logf:                logger.Printf,
			Tripline:            nodeRunTripline(name, logger),
		}
		// the priority-based pressure gate (ADR memory-pressure-freezes-the-lowest-priority-job),
		// wired on every run: node.yaml's v1.pressure block, or its
		// zero-value defaults with no file or block, read against a
		// live /proc/pressure probe.
		pressureSettings, err := nodev1.ReadPressureSettings(capPath, nodev1.PressureSettings{})
		if err != nil {
			return fmt.Errorf("mesh node run: %w", err)
		}
		rt.Pressure = &nodev1.PressureGate{
			Settings:        pressureSettings,
			Probe:           &nodev1.ProcPressureProbe{Root: "/"},
			ValidationKinds: nodeRunValidationKinds,
		}
		if nodeRunScheduler {
			rt.Scheduler = scheduler.New(scheduler.Capacity{
				CPUs: rt.Node.CapacityTotal.CPUs, MemGB: rt.Node.CapacityTotal.MemGB, Slots: rt.Node.CapacityTotal.Slots,
				AccountSlots: nodeRunAccountSlots,
			})
			rt.Scheduler.Logf = logger.Printf
			reserve, err := nodev1.ReadAssistantReserve(capPath, nodev1.AssistantReserve{
				CPUs: nodeRunAssistantCPUs, MemGB: nodeRunAssistantMemGB, Kinds: nodeRunAssistantKinds,
				DispatcherCap: nodeRunDispatcherCap,
			})
			if err != nil {
				return err
			}
			rt.DispatcherCap = reserve.DispatcherCap
			if len(reserve.Kinds) > 0 && (reserve.CPUs > 0 || reserve.MemGB > 0) {
				rt.AssistantKinds = reserve.Kinds
				rt.Scheduler.SetReserve(scheduler.Capacity{CPUs: reserve.CPUs, MemGB: reserve.MemGB})
				r := rt.Scheduler.Reserve()
				logger.Printf("nodev1: reserve: %g cpus, %g GB kept for %s alone", r.CPUs, r.MemGB, strings.Join(reserve.Kinds, ", "))
			}
			admitOn, err := nodev1.ReadAdmitOn(capPath, nodeRunAdmitOn)
			if err != nil {
				return fmt.Errorf("mesh node run: %w", err)
			}
			rt.AdmitOn = admitOn
			if admitOn == nodev1.AdmitOnRequests {
				logger.Printf("nodev1: admit_on: requests: a lease's CPU is admitted on its kind's learned request, capped at its declared limit; memory on its declared size")
			}
			vr, err := nodev1.ReadValidationReserve(capPath, nodev1.ValidationReserve{
				CPUs: nodeRunValidationCPUs, MemGB: nodeRunValidationMemGB,
				PersonCPUs: nodeRunValidationPersonCPUs, PersonMemGB: nodeRunValidationPersonMemGB, Kinds: nodeRunValidationKinds,
			})
			if err != nil {
				return err
			}
			if len(vr.Kinds) > 0 && (vr.CPUs > 0 || vr.MemGB > 0) {
				rt.ValidationKinds = vr.Kinds
				rt.Scheduler.SetNamedReserve(nodev1.ValidationReserveName, scheduler.Capacity{CPUs: vr.CPUs, MemGB: vr.MemGB},
					scheduler.Capacity{CPUs: vr.PersonCPUs, MemGB: vr.PersonMemGB})
				r, p := rt.Scheduler.ReserveOf(nodev1.ValidationReserveName), rt.Scheduler.PersonShareOf(nodev1.ValidationReserveName)
				logger.Printf("nodev1: reserve: %g cpus, %g GB kept for %s alone, %g cpus, %g GB of it for people's pull requests", r.CPUs, r.MemGB, strings.Join(vr.Kinds, ", "), p.CPUs, p.MemGB)
			}
		}
		rt.MacLane = nodeRunMacLane
		if nodeRunMacLane {
			trusted, err := nodev1.ReadMacLaneTrustedKinds(capPath)
			if err != nil {
				return fmt.Errorf("mesh node run: %w", err)
			}
			rt.MacLaneTrustedKinds = trusted
			logger.Printf("nodev1: mac_lane: trusted kinds %s; a lease of any other kind is refused cannot_run before its lease directory or pod is made", strings.Join(trusted, ", "))
		}
		if nodeRunMacLane && nodeRunSandbox {
			return errors.New("mesh node run: --mac-lane and --sandbox both wire Runtime.Pods to a different runtime (the darwin Runtime, rootless podman): pass one, not both")
		}
		rt.Host, rt.Machine = nodeRunHost(logger)
		rt.Actors = nodeRunActors
		mode, err := supervisor.ParseMode(nodeRunSupervisor)
		if err != nil {
			return fmt.Errorf("mesh node run: --supervisor: %w", err)
		}
		if mode != supervisor.Off && !nodeRunActors {
			return fmt.Errorf("mesh node run: --supervisor=%s watches job actors: it needs --actors", mode)
		}
		rt.SupervisorMode, rt.QuietAfter = mode, nodeRunQuietAfter
		if nodeRunSelfUpdate {
			rt.Updater = &resources.ReleaseUpdater{Releases: selfupdate.Runsheet{}, Current: version.Resolved(), Exe: meshBinary()}
		}
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		// the pidfile under ~/.mesh/node-v1: SIGUSR1 (`mesh node drain`)
		// drains — no new lease, Mesh told, the running leases finish,
		// and Run ends nil so the process exits 0 and its service
		// manager starts the binary on disk. SIGTERM stays the fast stop.
		state, err := v1RunState()
		if err != nil {
			return err
		}
		pid := os.Getpid()
		if err := v1Started(state, pid); err != nil {
			return fmt.Errorf("mesh node run: pidfile: %w", err)
		}
		// nothing the node writes there outlives it: a status or a marker
		// arriving as Run ends is dropped once the state is removed
		var stateMu sync.Mutex
		stopped := false
		defer func() {
			stateMu.Lock()
			defer stateMu.Unlock()
			stopped = true
			v1Stopped(state, pid)
		}()
		rt.OnStatus = func(st nodev1.Status) {
			stateMu.Lock()
			defer stateMu.Unlock()
			if stopped {
				return
			}
			if err := writeV1Status(state, st); err != nil {
				logger.Printf("status: %v", err)
			}
		}
		rt.OnTrailerStripped = func(n int) {
			if err := state.NoteTrailerStripped(time.Now(), n); err != nil {
				logger.Printf("trailer count: %v", err)
			}
		}
		defer onDrainSignal(func() {
			stateMu.Lock()
			wait := takeV1DrainWait(state)
			if !stopped {
				if err := state.MarkDraining(); err != nil {
					logger.Printf("draining marker: %v", err)
				}
			}
			stateMu.Unlock()
			rt.Drain("`mesh node drain` asked", wait)
		})()
		// SIGHUP is shared: `mesh node set` sends it for a live reload,
		// `mesh node upgrade` sends it to hand every lease off
		// and restart. node.upgrade-ask, written only by the latter
		// right before it signals, is what tells them apart (adr-044,
		// both amendments).
		defer onRestartSignal(func() {
			if takeV1UpgradeAsk(state) {
				// leaves every running lease where it is: UpgradeSignal
				// writes each one's hand-off for the new process
				// (already swapped onto disk) to adopt, then exits --
				// never by cancelling ctx, which would end every lease
				// (adr-009's restart).
				rt.UpgradeSignal("`mesh node upgrade` asked")
				return
			}
			select {
			case capacityReload <- struct{}{}:
			default:
			}
			select {
			case sandboxLimitsReload <- struct{}{}:
			default:
			}
			select {
			case buildCacheReload <- struct{}{}:
			default:
			}
			select {
			case supervisorReload <- struct{}{}:
			default:
			}
		})()
		if nodeRunSandbox {
			if !nodeRunActors {
				return errors.New("mesh node run: --sandbox runs each lease's pod as its job actor's: it needs --actors")
			}
			sb, err := nodeRunPods(ctx, logger)
			if err != nil {
				return err
			}
			// the session runs in the lease's pod, and so do run_suite's
			// steps: never on the host
			rt.Pods, rt.HostSuites = sb, false
			// each lease's CPU and memory peaks, read from its containers'
			// cgroups (usage.go)
			if pm, ok := nodeRunSandboxRuntime.(*sandbox.Podman); ok {
				rt.Meter = nodev1.PodmanMeter{Podman: pm}
			}
			// --sandbox with no explicit --relay-sidecar defaults it on:
			// a sandboxed lease with no sidecar names none to adopt
			// across a restart (adopt.go), so the sidecar is the one
			// adoptable shape. An explicit --relay-sidecar=false is
			// still honoured, never forced on.
			relaySidecar := nodeRunRelaySidecar
			if !cmd.Flags().Changed("relay-sidecar") {
				relaySidecar = true
			}
			rt.RelaySidecar = relaySidecar
		} else if nodeRunMacLane {
			sb, err := nodeRunMacLanePods(ctx, logger)
			if err != nil {
				return err
			}
			// the session runs as the lease's own macOS user, and so do
			// run_suite's steps: never on the node's own operator account
			rt.Pods, rt.HostSuites = sb, false
		} else if nodeRunRelaySidecar {
			return errors.New("mesh node run: --relay-sidecar runs each lease's relay in its pod: it needs --sandbox")
		}
		if nodeRunBeforeRun != nil && nodeRunBeforeRun(rt) {
			return nil
		}
		err = rt.Run(ctx)
		if errors.Is(err, nodev1.ErrRestartForUpdate) {
			// exit 0: the service manager starts the binary now in place
			logger.Printf("updated; exiting for the service manager to start the new binary")
			return nil
		}
		if err != nil && !errors.Is(err, context.Canceled) {
			return err
		}
		return nil
	},
}

// meshAPIURL is Mesh's v1 API: --url, else MESH_API_URL, else
// api.projectmesh.io.
func meshAPIURL() string {
	if v := strings.TrimSpace(nodeRunURL); v != "" {
		return v
	}
	if v := strings.TrimSpace(os.Getenv("MESH_API_URL")); v != "" {
		return v
	}
	return meshapi.DefaultURL
}

// gitUpstream is the git host a lease's relay reaches on its minted
// token: --git-upstream, else MESH_GIT_UPSTREAM, else GitHub (empty).
// Mesh's e2e rig points it at its fake GitHub.
func gitUpstream() string {
	if v := strings.TrimSpace(nodeRunGitHost); v != "" {
		return v
	}
	return strings.TrimSpace(os.Getenv("MESH_GIT_UPSTREAM"))
}

// nodeRunSigstore is the Fulcio and Rekor a lease's node tools sign
// their records through (Mesh v1 spec, "Evidence signing"):
// --fulcio-url and --rekor-url, else MESH_FULCIO_URL and MESH_REKOR_URL,
// else node.yaml's `sigstore: {fulcio_url, rekor_url}` (the legacy
// node's, which dl360 sets to its own Fulcio and Rekor on loopback).
// None leaves every record signed by the node's key, marked
// node-signed.
func nodeRunSigstore(logger *log.Logger) *sigstore.Signer {
	fulcio, rekor := strings.TrimSpace(nodeRunFulcioURL), strings.TrimSpace(nodeRunRekorURL)
	if fulcio == "" {
		fulcio = strings.TrimSpace(os.Getenv("MESH_FULCIO_URL"))
	}
	if rekor == "" {
		rekor = strings.TrimSpace(os.Getenv("MESH_REKOR_URL"))
	}
	if fulcio == "" && rekor == "" {
		if cfg, err := node.LoadSettings(); err == nil {
			fulcio, rekor = cfg.Sigstore.FulcioURL, cfg.Sigstore.RekorURL
		}
	}
	s := &sigstore.Signer{FulcioURL: fulcio, RekorURL: rekor}
	if !s.Enabled() {
		logger.Printf("sigstore: no Fulcio and Rekor: node tools sign their records with the node's key, marked node-signed")
		return nil
	}
	logger.Printf("sigstore: node tools sign their records through %s and log them in %s", fulcio, rekor)
	return s
}

// nodeRunTripline is node.yaml's tripline: config (the legacy node's
// Config.Tripline; node.LoadSettings already puts MESH_TRIPLINE_DSN in
// force over its dsn at load), wired onto this run the same fail-soft
// way every runtime wires a Reporter (tripline.Build): no dsn, or a
// dsn this process cannot parse, is reporting off, never a reason to
// refuse to start. A failed node.yaml load is the same as none set.
func nodeRunTripline(slug string, logger *log.Logger) *tripline.Reporter {
	var cfg tripline.Config
	if settings, err := node.LoadSettings(); err != nil {
		logger.Printf("tripline: %v; no tripline dsn from node.yaml", err)
	} else {
		cfg = settings.Tripline
	}
	return tripline.Build(cfg, slug, version.Resolved(), logger.Printf)
}

// nodeRunHost is node.yaml's `host:` block (the legacy node's
// HostConfig), reimplemented as nodev1.Host and a nodev1.MachineProbe
// so the node backs off a hot or short-of-memory host too (Mesh v1
// spec amendment, "A node backs off a hot host"; nodev1 may not import
// internal/node itself, guard_test.go, so this package bridges the
// two). LoadPerCoreMax and PackageTempMaxC carry straight across;
// MinFreeMemory, a size or a percentage of total memory, is resolved
// to bytes by HostConfig.MemoryFloor on the platform probe's one-off
// read of total memory, when there is one — a size needs no total, and
// a percentage with none read falls back to HostConfig's own default.
// No `host:` block, or a failed node.yaml load, is a zero Host; the
// command still starts. The probe is independent of node.yaml: it is
// set whenever the platform has one (nil off Linux), since the gate
// does nothing with zero thresholds.
func nodeRunHost(logger *log.Logger) (nodev1.Host, nodev1.MachineProbe) {
	var cfg node.HostConfig
	if settings, err := node.LoadSettings(); err != nil {
		logger.Printf("host: %v; no host thresholds from node.yaml", err)
	} else {
		cfg = settings.Host
	}
	probe := node.HostMachine()
	host := nodev1.Host{LoadPerCoreMax: cfg.LoadPerCoreMax, PackageTempMaxC: cfg.PackageTempMaxC, CPUSomeAvg60Max: cfg.CPUSomeAvg60Max}
	// a load threshold set with no pressure threshold takes the pressure
	// default, so a host with PSI is judged by pressure (ADR-031)
	if host.LoadPerCoreMax > 0 && host.CPUSomeAvg60Max == 0 {
		host.CPUSomeAvg60Max = node.DefaultCPUSomeAvg60Max
	}
	if cfg.MinFreeMemory != "" {
		var total uint64
		if probe != nil {
			if reading, err := probe.Read(); err == nil {
				total = reading.MemTotal
			}
		}
		host.MinFreeMemory = cfg.MemoryFloor(total)
	}
	if probe == nil {
		return host, nil
	}
	return host, nodeRunMachineProbe{probe}
}

// nodeRunMachineProbe adapts the legacy node's MachineProbe (internal/node's
// own MachineReading, which carries more than the host gate needs) to
// nodev1.MachineProbe.
type nodeRunMachineProbe struct {
	probe node.MachineProbe
}

func (p nodeRunMachineProbe) Read() (nodev1.MachineReading, error) {
	r, err := p.probe.Read()
	return nodev1.MachineReading{
		Load1: r.Load1, CPUs: r.CPUs, MemAvailable: r.MemAvailable,
		PackageTempC: r.PackageTempC, HasTemp: r.HasTemp,
		CPUSomeAvg10: r.CPUSomeAvg10, CPUSomeAvg60: r.CPUSomeAvg60, HasCPUPressure: r.HasCPUPressure,
	}, err
}

// nodeRunSessionOf is --harness: the session a lease runs and the
// Harnesses the node registers with Mesh (ADR-044's amendment,
// "--harness codex"). claude-code, the default, is unchanged
// (internal/nodev1.ClaudeSession); codex is internal/nodev1.CodexSession,
// a streaming `codex app-server` session; harn is
// internal/nodev1.HarnSession, a streaming `harn -p` session on the same
// stream-json wire protocol as claude-code (ADR-044's amendment, "--harness
// harn"). An unrecognised value is refused here, before the registration
// or any session runs.
func nodeRunSessionOf(kind string, unattended bool, stderr io.Writer, logf func(string, ...any)) ([]string, nodev1.Session, error) {
	switch kind {
	case "", "claude-code":
		sess := &nodev1.ClaudeSession{Stderr: stderr, Logf: logf, Version: harnessBinaryVersion("claude")}
		if unattended {
			sess.ExtraArgs = []string{"--dangerously-skip-permissions"}
		}
		return []string{"claude-code"}, sess, nil
	case "codex":
		return []string{"codex"}, &nodev1.CodexSession{Stderr: stderr, Logf: logf, Version: harnessBinaryVersion("codex")}, nil
	case "harn":
		sess := &nodev1.HarnSession{Stderr: stderr, Logf: logf, Version: harnessBinaryVersion("harn")}
		if unattended {
			sess.ExtraArgs = []string{"--dangerously-skip-permissions"}
		}
		return []string{"harn"}, sess, nil
	default:
		return nil, nil, fmt.Errorf("mesh node run: --harness must be claude-code, codex or harn, not %q", kind)
	}
}

// harnessBinaryVersion is binary's own version ("2.1.0"), asked once at
// the node's start (`<binary> --version`, its first line's last field);
// "" when the binary is not on PATH or does not answer one, so a lease's
// finish simply reports no harness_version rather than fail to start.
func harnessBinaryVersion(binary string) string {
	out, err := exec.Command(binary, "--version").Output()
	if err != nil {
		return ""
	}
	fields := strings.Fields(strings.TrimSpace(strings.SplitN(string(out), "\n", 2)[0]))
	if len(fields) == 0 {
		return ""
	}
	return fields[len(fields)-1]
}

// nodeRunSessions is the node's harness registry: the --harness
// session under its own name, and a session of each other harness
// beside it — the Codex app-server session (CodexSession), claude -p
// (ClaudeSession) or harn -p (HarnSession) — for the leases a harness
// route sends to it.
func nodeRunSessions(own string, sess nodev1.Session, unattended bool, stderr io.Writer, logf func(string, ...any)) map[string]nodev1.Session {
	out := map[string]nodev1.Session{own: sess}
	for _, h := range []string{nodev1.HarnessClaudeCode, nodev1.HarnessCodex, nodev1.HarnessHarn} {
		if _, ok := out[h]; ok {
			continue
		}
		if _, s, err := nodeRunSessionOf(h, unattended, stderr, logf); err == nil {
			out[h] = s
		}
	}
	return out
}

// nodeRunRegistered are the harnesses the node registers: its --harness
// one, and every harness node.yaml's routes name at start (an either
// route names both); with no route, the --harness one alone, as before.
func nodeRunRegistered(own []string, routes []nodev1.HarnessRoute) []string {
	out := slices.Clone(own)
	for _, r := range routes {
		names := []string{r.Harness}
		if r.Harness == nodev1.HarnessEither {
			names = []string{nodev1.HarnessClaudeCode, nodev1.HarnessCodex}
		}
		for _, h := range names {
			if !slices.Contains(out, h) {
				out = append(out, h)
			}
		}
	}
	return out
}

// nodeRunPods is the sandbox each lease's session and services run in
// with --sandbox: rootless podman, as the legacy node's (mesh-specs ADR
// 007), on node.yaml's `sandbox:` settings — image, cpus, memory, pids,
// services' budget, registries, service timeout and tmpfs — with the
// mode on whatever node.yaml says, since the flag asked for it: no
// runtime that answers refuses to start, never a lease run unsandboxed.
// A node run as root refuses too: root podman against a node user's
// store poisons it (2026-10-16), and rootless is the only mode.
func nodeRunPods(ctx context.Context, logger *log.Logger) (*sandbox.Sandbox, error) {
	if os.Geteuid() == 0 {
		return nil, errors.New("mesh node run: --sandbox runs rootless podman as the node's own user; run the node as that user, never as root")
	}
	var c node.SandboxConfig
	if cfg, err := node.LoadSettings(); err == nil {
		c = cfg.Sandbox
	}
	c.Mode = node.SandboxOn
	sb, _, err := node.OpenSandbox(ctx, c, nodeRunSandboxRuntime, version.Resolved(), logger.Printf)
	if err != nil {
		return nil, fmt.Errorf("mesh node run: --sandbox: %w", err)
	}
	sb.Config.TZ = os.Getenv("TZ")
	return sb, nil
}

// nodeRunMacLanePods is the sandbox each lease's session and services
// run in with --mac-lane: the darwin Runtime (ADR-007's darwin
// amendment, internal/sandbox/darwin.go) -- a lease's own short-lived
// macOS user, made and deleted with dscl and confined by a
// sandbox-exec profile, rather than Podman's rootless pod, since a Mac
// mini has none. nodeRunMacLaneRuntime, when a test has set it,
// substitutes for the real runtime; otherwise sandbox.NewDarwinRuntime
// makes it (refusing off darwin, and without root -- the darwin
// runtime manages macOS accounts and must run as root itself, the
// opposite of nodeRunPods' rootless-podman refusal). node.yaml's
// `sandbox:` settings carry across the same as --sandbox's, with the
// mode forced on since the flag asked for it.
func nodeRunMacLanePods(ctx context.Context, logger *log.Logger) (*sandbox.Sandbox, error) {
	rt := nodeRunMacLaneRuntime
	if rt == nil {
		var err error
		rt, err = sandbox.NewDarwinRuntime()
		if err != nil {
			return nil, fmt.Errorf("mesh node run: --mac-lane: %w", err)
		}
	}
	var c node.SandboxConfig
	if cfg, err := node.LoadSettings(); err == nil {
		c = cfg.Sandbox
	}
	c.Mode = node.SandboxOn
	sb, _, err := node.OpenSandbox(ctx, c, rt, version.Resolved(), logger.Printf)
	if err != nil {
		return nil, fmt.Errorf("mesh node run: --mac-lane: %w", err)
	}
	sb.Config.TZ = os.Getenv("TZ")
	return sb, nil
}

// connectionsOf reads --connect's tenant/product pairs.
func connectionsOf(pairs []string) ([]meshapi.ConnectRequest, error) {
	var out []meshapi.ConnectRequest
	for _, p := range pairs {
		tenant, product, ok := strings.Cut(strings.TrimSpace(p), "/")
		if !ok || tenant == "" || product == "" || strings.Contains(product, "/") {
			return nil, fmt.Errorf("mesh node run: --connect is tenant/product, not %q", p)
		}
		out = append(out, meshapi.ConnectRequest{Tenant: tenant, Product: product})
	}
	return out, nil
}

// nodeRunCapacity is the capacity the node registers with Mesh. Slots 0
// is no slot limit (ADR-044 amendment, 2026-11-02): Mesh's take fits
// such a node on CPUs and memory alone, and so does its scheduler.
func nodeRunCapacity(cpus, memGB float64, slots int) meshapi.Capacity {
	return meshapi.Capacity{CPUs: cpus, MemGB: memGB, Slots: max(slots, 0)}
}

func init() {
	f := nodeRunCmd.Flags()
	f.StringVar(&nodeRunURL, "url", "", "Mesh's API (default $MESH_API_URL, else "+meshapi.DefaultURL+")")
	f.StringVar(&nodeRunName, "name", "", "the node's name (default the hostname)")
	f.StringVar(&nodeRunWorkRoot, "work-root", "", "where leases run (default ~/.mesh/v1)")
	f.StringVar(&nodeRunHarness, "harness", "", "the session each lease runs and the harness the node registers: claude-code (default), codex or harn")
	f.BoolVar(&nodeRunOnce, "once", false, "stop after the first lease ends")
	f.BoolVar(&nodeRunUnattended, "unattended", false, "run sessions with --dangerously-skip-permissions (trusted machines only)")
	f.Float64Var(&nodeRunCPUs, "cpus", 0, "CPUs offered (default all)")
	f.Float64Var(&nodeRunMemGB, "mem-gb", 0, "memory offered, in GB")
	f.IntVar(&nodeRunSlots, "slots", 1, "sessions at once; 0 is no slot limit, the node scheduled on CPUs and memory alone (with --actors-scheduler; without it the node still runs one lease at a time)")
	f.StringVar(&nodeRunGitHost, "git-upstream", "", "a test override: the git host every lease's relay reaches, whatever its brief's vendor and base_url name (default $MESH_GIT_UPSTREAM)")
	f.BoolVar(&nodeRunNoMirrors, "no-mirrors", false, "clone each lease's repository whole, keeping no per-tenant mirror under the work root")
	f.StringSliceVar(&nodeRunConnect, "connect", nil, "offer the node to a tenant for a product, tenant/product (repeatable); Mesh offers a node only its connections' jobs")
	f.StringVar(&nodeRunFulcioURL, "fulcio-url", "", "the Fulcio node tools' records are certified by (default $MESH_FULCIO_URL, else node.yaml's sigstore.fulcio_url)")
	f.StringVar(&nodeRunRekorURL, "rekor-url", "", "the Rekor node tools' records are logged in (default $MESH_REKOR_URL, else node.yaml's sigstore.rekor_url)")
	f.BoolVar(&nodeRunScheduler, "actors-scheduler", false, "the scheduler owns the node's capacity (ADR-044): leases hold their resources as scheduler leases, the node reports what is free on each take and runs up to --slots leases side by side (--slots 0: as many as its CPUs and memory hold)")
	f.IntVar(&nodeRunAccountSlots, "account-slots", 0, "with --actors-scheduler, sessions at once per model account (0 is unbounded)")
	f.Float64Var(&nodeRunAssistantCPUs, "assistant-reserve-cpus", 4, "with --actors-scheduler, CPUs kept for the assistant kinds alone (--assistant-kinds), admitted at once however full the node; at most a quarter of the node; node.yaml's v1.assistant_reserve.cpus wins")
	f.Float64Var(&nodeRunAssistantMemGB, "assistant-reserve-mem-gb", 8, "with --actors-scheduler, memory in GB kept for the assistant kinds alone; at most a quarter of the node; node.yaml's v1.assistant_reserve.mem_gb wins")
	f.StringVar(&nodeRunAdmitOn, "admit-on", nodev1.AdmitOnDeclared, "with --actors-scheduler, what a lease's own hold is admitted on: declared (its brief's declared size, as before) or requests (its CPU at its kind's learned request, its declared size still the hard cap; memory stays declared); node.yaml's v1.admit_on wins")
	f.Float64Var(&nodeRunValidationCPUs, "validation-reserve-cpus", 0, "with --actors-scheduler, CPUs kept for the validation kinds alone (--validation-kinds): builds, plans, reviews and every other kind never take them, and validations also use the general room beyond them; 0 keeps no reserve; all reserves together are at most three quarters of the node; node.yaml's v1.validation_reserve.cpus wins")
	f.Float64Var(&nodeRunValidationMemGB, "validation-reserve-mem-gb", 0, "with --actors-scheduler, memory in GB kept for the validation kinds alone; node.yaml's v1.validation_reserve.mem_gb wins")
	f.Float64Var(&nodeRunValidationPersonCPUs, "validation-person-cpus", 0, "of the validation reserve, CPUs only people's pull request validations (validate_for=<repo>:person) may use; node.yaml's v1.validation_reserve.person_cpus wins")
	f.Float64Var(&nodeRunValidationPersonMemGB, "validation-person-mem-gb", 0, "of the validation reserve, memory in GB only people's pull request validations may use; node.yaml's v1.validation_reserve.person_mem_gb wins")
	f.StringSliceVar(&nodeRunValidationKinds, "validation-kinds", []string{"validate", "evaluate"}, "the kinds the validation reserve is kept for (short names); node.yaml's v1.validation_reserve.kinds wins")
	f.StringSliceVar(&nodeRunAssistantKinds, "assistant-kinds", []string{"goal-chat", "assistant"}, "the kinds the assistant reserve is kept for (short names); none keeps no reserve; a dispatcher's lease always uses it; node.yaml's v1.assistant_reserve.kinds wins")
	f.IntVar(&nodeRunDispatcherCap, "dispatcher-cap", nodev1.DefaultDispatcherCap, "the most sub-agents one assistant dispatcher lease runs at once; its kind's own cap is held to it, and asks past it wait in the dispatcher's queue; node.yaml's v1.dispatcher_cap wins")
	f.BoolVar(&nodeRunActors, "actors", false, "run each lease as a job actor (ADR-044): it owns the lease's directory, room, grant and proxy, writes actor.json before each state change, releases everything however the lease ends, and hands back pod_killed a session killed from outside; a restarted node releases the actors it left")
	f.StringVar(&nodeRunSupervisor, "supervisor", "off", "with --actors, the supervisor (ADR-044): off; warn (or report) logs quiet sessions and what the minute's reconcile finds; cancel escalates a quiet session, then hands it back stalled, and removes pods, job directories and grants no actor holds; tidy removes pods, job directories and grants no actor holds like cancel, but never escalates or stalls a quiet session, as warn does not either. Once running, node.yaml's `v1.supervisor` key is read live (ADR-044 amendment, 2026-11-09): editing it and sending SIGHUP (as `mesh node set` does for capacity) changes the mode in force on the next Look or Reconcile, with no restart")
	f.DurationVar(&nodeRunQuietAfter, "quiet-after", 0, "with --supervisor, how long a session may show no progress before it is escalated, and again before it is stopped (default 15m)")
	f.BoolVar(&nodeRunSelfUpdate, "self-update", false, "keep the node on the newest release: drain, hand back node_update what still runs after 30 minutes, install the verified release and exit for the service manager to restart it")
	f.BoolVar(&nodeRunRelaySidecar, "relay-sidecar", false, "with --sandbox, run each lease's relay as a sidecar in its pod on the lease's credentials alone, the pod with no network but its loopback (projectmesh-io/api ADR 001 amendment \"relay sidecar\"); defaults on with --sandbox, since a lease with no sidecar cannot be adopted across a restart -- pass --relay-sidecar=false to run one unadoptable")
	f.BoolVar(&nodeRunValidateWithSession, "validate-with-session", false, "run each validate lease in a model session, as before 2026-11-25; by default the node builds the candidate, pushes it, runs every suite and writes the finish itself, with no model (ADR-044 amendment 2026-11-25)")
	f.BoolVar(&nodeRunValidateNoDiagnosis, "validate-no-diagnosis", false, "start no session to diagnose a red validation the node ran itself; by default one session, on the kind's cheapest model, reads the red's evidence and adds a diagnosis, never changing the result")
	f.BoolVar(&nodeRunSandbox, "sandbox", false, "with --actors, run each lease's session and its services (the checkout's .mesh/services.yml and the brief's pods) in a rootless podman pod of the lease's own, on node.yaml's sandbox settings and the brief's CPUs and memory; the relay is reached only through the lease's socket")
	f.BoolVar(&nodeRunMacLane, "mac-lane", false, "the macOS native lane (ADR-021): a Mac mini has no rootless podman, so each lease runs instead as its own macOS user on the darwin Runtime (adr-007's darwin amendment), and this node refuses, cannot_run, before any lease directory or pod is made, any lease of a kind outside node.yaml's v1.mac_lane.trusted_kinds (default mobile_build alone); mutually exclusive with --sandbox, which wires the same Runtime.Pods to rootless podman instead")
	nodeCmd.AddCommand(nodeRunCmd)
}
