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

	"projectmesh.io/mesh-cli/internal/meshapi"
)

// A queued message pushed for a session mid tool call is read by its
// next tool-call hook (the message gate, modeled on the Stop hook):
// the mailbox's own turn still carries it, for the session's loop to
// send by the end of its turn in flight at the latest, and the gate
// hands it to whichever PreToolUse or PostToolUse hook asks first,
// logging its per-hop timestamps with seen_at appended the moment it
// is actually delivered this way.
func TestMessageReachesSessionMidToolCall(t *testing.T) {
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

	queuedAt := time.Now().Add(-2 * time.Second)
	r.deliverMessage("l1", meshapi.MessageEvent{
		Seq: 1, MessageID: "m1", Text: "read the brief again",
		QueuedAt: queuedAt, SentAt: queuedAt.Add(time.Millisecond),
	}, "the event stream")

	// the mailbox's own turn still carries the message, as before this
	// gate existed: the hook is an additional, faster lane, not instead
	// of it.
	select {
	case got := <-mb.C():
		if got.Kind != MsgTurn || got.Text != "read the brief again" {
			t.Fatalf("the mailbox's own turn: %+v", got)
		}
	default:
		t.Fatal("the mailbox has no turn for the message")
	}

	// a tool-call hook asking mid turn gets the message back as a
	// refusal claude reads as feedback, within this one call.
	in := `{"session_id":"s","hook_event_name":"PostToolUse"}`
	var out bytes.Buffer
	if err := RunMessageHook(context.Background(), msgGate.path, strings.NewReader(in), &out); err != nil {
		t.Fatal(err)
	}
	var a messageAnswer
	if err := json.Unmarshal(out.Bytes(), &a); err != nil || a.Decision != "block" || a.Reason != "read the brief again" {
		t.Fatalf("the hook printed %q (%v)", out.String(), err)
	}

	// a later ask, with nothing pending (the one message already
	// delivered), changes nothing.
	out.Reset()
	if err := RunMessageHook(context.Background(), msgGate.path, strings.NewReader(in), &out); err != nil || out.Len() != 0 {
		t.Fatalf("a later ask: %q %v", out.String(), err)
	}

	mu.Lock()
	defer mu.Unlock()
	var hopLine string
	for _, l := range logs {
		if strings.Contains(l, "seen_at") {
			hopLine = l
		}
	}
	if hopLine == "" {
		t.Fatalf("no log line records seen_at; logs: %v", logs)
	}
	for _, field := range []string{"queued_at", "sent_at", "received_at", "mailbox_at", "seen_at"} {
		if !strings.Contains(hopLine, field) {
			t.Fatalf("the hop line %q is missing %s", hopLine, field)
		}
	}

	// the settings run both hooks on the gate's socket, quoted.
	s, _ := json.Marshal(msgGate.settings("/opt/mesh bin/mesh"))
	if !strings.Contains(string(s), `"PreToolUse"`) || !strings.Contains(string(s), `"PostToolUse"`) ||
		!strings.Contains(string(s), `'/opt/mesh bin/mesh' session-message-hook --socket '`+msgGate.path+`'`) {
		t.Fatalf("settings %s", s)
	}
}

// A stop (kind MessageKindStop, no text) never offers the message
// gate anything: it is a bare interrupt, read with no hook.
func TestMessageGateNeverOffersAStop(t *testing.T) {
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

	r.deliverMessage("l2", meshapi.MessageEvent{Seq: 1, MessageID: "m1", Kind: meshapi.MessageKindStop}, "the event stream")

	select {
	case got := <-mb.C():
		if got.Kind != MsgInterrupt {
			t.Fatalf("a stop message: %+v", got)
		}
	default:
		t.Fatal("the mailbox has no interrupt for the stop")
	}

	in := `{"session_id":"s","hook_event_name":"PreToolUse"}`
	var out bytes.Buffer
	if err := RunMessageHook(context.Background(), msgGate.path, strings.NewReader(in), &out); err != nil || out.Len() != 0 {
		t.Fatalf("a hook after a stop: %q %v", out.String(), err)
	}
}
