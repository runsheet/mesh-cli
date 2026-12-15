package nodev1

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"projectmesh.io/mesh-cli/internal/meshapi"
	"projectmesh.io/mesh-cli/internal/resources"
)

// The operator's drain (`mesh node drain` on a v1 node; ADR-044
// amendment, drain): the node takes no new lease and tells Mesh so (POST
// /v1/nodes/{id}/drain), so the take stops offering it; its running
// leases finish as they would; once none runs Run ends nil and the
// process exits 0, for the service manager to start the binary now on
// disk. A drain with a wait hands back node_update whatever still runs
// when the wait is up. SIGTERM is unchanged: Run's context ends, and
// every lease is handed back node_restart at once.
//
// Mesh keeps a drain across a restart (only drain false clears it), so
// a drain the node asked for is marked under the work root
// (DrainedMarker) and the next start, finding the mark, asks Mesh to
// resume it before it takes or beats. A drain Mesh holds that this node
// did not ask for is left alone.

// DrainedMarker is the file under the work root that says this node
// asked Mesh to drain it, so its next start resumes.
const DrainedMarker = "mesh-drained"

// errDrainWait is the operator's drain stopping a lease that did not end
// within its wait: handed back node_update, as the self-update's is.
var errDrainWait = fmt.Errorf("the drain's wait is up: %w", errNodeUpdate)

// Status is what the node says of itself for `mesh node status`: its
// registration, whether it drains and the leases it runs.
type Status struct {
	PID         int        `json:"pid"`
	NodeID      string     `json:"node_id,omitempty"`
	Name        string     `json:"name"`
	Version     string     `json:"version"`
	Draining    bool       `json:"draining"`
	DrainReason string     `json:"drain_reason,omitempty"`
	DrainSince  *time.Time `json:"drain_since,omitempty"`
	HandBackAt  *time.Time `json:"hand_back_at,omitempty"`
	// DiskGate is the disk gate's current reason (diskgate.go), "" when
	// the node takes leases freely.
	DiskGate string `json:"disk_gate,omitempty"`
	// Adopting is whether the node's start-up hand-off adoption
	// (adopt.go's adoptHandoffs/adoptOne) is still in flight: true from
	// before adoptHandoffs has read the leases directory, and while any
	// hand-off it spawned has not yet been adopted or handed back; false
	// once every one has been decided (ADR-044's amendment, the node
	// reports the adopted count only once adoption completes). A lease
	// already visible in Leases is not by itself proof adoption is done
	// -- adoptOne registers it well before it finishes deciding.
	Adopting bool          `json:"adopting,omitempty"`
	Leases   []LeaseStatus `json:"leases"`
	// Host is HostProbe's latest cached reading (WatchHost, runtime.go),
	// and HostHistory the last hour's readings behind it (oldest
	// first), DrainLines' own source for the past hour's peak of each
	// metric. Both the zero value and empty before WatchHost's first
	// tick, or with no HostProbe set.
	Host        MachineReading   `json:"host,omitempty"`
	HostHistory []MachineReading `json:"host_history,omitempty"`
	// Waiting are the asks waiting for the scheduler's room, each
	// naming the reserve it waits on (goal
	// a-v1-node-reserves-room-for-validations-and-sizes-its-reserves-from-use
	// P5); Reserves each reserve's room and what it has free; Usage what
	// each kind's leases used and how many ran at once (P3, usage.go).
	Waiting  []WaitingStatus `json:"waiting,omitempty"`
	Reserves []ReserveStatus `json:"reserves,omitempty"`
	Usage    []KindUsage     `json:"usage,omitempty"`
	// ToolCache is the node's Terraform plugin cache (toolcache.go):
	// Bytes is every tenant's own cache dir combined, each one scoped
	// to its tenant alone (never a lease's pod sharing another
	// tenant's), and Hits/Misses are this node's lifetime count across
	// every tenant's leases.
	ToolCache ToolCacheStatus `json:"tool_cache"`
	// RefusedHosts are the hosts a validation's own dependency fetch
	// (a Go module, an npm or Terraform provider registry, Terraform's
	// own checkpoint) named refused in the last 24 hours
	// (validate.ClassifyDependencyFetchRefusal, validatelease.go's
	// refusedFetchHosts, Runtime.noteRefusedFetch), each with how many
	// times. A host that stops recurring simply falls off the list the
	// next time Status is read (refusedHostsLocked) — nothing marks the
	// moment it ages out.
	RefusedHosts []RefusedHostStatus `json:"refused_hosts,omitempty"`
	// Pressure is whether the node built a priority-based pressure gate
	// (Runtime.Pressure non-nil, pressure.go); mesh node run wires one
	// on every run, so a false here means some other path built the
	// Runtime with none.
	Pressure bool      `json:"pressure"`
	At       time.Time `json:"at"`
}

