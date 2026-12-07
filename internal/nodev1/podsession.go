package nodev1

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"projectmesh.io/mesh-cli/internal/actor"
	"projectmesh.io/mesh-cli/internal/harness"
	"projectmesh.io/mesh-cli/internal/meshapi"
	"projectmesh.io/mesh-cli/internal/sandbox"
	"projectmesh.io/mesh-cli/internal/scheduler"
	"projectmesh.io/mesh-cli/internal/validate"
)

// The lease's pod (ADR-044 amendment, `mesh node run --sandbox`): with
// Runtime.Pods set, a lease's session and its services run in one
// rootless pod of the lease's own, the legacy node's sandbox (mesh-specs
// ADR 007) — the checkout and a HOME under the lease's directory the
// only host paths it sees, its environment an allow-list, its network
// the public internet and not the LAN or the host. The job actor names
// the pod before it exists (PodName of the lease) and holds it, so
// actor.json names it for a node that restarts; it is labelled with the
// job, the node and the lease (PodJobLabel, PodNodeLabel and
// PodLeaseLabel), which the supervisor's reconcile reads. The agent runs
// on the CPUs and memory the scheduler leased the lease (the brief's
// resources), as sandbox.AgentName(pod), which watchPod and the
// reconcile watch: an exit 137 or 143 the actor did not cause is
// pod_killed.
//
// The services are what the checkout's .mesh/services.yml declares
// (sandbox.Resolve on the node's registries) and the brief's pods, each a
// sidecar health-checked before the session starts; a required one that
// is not ready hands the lease back cannot_run, never a session without
// its database. The node tools' suites (run_suite) run in the same pod,
// beside them.
//
// The relay is reached from inside the pod only through the lease's
// socket, whose directory alone is mounted (sandbox.Session.ShareProxyDir,
// as the legacy node mounts its sessionproxy's): the product's MCP
// servers through the node image's proxy shim, vendor APIs at
// /latchkey/<vendor>/ on $MESH_RELAY_SOCKET, and git and the model
// through a loopback bridge in the agent's own container
// (gitBridgeScript), since neither git nor the harness speaks to a unix
// socket: the checkout's origin is rewritten onto the bridge's /git/
// (insteadOf), and the harness's ANTHROPIC_BASE_URL (OPENAI_BASE_URL)
// names the bridge's /model/<provider>/, the lease's model relay
// (modelrelay.go), holding only its dummy. No credential is in the pod.

// Labels a lease's pod carries beside PodLeaseLabel.
const (
	PodJobLabel  = "mesh.job"
	PodNodeLabel = "mesh.node"
)

// podGitPort is the loopback port, inside a lease's pod, of its git
// bridge: the pod's own network namespace, so every pod may use it.
const podGitPort = 47419

// gitBridgeName is the bridge's script, written in the session's HOME.
const gitBridgeName = "mesh-git-bridge.js"

// leasePod is a lease's sandbox session: its pod, the services started
// in it, and how its session's process runs there.
type leasePod struct {
	sess     *sandbox.Session
	name     string
	statuses []sandbox.ServiceStatus
	// admissionWait is how long admitLanes waited for the node's room
	// for every lane: it never counts against the validation budget
	// (budgetBegan)
	admissionWait time.Duration
	// dir is the lease's own directory (Runtime.leaseDir): the agent's
	// stdio files go here, not the node's own pipes (agentio.go).
	dir string
	// shim is the proxy shim's path in the HOME, once written.
	shim string
	// gitPort is the bridge's port in the pod (podGitPort).
	gitPort int
	// proxyEnv points the pod's agent and steps at the relay, the only
	// exit of a pod whose kind declares its egress (egress.go); nil
	// otherwise.
	proxyEnv []string
	// denied hears a step the pod's limit killed, to report (security.go).
	denied func(error)
	// registryEnv names the relay's registry, MESH_REGISTRY, when the
	// brief names one (registry.go).
	registryEnv []string
	// lanes, set, opens a pod beside this one for a suite group or shard
	// that run_suite runs at once with the others (lanes.go); nil runs
	// every step here, one after another.
	// size is the room the lane's suite asks for and whether it runs the
	// lease's services (validate.LaneSizes).
	lanes func(ctx context.Context, name string, size validate.LaneSize) (*leasePod, func(), error)
	// hold, set beside lanes, holds the node's room for a lane that runs
	// in this pod, the run's first (lanes.go, firstLane).
	hold func(ctx context.Context, name string, size validate.LaneSize) (*laneHold, error)
	// lane is a lane's pod (lanes.go), on the lease's HOME, which
	// writes nothing there of its own.
	lane bool
	// bridge, set in a lane, is what each of its steps runs behind: the
	// bridge to the lease's relay on the lane's loopback (lanes.go).
	bridge []string
	// logf takes the node's lines about the pod's steps, the lease's
	// prefix on them (logFailedStep); nil drops them.
	logf func(format string, args ...any)

	// laneSock is the socket a lane's bridge pipes to: the lease's
	// relay, as the lease's pod reaches it (setLaneSocket).
	mu       sync.Mutex
	laneSock string
	// eagerLanes holds reserveLanes's scheduler holds, by lane name,
	// until a run opens that lane (holdLane, popEagerLane) or the lease
	// ends (releaseEagerLanes) (lanes.go).
	eagerLanes map[string]*laneHold
	// admitted is what admission asked of the node's scheduler for
	// each lane, by name, and the room it held: a lane whose room went
	// back at its end asks the same again when a later step needs it
	// (holdLane, admittedAsk).
	admitted map[string]admittedRoom
	// ended is set once the lease's end gave its lanes' room back: a
	// lane's hold that comes back after it is freed, never pooled again.
	ended bool
}

