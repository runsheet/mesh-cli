package nodev1

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"projectmesh.io/mesh-cli/internal/harness"
	"projectmesh.io/mesh-cli/internal/harness/codexsession"
)

// codexHomeDirName is where CodexSession writes its own CODEX_HOME/
// config.toml, under the session's workspace, when spec.Settings
// carries a Stop hook (codexHooksConfig): Codex reads its hooks there,
// never a --settings flag the way Claude Code and harn do.
const codexHomeDirName = "codex-home"

// CodexSession is a streaming Codex session over `codex app-server`
// (internal/harness/codexsession): its notifications — item.started,
// agentMessage deltas, turn.completed, turn.failed and the rest — are
// rewritten into stream-json's line shape and harness.Event, the same
// shape ClaudeSession's own output carries, so a lease's transcript
// upload (stoprules.go) and liveness and account tracking (lease.go)
// read either adapter the same way (specs/mesh-v1-gaps-for-products.md
// §3, "a product parses one format"). A command_execution item's
// item.started and item.completed become a tool_use and tool_result
// the same way, so stoprules' tool-call and tool-error counts need no
// adapter-specific code either. A session's model ladder has no Codex
// equivalent — app-server has no set_model — so MsgEscalate and a
// stalled turn are logged and otherwise left alone.
type CodexSession struct {
	// Binary is the codex executable; "codex" on PATH when empty.
	Binary string
	// PodBinary is the codex executable in a lease's pod (InPod): the
	// node image's "codex" when empty.
	PodBinary string
	// ExtraArgs are added to every session.
	ExtraArgs []string
	// Stderr hears the process's stderr; discarded when nil.
	Stderr io.Writer
	// ControlTimeout bounds one control request (Interrupt); 30s when
	// zero.
	ControlTimeout time.Duration
	// Logf hears the session's notices; nothing is logged when nil.
	Logf func(format string, args ...any)
	// Version is the codex binary's own version, asked once at the
	// node's start (noderun.go) and carried into every session's
	// SessionResult.HarnessVersion; "" when it could not be asked.
	Version string
}

// Args is spec's command line after "app-server".
func (c *CodexSession) Args(spec SessionSpec) []string {
	var args []string
	if spec.Resume != "" {
		args = append(args, "resume", spec.Resume)
	}
	if spec.Model != "" {
		args = append(args, "--model", spec.Model)
	}
	return append(args, c.ExtraArgs...)
}

// prepareCodexHome writes spec.Settings' Stop hook, when it carries
// one, as spec.Workspace's own CODEX_HOME/config.toml (codexHooksConfig,
// stophook.go) and answers that directory; "" and no error without a
// Stop hook to carry — a thread, or a kind with no finish tool for
// openStopGate to enforce, leaves Codex with no CODEX_HOME of its own,
// as it has none to write by default either.
func (c *CodexSession) prepareCodexHome(spec SessionSpec) (string, error) {
	cfg := codexHooksConfig(spec.Settings)
	if cfg == "" {
		return "", nil
	}
	dir := filepath.Join(spec.Workspace, codexHomeDirName)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", fmt.Errorf("codex home: %w", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "config.toml"), []byte(cfg), 0o600); err != nil {
		return "", fmt.Errorf("codex config: %w", err)
	}
	return dir, nil
}

