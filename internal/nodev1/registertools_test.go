package nodev1

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"projectmesh.io/mesh-cli/internal/meshapi"
)

// TestRegisterReportsGPUAndToolVersions: a host with a GPU and the
// Android SDK on PATH (nvidia-smi and sdkmanager, faked the way this
// repo's own detection tests fake their inputs) has its register
// payload carry the GPU's model and VRAM and android-sdk with its
// detected version — found by probing LookPath/ToolRun, with no
// test-only config field set on Runtime.Node.
func TestRegisterReportsGPUAndToolVersions(t *testing.T) {
	g := newRig(t, &stubSession{})
	on := map[string]string{
		"nvidia-smi": "/usr/bin/nvidia-smi",
		"sdkmanager": "/opt/android-sdk/cmdline-tools/latest/bin/sdkmanager",
	}
	g.rt.LookPath = func(bin string) (string, error) {
		if p, ok := on[bin]; ok {
			return p, nil
		}
		return "", errors.New("not found")
	}
	g.rt.ToolRun = func(_ context.Context, path string, _ ...string) (string, error) {
		switch path {
		case on["nvidia-smi"]:
			return "NVIDIA A100, 40960\n", nil
		case on["sdkmanager"]:
			return "33.0.3\n", nil
		}
		return "", errors.New("unexpected bin " + path)
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- g.rt.Run(ctx) }()
	waitFor(t, "the node to register", func() bool { return len(g.fake.Calls("register")) == 1 })
	cancel()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the runtime did not stop")
	}

	var reg meshapi.RegisterRequest
	if err := json.Unmarshal(g.fake.Calls("register")[0].Body, &reg); err != nil {
		t.Fatal(err)
	}
	if reg.GPU == nil || reg.GPU.Model != "NVIDIA A100" || reg.GPU.VRAMMB != 40960 {
		t.Fatalf("gpu = %+v, want NVIDIA A100 with 40960 MB", reg.GPU)
	}
	var sdk *meshapi.Tool
	for i := range reg.Tools {
		if reg.Tools[i].Name == "android-sdk" {
			sdk = &reg.Tools[i]
		}
	}
	if sdk == nil || sdk.Version != "33.0.3" {
		t.Fatalf("tools = %+v, want an android-sdk entry at version 33.0.3", reg.Tools)
	}
}
