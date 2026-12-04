//go:build darwin

package sandbox

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// DarwinRuntime is the Runtime of ADR-007's darwin amendment: a Mac
// mini has no rootless Podman pod to put a lease in, so each pod is
// instead its own short-lived macOS user — a dscl account CreatePod
// makes and Remove deletes — and the agent's command runs as that
// user's uid, confined by a sandbox-exec (Seatbelt) profile written
// fresh for each run, in place of Podman's user namespace, cgroups and
// nftables rules. It must itself run as root: dscl's own account
// create and delete need it, and so does dropping a child process onto
// another uid (syscall.Credential).
type DarwinRuntime struct {
	// HomesRoot holds every pod's home and temp directories
	// (<HomesRoot>/<pod>/home, <HomesRoot>/<pod>/tmp); DefaultDarwinHomesRoot
	// when empty.
	HomesRoot string

	mu     sync.Mutex
	pods   map[string]*darwinUser
	agents map[string]*darwinAgent
}

// DefaultDarwinHomesRoot is where a pod's ephemeral user's home and
// temp directories live when DarwinRuntime.HomesRoot is empty.
const DefaultDarwinHomesRoot = "/var/mesh/homes"

// darwinUIDBase is the first uid a pod's ephemeral user is tried at:
// macOS reserves uids below 500 for its own accounts, and the node's
// own operator account and any other tool's service accounts sit well
// below this range in practice.
const darwinUIDBase = 510000

// darwinStaffGID is "staff", the group every interactively-created
// macOS user belongs to; a lease's ephemeral user needs no group of
// its own.
const darwinStaffGID = 20

const darwinSandboxExec = "/usr/bin/sandbox-exec"

// darwinUser is one pod's ephemeral macOS account.
type darwinUser struct {
	name     string
	uid, gid int
	home     string
	tmp      string
}

// darwinAgent is a detached agent's process, tracked by StartAgent for
// AgentState, StopAgent and WaitAgent to read and stop from any call.
type darwinAgent struct {
	mu      sync.Mutex
	proc    *os.Process
	running bool
	exit    Exit
}

// NewDarwinRuntime is the darwin Runtime (ADR-007's darwin amendment);
// darwin_other.go's stub is what every other GOOS gets instead. It
// refuses to make one anywhere it cannot itself manage macOS accounts.
func NewDarwinRuntime() (Runtime, error) {
	if os.Geteuid() != 0 {
		return nil, errors.New("sandbox: the darwin runtime creates and removes macOS users, and must run as root")
	}
	return &DarwinRuntime{}, nil
}

func (d *DarwinRuntime) homesRoot() string {
	if d.HomesRoot != "" {
		return d.HomesRoot
	}
	return DefaultDarwinHomesRoot
}

func (d *DarwinRuntime) userFor(pod string) (*darwinUser, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	u, ok := d.pods[pod]
	return u, ok
}

// Version implements Runtime: the macOS release this lane runs on,
// there being no runtime binary of its own to version.
func (d *DarwinRuntime) Version(ctx context.Context) (string, error) {
	out, err := exec.CommandContext(ctx, "sw_vers", "-productVersion").Output()
	if err != nil {
		return "", &RuntimeError{Op: "version", Err: err}
	}
	return "darwin " + strings.TrimSpace(string(out)), nil
}

// CreatePod implements Runtime: a fresh dscl account for spec.Name,
// its own home and temp directories under HomesRoot. spec's Image and
// Network are unread — there is no network-rules init container on
// this lane (see the ADR amendment, "weaker than the Linux lane").
func (d *DarwinRuntime) CreatePod(ctx context.Context, spec PodSpec) (Pod, error) {
	if spec.Name == "" {
		return Pod{}, &RuntimeError{Op: "pod create", Err: errors.New("darwin runtime: pod needs a name")}
	}
	d.mu.Lock()
	if d.pods == nil {
		d.pods = map[string]*darwinUser{}
	}
	if _, ok := d.pods[spec.Name]; ok {
		d.mu.Unlock()
		return Pod{}, &RuntimeError{Op: "pod create", Err: fmt.Errorf("darwin runtime: pod %q already exists", spec.Name)}
	}
	d.mu.Unlock()

	u, err := d.makeUser(ctx, spec.Name)
	if err != nil {
		return Pod{}, &RuntimeError{Op: "pod create", Err: err}
	}

	d.mu.Lock()
	d.pods[spec.Name] = u
	d.mu.Unlock()
	return Pod{Name: spec.Name}, nil
}

