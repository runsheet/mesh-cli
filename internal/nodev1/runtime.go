// Package nodev1 is the Mesh v1 node runtime, `mesh node run --api v1`
// (Mesh v1 spec, "The mesh-cli node"): it registers with Mesh, takes a
// lease, runs one harnessed session with the brief's product MCP
// servers through the lease's sessionproxy, renews the lease while the
// session runs, and finishes or hands back. It runs beside the legacy
// runtime (internal/node) and shares none of it: it speaks only
// internal/meshapi, and a guard test refuses any import of
// internal/gateway or internal/node.
//
// This is wave 0's minimal runtime: one lease at a time, a `claude -p`
// session. The job actor, scheduler and supervisor of wave 3 replace its
// loop.
package nodev1

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"projectmesh.io/mesh-cli/internal/actor"
	"projectmesh.io/mesh-cli/internal/githarden"
	"projectmesh.io/mesh-cli/internal/gitrelay"
	"projectmesh.io/mesh-cli/internal/meshapi"
	"projectmesh.io/mesh-cli/internal/nodetools"
	"projectmesh.io/mesh-cli/internal/resources"
	"projectmesh.io/mesh-cli/internal/sandbox"
	"projectmesh.io/mesh-cli/internal/scheduler"
	"projectmesh.io/mesh-cli/internal/secreport"
	"projectmesh.io/mesh-cli/internal/sessionproxy"
	"projectmesh.io/mesh-cli/internal/sigstore"
	"projectmesh.io/mesh-cli/internal/supervisor"
	"projectmesh.io/mesh-cli/internal/tripline"
)

