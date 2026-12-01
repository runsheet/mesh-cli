package nodev1

import "testing"

// HarnPinFromImage reads the binary's own embedded Containerfile's
// ARG HARN_VERSION/HARN_SHA256_AMD64/HARN_SHA256_ARM64, the version and
// checksum the image actually pins harn at (images/node/Containerfile),
// so a node built from it is pinned with no node.yaml key of its own.
func TestHarnPinFromImageReadsTheEmbeddedContainerfile(t *testing.T) {
	args := harnPinArgsFromImage()
	if args["HARN_VERSION"] == "" || args["HARN_SHA256_AMD64"] == "" || args["HARN_SHA256_ARM64"] == "" {
		t.Fatalf("harnPinArgsFromImage() = %+v; the embedded Containerfile must pin all three", args)
	}

	amd64 := harnPinForArch(args, "amd64")
	if amd64 == nil || amd64.Version != args["HARN_VERSION"] || amd64.SHA256 != args["HARN_SHA256_AMD64"] {
		t.Fatalf("harnPinForArch(amd64) = %+v, want version %q sha256 %q", amd64, args["HARN_VERSION"], args["HARN_SHA256_AMD64"])
	}
	arm64 := harnPinForArch(args, "arm64")
	if arm64 == nil || arm64.Version != args["HARN_VERSION"] || arm64.SHA256 != args["HARN_SHA256_ARM64"] {
		t.Fatalf("harnPinForArch(arm64) = %+v, want version %q sha256 %q", arm64, args["HARN_VERSION"], args["HARN_SHA256_ARM64"])
	}

	// an architecture the image pins no checksum for is unpinned, not a
	// pin missing just its checksum
	if got := harnPinForArch(args, "riscv64"); got != nil {
		t.Fatalf("harnPinForArch(riscv64) = %+v, want nil", got)
	}

	// this test's own machine, through the exported func: amd64 or
	// arm64 (the only arches the image pins), set
	if got := HarnPinFromImage(); !got.set() {
		t.Fatalf("HarnPinFromImage() = %+v, want a set pin for this test's GOARCH", got)
	}
}

// A HarnPin missing either field alone, as the Containerfile would name
// it with one ARG line dropped, is unset: sessionFor refuses it exactly
// as a nil HarnPin (TestAHarnJobWithoutAPinIsRefused).
func TestHarnPinForArchRefusesAHalfPin(t *testing.T) {
	if got := harnPinForArch(map[string]string{"HARN_VERSION": "1.4.2"}, "amd64"); got != nil {
		t.Fatalf("harnPinForArch with no checksum = %+v, want nil", got)
	}
	if got := harnPinForArch(map[string]string{"HARN_SHA256_AMD64": "abc"}, "amd64"); got != nil {
		t.Fatalf("harnPinForArch with no version = %+v, want nil", got)
	}
}