// Run implements Session.
func (c *CodexSession) Run(ctx context.Context, spec SessionSpec) (SessionResult, error) {
	if dir, err := c.prepareCodexHome(spec); err != nil {
		return SessionResult{}, fmt.Errorf("codex: %s", spec.redact(err.Error()))
	} else if dir != "" {
		// CODEX_HOME reaches the host exec below (through
		// harness.SessionEnviron) and the InPod closure (which passes
		// spec.Env straight through, never opts.Env) alike
		spec.Env = append(append([]string{}, spec.Env...), "CODEX_HOME="+dir)
	}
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

	tr := &codexTranslator{model: spec.Model}
	turnDone := make(chan struct{}, 16)
	lastEvent := make(chan struct{}, 1)
	loopDone := make(chan struct{})
	onNotification := func(n codexsession.Notification) {
		ended, line := tr.observe(n)
		if line != nil {
			if spec.OnLine != nil {
				spec.OnLine(line)
			}
			if spec.OnEvent != nil {
				var ev harness.Event
				if json.Unmarshal(line, &ev) == nil {
					spec.OnEvent(ev)
				}
			}
		}
		select {
		case lastEvent <- struct{}{}:
		default:
		}
		if ended {
			select {
			case turnDone <- struct{}{}:
			case <-loopDone: // nobody counts turns once the input is closed
			}
		}
	}
	opts := codexsession.Options{
		Binary: c.Binary, Args: c.Args(spec), Dir: spec.Workspace,
		Env:    harness.SessionEnviron(os.Environ(), harness.Job{Env: spec.Env, Unset: spec.Unset}),
		Stderr: stderr, OnEvent: onNotification,
	}
	if spec.InPod != nil {
		// the pod's environment is the session's own, never the node's
		opts.Binary, opts.Env = c.PodBinary, nil
		if opts.Binary == "" {
			opts.Binary = "codex"
		}
		opts.Spawn = func(ctx context.Context, argv []string, stdin io.Reader, stdout, stderr io.Writer) error {
			return spec.InPod(ctx, argv, spec.Env, stdin, stdout, stderr)
		}
	}
	s, err := codexsession.Start(ctx, opts, spec.Prompt)
	if s == nil {
		return SessionResult{}, fmt.Errorf("codex: %s", spec.redact(err.Error()))
	}
	parked := false
	if err == nil {
		parked = c.loop(ctx, s, spec, turnDone, lastEvent)
	}
	close(loopDone)
	s.CloseInput()
	res, waitErr := s.Wait()
	sr := SessionResult{SessionID: res.ThreadID, Text: tr.lastText, CostUSD: tr.costUSD, Turns: tr.turns,
		Usage: tr.usage, Duration: res.Duration, Parked: parked, HarnessVersion: c.Version}
	if ctx.Err() != nil {
		return sr, ctx.Err()
	}
	// a pod that ended before the first message went in says why in its
	// own end, not in the write that found the input closed
	if err != nil && (spec.InPod == nil || waitErr == nil) {
		return sr, fmt.Errorf("codex: %s", spec.redact(err.Error()))
	}
	if waitErr != nil {
		msg := strings.TrimSpace(tail.String())
		if msg == "" {
			msg = waitErr.Error()
		}
		msg = "codex: " + spec.redact(lastLines(msg, 5))
		if spec.InPod != nil {
			// the pod's end (an *sandbox.ExitError, a *sandbox.LimitError)
			// stays readable: an exit 137 or 143 the actor did not cause
			// is pod_killed (podKilled)
			return sr, &podEnd{msg: msg, err: waitErr}
		}
		return sr, errors.New(msg)
	}
	if tr.failed {
		return sr, errors.New("codex: the session ended with an error: " + spec.redact(lastLines(tr.failReason, 5)))
	}
	return sr, nil
}