// Runtime is one v1 node.
type Runtime struct {
	// API is Mesh, on the node's machine token.
	API *meshapi.Client
	// AssistantKinds are the kinds (short names, "goal-chat") the
	// scheduler's reserve is kept for (Scheduler.SetReserve; goal
	// one-assistant-dispatcher-per-org-answers-every-ask P1): their
	// leases ask for it, every take names it to Mesh, and a hot host
	// still takes them. None keeps no reserve.
	AssistantKinds []string
	// ValidationKinds are the kinds (short names, "validate",
	// "evaluate") the scheduler's validation reserve is kept for
	// (valreserve.go; goal
	// a-v1-node-reserves-room-for-validations-and-sizes-its-reserves-from-use
	// P1). None keeps no reserve.
	ValidationKinds []string
	// AdmitOn is what a lease's own hold of the scheduler asks for
	// (v1.admit_on, admiton.go): AdmitOnDeclared ("" too) its brief's
	// declared resources, AdmitOnRequests its learned CPU request.
	AdmitOn string
	// Meter reads the running containers' cgroups for each lease's CPU
	// and memory peaks (usage.go; P3 of the same goal); nil reads none,
	// and the node still counts its leases by kind.
	Meter UsageMeter
	// DispatcherCap is the most sub-agents one dispatcher lease runs at
	// once (dispatcher.go; goal one-assistant-dispatcher-per-org-
	// answers-every-ask P4): a kind's own cap is held to it. 0 is
	// DefaultDispatcherCap.
	DispatcherCap int
	// Node is what the node registers as; OS and Arch default to this
	// build's.
	Node meshapi.RegisterRequest
	// Connect are the (tenant, product) pairs the node offers itself to
	// once registered (runsheet ADR 066): Mesh offers a node only the
	// jobs of a product connected to it for the job's tenant, and accepts
	// an offer on creation when the keeper is the estate admin or owns the
	// tenant. An offer Mesh leaves waiting is logged, not fatal; one Mesh
	// refuses because the product has not published (404), or answers
	// 429 or 5xx to, is offered again in the background while the node
	// runs on its other connections (connect.go).
	Connect []meshapi.ConnectRequest
	// ConnectRetry is the first wait before a refused connection is
	// offered again; each wait doubles up to ConnectRetryMax. 1 minute
	// and 5 minutes when zero.
	ConnectRetry, ConnectRetryMax time.Duration
	// WorkRoot holds each lease's directory, leases/<lease_id>.
	WorkRoot string
	// SocketRoot is where each lease's sessionproxy socket directory is
	// made: a short path, since a unix socket's is bounded. When empty,
	// $XDG_RUNTIME_DIR/mesh, else mesh-<uid> in the temporary directory,
	// else /tmp/mesh-<uid>: the first whose socket path fits
	// (leaseSocketDir).
	SocketRoot string
	// MeshBinary is this mesh executable: the session reaches each proxied
	// server through its `mcp-relay --socket`.
	MeshBinary string
	// StopRefusals is how many times a one-shot session's Stop hook
	// refuses its end while its finish tool is owed (stophook.go);
	// DefaultStopRefusals when zero.
	StopRefusals int
	// Session runs each lease's session: the node's own harness's
	// (--harness), and every lease's when Sessions is empty.
	Session Session
	// Sessions are the node's harness registry, a session by harness
	// name (claude-code, codex): a lease runs on the one its brief's
	// harness names (harnessroute.go). Empty, every lease runs on
	// Session, as before harness routes.
	Sessions map[string]Session
	// HarnessRoutesPath is node.yaml, whose v1.harness_routes the node
	// reads again before every take (harnessroute.go); "" sets none.
	HarnessRoutesPath string
	// HarnPin is the harn binary's version and checksum this node
	// trusts (harnessroute.go); nil, or either field blank, refuses
	// every harn lease at claim, naming that no harn pin is configured.
	HarnPin *HarnPin
	// MacLane, set, runs this node's macOS native lane (`mesh node run
	// --mac-lane`; ADR-021, goal a-mac-node-builds-ios-and-android-apps
	// item 2, maclane.go): a lease of a kind MacLaneTrustedKinds does
	// not name is refused cannot_run before its lease directory or pod
	// is made, naming that the kind is not a trusted build kind for the
	// macOS lane — a Mac mini with no rootless Podman (adr-007's darwin
	// amendment) has no sandboxed fallback to run it in instead. Off,
	// every kind is unaffected by this gate.
	MacLane bool
	// MacLaneTrustedKinds are the kinds (short names) MacLane admits;
	// node.yaml's v1.mac_lane.trusted_kinds (maclane.go,
	// ReadMacLaneTrustedKinds), or DefaultMacLaneTrustedKinds with none
	// configured.
	MacLaneTrustedKinds []string
	// MacKeychain makes and tears down a lease's own temporary keychain
	// for its signing certificate (macsigning.go, goal
	// a-mac-node-builds-ios-and-android-apps item 3); a securityKeychain,
	// shelling out to a Mac's own `security`, with none set.
	MacKeychain macKeychain
	// LatchkeyHTTP reaches Latchkey for a lease's session tokens and git
	// tokens; a plain client when nil.
	LatchkeyHTTP *http.Client
	// GitUpstream, when set, is the git host every lease's relay reaches
	// whatever its brief names — a test's fake vendor; else each lease's
	// grant reaches its brief's vendor and base.
	GitUpstream string
	// GitHTTP, when set, is how the in-process git relay reaches each
	// lease's code host — a test's, dialling a fake host over TLS; a
	// plain client when nil.
	GitHTTP *http.Client
	// ModelUpstreams, when set, are the origins a lease's model relay
	// reaches by provider (anthropic, openai) — a test's fake model; else
	// $MESH_MODEL_UPSTREAM_<PROVIDER>, else each provider's API.
	ModelUpstreams map[string]string
	// SecurityEvery is how often a lease's security reports are sent;
	// secreport.DefaultEvery when zero (security.go).
	SecurityEvery time.Duration
	// RegistryHTTP, when set, is how the in-process relay reaches a
	// lease's registry — a test's fake registry; else a plain client.
	RegistryHTTP *http.Client
	// EgressDial, when set, is how a lease's egress tunnel reaches an
	// allowed host — a test's fake host; else the host's public address.
	EgressDial func(ctx context.Context, network, addr string) (net.Conn, error)
	// EgressUpstream, when set, carries the requests a lease's tunnel
	// terminates (intercept.go) to their host — a test's, trusting its
	// fake registry; else the tunnel's own, on the system roots.
	EgressUpstream http.RoundTripper
	// federationHTTP and federationCheck are how a lease's federation
	// targets are traded at the cloud (federation.go): a plain client and
	// cloudURL when nil. Unexported: only this package's tests point
	// them at fake clouds; no build or configuration can.
	federationHTTP  *http.Client
	federationCheck func(raw, host string) (*url.URL, error)
	// SigningKey is the node's ed25519 key, whose public half it
	// registers: a node tool's record is signed with it when Fulcio or
	// Rekor cannot be used.
	SigningKey ed25519.PrivateKey
	// Sigstore is the node's Fulcio and Rekor: a node tool's record is
	// signed keylessly through them as the lease's session. Nil signs
	// every record with SigningKey, marked node-signed.
	Sigstore *sigstore.Signer
	// NoMirrors clones each lease's repository whole, keeping no mirror
	// of it between leases (wave 2.8's per-tenant mirrors are on by
	// default, under WorkRoot/mirrors).
	NoMirrors bool
	// MirrorsUnusedFor is how long a mirror no lease uses is kept; 14
	// days when zero.
	MirrorsUnusedFor time.Duration
	// Once stops the runtime after its first lease ends.
	Once bool
	// Logf hears the runtime's lines; nothing is logged when nil.
	Logf func(format string, args ...any)
	// Tripline sends this node's failures to Tripline (ADR-034), wired
	// by mesh node run from node.yaml's tripline: config
	// (tripline.Build). A nil Tripline, and one made with no DSN or
	// disabled, is a disabled Reporter: every method is safe and sends
	// nothing.
	Tripline *tripline.Reporter
	// HeartbeatEvery, when set, is the heartbeat's period whatever Mesh
	// names; else Mesh's heartbeat_every_s, else 30 s.
	HeartbeatEvery time.Duration
	// Backoff is the wait after a failed take; 5 s when zero.
	Backoff time.Duration
	// Scheduler, when set, owns the node's capacity (ADR-044, PR 3.1;
	// `--actors-scheduler`): each lease holds its resources there, the
	// node reports what is free on every take and runs its leases side
	// by side, a slot each. Nil runs one lease at a time.
	Scheduler *scheduler.Scheduler
	// lanes is the validation lanes each lease runs, for its hand-off
	// (admit.go).
	lanes laneBook
	// Actors runs each lease as a job actor (ADR-044, PR 3.2; `--actors`):
	// it owns everything the lease uses, writes actor.json before each
	// state change, recovers a panic into its release, and hands back
	// pod_killed a session or pod killed from outside. At start the node
	// releases what actors a stopped node left behind.
	Actors bool
	// Sandbox, when set, is where a job actor makes its lease's pod for
	// the brief's pods (each a sidecar) and watches its agent; PodImage
	// is the image its network rules load from.
	Sandbox  sandbox.Runtime
	PodImage string
	// ImageDigestOf, set by a test, replaces the real podman image
	// inspect (sandbox.ImageDigest) a sandboxed lease's finish reports
	// as its image_digest; nil asks the real one, cached per image
	// (imageDigestOf, lease.go).
	ImageDigestOf func(ctx context.Context, ref string) (string, error)
	// HostSuites is the explicit opt-in to run_suite running its steps
	// on the host when the lease has no pod: only for a node whose
	// sessions themselves run on the host, unsandboxed (dev, test, a node
	// without --sandbox). A node with a Sandbox never does, whatever this
	// says; the zero value never does (podsuites.go).
	HostSuites bool
	// ValidateWithSession keeps a validate lease in a session, as before
	// 2026-11-25 (`--validate-with-session`): the session builds, pushes
	// and runs the suites with the node's tools and writes the finish.
	// The zero value has the node do all of it itself, with no model
	// (validatelease.go, ADR-044 amendment 2026-11-25).
	ValidateWithSession bool
	// NoValidateDiagnosis leaves a red validation the node ran itself
	// undiagnosed (`--validate-no-diagnosis`): no session at all. The
	// zero value starts one session, on the kind's cheapest model, to
	// diagnose each red (validatelease.go).
	NoValidateDiagnosis bool
	// onFrozen, set by a test, hears a red machine validation's result
	// as it stood before its diagnosis session started.
	onFrozen func(json.RawMessage)
	// SuiteWait is how long a run_suite call waits on its run before it
	// answers the run's handle for the session to poll
	// (nodetools.DefaultSuiteWait when zero; ADR-049).
	SuiteWait time.Duration
	// Pods, when set, runs each lease's session and its services in a
	// rootless pod of the lease's own (`--sandbox`, podsession.go): the
	// checkout's .mesh/services.yml and the brief's pods as sidecars, the
	// agent on the brief's CPUs and memory, the relay reached only
	// through the lease's socket. Its Runtime is the node's Sandbox.
	Pods *sandbox.Sandbox
	// RelaySidecar, with Pods, runs each lease's relay as a sidecar in
	// its pod on the lease's credentials alone, the pod with no network
	// but its loopback (relaypod.go; `--relay-sidecar`). Off, the relay
	// is the node's own, as before.
	RelaySidecar bool
	// PodWatchEvery is how often an actor reads its pod's agent; 5 s
	// when zero.
	PodWatchEvery time.Duration
	// SupervisorMode runs the supervisor over the actors (ADR-044, PR
	// 3.3; `--supervisor`): warn logs quiet sessions and what the
	// reconcile finds, cancel escalates a quiet session, then stops it
	// stalled, and removes what no actor holds. Off, or no Actors, runs
	// none. QuietAfter is how long a session may be quiet (15 minutes
	// when zero); SuperviseEvery and ReconcileEvery are how often it
	// looks (15 s) and reconciles (a minute).
	SupervisorMode supervisor.Mode
	// TenantCache, set, is the node's per-tenant GOMODCACHE/npm/pnpm
	// and Terraform plugin cache (cache.go, goal
	// a-v1-lease-starts-from-a-warm-cache item 1): a lease's pod gets
	// its tenant's as a read-only overlay, this lease's own writes
	// landing in its own upper dir, never another lease's or another
	// tenant's (cachemount.go, item 2; toolcache.go). Nil defaults to
	// NewTenantCache(WorkRoot, CacheConfig{}) at first use.
	TenantCache *TenantCache
	// BuildCache is the node's one Go build cache (GOCACHE), mounted
	// read-write and identical across every tenant's leases, since it is
	// keyed by content and safe to share; "" defaults to
	// WorkRoot/build-cache (cachemount.go's buildCacheDir), pinned there
	// by Run before the build-cache watcher starts.
	BuildCache string
	// CacheMountProbe, set, replaces probeCacheMountOnce's own check of
	// whether the runtime's `--mount type=overlay` is refused
	// (*sandbox.CacheMountUnsupportedError, cachemount.go) — for tests.
	// refused true turns off every tenant cache overlay for the rest of
	// this process's leases; nil runs the real probe against Sandbox,
	// or none at all with no Sandbox.
	CacheMountProbe func(ctx context.Context) (refused bool, err error)
	// Updater, when set, keeps the node on the newest release (PR 3.4;
	// `--self-update`): every UpdateEvery (10 minutes) it looks, and a
	// newer release drains the node, waits DrainWait (30 minutes) for
	// its leases, hands back node_update what still runs, installs, and
	// ends Run with ErrRestartForUpdate.
	Updater     resources.Updater
	UpdateEvery time.Duration
	DrainWait   time.Duration
	// OnStatus, when set, hears the node's status (drain.go) at each
	// heartbeat, as a lease starts or ends, and as the node drains: the
	// command leaves it for `mesh node status`.
	OnStatus func(Status)
	// OnTrailerStripped, when set, hears how many commits a lease's push
	// tool stripped a Claude co-author trailer from
	// (nodetools.Push.OnTrailerStripped): the command counts them for
	// `mesh node status`.
	OnTrailerStripped func(n int)
	// DrainTick is how often a drain with a wait looks whether it is up
	// (a second when zero).
	DrainTick      time.Duration
	QuietAfter     time.Duration
	SuperviseEvery time.Duration
	ReconcileEvery time.Duration

	// SupervisorConfigPath, when set, is node.yaml's path: the
	// supervisor-mode watcher (ADR-044 amendment, 2026-11-09) rereads
	// its `v1.supervisor` key every SupervisorPoll and on
	// SupervisorReload, and calls the running supervisor's SetMode on
	// what it reads when it differs from the mode last applied. Off
	// (no watcher) when empty; a no-op with no supervisor already
	// running (SupervisorMode was off, or Actors is off) since there
	// is then nothing to retune.
	SupervisorConfigPath string
	// SupervisorPoll is how often the watcher rereads
	// SupervisorConfigPath; a minute when zero.
	SupervisorPoll time.Duration
	// SupervisorReload, when set, wakes the watcher for an immediate
	// reread, as CapacityReload does; nil runs the poll alone.
	SupervisorReload <-chan struct{}

	// CapacityConfigPath, when set, is node.yaml's path: the capacity
	// watcher (ADR-044 amendment, 2026-11-03) rereads its `v1.capacity`
	// section every CapacityPoll and on CapacityReload, and calls
	// SetCapacity on what it reads when it differs from the node's
	// current total. Off (no watcher) when empty.
	CapacityConfigPath string
	// CapacityPoll is how often the watcher rereads CapacityConfigPath;
	// a minute when zero.
	CapacityPoll time.Duration
	// CapacityReload, when set, wakes the watcher for an immediate
	// reread — the command that starts the node wires it to a signal
	// (SIGHUP); nil runs the poll alone.
	CapacityReload <-chan struct{}

	// SandboxLimitsConfigPath, when set and Pods is set, is node.yaml's
	// path: the sandbox-limits watcher (ADR-007 amendment, 2026-11-03)
	// rereads its top-level `sandbox` section every SandboxLimitsPoll
	// and on SandboxLimitsReload, and calls Pods.SetAgentLimits on what
	// it reads when it differs from Pods' current AgentLimits — a pod
	// already running keeps its own. Off (no watcher) when empty.
	SandboxLimitsConfigPath string
	// SandboxLimitsPoll is how often the watcher rereads
	// SandboxLimitsConfigPath; a minute when zero.
	SandboxLimitsPoll time.Duration
	// SandboxLimitsReload, when set, wakes the watcher for an immediate
	// reread, as CapacityReload does; nil runs the poll alone.
	SandboxLimitsReload <-chan struct{}

	// Host, with Machine, is the floor the node backs off from (Mesh v1
	// spec amendment, "A node backs off a hot host"): checked once per
	// pass through Run's take loop, before every take, never against a
	// lease already running. LoadPerCoreMax left zero never gates on
	// load; MinFreeMemory left zero never gates on memory. Reimplemented
	// here, independent of the legacy node's MachineProbe/HostConfig,
	// since nodev1 may not import internal/node (guard_test.go).
	Host    Host
	Machine MachineProbe

	// Pressure, when set, is the priority-based admission gate
	// (pressure.go): runLease refuses a take of the kind it names
	// (Refuse) the moment it has one in hand, the same shape room has
	// no room for a lease already uses. Its own watcher
	// (watchPressure, freeze.go) also freezes and thaws a running
	// lease under the same reading, when PressureSettings.Freezable
	// allows it. Nil gates nothing.
	Pressure *PressureGate
	// PressurePoll is how often watchPressure reads Pressure to decide
	// whether to freeze or thaw a lease; 5s when zero.
	PressurePoll time.Duration
	// FinishRetryEvery is how often report (lease.go's keepFinishing)
	// retries a Finish Mesh refused for any reason but a stale
	// generation or the lease being gone — most often a 400 naming a
	// field Mesh's own schema does not know yet, the node ahead of a
	// Mesh deploy (goal a-finished-jobs-result-is-never-lost): the
	// lease is held and its kind gated (finishGateReason, below) from
	// taking a new lease until a retry succeeds, so the session's one
	// result is neither lost nor finished twice. A minute when zero.
	FinishRetryEvery time.Duration

	// HostProbe, when set, reads the host's load, memory and CPU
	// pressure, package temperature, and disk at the lease path
	// (WorkRoot) and the cache path (diskGatePath) once a minute (Mesh
	// v1 spec amendment, "A node reports its host's cpu, memory, disk
	// and temperature"): WatchHost caches the reading and keeps it with
	// the last 59 before it, at most 60 kept, independent of hostGate's
	// simpler Machine above and of whether a lease take happens that
	// tick. Defaulted to ProcHostProbe{Root: "/"} at Run when nil.
	HostProbe HostProbe
	// HostProbePoll is how often HostProbe is read; a minute when zero.
	HostProbePoll time.Duration

	// BuildCacheConfigPath, when set, is node.yaml's path: the build
	// cache watcher (ADR-044 amendment, goal
	// a-nodes-build-cache-stays-under-its-size) rereads its top-level
	// `cache` section every BuildCachePoll and on BuildCacheReload,
	// evicts BuildCache's least-recently-used entries toward
	// cache.max_gb, and keeps cache.min_free_gb as diskGate's floor.
	// Off (no watcher) when empty.
	BuildCacheConfigPath string
	// BuildCachePoll is how often the watcher rereads
	// BuildCacheConfigPath; a minute when zero.
	BuildCachePoll time.Duration
	// BuildCacheReload, when set, wakes the watcher for an immediate
	// reread, as CapacityReload does; nil runs the poll alone.
	BuildCacheReload <-chan struct{}
	// Disk reads free space for diskGate and for ReadBuildCacheConfig's
	// own default of cache.max_gb; nil never gates and reads no
	// default, so a node with no Disk set defaults max_gb to 0 (no
	// cap) and never gates on disk. Defaulted to FSDiskProbe{} at Run
	// when BuildCacheConfigPath is set and Disk is nil.
	Disk DiskProbe

	// LookPath, when set, finds a toolchain's or nvidia-smi's binary on
	// PATH, so Run probes Node.Tools and Node.GPU before registering
	// (Mesh v1 spec amendment, "A node reports its toolchains and
	// GPU"). Nil probes nothing, leaving Tools and GPU as the caller
	// set them (an empty Tools, nil GPU, by default). The real `mesh
	// node run` sets it to exec.LookPath.
	LookPath func(file string) (string, error)
	// ToolRun runs a probed toolchain's or nvidia-smi's version
	// command; nil defaults to ExecToolRunner when LookPath is set.
	ToolRun ToolRunner

	// gitBridgePort, set, is a lease pod's git bridge port in place of
	// podGitPort: tests, whose fake pods share the host's loopback.
	gitBridgePort int

	nodeID  string
	relay   *gitrelay.Server
	mirrors *resources.Mirrors
	// sup is the running supervisor (supervisor() built it, when
	// Actors and SupervisorMode made one); set once in Run, before
	// WatchSupervisor's goroutine starts, so it needs no lock to read
	// there. Nil when no supervisor runs.
	sup *supervisor.Supervisor
	mu  sync.Mutex
	// leases are the leases in flight, each its own record (the job
	// actor's, under --actors): the node keeps no other in-flight state
	// of a lease (ADR-044; guard_test.go)
	leases actor.Registry[*running]
	// reserveNeed is the largest lease the assistant's reserve [0] and
	// the validation reserve [1] have held (takeReserved)
	reserveNeed [2]scheduler.Capacity
	// usage is what each kind's leases used and how many ran at once
	// (usage.go): the kinds', never a lease's in-flight state
	usage usageBook
	// now is the clock a command step's progress is read on and
	// stepBeat how often a call in flight says it is still running
	// (stepprogress.go): time.Now and stepProgressEvery but in a test.
	now      func() time.Time
	stepBeat time.Duration
	// injected are the live leases' injected values, which every log
	// line and report redacts (canary.go); each lease's own, gone with it
	injectedMu sync.Mutex
	injected   []*injectedValues
	// accounts are the model accounts' latest standing, from their
	// sessions' rate-limit readings, for the heartbeat (accounts.go)
	accounts map[string]*accountReading
	// routes are node.yaml's harness routes as last read
	// (harnessroute.go), under their own lock
	routes routesCache
	// digestRef and digest are the image last asked for its digest and
	// its answer (imageDigestOf, lease.go): a PodImage other than
	// digestRef is asked again rather than reusing the old one's.
	digestRef, digest string
	// noProvider is set once Mesh refused a usage report's provider
	// (lease.go's postUsage): later reports leave it out
	noProvider atomic.Bool
	// hostGateReason is the host gate's current reason, "" when open, so
	// noteHostGate logs only a crossing, never the same state twice
	hostGateReason string
	// diskGateReason is the disk gate's current reason, "" when open, so
	// noteDiskGate logs only a crossing, never the same state twice
	diskGateReason string
	// finishGates are the job kinds currently refused a new take because
	// a held lease's Finish is refused and not yet retried successfully
	// (lease.go's keepFinishing/setFinishGate/clearFinishGate), keyed by
	// kind, under mu like hostGateReason. Not a lease's own in-flight
	// state (ADR-044's leases registry already holds that): a kind
	// outlives any one lease, and a lease held open by a retry is still
	// in leases the whole time.
	finishGates map[string]string
	// hostReading is HostProbe's last reading, and hostHistory the last
	// 60 of them kept, oldest first (WatchHost); the zero value and nil
	// before the first tick, or with no HostProbe set. hostRead is true
	// once WatchHost has cached a reading, so the heartbeat and
	// Status/DrainLines send and show nothing before the first tick
	// rather than a misleading zero reading.
	hostReading MachineReading
	hostHistory []MachineReading
	hostRead    bool
	// hostTicks, set, replaces WatchHost's own ticker: a test's
	// simulated minutes.
	hostTicks <-chan time.Time
	// buildCacheConfig is node.yaml's `cache` section as WatchBuildCache
	// last read it; diskGate's MinFreeGB floor and evictBuildCache's own
	// MaxGB cap.
	buildCacheConfig BuildCacheConfig
	drain            bool
	// cacheMountProbed and cacheMountOff are probeCacheMountOnce's own
	// state (cachemount.go): probed guards the one-time check, off is
	// true once the runtime's `--mount type=overlay` is found refused,
	// after which leaseCacheMounts builds no tenant cache overlay for
	// any lease of this process (goal
	// the-warm-cache-mounts-on-the-nodes-podman).
	cacheMountProbed bool
	cacheMountOff    bool
	// toolCacheHits and toolCacheMisses are leaseToolCacheMounts' own
	// lifetime count (toolcache.go, Status's ToolCache): a lease whose
	// pod opens against its tenant's already warm Terraform plugin
	// cache bumps toolCacheHits, one opening against an empty or
	// not-yet-made cache bumps toolCacheMisses.
	toolCacheHits   int
	toolCacheMisses int
	// refusedHosts are the dependency fetches a machine validation's own
	// steps named refused (validatelease.go's refusedFetchHosts,
	// noteRefusedFetch), each with when (r.clock()); Status's
	// RefusedHosts counts them for the last 24 hours alone, trimming
	// anything older every time it is read (drain.go's
	// refusedHostsLocked), so a host ages out silently rather than on
	// its own timer.
	refusedHosts []refusedHostEvent
	// drained closes when the node drains, waking a take or a wait for a
	// slot; drainSince, drainReason and handBackAt are the drain as
	// `mesh node status` shows it, askedDrain says the operator's drain
	// (Drain) asked it, and handedBack that its wait is spent
	drained     chan struct{}
	drainSince  time.Time
	drainReason string
	handBackAt  time.Time
	askedDrain  bool
	handedBack  bool
	// telling is the operator's drain told to Mesh, which Run waits for
	telling sync.WaitGroup
	// updating is a drain the self-update asked for; updated closes when
	// it ends, holding the version it installed
	updating bool
	updated  chan string
	// adoptScanned and adoptPending are the start-up hand-off adoption's
	// own progress, apart from adoptHandoffs' synchronous "N of M" log
	// line (adopt.go): adoptScanned is set once adoptHandoffs has read
	// the leases directory and spawned one adoptOne goroutine per
	// hand-off found, adoptPending the count of those still deciding.
	// Status reads them to say whether adoption is still in flight,
	// since a lease newly visible in leases is not by itself proof that
	// every hand-off's adoption has finished (ADR-044's amendment, a v1
	// node reports the adopted count only once adoption completes).
	adoptScanned bool
	adoptPending int
	// upgrading is set once, by Upgrade, before it takes its snapshot of
	// every live lease to hand off (handoff.go): a one-way flag for the
	// rest of this process's life, never reset. admitLease reads it
	// under the same r.mu Upgrade holds for its whole body, so a lease
	// taken concurrently with an upgrade either joins Upgrade's snapshot
	// (its admitLease ran first) or is refused outright (Upgrade ran
	// first) -- never silently missing from both the hand-off and
	// r.leases, which would otherwise leave its actor.json orphaned for
	// the next process to hand back node_restart (adr-044's amendment,
	// 2026-12-14).
	upgrading bool
	// takeIdle is open while the claim loop's take is in flight, nil
	// between takes; Upgrade waits for it to close (handoff.go's
	// beginTake/endTake).
	takeIdle chan struct{}
}

