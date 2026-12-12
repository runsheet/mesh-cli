package nodev1

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"projectmesh.io/mesh-cli/internal/mcptool"
	"projectmesh.io/mesh-cli/internal/meshapi"
	"projectmesh.io/mesh-cli/internal/nodetools"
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
