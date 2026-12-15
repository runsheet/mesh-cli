package nodev1

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"projectmesh.io/mesh-cli/internal/meshapi"
	"projectmesh.io/mesh-cli/internal/nodetools"
)

// A session cannot end without its finish (projectmesh-io/api ADR 001
// amendment, finish enforcement; mesh-specs gap 1). The node puts a
// Claude Code Stop hook in each one-shot session's --settings: claude
// runs it every time the session would end its turn, and while the
// kind's finish tool has not answered, the node's stop gate refuses —
// naming the tool still owed, and asking for learnings by name when the
// kind has a learnings tool the session has not called. After
// StopRefusals refusals the gate lets the session stop, and the node
// checks its last message against the kind's finish_schema (settle.go).
//
// The hook is `mesh session-stop-hook --socket <lease socket dir>/h`: the gate
// listens on a socket of its own in the lease's socket directory, beside
// the sessionproxy's. A hook that cannot reach the gate lets the session
// stop; the node's check after the session still holds the finish, so a
// broken hook never wedges a session and never finishes one with prose.

// StopHookCommand is the mesh subcommand a session's Stop hook runs.
const StopHookCommand = "session-stop-hook"

// stopSocketName is the gate's socket in the lease's socket directory:
// one byte, as the proxy's own (leaseSocketName) is, so it fits wherever
// that does.
const stopSocketName = "h"

// DefaultStopRefusals is how many times the gate refuses a session's
// stop before it lets the session end and the node checks its last
// message.
const DefaultStopRefusals = 3

// stopHookTimeoutS bounds one run of the hook, as claude reads it.
const stopHookTimeoutS = 30

// VerdictSocketEnv and CheckpointSocketEnv name the gate's own socket
// (stopSocketName) in a harn pod's environment — the hook settings a
// Claude Code session reads from --settings instead, a harness with no
// hook mechanism of its own dials directly. JobTokenEnv is the
// relay-supplied, lease-scoped bearer the gate's /checkpoint route
// requires (checked, never a signing key or other long-lived
// credential); LeaseGenerationEnv is the lease's own generation
// (Brief.LeaseN), carried for a harness to quote back on its own
// checkpoint and finish calls.
const (
	VerdictSocketEnv    = "MESH_VERDICT_SOCKET"
	CheckpointSocketEnv = "MESH_CHECKPOINT_SOCKET"
	JobTokenEnv         = "MESH_JOB_TOKEN"
	LeaseGenerationEnv  = "MESH_LEASE_GENERATION"
)

// stopGate is one lease's answer to its session's Stop hook.
type stopGate struct {
	// finishTool and learningsTool are as the session names them
	// (mcp__<server>__<tool>); learningsTool is "" when the kind has none.
	finishTool, learningsTool string
	// max is how many stops it refuses.
	max int
	// finished and learned read the lease's finishCapture.
	finished, learned func() bool
	// owed, set, names the kind's evidence_required tools the session
	// has no record of and its finish does not waive (owedEvidence),
	// each with the finish fields that would waive it; nil owes none.
	owed func() []owedTool

	// token is the bearer a pod must present to /checkpoint
	// (JobTokenEnv); minted once the gate opens, never written anywhere
	// but this process's memory and the pod's own environment.
	token string
	// checkpoint, set, is the lease's own Recorder.Checkpoint, called by
	// /checkpoint on a harn pod's own checkpoint post; nil (or a nil
	// Recorder bound to it) answers every checkpoint call as a no-op.
	checkpoint func(ctx context.Context, head, workRef, sessionRef string) error

	mu       sync.Mutex
	refusals int
	srv      *http.Server
	path     string
}

// stopAnswer is a Stop hook's answer, as claude reads it: a block keeps
// the turn going with reason its next input; no decision lets it end.
type stopAnswer struct {
	Decision string `json:"decision,omitempty"`
	Reason   string `json:"reason,omitempty"`
}

