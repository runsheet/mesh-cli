package nodev1

import (
	"bufio"
	"bytes"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Pressure-based admission (goal
// memory-pressure-freezes-the-lowest-priority-job): beside the host's
// own load/memory/CPU gate (hostgate.go, ADR-031), a PSI reading can
// gate a take by kind rather than by the whole host. PressureGate
// reads PressureProbe (the node-wide memory and CPU PSI a later item
// wires to the host's own /proc/pressure) and, once a reading has
// stayed over PressureSettings' threshold for its Sustained window —
// never a brief spike — refuses the kind PressurePriority ranks
// lowest: named lowest to highest, Priority[0] pays for it first, and
// a kind the ranking never names is left alone once a ranking is set
// at all. With no ranking set every kind ties for lowest except the
// node's own validation kinds, which are never refused — a validation
// already running is short, and the node can simply wait to start a
// build or a plan. Refuse is not yet called from Run's take loop
// (that wiring, and the freeze itself, are a later item's); this item
// is the reader, the settings and the gate alone.
//
// Independent of that node-wide reading, CgroupPSI reads one lease's
// own cgroup PSI — for a later item to judge a single running lease
// by, never mixed with the host-wide reading HostProbe already takes
// (hostprobe_linux.go).
//
// A kind's own Freezable flag (PressureSettings.Freezable,
// v1.pressure.freezable) is separate from both: it says whether a
// later item's freeze (cgroup-pausing a running lease to relieve
// pressure, rather than refusing a new one) may ever touch a lease of
// that kind; absent an entry a kind defaults to false, so nothing is
// frozen until an operator says it may be.

// PSIReading is one PSI pressure file's `some` and `full` lines: the
// share of the last 10 and 60 seconds some (Some) or every (Full)
// task spent stalled on the resource, as a percentage. Has is false
// when the file was missing, unreadable, or had neither line — never
// an error.
type PSIReading struct {
	SomeAvg10, SomeAvg60 float64
	FullAvg10, FullAvg60 float64
	Has                  bool
}

// readPSIFile reads a PSI pressure file (a cgroup's memory.pressure
// or cpu.pressure, or the host's /proc/pressure/{cpu,memory}) and
// parses both its `some` and `full` lines' avg10 and avg60 —
// independent of hostprobe_linux.go's own parsePressureFile, which
// reads only `some`, for the host-wide reading HostProbe already
// covers. A missing file, or neither line present, answers the zero
// reading, Has false, never an error.
func readPSIFile(name string) PSIReading {
	data, err := os.ReadFile(name)
	if err != nil {
		return PSIReading{}
	}
	var r PSIReading
	sc := bufio.NewScanner(bytes.NewReader(data))
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		if len(f) == 0 {
			continue
		}
		var a10, a60 *float64
		switch f[0] {
		case "some":
			a10, a60 = &r.SomeAvg10, &r.SomeAvg60
		case "full":
			a10, a60 = &r.FullAvg10, &r.FullAvg60
		default:
			continue
		}
		for _, kv := range f[1:] {
			k, v, ok := strings.Cut(kv, "=")
			if !ok {
				continue
			}
			n, err := strconv.ParseFloat(v, 64)
			if err != nil {
				continue
			}
			switch k {
			case "avg10":
				*a10 = n
				r.Has = true
			case "avg60":
				*a60 = n
				r.Has = true
			}
		}
	}
	return r
}

// CgroupPSI reads one lease's own cgroup PSI, independent of the
// host-wide reading HostProbe takes: Dir is that lease's cgroup
// directory (its memory.pressure and cpu.pressure).
type CgroupPSI struct {
	Dir string
}

// Read is the lease's cgroup's current memory and CPU PSI.
func (c CgroupPSI) Read() (mem, cpu PSIReading) {
	return readPSIFile(filepath.Join(c.Dir, "memory.pressure")), readPSIFile(filepath.Join(c.Dir, "cpu.pressure"))
}

// PressureProbe reads the node's own current memory and CPU PSI for
// PressureGate.Refuse; a failed read never gates.
type PressureProbe interface {
	Read() (mem, cpu PSIReading, err error)
}

// PressureGate is the priority-based admission gate: construct one
// with Settings, Probe and ValidationKinds, and call Refuse(kind, now)
// once per candidate kind, the way hostGate and diskGate are called
// once per pass through Run's take loop (not yet wired there — see
// the package doc above). ValidationKinds are the node's validation
// kinds (Runtime.ValidationKinds' short names, "validate",
// "evaluate"), never refused.
type PressureGate struct {
	Settings        PressureSettings
	Probe           PressureProbe
	ValidationKinds []string

	mu                 sync.Mutex
	memSince, cpuSince time.Time
}

// Refuse is "" when kind may take a new lease, else why it may not:
// Probe's reading has crossed Settings' threshold (memory's `full`
// avg10 past MemoryFullAvg10Max, CPU's `some` avg10 past
// CPUSomeAvg10Max) and stayed over it for Settings.Sustained, and kind
// is the one Settings.Priority says pays for it (refusedKind, below).
// A nil Probe, or a failed read, never gates.
func (g *PressureGate) Refuse(kind string, now time.Time) string {
	if g.Probe == nil {
		return ""
	}
	mem, cpu, err := g.Probe.Read()
	if err != nil {
		return ""
	}
	memMax, cpuMax := g.Settings.memoryMax(), g.Settings.cpuMax()
	memSustained, memFor := g.sustain(&g.memSince, mem.Has && mem.FullAvg10 > memMax, now)
	cpuSustained, cpuFor := g.sustain(&g.cpuSince, cpu.Has && cpu.SomeAvg10 > cpuMax, now)
	if !g.refusedKind(kind) {
		return ""
	}
	switch {
	case memSustained:
		return fmt.Sprintf("memory pressure: %.1f%% over %.1f%% for %s", mem.FullAvg10, memMax, memFor.Round(time.Second))
	case cpuSustained:
		return fmt.Sprintf("cpu pressure: %.1f%% over %.1f%% for %s", cpu.SomeAvg10, cpuMax, cpuFor.Round(time.Second))
	default:
		return ""
	}
}

// sustain updates *since (zero the moment over turns false, set to
// now the moment it first turns true) and answers whether it has
// stayed true for at least Settings.sustainedFor(), and for how long —
// never a brief spike.
func (g *PressureGate) sustain(since *time.Time, over bool, now time.Time) (bool, time.Duration) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if !over {
		*since = time.Time{}
		return false, 0
	}
	if since.IsZero() {
		*since = now
	}
	elapsed := now.Sub(*since)
	return elapsed >= g.Settings.sustainedFor(), elapsed
}

// refusedKind is whether kind is the one Settings.Priority says pays
// for sustained pressure first: never one of ValidationKinds, and,
// with Priority set, only its first (lowest) entry — every other
// kind, named or not, is left alone; with no Priority set, every kind
// but ValidationKinds ties for lowest and all are refused alike.
func (g *PressureGate) refusedKind(kind string) bool {
	k := path.Base(kind)
	if slices.ContainsFunc(g.ValidationKinds, func(a string) bool { return path.Base(a) == k }) {
		return false
	}
	if len(g.Settings.Priority) == 0 {
		return true
	}
	return path.Base(g.Settings.Priority[0]) == k
}