// loop feeds the live session until its input closes: the mailbox's
// turns as they come, sent as a fresh turn/start or, with one already
// in flight, a turn/steer (Session.Send chooses); an interrupt turn or
// a bare MsgInterrupt sends turn/interrupt first. MsgEscalate has
// nothing to act on — app-server has no set_model — and is only
// logged. Once a turn ends (turnDone, fed by turn.completed or
// turn.failed) with nothing more to do, a one-shot job's input closes;
// a thread whose session has had no turn in flight for its ParkAfter
// parks the same way ClaudeSession's loop does.
func (c *CodexSession) loop(ctx context.Context, s *codexsession.Session, spec SessionSpec, turnDone <-chan struct{}, lastEvent <-chan struct{}) bool {
	var mail <-chan Message
	var finished <-chan struct{}
	if spec.Mailbox != nil {
		mail, finished = spec.Mailbox.C(), spec.Mailbox.Finished()
		// no turn reaches the session once the loop stops reading
		defer spec.Mailbox.closeInput()
	}
	stallAfter := 10 * time.Minute
	stall := time.NewTimer(stallAfter)
	defer stall.Stop()
	inFlight := 1 // the first message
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
		inFlight++
		busy()
		return nil
	}
	handle := func(m Message) {
		switch m.Kind {
		case MsgTurn:
			// an interrupt turn stops the turn in flight, then goes in
			// at once: the interrupted turn's result then leaves this
			// one in flight
			if m.Interrupt && inFlight > 0 {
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
			if inFlight == 0 {
				return
			}
			if err := c.control(ctx, func(ctx context.Context) error { return s.Interrupt(ctx) }); err != nil {
				c.logf("nodev1: lease %s: interrupt: %v", spec.Label, err)
			}
		case MsgEscalate:
			c.logf("nodev1: lease %s: codex sessions have no model ladder; escalation on %s left alone", spec.Label, m.On)
		}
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
			drainMailbox(mail, handle)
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
		case <-turnDone:
			inFlight = max(inFlight-1, 0)
			if inFlight > 0 {
				continue
			}
			if !spec.Thread {
				s.CloseInput()
				return false
			}
			busy()
			quiet()
		case m := <-mail:
			handle(m)
		case <-stall.C:
			stall.Reset(stallAfter)
		}
	}
}

// control runs one control request under ControlTimeout.
func (c *CodexSession) control(ctx context.Context, do func(context.Context) error) error {
	d := c.ControlTimeout
	if d <= 0 {
		d = 30 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, d)
	defer cancel()
	return do(ctx)
}

func (c *CodexSession) logf(format string, args ...any) {
	if c.Logf != nil {
		c.Logf(format, args...)
	}
}

// codexTranslator turns app-server Notifications into stream-json
// lines (codexTranslator.observe's second answer) and keeps the
// session's running turns, cost, usage and text so CodexSession.Run
// can build its SessionResult without reusing harness.ParseStream (its
// Event.Usage carries an unexported type codexTranslator cannot name
// from this package; its own fields do not need it). A command_execution
// item's item.started and item.completed become a tool_use and
// tool_result, the shape stoprules' Watch already reads off a Claude
// session's stream; any other item's item.started/item.completed, and
// a notification app-server adds with no stream-json equivalent, answer
// no line, as ParseStream skips an event type it does not know. Not
// safe for concurrent use: it is
// only ever called from app-server's own single reading goroutine
// (codexsession's doc comment), and read back only after Session.Wait
// has returned, by when that goroutine is done.
type codexTranslator struct {
	model string

	text       string // the turn in flight's agentMessage text so far
	lastText   string // the last turn that ended
	turns      int
	costUSD    float64
	usage      *harness.Usage
	failed     bool
	failReason string
}

// observe updates tr for notification n and answers its equivalent
// stream-json line (nil for a notification with none) and whether it
// ended a turn (turn.completed or turn.failed) — the loop's cue to
// treat it as ClaudeSession's own "result" event does. item.started and
// item.completed of a command_execution item become a tool_use and a
// tool_result; any other item type answers no line, as agentMessage's
// own item.started (the fakes' first notification) does.
func (tr *codexTranslator) observe(n codexsession.Notification) (ended bool, line []byte) {
	switch n.Method {
	case "agentMessage":
		var p struct {
			Text string `json:"text"`
		}
		_ = json.Unmarshal(n.Params, &p)
		tr.text += p.Text
		return false, assistantLine(tr.text)
	case "item.started", "item.completed":
		var p struct {
			Item struct {
				ID               string `json:"id"`
				Type             string `json:"type"`
				Command          string `json:"command"`
				AggregatedOutput string `json:"aggregated_output"`
				Status           string `json:"status"`
			} `json:"item"`
		}
		_ = json.Unmarshal(n.Params, &p)
		if p.Item.Type != "command_execution" {
			return false, nil
		}
		if n.Method == "item.started" {
			return false, toolUseLine(p.Item.ID, p.Item.Command)
		}
		return false, toolResultLine(p.Item.ID, p.Item.Status == "failed", p.Item.AggregatedOutput)
	case "turn.completed":
		var p struct {
			Usage *harness.CodexUsage `json:"usage"`
		}
		_ = json.Unmarshal(n.Params, &p)
		tr.endTurn(p.Usage)
		return true, resultLine(true, tr.lastText, tr.turns, tr.costUSD, tr.usage)
	case "turn.failed":
		var p struct {
			Error struct {
				Message string `json:"message"`
			} `json:"error"`
			Usage *harness.CodexUsage `json:"usage"`
		}
		_ = json.Unmarshal(n.Params, &p)
		tr.endTurn(p.Usage)
		tr.failed = true
		tr.failReason = p.Error.Message
		return true, resultLine(false, tr.lastText, tr.turns, tr.costUSD, tr.usage)
	default:
		return false, nil
	}
}