// setEagerLane records an eagerly-reserved lane hold (reserveLanes); a
// second of one name is given back.
func (p *leasePod) setEagerLane(name string, h *laneHold) {
	p.mu.Lock()
	if p.eagerLanes == nil {
		p.eagerLanes = map[string]*laneHold{}
	}
	if _, held := p.eagerLanes[name]; held || p.ended {
		p.mu.Unlock()
		h.free()
		return
	}
	p.eagerLanes[name] = h
	p.mu.Unlock()
}

// admittedRoom is a lane's room as admission held it, and its ask.
type admittedRoom struct {
	room meshapi.Resources
	ask  scheduler.Ask
}

// setAdmitted records what admission asked for lane name (admitLanes).
func (p *leasePod) setAdmitted(name string, room meshapi.Resources, ask scheduler.Ask) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.admitted == nil {
		p.admitted = map[string]admittedRoom{}
	}
	p.admitted[name] = admittedRoom{room: room, ask: ask}
}

// admittedAsk is what admission asked for lane name, when it held the
// room the lane asks for now; false for a lane admission did not take,
// or one whose room changed since.
func (p *leasePod) admittedAsk(name string, room meshapi.Resources) (scheduler.Ask, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	a, ok := p.admitted[name]
	if !ok || a.room != room {
		return scheduler.Ask{}, false
	}
	return a.ask, true
}

// releaseEagerLanes gives back every eagerly-reserved lane hold no run
// took: the lease's end, where a hold left renewing would hold the
// node's room for as long as the node runs.
func (p *leasePod) releaseEagerLanes() {
	p.mu.Lock()
	held := p.eagerLanes
	p.eagerLanes = nil
	p.ended = true
	p.mu.Unlock()
	for _, h := range held {
		h.free()
	}
}

// popEagerLane takes back an eagerly-reserved lane hold, nil when none
// was reserved (or it was already taken), so the caller falls back to
// holding it fresh.
func (p *leasePod) popEagerLane(name string) *laneHold {
	p.mu.Lock()
	defer p.mu.Unlock()
	h := p.eagerLanes[name]
	delete(p.eagerLanes, name)
	return h
}

// setLaneSocket names the socket a lane reaches the lease's relay on:
// the relay sidecar's lane tunnel, or the lease's sessionproxy socket.
func (p *leasePod) setLaneSocket(sock string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.laneSock = sock
}

// laneSocket is setLaneSocket's socket: "" before the relay is up, or
// for a lease without one.
func (p *leasePod) laneSocket() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.laneSock
}

