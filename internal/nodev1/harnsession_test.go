package nodev1

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"projectmesh.io/mesh-cli/internal/escalate"
	"projectmesh.io/mesh-cli/internal/meshapi"
	"projectmesh.io/mesh-cli/internal/sandbox"
)

// fakeHarnEnv makes this test binary stand in for the harn executable
// in TestAHarnGoalJobRunsInItsPod (HarnSession.PodBinary), run by
// harnHostAgent exactly as sessiontest's fake claude is run by hostAgent.
const fakeHarnEnv = "FAKE_STREAM_HARN"

// maybeRunFakeHarn runs instead of the test binary's own tests when
// fakeHarnEnv is set (TestMain calls it before m.Run()); it never
// returns, so m.Run() is never reached in this process.
func maybeRunFakeHarn() {
	if os.Getenv(fakeHarnEnv) != "1" {
		return
	}
	os.Exit(fakeHarn(os.Stdin, os.Stdout))
}

// fakeHarn speaks the same stream-json protocol as sessiontest.Fake,
// claude's stand-in, but hangs on its first turn unconditionally —
// whatever its prompt, a real brief's templated text rather than a
// trigger word sessiontest.Fake keys off of — until an interrupt
// arrives, answering every control request along the way; that turn's
// result then ends in error, as sessiontest.Fake's own "hang" turn
// does, so the lease's carryOn sends a further turn, which this fake
// answers with success at once, ending the session.
func fakeHarn(stdin io.Reader, stdout io.Writer) int {
	out := os.Getenv("FAKE_HARN_OUT")
	var record io.Writer = io.Discard
	if out != "" {
		if f, err := os.Create(out + ".stdin"); err == nil {
			defer f.Close()
			record = f
		}
	}
	model := "harn-1"
	emit := func(v any) {
		b, _ := json.Marshal(v)
		fmt.Fprintln(stdout, string(b))
	}
	lines := make(chan []byte)
	go func() {
		sc := bufio.NewScanner(stdin)
		sc.Buffer(make([]byte, 0, 64<<10), 16<<20)
		for sc.Scan() {
			fmt.Fprintln(record, sc.Text())
			lines <- append([]byte(nil), sc.Bytes()...)
		}
		close(lines)
	}()
	type msg struct {
		Type      string `json:"type"`
		RequestID string `json:"request_id"`
		Request   struct {
			Subtype string `json:"subtype"`
			Model   string `json:"model"`
		} `json:"request"`
	}
	control := func(m msg) {
		if m.Request.Subtype == "set_model" {
			model = m.Request.Model
		}
		emit(map[string]any{"type": "control_response", "response": map[string]any{"subtype": "success", "request_id": m.RequestID, "response": map[string]any{"model": model}}})
	}
	turn := 0
	cost := 0.0
	for line := range lines {
		var m msg
		if json.Unmarshal(line, &m) != nil {
			continue
		}
		if m.Type == "control_request" {
			control(m)
			continue
		}
		turn++
		emit(map[string]any{"type": "system", "subtype": "init", "session_id": "fake-harn", "model": model})
		emit(map[string]any{"type": "assistant", "session_id": "fake-harn", "message": map[string]any{"id": fmt.Sprintf("msg-%d", turn), "role": "assistant", "model": model, "content": []map[string]any{{"type": "text", "text": "on it"}}}})
		subtype := "success"
		if turn == 1 {
			// the first turn hangs until the lease's own stall escalation
			// interrupts it, answering any control request that arrives
			// meanwhile (set_model included)
			interrupted := false
			for !interrupted {
				l, ok := <-lines
				if !ok {
					return 0
				}
				var c msg
				if json.Unmarshal(l, &c) == nil && c.Type == "control_request" {
					control(c)
					interrupted = c.Request.Subtype == "interrupt"
				}
			}
			subtype = "error_during_execution"
		}
		cost += 0.01
		emit(map[string]any{"type": "result", "subtype": subtype, "is_error": subtype != "success", "result": fmt.Sprintf("turn %d", turn),
			"session_id": "fake-harn", "num_turns": 1, "total_cost_usd": cost,
			"modelUsage": map[string]any{model: map[string]any{"inputTokens": 2, "outputTokens": 1, "costUSD": 0.01}}})
	}
	return 0
}

