package nodev1

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"projectmesh.io/mesh-cli/internal/mcptool"
	"projectmesh.io/mesh-cli/internal/meshapi"
	"projectmesh.io/mesh-cli/internal/nodetools"
	"projectmesh.io/mesh-cli/internal/sandbox"
)

// toolNamed finds the one tool named name among tools, failing the
// test when there is none.
func toolNamed(t *testing.T, tools []mcptool.Tool, name string) mcptool.Tool {
	t.Helper()
	for _, tool := range tools {
		if tool.Name == name {
			return tool
		}
	}
	t.Fatalf("no tool %q among %d", name, len(tools))
	return mcptool.Tool{}
}

// checkMessagesSession signals started the moment Run is called — by
// which point lease.go has already wired the lease's message gate
// (mb.msgGate, set only once the session is about to run) — waits for
// ready, then calls check_messages twice through its own node-tools
// server entry, holding what each call answered for the test to check.
type checkMessagesSession struct {
	started chan struct{}
	ready   chan struct{}
	done    chan struct{}

	first, second string
	err1, err2    error
}

func (s *checkMessagesSession) Run(ctx context.Context, spec SessionSpec) (SessionResult, error) {
	close(s.started)
	<-s.ready
	entry := spec.Servers[NodeToolsServer]
	s.first, _, s.err1 = callTool(ctx, entry, nodetools.CheckMessagesTool, map[string]any{})
	s.second, _, s.err2 = callTool(ctx, entry, nodetools.CheckMessagesTool, map[string]any{})
	close(s.done)
	return SessionResult{SessionID: "sess-check-messages", Text: "done"}, nil
}

// A kind naming check_messages is never handed back tool_unavailable:
// unservedTool recognizes it the same as every other node tool
// nodeTools can build (causes.go). The first call answers a message
// queued while the session runs, the second — nothing left pending —
// answers none.
func TestCheckMessagesServesAQueuedMessageThroughTheSession(t *testing.T) {
	sess := &checkMessagesSession{started: make(chan struct{}), ready: make(chan struct{}), done: make(chan struct{})}
	g := newRig(t, sess)
	ll := &logLines{t: t}
	g.rt.Logf = ll.logf
	job := g.offer(t, func(b *meshapi.Brief) {
		b.FinishTool, b.FinishSchema = "", nil
		b.NodeTools = []string{nodetools.CheckMessagesTool}
	})
	runDone := make(chan error, 1)
	go func() { runDone <- g.rt.Run(context.Background()) }()
	select {
	case <-sess.started:
	case <-time.After(20 * time.Second):
		t.Fatal("the session never started")
	}
	lease := g.fake.LeaseOf(job)

	data, _ := json.Marshal(meshapi.MessageEvent{LeaseID: lease, JobID: job, Seq: 1, Text: "hello from mesh"})
	waitFor(t, "the event stream", func() bool { return g.fake.Stream(meshapi.NodeEvent{Event: meshapi.EventMessage, Data: data}) > 0 })
	waitFor(t, "the message reaches the mailbox", func() bool { return strings.Contains(ll.all(), "went to the session's mailbox") })
	close(sess.ready)

	select {
	case <-sess.done:
	case <-time.After(20 * time.Second):
		t.Fatal("check_messages was never called")
	}
	select {
	case err := <-runDone:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("the runtime did not stop")
	}

	if hb := g.fake.Calls("hand-back"); len(hb) != 0 {
		t.Fatalf("the lease was handed back: %+v", hb)
	}
	if sess.err1 != nil || sess.err2 != nil {
		t.Fatalf("check_messages errored: %v, %v", sess.err1, sess.err2)
	}
	if sess.first != `{"message":"hello from mesh"}` {
		t.Fatalf("the first call answered %q", sess.first)
	}
	if sess.second != `{"message":null}` {
		t.Fatalf("the second call answered %q", sess.second)
	}
}