// running is one lease in flight.
type running struct {
	cancel     context.CancelCauseFunc
	progressAt time.Time
	// stepAt is when a command step last moved progressAt
	// (stepprogress.go), which it does at most once a
	// stepProgressEvery; step is what it was doing then.
	stepAt time.Time
	step   string
	// cancelled is why Mesh cancelled the lease, once it has
	cancelled string
	// mailbox reaches the lease's live session; turnTool is the brief's
	// turn tool as the session names it (turnToolFor), to read a turn
	// with.
	mailbox  *Mailbox
	turnTool string
	// asks are a dispatcher lease's asks (dispatcher.go): its turns of
	// kind ask go there, not to the mailbox, and its turns_seen is theirs.
	// nil for any other lease.
	asks *askQueue
	// jobID is the lease's job, for the thread sweep (thread.go); kind
	// its kind and started when the node took it, for the status.
	jobID   string
	kind    string
	started time.Time
	// peaks are its containers' CPU and memory peaks as read so far
	// (usage.go)
	peaks leasePeaks
	// actor is the lease's job actor, under --actors; pod its pod, and
	// escalatedAt when the supervisor last escalated it for quiet.
	actor       *actor.Actor
	pod         string
	escalatedAt time.Time
	// access are the relay's AccessRecords of the lease, posted to Mesh
	// when it ends.
	access []meshapi.AccessRecord
	// security reports what the lease's relay saw (security.go). Each
	// relay hook holds it from its making, so a relay closing after the
	// record has gone still reports, until the release's flush.
	security *secreport.Reporter
	// brief is the lease's own brief; intercepts whether its tunnel
	// terminates TLS on a CA this process minted and holds nowhere but
	// memory; pushHeads where its job found its push_to; sock its own
	// sessionproxy socket. An upgrade hands an intercepting lease back
	// rather than writing these to its hand-off file (handoff.go).
	brief      *meshapi.Brief
	intercepts bool
	pushHeads  map[string]string
	sock       string
	// sidecarDir is the lease's relay sidecar's socket directory
	// (relaypod.go), "" without a sidecar; a start-up adoption
	// (handoff.go, adopt.go) needs it to reach the sidecar's control
	// socket again.
	sidecarDir string
	// machine is a validation the node runs itself (validatelease.go):
	// no agent runs in its pod, so it ends with the process and is never
	// handed off to be adopted
	machine bool
	// egressPID and egressControl name the lease's egress process
	// (ADR-051 decision 1), for its hand-off file beside sidecarDir;
	// egressPID 0 for a lease with none (in-process relay, or no
	// sidecar at all).
	egressPID     int
	egressControl string
	// egressStarting is the lease's egress process from the moment it
	// starts, before egressPID names it (setEgressStarting): the
	// supervisor's alone.
	egressStarting int
	// disownEgress tells the lease's egress watch (relaypod.go's
	// watchEgress) that the process is no longer this node's to watch:
	// Upgrade calls it once the lease's hand-off is written, since the
	// adopter now holds the process and stops it at its own release.
	// nil for a lease whose egress process this node did not start.
	disownEgress func()
	// runSuite is the lease's run_suite tool's own RunSuite, set once
	// nodeTools builds it, for the lease's service watch
	// (watchServices) to stop every lane still open when a required
	// service dies: nil for a lease whose kind names no run_suite.
	runSuite *nodetools.RunSuite
	// cgroupDir is the lease's agent container's own cgroup v2
	// directory (usage.go's readPeaks, which finds it the same way
	// PodmanMeter already resolves a container's cgroup for its peaks),
	// "" until a reading has found one. freeze.go's watcher is its one
	// user: without a cgroupDir a lease is never a freeze candidate.
	cgroupDir string
	// budget is the lease's own time budget (timebudget.go), nil for a
	// lease with none; freeze.go pauses and resumes it across a freeze
	// so the frozen time spends nothing of the session's own budget.
	budget *timeBudget
	// frozen is when freeze.go's watcher last froze this lease's
	// cgroup, zero while it is not frozen; frozenMemHigh is its
	// cgroup's memory.high as freeze.go read it just before freezing,
	// restored verbatim on thaw.
	frozen        time.Time
	frozenMemHigh string
	// adopted is true for a lease adoptOne registered from a hand-off
	// left by a prior process (adopt.go), false for one this process
	// took itself: Status's own LeaseStatus.Adopted, so
	// nodeupgrade.go's reportAdoption counts only genuine adoptions
	// rather than every lease the new process happens to hold (adr-044's
	// amendment, 2026-12-14).
	adopted bool
}