// harnHostAgent runs a fake pod's agent on the host as hostAgent does,
// with this test binary standing in for harn (fakeHarnEnv) rather than
// claude (sessiontest.Env).
func harnHostAgent(t *testing.T, out string) func(context.Context, sandbox.AgentSpec) (sandbox.Exit, error) {
	t.Helper()
	nodeBin, err := exec.LookPath("node")
	if err != nil {
		t.Skip("no node on this machine to run the pod's git bridge")
	}
	return func(ctx context.Context, spec sandbox.AgentSpec) (sandbox.Exit, error) {
		argv := slices.Clone(spec.Command)
		if argv[0] == "node" {
			argv[0] = nodeBin
		}
		cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
		cmd.Dir = spec.Workdir
		cmd.Env = append(slices.Clone(spec.Env), fakeHarnEnv+"=1", "FAKE_HARN_OUT="+out, "PATH="+filepath.Dir(nodeBin)+":"+sandbox.DefaultPath)
		cmd.Stdin, cmd.Stdout, cmd.Stderr = spec.Stdin, spec.Stdout, spec.Stderr
		if ln := takeGitBridgeListener(t); ln != nil {
			ln.Close()
		}
		err := cmd.Run()
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			return sandbox.Exit{Code: ee.ExitCode()}, nil
		}
		return sandbox.Exit{}, err
	}
}

// A lease routed to the harn harness runs its session on HarnSession in
// its own sandboxed pod exactly as a claude-code lease does (podRig):
// the stand-in harn started there, pinned by HarnSession.Version and
// the pod image's digest (ImageDigestOf), is read over the stream
// protocol for its events, usage and finish, and a stall escalation's
// interrupt — sent to the lease, not injected directly into the fake —
// reaches the running harn process.
func TestAHarnGoalJobRunsInItsPod(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	sess := &HarnSession{PodBinary: self, Logf: t.Logf, Version: "harn-1.4.2", StallAfter: 300 * time.Millisecond}
	g, sb := actorRig(t, sess)
	g.rt.HarnPin = &HarnPin{Version: "1.4.2", SHA256: strings.Repeat("a", 64)}
	g.rt.Pods = &sandbox.Sandbox{Runtime: sb, Logf: t.Logf, Config: sandbox.Config{
		Image:          "mesh-node:test",
		Limits:         sandbox.Limits{CPUs: 2, Memory: "6g", Pids: 4096},
		ServicesLimits: sandbox.Limits{CPUs: 2, Memory: "4g"},
		Registries:     sandbox.DefaultRegistries,
		ServiceTimeout: 5 * time.Second,
	}}
	ln := freeListener(t)
	g.rt.gitBridgePort = ln.Addr().(*net.TCPAddr).Port

	var inspected []string
	g.rt.ImageDigestOf = func(_ context.Context, ref string) (string, error) {
		inspected = append(inspected, ref)
		return "sha256:abc123", nil
	}

	out := filepath.Join(t.TempDir(), "harn")
	sb.Agent = harnHostAgent(t, out)

	job := g.offer(t, func(b *meshapi.Brief) {
		b.FinishTool, b.FinishSchema = "", nil
		b.Harness.Name = "harn"
		b.Harness.Model = meshapi.ModelPolicy{Default: "haiku", Escalate: []string{"sonnet", "opus"}, On: []string{escalate.OnStall}, Max: "sonnet"}
	})
	run(t, g, context.Background())

	fin := g.fake.Calls("finish")
	if len(fin) != 1 {
		t.Fatalf("%d finishes; hand-backs %+v", len(fin), g.fake.Calls("hand-back"))
	}
	var req meshapi.FinishRequest
	if err := json.Unmarshal(fin[0].Body, &req); err != nil {
		t.Fatal(err)
	}
	if req.Harness != "harn" || req.HarnessVersion != "harn-1.4.2" || req.ImageDigest != "sha256:abc123" || req.Model != "sonnet" {
		t.Fatalf("finish provenance %+v", req)
	}
	if !slices.Equal(inspected, []string{"mesh-node:test"}) {
		t.Errorf("inspected %v, want the pod's image alone", inspected)
	}

	stdin, err := os.ReadFile(out + ".stdin")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(stdin), `"subtype":"interrupt"`) {
		t.Fatalf("the interrupt never reached the running harn process:\n%s", stdin)
	}

	assertReleased(t, g, job)
}