// callToolHTTP calls one tool with args on the node-tools server over
// base, a plain HTTP root (a relay sidecar's own loopback, never a
// unix socket — callTool's dial, above, is for that), the same way a
// sidecar-routed session's mcp-relay would reach it through the
// sidecar's forwarding (relaysidecar.Sidecar.ServeHTTP).
func callToolHTTP(ctx context.Context, base, tool string, args map[string]any) (string, bool, error) {
	body, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": tool, "arguments": args}})
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, base+"/mcp/"+NodeToolsServer, strings.NewReader(string(body)))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", false, err
	}
	defer resp.Body.Close()
	var ans struct {
		Result *struct {
			Content []struct{ Text string } `json:"content"`
			IsError bool                    `json:"isError"`
		} `json:"result"`
		Error *struct{ Message string } `json:"error"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&ans); err != nil {
		return "", false, err
	}
	if ans.Error != nil {
		return "", false, fmt.Errorf("%s", ans.Error.Message)
	}
	var text strings.Builder
	for _, c := range ans.Result.Content {
		text.WriteString(c.Text)
	}
	return text.String(), ans.Result.IsError, nil
}

// Through a relay sidecar, check_messages is reached over the
// sidecar's loopback (Sidecar.ServeHTTP's own route for the node
// tools server), not a mounted socket — the same route the Stop and
// message hooks use. The message and the tool calls answer the same
// as a lease with no sidecar (TestCheckMessagesServesAQueuedMessageThroughTheSession).
func TestCheckMessagesServesAQueuedMessageThroughTheSidecar(t *testing.T) {
	g, sb, _ := sidecarRig(t)
	ll := &logLines{t: t}
	g.rt.Logf = ll.logf
	agent := hostAgent(t, filepath.Join(t.TempDir(), "claude"), "")

	var job string
	var first, second string
	var err1, err2 error
	sb.Agent = func(ctx context.Context, spec sandbox.AgentSpec) (sandbox.Exit, error) {
		lease := g.fake.LeaseOf(job)
		data, _ := json.Marshal(meshapi.MessageEvent{LeaseID: lease, JobID: job, Seq: 1, Text: "hello from the sidecar"})
		if g.fake.Stream(meshapi.NodeEvent{Event: meshapi.EventMessage, Data: data}) == 0 {
			t.Error("the message did not stream")
		}
		waitFor(t, "the message reaches the mailbox", func() bool { return strings.Contains(ll.all(), "went to the session's mailbox") })

		base := "http://127.0.0.1:" + strconv.Itoa(g.rt.gitBridgePort)
		first, _, err1 = callToolHTTP(ctx, base, nodetools.CheckMessagesTool, map[string]any{})
		second, _, err2 = callToolHTTP(ctx, base, nodetools.CheckMessagesTool, map[string]any{})
		return agent(ctx, spec)
	}
	job = g.offer(t, func(b *meshapi.Brief) {
		b.FinishTool, b.FinishSchema = "", nil
		b.NodeTools = []string{nodetools.CheckMessagesTool}
	})
	run(t, g, context.Background())

	if n := len(g.fake.Calls("finish")); n != 1 {
		t.Fatalf("%d finishes; hand-backs %+v", n, g.fake.Calls("hand-back"))
	}
	if err1 != nil || err2 != nil {
		t.Fatalf("check_messages errored: %v, %v", err1, err2)
	}
	if first != `{"message":"hello from the sidecar"}` {
		t.Fatalf("the first call answered %q", first)
	}
	if second != `{"message":null}` {
		t.Fatalf("the second call answered %q", second)
	}
}

// A queued message reaches a harness with no PreToolUse/PostToolUse
// hook — Codex, or any harness besides Claude Code — through the
// check_messages tool instead, within the one call that asks it: the
// mailbox's own turn still carries it too, and the tool's delivery is
// logged with its full per-hop timestamps, seen_at appended the moment
// it is actually handed over, same as the hook's own lane.
func TestCheckMessagesToolForOtherHarness(t *testing.T) {
	sock := filepath.Join(shortDir(t), "proxy.sock")
	var mu sync.Mutex
	var logs []string
	r := &Runtime{Logf: func(format string, args ...any) {
		mu.Lock()
		logs = append(logs, fmt.Sprintf(format, args...))
		mu.Unlock()
	}}
	mb := NewMailbox()
	r.leases.Put("l1", &running{mailbox: mb})
	msgGate := r.openMessageGate("l1", sock)
	if msgGate == nil {
		t.Fatal("no message gate")
	}
	defer msgGate.close()
	mb.msgGate = msgGate

	b := &meshapi.Brief{JobID: "job-1", LeaseID: "l1", LeaseN: 1, NodeTools: []string{nodetools.CheckMessagesTool}}
	tools, _ := r.nodeTools(b, nil, "", nil, nil, mb, nil, nil, leaseClock{ctx: context.Background()}, nil, nil, nil, nil)
	checkMessages := toolNamed(t, tools, nodetools.CheckMessagesTool)

	queuedAt := time.Now().Add(-2 * time.Second)
	r.deliverMessage("l1", meshapi.MessageEvent{
		Seq: 1, MessageID: "m1", Text: "read the brief again",
		QueuedAt: queuedAt, SentAt: queuedAt.Add(time.Millisecond),
	}, "the event stream")

	// the mailbox's own turn still carries the message too, as before
	// this tool existed: check_messages is an additional, harness-wide
	// lane, never a replacement for it.
	select {
	case got := <-mb.C():
		if got.Kind != MsgTurn || got.Text != "read the brief again" {
			t.Fatalf("the mailbox's own turn: %+v", got)
		}
	default:
		t.Fatal("the mailbox has no turn for the message")
	}

	text, err := checkMessages.Call(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	var ans map[string]any
	if err := json.Unmarshal([]byte(text), &ans); err != nil {
		t.Fatalf("answer %q: %v", text, err)
	}
	if ans["message"] != "read the brief again" {
		t.Fatalf("answer %q", text)
	}

	// a later call, with nothing pending (the one message already
	// delivered), answers no message.
	text, err = checkMessages.Call(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(text), &ans); err != nil {
		t.Fatalf("answer %q: %v", text, err)
	}
	if ans["message"] != nil {
		t.Fatalf("a later call: %q", text)
	}

	mu.Lock()
	defer mu.Unlock()
	var hopLine string
	for _, l := range logs {
		if strings.Contains(l, "seen_at") && strings.Contains(l, "check_messages") {
			hopLine = l
		}
	}
	if hopLine == "" {
		t.Fatalf("no log line records check_messages' delivery; logs: %v", logs)
	}
	for _, field := range []string{"queued_at", "sent_at", "received_at", "mailbox_at", "seen_at"} {
		if !strings.Contains(hopLine, field) {
			t.Fatalf("the hop line %q is missing %s", hopLine, field)
		}
	}
}

// A platform nudge (a turn of kind nudge) read through either the hook
// or check_messages stays advisory, worded the same either way; a
// person's turn reads as from a person; and a message offered before
// the last one is read is simply replaced, never merged into it.
func TestNudgeTaggedAsAdvisoryInMailbox(t *testing.T) {
	sock := filepath.Join(shortDir(t), "proxy.sock")
	r := &Runtime{Logf: t.Logf}
	mb := NewMailbox()
	r.leases.Put("l2", &running{mailbox: mb})
	msgGate := r.openMessageGate("l2", sock)
	if msgGate == nil {
		t.Fatal("no message gate")
	}
	defer msgGate.close()
	mb.msgGate = msgGate

	b := &meshapi.Brief{JobID: "job-1", LeaseID: "l2", LeaseN: 1, NodeTools: []string{nodetools.CheckMessagesTool}}
	tools, _ := r.nodeTools(b, nil, "", nil, nil, mb, nil, nil, leaseClock{ctx: context.Background()}, nil, nil, nil, nil)
	checkMessages := toolNamed(t, tools, nodetools.CheckMessagesTool)

	drainTurn := func() string {
		select {
		case got := <-mb.C():
			return got.Text
		default:
			t.Fatal("the mailbox has no turn")
			return ""
		}
	}

	// a platform nudge, read through the hook, stays advisory.
	r.deliverTurn("l2", meshapi.Turn{TurnID: "t1", Seq: 1, Kind: meshapi.TurnKindNudge, From: meshapi.TurnFromProduct}, "the event stream")
	drainTurn()
	in := `{"session_id":"s","hook_event_name":"PreToolUse"}`
	var out bytes.Buffer
	if err := RunMessageHook(context.Background(), msgGate.path, strings.NewReader(in), &out); err != nil {
		t.Fatal(err)
	}
	var hookAns messageAnswer
	if err := json.Unmarshal(out.Bytes(), &hookAns); err != nil || hookAns.Decision != "block" {
		t.Fatalf("the hook printed %q (%v)", out.String(), err)
	}
	if !strings.HasPrefix(hookAns.Reason, "[platform nudge]") || !strings.Contains(hookAns.Reason, "it is advice") {
		t.Fatalf("the nudge through the hook: %q", hookAns.Reason)
	}

	// the same nudge, read through check_messages instead, is worded
	// the same way.
	r.deliverTurn("l2", meshapi.Turn{TurnID: "t2", Seq: 2, Kind: meshapi.TurnKindNudge, From: meshapi.TurnFromProduct}, "the event stream")
	drainTurn()
	text, err := checkMessages.Call(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	var ans map[string]any
	if err := json.Unmarshal([]byte(text), &ans); err != nil {
		t.Fatalf("answer %q: %v", text, err)
	}
	nudgeText, _ := ans["message"].(string)
	if !strings.HasPrefix(nudgeText, "[platform nudge]") || !strings.Contains(nudgeText, "it is advice") {
		t.Fatalf("the nudge through check_messages: %q", nudgeText)
	}

	// a person's turn, read through check_messages, reads as from a
	// person — never tagged as the platform's own advice.
	r.deliverTurn("l2", meshapi.Turn{TurnID: "t3", Seq: 3, From: meshapi.TurnFromPerson}, "the event stream")
	drainTurn()
	text, err = checkMessages.Call(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(text), &ans); err != nil {
		t.Fatalf("answer %q: %v", text, err)
	}
	personText, _ := ans["message"].(string)
	if !strings.Contains(personText, "from a person") || strings.Contains(personText, "[platform nudge]") {
		t.Fatalf("the person's turn: %q", personText)
	}

	// a nudge offered just before a turn, neither read in between, is
	// replaced by the turn, not merged with it: the gate hands over only
	// the newest.
	r.deliverTurn("l2", meshapi.Turn{TurnID: "t4", Seq: 4, Kind: meshapi.TurnKindNudge, From: meshapi.TurnFromProduct}, "the event stream")
	drainTurn()
	r.deliverTurn("l2", meshapi.Turn{TurnID: "t5", Seq: 5, From: meshapi.TurnFromPerson}, "the event stream")
	drainTurn()
	text, err = checkMessages.Call(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(text), &ans); err != nil {
		t.Fatalf("answer %q: %v", text, err)
	}
	merged, _ := ans["message"].(string)
	if !strings.Contains(merged, "from a person") || strings.Contains(merged, "[platform nudge]") {
		t.Fatalf("the nudge and the turn after it merged: %q", merged)
	}
}