// RefusedHostStatus is one host a dependency fetch named refused, and
// how many times in the last 24 hours.
type RefusedHostStatus struct {
	Host  string `json:"host"`
	Count int    `json:"count"`
}

// refusedHostEvent is one dependency fetch a validation's own step
// named refused, and when (Runtime.clock()).
type refusedHostEvent struct {
	host string
	at   time.Time
}

// refusedHostWindow is how long a refused host is still counted on
// Status before it ages out.
const refusedHostWindow = 24 * time.Hour

// noteRefusedFetch records host as refused now (r.clock()), toward
// Status's RefusedHosts; "" does nothing.
func (r *Runtime) noteRefusedFetch(host string) {
	if host == "" {
		return
	}
	now := r.clock()
	r.mu.Lock()
	r.refusedHosts = append(r.refusedHosts, refusedHostEvent{host: host, at: now})
	r.mu.Unlock()
}

// refusedHostsLocked is Status's RefusedHosts: r.refusedHosts trimmed
// of anything older than refusedHostWindow (r.clock()), then counted
// per host and sorted by host name. r.mu must already be held (Status
// holds it for the whole of its own read).
func (r *Runtime) refusedHostsLocked() []RefusedHostStatus {
	now := r.clock()
	cutoff := now.Add(-refusedHostWindow)
	kept := r.refusedHosts[:0]
	counts := map[string]int{}
	for _, e := range r.refusedHosts {
		if e.at.Before(cutoff) {
			continue
		}
		kept = append(kept, e)
		counts[e.host]++
	}
	r.refusedHosts = kept
	if len(counts) == 0 {
		return nil
	}
	out := make([]RefusedHostStatus, 0, len(counts))
	for host, count := range counts {
		out = append(out, RefusedHostStatus{Host: host, Count: count})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Host < out[j].Host })
	return out
}

// ToolCacheStatus is the node's Terraform plugin cache, for Status:
// Bytes the combined current size on disk of every tenant's own cache
// dir, Hits and Misses this node's own lifetime count of leases whose
// pod opened against its tenant's already warm cache (Hits) or an
// empty one (Misses) (toolcache.go's leaseToolCacheMounts).
type ToolCacheStatus struct {
	Bytes  int64 `json:"bytes"`
	Hits   int   `json:"hits"`
	Misses int   `json:"misses"`
}

// WaitingStatus is one ask waiting for the node's room: the lease (and
// lane) it is for, the reserve it draws first ("" for the general room
// alone) and the room it waits on in words, what it asks, since when,
// and why it does not fit.
type WaitingStatus struct {
	LeaseID string    `json:"lease_id"`
	Lane    string    `json:"lane,omitempty"`
	Reserve string    `json:"reserve,omitempty"`
	Person  bool      `json:"person,omitempty"`
	Room    string    `json:"room"`
	CPUs    float64   `json:"cpus"`
	MemGB   float64   `json:"mem_gb"`
	Since   time.Time `json:"since"`
	Why     string    `json:"why"`
}

