package nodev1

import (
	"context"
	"errors"
	"testing"

	"projectmesh.io/mesh-cli/internal/meshapi"
)

// TestProbeToolsReportsWhatItFinds: each toolchain on PATH, with the
// first dotted version its command prints; a tool not on PATH, or one
// that fails to run, is left out.
func TestProbeToolsReportsWhatItFinds(t *testing.T) {
	on := map[string]string{
		"go":         "go1.26.10\n",
		"node":       "v22.11.0\n",
		"java":       "openjdk version \"21.0.4\" 2024-07-16\n",
		"xcodebuild": "Xcode 16.2\nBuild version 16C5032a\n",
		"podman":     "", // fails to run
	}
	look := func(bin string) (string, error) {
		if _, ok := on[bin]; ok {
			return "/usr/bin/" + bin, nil
		}
		return "", errors.New("not found")
	}
	run := func(_ context.Context, path string, _ ...string) (string, error) {
		bin := path[len("/usr/bin/"):]
		if bin == "podman" {
			return "", errors.New("exit status 125")
		}
		return on[bin], nil
	}
	got := probeTools(context.Background(), look, run)
	want := []meshapi.Tool{{Name: "go", Version: "1.26.10"}, {Name: "java", Version: "21.0.4"}, {Name: "node", Version: "22.11.0"}, {Name: "xcode", Version: "16.2"}}
	if len(got) != len(want) {
		t.Fatalf("tools: %+v, want %+v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("tool %d: %+v, want %+v", i, got[i], want[i])
		}
	}
}

// TestProbeToolsFindsNothingOnABareHost: no toolchain is an empty
// list, not nil, so Mesh stores "has none" rather than "never said".
func TestProbeToolsFindsNothingOnABareHost(t *testing.T) {
	got := probeTools(context.Background(), func(string) (string, error) { return "", errors.New("no") }, nil)
	if got == nil || len(got) != 0 {
		t.Fatalf("tools: %#v", got)
	}
}

// TestProbeGPUReadsModelAndVRAM: nvidia-smi's csv line, trimmed of its
// unit, is the GPU's model and VRAM in megabytes.
func TestProbeGPUReadsModelAndVRAM(t *testing.T) {
	look := func(bin string) (string, error) {
		if bin == "nvidia-smi" {
			return "/usr/bin/nvidia-smi", nil
		}
		return "", errors.New("not found")
	}
	run := func(_ context.Context, _ string, _ ...string) (string, error) {
		return "NVIDIA A100, 40960\n", nil
	}
	gpu := probeGPU(context.Background(), look, run)
	if gpu == nil || gpu.Model != "NVIDIA A100" || gpu.VRAMMB != 40960 {
		t.Fatalf("gpu: %+v", gpu)
	}
}

// TestProbeGPUReportsNoneWithoutNvidiaSMI: a host with no nvidia-smi
// on PATH reports no GPU.
func TestProbeGPUReportsNoneWithoutNvidiaSMI(t *testing.T) {
	look := func(string) (string, error) { return "", errors.New("not found") }
	if gpu := probeGPU(context.Background(), look, nil); gpu != nil {
		t.Fatalf("gpu: %+v, want none", gpu)
	}
}
