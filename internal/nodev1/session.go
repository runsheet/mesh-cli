package nodev1

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"time"

	"projectmesh.io/mesh-cli/internal/escalate"
	"projectmesh.io/mesh-cli/internal/harness"
	"projectmesh.io/mesh-cli/internal/harness/session"
)

// SessionSpec is one harnessed session of a lease.
type SessionSpec struct {
	// Label names the session in logs: the lease.
	Label string
	// Workspace is the directory the session runs in.
	Workspace string
	// Prompt is the session's first message.
	Prompt string
	// Model is the kind's default model; empty leaves the CLI's own.
	Model string
	// BudgetUSD caps the session's spend; 0 is none.
	BudgetUSD float64
	// Servers are the session's MCP servers (an mcp.json's mcpServers):
	// every one an entry of the lease's sessionproxy (harness.ProxyRelay),
	// so no credential is on the command line or in the config.
	Servers map[string]any
	// Env is added to the node's environment.
	Env []string
	// Unset are the node's variables the session must not see.
	Unset []string
	// Secrets are masked in anything the session's error carries.
	Secrets []string
	// Injected, when set, are the relay's injected values, redacted from
	// the session's errors and stderr first, each read as its mark
	// (canary.go).
	Injected *injectedValues
	// Mailbox is the lease's: turns and escalations for the live session,
	// and the finish that closes a one-shot job's input. A session with
	// none takes its first message alone.
	Mailbox *Mailbox
	// Ladder is the lease's model policy, stepped by MsgEscalate and by
	// the session's own stall; nil never escalates.
	Ladder *escalate.Ladder
	// Thread keeps the input open between turns, for the thread's next
	// turn; a one-shot job's input closes once a turn ends with no more
	// to do.
	Thread bool
	// ParkAfter is a thread's quiet time: once no turn has been in flight
	// for it, the session's input closes and the session ends parked,
	// for the lease to hand back with cause parked and its session_ref
	// (projectmesh-io/api ADR 001, Threads). Zero never parks.
	ParkAfter time.Duration
	// Resume is a session this node parked earlier, which the session
	// resumes (`claude -p --resume <id>`) with its context, rather than
	// starting afresh.
	Resume string
	// Settings are added to the session's --settings: the Stop hook that
	// holds a one-shot session to its finish (stophook.go).
	Settings map[string]any
	// OnEvent hears every event of the session's output as it comes:
	// the lease's liveness (progress_at) and the evidence hooks. It must
	// not block.
	OnEvent func(harness.Event)
	// OnLine hears every raw line of the session's output, before its
	// event: the lease's transcript upload (stoprules.go). It must not
	// block.
	OnLine func(line []byte)
	// Pod is the lease's pod when its actor opened one (the brief named
	// pods and the node has a sandbox runtime): a sandboxed session runs
	// its agent there, as sandbox.AgentName(pod). "" is none.
	Pod string
	// InPod, when set, runs the session's process in the lease's pod
	// (`--sandbox`, podsession.go) in place of on the host: argv, the
	// session's Env (the pod's allow-list applies) and its streams. The
	// node's own environment never reaches it.
	InPod PodRun
}

// PodRun runs a session's process in its lease's pod to its end.
type PodRun func(ctx context.Context, argv, env []string, stdin io.Reader, stdout, stderr io.Writer) error

// SessionResult is how a session ended.
type SessionResult struct {
	SessionID string
	Text      string
	CostUSD   float64
	Turns     int
	Usage     *harness.Usage
	// Models is the session's spend by model, as the CLI names each.
	Models map[string]harness.ModelSpend
	// ModelTurns are Turns by model, as the CLI names each.
	ModelTurns map[string]int
	Duration   time.Duration
	// Parked is a thread's session that ended after ParkAfter of quiet.
	Parked bool
	// HarnessVersion is the harness binary's own version, as the Session
	// that ran it was given (ClaudeSession.Version, CodexSession.Version):
	// "" when the harness was not asked for it (goal
	// a-mesh-job-reports-its-harness-model-and-route-at-finish).
	HarnessVersion string
}

// Session runs one harnessed session to its end. A cancelled ctx kills
// it and answers ctx's error.
type Session interface {
	Run(ctx context.Context, spec SessionSpec) (SessionResult, error)
}