// decide answers one stop: a refusal while the finish is owed and
// refusals remain, else leave to stop.
func (g *stopGate) decide() stopAnswer {
	finished := g.finished()
	var owed []owedTool
	if g.owed != nil {
		owed = g.owed()
	}
	if finished && len(owed) == 0 {
		return stopAnswer{}
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.refusals >= g.max {
		return stopAnswer{}
	}
	g.refusals++
	if finished {
		return stopAnswer{Decision: "block", Reason: g.evidenceReason(owed, g.refusals)}
	}
	return stopAnswer{Decision: "block", Reason: g.reason(g.refusals, owed)}
}

// owedTool is a required tool with no record, and the finish fields
// that would waive it.
type owedTool struct {
	tool     string
	waivedBy []string
}

// owedEvidence is a lease's evidence still owed: each of the kind's
// evidence_required tools with no record, unless the finish's result
// names one of the tool's waiving fields (the brief's waived_by) at its
// top level, present and truthy — as Mesh's finish guard reads it
// (projectmesh-io/api ADR 001 amendment, evidence waivers).
func owedEvidence(b *meshapi.Brief, recorded func(string) bool, result func() json.RawMessage) []owedTool {
	var out []owedTool
	var fields map[string]any
	if len(b.WaivedBy) > 0 && result != nil {
		_ = json.Unmarshal(result(), &fields) // a result that is not an object waives nothing
	}
	for _, t := range b.EvidenceRequired {
		if recorded(t) || waives(b.WaivedBy[t], fields) {
			continue
		}
		out = append(out, owedTool{tool: t, waivedBy: b.WaivedBy[t]})
	}
	return out
}

// waives says whether result holds one of fields at its top level,
// present and truthy: not null, false, 0, "", [] or {}.
func waives(fields []string, result map[string]any) bool {
	for _, f := range fields {
		switch v := result[f].(type) {
		case nil:
		case bool:
			if v {
				return true
			}
		case float64:
			if v != 0 {
				return true
			}
		case string:
			if v != "" {
				return true
			}
		case []any:
			if len(v) > 0 {
				return true
			}
		case map[string]any:
			if len(v) > 0 {
				return true
			}
		default:
			return true
		}
	}
	return false
}

// owedWords says what the session owes of owed: run the tool, or finish
// naming a field that waives it.
func owedWords(owed []owedTool) string {
	var b strings.Builder
	for i, o := range owed {
		if i > 0 {
			b.WriteString("; ")
		}
		fmt.Fprintf(&b, "run the node tool %s and pass the evidence id it answers", o.tool)
		if len(o.waivedBy) > 0 {
			fmt.Fprintf(&b, ", unless your result names %s (the kind waives %s for it)", orList(o.waivedBy), o.tool)
		}
	}
	return b.String()
}

func orList(fields []string) string {
	q := make([]string, len(fields))
	for i, f := range fields {
		q[i] = strconv.Quote(f)
	}
	if len(q) == 1 {
		return q[0]
	}
	return strings.Join(q[:len(q)-1], ", ") + " or " + q[len(q)-1]
}

// evidenceReason is the n-th refusal of a finished session that still
// owes evidence: Mesh refuses the finish without it.
func (g *stopGate) evidenceReason(owed []owedTool, n int) string {
	return fmt.Sprintf("This job's finish is refused without its evidence: %s. Then call %s again with your result. "+
		"(Refusal %d of %d: after the last, the node ends the session and Mesh refuses the finish.)", owedWords(owed), g.finishTool, n, g.max)
}

// Refused is how many stops the gate refused.
func (g *stopGate) Refused() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.refusals
}

// reason is the n-th refusal's words to the session, naming the
// evidence it still owes.
func (g *stopGate) reason(n int, owed []owedTool) string {
	var b strings.Builder
	fmt.Fprintf(&b, "This job is not finished: it ends only when you call its finish tool, %s, with your result. ", g.finishTool)
	if len(owed) > 0 {
		fmt.Fprintf(&b, "Its finish needs evidence first: %s. ", owedWords(owed))
	}
	if g.learningsTool != "" && !g.learned() {
		fmt.Fprintf(&b, "Before it, call %s with {\"learnings\": [{\"lesson\": \"…\", \"kind\": \"trap|tool|doc|process\", \"area\": \"…\"}]}: "+
			"what you learned doing this job that would help the next one; {\"learnings\": []} when there is nothing. ", g.learningsTool)
	}
	fmt.Fprintf(&b, "Call %s now. (Refusal %d of %d: after the last, the node ends the session and takes your last message as the result "+
		"only when it is the result itself, as JSON that fits the kind's finish_schema; otherwise the job fails no_finish.)", g.finishTool, n, g.max)
	return b.String()
}

// open serves the gate on dir's stop socket.
func (g *stopGate) open(dir string) error {
	g.path = filepath.Join(dir, stopSocketName)
	_ = os.Remove(g.path)
	ln, err := net.Listen("unix", g.path)
	if err != nil {
		return fmt.Errorf("the stop gate's socket: %w", err)
	}
	g.srv = &http.Server{Handler: g.handler(), ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = g.srv.Serve(ln) }()
	return nil
}

