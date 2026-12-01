package nodev1

import (
	"regexp"
	"runtime"

	nodeimage "projectmesh.io/mesh-cli/images/node"
)

// harnPinArgRE matches the Containerfile's ARG lines that pin harn:
// ARG HARN_VERSION=1.4.2, ARG HARN_SHA256_AMD64=..., ARG HARN_SHA256_ARM64=...
// (images/node/Containerfile).
var harnPinArgRE = regexp.MustCompile(`(?m)^ARG (HARN_VERSION|HARN_SHA256_AMD64|HARN_SHA256_ARM64)=(\S+)$`)

// harnPinArgsFromImage is the Containerfile's own ARG HARN_VERSION,
// HARN_SHA256_AMD64 and HARN_SHA256_ARM64 lines, by name, as the binary's
// embedded images/node/Containerfile names them.
func harnPinArgsFromImage() map[string]string {
	args := map[string]string{}
	for _, m := range harnPinArgRE.FindAllSubmatch(nodeimage.Containerfile, -1) {
		args[string(m[1])] = string(m[2])
	}
	return args
}

// harnPinForArch is the HarnPin args names for arch ("amd64", "arm64"):
// nil for an arch the Containerfile pins no checksum for, or when either
// field would be blank.
func harnPinForArch(args map[string]string, arch string) *HarnPin {
	var sha string
	switch arch {
	case "amd64":
		sha = args["HARN_SHA256_AMD64"]
	case "arm64":
		sha = args["HARN_SHA256_ARM64"]
	}
	pin := &HarnPin{Version: args["HARN_VERSION"], SHA256: sha}
	if !pin.set() {
		return nil
	}
	return pin
}

// HarnPinFromImage is the HarnPin this machine's architecture gets from
// the binary's own embedded node image (images/node/Containerfile): the
// same version and checksum the image installs harn at, so a node
// becomes pinned the moment it runs a binary built with that image,
// with no node.yaml key of its own to set (docs/adr/adr-007-the-
// sandbox-on-the-node.md's 2026-12-01 amendment). Nil when the embedded
// Containerfile names no checksum for runtime.GOARCH — an architecture
// the image does not build harn for — so a node on it refuses every
// harn lease at claim, as one with no pin configured.
func HarnPinFromImage() *HarnPin {
	return harnPinForArch(harnPinArgsFromImage(), runtime.GOARCH)
}