// ReserveStatus is one reserve's room and what it has free.
type ReserveStatus struct {
	Name       string  `json:"name"`
	CPUs       float64 `json:"cpus"`
	MemGB      float64 `json:"mem_gb"`
	FreeCPUs   float64 `json:"free_cpus"`
	FreeMemGB  float64 `json:"free_mem_gb"`
	PersonCPUs float64 `json:"person_cpus,omitempty"`
	PersonMem  float64 `json:"person_mem_gb,omitempty"`
}

// LeaseStatus is one lease the node runs.
type LeaseStatus struct {
	LeaseID string    `json:"lease_id"`
	JobID   string    `json:"job_id"`
	Kind    string    `json:"kind"`
	Since   time.Time `json:"since"`
	// Adoptable is whether a restart's hand-off (handoff.go's Upgrade,
	// adopt.go's adoptOne) could pick this lease back up: false for one
	// with no relay sidecar to adopt (plain sessionproxy mode,
	// sidecarDir == "") or one whose tunnel terminates TLS on a CA held
	// only in this process's memory (intercepts, with no egress process
	// of its own, ADR-051 decision 1) -- both handed back node_update
	// instead rather than left running for a later process. An
	// intercepting lease whose egress runs as a process of its own
	// (ADR-051 decisions 1 and 4) is adoptable as long as that process
	// is still alive.
	Adoptable bool `json:"adoptable"`
	// AdoptableReason names why Adoptable is false for an intercepting
	// lease whose egress ran as a process of its own: that process,
	// once it has died. Empty in every other case.
	AdoptableReason string `json:"adoptable_reason,omitempty"`
	// Limit is the lease's hard cap (its brief's declared resources,
	// goal a-job-is-sized-by-request-and-limit); Request what the node
	// holds of its own scheduler for it, learned from its kind's
	// measured peaks once there are enough to trust (learnedrequest.go),
	// the declared figure otherwise; Now its containers' latest reading;
	// Peak the most they have used together so far (usage.go). Every
	// field zero for a lease with no brief recorded yet (adoption, or a
	// bare *running* a test put directly).
	LimitCPUs    float64 `json:"limit_cpus,omitempty"`
	LimitMemGB   float64 `json:"limit_mem_gb,omitempty"`
	RequestCPUs  float64 `json:"request_cpus,omitempty"`
	RequestMemGB float64 `json:"request_mem_gb,omitempty"`
	NowCPUs      float64 `json:"now_cpus,omitempty"`
	NowMemGB     float64 `json:"now_mem_gb,omitempty"`
	PeakCPUs     float64 `json:"peak_cpus,omitempty"`
	PeakMemGB    float64 `json:"peak_mem_gb,omitempty"`
	// Adopted is true for a lease this process picked up from a prior
	// one's hand-off (adopt.go's adoptOne), false for one it took
	// itself: `mesh node upgrade`'s own report after a restart counts
	// only these, never every lease the new process happens to hold
	// (nodeupgrade.go's reportAdoption, adr-044's amendment,
	// 2026-12-14).
	Adopted bool `json:"adopted,omitempty"`
}

// resourceLine is l's limit, request, now and peak (goal
// a-job-is-sized-by-request-and-limit), for its `mesh node status` line.
func (l LeaseStatus) resourceLine() string {
	return fmt.Sprintf("limit %s, request %s, now %s, peak %s",
		cpuMemLine(l.LimitCPUs, l.LimitMemGB), cpuMemLine(l.RequestCPUs, l.RequestMemGB),
		cpuMemLine(l.NowCPUs, l.NowMemGB), cpuMemLine(l.PeakCPUs, l.PeakMemGB))
}

// cpuMemLine is cpus and memGB as resourceLine's words show them.
func cpuMemLine(cpus, memGB float64) string {
	return fmt.Sprintf("%.2f cpus/%.2f GB", cpus, memGB)
}

