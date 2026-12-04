package nodev1

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// Claude Code reads a newly queued user turn only once the assistant's
// turn in flight — which may run several tool calls in a row — ends
// (messages.go: the mailbox's own turn is sent the instant the
// session's loop is free to read it, but the CLI itself does not act on
// stdin's new turn before its current one is done). The node's message
// gate is a second, faster lane for the same message, modeled on the
// Stop hook (stophook.go): a PreToolUse and a PostToolUse hook, both
// `mesh session-message-hook --socket <lease socket dir>/m`, ask the
// gate around every tool call. The first to ask once a message is
// offered gets it back as {"decision":"block","reason":<text>}, which
// claude reads as feedback to act on before it goes on — PreToolUse's
// "block" never actually refuses the tool it names, since the gate
// offers a reason and nothing else, and a PostToolUse answered the same
// way changes nothing either, its tool having already run; the shape is
// the Stop hook's own, reused rather than invented. Every other ask,
// before an offer or after the one delivery, gets back {} and changes
// nothing. The mailbox's own turn (messages.go's deliverMessage) is
// still sent regardless: this hook is an additional, earlier lane for
// the same text, never a replacement for it, so a harness with neither
// hook still has the message by the end of its turn in flight, as
// before this gate existed.

// MessageHookCommand is the mesh subcommand a session's PreToolUse and
// PostToolUse hooks run.
const MessageHookCommand = "session-message-hook"

// messageSocketName is the gate's socket in the lease's socket
// directory, beside the stop gate's (stopSocketName) and the proxy's.
const messageSocketName = "m"

// messageHookTimeoutS bounds one run of the hook, as claude reads it:
// shorter than the Stop hook's, since it does nothing but one local ask.
const messageHookTimeoutS = 10

// messageGate is one lease's answer to its session's PreToolUse and
// PostToolUse hooks: the fast lane for a queued message, beside the
// mailbox's own turn (messages.go).
type messageGate struct {
	leaseID string
	logf    func(format string, args ...any)

	mu      sync.Mutex
	pending string
	hops    string
	srv     *http.Server
	path    string
}

// messageAnswer is a PreToolUse or PostToolUse hook's answer, as claude
// reads it: the Stop hook's own shape (stopAnswer), reused rather than
// invented.
type messageAnswer struct {
	Decision string `json:"decision,omitempty"`
	Reason   string `json:"reason,omitempty"`
}

// offer leaves text for the gate's next hook to hand the session, with
// hops the message's hop-timestamps line (messageHops's own format,
// with no seen_at yet) to log once it is actually delivered. A message
// still pending when a later one is offered is replaced, never queued:
// the mailbox's own ledger (messages.go) still carries every message in
// order; this gate is only the fastest lane for whichever is newest.
func (g *messageGate) offer(text, hops string) {
	if g == nil {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.pending, g.hops = text, hops
}

// pop takes the pending message, once, clearing it; "" when there is
// none, shared by decide (the hook's lane) and take (check_messages').
func (g *messageGate) pop() (text, hops string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	text, hops = g.pending, g.hops
	g.pending, g.hops = "", ""
	return text, hops
}

// decide answers one ask: the pending message, once, with seen_at
// appended to its hops line and logged; {} when there is none.
func (g *messageGate) decide() messageAnswer {
	text, hops := g.pop()
	if text == "" {
		return messageAnswer{}
	}
	if g.logf != nil {
		g.logf("nodev1: lease %s: the message gate handed the pending message to a tool-call hook; %s seen_at %s",
			g.leaseID, hops, time.Now().UTC().Format(time.RFC3339Nano))
	}
	return messageAnswer{Decision: "block", Reason: text}
}

// take is check_messages' own lane for the same pending message
// (checkmessages.go, internal/nodetools): a harness with no
// PreToolUse/PostToolUse hook to ask the gate still reaches it through
// an explicit tool call instead, logged the same way as decide but
// naming check_messages as what got it. A nil gate (one that could not
// open) answers nothing pending, so the tool still works, degraded to
// what the mailbox's own turn carries by the end of the session's turn
// in flight.
func (g *messageGate) take() (string, bool) {
	if g == nil {
		return "", false
	}
	text, hops := g.pop()
	if text == "" {
		return "", false
	}
	if g.logf != nil {
		g.logf("nodev1: lease %s: the message gate handed the pending message to check_messages; %s seen_at %s",
			g.leaseID, hops, time.Now().UTC().Format(time.RFC3339Nano))
	}
	return text, true
}

// open serves the gate on dir's message socket.
func (g *messageGate) open(dir string) error {
	g.path = filepath.Join(dir, messageSocketName)
	_ = os.Remove(g.path)
	ln, err := net.Listen("unix", g.path)
	if err != nil {
		return fmt.Errorf("the message gate's socket: %w", err)
	}
	g.srv = &http.Server{Handler: g.handler(), ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = g.srv.Serve(ln) }()
	return nil
}

// handler answers POST /message: the gate's own socket's, and the
// lease's socket's when the relay is a sidecar that forwards the hook
// to it, as the Stop hook's /stop is.
func (g *messageGate) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /message", func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, io.LimitReader(r.Body, 64<<10))
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(g.decide())
	})
	return mux
}