// openLeasePod opens the lease's sandbox session, pinned to its pod name
// and labels and limited to the brief's resources, has the actor (or
// keep) hold it, and starts the checkout's services and the brief's pods
// in it. A required service that is not ready is the error.
func (r *Runtime) openLeasePod(ctx context.Context, b *meshapi.Brief, workspace string, a *actor.Actor, keep func(string, func() error)) (*leasePod, error) {
	sb := r.Pods.WithReserve(nil) // the scheduler holds the lease's CPUs
	sb.TempDir = r.leaseDir(b.LeaseID)
	// with a relay sidecar, the relay is in the pod, reached on its
	// loopback, and reaches the node by a socket: the pod needs no
	// network at all (relaypod.go); with a kind's egress the relay is
	// the pod's only exit: no port out, no DNS (lanes.go)
	sb.Config.Network = r.leaseNetwork(b)
	if err := os.MkdirAll(sb.TempDir, 0o700); err != nil {
		return nil, err
	}
	name, email := podIdentity(b, r.Node.Name)
	sess, err := sb.Open(b.LeaseID, b.Kind, sandbox.GitIdentity{Name: name, Email: email})
	if err != nil {
		return nil, err
	}
	p := &leasePod{sess: sess, name: PodName(b.LeaseID), dir: sb.TempDir, gitPort: cmp.Or(r.gitBridgePort, podGitPort),
		denied: r.sandboxReporter(b.LeaseID)}
	p.logf = func(format string, args ...any) {
		r.logf("nodev1: lease %s: "+format, append([]any{b.LeaseID}, args...)...)
	}
	if b.Egress != nil || r.sidecarMode() {
		p.proxyEnv = proxyEnv(p.bridgeBase())
	}
	p.registryEnv = registryEnv(b, p.gitPort)
	sess.Pin(p.name, map[string]string{PodLeaseLabel: b.LeaseID, PodJobLabel: b.JobID, PodNodeLabel: r.NodeID()})
	sess.SetLimits(limitsOf(b.Resources))
	cacheMounts, cacheEnv := r.leaseCacheMounts(b, sb.TempDir)
	for _, m := range cacheMounts {
		label := tenantCacheMount
		if !m.Overlay {
			label = buildCacheMount
		}
		sess.ShareMount(label, m)
	}
	sess.SetExtraEnv(cacheEnv)
	if macSigningNeeded(b) {
		dir := macSigningDir(sb.TempDir)
		sess.ShareMount(macSigningMount, sandbox.Mount{Source: dir, Target: dir})
	}
	closeSess := func() error {
		if err := sess.Close(); err != nil {
			r.logf("nodev1: lease %s: %s", b.LeaseID, sandbox.CloseLine(b.LeaseID, err))
		}
		// the lanes' room no run took, and every lane's own directory (its
		// cache overlays' upper and work dirs) a lane's own end left
		p.releaseEagerLanes()
		r.removeLaneDirs(b.LeaseID, filepath.Join(sb.TempDir, lanesDirName))
		return nil
	}
	if a != nil {
		a.HoldPod(p.name, closeSess)
	} else {
		keep("pod "+p.name, closeSess)
	}
	if err := r.startServices(ctx, b, p, workspace, "the lease's"); err != nil {
		return p, err
	}
	if err := r.admitLanes(ctx, b, workspace, p); err != nil {
		return p, err
	}
	p.lanes = r.suiteLanes(b, workspace, p)
	p.hold = func(ctx context.Context, name string, size validate.LaneSize) (*laneHold, error) {
		return r.holdLane(ctx, b, p, name, size, true)
	}
	return p, nil
}

// startServices starts the checkout's services and the brief's pods in
// p's pod and lists them in its HOME; a required one that is not ready
// is the error. whose names the pod in errors: "the lease's".
func (r *Runtime) startServices(ctx context.Context, b *meshapi.Brief, p *leasePod, workspace, whose string) error {
	svcs, err := r.leaseServices(b, workspace)
	if err != nil {
		return err
	}
	timeout := r.Pods.Config.ServiceTimeout
	if p.statuses, err = p.sess.Start(ctx, svcs, timeout); err != nil {
		return fmt.Errorf("starting %s pod: %w", whose, err)
	}
	var missing []string
	for _, st := range p.statuses {
		if st.Ready {
			r.logf("nodev1: lease %s: service %s ready at %s (pod %s)", b.LeaseID, st.Describe(), st.Addrs(), p.name)
			continue
		}
		r.logf("nodev1: lease %s: service %s: %s (pod %s)", b.LeaseID, st.Describe(), st.Why, p.name)
		if st.Required {
			missing = append(missing, st.Name+" ("+st.Why+")")
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("%s required services are not ready: %s", whose, strings.Join(missing, "; "))
	}
	// a lane's services answer where the lease's do (127.0.0.1, its
	// own pod's loopback): the lease's listing in the HOME they share
	// already names them
	if list := sandbox.ServicesListing(p.statuses); len(list) > 0 && !p.lane {
		if _, err := p.sess.WriteFile(sandbox.ServicesFileName, list); err != nil {
			return err
		}
	}
	return nil
}

// watchServices reads each of the lease's required services' sidecar
// containers every podWatchEvery until ctx ends: one found exited is
// named in the node's log once — its exit code, and "process cap
// reached" when its pids.peak reached its own cap (ServiceStatus.
// PidsCap; the Fake runtime's for tests, since the Podman runtime does
// not read pids.peak today) — and the lease's run_suite run, if any,
// has every lane still open stopped with the same words (ADR-007's
// amendment, a dead service names itself in the lease log and the
// suite's result): the lease itself runs on, unlike watchPod's agent,
// whose death ends it.
func (r *Runtime) watchServices(ctx context.Context, leaseID string, lp *leasePod) {
	var required []sandbox.ServiceStatus
	for _, st := range lp.statuses {
		if st.Required {
			required = append(required, st)
		}
	}
	if len(required) == 0 {
		return
	}
	pod := sandbox.Pod{Name: lp.name}
	dead := map[string]bool{}
	t := time.NewTicker(r.podWatchEvery())
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		for _, svc := range required {
			if dead[svc.Name] {
				continue
			}
			st, err := r.Sandbox.AgentState(ctx, sandbox.SidecarName(pod, svc.Name))
			if err != nil || st.Running {
				continue
			}
			dead[svc.Name] = true
			reason := fmt.Sprintf("service %s exited %d", svc.Name, st.Exit.Code)
			if svc.PidsCap > 0 && st.Exit.PidsPeak >= svc.PidsCap {
				reason += ": process cap reached"
			}
			r.logf("nodev1: lease %s: %s (pod %s)", leaseID, reason, lp.name)
			if rs := r.runSuiteFor(leaseID); rs != nil {
				rs.StopAllLanes(reason)
			}
		}
	}
}