// adoptability is whether l's hand-off could pick it back up, and why
// not when an intercepting lease's own egress process is the reason
// (handoff.go's Upgrade, adopt.go's adoptOne). A lease with no relay
// sidecar is never adoptable (plain sessionproxy mode). One that
// intercepts is adoptable only when its egress runs as a process of its
// own (ADR-051 decisions 1 and 4) and that process is still alive.
func adoptability(l *running) (bool, string) {
	if l.asks != nil {
		// a dispatcher's sub-agents are this process's own: its unfinished
		// asks come back to the next lease instead (dispatcher.go)
		return false, "a dispatcher's sub-agents end with the process"
	}
	if l.machine {
		// no agent runs in a machine validation's pod: the node's own
		// process is the validation (validatelease.go)
		return false, "a validation the node runs itself ends with the process"
	}
	if l.sidecarDir == "" {
		return false, ""
	}
	if !l.intercepts {
		return true, ""
	}
	if l.egressPID != 0 && egressAlive(l.egressPID) {
		return true, ""
	}
	if l.egressPID != 0 {
		return false, fmt.Sprintf("its egress process (pid %d) has died", l.egressPID)
	}
	return false, ""
}

// Drain is the operator's drain: the node takes no new lease, asks Mesh
// to stop offering it any, and Run ends nil once its leases have ended.
// A wait above zero hands back node_update what still runs when it is
// up. A second drain may shorten the wait, never lengthen it.
func (r *Runtime) Drain(why string, wait time.Duration) {
	if why == "" {
		why = "the operator drained the node"
	}
	now := time.Now()
	r.mu.Lock()
	first := !r.drain
	r.drain = true
	if r.drainSince.IsZero() {
		r.drainSince = now
	}
	if r.drainReason == "" {
		r.drainReason = why
	}
	if wait > 0 {
		at := now.Add(wait)
		if r.handBackAt.IsZero() || at.Before(r.handBackAt) {
			r.handBackAt = at
		}
	}
	r.askedDrain = true
	nodeID := r.nodeID
	r.signalDrainLocked()
	r.mu.Unlock()
	if wait > 0 {
		r.logf("nodev1: %s; the node takes no more leases, and hands back node_update what still runs after %s", why, wait)
	} else {
		r.logf("nodev1: %s; the node takes no more leases and exits once its leases end", why)
	}
	if first && nodeID != "" {
		// Run waits for Mesh's answer before it ends
		r.telling.Add(1)
		go func() {
			defer r.telling.Done()
			r.tellMeshDrain(nodeID, why)
		}()
	}
	r.publishStatus()
}