// ClaudeSession is a streaming `claude -p` session (internal/harness/
// session; PR 2.10): stream-json in and out, the prompt its first
// message, the input held open for the lease's mailbox until the job is
// done.
type ClaudeSession struct {
	// Binary is the claude executable; "claude" on PATH when empty.
	Binary string
	// PodBinary is the claude executable in a lease's pod (InPod): the
	// node image's "claude" when empty.
	PodBinary string
	// ExtraArgs are added to every session (--dangerously-skip-permissions
	// on an unattended node).
	ExtraArgs []string
	// Stderr hears the process's stderr; discarded when nil.
	Stderr io.Writer
	// StallAfter is how long a turn may stay quiet before the session
	// escalates on stall, when its kind does; 10 minutes when zero.
	StallAfter time.Duration
	// ControlTimeout bounds one control request; 30 s when zero.
	ControlTimeout time.Duration
	// Logf hears the session's escalations; nothing is logged when nil.
	Logf func(format string, args ...any)
	// Version is the claude binary's own version ("2.1.0"), asked once
	// at the node's start (noderun.go) and carried into every session's
	// SessionResult.HarnessVersion; "" when it could not be asked.
	Version string
}

// Args is spec's command line after -p and the stream flags.
func (c *ClaudeSession) Args(spec SessionSpec) []string {
	var args []string
	if spec.Resume != "" {
		args = append(args, "--resume", spec.Resume)
	}
	if spec.Model != "" {
		args = append(args, "--model", spec.Model)
	}
	if spec.BudgetUSD > 0 {
		args = append(args, "--max-budget-usd", strconv.FormatFloat(spec.BudgetUSD, 'f', 2, 64))
	}
	if cfg, err := json.Marshal(harness.SessionSettings(spec.Settings)); err == nil {
		args = append(args, "--settings", string(cfg))
	}
	args = append(args, harness.MCPArgs(spec.Servers)...)
	return append(args, c.ExtraArgs...)
}

// Run implements Session.
func (c *ClaudeSession) Run(ctx context.Context, spec SessionSpec) (SessionResult, error) {
	var tail bytes.Buffer
	stderr := io.Writer(&limited{b: &tail, n: 8 << 10})
	if c.Stderr != nil {
		out := c.Stderr
		if spec.Injected != nil {
			// the session's stderr reaches the node's log without an
			// injected value (canary.go)
			sr := &streamRedact{v: spec.Injected, w: c.Stderr}
			defer sr.Flush()
			out = sr
		}
		stderr = io.MultiWriter(stderr, out)
	}
	results := make(chan harness.Event, 16)
	lastEvent := make(chan struct{}, 1)
	loopDone := make(chan struct{})
	onEvent := func(ev harness.Event) {
		if spec.OnEvent != nil {
			spec.OnEvent(ev)
		}
		select {
		case lastEvent <- struct{}{}:
		default:
		}
		if ev.Type == "result" {
			select {
			case results <- ev:
			case <-loopDone: // nobody counts turns once the input is closed
			}
		}
	}
	opts := session.Options{
		Binary: c.Binary, Args: c.Args(spec), Dir: spec.Workspace,
		Env:    harness.SessionEnviron(os.Environ(), harness.Job{Env: spec.Env, Unset: spec.Unset}),
		Stderr: stderr, OnEvent: onEvent, OnLine: spec.OnLine,
	}
	if spec.InPod != nil {
		// the pod's environment is the session's own, never the node's
		opts.Binary, opts.Env = c.PodBinary, nil
		if opts.Binary == "" {
			opts.Binary = "claude"
		}
		opts.Spawn = func(ctx context.Context, argv []string, stdin io.Reader, stdout, stderr io.Writer) error {
			return spec.InPod(ctx, argv, spec.Env, stdin, stdout, stderr)
		}
	}
	s, err := session.Start(ctx, opts, spec.Prompt)
	if s == nil {
		return SessionResult{}, fmt.Errorf("claude: %s", spec.redact(err.Error()))
	}
	parked := false
	if err == nil {
		parked = c.loop(ctx, s, spec, results, lastEvent)
	}
	close(loopDone)
	s.CloseInput()
	res, waitErr := s.Wait()
	sr := SessionResult{SessionID: res.SessionID, Text: res.Text, CostUSD: res.CostUSD, Turns: res.Turns,
		Usage: res.Stream.Usage, Models: res.Models, ModelTurns: res.ModelTurns, Duration: res.Duration, Parked: parked,
		HarnessVersion: c.Version}
	if ctx.Err() != nil {
		return sr, ctx.Err()
	}
	// a pod that ended before the first message went in says why in its
	// own end, not in the write that found the input closed
	if err != nil && (spec.InPod == nil || waitErr == nil) {
		return sr, fmt.Errorf("claude: %s", spec.redact(err.Error()))
	}
	if waitErr != nil {
		msg := strings.TrimSpace(tail.String())
		if msg == "" {
			msg = waitErr.Error()
		}
		msg = "claude: " + spec.redact(lastLines(msg, 5))
		if spec.InPod != nil {
			// the pod's end (an *sandbox.ExitError, a *sandbox.LimitError)
			// stays readable: an exit 137 or 143 the actor did not cause
			// is pod_killed (podKilled)
			return sr, &podEnd{msg: msg, err: waitErr}
		}
		return sr, errors.New(msg)
	}
	if !res.Success {
		return sr, errors.New("claude: the session ended with an error: " + spec.redact(lastLines(res.Text, 5)))
	}
	return sr, nil
}

