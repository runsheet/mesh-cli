package validate

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
)

// Runner runs one step's command with a timeout, streaming its output.
// The exit code is what the process (or, on a timeout, the runner's own
// convention — HostRunner uses 124, matching GNU timeout) reports; err is
// an infrastructure failure, not the command's own exit status.
type Runner interface {
	Run(ctx context.Context, cmd string, timeout time.Duration, stdout, stderr io.Writer) (exitCode int, err error)
}

// HostRunner runs a step's command with `sh -c` directly in Dir — the
// unsandboxed path, until the sandbox runtime is present.
type HostRunner struct {
	Dir string
	// Env is the steps' whole environment; nil inherits the process's.
	Env []string
}

// Run implements Runner: the command is killed at the timeout, reporting
// exit code 124 (the convention `timeout` itself uses). The command runs
// in its own process group (setProcessGroup) so a step that forks — a
// shell script running a further command — is killed whole: killing only
// the shell would leave its child running and holding stdout/stderr open,
// hanging Wait indefinitely.
func (r HostRunner) Run(ctx context.Context, cmd string, timeout time.Duration, stdout, stderr io.Writer) (int, error) {
	if timeout <= 0 {
		timeout = DefaultTimeout
	}

	c := exec.Command("sh", "-c", cmd)
	c.Dir = r.Dir
	c.Env = r.Env
	c.Stdout = stdout
	c.Stderr = stderr
	setProcessGroup(c)

	if err := c.Start(); err != nil {
		return -1, err
	}

	done := make(chan error, 1)
	go func() { done <- c.Wait() }()

	timer := time.NewTimer(timeout)
	defer timer.Stop()

	select {
	case err := <-done:
		if err == nil {
			return 0, nil
		}
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			return ee.ExitCode(), nil
		}
		return -1, err
	case <-timer.C:
		killGroup(c.Process.Pid)
		<-done
		return 124, nil
	case <-ctx.Done():
		killGroup(c.Process.Pid)
		<-done
		return -1, ctx.Err()
	}
}

// Options configures Run.
type Options struct {
	// Dir is the workspace the steps ran (and run) in — results files
	// and artifact digests are relative to it.
	Dir string
	// ContinueOnFailure runs every selected step regardless of an
	// earlier failure; otherwise the first failing step stops the run.
	ContinueOnFailure bool
	// Redact masks what a step's output must not carry — the values of
	// the run's environment — before it is kept on the StepResult (Output
	// and Tail); nil keeps it as it is. Token shapes are masked either
	// way (RedactTokens).
	Redact func(string) string
	// FailFast stops the run at its first failing command: the lanes
	// still running are cancelled and their commands left out of the
	// results, as if never run (a sharded step's missing shards are
	// named "not run"). WithFailFast on Run's ctx asks the same.
	FailFast bool
	// OnTest, when set, is called with each test's result as it streams
	// off a unit's own stdout — pass, fail or skip — the instant that
	// test's terminating go-test-json event is read, the step (and the
	// run) still going: a caller watching a long suite sees a failure
	// as it happens rather than only once the whole step ends. A
	// failing test's TestResult carries its accumulated output, as the
	// final parse's does; a pass or skip carries none. Stdout that is
	// not go test -json yields no calls. May be called concurrently
	// from different lanes' units. WithOnTest on Run's ctx asks the
	// same, for a runner whose Options it does not build.
	OnTest func(TestResult)
	// OnLane, when set, is called once as each unit — a step with no
	// shards, or one shard of a sharded step — starts running, naming
	// it "<step>" or "<step>-<index>" (unitName; the same scheme
	// stop_suite's step and index name) and a stop func the caller may
	// call once, with a reason, to end that unit alone: its running
	// command is cancelled, its StepResult (ShardResult, for a shard)
	// answers Stopped and StopReason with a non-zero ExitCode, and the
	// run's other units go on — except any still queued behind it in
	// a lane it shares with other unsharded steps (no Group, or the
	// same Group): a stop leaves that lane the way a failing exit
	// would, so the lane's pod goes with it while the run's other
	// lanes are untouched. Calling stop once the unit has ended does
	// nothing. WithOnLane on Run's ctx asks the same, for a runner
	// whose Options it does not build (stop_suite, ADR-049).
	OnLane func(name string, stop func(reason string))
}

type failFastKey struct{}

