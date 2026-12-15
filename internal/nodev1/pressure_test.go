package nodev1

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// fakePressureProbe is a PressureProbe whose reading is fixed.
type fakePressureProbe struct {
	mem, cpu PSIReading
	err      error
}

func (f *fakePressureProbe) Read() (PSIReading, PSIReading, error) {
	return f.mem, f.cpu, f.err
}

// Acceptance check 1: with no v1.pressure.freezable entry set, every
// kind name tried — including the Claude Code and Codex session
// kinds — reads as not freezable.
func TestAgentKindsDefaultNotFreezable(t *testing.T) {
	var s PressureSettings
	for _, kind := range []string{"build", "plan", "validate", "evaluate", "librarian", "goal-chat", "claude-code", "codex"} {
		if s.Freezable(kind) {
			t.Fatalf("Freezable(%q) = true with no v1.pressure.freezable entry, want false", kind)
		}
	}
}

// Acceptance check 2: a fake PSI source at memory full avg10 = 12%
// sustained 35s (over the 5% default, past the 30s window) refuses a
// new build or plan take naming memory pressure; a new validate or
// evaluate take is still admitted.
func TestPressureGateRefusesBuildAndPlanUnderMemoryPressure(t *testing.T) {
	g := &PressureGate{
		ValidationKinds: []string{"validate", "evaluate"},
		Probe:           &fakePressureProbe{mem: PSIReading{FullAvg10: 12, Has: true}},
	}
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for _, kind := range []string{"build", "plan", "validate", "evaluate"} {
		if got := g.Refuse(kind, t0); got != "" {
			t.Fatalf("Refuse(%q, t0) = %q before the window, want open", kind, got)
		}
	}
	t1 := t0.Add(35 * time.Second)
	for _, kind := range []string{"build", "plan"} {
		got := g.Refuse(kind, t1)
		if !strings.HasPrefix(got, "memory pressure") {
			t.Fatalf("Refuse(%q, t1) = %q, want refused for memory pressure", kind, got)
		}
	}
	for _, kind := range []string{"validate", "evaluate"} {
		if got := g.Refuse(kind, t1); got != "" {
			t.Fatalf("Refuse(%q, t1) = %q, want still admitted", kind, got)
		}
	}
}

// Acceptance check 3: a fake PSI source at cpu some avg10 = 45%
// sustained 35s (over the 40% default, past the 30s window), with
// PressurePriority ranking a background kind (librarian) below
// build, refuses only a new take of the lowest-ranked kind, naming
// cpu pressure; a new build or validate take is still admitted.
func TestPressureGatePriorityRefusesOnlyTheLowestRankedUnderCPUPressure(t *testing.T) {
	g := &PressureGate{
		Settings:        PressureSettings{Priority: []string{"librarian", "build"}},
		ValidationKinds: []string{"validate", "evaluate"},
		Probe:           &fakePressureProbe{cpu: PSIReading{SomeAvg10: 45, Has: true}},
	}
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	if got := g.Refuse("librarian", t0); got != "" {
		t.Fatalf("Refuse(librarian, t0) = %q before the window, want open", got)
	}
	t1 := t0.Add(35 * time.Second)
	if got := g.Refuse("librarian", t1); !strings.HasPrefix(got, "cpu pressure") {
		t.Fatalf("Refuse(librarian, t1) = %q, want refused for cpu pressure", got)
	}
	for _, kind := range []string{"build", "validate"} {
		if got := g.Refuse(kind, t1); got != "" {
			t.Fatalf("Refuse(%q, t1) = %q, want still admitted", kind, got)
		}
	}
}