// handler answers POST /stop: the gate's own socket's, and the lease's
// socket's when the relay is a sidecar that forwards the hook to it.
// POST /checkpoint is a harn pod's own, bearer-checked (JobTokenEnv).
func (g *stopGate) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /stop", func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, io.LimitReader(r.Body, 64<<10))
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(g.decide())
	})
	mux.HandleFunc("POST /checkpoint", g.handleCheckpoint)
	return mux
}

// checkpointRequest is a harn pod's own checkpoint post: its pushed
// head, the work and session refs the lease's recorder checkpoints
// (nodetools.Recorder.Checkpoint).
type checkpointRequest struct {
	Head       string `json:"head"`
	WorkRef    string `json:"work_ref"`
	SessionRef string `json:"session_ref"`
}

// handleCheckpoint answers /checkpoint: refused with no reason to the
// pod's own filesystem or environment beyond JobTokenEnv, so a wrong or
// missing bearer never tells an attacker which lease it tried.
func (g *stopGate) handleCheckpoint(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if g.token == "" || r.Header.Get("Authorization") != "Bearer "+g.token {
		w.WriteHeader(http.StatusUnauthorized)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "refused: the wrong job token"})
		return
	}
	var req checkpointRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&req); err != nil || req.Head == "" {
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "a checkpoint needs its head"})
		return
	}
	if g.checkpoint == nil {
		_ = json.NewEncoder(w).Encode(map[string]string{})
		return
	}
	if err := g.checkpoint(r.Context(), req.Head, req.WorkRef, req.SessionRef); err != nil {
		w.WriteHeader(http.StatusBadGateway)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
		return
	}
	_ = json.NewEncoder(w).Encode(map[string]string{})
}

// randomToken is a fresh, lease-scoped bearer for /checkpoint
// (JobTokenEnv): never a signing key or other long-lived credential,
// minted once per gate and held only in this process's memory and the
// pod's own environment.
func randomToken() string {
	b := make([]byte, 20)
	if _, err := rand.Read(b); err != nil {
		return ""
	}
	return hex.EncodeToString(b)
}

// leaseAddrEnv is a harn pod's own env (lease.go passes gate only for
// HarnSession, never claude-code or codex, which already reach the
// gate through their own hook — the settings hook, or codex's own
// CODEX_HOME/config.toml (codexHooksConfig) — and the proxied node
// tools wired above, and never carry a token-shaped variable): the gate's verdict
// and checkpoint addresses (its one socket, serving both routes), the
// job token /checkpoint requires, and the lease's own generation. nil
// without a gate.
func (g *stopGate) leaseAddrEnv(leaseGen int) []string {
	if g == nil {
		return nil
	}
	return []string{
		VerdictSocketEnv + "=" + g.path,
		CheckpointSocketEnv + "=" + g.path,
		JobTokenEnv + "=" + g.token,
		LeaseGenerationEnv + "=" + strconv.Itoa(leaseGen),
	}
}

// close stops serving and removes the socket.
func (g *stopGate) close() {
	if g.srv != nil {
		_ = g.srv.Close()
	}
	if g.path != "" {
		_ = os.Remove(g.path)
	}
}

// settings are the session's --settings hooks: the Stop hook that runs
// bin's StopHookCommand on the gate's socket.
func (g *stopGate) settings(bin string) map[string]any {
	return stopHookSettings(shellQuote(bin) + " " + StopHookCommand + " --socket " + shellQuote(g.path))
}

// stopHookSettings are --settings hooks whose Stop hook runs command.
func stopHookSettings(command string) map[string]any {
	return map[string]any{"hooks": map[string]any{"Stop": []any{
		map[string]any{"hooks": []any{map[string]any{"type": "command", "command": command, "timeout": stopHookTimeoutS}}},
	}}}
}

// codexHooksConfig is settings' Stop hook (stopHookSettings' shape, bare
// or merged with the message gate's own, mergeHookSettings) as Codex's
// own CODEX_HOME/config.toml: Codex reads its hooks there, never a
// --settings flag the way Claude Code and harn do (CodexSession.Run,
// codexsession.go). "" without a Stop hook in settings — a thread, or a
// kind with no finish tool for openStopGate to enforce.
func codexHooksConfig(settings map[string]any) string {
	cmd, ok := stopHookCommandOf(settings)
	if !ok {
		return ""
	}
	return "[features]\nhooks = true\n\n[[hooks.Stop]]\ncommand = " + tomlQuote(cmd) + "\n"
}

