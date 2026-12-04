package nodev1

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"projectmesh.io/mesh-cli/internal/harness"
)

// fakePSI is a PSISource a test can set a fixed PSIReading on.
type fakePSI struct {
	reading PSIReading
}

func (f *fakePSI) Read() (PSIReading, error) { return f.reading, nil }

// With no v1.pressure.freezable entry set, every kind name the node
// runs today — harness.AllJobKinds, and the Claude Code and Codex
// session kinds (harnessesKnown) beside them — reads as not freezable:
// a lease is never paused mid-run until node.yaml says to.
func TestAgentKindsDefaultNotFreezable(t *testing.T) {
	var s PressureSettings
	tried := append([]string{}, harness.AllJobKinds...)
	tried = append(tried, harnessesKnown...)
	for _, kind := range tried {
		if s.Freezable(kind) {
			t.Fatalf("PressureSettings{}.Freezable(%q) = true, want false with no freezable entry set", kind)
		}
	}
}

// Sustained memory pressure refuses a new build or plan take (both
// ranked below validate, the default mem floor) while admitting
// validate and evaluate.
func TestPressureGateRefusesBuildUnderSustainedMemoryPressure(t *testing.T) {
	src := &fakePSI{reading: PSIReading{MemFullAvg10: 12}} // over the 5% default
	now := time.Now()
	g := &PressureGate{Source: src, Now: func() time.Time { return now }}

	for _, kind := range []string{"build", "plan", "validate", "evaluate"} {
		if got := g.Admit(kind); got != "" {
			t.Fatalf("Admit(%q) = %q before the window elapsed, want admitted", kind, got)
		}
	}

	now = now.Add(35 * time.Second) // past the 30s default window

	if got := g.Admit("build"); got == "" {
		t.Fatal("Admit(build) admitted with memory pressure sustained 35s, want refused")
	}
	if got := g.Admit("plan"); got == "" {
		t.Fatal("Admit(plan) admitted with memory pressure sustained 35s, want refused")
	}
	if got := g.Admit("validate"); got != "" {
		t.Fatalf("Admit(validate) = %q, want still admitted under memory pressure", got)
	}
	if got := g.Admit("evaluate"); got != "" {
		t.Fatalf("Admit(evaluate) = %q, want still admitted under memory pressure", got)
	}
}

// Sustained CPU pressure, with librarian ranked below build, refuses
// only the lowest-ranked kind: build and validate are still admitted.
func TestPressureGateRefusesOnlyLowestRankedUnderSustainedCPUPressure(t *testing.T) {
	src := &fakePSI{reading: PSIReading{CPUSomeAvg10: 45}} // over the 40% default
	now := time.Now()
	settings := PressureSettings{Priority: PressurePriority{"librarian", "build", "validate"}}
	g := &PressureGate{Settings: settings, Source: src, Now: func() time.Time { return now }}

	for _, kind := range []string{"librarian", "build", "validate"} {
		if got := g.Admit(kind); got != "" {
			t.Fatalf("Admit(%q) = %q before the window elapsed, want admitted", kind, got)
		}
	}

	now = now.Add(35 * time.Second) // past the 30s default window

	if got := g.Admit("librarian"); got == "" {
		t.Fatal("Admit(librarian) admitted with cpu pressure sustained 35s, want refused")
	}
	if got := g.Admit("build"); got != "" {
		t.Fatalf("Admit(build) = %q, want still admitted under cpu pressure", got)
	}
	if got := g.Admit("validate"); got != "" {
		t.Fatalf("Admit(validate) = %q, want still admitted under cpu pressure", got)
	}
}

// CgroupPSIReader decodes one lease's own cgroup's memory.pressure
// into the same some/full avg10/avg60 shape as the host's reading,
// independent of it: no host-level fixture is set up here at all.
func TestCgroupPSIReaderDecodesItsOwnCgroup(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "sys", "fs", "cgroup", "mesh-lease-abc")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	mem := "some avg10=3.00 avg60=2.00 avg300=1.00 total=1234\n" +
		"full avg10=1.50 avg60=1.00 avg300=0.50 total=500\n"
	if err := os.WriteFile(filepath.Join(dir, "memory.pressure"), []byte(mem), 0o644); err != nil {
		t.Fatal(err)
	}
	// cpu.pressure carries no `full` line, as the kernel's own never
	// does.
	cpu := "some avg10=7.00 avg60=6.00 avg300=5.00 total=999\n"
	if err := os.WriteFile(filepath.Join(dir, "cpu.pressure"), []byte(cpu), 0o644); err != nil {
		t.Fatal(err)
	}

	r := &CgroupPSIReader{Root: root, CgroupPath: "mesh-lease-abc"}
	got, err := r.Read()
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	want := PSIReading{
		MemSomeAvg10: 3, MemSomeAvg60: 2,
		MemFullAvg10: 1.5, MemFullAvg60: 1,
		CPUSomeAvg10: 7, CPUSomeAvg60: 6,
	}
	if got != want {
		t.Fatalf("Read() = %+v, want %+v", got, want)
	}
}

// node.yaml's v1.pressure overrides def field by field.
func TestReadPressureSettings(t *testing.T) {
	p := filepath.Join(t.TempDir(), "node.yaml")
	def := PressureSettings{CPUFloor: "build"}
	if got, err := ReadPressureSettings(p, def); err != nil || got.MemFloor != "" {
		t.Fatalf("no file: %+v %v", got, err)
	}
	cfg := "v1:\n  pressure:\n    cpu_some_avg10_max: 30\n    mem_full_avg10_max: 8\n    window: 45s\n" +
		"    priority: [librarian, build, validate]\n    mem_floor: build\n    freezable:\n      research: true\n"
	if err := os.WriteFile(p, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := ReadPressureSettings(p, def)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if got.CPUSomeAvg10Max != 30 || got.MemFullAvg10Max != 8 || got.Window != 45*time.Second || got.MemFloor != "build" {
		t.Fatalf("read: %+v", got)
	}
	if !reflect.DeepEqual(got.Priority, PressurePriority{"librarian", "build", "validate"}) {
		t.Fatalf("priority: %+v", got.Priority)
	}
	if got.CPUFloor != "build" {
		t.Fatalf("cpu_floor left as def's own: %q", got.CPUFloor)
	}
	if !got.Freezable("research") || got.Freezable("build") {
		t.Fatalf("freezable: %+v", got.FreezableKinds)
	}
}