// WithFailFast is ctx asking Run to stop at the first failing command
// (Options.FailFast): how a caller asks it through a runner whose
// Options it does not build (run_suite's fail_fast, ADR-049).
func WithFailFast(ctx context.Context) context.Context {
	return context.WithValue(ctx, failFastKey{}, true)
}

// FailFastAsked says whether ctx asks for fail fast (WithFailFast).
func FailFastAsked(ctx context.Context) bool {
	v, _ := ctx.Value(failFastKey{}).(bool)
	return v
}

type onTestKey struct{}

// WithOnTest is ctx asking Run to call fn with each test's result as it
// streams (Options.OnTest): how a caller asks it through a runner whose
// Options it does not build (run_suite's live poll, ADR-049).
func WithOnTest(ctx context.Context, fn func(TestResult)) context.Context {
	return context.WithValue(ctx, onTestKey{}, fn)
}

// OnTestFunc is the OnTest callback ctx carries (WithOnTest), nil when
// none was set.
func OnTestFunc(ctx context.Context) func(TestResult) {
	fn, _ := ctx.Value(onTestKey{}).(func(TestResult))
	return fn
}

type onLaneKey struct{}

// WithOnLane is ctx asking Run to call fn as each lane starts
// (Options.OnLane): how a caller asks it through a runner whose Options
// it does not build (stop_suite, ADR-049).
func WithOnLane(ctx context.Context, fn func(name string, stop func(reason string))) context.Context {
	return context.WithValue(ctx, onLaneKey{}, fn)
}

// OnLaneFunc is the OnLane callback ctx carries (WithOnLane), nil when
// none was set.
func OnLaneFunc(ctx context.Context) func(name string, stop func(reason string)) {
	fn, _ := ctx.Value(onLaneKey{}).(func(name string, stop func(reason string)))
	return fn
}

type onActivityKey struct{}

// WithOnActivity is ctx asking Run to call fn whenever the run shows it
// is working: a unit's command wrote to its stdout or stderr (a test
// event is a line of stdout), or a lane is opening (Busy). what names
// which, for a log. fn is called from whichever goroutine saw it, as
// often as the run writes; the caller throttles. A run that writes
// nothing and opens nothing calls it never: that silence is what the
// caller's stall limit is for (ADR-049 amendment, step progress).
func WithOnActivity(ctx context.Context, fn func(what string)) context.Context {
	return context.WithValue(ctx, onActivityKey{}, fn)
}

// OnActivityFunc is the callback ctx carries (WithOnActivity), nil when
// none was set.
func OnActivityFunc(ctx context.Context) func(what string) {
	fn, _ := ctx.Value(onActivityKey{}).(func(what string))
	return fn
}

// busyEvery is how often Busy says its work is still going.
var busyEvery = 30 * time.Second

// Busy tells ctx's OnActivity that what is under way, now and every
// busyEvery until the func it answers is called or ctx ends: for work
// that is the node's own and writes nothing while it goes, a lane
// opening or waiting for its room. Without an OnActivity it does
// nothing.
func Busy(ctx context.Context, what string) (done func()) {
	fn := OnActivityFunc(ctx)
	if fn == nil {
		return func() {}
	}
	fn(what)
	end := make(chan struct{})
	var once sync.Once
	go func() {
		t := time.NewTicker(busyEvery)
		defer t.Stop()
		for {
			select {
			case <-end:
				return
			case <-ctx.Done():
				return
			case <-t.C:
				fn(what)
			}
		}
	}()
	return func() { once.Do(func() { close(end) }) }
}

// activityWriter passes a unit's output on to w and tells fn of every
// write that carried something.
type activityWriter struct {
	w    io.Writer
	fn   func(what string)
	what string
}

func (a activityWriter) Write(p []byte) (int, error) {
	if len(p) > 0 {
		a.fn(a.what)
	}
	return a.w.Write(p)
}

// outputCap is the total bytes of a step's combined stdout+stderr kept
// on its StepResult — the head and the tail, split evenly for a passing
// step, and mostly the tail for a failing one, where the cause is.
const outputCap = 8 * 1024

// TailLines and tailCap bound a failing step's Tail: its last 200
// lines, in at most 32 KiB.
const (
	TailLines = 200
	tailCap   = 32 * 1024
)