// Acceptance check 4: the per-lease cgroup PSI reader decodes a
// some/full avg10/avg60 PSIReading from one lease's cgroup path,
// independent of the host-level reading.
func TestCgroupPSIDecodesSomeAndFull(t *testing.T) {
	dir := t.TempDir()
	content := "some avg10=1.25 avg60=0.75 avg300=0.10 total=123\n" +
		"full avg10=0.80 avg60=0.40 avg300=0.05 total=45\n"
	if err := os.WriteFile(filepath.Join(dir, "memory.pressure"), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	c := CgroupPSI{Dir: dir}
	mem, cpu := c.Read()
	if !mem.Has || mem.SomeAvg10 != 1.25 || mem.SomeAvg60 != 0.75 || mem.FullAvg10 != 0.80 || mem.FullAvg60 != 0.40 {
		t.Fatalf("Read() mem = %+v, want decoded some/full avg10/avg60", mem)
	}
	if cpu.Has {
		t.Fatalf("Read() cpu = %+v, want no reading: no cpu.pressure file written", cpu)
	}
}

// ProcPressureProbe reads /proc/pressure's own memory and cpu files
// under a fixture Root (written the way hostprobe_linux_test.go's
// hostFixture writes its pressure files) into a PSIReading for each,
// carrying both the `some` and `full` avg10/avg60 values; a Root with
// neither file answers both readings Has false, err nil.
func TestProcPressureProbe(t *testing.T) {
	root := t.TempDir()
	writePressureFixture(t, filepath.Join(root, "proc", "pressure", "memory"),
		"some avg10=3.50 avg60=4.50 avg300=2.00 total=456\nfull avg10=1.20 avg60=0.90 avg300=0.40 total=78\n")
	writePressureFixture(t, filepath.Join(root, "proc", "pressure", "cpu"),
		"some avg10=1.50 avg60=2.50 avg300=1.00 total=123\nfull avg10=0.30 avg60=0.10 avg300=0.05 total=12\n")

	probe := &ProcPressureProbe{Root: root}
	mem, cpu, err := probe.Read()
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if !mem.Has || mem.SomeAvg10 != 3.5 || mem.SomeAvg60 != 4.5 || mem.FullAvg10 != 1.2 || mem.FullAvg60 != 0.9 {
		t.Fatalf("mem = %+v, want decoded some/full avg10/avg60", mem)
	}
	if !cpu.Has || cpu.SomeAvg10 != 1.5 || cpu.SomeAvg60 != 2.5 || cpu.FullAvg10 != 0.3 || cpu.FullAvg60 != 0.1 {
		t.Fatalf("cpu = %+v, want decoded some/full avg10/avg60", cpu)
	}

	emptyRoot := t.TempDir()
	empty := &ProcPressureProbe{Root: emptyRoot}
	mem2, cpu2, err2 := empty.Read()
	if err2 != nil {
		t.Fatalf("Read with neither file present: %v", err2)
	}
	if mem2.Has || cpu2.Has {
		t.Fatalf("mem = %+v, cpu = %+v, want both Has false with neither file present", mem2, cpu2)
	}
}

func writePressureFixture(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestReadPressureSettings(t *testing.T) {
	p := filepath.Join(t.TempDir(), "node.yaml")
	def := PressureSettings{}
	got, err := ReadPressureSettings(p, def)
	if err != nil || got.MemoryFullAvg10Max != 0 || got.CPUSomeAvg10Max != 0 {
		t.Fatalf("no file: %+v %v", got, err)
	}
	if err := os.WriteFile(p, []byte("v1:\n  pressure:\n    memory_full_avg10_max: 8\n    cpu_some_avg10_max: 50\n    sustained: 45s\n    priority: [librarian, build]\n    freezable:\n      librarian: true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err = ReadPressureSettings(p, def)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if got.MemoryFullAvg10Max != 8 || got.CPUSomeAvg10Max != 50 || got.Sustained != 45*time.Second {
		t.Fatalf("read thresholds: %+v", got)
	}
	if len(got.Priority) != 2 || got.Priority[0] != "librarian" || got.Priority[1] != "build" {
		t.Fatalf("read priority: %+v", got.Priority)
	}
	if !got.Freezable("librarian") || got.Freezable("build") {
		t.Fatalf("read freezable: %+v", got.FreezableKinds)
	}
}