// touch is the lease's session showing progress: its progress_at in the
// next heartbeat (Mesh v1 spec: the output stream feeds liveness).
func (r *Runtime) touch(id string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if l := r.lease(id); l != nil {
		l.progressAt = time.Now()
	}
}

// deliver leaves msg in the lease's mailbox; a lease the node does not
// hold has none.
func (r *Runtime) deliver(id string, msg Message) error {
	r.mu.Lock()
	l := r.lease(id)
	r.mu.Unlock()
	if l == nil || l.mailbox == nil {
		return fmt.Errorf("the node holds no lease %s", id)
	}
	return l.mailbox.Post(msg)
}

// errLeaseGone ends a lease's work with nothing more to report: Mesh
// no longer holds the lease as this node's. errCancelled is Mesh asking
// the node to stop — over its event stream or in a heartbeat's answer —
// and the node hands the lease back with cause cancelled, which ends
// the job cancelled (a lease already gone answers 409, and that is all).
var (
	errLeaseGone = errors.New("the lease is no longer this node's")
	errCancelled = errors.New("Mesh cancelled the lease")
)

// cancelLease stops the lease's work for Mesh's cancel; a lease the node
// does not hold is nothing to stop.
func (r *Runtime) cancelLease(id, why string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	l := r.lease(id)
	if l == nil {
		return false
	}
	if l.cancelled == "" {
		l.cancelled = why
	}
	if l.actor != nil {
		l.actor.Cancel(why)
	}
	l.cancel(errCancelled)
	return true
}