// makeUser creates pod's dscl account, locked out of interactive login
// (AuthenticationAuthority ;DisabledUser;, UserShell /usr/bin/false),
// and its home and temp directories, both owned by the new uid.
func (d *DarwinRuntime) makeUser(ctx context.Context, pod string) (*darwinUser, error) {
	uid, err := d.nextFreeUID(ctx)
	if err != nil {
		return nil, fmt.Errorf("darwin runtime: picking a uid: %w", err)
	}
	name := darwinUserName(pod)
	home := filepath.Join(d.homesRoot(), pod, "home")
	tmp := filepath.Join(d.homesRoot(), pod, "tmp")
	path := "/Users/" + name

	steps := [][]string{
		{"-create", path},
		{"-create", path, "UniqueID", strconv.Itoa(uid)},
		{"-create", path, "PrimaryGroupID", strconv.Itoa(darwinStaffGID)},
		{"-create", path, "UserShell", "/usr/bin/false"},
		{"-create", path, "RealName", "mesh lease " + pod},
		{"-create", path, "NFSHomeDirectory", home},
		{"-create", path, "AuthenticationAuthority", ";DisabledUser;"},
	}
	for _, args := range steps {
		out, err := exec.CommandContext(ctx, "dscl", append([]string{"."}, args...)...).CombinedOutput()
		if err != nil {
			return nil, fmt.Errorf("dscl %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
		}
	}

	for _, dir := range []string{home, tmp} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return nil, fmt.Errorf("darwin runtime: %s: %w", dir, err)
		}
		if err := os.Chown(dir, uid, darwinStaffGID); err != nil {
			return nil, fmt.Errorf("darwin runtime: chown %s: %w", dir, err)
		}
	}

	return &darwinUser{name: name, uid: uid, gid: darwinStaffGID, home: home, tmp: tmp}, nil
}

// nextFreeUID is the first uid at or past darwinUIDBase that dscl does
// not already list, so two pods' accounts never collide and a removed
// pod's uid is free for the next one.
func (d *DarwinRuntime) nextFreeUID(ctx context.Context) (int, error) {
	out, err := exec.CommandContext(ctx, "dscl", ".", "-list", "/Users", "UniqueID").Output()
	if err != nil {
		return 0, fmt.Errorf("dscl list: %w", err)
	}
	used := map[int]bool{}
	for _, line := range strings.Split(string(out), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		if n, err := strconv.Atoi(fields[len(fields)-1]); err == nil {
			used[n] = true
		}
	}
	for uid := darwinUIDBase; ; uid++ {
		if !used[uid] {
			return uid, nil
		}
	}
}

// darwinUserName is a dscl record name derived from pod: lowercase
// ASCII and digits and "-" kept, everything else folded to "-",
// prefixed "mesh-" and capped well under macOS's own record-name
// limit.
func darwinUserName(pod string) string {
	var b strings.Builder
	for _, r := range pod {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '-':
			b.WriteRune(r)
		case r >= 'A' && r <= 'Z':
			b.WriteRune(r + ('a' - 'A'))
		default:
			b.WriteRune('-')
		}
	}
	name := "mesh-" + b.String()
	const max = 80
	if len(name) > max {
		name = name[:max]
	}
	return name
}

