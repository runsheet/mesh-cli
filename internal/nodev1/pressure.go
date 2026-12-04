package nodev1

import (
	"bufio"
	"bytes"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// A PSI reader, pressure settings and priority-based admission gating
// (goal memory-pressure-freezes-the-lowest-priority-job P1): the first
// piece of a node that, once memory or CPU pressure has stood past its
// window, stops taking new leases of its lowest-priority kinds first
// rather than every kind at once (hostGate, hostgate.go, already backs
// the whole node off a hot or short-of-memory host regardless of kind;
// this is the kind-aware, priority-ordered sibling a later item's
// admission loop asks per kind).
//
// PSIReading is decoded the same shape wherever it is read — the
// host's own /proc/pressure (hostprobe_linux.go's parsePressureFile,
// which reads only its `some` line for MachineReading) or one lease's
// own cgroup (CgroupPSIReader, below) — so PressureGate.Admit never
// cares which backs its Source. PressureSettings names each
// resource's threshold, how long a reading must stand past it before
// the gate trusts it (Window), the kinds' priority order
// (PressurePriority) and, per kind, the floor each resource's
// pressure still admits past. FreezableKinds is read and defaulted
// here for a later item's own gate — whether a kind's already-running
// lease may be paused rather than merely refused a new one — and
// carries no weight in Admit itself.

// PSIReading is one read of a cgroup's or the host's pressure files:
// each resource's `some` and `full` lines' avg10 and avg60, a
// percentage of the window stalled. cpu.pressure has no `full` line
// (the kernel does not expose one), so CPUFullAvg10/Avg60 read zero
// off a real reader; that is never an error, only nothing to gate on.
type PSIReading struct {
	CPUSomeAvg10, CPUSomeAvg60 float64
	CPUFullAvg10, CPUFullAvg60 float64
	MemSomeAvg10, MemSomeAvg60 float64
	MemFullAvg10, MemFullAvg60 float64
}

// PSISource reads a current PSIReading. A failed read is left to the
// caller the way MachineProbe's is (hostgate.go): PressureGate.Admit
// never gates on an error, keeping its last judgement instead of
// guessing from one.
type PSISource interface {
	Read() (PSIReading, error)
}

// CgroupPSIReader is a PSISource for one lease's own cgroup —
// CgroupPath's memory.pressure and cpu.pressure, under Root —
// independent of the host-level reading hostprobe_linux.go takes for
// MachineReading: a lease's own cgroup can stand under pressure while
// the host as a whole does not, and the reverse. Root lets a test
// feed a fixture tree in place of the real /sys/fs/cgroup
// (ProcHostProbe's Root, the same idea); empty names the real root.
// A missing or unreadable file leaves its half of the reading zero,
// never an error — the same convention parsePressureFile holds for
// the host.
type CgroupPSIReader struct {
	Root       string
	CgroupPath string
}

// Read is PSISource's.
func (c *CgroupPSIReader) Read() (PSIReading, error) {
	var r PSIReading
	memSome, memFull := parsePSILines(filepath.Join(c.Root, "sys", "fs", "cgroup", c.CgroupPath, "memory.pressure"))
	r.MemSomeAvg10, r.MemSomeAvg60 = memSome.Avg10, memSome.Avg60
	r.MemFullAvg10, r.MemFullAvg60 = memFull.Avg10, memFull.Avg60
	cpuSome, cpuFull := parsePSILines(filepath.Join(c.Root, "sys", "fs", "cgroup", c.CgroupPath, "cpu.pressure"))
	r.CPUSomeAvg10, r.CPUSomeAvg60 = cpuSome.Avg10, cpuSome.Avg60
	r.CPUFullAvg10, r.CPUFullAvg60 = cpuFull.Avg10, cpuFull.Avg60
	return r, nil
}

// PressurePriority orders job kinds from least to most important, low
// index first: the admission gate refuses a new take of a kind
// ranked below the pressure's floor before it refuses one ranked at
// or above it.
type PressurePriority []string

// Rank is kind's index in p, or -1 when p names it nowhere — an
// unranked kind is one the node has not been told to weigh, so Admit
// never refuses it: gating a kind nobody ranked would be a guess.
func (p PressurePriority) Rank(kind string) int {
	kind = path.Base(kind)
	for i, k := range p {
		if k == kind {
			return i
		}
	}
	return -1
}

// DefaultPressurePriority is the order the node ranks its own kinds in
// when node.yaml's `v1.pressure.priority` names none: the librarian,
// herald and research kinds first (background work with no one
// waiting on it), then build, rebase, deploy and plan, then the goal
// and security reviews, with validate and evaluate last — a pull
// request or a chain candidate already running is the one thing
// memory pressure should never cut off underneath. The assistant and
// goal-chat kinds are named nowhere in it, so pressure never gates
// them (AssistantKinds already draws its own reserve ahead of a hot
// host; see hostgate.go's reservedOnly).
var DefaultPressurePriority = PressurePriority{
	"librarian", "herald", "research",
	"build", "rebase", "deploy", "plan",
	"review-goal", "security-review",
	"validate", "evaluate",
}

// Default settings PressureSettings falls back on, field by field, for
// whichever of them a caller leaves at its zero value.
const (
	// DefaultCPUSomeAvg10Max is the floor past which the node reads a
	// cpu.pressure `some` avg10 as CPU pressure.
	DefaultCPUSomeAvg10Max = 40.0
	// DefaultMemFullAvg10Max is the floor past which the node reads a
	// memory.pressure `full` avg10 as memory pressure: the share of
	// time every task, not just some, stood stalled on memory — the
	// stronger signal an OOM is coming, so it is read at a far lower
	// percentage than CPU's `some`.
	DefaultMemFullAvg10Max = 5.0
	// DefaultPressureWindow is how long a reading must stand past its
	// threshold before Admit trusts it: avg10 already smooths the
	// last 10 seconds on its own, so one sample over is never enough.
	DefaultPressureWindow = 30 * time.Second
	// DefaultCPUFloor and DefaultMemFloor are the lowest-ranked kind
	// each pressure still admits by default: a kind ranked below it in
	// Priority is refused, one ranked at or above it is not. Memory
	// pressure's floor sits higher than CPU's — it cuts off build,
	// rebase, deploy and plan too, CPU's only the background kinds
	// below build — since memory pressure risks an OOM kill outright,
	// never just a slow lease.
	DefaultCPUFloor = "build"
	DefaultMemFloor = "validate"
)

// PressureSettings is the admission gate's settings: `mesh node run`'s
// node.yaml `v1.pressure` block (config.go's ReadPressureSettings), or
// its own zero value, which Admit reads as every field left to its
// Default above.
type PressureSettings struct {
	// CPUSomeAvg10Max and MemFullAvg10Max are the percentage past
	// which the gate reads the resource as under pressure;
	// DefaultCPUSomeAvg10Max and DefaultMemFullAvg10Max at or under
	// zero.
	CPUSomeAvg10Max float64
	MemFullAvg10Max float64
	// Window is how long a reading must stand past its threshold
	// before Admit trusts it; DefaultPressureWindow at or under zero.
	Window time.Duration
	// Priority orders the kinds Admit weighs; DefaultPressurePriority
	// when empty.
	Priority PressurePriority
	// CPUFloor and MemFloor are the lowest-ranked kind (Priority.Rank)
	// each pressure still admits; DefaultCPUFloor and DefaultMemFloor
	// when "".
	CPUFloor string
	MemFloor string
	// FreezableKinds says, per kind, whether its already-running lease
	// may be frozen (paused) once something freezes it — not this
	// gate's own concern, read and defaulted here for a later item's.
	// A kind named nowhere in it, including every kind this node runs
	// today, reads as not freezable.
	FreezableKinds map[string]bool
}

func (s PressureSettings) cpuMax() float64 {
	if s.CPUSomeAvg10Max > 0 {
		return s.CPUSomeAvg10Max
	}
	return DefaultCPUSomeAvg10Max
}

func (s PressureSettings) memMax() float64 {
	if s.MemFullAvg10Max > 0 {
		return s.MemFullAvg10Max
	}
	return DefaultMemFullAvg10Max
}

func (s PressureSettings) window() time.Duration {
	if s.Window > 0 {
		return s.Window
	}
	return DefaultPressureWindow
}

func (s PressureSettings) priority() PressurePriority {
	if len(s.Priority) > 0 {
		return s.Priority
	}
	return DefaultPressurePriority
}

func (s PressureSettings) cpuFloor() string {
	if s.CPUFloor != "" {
		return s.CPUFloor
	}
	return DefaultCPUFloor
}

func (s PressureSettings) memFloor() string {
	if s.MemFloor != "" {
		return s.MemFloor
	}
	return DefaultMemFloor
}

// Freezable is whether kind's FreezableKinds entry is set true; false
// with no entry, including every kind FreezableKinds names nowhere.
func (s PressureSettings) Freezable(kind string) bool {
	return s.FreezableKinds[path.Base(kind)]
}

// psiLine is one PSI pressure file's `some` or `full` line: its avg10
// and avg60, a percentage. OK says the line was found and both its
// averages parsed; a line a file never carries (cpu.pressure's
// `full`) is not an error, only OK false.
type psiLine struct {
	Avg10, Avg60 float64
	OK           bool
}

// PressureGate decides whether a new take of a kind is admitted now,
// from Settings and whatever Source currently reads — pure enough
// that a test builds one directly with a fake Source and a fixed Now,
// no Runtime needed.
type PressureGate struct {
	Settings PressureSettings
	Source   PSISource
	// Now is the gate's clock; time.Now when nil.
	Now func() time.Time

	mu                 sync.Mutex
	memSince, cpuSince time.Time
}

func (g *PressureGate) clock() time.Time {
	if g.Now != nil {
		return g.Now()
	}
	return time.Now()
}

// Admit is "" when a new take of kind is admitted now, else why not:
// a resource's threshold crossed and sustained past Settings' Window,
// with kind ranked below that resource's floor in Settings' Priority.
// A kind Priority names nowhere, or a Source that fails to read, is
// always admitted (Rank, PSISource). Checked independently of
// hostGate (hostgate.go): that gate backs the whole node off a hot or
// short host regardless of kind; this one weighs kind against
// priority once a resource is under sustained pressure.
func (g *PressureGate) Admit(kind string) string {
	if g == nil || g.Source == nil {
		return ""
	}
	reading, err := g.Source.Read()
	if err != nil {
		return ""
	}
	s := g.Settings
	now := g.clock()

	g.mu.Lock()
	memOver := reading.MemFullAvg10 > s.memMax()
	memSustained := sustained(&g.memSince, memOver, now, s.window())
	cpuOver := reading.CPUSomeAvg10 > s.cpuMax()
	cpuSustained := sustained(&g.cpuSince, cpuOver, now, s.window())
	g.mu.Unlock()

	rank := s.priority().Rank(kind)
	if rank < 0 {
		return ""
	}
	if memSustained {
		if floor := s.priority().Rank(s.memFloor()); floor >= 0 && rank < floor {
			return fmt.Sprintf("memory pressure: full avg10 %.1f%% over %.1f%%, sustained past %s", reading.MemFullAvg10, s.memMax(), s.window())
		}
	}
	if cpuSustained {
		if floor := s.priority().Rank(s.cpuFloor()); floor >= 0 && rank < floor {
			return fmt.Sprintf("cpu pressure: some avg10 %.1f%% over %.1f%%, sustained past %s", reading.CPUSomeAvg10, s.cpuMax(), s.window())
		}
	}
	return ""
}

// sustained says over has held true since at least window ago,
// tracked from since (zero until first true): the sample that first
// crosses the threshold starts its own clock rather than gate at
// once, so one spike never gates until a reading has stood through
// the whole window.
func sustained(since *time.Time, over bool, now time.Time, window time.Duration) bool {
	if !over {
		*since = time.Time{}
		return false
	}
	if since.IsZero() {
		*since = now
		return false
	}
	return now.Sub(*since) >= window
}

// parsePSILines reads a PSI pressure file (a cgroup's memory.pressure
// or cpu.pressure, or the host's /proc/pressure/cpu or
// /proc/pressure/memory) and decodes both its `some` and `full`
// lines' avg10 and avg60. A missing file, or a line it does not
// carry, answers that line's psiLine with OK false — never an error.
func parsePSILines(filePath string) (some, full psiLine) {
	data, err := os.ReadFile(filePath)
	if err != nil {
		return psiLine{}, psiLine{}
	}
	sc := bufio.NewScanner(bytes.NewReader(data))
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		if len(f) == 0 {
			continue
		}
		switch f[0] {
		case "some":
			some = parsePSIFields(f[1:])
		case "full":
			full = parsePSIFields(f[1:])
		}
	}
	return some, full
}

func parsePSIFields(kvs []string) psiLine {
	var l psiLine
	var have10, have60 bool
	for _, kv := range kvs {
		k, v, found := strings.Cut(kv, "=")
		if !found {
			continue
		}
		switch k {
		case "avg10":
			if f, err := strconv.ParseFloat(v, 64); err == nil {
				l.Avg10 = f
				have10 = true
			}
		case "avg60":
			if f, err := strconv.ParseFloat(v, 64); err == nil {
				l.Avg60 = f
				have60 = true
			}
		}
	}
	l.OK = have10 && have60
	return l
}