// endTurn closes the turn in flight: its text becomes the session's
// last, its usage (docs/codex-events.md's shape) is added to the
// session's and priced at the model's rate (harness.CodexPrices), an
// unpriced model counted with no cost.
func (tr *codexTranslator) endTurn(u *harness.CodexUsage) {
	tr.turns++
	tr.lastText = tr.text
	tr.text = ""
	if u == nil {
		return
	}
	if tr.usage == nil {
		tr.usage = &harness.Usage{Model: tr.model}
	}
	tr.usage.InputTokens += u.InputTokens
	tr.usage.CachedInputTokens += u.CachedInputTokens
	tr.usage.CacheWriteInputTokens += u.CacheWriteInputTokens
	tr.usage.OutputTokens += u.OutputTokens
	tr.usage.ReasoningOutputTokens += u.ReasoningOutputTokens
	if price, ok := harness.CodexPrices[tr.model]; ok {
		tr.costUSD += price.Cost(*u)
	} else {
		tr.usage.Unpriced = true
	}
}

// assistantLine is an agentMessage's running text as a stream-json
// assistant event.
func assistantLine(text string) []byte {
	b, _ := json.Marshal(map[string]any{
		"type": "assistant",
		"message": map[string]any{
			"role":    "assistant",
			"content": []map[string]any{{"type": "text", "text": text}},
		},
	})
	return b
}

// toolUseLine is a command_execution item's item.started as a
// stream-json tool_use block (an assistant event), the item's id its
// tool_use id (stoprules.Watch keys its open calls by it) and its
// command the call's input, the shape a Claude session's own Bash
// tool_use carries.
func toolUseLine(id, command string) []byte {
	b, _ := json.Marshal(map[string]any{
		"type": "assistant",
		"message": map[string]any{
			"role": "assistant",
			"content": []map[string]any{{
				"type": "tool_use", "id": id, "name": "command_execution",
				"input": map[string]any{"command": command},
			}},
		},
	})
	return b
}

// toolResultLine is a command_execution item's item.completed as a
// stream-json tool_result block (a user event): is_error from the
// item's status ("failed"), its aggregated output the result content.
func toolResultLine(id string, isError bool, output string) []byte {
	b, _ := json.Marshal(map[string]any{
		"type": "user",
		"message": map[string]any{
			"role": "user",
			"content": []map[string]any{{
				"type": "tool_result", "tool_use_id": id, "is_error": isError, "content": output,
			}},
		},
	})
	return b
}

// resultLine is a turn.completed or turn.failed as a stream-json
// result event, cost and usage the session's running total
// (ParseStream's own doc comment: "that turn's alone and its
// modelUsage and total_cost_usd the whole session's so far").
func resultLine(success bool, text string, turns int, costUSD float64, usage *harness.Usage) []byte {
	subtype := "success"
	if !success {
		subtype = "error"
	}
	m := map[string]any{
		"type":           "result",
		"subtype":        subtype,
		"is_error":       !success,
		"num_turns":      turns,
		"total_cost_usd": costUSD,
		"result":         text,
	}
	if usage != nil {
		m["usage"] = map[string]any{
			"input_tokens":                usage.InputTokens,
			"cache_read_input_tokens":     usage.CachedInputTokens,
			"cache_creation_input_tokens": usage.CacheWriteInputTokens,
			"output_tokens":               usage.OutputTokens,
		}
	}
	b, _ := json.Marshal(m)
	return b
}
