// Package sandbox runs an agent session in its own rootless pod (mesh-specs
// ADR 007): the item's workspace and a per-session temporary HOME are the
// only host paths it sees, its environment is built from an allow-list,
// its CPU, memory and processes are capped, and its network reaches the
// public internet but not the LAN or the host.
//
// Runtime is the container runtime; Podman is the one ADR 007 chose on
// Linux, DarwinRuntime (darwin.go, ADR 007's darwin amendment) runs a
// lease as its own short-lived macOS user on a Mac mini, which has no
// Podman, and Fake records what would have run, for tests.
package sandbox

import (
	"context"
	"errors"
	"fmt"
	"io"

	"projectmesh.io/mesh-cli/internal/validate"
)

// Mount is one host path bound into a container: a plain bind mount of
// Source at Target (read-write, unless ReadOnly), or, with Overlay set,
// an overlay whose read-only lower layer is Source: a write under
// Target lands in Upper (and Work, overlayfs's own scratch dir beside
// it), Source itself never written to, so several mounts of one Source
// — a lease's tenant cache, read from but never raced on by another
// lease of the same tenant running at once — each get their own
// private Upper and Work (mesh-cli goal
// a-v1-lease-starts-from-a-warm-cache, item 2). ReadOnly is meaningless
// when Overlay is set.
type Mount struct {
	Source   string
	Target   string
	ReadOnly bool
	Overlay  bool
	Upper    string
	Work     string
}

// Limits cap one container: CPUs (podman --cpus), Memory (--memory, a
// podman size such as "6g") and Pids (--pids-limit). A zero value is
// no flag.
//
// Memory is the request alone (goal a-job-is-sized-by-request-and-
// limit): cgroup v2's soft memory.high, where the container is
// reclaimed and slowed rather than killed. Limit, when given, is the
// hard cap, memory.max, past which the kernel kills it; with no Limit,
// LimitArgs falls back to the old guard, MemoryGuardFactor times the
// request. Priority is the container's place in the node's CPU,
// cgroup v2's cpu.weight (PriorityWeight): a named priority such as
// PriorityMergePath outweighs PriorityBuild so it is not starved of
// CPU by ordinary build work on a loaded node.
type Limits struct {
	CPUs     float64
	Memory   string
	Limit    string
	Pids     int
	Priority string
}

// The sandbox priorities LimitArgs' cpu.weight knows by name
// (PriorityWeight); any other string, or none, gets cgroup v2's own
// default weight.
const (
	// PriorityBuild is an ordinary build or evaluate session's
	// priority: cgroup v2's own default weight.
	PriorityBuild = "build"
	// PriorityMergePath is a merge-queue validation's priority (the
	// catalogue's class 1, "merge path"): weighted above PriorityBuild
	// so it finishes ahead of new builds contending for the same
	// node's CPU.
	PriorityMergePath = "merge-path"
)

// PodSpec is a session's pod: its name and labels, and the network
// rules loaded into it before anything else runs there.
type PodSpec struct {
	Name   string
	Labels map[string]string
	// Image runs the network rules' init container (it carries nft).
	Image string
	// Network is what the pod may reach (NetworkPolicy).
	Network NetworkPolicy
	// UID and GID are the image's declared user (ImageUser), the user
	// the host user is mapped onto inside the pod; zero is
	// DefaultImageUID (KeepIDUserns).
	UID, GID int
}

// Pod is a created pod.
type Pod struct {
	Name string
}

// AgentSpec is the agent's container in a pod.
type AgentSpec struct {
	Name    string
	Image   string
	Workdir string
	// Mounts are the only host paths the container sees.
	Mounts []Mount
	// Devices are host device nodes (such as "/dev/kvm") made available
	// inside the container, one `--device` each: a device lane's own
	// session, an Android emulator needing kvm's hardware acceleration
	// among them, names its device here rather than as a Mount, which
	// podman refuses for a character device. Limits, not this field,
	// still sizes the container: a device lane's own Memory, Limit and
	// Priority on Limits apply exactly as any other spec's do.
	Devices []string
	// Env is the container's whole environment (KEY=VALUE); nothing is
	// inherited from the node's process or the image.
	Env     []string
	Command []string
	Limits  Limits
	// TimeoutSeconds stops the container after that long inside the
	// runtime (a backstop to the node's own context); 0 is none.
	TimeoutSeconds int
	Stdin          io.Reader
	Stdout         io.Writer
	Stderr         io.Writer
	// StdinFile, StdoutFile and StderrFile are a detached agent's
	// streams (StartAgent): host paths, each mounted at its own path by
	// its directory, the prompt read from the first and the agent's
	// output written to the others, so the session's end is read from a
	// file and not from a pipe to the node. Empty is /dev/null.
	StdinFile  string
	StdoutFile string
	StderrFile string
}