// tellMeshDrain asks Mesh to stop offering the node leases, marking the
// work root first so the next start resumes it even if this process
// ends before Mesh answers.
func (r *Runtime) tellMeshDrain(nodeID, why string) {
	if err := os.WriteFile(filepath.Join(r.WorkRoot, DrainedMarker), []byte(nodeID+"\n"), 0o600); err != nil {
		r.logf("nodev1: marking the drain: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), reportTimeout)
	defer cancel()
	if _, err := r.API.Drain(ctx, nodeID, meshapi.DrainRequest{Drain: true, Reason: why}); err != nil {
		r.logf("nodev1: telling Mesh the node drains: %v (the node takes nothing either way)", err)
		return
	}
	r.logf("nodev1: Mesh holds the node drained: it offers it nothing")
}

// resumeOwnDrain clears, before the first take or beat, a drain this
// node asked Mesh for before it restarted; a drain it never asked for
// stays.
func (r *Runtime) resumeOwnDrain(ctx context.Context, nodeID string) {
	marker := filepath.Join(r.WorkRoot, DrainedMarker)
	if _, err := os.Stat(marker); err != nil {
		return
	}
	cctx, cancel := context.WithTimeout(ctx, reportTimeout)
	defer cancel()
	if _, err := r.API.Drain(cctx, nodeID, meshapi.DrainRequest{Drain: false}); err != nil {
		// the mark stays: the next start asks again
		r.logf("nodev1: asking Mesh to resume the node it drained before its restart: %v", err)
		return
	}
	_ = os.Remove(marker)
	r.logf("nodev1: Mesh resumed the node it drained before its restart")
}

// markDrain is Mesh asking the node to drain (its heartbeat's answer or
// its event stream).
func (r *Runtime) markDrain(why string) {
	r.mu.Lock()
	first := !r.drain
	r.drain = true
	if r.drainSince.IsZero() {
		r.drainSince = time.Now()
	}
	if r.drainReason == "" {
		r.drainReason = why
	}
	r.signalDrainLocked()
	r.mu.Unlock()
	if first {
		r.publishStatus()
	}
}

// signalDrainLocked closes drained, once; r.mu is held.
func (r *Runtime) signalDrainLocked() {
	if r.drained == nil {
		r.drained = make(chan struct{})
	}
	select {
	case <-r.drained:
	default:
		close(r.drained)
	}
}

// drainedCh closes when the node drains.
func (r *Runtime) drainedCh() <-chan struct{} {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.drained == nil {
		r.drained = make(chan struct{})
	}
	return r.drained
}

// untilDrain is ctx, ended too when the node drains: a wait for a slot
// stops at a drain rather than offering the node again.
func (r *Runtime) untilDrain(ctx context.Context) (context.Context, context.CancelFunc) {
	cctx, cancel := context.WithCancel(ctx)
	drained := r.drainedCh()
	go func() {
		select {
		case <-drained:
			cancel()
		case <-cctx.Done():
		}
	}()
	return cctx, cancel
}

// handBackWhenWaitIsUp hands back node_update what still runs once a
// drain's wait is up; it watches until ctx ends.
func (r *Runtime) handBackWhenWaitIsUp(ctx context.Context) {
	t := time.NewTicker(r.drainTick())
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		r.mu.Lock()
		at, live := r.handBackAt, r.leases.Len()
		due := !at.IsZero() && !time.Now().Before(at) && !r.handedBack
		if due {
			r.handedBack = true
		}
		r.mu.Unlock()
		if !due {
			continue
		}
		if live > 0 {
			r.logf("nodev1: the drain's wait is up; handing back node_update the %d lease(s) still running", live)
		}
		r.handBackAll("the node drained for a restart and its wait was up", errDrainWait)
	}
}

func (r *Runtime) drainTick() time.Duration {
	if r.DrainTick > 0 {
		return r.DrainTick
	}
	return time.Second
}

// handBackAll stops every live lease, each handed back node_update with
// why as its reason.
func (r *Runtime) handBackAll(why string, cause error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, e := range r.leases.All() {
		l := e.Value
		if l.cancelled == "" {
			l.cancelled = why
		}
		if l.actor != nil {
			l.actor.Cancel(why)
		}
		l.cancel(cause)
	}
}

// Status is the node as it stands now.
func (r *Runtime) Status() Status {
	// read before r.mu: toolCacheStatus walks the cache dir on disk, and
	// must never hold Status up for anything else locked on r.mu while
	// it does
	toolCache := r.toolCacheStatus()
	r.mu.Lock()
	defer r.mu.Unlock()
	s := Status{
		PID: os.Getpid(), NodeID: r.nodeID, Name: r.Node.Name, Version: r.Node.Version,
		Draining: r.drain, DrainReason: r.drainReason, DiskGate: r.diskGateReason,
		Adopting: r.Actors && (!r.adoptScanned || r.adoptPending > 0),
		Leases:   []LeaseStatus{}, At: time.Now().UTC(),
		ToolCache: toolCache,
		Pressure:  r.Pressure != nil,
	}
	if r.hostRead {
		s.Host = r.hostReading
		s.HostHistory = append([]MachineReading(nil), r.hostHistory...)
	}
	if !r.drainSince.IsZero() {
		t := r.drainSince.UTC()
		s.DrainSince = &t
	}
	if !r.handBackAt.IsZero() {
		t := r.handBackAt.UTC()
		s.HandBackAt = &t
	}
	for _, e := range r.leases.All() {
		adoptable, reason := adoptability(e.Value)
		ls := LeaseStatus{LeaseID: e.ID, JobID: e.Value.jobID, Kind: e.Value.kind, Since: e.Value.started.UTC(), Adoptable: adoptable, AdoptableReason: reason, Adopted: e.Value.adopted}
		if b := e.Value.brief; b != nil {
			ls.LimitCPUs, ls.LimitMemGB = b.Resources.CPUs, b.Resources.MemGB
			req := r.leaseRequest(b)
			ls.RequestCPUs, ls.RequestMemGB = req.CPUs, req.MemGB
		}
		p := e.Value.peaks
		ls.NowCPUs, ls.NowMemGB = p.nowCPU, float64(p.nowMem)/(1<<30)
		ls.PeakCPUs, ls.PeakMemGB = p.cpu, float64(p.mem)/(1<<30)
		s.Leases = append(s.Leases, ls)
	}
	sort.Slice(s.Leases, func(i, j int) bool { return s.Leases[i].Since.Before(s.Leases[j].Since) })
	s.Waiting, s.Reserves = r.holding()
	s.Usage = r.usage.report()
	s.RefusedHosts = r.refusedHostsLocked()
	return s
}

// publishStatus hands the node's status to OnStatus, when set.
func (r *Runtime) publishStatus() {
	if r.OnStatus != nil {
		r.OnStatus(r.Status())
	}
}

// drainedEnd is the line Run logs as a drain ends it.
func (r *Runtime) drainedEnd() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.askedDrain {
		return "nodev1: drained: every lease has ended; exiting for the service manager to start the binary on disk"
	}
	return "nodev1: Mesh asked the node to drain; it takes no more leases"
}