// leaseServices are the checkout's declared services and the brief's
// pods, each required.
func (r *Runtime) leaseServices(b *meshapi.Brief, workspace string) ([]sandbox.Service, error) {
	resolved, err := sandbox.Resolve(workspace, r.Pods.Config.Registries)
	if err != nil {
		return nil, err
	}
	for _, n := range resolved.Notes {
		r.logf("nodev1: lease %s: services: %s", b.LeaseID, n)
	}
	out := resolved.Services
	for i, raw := range b.Pods {
		var p podSpec
		if err := json.Unmarshal(raw, &p); err != nil || p.Name == "" || p.Image == "" {
			return nil, fmt.Errorf("the brief's pod %d is not {name, image, env?, command?}: %s", i, raw)
		}
		svc := sandbox.Service{Name: p.Name, Image: p.Image, Registry: sandbox.Registry(p.Image), Command: p.Command, Required: true, Env: map[string]string{}}
		for _, kv := range p.Env {
			k, v, _ := strings.Cut(kv, "=")
			svc.Env[k] = v
		}
		allowed := r.Pods.Config.Registries
		if len(allowed) == 0 {
			allowed = sandbox.DefaultRegistries
		}
		svc.Refused = !sandbox.RegistryAllowed(svc.Registry, allowed)
		out = append(out, svc)
	}
	return out, nil
}

// limitsOf is the agent's share of what the scheduler leased the lease:
// the brief's CPUs and memory; a zero leaves the sandbox's own.
func limitsOf(res meshapi.Resources) sandbox.Limits {
	var l sandbox.Limits
	if res.CPUs > 0 {
		l.CPUs = res.CPUs
	}
	if res.MemGB > 0 {
		l.Memory = strconv.FormatInt(int64(math.Ceil(res.MemGB*1024)), 10) + "m"
	}
	return l
}

// podIdentity is the git identity the lease's commits in the pod carry:
// the brief's apply_as when it names one, else the node's agent
// identity — never the node's owner (ADR-024's shape).
func podIdentity(b *meshapi.Brief, node string) (string, string) {
	if b.Code != nil && b.Code.ApplyAs != nil && b.Code.ApplyAs.Name != "" && b.Code.ApplyAs.Email != "" {
		return b.Code.ApplyAs.Name, b.Code.ApplyAs.Email
	}
	slug := strings.Trim(unsafeSlug.ReplaceAllString(strings.ToLower(node), "-"), "-")
	if slug == "" {
		slug = "node"
	}
	return fmt.Sprintf("Mesh node (%s)", slug), fmt.Sprintf("mesh-node+%s@runsheet.dev", slug)
}

var unsafeSlug = regexp.MustCompile(`[^a-z0-9-]+`)

// podServers are servers as the pod's session reaches them: each
// sessionproxy entry (harness.ProxyRelay, the host's `mesh mcp-relay`)
// rewritten onto the node image's proxy shim, written into the HOME,
// and the socket's directory mounted.
func (p *leasePod) podServers(servers map[string]any, sockDir string) (map[string]any, error) {
	if sockDir != "" {
		// a relay sidecar's servers are on its loopback: nothing is
		// mounted
		p.sess.ShareProxyDir(sockDir)
	}
	if len(servers) == 0 {
		return servers, nil
	}
	if p.shim == "" {
		shim, err := p.sess.WriteFile(harness.ProxyShimScriptName, harness.ProxyShimScript())
		if err != nil {
			return nil, fmt.Errorf("the pod's proxy shim: %w", err)
		}
		p.shim = shim
	}
	out := make(map[string]any, len(servers))
	for name, srv := range servers {
		socket, server, ok := harness.ProxiedOf(srv)
		if !ok {
			out[name] = srv
			continue
		}
		out[name] = harness.ProxiedServer(p.shim, socket, server)
	}
	return out, nil
}

// tenantCacheMount and buildCacheMount are openLeasePod's ShareMount
// labels for a lease's cache mounts (cachemount.go): tenantCacheMount
// the tenant's gomod, npm and pnpm overlays, buildCacheMount the one
// plain GOCACHE mount every tenant's every lease shares. Split so
// runAgentRetryingCache can drop the tenant cache alone on its retry,
// never the build cache, which no runtime refuses an overlay for.
const (
	tenantCacheMount = "tenant cache"
	buildCacheMount  = "build cache"
)