// SidecarSpec is a service container in a pod: it shares the pod's
// network and mounts nothing from the host.
type SidecarSpec struct {
	Name    string
	Image   string
	Env     []string
	Command []string
	Limits  Limits
	// Tmpfs are RAM-backed mounts in the container, each with its size
	// filled in (Session.Start: sandbox.services_tmpfs when it named
	// none).
	Tmpfs []Tmpfs
}

// Exit is how the agent's container ended.
type Exit struct {
	Code int
	// OOMKilled is the runtime's own word that the kernel killed the
	// container for memory.
	OOMKilled bool
	// PidsPeak is the container's cgroup v2 pids.peak, the most
	// processes it held at once, set directly on the Fake runtime for
	// tests (sidecars_test.go, beside ServiceStatus.PidsCap); the
	// Podman runtime does not read it today, so it is always 0 there
	// (ADR-007's amendment, a dead service names its own death).
	PidsPeak int
}

// AgentState is a detached agent's container as the runtime reads it.
type AgentState struct {
	// Status is the runtime's own word: "running", "exited", "created"…
	Status  string
	Running bool
	// Exit is how it ended; meaningful once it is not Running.
	Exit Exit
}

// ErrNoAgent is a container the runtime does not have: removed, or
// never started.
var ErrNoAgent = errors.New("sandbox: no such agent container")

// Runtime creates and removes pods and runs containers in them.
type Runtime interface {
	// Version is the runtime's name and version ("podman 5.2.1"); an
	// error is a runtime the node cannot use.
	Version(ctx context.Context) (string, error)
	CreatePod(ctx context.Context, spec PodSpec) (Pod, error)
	// RunAgent runs the agent's container to its end. A non-zero exit is
	// in Exit, not the error; the error is the runtime failing.
	RunAgent(ctx context.Context, pod Pod, spec AgentSpec) (Exit, error)
	// StartAgent starts the agent's container detached (`podman run -d`):
	// it runs on, under its own --timeout, whatever becomes of the node
	// process, its streams in spec's StdinFile/StdoutFile/StderrFile.
	StartAgent(ctx context.Context, pod Pod, spec AgentSpec) error
	// AgentState reads a container by name: running, or exited with its
	// code and whether the OOM killer ended it. A container the runtime
	// does not have is ErrNoAgent.
	AgentState(ctx context.Context, name string) (AgentState, error)
	// StopAgent stops a container by name (SIGTERM, then SIGKILL after
	// a grace) and leaves it for Remove, so its exit can still be read.
	StopAgent(ctx context.Context, name string) error
	// AddSidecar starts a service in the pod, pulling its image when the
	// node does not have it yet (and keeping it: the pull is cached).
	AddSidecar(ctx context.Context, pod Pod, spec SidecarSpec) error
	// ExecSidecar runs cmd in a started sidecar (its health check); an
	// error is a check that did not pass.
	ExecSidecar(ctx context.Context, pod Pod, sidecar string, cmd []string) error
	// ProbeTCP connects to 127.0.0.1:port inside the pod, from a
	// short-lived container of image; an error is nothing listening.
	ProbeTCP(ctx context.Context, pod Pod, image string, port int) error
	// Remove removes the pod, every container in it and the containers'
	// anonymous volumes.
	Remove(ctx context.Context, pod Pod) error
	// RemoveTree removes path from inside the runtime's user namespace,
	// where files the pod's mapped users own are the node user's to
	// remove: the last resort for a session HOME the agent left that
	// the node cannot remove itself.
	RemoveTree(ctx context.Context, path string) error
	// ListContainers lists every container of the node user's store, in any
	// state, with the host paths a running one mounts (Sweep).
	ListContainers(ctx context.Context) ([]Container, error)
	// ListPods lists every pod of the node user's store (Sweep).
	ListPods(ctx context.Context) ([]PodInfo, error)
	// RemoveContainer removes a container and its anonymous volumes,
	// forced.
	RemoveContainer(ctx context.Context, name string) error
	// ImageExec runs cmd in a throwaway container of image — no pod, no
	// network, no mount — and returns its stdout: what the image
	// carries, read once at start (Sandbox.CodexVersion). A non-zero
	// exit, or an image the runtime cannot have, is the error.
	ImageExec(ctx context.Context, image string, cmd []string) (string, error)
}