// DrainLines are `mesh node status`'s lines for a v1 node's status.
func (s Status) DrainLines(now time.Time) []string {
	var out []string
	head := fmt.Sprintf("This machine: Mesh v1 node running (pid %d)", s.PID)
	if s.NodeID != "" {
		head += fmt.Sprintf(", node %s", s.NodeID)
	}
	if s.Name != "" {
		head += fmt.Sprintf(" (%s)", s.Name)
	}
	if s.Version != "" {
		head += ", " + s.Version
	}
	out = append(out, head+".")
	if s.Draining {
		line := "Draining"
		if s.DrainSince != nil {
			line += fmt.Sprintf(" for %s", now.Sub(*s.DrainSince).Round(time.Second))
		}
		if s.DrainReason != "" {
			line += " (" + s.DrainReason + ")"
		}
		line += ": it takes nothing new and exits once its leases end"
		if s.HandBackAt != nil {
			if left := s.HandBackAt.Sub(now); left > 0 {
				line += fmt.Sprintf("; what still runs in %s is handed back node_update", left.Round(time.Second))
			} else {
				line += "; its wait is up, what still ran is handed back node_update"
			}
		}
		out = append(out, line+".")
	}
	if s.DiskGate != "" {
		out = append(out, "Disk: "+s.DiskGate+"; taking no new lease.")
	}
	if s.Pressure {
		out = append(out, "Pressure gate: on.")
	} else {
		out = append(out, "Pressure gate: off.")
	}
	if s.ToolCache.Bytes > 0 || s.ToolCache.Hits > 0 || s.ToolCache.Misses > 0 {
		out = append(out, fmt.Sprintf("Terraform tool cache: %s, %d hit(s), %d miss(es).",
			resources.FormatBytes(s.ToolCache.Bytes), s.ToolCache.Hits, s.ToolCache.Misses))
	}
	for _, h := range s.RefusedHosts {
		out = append(out, fmt.Sprintf("Refused dependency fetch: %s, %d time(s) in the last 24h.", h.Host, h.Count))
	}
	if len(s.HostHistory) > 0 {
		out = append(out, hostLine("Host", s.Host))
		out = append(out, hostLine("  peak last hour", hostPeak(s.HostHistory)))
	}
	if len(s.Leases) == 0 {
		out = append(out, "Leases: none running.")
	} else {
		var b strings.Builder
		fmt.Fprintf(&b, "Leases: %d running:", len(s.Leases))
		out = append(out, b.String())
		for _, l := range s.Leases {
			out = append(out, fmt.Sprintf("  %s  job %s  %s  for %s  %s", l.LeaseID, l.JobID, l.Kind, now.Sub(l.Since).Round(time.Second), l.resourceLine()))
		}
	}
	return append(out, s.holdingLines(now)...)
}