// macSigningMount is openLeasePod's ShareMount label for a mobile_build
// lease's signing material (macsigning.go): the directory
// fetchMacSigning wrote the certificate's temporary keychain and the
// provisioning profile under, made an explicit, write-confined mount
// of the lease's own pod rather than a bare path under its job
// directory the pod's own mount set never names — the same mechanism
// tenantCacheMount and buildCacheMount use. openLeasePod runs for
// every lease whose Runtime.Pods is set, which now includes a
// --mac-lane lease (its pod the darwin Runtime's, not Podman's;
// adr-007's darwin amendment, item 6 of this goal) as much as a
// Podman-sandboxed one, so this mount confines the signing material
// the same way on either lane (goal
// a-mac-node-builds-ios-and-android-apps, item 7).
const macSigningMount = "mac signing"

// tenantCacheEnv are the environment variables leaseCacheMounts sets
// for the tenant cache alone (cachemount.go's overlays' envVar), never
// GOCACHE: dropped together with tenantCacheMount on the one retry
// runAgentRetryingCache makes.
var tenantCacheEnv = []string{"GOMODCACHE", "npm_config_cache", "pnpm_config_store_dir"}

// runAgentRetryingCache runs the pod's agent (sess.RunAgent) and, when
// the runtime refuses the tenant cache's overlay mount
// (*sandbox.CacheMountUnsupportedError — never a *sandbox.RuntimeError,
// which already stops the node claiming on its own), retries exactly
// once with the tenant cache's mounts and environment dropped, the
// lease's shared build cache mount left in place: a refusal specific to
// this lease's mount content, or a race with the node's own start-up
// probe (cachemount.go, probeCacheMountOnce), costs this one lease a
// retry rather than a hand-back as though it could not run at all
// (goal the-warm-cache-mounts-on-the-nodes-podman, item 3). A second
// failure, of any kind, is returned exactly as RunAgent gave it: no new
// cause, no further retry.
func (p *leasePod) runAgentRetryingCache(ctx context.Context, spec sandbox.RunSpec) error {
	err := p.sess.RunAgent(ctx, spec)
	var unsupported *sandbox.CacheMountUnsupportedError
	if !errors.As(err, &unsupported) {
		return err
	}
	p.sess.DropMounts(tenantCacheMount)
	p.sess.DropEnv(tenantCacheEnv...)
	return p.sess.RunAgent(ctx, spec)
}

// run is the lease's PodRun: the session's process in the pod, as its
// agent. The session's variables the pod's allow-list admits (the
// model's credential, the commit identity) go in as the job's; the rest
// are the node's own (the relay socket's path, git's settings) and go
// past it. With a git grant or a relayed model account the agent runs
// under the bridge; with a grant the checkout's origin — the grant's
// loopback capability on the host, which the pod cannot reach — is
// rewritten onto it, and the model's base URL already names it
// (sessionAccount.podEnv).
func (p *leasePod) run(workspace, gitBase, sock string, model bool, gate *stopGate, leaseGen int) (PodRun, error) {
	var bridge string
	if gitBase != "" || model || p.proxyEnv != nil || p.registryEnv != nil {
		path, err := p.sess.WriteFile(gitBridgeName, gitBridgeScript())
		if err != nil {
			return nil, fmt.Errorf("the pod's git bridge: %w", err)
		}
		bridge = path
	}
	return func(ctx context.Context, argv, env []string, stdin io.Reader, stdout, stderr io.Writer) error {
		var jobEnv, vars []string
		for _, kv := range env {
			name, _, _ := strings.Cut(kv, "=")
			if sandbox.Allowed(name) {
				jobEnv = append(jobEnv, kv)
			} else {
				vars = append(vars, kv)
			}
		}
		cmd := argv
		if bridge != "" {
			cmd = append([]string{"node", bridge, sock, strconv.Itoa(p.gitPort), "--"}, argv...)
			if gitBase != "" {
				vars = append(vars, bridgeGitConfig(gitBase, p.gitPort)...)
			}
			vars = append(vars, p.proxyEnv...)
			vars = append(vars, p.registryEnv...)
		}
		vars = append(vars, gate.leaseAddrEnv(leaseGen)...)
		return runWithAgentIO(ctx, p.dir, stdin, stdout, func(stdin, stdout *os.File) error {
			return p.runAgentRetryingCache(ctx, sandbox.RunSpec{Workspace: workspace, Env: jobEnv, Vars: vars, Command: cmd, Stdin: stdin, Stdout: stdout, Stderr: stderr})
		})
	}, nil
}

// stopHookName is the pod's Stop hook shim, written in the session's
// HOME.
const stopHookName = "mesh-stop-hook.js"

// stopSettings are the pod session's --settings hooks: with a stop gate,
// a Stop hook the pod can run — the node image's node on
// stopHookScript, written in the HOME, asking the gate on its socket,
// which the pod has at its own path in the mounted socket directory
// (podServers shares it). nil without a gate.
func (p *leasePod) stopSettings(g *stopGate) (map[string]any, error) {
	if g == nil {
		return nil, nil
	}
	shim, err := p.sess.WriteFile(stopHookName, stopHookScript())
	if err != nil {
		return nil, fmt.Errorf("the pod's stop hook: %w", err)
	}
	return stopHookSettings("node " + shellQuote(shim) + " " + shellQuote(g.path)), nil
}