// loop feeds the live session until its input closes: the mailbox's
// turns and escalations as they come, a stall escalation when a turn
// goes quiet, and — once a turn ends with nothing more to do — the end
// of a one-shot job's input. The product answering the finish tool
// closes the input at once: the turn in flight still runs to its result.
// A thread whose session has had no turn in flight for its ParkAfter
// parks: the input closes and loop answers true.
func (c *ClaudeSession) loop(ctx context.Context, s *session.Session, spec SessionSpec, results <-chan harness.Event, lastEvent <-chan struct{}) bool {
	var mail <-chan Message
	var finished <-chan struct{}
	if spec.Mailbox != nil {
		mail, finished = spec.Mailbox.C(), spec.Mailbox.Finished()
		// no turn reaches the session once the loop stops reading
		defer spec.Mailbox.closeInput()
	}
	stallAfter := c.StallAfter
	if stallAfter <= 0 {
		stallAfter = 10 * time.Minute
	}
	stall := time.NewTimer(stallAfter)
	defer stall.Stop()
	inFlight := 1    // the first message
	carryOn := false // an escalation in the turn in flight: the next turn says so
	// a thread's park timer runs while no turn is in flight
	var park <-chan time.Time
	var parkTimer *time.Timer
	quiet := func() {
		if spec.Thread && spec.ParkAfter > 0 {
			parkTimer = time.NewTimer(spec.ParkAfter)
			park = parkTimer.C
		}
	}
	busy := func() {
		if parkTimer != nil {
			parkTimer.Stop()
			parkTimer, park = nil, nil
		}
	}
	defer busy()
	send := func(text string) error {
		if err := s.Send(text); err != nil {
			c.logf("nodev1: lease %s: a turn for the session: %v", spec.Label, err)
			return err
		}
		if spec.OnLine != nil {
			// the transcript upload hears only the session's own output
			// (OnLine's doc comment); a turn sent to its input is never in
			// that output, so it goes in here, the same line Send wrote
			// (session.Send's own {"type":"user",...} shape).
			if line, err := json.Marshal(map[string]any{"type": "user", "message": map[string]any{"role": "user", "content": text}}); err == nil {
				spec.OnLine(line)
			}
		}
		inFlight++
		busy()
		return nil
	}
	for {
		select {
		case <-ctx.Done():
			return false
		case <-s.Done():
			return false
		case <-finished:
			// select picks at random among ready cases: what was posted
			// before Finish (an interrupt, a last turn) is handled before
			// the input closes, never dropped because Finish won the race
			drainMailbox(mail, func(m Message) { c.handleMail(ctx, s, spec, m, &inFlight, &carryOn, send) })
			s.CloseInput()
			return false
		case <-park:
			if inFlight > 0 {
				busy()
				continue
			}
			c.logf("nodev1: lease %s: the thread was quiet for %s; parking its session", spec.Label, spec.ParkAfter)
			s.CloseInput()
			return true
		case <-lastEvent:
			stall.Reset(stallAfter)
		case <-results:
			inFlight = max(inFlight-1, 0)
			if inFlight > 0 {
				continue
			}
			switch {
			case carryOn:
				carryOn = false
				send(fmt.Sprintf("The node moved this session to the model %s. Carry on with the job where you left off.", spec.Ladder.Model()))
			case !spec.Thread:
				s.CloseInput()
				return false
			default:
				busy()
				quiet()
			}
		case m := <-mail:
			c.handleMail(ctx, s, spec, m, &inFlight, &carryOn, send)
		case <-stall.C:
			stall.Reset(stallAfter)
			if inFlight == 0 || spec.Ladder == nil {
				continue
			}
			if _, err := spec.Ladder.Peek(escalate.OnStall); err != nil {
				continue // the supervisor's stalled hand-back is wave 3's
			}
			if c.escalate(ctx, s, spec, escalate.OnStall, fmt.Sprintf("no output for %s", stallAfter), true) {
				// the interrupted turn ends in its result; the next turn
				// carries on
				carryOn = true
			}
		}
	}
}