// close stops serving and removes the socket.
func (g *messageGate) close() {
	if g.srv != nil {
		_ = g.srv.Close()
	}
	if g.path != "" {
		_ = os.Remove(g.path)
	}
}

// settings are the session's --settings hooks: PreToolUse and
// PostToolUse, both running bin's MessageHookCommand on the gate's
// socket.
func (g *messageGate) settings(bin string) map[string]any {
	return messageHookSettings(shellQuote(bin) + " " + MessageHookCommand + " --socket " + shellQuote(g.path))
}

// messageHookSettings are --settings hooks whose PreToolUse and
// PostToolUse hooks both run command.
func messageHookSettings(command string) map[string]any {
	hook := []any{map[string]any{"hooks": []any{map[string]any{"type": "command", "command": command, "timeout": messageHookTimeoutS}}}}
	return map[string]any{"hooks": map[string]any{"PreToolUse": hook, "PostToolUse": hook}}
}

// RunMessageHook is the hook's side (mesh session-message-hook): it
// asks the gate on socket, for a PreToolUse or PostToolUse call alike,
// and writes the gate's answer to out when it offers one. in (claude's
// own hook input: the tool call or its result) is read and discarded,
// since the gate's answer never depends on it. Anything that goes
// wrong writes nothing: the tool call runs, or its result stands,
// unchanged, and the mailbox's own turn still carries the message.
func RunMessageHook(ctx context.Context, socket string, in io.Reader, out io.Writer) error {
	_, _ = io.ReadAll(io.LimitReader(in, 64<<10))
	ctx, cancel := context.WithTimeout(ctx, (messageHookTimeoutS-2)*time.Second)
	defer cancel()
	c := &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", socket)
	}}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://message/message", strings.NewReader(""))
	if err != nil {
		return err
	}
	resp, err := c.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("the message gate answered %d", resp.StatusCode)
	}
	var a messageAnswer
	if err := json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&a); err != nil {
		return err
	}
	if a.Decision != "block" || a.Reason == "" {
		return nil
	}
	return json.NewEncoder(out).Encode(a)
}

// openMessageGate opens the lease's message gate beside its
// sessionproxy socket sock: every lease's own, unlike the stop gate,
// since a queued message reaches any session, thread or one-shot
// (messages.go), never only a one-shot job's finish. A gate that
// cannot open is logged and left out: the mailbox's own turn still
// carries every message by the end of the session's turn in flight, as
// before this gate existed.
func (r *Runtime) openMessageGate(leaseID, sock string) *messageGate {
	if sock == "" {
		return nil
	}
	g := &messageGate{leaseID: leaseID, logf: r.logf}
	if err := g.open(filepath.Dir(sock)); err != nil {
		r.logf("nodev1: lease %s: %v; the session runs with no message hook", leaseID, err)
		return nil
	}
	return g
}

// sessionSettings are the session's --settings hooks, nil without a
// gate.
func (g *messageGate) sessionSettings(bin string) map[string]any {
	if g == nil {
		return nil
	}
	return g.settings(bin)
}

// mergeHookSettings combines settings maps shaped like
// stopHookSettings/messageHookSettings ({"hooks": {<event>: [...]}})
// into one whose "hooks" key holds every event of all of them: the stop
// gate and the message gate each own disjoint event names (Stop;
// PreToolUse, PostToolUse), so there is never a collision to resolve.
// Any of settings may be nil.
func mergeHookSettings(settings ...map[string]any) map[string]any {
	hooks := map[string]any{}
	for _, s := range settings {
		h, ok := s["hooks"].(map[string]any)
		if !ok {
			continue
		}
		for k, v := range h {
			hooks[k] = v
		}
	}
	if len(hooks) == 0 {
		return nil
	}
	return map[string]any{"hooks": hooks}
}