// Remove implements Runtime: deletes the pod's dscl account and its
// home and temp directories. A pod already removed, or never made, is
// not an error — Session.Close calls Remove unconditionally on every
// way a session ends.
func (d *DarwinRuntime) Remove(ctx context.Context, pod Pod) error {
	d.mu.Lock()
	u, ok := d.pods[pod.Name]
	if ok {
		delete(d.pods, pod.Name)
	}
	d.mu.Unlock()
	if !ok {
		return nil
	}
	return d.removeUser(ctx, u)
}

func (d *DarwinRuntime) removeUser(ctx context.Context, u *darwinUser) error {
	var errs []error
	if out, err := exec.CommandContext(ctx, "dscl", ".", "-delete", "/Users/"+u.name).CombinedOutput(); err != nil {
		errs = append(errs, fmt.Errorf("dscl delete %s: %w: %s", u.name, err, strings.TrimSpace(string(out))))
	}
	if err := os.RemoveAll(u.home); err != nil {
		errs = append(errs, err)
	}
	if err := os.RemoveAll(u.tmp); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// RunAgent implements Runtime: the agent's command, run to its end as
// the pod's own uid under a fresh sandbox-exec profile.
func (d *DarwinRuntime) RunAgent(ctx context.Context, pod Pod, spec AgentSpec) (Exit, error) {
	u, ok := d.userFor(pod.Name)
	if !ok {
		return Exit{}, &RuntimeError{Op: "agent run", Err: fmt.Errorf("darwin runtime: no such pod %q", pod.Name)}
	}
	cmd, err := d.agentCmd(ctx, u, spec)
	if err != nil {
		return Exit{}, &RuntimeError{Op: "agent run", Err: err}
	}
	cmd.Stdin, cmd.Stdout, cmd.Stderr = spec.Stdin, spec.Stdout, spec.Stderr
	if err := cmd.Run(); err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			return Exit{Code: ee.ExitCode()}, nil
		}
		return Exit{}, &RuntimeError{Op: "agent run", Err: err}
	}
	return Exit{}, nil
}

// StartAgent implements Runtime: the agent's command, started detached
// under the same confinement as RunAgent, its streams redirected to
// spec's StdinFile/StdoutFile/StderrFile and its state kept for
// AgentState and StopAgent to read and stop by spec.Name from any
// call.
func (d *DarwinRuntime) StartAgent(ctx context.Context, pod Pod, spec AgentSpec) error {
	u, ok := d.userFor(pod.Name)
	if !ok {
		return &RuntimeError{Op: "agent start", Err: fmt.Errorf("darwin runtime: no such pod %q", pod.Name)}
	}
	cmd, err := d.agentCmd(context.Background(), u, spec)
	if err != nil {
		return &RuntimeError{Op: "agent start", Err: err}
	}
	stdin, stdout, stderr, closers, err := darwinDetachedStreams(spec)
	if err != nil {
		return &RuntimeError{Op: "agent start", Err: err}
	}
	cmd.Stdin, cmd.Stdout, cmd.Stderr = stdin, stdout, stderr

	a := &darwinAgent{running: true}
	d.mu.Lock()
	if d.agents == nil {
		d.agents = map[string]*darwinAgent{}
	}
	d.agents[spec.Name] = a
	d.mu.Unlock()

	if err := cmd.Start(); err != nil {
		for _, c := range closers {
			c.Close()
		}
		return &RuntimeError{Op: "agent start", Err: err}
	}
	a.mu.Lock()
	a.proc = cmd.Process
	a.mu.Unlock()

	go func() {
		waitErr := cmd.Wait()
		for _, c := range closers {
			c.Close()
		}
		a.mu.Lock()
		a.running = false
		var ee *exec.ExitError
		switch {
		case waitErr == nil:
			a.exit = Exit{}
		case errors.As(waitErr, &ee):
			a.exit = Exit{Code: ee.ExitCode()}
		default:
			a.exit = Exit{Code: -1}
		}
		a.mu.Unlock()
	}()
	return nil
}