// cancelReason is why Mesh cancelled the lease.
func (r *Runtime) cancelReason(id string) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	if l := r.lease(id); l != nil && l.cancelled != "" {
		return l.cancelled
	}
	return "Mesh cancelled the lease"
}

func (r *Runtime) logf(format string, args ...any) {
	if r.Logf != nil {
		// a live lease's injected values never reach the log (canary.go)
		r.Logf("%s", r.redact(fmt.Sprintf(format, args...)))
	}
}

// NodeID is the id Mesh registered the node as, once Run has registered.
func (r *Runtime) NodeID() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.nodeID
}

// Run registers the node and takes leases until ctx ends, Mesh drains
// the node, or — with Once — the first lease ends.
func (r *Runtime) Run(ctx context.Context) error {
	if r.API == nil || r.Session == nil {
		return errors.New("nodev1: a runtime needs Mesh's API and a session runner")
	}
	if r.Node.OS == "" {
		r.Node.OS = runtime.GOOS
	}
	if r.Node.Arch == "" {
		r.Node.Arch = runtime.GOARCH
	}
	if r.Node.Harnesses == nil {
		r.Node.Harnesses = []string{"claude-code"}
	}
	if r.LookPath != nil {
		run := r.ToolRun
		if run == nil {
			run = ExecToolRunner
		}
		if r.Node.Tools == nil {
			r.Node.Tools = probeTools(ctx, r.LookPath, run)
		}
		if r.Node.GPU == nil {
			r.Node.GPU = probeGPU(ctx, r.LookPath, run)
		}
	}
	if r.Node.Tools == nil {
		r.Node.Tools = []meshapi.Tool{}
	}
	if r.Pods != nil && r.Sandbox == nil {
		r.Sandbox = r.Pods.Runtime
	}
	// before anything that may mount it or watch it starts
	r.pinBuildCache()
	r.relay = &gitrelay.Server{Upstream: r.GitUpstream, HTTP: r.GitHTTP, Audit: r.audit}
	if err := r.relay.Start(ctx); err != nil {
		return fmt.Errorf("nodev1: the git relay: %w", err)
	}
	if !r.NoMirrors {
		r.mirrors = &resources.Mirrors{Root: filepath.Join(r.WorkRoot, "mirrors"), Env: githarden.Env(nil), GitArgs: githarden.Args()}
		go r.trimMirrors()
	}
	node, err := r.API.Register(ctx, r.Node)
	if err != nil {
		return fmt.Errorf("nodev1: register: %w", err)
	}
	r.mu.Lock()
	r.nodeID = node.NodeID
	askedEarly := r.askedDrain
	r.mu.Unlock()
	r.logf("nodev1: registered as %s (%s)", node.NodeID, r.Node.Name)
	// a drain this node asked Mesh for before a restart is cleared
	// before it takes or beats; one asked before the registration
	// answered is told now
	r.resumeOwnDrain(ctx, node.NodeID)
	if askedEarly {
		r.tellMeshDrain(node.NodeID, r.Status().DrainReason)
	}
	r.publishStatus()
	// a refused connection offered again in the background stops with
	// the run
	connCtx, stopConnecting := context.WithCancel(ctx)
	defer stopConnecting()
	if err := r.connect(connCtx, node.NodeID); err != nil {
		return err
	}
	if r.Actors {
		adopting := r.adoptHandoffs(ctx)
		r.releaseLeftovers(adopting)
	}
	// parked threads past their keep, and threads a stopped node left
	r.sweepThreads(time.Now())

	every := r.HeartbeatEvery
	if every <= 0 && node.HeartbeatEveryS > 0 {
		every = time.Duration(node.HeartbeatEveryS) * time.Second
	}
	if every <= 0 {
		every = 30 * time.Second
	}
	hbCtx, stopHB := context.WithCancel(ctx)
	defer stopHB()
	go r.heartbeats(hbCtx, every)
	go r.events(hbCtx)
	if s := r.supervisor(); s != nil {
		r.sup = s
		go s.Run(hbCtx)
	}
	r.startResources(hbCtx)
	go r.handBackWhenWaitIsUp(hbCtx)
	if r.SupervisorConfigPath != "" {
		path := r.SupervisorConfigPath
		go r.WatchSupervisor(hbCtx, func() (supervisor.Mode, bool, error) { return ReadSupervisorConfig(path) }, r.SupervisorPoll, r.SupervisorReload)
	}
	if r.CapacityConfigPath != "" {
		path := r.CapacityConfigPath
		go r.WatchCapacity(hbCtx, func() (meshapi.Capacity, bool, error) { return ReadCapacityConfig(path) }, r.CapacityPoll, r.CapacityReload)
	}
	if r.SandboxLimitsConfigPath != "" && r.Pods != nil {
		path := r.SandboxLimitsConfigPath
		go r.WatchSandboxLimits(hbCtx, func() (sandbox.Limits, bool, error) { return ReadSandboxLimitsConfig(path) }, r.SandboxLimitsPoll, r.SandboxLimitsReload)
	}
	if r.BuildCacheConfigPath != "" {
		path := r.BuildCacheConfigPath
		if r.Disk == nil {
			r.Disk = FSDiskProbe{}
		}
		go r.WatchBuildCache(hbCtx, func() (BuildCacheConfig, error) {
			return ReadBuildCacheConfig(path, func() (uint64, error) { return r.Disk.FreeBytes(r.diskGatePath()) })
		}, r.BuildCachePoll, r.BuildCacheReload)
	}
	if r.HostProbe == nil {
		r.HostProbe = &ProcHostProbe{Root: "/"}
	}
	go r.WatchHost(hbCtx, r.HostProbePoll)
	go r.watchPeaks(hbCtx)
	if r.Pressure != nil {
		go r.watchPressure(hbCtx)
	}
	r.probeCacheMountOnce(ctx)

	var leases sync.WaitGroup
	defer leases.Wait()
	for ctx.Err() == nil {
		if r.draining() {
			leases.Wait()
			if err := r.awaitUpdate(ctx); err != nil {
				return err
			}
			r.telling.Wait()
			r.logf("%s", r.drainedEnd())
			return nil
		}
		// a drain ends the wait for a slot. The take in flight is left to
		// answer: Mesh, told of the drain, answers it 204 at its next
		// pass (at most MaxWaitS), and a lease it placed before is run,
		// never dropped unanswered to lapse
		slotCtx, stopSlot := r.untilDrain(ctx)
		r.waitForSlot(slotCtx)
		drained := slotCtx.Err() != nil && ctx.Err() == nil
		stopSlot()
		if drained {
			continue
		}
		if ctx.Err() != nil {
			break
		}
		// a hot host takes no new lease but an assistant's, in the room
		// it keeps for them (goal
		// one-assistant-dispatcher-per-org-answers-every-ask P1); short
		// of memory, it takes none
		reservedOnly := false
		if reason := r.hostGate(); reason != "" {
			r.noteHostGate(reason)
			if !r.reserveOpen() || strings.HasPrefix(reason, "host short of memory") {
				r.sleep(ctx, r.backoff())
				continue
			}
			reservedOnly = true
		} else {
			r.noteHostGate("")
		}
		if reason := r.diskGate(); reason != "" {
			r.noteDiskGate(reason)
			r.sleep(ctx, r.backoff())
			continue
		}
		r.noteDiskGate("")
		tr := meshapi.TakeRequest{NodeID: node.NodeID, Free: r.free(), Harnesses: r.Node.Harnesses, WaitS: meshapi.MaxWaitS}
		// the node's harness routes, read again now (harnessroute.go):
		// none set leaves the take as it always was
		if routes := r.harnessRoutes(); len(routes) > 0 {
			tr.Routes, tr.Harnesses = takeRoutes(routes), r.takeHarnesses(routes)
		}
		r.takeReserved(&tr, reservedOnly)
		if !r.beginTake() {
			// an upgrade has begun: this process takes no lease again,
			// and runs on only until the upgrade ends it
			<-ctx.Done()
			break
		}
		tk, err := r.API.Take(ctx, tr)
		r.endTake()
		if err != nil {
			if ctx.Err() != nil {
				break
			}
			if r.draining() || r.isUpgrading() {
				continue
			}
			r.logf("nodev1: take: %v", err)
			r.sleep(ctx, r.backoff())
			continue
		}
		if tk.Lease == nil {
			continue
		}
		// the lease's room is taken before the next take reads what is
		// free
		room, roomErr := r.holdCapacity(ctx, tk.Brief, tk.Lease)
		if r.Scheduler == nil || r.Once {
			r.runLease(ctx, tk, room, roomErr)
			if r.Once {
				return nil
			}
			continue
		}
		// with a scheduler the lease runs beside the others, holding its
		// slot until it ends
		leases.Add(1)
		go func() {
			defer leases.Done()
			r.runLease(ctx, tk, room, roomErr)
		}()
	}
	return ctx.Err()
}

