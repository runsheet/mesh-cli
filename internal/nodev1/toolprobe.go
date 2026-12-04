package nodev1

import (
	"context"
	"os/exec"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"projectmesh.io/mesh-cli/internal/meshapi"
)

// toolProbe is one toolchain probed at register: the program looked
// for on PATH, and the arguments that print its version.
type toolProbe struct {
	name string
	bin  string
	args []string
}

// toolProbes are the toolchains a node reports at register (Mesh v1
// spec amendment, "A node reports its toolchains and GPU"): the direct
// successor of the deleted internal/nodecaps' probes list,
// reimplemented here since nodev1 may not import internal/node or any
// package it pulls in (guard_test.go). The list is of toolchains, not
// of any product's work: a product says what its jobs need in these
// terms, and Mesh does the matching.
var toolProbes = []toolProbe{
	{"go", "go", []string{"env", "GOVERSION"}},
	{"node", "node", []string{"--version"}},
	{"python", "python3", []string{"--version"}},
	{"java", "java", []string{"-version"}},
	{"git", "git", []string{"--version"}},
	{"docker", "docker", []string{"--version"}},
	{"podman", "podman", []string{"--version"}},
	{"xcode", "xcodebuild", []string{"-version"}},
	{"swift", "swift", []string{"--version"}},
	{"android-sdk", "sdkmanager", []string{"--version"}},
	{"terraform", "terraform", []string{"version"}},
}

// toolVersionRe is the first dotted version in a tool's output.
var toolVersionRe = regexp.MustCompile(`\d+(?:\.\d+)+`)

// ToolRunner runs a program and returns what it printed (stdout and
// stderr: java prints its version on stderr).
type ToolRunner func(ctx context.Context, bin string, args ...string) (string, error)

// ExecToolRunner runs bin with a short deadline.
func ExecToolRunner(ctx context.Context, bin string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, bin, args...).CombinedOutput()
	return string(out), err
}

// probeTools is every toolchain lookPath finds, with the version its
// own command prints. A tool that is on PATH but fails to run is left
// out: it cannot run work either.
func probeTools(ctx context.Context, lookPath func(string) (string, error), run ToolRunner) []meshapi.Tool {
	out := []meshapi.Tool{}
	for _, p := range toolProbes {
		path, err := lookPath(p.bin)
		if err != nil || path == "" {
			continue
		}
		text, err := run(ctx, path, p.args...)
		if err != nil {
			continue
		}
		out = append(out, meshapi.Tool{Name: p.name, Version: toolVersionRe.FindString(strings.TrimSpace(text))})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// probeGPU is the host's first GPU nvidia-smi names, with its total
// VRAM in megabytes; nil when nvidia-smi is not on PATH, fails to run,
// or names none.
func probeGPU(ctx context.Context, lookPath func(string) (string, error), run ToolRunner) *meshapi.GPU {
	path, err := lookPath("nvidia-smi")
	if err != nil || path == "" {
		return nil
	}
	text, err := run(ctx, path, "--query-gpu=name,memory.total", "--format=csv,noheader,nounits")
	if err != nil {
		return nil
	}
	line, _, _ := strings.Cut(strings.TrimSpace(text), "\n")
	fields := strings.Split(line, ",")
	if len(fields) != 2 {
		return nil
	}
	model := strings.TrimSpace(fields[0])
	vram, err := strconv.Atoi(strings.TrimSpace(fields[1]))
	if model == "" || err != nil {
		return nil
	}
	return &meshapi.GPU{Model: model, VRAMMB: vram}
}