// stopHookScript is RunStopHook for a pod (node, in the node image):
// claude's Stop input on stdin is posted to the gate on the socket in
// argv[2], and a refusal ({"decision":"block","reason":…}) is written to
// stdout for claude to read. Anything that goes wrong lets the session
// stop — exit 0, nothing written — since the node checks the finish
// again once the session has ended.
func stopHookScript() []byte {
	return []byte(`// mesh: the lease's Stop hook; written per lease.
"use strict";
const http = require("http");
const target = process.argv[2];
// the gate's socket, or the relay sidecar's loopback root
// (http://127.0.0.1:<port>), which forwards /stop to the node
const conn = target.startsWith("http://")
  ? (() => { const u = new URL(target); return { host: u.hostname, port: Number(u.port) }; })()
  : { socketPath: target };
const done = () => process.exit(0);
setTimeout(done, ` + strconv.Itoa((stopHookTimeoutS-5)*1000) + `).unref();
const chunks = [];
process.stdin.on("data", (c) => chunks.push(c));
process.stdin.on("error", done);
process.stdin.on("end", () => {
  const body = Buffer.concat(chunks).subarray(0, 65536);
  const req = http.request({ ...conn, path: "/stop", method: "POST",
    headers: { "Content-Type": "application/json", "Content-Length": body.length } }, (res) => {
    const out = [];
    res.on("data", (c) => out.push(c));
    res.on("error", done);
    res.on("end", () => {
      try {
        const a = JSON.parse(Buffer.concat(out).toString());
        if (res.statusCode === 200 && a.decision === "block" && a.reason) {
          process.stdout.write(JSON.stringify({ decision: "block", reason: a.reason }) + "\n");
        }
      } catch (e) {}
      done();
    });
  });
  req.on("error", (e) => { process.stderr.write("mesh stop hook: " + e.message + "; letting the session stop\n"); done(); });
  req.end(body);
});
`)
}

// messageHookName is the pod's PreToolUse/PostToolUse hook shim,
// written in the session's HOME, beside the Stop hook's (stopHookName).
const messageHookName = "mesh-message-hook.js"

// messageSettings are the pod session's --settings hooks: with a
// message gate, a PreToolUse/PostToolUse hook the pod can run — the
// node image's node on messageHookScript, written in the HOME, asking
// the gate on its socket, which the pod has at its own path in the
// mounted socket directory (podServers shares it). nil without a gate.
func (p *leasePod) messageSettings(g *messageGate) (map[string]any, error) {
	if g == nil {
		return nil, nil
	}
	shim, err := p.sess.WriteFile(messageHookName, messageHookScript())
	if err != nil {
		return nil, fmt.Errorf("the pod's message hook: %w", err)
	}
	return messageHookSettings("node " + shellQuote(shim) + " " + shellQuote(g.path)), nil
}

// messageHookScript is RunMessageHook for a pod (node, in the node
// image): claude's PreToolUse/PostToolUse input on stdin is discarded,
// the gate on argv[2] is asked, and its answer
// ({"decision":"block","reason":…}), when it offers one, is written to
// stdout for claude to read. Anything that goes wrong writes nothing:
// the tool call runs, or its result stands, unchanged.
func messageHookScript() []byte {
	return []byte(`// mesh: the lease's message hook; written per lease.
"use strict";
const http = require("http");
const target = process.argv[2];
// the gate's socket, or the relay sidecar's loopback root
// (http://127.0.0.1:<port>), which forwards /message to the node
const conn = target.startsWith("http://")
  ? (() => { const u = new URL(target); return { host: u.hostname, port: Number(u.port) }; })()
  : { socketPath: target };
const done = () => process.exit(0);
setTimeout(done, ` + strconv.Itoa((messageHookTimeoutS-2)*1000) + `).unref();
const chunks = [];
process.stdin.on("data", (c) => chunks.push(c));
process.stdin.on("error", done);
process.stdin.on("end", () => {
  const body = Buffer.concat(chunks).subarray(0, 65536);
  const req = http.request({ ...conn, path: "/message", method: "POST",
    headers: { "Content-Type": "application/json", "Content-Length": body.length } }, (res) => {
    const out = [];
    res.on("data", (c) => out.push(c));
    res.on("error", done);
    res.on("end", () => {
      try {
        const a = JSON.parse(Buffer.concat(out).toString());
        if (res.statusCode === 200 && a.decision === "block" && a.reason) {
          process.stdout.write(JSON.stringify({ decision: "block", reason: a.reason }) + "\n");
        }
      } catch (e) {}
      done();
    });
  });
  req.on("error", (e) => { process.stderr.write("mesh message hook: " + e.message + "\n"); done(); });
  req.end(body);
});
`)
}

// bridgeBase is the bridge's address inside the pod: the lease's socket
// at the pod's loopback, where the session reaches the model relay's
// /model/ route (and git's /git/).
func (p *leasePod) bridgeBase() string { return "http://127.0.0.1:" + strconv.Itoa(p.gitPort) }