// tokenShapes are credentials by their look, masked in any step output
// whatever the run's environment named: GitHub's (ghs_, ghp_, gho_,
// ghu_, ghr_, github_pat_), runsheet's rs_, Anthropic's and OpenAI's
// sk- keys, and a bearer header's value.
var tokenShapes = regexp.MustCompile(`\b(gh[spour]_[A-Za-z0-9]{16,}|github_pat_[A-Za-z0-9_]{20,}|rs_[A-Za-z0-9_-]{16,}|sk-[A-Za-z0-9_-]{20,})|(?i:bearer\s+)[A-Za-z0-9._~+/=-]{16,}`)

// RedactTokens masks every token-shaped string in s.
func RedactTokens(s string) string {
	return tokenShapes.ReplaceAllString(s, "[redacted]")
}

// lastLines is the last n lines of s, within max bytes.
func lastLines(s string, n, max int) string {
	s = strings.TrimRight(s, "\n")
	i := len(s)
	for k := 0; k < n && i > 0; k++ {
		j := strings.LastIndexByte(s[:i], '\n')
		if j < 0 {
			i = 0
			break
		}
		i = j
	}
	out := s[i:]
	out = strings.TrimPrefix(out, "\n")
	if len(out) > max {
		out = out[len(out)-max:]
		if j := strings.IndexByte(out, '\n'); j >= 0 {
			out = out[j+1:]
		}
	}
	return out
}

// testEventWriter feeds a unit's stdout to onTest one go-test-json line
// at a time, as the bytes arrive — never waiting for the unit's command
// to finish — so OnTest fires while the step (and the run) is still
// going. It mirrors ParseGoTestJSONTests' per-test state (each open
// test's accumulated "output" events, by package and test name) so a
// streamed failing test's TestResult carries the same Output the final,
// whole-stream parse would give it.
type testEventWriter struct {
	onTest func(TestResult)
	open   map[string]*strings.Builder
	buf    []byte
}

func newTestEventWriter(onTest func(TestResult)) *testEventWriter {
	return &testEventWriter{onTest: onTest, open: map[string]*strings.Builder{}}
}

// Write never errs: a line that is not valid go-test-json, or carries no
// Test name, is silently not a test event.
func (w *testEventWriter) Write(p []byte) (int, error) {
	w.buf = append(w.buf, p...)
	for {
		i := bytes.IndexByte(w.buf, '\n')
		if i < 0 {
			break
		}
		line := w.buf[:i]
		w.buf = w.buf[i+1:]
		w.line(line)
	}
	return len(p), nil
}

func (w *testEventWriter) line(line []byte) {
	if len(line) == 0 {
		return
	}
	var ev struct {
		Action  string  `json:"Action"`
		Package string  `json:"Package"`
		Test    string  `json:"Test"`
		Output  string  `json:"Output"`
		Elapsed float64 `json:"Elapsed"`
	}
	if err := json.Unmarshal(line, &ev); err != nil || ev.Test == "" {
		return
	}
	k := ev.Package + "\x00" + ev.Test
	switch ev.Action {
	case "output":
		b, ok := w.open[k]
		if !ok {
			b = &strings.Builder{}
			w.open[k] = b
		}
		b.WriteString(ev.Output)
	case "pass", "fail", "skip":
		tr := TestResult{Name: ev.Test, Package: ev.Package, Action: ev.Action, ElapsedMs: int64(ev.Elapsed * 1000)}
		if b, ok := w.open[k]; ok {
			if ev.Action == "fail" {
				tr.Output = b.String()
			}
			delete(w.open, k)
		}
		w.onTest(tr)
	}
}

// LaneRunner is a Runner that can make another runner beside itself:
// a pod of its own, with its own services, for a group or a shard to run
// in while the others run (Run). release removes it.
type LaneRunner interface {
	Runner
	Lane(ctx context.Context, name string) (r Runner, release func(), err error)
}

// FirstLaneReleaser is a LaneRunner whose own pod — the first lane's —
// can be given back once that lane has run, while the other lanes go
// on: its sidecars (a Postgres) idle no longer than its steps need them.
type FirstLaneReleaser interface {
	ReleaseFirst()
}

// unit is one command Run runs: a step, or one shard of it.
type unit struct {
	step  int
	shard int
	total int
}