// escalate steps the lease's ladder for on and moves the live session to
// the next model with set_model — after interrupting the turn in flight
// when interrupt — and answers whether it moved. A step the session
// refuses is marked failed on the ladder and the session stays where it
// was. (The spike of PR 2.11 found set_model works over stream-json
// input on claude 2.1.312, so the fallback of an interrupt and a `claude
// --resume <id> --model <next>` is not built.)
func (c *ClaudeSession) escalate(ctx context.Context, s *session.Session, spec SessionSpec, on, why string, interrupt bool) bool {
	if spec.Ladder == nil {
		return false
	}
	step, err := spec.Ladder.Step(on, why)
	if err != nil {
		c.logf("nodev1: lease %s: no escalation on %s: %v", spec.Label, on, err)
		return false
	}
	if interrupt {
		if err := c.control(ctx, func(ctx context.Context) error { return s.Interrupt(ctx) }); err != nil {
			c.logf("nodev1: lease %s: interrupting the stalled turn: %v", spec.Label, err)
		}
	}
	if err := c.control(ctx, func(ctx context.Context) error { _, err := s.SetModel(ctx, step.To); return err }); err != nil {
		spec.Ladder.Failed(step.To, err.Error())
		c.logf("nodev1: lease %s: escalating to %s on %s: %v", spec.Label, step.To, on, err)
		return false
	}
	c.logf("nodev1: lease %s: escalated from %s to %s on %s", spec.Label, orDefault(step.From), step.To, on)
	return true
}

// control runs one control request under ControlTimeout.
func (c *ClaudeSession) control(ctx context.Context, do func(context.Context) error) error {
	d := c.ControlTimeout
	if d <= 0 {
		d = 30 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, d)
	defer cancel()
	return do(ctx)
}

func (c *ClaudeSession) logf(format string, args ...any) {
	if c.Logf != nil {
		c.Logf(format, args...)
	}
}

func orDefault(model string) string {
	if model == "" {
		return "the default model"
	}
	return model
}

// podEnd is a pod session's end: its words, and the pod's own error
// beneath them.
type podEnd struct {
	msg string
	err error
}

func (e *podEnd) Error() string { return e.msg }
func (e *podEnd) Unwrap() error { return e.err }

// limited keeps the first n bytes written.
type limited struct {
	b *bytes.Buffer
	n int
}

func (l *limited) Write(p []byte) (int, error) {
	if room := l.n - l.b.Len(); room > 0 {
		l.b.Write(p[:min(room, len(p))])
	}
	return len(p), nil
}

func lastLines(s string, n int) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n")
}

// redact is s with the spec's values and secrets masked.
func (spec SessionSpec) redact(s string) string {
	s = spec.Injected.Redact(s)
	return harness.Redact(s, spec.Secrets...)
}

// handleMail acts on one mailbox message for a Claude session: a turn
// (an interrupt turn stops the one in flight first), a bare interrupt,
// or an escalation. The loop calls it for each message it reads, and
// for what is still queued when the product finishes the job.
func (c *ClaudeSession) handleMail(ctx context.Context, s *session.Session, spec SessionSpec, m Message, inFlight *int, carryOn *bool, send func(string) error) {
	switch m.Kind {
	case MsgTurn:
		// an interrupt turn stops the turn in flight, then goes in
		// at once: the interrupted turn's result then leaves this
		// one in flight
		if m.Interrupt && *inFlight > 0 {
			if err := c.control(ctx, func(ctx context.Context) error { return s.Interrupt(ctx) }); err != nil {
				c.logf("nodev1: lease %s: interrupting for a turn: %v", spec.Label, err)
			}
		}
		err := send(m.Text)
		if m.Sent != nil {
			m.Sent(err)
		}
	case MsgInterrupt:
		// with no turn in flight there is nothing to stop
		if *inFlight == 0 {
			return
		}
		if err := c.control(ctx, func(ctx context.Context) error { return s.Interrupt(ctx) }); err != nil {
			c.logf("nodev1: lease %s: interrupt: %v", spec.Label, err)
		}
	case MsgEscalate:
		if c.escalate(ctx, s, spec, m.On, m.Text, m.Interrupt) && *inFlight > 0 {
			*carryOn = true
		}
	}
}