// bridgeGitConfig points every git command in the pod at the bridge for
// the grant's base: git's own environment configuration, which neither
// the checkout's config nor the HOME's carries.
func bridgeGitConfig(base string, port int) []string {
	return []string{
		"GIT_CONFIG_COUNT=1",
		"GIT_CONFIG_KEY_0=url.http://127.0.0.1:" + strconv.Itoa(port) + "/git/.insteadOf",
		"GIT_CONFIG_VALUE_0=" + base,
		"GIT_TERMINAL_PROMPT=0",
	}
}

// suites is run_suite's runner in the lease's pod: each step a short
// container beside the agent and the services (sandbox.Session.Exec),
// in the checkout. A limit's kill is the step failing, 124 for the
// runtime's timeout and 137 otherwise, as the legacy node's pod runner.
func (p *leasePod) suites(ctx context.Context, workspace string, steps []validate.Step, env []string) ([]validate.StepResult, error) {
	var run validate.Runner = podSteps{p: p, dir: workspace, env: env, logf: p.logf}
	if p.lanes != nil {
		ls := newLaneSteps(p, steps, podSteps{p: p, dir: workspace, env: env, logf: p.logf})
		// a run of one lane never reaches ReleaseFirst
		defer ls.first.release()
		run = ls
	}
	return validate.Run(ctx, steps, run, validate.Options{Dir: workspace, ContinueOnFailure: true})
}

// podSteps is validate.Runner in the lease's pod; env is the run's
// selection (nodetools.SelectionEnv).
type podSteps struct {
	p   *leasePod
	dir string
	env []string
	// lane names the lane the steps run in, "" for the lease's own pod;
	// logf, set, hears a step that failed (logFailedStep).
	lane string
	logf func(format string, args ...any)
	// limits, set, are the steps' own CPUs and memory in place of the
	// pod's session's: the first lane's room, in the lease's own pod
	// (lanes.go, laneSteps.Run).
	limits sandbox.Limits
}

func (s podSteps) Run(ctx context.Context, cmd string, timeout time.Duration, stdout, stderr io.Writer) (int, error) {
	tail := &stepTail{max: stepTailBytes}
	start := time.Now()
	code, err := s.run(ctx, cmd, timeout, stdout, io.MultiWriter(stderr, tail))
	if (code != 0 || err != nil) && ctx.Err() == nil {
		s.logFailedStep(cmd, code, err, time.Since(start), tail.String())
	}
	return code, err
}

func (s podSteps) run(ctx context.Context, cmd string, timeout time.Duration, stdout, stderr io.Writer) (int, error) {
	command := append(slices.Clone(s.p.bridge), "sh", "-c", cmd)
	err := s.p.sess.Exec(ctx, sandbox.RunSpec{Workspace: s.dir, Command: command, Timeout: timeout, Limits: s.limits, Stdout: stdout, Stderr: stderr, Vars: append(append(append([]string{"GIT_TERMINAL_PROMPT=0"}, s.p.proxyEnv...), s.p.registryEnv...), s.env...)})
	var ee *sandbox.ExitError
	var le *sandbox.LimitError
	switch {
	case err == nil:
		return 0, nil
	case errors.As(err, &ee):
		return ee.Code, nil
	case errors.As(err, &le):
		fmt.Fprintf(stderr, "\nsandbox: %v\n", le)
		if s.p.denied != nil {
			s.p.denied(err)
		}
		if le.Limit == "timeout" {
			return 124, nil
		}
		return 137, nil
	}
	return -1, err
}

// stepTailBytes bounds what of a failed step's stderr the log keeps.
const stepTailBytes = 4 << 10

// stepTailLines is how many of its last lines the log shows.
const stepTailLines = 8

// logFailedStep puts a run_suite step that failed in the node's log —
// where it ran (its lane, or the lease's pod), its exit, how long it
// took and the last lines of its stderr, each redacted of tokens — so a
// red shard is read off the log, never guessed at.
func (s podSteps) logFailedStep(cmd string, code int, err error, took time.Duration, tail string) {
	if s.logf == nil {
		return
	}
	where := "the lease's pod " + s.p.name
	if s.lane != "" {
		where = "lane " + s.lane + " (pod " + s.p.name + ")"
	}
	exit := "exited " + strconv.Itoa(code)
	if err != nil {
		exit = "did not run: " + strings.ReplaceAll(err.Error(), "\n", "; ")
	}
	shard := ""
	if i := strings.Index(cmd, validate.ShardIndexEnv+"="); i >= 0 {
		shard = " " + strings.Fields(cmd[i:])[0]
	}
	lines := strings.Split(strings.TrimRight(validate.RedactTokens(tail), "\n"), "\n")
	if len(lines) > stepTailLines {
		lines = lines[len(lines)-stepTailLines:]
	}
	for i, l := range lines {
		if len(l) > 300 {
			lines[i] = l[:300] + "…"
		}
	}
	s.logf("run_suite's step%s in %s %s after %s; its stderr ends: %s", shard, where, exit, took.Round(time.Millisecond), strings.Join(lines, " ⏎ "))
}