// Container is one container as the runtime lists it.
type Container struct {
	Name string
	// Pod is the name of the pod it is in, "" for none.
	Pod    string
	Labels map[string]string
	// Running is the runtime's state "running".
	Running bool
	// Infra is a pod's infra container, which runs as long as the pod
	// does and is removed only with it.
	Infra bool
	// Mounts are the host paths bound into it.
	Mounts []string
}

// PodInfo is one pod as the runtime lists it.
type PodInfo struct {
	Name   string
	Labels map[string]string
}

// LimitError is a session killed by its sandbox's limits — memory,
// processes, or the runtime's own timeout. It is the node's condition,
// not the item's failure (ADR 007 Limits): the claim is released, not
// failed.
type LimitError struct {
	// Limit is "memory", "pids" or "timeout".
	Limit string
	// Value is the limit as configured ("6g", "4096", "30m0s").
	Value string
}

func (e *LimitError) Error() string {
	return fmt.Sprintf("sandbox limit: %s (%s) killed the session", e.Limit, e.Value)
}

// ExitError is the agent's container ending non-zero for its own
// reasons.
type ExitError struct {
	Code int
}

func (e *ExitError) Error() string { return fmt.Sprintf("sandbox: agent exited %d", e.Code) }

// RuntimeError is the container runtime itself unable to do what a pod
// needs — never the agent's own command inside one that started fine:
// its rootless storage corrupted or locked (a root `podman` run against
// the same store poisons it — the grapevine incident, 2026-10-15/16,
// memory root-podman-poisons-rootless-storage-2026-10-16), its user
// namespace refused, or no runtime there to ask at all.
// `Podman.CreatePod` (the pod and its network-rules init container),
// `RunAgent`'s container create and `StartAgent` wrap a failure of the
// runtime, not of the agent's exit, in it (internal/sandbox/podman.go);
// `Sandbox.Probe` answers one when it cannot even start a throwaway
// pod. A pull podman refuses stays image_pull_refused, never this: a
// non-zero exit of the agent's own command is never one either.
type RuntimeError struct {
	// Op names what failed: "version", "pod create", "network rules",
	// "agent run", "agent start", "pod remove".
	Op string
	// Err is podman's own words.
	Err error
}

func (e *RuntimeError) Error() string { return fmt.Sprintf("sandbox: runtime: %s: %s", e.Op, e.Err) }
func (e *RuntimeError) Unwrap() error { return e.Err }

// EnvironmentKind implements the kinded interface validate.Kinded reads
// (internal/validate/envkind.go): a *RuntimeError is always
// validate.RuntimeBroken.
func (e *RuntimeError) EnvironmentKind() validate.EnvironmentKind { return validate.RuntimeBroken }

// CacheMountUnsupportedError is podman refusing `--mount type=overlay`
// for a cache mount (Mount.Overlay) because the host's kernel or
// storage driver has no overlay filesystem of its own (podman's own
// "invalid filesystem type \"overlay\"", IsOverlayMountUnsupported) —
// narrower than, and never, a *RuntimeError: the runtime itself still
// starts pods and runs agents fine, only this one mount type is
// refused, and the cache can be built instead by a host-made overlay
// (fuse-overlayfs, outside any container — HostOverlayMount,
// MergeOverlay, ProbeCacheMount) bound in as a plain read-write volume.
// It carries no EnvironmentKind on purpose: unlike RuntimeError, this
// is not validate.RuntimeBroken and must never stop the node claiming.
type CacheMountUnsupportedError struct {
	// Op names what failed: "agent run", "agent start".
	Op string
	// Err is podman's own words.
	Err error
}

func (e *CacheMountUnsupportedError) Error() string {
	return fmt.Sprintf("sandbox: cache mount: %s: %s", e.Op, e.Err)
}
func (e *CacheMountUnsupportedError) Unwrap() error { return e.Err }

// asRuntimeError is err as a *RuntimeError naming op, unless it already
// is one (podman.go's own classification stands); nil is nil.
func asRuntimeError(op string, err error) error {
	if err == nil {
		return nil
	}
	var re *RuntimeError
	if errors.As(err, &re) {
		return re
	}
	return &RuntimeError{Op: op, Err: err}
}

var (
	_ Runtime = (*Podman)(nil)
	_ Runtime = (*Fake)(nil)
)