// ran is what one unit's command did.
type ran struct {
	stdout, stderr bytes.Buffer
	exitCode       int
	runErr         error
	duration       time.Duration
	stopped        bool
	stopReason     string

	// what the supervisor read and decided once the command ended
	// (supervise.go): the unit's results, parsed then; the tests whose
	// silence stopped it; whether a failure stood after its retries;
	// why it is red though its command exited 0; and what it did, for
	// the step's output.
	run, passed, failed, flaky int
	report                     string
	tests                      []TestResult
	parseErr                   error
	counted                    bool
	stalled                    []testKey
	confirmed                  bool
	reason                     string
	// class is the supervisor's read of why the unit is red, or
	// recovered (ClassReal, ClassFlaky, ClassInfrastructure); empty for
	// a plain pass or a failure it never classified.
	class string
	notes strings.Builder

	// hung is a run that ended in go test's timeout panic, hungTests the
	// tests it named, rerun what the node's re-run of it found and
	// firstLog the hung first run's output when it was re-run (hung.go)
	hung      bool
	hungTests []string
	rerun     string
	firstLog  *StepLog
}

// unitStop is one unit's Options.OnLane stop func, and whether it was
// called: stop cancels the unit's own ctx exactly once, keeping the
// first reason given.
type unitStop struct {
	mu     sync.Mutex
	reason string
	did    bool
	cancel context.CancelFunc
}

func newUnitStop(cancel context.CancelFunc) *unitStop {
	return &unitStop{cancel: cancel}
}

func (s *unitStop) stop(reason string) {
	s.mu.Lock()
	first := !s.did
	if first {
		s.did = true
		s.reason = reason
	}
	s.mu.Unlock()
	if first {
		s.cancel()
	}
}

func (s *unitStop) stopped() (string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.reason, s.did
}

// unitName is a unit's own name, as stop_suite and Options.OnLane's
// caller name it (laneName in internal/nodetools, ADR-049): "<step>"
// with no shards, "<step>-<index>" for one of several — never the
// lane (pod) it happens to run in, since several unsharded steps with
// no Group, or the same Group, run one after another in one shared
// lane.
func unitName(step string, u unit) string {
	if u.total <= 1 {
		return step
	}
	return fmt.Sprintf("%s-%d", step, u.shard)
}

// lane is the units that run one after another in one runner.
type lane struct {
	name  string
	units []unit
}

// lanes is the steps cut into lanes: one per group, in the order the
// groups first appear, and one per shard of each sharded step. The
// groups are the platform's (validatespec.Spec.Groups): with no step
// naming a group every step is in one, "validate"; once one does, a step
// naming none is in the group of its kind. Without a LaneRunner (split
// false) every unit is in one lane, in the file's order, shards one
// after another.
func lanes(steps []Step, split bool) []lane {
	var out []lane
	at := map[string]int{}
	grouped := slices.ContainsFunc(steps, func(st Step) bool { return st.Group != "" })
	for i, st := range steps {
		n := max(st.Shards, 1)
		started := st.started()
		if !split {
			if len(out) == 0 {
				out = append(out, lane{})
			}
			for k := range started {
				out[0].units = append(out[0].units, unit{step: i, shard: k, total: n})
			}
			continue
		}
		if n > 1 {
			for k := range started {
				out = append(out, lane{name: fmt.Sprintf("%s-%d", st.Name, k), units: []unit{{step: i, shard: k, total: n}}})
			}
			continue
		}
		name := "validate"
		switch {
		case st.Group != "":
			name = st.Group
		case grouped:
			name = cmp.Or(string(st.Kind), "validate")
		}
		j, ok := at[name]
		if !ok {
			j = len(out)
			at[name] = j
			out = append(out, lane{name: name})
		}
		out[j].units = append(out[j].units, unit{step: i, total: 1})
	}
	return out
}

// Lanes is how many lanes steps run in on a LaneRunner: one per group
// and one per shard of each sharded step — each a pod of its own, the
// first the run's. The node's CPU budget estimates a run by it.
func Lanes(steps []Step) int {
	return len(lanes(steps, true))
}

// shardCommand is a shard's command: its index and the shard count
// exported before it.
func shardCommand(cmd string, u unit) string {
	if u.total <= 1 {
		return cmd
	}
	return fmt.Sprintf("export %s=%d %s=%d; %s", ShardIndexEnv, u.shard, ShardTotalEnv, u.total, cmd)
}