func (r *Runtime) backoff() time.Duration {
	if r.Backoff > 0 {
		return r.Backoff
	}
	return 5 * time.Second
}

func (r *Runtime) finishRetryEvery() time.Duration {
	if r.FinishRetryEvery > 0 {
		return r.FinishRetryEvery
	}
	return time.Minute
}

func (r *Runtime) sleep(ctx context.Context, d time.Duration) {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
	case <-t.C:
	}
}

// free is what the node can take now: what its scheduler's leases leave
// free, else its whole capacity, since it runs one lease at a time — one
// slot even when its total has no slot limit (Slots 0).
func (r *Runtime) free() *meshapi.Capacity {
	if r.Scheduler != nil {
		return freeOf(r.Scheduler)
	}
	c := r.capacityTotal()
	if c.Slots == 0 {
		c.Slots = 1
	}
	return &c
}

// capacityTotal is the node's registered capacity, read under its lock
// since SetCapacity (ADR-044 amendment, 2026-11-03) may change it while
// the node runs.
func (r *Runtime) capacityTotal() meshapi.Capacity {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.Node.CapacityTotal
}

func (r *Runtime) draining() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.drain
}

// heartbeats reports the node every period: its leases and their
// progress, and its model accounts' standing as their sessions read it
// (accounts.go); Mesh's answer cancels leases and drains the node.
func (r *Runtime) heartbeats(ctx context.Context, every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		r.heartbeat(ctx)
	}
}