// stopHookCommandOf is the Stop hook's own command settings carries
// (stopHookSettings' shape); "" and false with none. settings may also
// carry the message gate's PreToolUse/PostToolUse hooks (messagehook.go's
// mergeHookSettings), which this ignores.
func stopHookCommandOf(settings map[string]any) (string, bool) {
	hooks, _ := settings["hooks"].(map[string]any)
	stop, _ := hooks["Stop"].([]any)
	if len(stop) == 0 {
		return "", false
	}
	entry, _ := stop[0].(map[string]any)
	inner, _ := entry["hooks"].([]any)
	if len(inner) == 0 {
		return "", false
	}
	h, _ := inner[0].(map[string]any)
	cmd, _ := h["command"].(string)
	return cmd, cmd != ""
}

// tomlQuote quotes s as a TOML basic string; JSON's escapes are TOML's
// (internal/tools/render.go's tomlString does the same, for that
// package's own config.toml).
func tomlQuote(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

// shellQuote quotes s for sh: claude runs a hook's command in a shell.
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// RunStopHook is the hook's side (mesh session-stop-hook): it reads
// claude's Stop input from in, asks the gate on socket and writes the
// gate's answer to out. Anything that goes wrong lets the session stop,
// with nothing written: the node's check after the session holds the
// finish.
func RunStopHook(ctx context.Context, socket string, in io.Reader, out io.Writer) error {
	body, _ := io.ReadAll(io.LimitReader(in, 64<<10))
	ctx, cancel := context.WithTimeout(ctx, (stopHookTimeoutS-5)*time.Second)
	defer cancel()
	c := &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", socket)
	}}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://stop/stop", strings.NewReader(string(body)))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("the stop gate answered %d", resp.StatusCode)
	}
	var a stopAnswer
	if err := json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&a); err != nil {
		return err
	}
	if a.Decision != "block" {
		return nil
	}
	if a.Reason == "" {
		return errors.New("the stop gate refused with no reason")
	}
	return json.NewEncoder(out).Encode(a)
}

// openStopGate opens b's stop gate beside the lease's sessionproxy socket
// sock: a one-shot session with a finish tool has one; a thread, which
// ends by park or close, has none. A gate that cannot open is logged and
// left out: the check after the session still holds the finish.
//
// rec is the lease's recorder: the gate also refuses a finished
// session's stop while a required tool's record is owed and its finish
// waives none (owedEvidence).
func (r *Runtime) openStopGate(b *meshapi.Brief, sock string, fin *finishCapture, hb *sessionHandBack, rec *nodetools.Recorder) *stopGate {
	owed := sessionToolName(b, b.FinishTool)
	if b.FinishTool == "" && slices.Contains(b.NodeTools, nodetools.ResultTool) {
		// a kind that finishes through the node's result tool owes that
		owed = "mcp__" + NodeToolsServer + "__" + nodetools.ResultTool
	}
	if b.Thread != nil || owed == "" || sock == "" {
		return nil
	}
	n := r.StopRefusals
	if n <= 0 {
		n = DefaultStopRefusals
	}
	// a session that gave the job back with hand_back owes no finish
	ended := func() bool { return fin.finished() || hb.asked() != nil }
	g := &stopGate{finishTool: owed, max: n, finished: ended, learned: fin.learnedAlready,
		token: randomToken(), checkpoint: func(ctx context.Context, head, workRef, sessionRef string) error {
			return rec.Checkpoint(ctx, head, workRef, sessionRef, cmp.Or(b.Harness.Name, HarnessClaudeCode))
		}}
	if len(b.EvidenceRequired) > 0 {
		g.owed = func() []owedTool {
			if hb.asked() != nil {
				return nil // a job handed back owes no evidence
			}
			return owedEvidence(b, rec.Recorded, fin.result)
		}
	}
	if b.LearningsTool != "" {
		g.learningsTool = sessionToolName(b, b.LearningsTool)
	}
	if err := g.open(filepath.Dir(sock)); err != nil {
		r.logf("nodev1: lease %s: %v; the session runs with no Stop hook", b.LeaseID, err)
		return nil
	}
	return g
}

// sessionSettings are the session's --settings hooks, nil without a gate.
func (g *stopGate) sessionSettings(bin string) map[string]any {
	if g == nil {
		return nil
	}
	return g.settings(bin)
}

// refused is how many stops the gate refused; 0 without one.
func (g *stopGate) refused() int {
	if g == nil {
		return 0
	}
	return g.Refused()
}

// sessionToolName is tool as the session names it, mcp__<server>__<tool>
// on the brief's product server, when tool is a bare name.
func sessionToolName(b *meshapi.Brief, tool string) string {
	server := productServer(b)
	if server == "" || strings.ContainsAny(tool, ".") || strings.HasPrefix(tool, "mcp__") {
		return tool
	}
	return "mcp__" + server + "__" + tool
}