// darwinDetachedStreams opens a detached agent's stdin, stdout and
// stderr from spec's StdinFile/StdoutFile/StderrFile (empty is
// /dev/null, as the Runtime interface documents), returning every
// opened file to close once the process ends.
func darwinDetachedStreams(spec AgentSpec) (io.Reader, io.Writer, io.Writer, []io.Closer, error) {
	var closers []io.Closer
	stdin := io.Reader(strings.NewReader(""))
	if spec.StdinFile != "" {
		f, err := os.Open(spec.StdinFile)
		if err != nil {
			return nil, nil, nil, closers, err
		}
		stdin, closers = f, append(closers, f)
	}
	openOut := func(path string) (io.Writer, error) {
		if path == "" {
			return io.Discard, nil
		}
		f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
		if err != nil {
			return nil, err
		}
		closers = append(closers, f)
		return f, nil
	}
	stdout, err := openOut(spec.StdoutFile)
	if err != nil {
		return nil, nil, nil, closers, err
	}
	stderr, err := openOut(spec.StderrFile)
	if err != nil {
		return nil, nil, nil, closers, err
	}
	return stdin, stdout, stderr, closers, nil
}

// AgentState implements Runtime from the state StartAgent recorded.
func (d *DarwinRuntime) AgentState(ctx context.Context, name string) (AgentState, error) {
	d.mu.Lock()
	a, ok := d.agents[name]
	d.mu.Unlock()
	if !ok {
		return AgentState{}, ErrNoAgent
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.running {
		return AgentState{Status: "running", Running: true}, nil
	}
	return AgentState{Status: "exited", Running: false, Exit: a.exit}, nil
}

// StopAgent implements Runtime: SIGTERM, then SIGKILL after a 10s
// grace, matching Podman's own `stop --time 10`.
func (d *DarwinRuntime) StopAgent(ctx context.Context, name string) error {
	d.mu.Lock()
	a, ok := d.agents[name]
	d.mu.Unlock()
	if !ok {
		return ErrNoAgent
	}
	a.mu.Lock()
	proc, running := a.proc, a.running
	a.mu.Unlock()
	if !running || proc == nil {
		return nil
	}
	if err := proc.Signal(syscall.SIGTERM); err != nil {
		return &RuntimeError{Op: "agent stop", Err: err}
	}
	timer := time.NewTimer(10 * time.Second)
	defer timer.Stop()
	for {
		a.mu.Lock()
		running = a.running
		a.mu.Unlock()
		if !running {
			return nil
		}
		select {
		case <-timer.C:
			proc.Signal(syscall.SIGKILL)
			return nil
		case <-ctx.Done():
			return nil
		case <-time.After(50 * time.Millisecond):
		}
	}
}

// agentCmd builds the sandbox-exec command for spec, run as u's uid:
// a fresh Seatbelt profile (sandboxProfile) on u's home, temp and
// spec's own Mounts, the environment forced onto u's HOME and TMPDIR.
func (d *DarwinRuntime) agentCmd(ctx context.Context, u *darwinUser, spec AgentSpec) (*exec.Cmd, error) {
	if len(spec.Command) == 0 {
		return nil, errors.New("darwin runtime: agent spec carries no command")
	}
	profile := filepath.Join(u.tmp, ".mesh-sandbox.sb")
	if err := os.WriteFile(profile, []byte(sandboxProfile(u, spec.Mounts)), 0o600); err != nil {
		return nil, fmt.Errorf("darwin runtime: writing sandbox profile: %w", err)
	}

	args := append([]string{"-f", profile}, spec.Command...)
	cmd := exec.CommandContext(ctx, darwinSandboxExec, args...)
	cmd.Dir = u.home
	if spec.Workdir != "" {
		cmd.Dir = spec.Workdir
	}
	cmd.Env = darwinAgentEnv(spec.Env, u)
	cmd.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: uint32(u.uid), Gid: uint32(u.gid)}}
	return cmd, nil
}