func (r *Runtime) heartbeat(ctx context.Context) {
	r.mu.Lock()
	var beats []meshapi.LeaseBeat
	for _, e := range r.leases.All() {
		beats = append(beats, meshapi.LeaseBeat{LeaseID: e.ID, ProgressAt: e.Value.progressAt.UTC()})
	}
	nodeID := r.nodeID
	r.mu.Unlock()
	accounts := r.unsentAccounts()
	resp, err := r.API.Heartbeat(ctx, nodeID, meshapi.HeartbeatRequest{
		Version: r.Node.Version, CapacityTotal: r.capacityTotal(), Leases: beats, Accounts: accounts, Host: r.hostReport(),
		Usage: usageToWire(r.usage.report()),
	})
	if err != nil {
		if ctx.Err() == nil {
			r.logf("nodev1: heartbeat: %v", err)
		}
		return
	}
	r.sentAccounts(accounts)
	if resp.Drain {
		r.markDrain("Mesh asked the node to drain")
	}
	if st := r.Status(); st.Draining && len(st.Leases) > 0 {
		r.logf("nodev1: draining: %d lease(s) still running", len(st.Leases))
	}
	r.publishStatus()
	for _, id := range resp.Cancel {
		r.cancelLease(id, "Mesh cancelled the lease (heartbeat)")
	}
}