// Run runs the steps through runner, recording a StepResult for each in
// the steps' order. Steps of one group run one after another, the first
// one failing (its command erring or exiting non-zero) stopping its
// group unless opts.ContinueOnFailure; when runner is a LaneRunner each
// group, and each shard of a step declaring shards, runs beside the
// others in a lane of its own (LaneRunner.Lane), the first in runner
// itself. Each lane's pod is given back when its last step has run,
// pass or fail (Lane's release; the first's by FirstLaneReleaser), not
// when the whole run ends. Otherwise every step runs in runner in the file's order, a
// sharded step's shards one after another, as before groups and shards.
// A sharded step is one StepResult: it fails when a shard does, its
// duration the longest shard's (the wall), its tests the shards' sum,
// its output each shard's line and then a failing shard's output.
// A failing step carries its EnvironmentKind (EnvironmentKindOf of its
// exit and the runner's error), and a runner's error is returned
// classified (Classify). Each step's report is cut to what is left of
// reportCap after the steps before it.
//
// Run supervises what its units run (supervise.go): a red unit's
// failing tests are run again by name once the unit has ended
// (Step.Retries), one that passes then named flaky and no longer
// failing its unit, one that fails again a confirmed failure, which
// stops the run as fail fast does unless its suite says RunToEnd; a
// unit whose test stream is silent for Step.Stall while a test runs has
// its running tests named stalled and is stopped; and a unit that exits
// 0 under Step.MinTests is red.
func Run(ctx context.Context, steps []Step, runner Runner, opts Options) ([]StepResult, error) {
	lr, split := runner.(LaneRunner)
	ls := lanes(steps, split)
	if len(ls) <= 1 {
		split = false
	}
	failFast := opts.FailFast || FailFastAsked(ctx)
	onTest := opts.OnTest
	if onTest == nil {
		onTest = OnTestFunc(ctx)
	}
	onLane := opts.OnLane
	if onLane == nil {
		onLane = OnLaneFunc(ctx)
	}
	sup := &supervisor{dir: opts.Dir, budget: &retryBudget{left: MaxRetriedTests}, onTest: onTest, onActivity: OnActivityFunc(ctx), selected: SelectionAsked(ctx)}
	// rctx is what the units run on: cancelled, with fail fast, at the
	// first failing command, the rest of the run's lanes with it
	rctx, stop := context.WithCancel(ctx)
	defer stop()
	stopped := false
	done := make(map[unit]*ran)
	var mu sync.Mutex
	var laneErrs []error
	// cancelled says the run was stopped by fail fast, not by ctx: what
	// a unit or lane then answers is no result of its own
	cancelled := func() bool {
		mu.Lock()
		defer mu.Unlock()
		return stopped && ctx.Err() == nil
	}
	// runLane runs l's units in r; *release is r's lane's release (nil
	// for the lease's own pod), which the lane's end calls. A hung unit re-run in a fresh
	// lane moves the lane there: the old one released at once, the
	// fresh one's release in *release for the lane's end.
	runLane := func(lctx context.Context, r Runner, l lane, release *func()) {
		for _, u := range l.units {
			if cancelled() {
				return
			}
			st := steps[u.step]
			uctx, cancelUnit := context.WithCancel(lctx)
			ls := newUnitStop(cancelUnit)
			if onLane != nil {
				onLane(unitName(st.Name, u), ls.stop)
			}
			out := &ran{}
			start := time.Now()
			cmd := shardCommand(st.Command, u)
			out.exitCode, out.runErr, out.stalled = sup.command(uctx, r, cmd, st.Timeout, st.Stall, ls, true, &out.stdout, &out.stderr)
			markStopped := func() {
				if reason, didStop := ls.stopped(); didStop {
					out.stopped = true
					out.stopReason = reason
					if out.exitCode == 0 {
						out.exitCode = -1
					}
				}
			}
			markStopped()
			// the command has ended and its stream is drained: only now
			// does the supervisor read its results, run its failing
			// tests again and hold it to its floor
			sh := st
			if u.total > 1 {
				sh = st.shard(u.shard)
			}
			sup.parse(sh, out)
			out.hungTests, out.hung = hungTests(slices.Concat(out.stdout.Bytes(), out.stderr.Bytes()))
			if out.hung && !out.stopped && !cancelled() && uctx.Err() == nil {
				// a hang is no failing test to run again by name: the
				// whole unit runs once more, in a fresh lane when the
				// runner opens lanes (hung.go)
				var drop func()
				drop = *release
				var fresh Runner
				var freshRelease func()
				out, fresh, freshRelease = rerunHung(uctx, sup, r, lr, split, l.name, st, sh, cmd, ls, out, drop)
				if fresh != nil {
					r = fresh
					*release = freshRelease
				}
				markStopped()
			} else if !cancelled() {
				sup.retry(uctx, r, sh, cmd, start, ls, out)
				markStopped()
			}
			sup.floor(sh, out)
			cancelUnit()
			out.duration = time.Since(start)
			failed := out.runErr != nil || out.exitCode != 0
			// a confirmed failure stops the run as fail fast does,
			// unless its suite runs to the end
			stopRun := failFast || (out.confirmed && !st.RunToEnd)
			mu.Lock()
			if stopped && ctx.Err() == nil && rctx.Err() != nil && (out.runErr != nil || out.exitCode < 0) {
				// stopped by another lane's failure: not run
				mu.Unlock()
				return
			}
			done[u] = out
			if failed && stopRun && !stopped {
				stopped = true
				stop()
			}
			mu.Unlock()
			if out.stopped || out.runErr != nil || (out.exitCode != 0 && (!opts.ContinueOnFailure || stopRun)) {
				return
			}
		}
	}
	if split {
		var wg sync.WaitGroup
		for i, l := range ls {
			wg.Add(1)
			go func(i int, l lane) {
				defer wg.Done()
				lctx, cancelLane := context.WithCancel(rctx)
				defer cancelLane()
				if i == 0 {
					// the lease's own pod stays; a fresh lane a hung
					// unit moved to goes with the lane
					var moved func()
					runLane(lctx, runner, l, &moved)
					if moved != nil {
						moved()
					}
					// the run's own pod goes as a lane's does (release),
					// its steps' reports and artifacts being in the
					// workspace, read after every lane
					if fr, ok := runner.(FirstLaneReleaser); ok {
						fr.ReleaseFirst()
					}
					return
				}
				opened := Busy(lctx, "opening lane "+l.name)
				r, release, err := lr.Lane(lctx, l.name)
				opened()
				if err != nil {
					if cancelled() {
						return
					}
					mu.Lock()
					laneErrs = append(laneErrs, fmt.Errorf("lane %s: %w", l.name, err))
					mu.Unlock()
					return
				}
				defer func() {
					if release != nil {
						release()
					}
				}()
				runLane(lctx, r, l, &release)
			}(i, l)
		}
		wg.Wait()
	} else if len(ls) == 1 {
		// one lane: the first failure stops the whole run, as before
		theLane := ls[0]
		lctx, cancelLane := context.WithCancel(rctx)
		defer cancelLane()
		var moved func()
		runLane(lctx, runner, theLane, &moved)
		if moved != nil {
			moved()
		}
	}

	results := make([]StepResult, 0, len(steps))
	room := reportCap
	var runErr error
	for i, st := range steps {
		n := max(st.Shards, 1)
		var shards []ShardResult
		counted := false
		for k := range n {
			out, ok := done[unit{step: i, shard: k, total: n}]
			if !ok {
				continue
			}
			artifacts, err := digestArtifacts(opts.Dir, st.Artifacts)
			if err != nil {
				return results, err
			}
			if out.parseErr != nil {
				return results, out.parseErr
			}
			sr := StepResult{
				Name:        st.Name,
				Command:     st.Command,
				ExitCode:    out.exitCode,
				DurationMs:  out.duration.Milliseconds(),
				TestsRun:    out.run,
				TestsPassed: out.passed,
				TestsFailed: out.failed,
				TestsFlaky:  out.flaky,
				Report:      out.report,
				Tests:       out.tests,
				Reason:      out.reason,
				Class:       out.class,
				TimedOut:    out.exitCode == 124,
				Artifacts:   artifacts,
				Stopped:     out.stopped,
				StopReason:  out.stopReason,
				Hung:        out.hung,
				HungTests:   out.hungTests,
				Rerun:       out.rerun,
			}
			combined := RedactTokens(out.stdout.String() + out.stderr.String())
			if opts.Redact != nil {
				combined = opts.Redact(combined)
			}
			combined += out.notes.String()
			if out.exitCode != 0 || out.runErr != nil || out.firstLog != nil {
				label := st.Name
				if n > 1 {
					label = fmt.Sprintf("%s shard %d/%d", st.Name, k+1, n)
				}
				if out.firstLog != nil {
					first := *out.firstLog
					first.Label = label + ", first run (hung)"
					first.Data = []byte(redactLog(string(first.Data), opts.Redact))
					sr.Logs = append(sr.Logs, first)
				}
				if out.exitCode != 0 || out.runErr != nil {
					sr.Logs = append(sr.Logs, StepLog{Label: label, Exit: out.exitCode, Data: capLog([]byte(combined))})
				}
			}
			if out.exitCode != 0 || out.runErr != nil {
				sr.Output = failTail(combined)
				sr.Tail = failureTail(combined)
				if !out.stopped {
					sr.EnvironmentKind = EnvironmentKindOf(sr, out.runErr)
					if sr.Class == "" {
						if class, reason := ClassifyDependencyFetchRefusal(combined); class != "" {
							sr.Class, sr.Reason = class, reason
						}
					}
				}
			} else {
				sr.Output = headTail(combined)
			}
			if out.runErr != nil && runErr == nil && !out.stopped {
				// a stop is deliberate, not the runner failing: the
				// shard's ExitCode (non-zero) and Stopped say so, not a
				// run error the caller would read as its own
				runErr = Classify(out.runErr)
			}
			shards = append(shards, ShardResult{Index: k, Total: n, StepResult: sr})
			counted = counted || out.counted
		}
		if len(shards) == 0 {
			continue
		}
		sr := merge(shards, split, st.started())
		if sup.selected && sr.ExitCode == 0 {
			// under a selection a shard may rightly be empty: the
			// suite's floor is the step's shards' together
			if reason := belowFloor(st, sr.TestsRun, counted); reason != "" {
				sr.ExitCode, sr.Reason = 1, reason
				sr.Output += fmt.Sprintf("supervisor: %s: the suite's min_tests is %d\n", reason, st.MinTests)
			}
		}
		if len(sr.Report) > room {
			sr.Report = sr.Report[:room]
		}
		room -= len(sr.Report)
		results = append(results, sr)
	}
	if runErr != nil {
		return results, runErr
	}
	if len(laneErrs) > 0 {
		return results, Classify(errors.Join(laneErrs...))
	}
	return results, nil
}