// darwinAgentEnv is env with HOME and TMPDIR forced onto u's own
// directories — never whatever the caller guessed, since only this
// runtime knows the pod's ephemeral account — and a default PATH when
// env names none.
func darwinAgentEnv(env []string, u *darwinUser) []string {
	out := make([]string, 0, len(env)+3)
	hasPath := false
	for _, kv := range env {
		switch {
		case strings.HasPrefix(kv, "HOME="), strings.HasPrefix(kv, "TMPDIR="):
			continue
		case strings.HasPrefix(kv, "PATH="):
			hasPath = true
		}
		out = append(out, kv)
	}
	out = append(out, "HOME="+u.home, "TMPDIR="+u.tmp)
	if !hasPath {
		out = append(out, "PATH=/usr/bin:/bin:/usr/sbin:/sbin")
	}
	return out
}

// sandboxProfile is the Seatbelt profile sandbox-exec confines the
// agent's process to: file reads are broad (an Xcode or Android build
// reads widely under /usr, /Library and the SDKs it is given), writes
// are confined to u's own home and temp directories and to spec's own
// Mounts (read-write unless a Mount is ReadOnly), and nothing else
// this lane enforces today — see the ADR amendment, "weaker than the
// Linux lane", for what Podman's pod restricts that this profile does
// not.
func sandboxProfile(u *darwinUser, mounts []Mount) string {
	var extra strings.Builder
	for _, m := range mounts {
		if m.Source == "" {
			continue
		}
		op := "file-read*"
		if !m.ReadOnly {
			op = "file-read* file-write*"
		}
		fmt.Fprintf(&extra, "(allow %s (subpath %q))\n", op, m.Source)
	}
	return fmt.Sprintf(`(version 1)
(deny default)
(allow file-read*)
(allow file-write* (subpath %q))
(allow file-write* (subpath %q))
%s(allow process-fork)
(allow process-exec*)
(allow signal (target self))
(allow sysctl-read)
(allow mach-lookup)
(allow network*)
(allow ipc-posix-shm)
`, u.home, u.tmp, extra.String())
}

// errDarwinNoContainers is every Runtime method this lane has nothing
// to do for: there is no service sidecar, no image and no container
// store on it, only the one ephemeral user a pod is.
var errDarwinNoContainers = errors.New("sandbox: the darwin runtime runs a lease as its own macOS user; it has no sidecars, images or container listing")

func (d *DarwinRuntime) AddSidecar(ctx context.Context, pod Pod, spec SidecarSpec) error {
	return errDarwinNoContainers
}

func (d *DarwinRuntime) ExecSidecar(ctx context.Context, pod Pod, sidecar string, cmd []string) error {
	return errDarwinNoContainers
}

func (d *DarwinRuntime) ProbeTCP(ctx context.Context, pod Pod, image string, port int) error {
	return errDarwinNoContainers
}

func (d *DarwinRuntime) ListContainers(ctx context.Context) ([]Container, error) {
	return nil, errDarwinNoContainers
}

func (d *DarwinRuntime) ListPods(ctx context.Context) ([]PodInfo, error) {
	return nil, errDarwinNoContainers
}

func (d *DarwinRuntime) RemoveContainer(ctx context.Context, name string) error {
	return errDarwinNoContainers
}

func (d *DarwinRuntime) ImageExec(ctx context.Context, image string, cmd []string) (string, error) {
	return "", errDarwinNoContainers
}

// RemoveTree implements Runtime: a plain os.RemoveAll. Unlike Podman's
// rootless store, where the pod's mapped subuids own files the node
// user cannot remove itself, this runtime already runs as root, so
// nothing a pod's ephemeral uid wrote is ever out of its own reach.
func (d *DarwinRuntime) RemoveTree(ctx context.Context, path string) error {
	return os.RemoveAll(path)
}

var _ Runtime = (*DarwinRuntime)(nil)