// audit keeps one relay event as the lease's AccessRecord, posted to
// Mesh when the lease ends.
func (r *Runtime) audit(e gitrelay.Event) {
	if e.Lease == "" {
		return
	}
	rec := meshapi.AccessRecord{Kind: "git", Vendor: e.Vendor, Repo: e.Repo, Service: e.Service, Refs: e.Refs, Outcome: e.Outcome, Reason: e.Reason, Bytes: e.Bytes, At: e.At.UTC()}
	for _, p := range e.Pushed {
		rec.Pushed = append(rec.Pushed, meshapi.PushedRef{Ref: p.Ref, SHA: p.SHA})
	}
	r.keepAccess(e.Lease, rec)
}

// keepAccess keeps rec with the lease's own record; a lease the node no
// longer runs keeps nothing.
func (r *Runtime) keepAccess(id string, rec meshapi.AccessRecord) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if l := r.lease(id); l != nil {
		l.access = append(l.access, rec)
	}
}

// lease is the lease's record in flight, nil when the node runs no such
// lease.
func (r *Runtime) lease(id string) *running {
	l, _ := r.leases.Get(id)
	return l
}

// hostHistoryMax is the most HostProbe readings WatchHost keeps.
const hostHistoryMax = 60

// WatchHost is the once-a-minute host monitor (Mesh v1 spec amendment,
// "A node reports its host's cpu, memory, disk and temperature"): it
// reads HostProbe at the lease path (WorkRoot) and the cache path
// (diskGatePath) every poll, caches the reading as HostReading, and
// keeps it with the last hostHistoryMax-1 before it as HostHistory —
// independent of hostGate/diskGate and of whether a lease take
// happens that tick. A read that errors changes neither, and is logged
// only when reads start failing, not on every tick. Nil HostProbe runs
// no monitor.
func (r *Runtime) WatchHost(ctx context.Context, poll time.Duration) {
	if r.HostProbe == nil {
		return
	}
	ticks := r.hostTicks
	if ticks == nil {
		if poll <= 0 {
			poll = time.Minute
		}
		t := time.NewTicker(poll)
		defer t.Stop()
		ticks = t.C
	}
	failing := false
	apply := func() {
		reading, err := r.HostProbe.Read(r.WorkRoot, r.diskGatePath())
		if err != nil {
			if !failing {
				r.logf("nodev1: host: %v", err)
			}
			failing = true
			return
		}
		failing = false
		r.mu.Lock()
		r.hostReading = reading
		r.hostRead = true
		r.hostHistory = append(r.hostHistory, reading)
		if len(r.hostHistory) > hostHistoryMax {
			r.hostHistory = r.hostHistory[len(r.hostHistory)-hostHistoryMax:]
		}
		r.mu.Unlock()
	}
	apply()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticks:
			apply()
		}
	}
}

// HostReading is HostProbe's last reading, the zero value before the
// first tick or with no HostProbe set.
func (r *Runtime) HostReading() MachineReading {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.hostReading
}

// HostHistory is HostProbe's last hostHistoryMax readings, oldest
// first.
func (r *Runtime) HostHistory() []MachineReading {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]MachineReading, len(r.hostHistory))
	copy(out, r.hostHistory)
	return out
}

// hostReport is the heartbeat's Host field: HostReading converted to
// the wire shape, or nil before WatchHost's first tick or with no
// HostProbe set (Mesh v1 spec amendment, "A node reports its host's
// cpu, memory, disk and temperature").
func (r *Runtime) hostReport() *meshapi.Host {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.hostRead {
		return nil
	}
	return hostToWire(r.hostReading)
}

// hostToWire converts a MachineReading to meshapi's wire shape, field
// for field.
func hostToWire(m MachineReading) *meshapi.Host {
	return &meshapi.Host{
		Load1: m.Load1, CPUs: m.CPUs, LoadPerCore: m.PerCore(), MemAvailable: m.MemAvailable,
		CPUSomeAvg10: m.CPUSomeAvg10, CPUSomeAvg60: m.CPUSomeAvg60, HasCPUPressure: m.HasCPUPressure,
		MemSomeAvg10: m.MemSomeAvg10, MemSomeAvg60: m.MemSomeAvg60, HasMemPressure: m.HasMemPressure,
		PackageTempC: m.PackageTempC, HasTemp: m.HasTemp,
		LeaseDisk: diskReadingToWire(m.LeaseDisk),
		CacheDisk: diskReadingToWire(m.CacheDisk),
	}
}

func diskReadingToWire(d DiskReading) meshapi.DiskReading {
	return meshapi.DiskReading{FreeBytes: d.FreeBytes, PercentUsed: d.PercentUsed, Has: d.Has}
}

// usageToWire converts usage.go's own KindUsage report (also mesh node
// status's Status.Usage) to the heartbeat's wire shape, field for
// field; nil in, nil out, so a node that has ended no measured lease
// of any kind sends no usage at all.
func usageToWire(ks []KindUsage) []meshapi.UsageSample {
	if ks == nil {
		return nil
	}
	out := make([]meshapi.UsageSample, len(ks))
	for i, k := range ks {
		out[i] = meshapi.UsageSample{
			Kind: k.Kind, Ended: k.Ended, Running: k.Running, MaxAtOnce: k.MaxAtOnce, Measured: k.Measured,
			CPUP50: k.CPUP50, CPUP95: k.CPUP95, CPUMax: k.CPUMax,
			MemGBP50: k.MemGBP50, MemGBP95: k.MemGBP95, MemGBMax: k.MemGBMax,
			Since: k.Since,
		}
	}
	return out
}

// trimMirrors removes the mirrors no lease has used for
// MirrorsUnusedFor, once, off the take loop.
func (r *Runtime) trimMirrors() {
	unused := r.MirrorsUnusedFor
	if unused <= 0 {
		unused = 14 * 24 * time.Hour
	}
	removed, err := r.mirrors.Trim(unused)
	if err != nil {
		r.logf("nodev1: trimming mirrors: %v", err)
	}
	for _, d := range removed {
		r.logf("nodev1: removed the mirror %s, unused for %s", d, unused)
	}
}

// auditAPI keeps one vendor API call the lease's relay answered as an
// AccessRecord of kind api, posted to Mesh when the lease ends.
func (r *Runtime) auditAPI(lease string, c sessionproxy.APICall) {
	rec := meshapi.AccessRecord{Kind: "api", Vendor: c.Vendor, Method: c.Method, Path: c.Path, Outcome: c.Outcome, Reason: c.Reason, Bytes: c.Bytes, At: c.At.UTC()}
	r.keepAccess(lease, rec)
}

// takeAccess answers and forgets the lease's AccessRecords.
func (r *Runtime) takeAccess(lease string) []meshapi.AccessRecord {
	r.mu.Lock()
	defer r.mu.Unlock()
	l := r.lease(lease)
	if l == nil {
		return nil
	}
	out := l.access
	l.access = nil
	return out
}

// turnTool is the turn tool of the lease's brief.
func (r *Runtime) turnTool(id string) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	if l := r.lease(id); l != nil {
		return l.turnTool
	}
	return ""
}