// stepTail keeps the last max bytes written to it.
type stepTail struct {
	mu  sync.Mutex
	max int
	b   []byte
}

func (t *stepTail) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.b = append(t.b, p...)
	if over := len(t.b) - t.max; over > 0 {
		t.b = append(t.b[:0], t.b[over:]...)
	}
	return len(p), nil
}

func (t *stepTail) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return string(t.b)
}

// gitBridgeScript is the git bridge (node, in the node image): it
// listens on 127.0.0.1:<port> inside the pod and pipes each connection
// to the lease's socket, whose sessionproxy serves the grant at /git/
// and the model relay at /model/,
// then runs the command after "--" with its own stdio and exits as it
// does — the signal's 128+n when one ended it — passing on the signals
// it is sent. It carries no credential: the relay adds the token on the
// host.
func gitBridgeScript() []byte {
	return []byte(`// mesh: the lease's git bridge; written per lease.
"use strict";
const net = require("net");
const os = require("os");
const { spawn } = require("child_process");
const socketPath = process.argv[2];
const port = Number(process.argv[3]);
const cmd = process.argv.slice(process.argv.indexOf("--") + 1);

const server = net.createServer((c) => {
  const u = net.connect(socketPath);
  c.pipe(u);
  u.pipe(c);
  c.on("error", () => u.destroy());
  u.on("error", () => c.destroy());
});
server.on("error", (e) => {
  process.stderr.write("mesh git bridge: " + e.message + "\n");
  process.exit(1);
});
server.listen(port, "127.0.0.1", () => {
  const child = spawn(cmd[0], cmd.slice(1), { stdio: "inherit" });
  for (const sig of ["SIGTERM", "SIGINT", "SIGHUP"]) {
    process.on(sig, () => child.kill(sig));
  }
  child.on("error", (e) => {
    process.stderr.write("mesh git bridge: " + cmd[0] + ": " + e.message + "\n");
    process.exit(127);
  });
  child.on("exit", (code, signal) => {
    if (signal) {
      process.exit(128 + (os.constants.signals[signal] || 1));
    }
    process.exit(code);
  });
});
`)
}

// runSidecar is the lease's PodRun when its relay is a sidecar in the
// pod: the agent's command as it is, no bridge, since the sidecar
// listens on the pod's loopback at the bridge's port. The checkout's
// origin is rewritten onto the sidecar's /git/, every HTTP client is
// pointed at it (proxyEnv), and the vendor API's root is named in
// RelayURLEnv.
func (p *leasePod) runSidecar(workspace, gitBase string) PodRun {
	return func(ctx context.Context, argv, env []string, stdin io.Reader, stdout, stderr io.Writer) error {
		var jobEnv, vars []string
		for _, kv := range env {
			name, _, _ := strings.Cut(kv, "=")
			if sandbox.Allowed(name) {
				jobEnv = append(jobEnv, kv)
			} else {
				vars = append(vars, kv)
			}
		}
		if gitBase != "" {
			vars = append(vars, bridgeGitConfig(gitBase, p.gitPort)...)
		}
		vars = append(vars, p.proxyEnv...)
		vars = append(vars, p.registryEnv...)
		vars = append(vars, RelayURLEnv+"="+p.bridgeBase())
		return runWithAgentIO(ctx, p.dir, stdin, stdout, func(stdin, stdout *os.File) error {
			return p.runAgentRetryingCache(ctx, sandbox.RunSpec{Workspace: workspace, Env: jobEnv, Vars: vars, Command: argv, Stdin: stdin, Stdout: stdout, Stderr: stderr})
		})
	}
}

// stopSettingsSidecar are the Stop hook's settings when the relay is a
// sidecar: the hook posts to the sidecar's loopback, which forwards it
// to the node's gate.
func (p *leasePod) stopSettingsSidecar(g *stopGate) (map[string]any, error) {
	if g == nil {
		return nil, nil
	}
	shim, err := p.sess.WriteFile(stopHookName, stopHookScript())
	if err != nil {
		return nil, fmt.Errorf("the pod's stop hook: %w", err)
	}
	return stopHookSettings("node " + shellQuote(shim) + " " + shellQuote(p.bridgeBase())), nil
}

// messageSettingsSidecar are the message hook's settings when the
// relay is a sidecar: the hook posts to the sidecar's loopback, which
// forwards it to the node's gate.
func (p *leasePod) messageSettingsSidecar(g *messageGate) (map[string]any, error) {
	if g == nil {
		return nil, nil
	}
	shim, err := p.sess.WriteFile(messageHookName, messageHookScript())
	if err != nil {
		return nil, fmt.Errorf("the pod's message hook: %w", err)
	}
	return messageHookSettings("node " + shellQuote(shim) + " " + shellQuote(p.bridgeBase())), nil
}