// ShardResult is one shard's result, kept on its step's StepResult for
// the node's log (StepResult.Shards); the attestation carries the merged
// step alone.
type ShardResult struct {
	Index int
	Total int
	StepResult
}

// merge is a step's one StepResult from its shards' (one, for a step
// with no shards): the first failing shard's exit, environment kind and
// output after a line per shard; the wall (the longest shard when they
// ran at once, else their sum); the tests and reports summed in shard
// order.
//
// started is how many shards the run started (Step.started): a shard
// past them was left out on purpose (run_suite's shards), named not
// started and no failure; one of them with no result is not run, and
// no pass.
func merge(shards []ShardResult, concurrent bool, started int) StepResult {
	if len(shards) == 1 && shards[0].Total <= 1 {
		return shards[0].StepResult
	}
	out := StepResult{Name: shards[0].Name, Command: shards[0].Command, Artifacts: shards[0].Artifacts, Shards: shards}
	var lines, report strings.Builder
	failed := -1
	for i, s := range shards {
		fmt.Fprintf(&lines, "shard %d/%d: exit %d in %dms, %d tests (%d failed)\n", s.Index+1, s.Total, s.ExitCode, s.DurationMs, s.TestsRun, s.TestsFailed)
		if concurrent {
			out.DurationMs = max(out.DurationMs, s.DurationMs)
		} else {
			out.DurationMs += s.DurationMs
		}
		out.TestsRun += s.TestsRun
		out.TestsPassed += s.TestsPassed
		out.TestsFailed += s.TestsFailed
		out.TestsFlaky += s.TestsFlaky
		out.Tests = append(out.Tests, s.Tests...)
		out.TimedOut = out.TimedOut || s.TimedOut
		out.Hung = out.Hung || s.Hung
		out.HungTests = append(out.HungTests, s.HungTests...)
		report.WriteString(s.Report)
		if s.ExitCode != 0 && failed < 0 {
			failed = i
		}
	}
	started = min(max(started, 1), shards[0].Total)
	for k := range shards[0].Total {
		if !slices.ContainsFunc(shards, func(s ShardResult) bool { return s.Index == k }) {
			if k >= started {
				fmt.Fprintf(&lines, "shard %d/%d: not started (the run asked for shards 1-%d)\n", k+1, shards[0].Total, started)
				continue
			}
			fmt.Fprintf(&lines, "shard %d/%d: not run\n", k+1, shards[0].Total)
		}
	}
	out.Report = report.String()
	if len(shards) < started && failed < 0 {
		// a shard that never ran (its lane did not open) is no pass,
		// and no code of its own to blame: the environment never gave
		// it a lane to run in
		out.ExitCode = -1
		out.Class = ClassInfrastructure
		for k := range started {
			if !slices.ContainsFunc(shards, func(s ShardResult) bool { return s.Index == k }) {
				out.Reason = fmt.Sprintf("shard %d/%d never ran: its lane did not open", k+1, shards[0].Total)
				break
			}
		}
	}
	if failed >= 0 {
		f := shards[failed]
		// a failing shard's tail is the step's: what the node logs
		out.ExitCode, out.EnvironmentKind, out.Tail = f.ExitCode, f.EnvironmentKind, f.Tail
		out.Stopped, out.StopReason, out.Reason, out.Class = f.Stopped, f.StopReason, f.Reason, f.Class
		lines.WriteString(fmt.Sprintf("shard %d/%d failed:\n", f.Index+1, f.Total))
		lines.WriteString(f.Output)
		out.Output = failTail(lines.String())
		return out
	}
	out.Output = headTail(lines.String())
	return out
}