// hostLine renders one MachineReading as a DrainLines line, labelled:
// load and cores always, pressure and temperature only when the
// reading has them, disk only when its own path read. A source the
// reading never carries (its Has flag false throughout) is left out
// rather than shown as a false zero.
func hostLine(label string, m MachineReading) string {
	parts := []string{fmt.Sprintf("load %.2f/%d cores", m.Load1, m.CPUs)}
	if m.HasCPUPressure {
		parts = append(parts, fmt.Sprintf("cpu pressure %.0f%%/%.0f%%", m.CPUSomeAvg10, m.CPUSomeAvg60))
	}
	parts = append(parts, fmt.Sprintf("mem %.1f GB free", float64(m.MemAvailable)/(1<<30)))
	if m.HasMemPressure {
		parts = append(parts, fmt.Sprintf("mem pressure %.0f%%/%.0f%%", m.MemSomeAvg10, m.MemSomeAvg60))
	}
	if m.LeaseDisk.Has {
		parts = append(parts, fmt.Sprintf("lease disk %.1f GB free (%.1f%% used)", float64(m.LeaseDisk.FreeBytes)/(1<<30), m.LeaseDisk.PercentUsed))
	}
	if m.CacheDisk.Has {
		parts = append(parts, fmt.Sprintf("cache disk %.1f GB free (%.1f%% used)", float64(m.CacheDisk.FreeBytes)/(1<<30), m.CacheDisk.PercentUsed))
	}
	if m.HasTemp {
		parts = append(parts, fmt.Sprintf("temp %.1f°C", m.PackageTempC))
	}
	return label + ": " + strings.Join(parts, ", ") + "."
}

// hostPeak is history's worst reading of each metric, independently:
// the highest load, pressure and temperature, and the lowest free
// memory and disk, over the window — a reading's own CPUs rides along
// with its worst load, to keep "x/y cores" sensible. A metric no
// reading in history carries (its own Has flag false throughout) comes
// back zero with its flag false, same as a MachineReading that never
// read it.
func hostPeak(history []MachineReading) MachineReading {
	var p MachineReading
	for i, m := range history {
		if i == 0 || m.Load1 > p.Load1 {
			p.Load1, p.CPUs = m.Load1, m.CPUs
		}
		if i == 0 || m.MemAvailable < p.MemAvailable {
			p.MemAvailable = m.MemAvailable
		}
		if m.HasCPUPressure && (!p.HasCPUPressure || m.CPUSomeAvg60 > p.CPUSomeAvg60) {
			p.CPUSomeAvg10, p.CPUSomeAvg60, p.HasCPUPressure = m.CPUSomeAvg10, m.CPUSomeAvg60, true
		}
		if m.HasMemPressure && (!p.HasMemPressure || m.MemSomeAvg60 > p.MemSomeAvg60) {
			p.MemSomeAvg10, p.MemSomeAvg60, p.HasMemPressure = m.MemSomeAvg10, m.MemSomeAvg60, true
		}
		if m.HasTemp && (!p.HasTemp || m.PackageTempC > p.PackageTempC) {
			p.PackageTempC, p.HasTemp = m.PackageTempC, true
		}
		if m.LeaseDisk.Has && (!p.LeaseDisk.Has || m.LeaseDisk.FreeBytes < p.LeaseDisk.FreeBytes) {
			p.LeaseDisk = m.LeaseDisk
		}
		if m.CacheDisk.Has && (!p.CacheDisk.Has || m.CacheDisk.FreeBytes < p.CacheDisk.FreeBytes) {
			p.CacheDisk = m.CacheDisk
		}
	}
	return p
}