// reportCap is the most of a run's raw reports kept on its StepResults,
// in all: the platform keeps 256 KiB of reports per attestation
// (runsheet ADR 032).
const reportCap = 256 * 1024

// parseResults parses a step's test output per its Results field:
// "stdout" reads stdout as go test -json, "go-test-json:<path>" and
// "junit:<path>" read that file (relative to dir). The raw report it
// parsed is returned beside the counts, cut at reportCap; tests —
// nil for a JUnit report, which carries no per-test output to keep —
// is built from the whole, uncapped buffer, so a failing or still-running
// test's own output is never lost to the cap. A step with no results is
// the files its reports name that exist, one after another, and its
// tests are the go test -json events on its stdout, if any: a suite
// running `go test -json` with no results: line (runsheet's unit and
// integration, 2026-10-29) counted 0 tests on every shard, green or red,
// though the events were all there.
func parseResults(dir string, step Step, stdout []byte) (run, passed, failed int, report string, tests []TestResult, err error) {
	switch {
	case step.Results == "stdout":
		run, passed, failed, tests, err = ParseGoTestJSONTests(bytes.NewReader(stdout))
		return run, passed, failed, capReport(stdout), tests, err
	case strings.HasPrefix(step.Results, "go-test-json:"):
		raw, rerr := os.ReadFile(filepath.Join(dir, strings.TrimPrefix(step.Results, "go-test-json:")))
		if rerr != nil {
			return 0, 0, 0, "", nil, rerr
		}
		run, passed, failed, tests, err = ParseGoTestJSONTests(bytes.NewReader(raw))
		return run, passed, failed, capReport(raw), tests, err
	case strings.HasPrefix(step.Results, "junit:"):
		raw, rerr := os.ReadFile(filepath.Join(dir, strings.TrimPrefix(step.Results, "junit:")))
		if rerr != nil {
			return 0, 0, 0, "", nil, rerr
		}
		run, passed, failed, err = ParseJUnit(bytes.NewReader(raw))
		return run, passed, failed, capReport(raw), nil, err
	default:
		run, passed, failed, tests, err = ParseGoTestJSONTests(bytes.NewReader(stdout))
		return run, passed, failed, readReports(dir, step.Reports), tests, err
	}
}

// capReport is raw cut to reportCap, as the attestation's report of it.
func capReport(raw []byte) string {
	if len(raw) > reportCap {
		raw = raw[:reportCap]
	}
	return string(raw)
}

// readReports is the content of each of reports under dir that exists,
// in order, cut at reportCap.
func readReports(dir string, reports []string) string {
	var b strings.Builder
	for _, r := range reports {
		data, err := os.ReadFile(filepath.Join(dir, r))
		if err != nil {
			continue
		}
		b.Write(data)
		if b.Len() >= reportCap {
			return b.String()[:reportCap]
		}
	}
	return b.String()
}

// failTail is a failing step's Output: a short head (the command's
// first words, a build's first error) and the rest of outputCap from
// the tail, where a test run's failures and summary are.
func failTail(combined string) string {
	if len(combined) <= outputCap {
		return combined
	}
	head := outputCap / 8
	return combined[:head] + "\n...\n" + combined[len(combined)-(outputCap-head):]
}

func headTail(combined string) string {
	if len(combined) <= outputCap {
		return combined
	}
	half := outputCap / 2
	return combined[:half] + "\n...\n" + combined[len(combined)-half:]
}
