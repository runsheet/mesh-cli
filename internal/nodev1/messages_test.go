package nodev1

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"projectmesh.io/mesh-cli/internal/harness"
	"projectmesh.io/mesh-cli/internal/meshapi"
)

// A message the node's event stream missed — it was down, or not yet
// reconnected, when Mesh queued it — still reaches the lease's session,
// from the next renewal's backstop (messages.go, the same shape as
// turns.go's "Acknowledged turns"); one the stream does carry, once
// reconnected, is given once too, and a renewal answering it again
// after that gives it no second time. Every message reaches the
// session's mailbox in order, exactly once, whichever path brought it.
func TestMessageQueuedDuringDisconnectArrives(t *testing.T) {
	sess := &turnSession{stop: make(chan struct{})}
	g := newRig(t, sess)
	g.rt.HeartbeatEvery = time.Hour
	job := g.offer(t, func(b *meshapi.Brief) { b.RenewEveryS = 1 })
	done := make(chan error, 1)
	go func() { done <- g.rt.Run(context.Background()) }()
	waitFor(t, "the lease's first renewal", func() bool { return g.fake.MessagesSeen(job) == 0 })
	waitFor(t, "the event stream", func() bool { return g.fake.Streams() == 1 })

	// the stream drops, and message 1 is queued while it is down: only the
	// renewal's backstop brings it
	g.fake.DropStreams()
	g.fake.Message(job, meshapi.MessageEvent{Seq: 1, Text: "hello"})
	waitFor(t, "message 1 in the session", func() bool { return len(sess.lines()) == 1 })
	waitFor(t, "messages_seen 1", func() bool { return g.fake.MessagesSeen(job) == 1 })

	// the stream reconnects; message 2 comes over it, and the next renewal
	// answers it too
	waitFor(t, "the event stream reconnects", func() bool { return g.fake.Streams() == 1 })
	if n := len(g.fake.Calls("events")); n < 2 {
		t.Fatalf("the node connected to the event stream %d times, want a reconnect", n)
	}
	lease := g.fake.LeaseOf(job)
	m2 := meshapi.MessageEvent{LeaseID: lease, JobID: job, Seq: 2, Text: "world"}
	g.fake.Message(job, m2)
	data, _ := json.Marshal(m2)
	waitFor(t, "the event stream", func() bool { return g.fake.Stream(meshapi.NodeEvent{Event: meshapi.EventMessage, Data: data}) > 0 })
	waitFor(t, "message 2 in the session", func() bool { return len(sess.lines()) == 2 })
	waitFor(t, "messages_seen 2", func() bool { return g.fake.MessagesSeen(job) == 2 })
	time.Sleep(2500 * time.Millisecond) // two renewals more: neither message is given again
	close(sess.stop)
	select {
	case <-done:
	case <-time.After(20 * time.Second):
		t.Fatal("the runtime did not stop")
	}
	want := []string{"hello", "world"}
	if got := sess.lines(); !slices.Equal(got, want) {
		t.Fatalf("the session was given %q, want %q", got, want)
	}
}

// A queued message reaches a bare lease's session by the end of its
// turn in flight, even with no thread, no turn tool and so no hook or
// check-messages tool for the session to call: the mailbox's own
// messageLedger is every lease's, not only a thread's (messages.go).
func TestMessageStillArrivesAtEndOfTurnWithoutHook(t *testing.T) {
	sess := &turnSession{stop: make(chan struct{})}
	g := newRig(t, sess)
	g.rt.HeartbeatEvery = time.Hour
	job := g.offer(t, func(b *meshapi.Brief) { b.RenewEveryS = 1 })
	done := make(chan error, 1)
	go func() { done <- g.rt.Run(context.Background()) }()
	waitFor(t, "the lease", func() bool { return g.fake.LeaseOf(job) != "" })
	lease := g.fake.LeaseOf(job)

	data, _ := json.Marshal(meshapi.MessageEvent{LeaseID: lease, JobID: job, Seq: 1, Text: "hi from mesh"})
	waitFor(t, "the event stream", func() bool { return g.fake.Stream(meshapi.NodeEvent{Event: meshapi.EventMessage, Data: data}) > 0 })
	waitFor(t, "the message in the session", func() bool { return len(sess.lines()) == 1 })
	time.Sleep(1500 * time.Millisecond) // a renewal more: no duplicate, no hook needed
	close(sess.stop)
	select {
	case <-done:
	case <-time.After(20 * time.Second):
		t.Fatal("the runtime did not stop")
	}
	if got := sess.lines(); len(got) != 1 || got[0] != "hi from mesh" {
		t.Fatalf("the session was given %q, want exactly one message", got)
	}
}

// interruptSession stands in for a session running a long command: it
// blocks until a mailbox message arrives, and whatever arrives is
// enough to interrupt it — no text, no tool, nothing it must read.
type interruptSession struct {
	started chan struct{}
	stopped chan struct{}

	mu      sync.Mutex
	gotText bool
}

func (s *interruptSession) Run(ctx context.Context, spec SessionSpec) (SessionResult, error) {
	spec.OnEvent(harness.Event{Type: "assistant"})
	close(s.started)
	select {
	case m := <-spec.Mailbox.C():
		s.mu.Lock()
		s.gotText = m.Text != ""
		s.mu.Unlock()
		close(s.stopped)
	case <-ctx.Done():
		return SessionResult{}, ctx.Err()
	}
	<-ctx.Done()
	return SessionResult{SessionID: "sess-stop", Text: "done"}, ctx.Err()
}

// A stop queued for a session running a long command interrupts it
// within 2 seconds, with no text and no message for the session to
// read (MsgInterrupt alone, messages.go); Mesh records the stop's
// delivery once a renewal's messages_seen passes it.
func TestStopInterruptsLongCommand(t *testing.T) {
	sess := &interruptSession{started: make(chan struct{}), stopped: make(chan struct{})}
	g := newRig(t, sess)
	g.rt.HeartbeatEvery = time.Hour
	job := g.offer(t, func(b *meshapi.Brief) { b.RenewEveryS = 1 })
	done := make(chan error, 1)
	go func() { done <- g.rt.Run(context.Background()) }()
	select {
	case <-sess.started:
	case <-time.After(20 * time.Second):
		t.Fatal("the session never started")
	}
	lease := g.fake.LeaseOf(job)

	stop := meshapi.MessageEvent{LeaseID: lease, JobID: job, Seq: 1, Kind: meshapi.MessageKindStop}
	g.fake.Message(job, stop)
	data, _ := json.Marshal(stop)
	start := time.Now()
	waitFor(t, "the event stream", func() bool { return g.fake.Stream(meshapi.NodeEvent{Event: meshapi.EventMessage, Data: data}) > 0 })
	select {
	case <-sess.stopped:
	case <-time.After(2 * time.Second):
		t.Fatal("the stop did not interrupt the session within 2s")
	}
	if since := time.Since(start); since > 2*time.Second {
		t.Fatalf("the stop took %s to interrupt the session", since)
	}
	sess.mu.Lock()
	gotText := sess.gotText
	sess.mu.Unlock()
	if gotText {
		t.Fatal("the stop carried text: the session read a message rather than being bare-interrupted")
	}

	waitFor(t, "the first renewal sees the stop", func() bool { return g.fake.MessagesSeen(job) >= 1 })
	waitFor(t, "a second renewal acks the stop", func() bool { return g.fake.MessageDeliveredAt(job, 1) != nil })

	g.fake.StreamCancel(lease, meshapi.CauseCancelled, "test done")
	select {
	case <-done:
	case <-time.After(20 * time.Second):
		t.Fatal("the runtime did not stop")
	}
}

// A delivered message also appears in the recorded transcript: the
// session's loop feeds its OnLine the same line it sent the session
// (session.go's send), since the transcript otherwise hears only the
// session's own output, never its input.
func TestDeliveredMessageIsInTranscript(t *testing.T) {
	c, out := fakeSession(t)
	mb := NewMailbox()
	var mu sync.Mutex
	var lines []string
	results := 0
	done := runAsync(c, SessionSpec{Workspace: t.TempDir(), Prompt: "first", Env: fakeEnv(out), Mailbox: mb, Thread: true,
		OnLine: func(l []byte) { mu.Lock(); lines = append(lines, string(l)); mu.Unlock() },
		OnEvent: func(ev harness.Event) {
			if ev.Type == "result" {
				mu.Lock()
				results++
				mu.Unlock()
			}
		}})
	waitFor(t, "the first turn", resultsSeen(&mu, &results))
	if err := mb.Post(Message{Kind: MsgTurn, Text: "a queued message reached you"}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the second turn", func() bool { mu.Lock(); defer mu.Unlock(); return results == 2 })
	mb.Finish()
	d := waitDone(t, done)
	if d.err != nil {
		t.Fatal(d.err)
	}
	mu.Lock()
	defer mu.Unlock()
	for _, l := range lines {
		if strings.Contains(l, `"content":"a queued message reached you"`) {
			return
		}
	}
	t.Fatalf("the delivered message is not among the transcript's lines: %q", lines)
}

// Queued messages reach the session over the node's one event stream,
// never by opening another: delivering several, by the stream and by
// the renewal backstop together, leaves exactly one connection.
func TestMessageDeliveryKeepsOneEventStream(t *testing.T) {
	sess := &turnSession{stop: make(chan struct{})}
	g := newRig(t, sess)
	g.rt.HeartbeatEvery = time.Hour
	job := g.offer(t, func(b *meshapi.Brief) { b.RenewEveryS = 1 })
	done := make(chan error, 1)
	go func() { done <- g.rt.Run(context.Background()) }()
	waitFor(t, "the event stream connects", func() bool { return g.fake.Streams() == 1 })
	lease := g.fake.LeaseOf(job)

	for i := int64(1); i <= 3; i++ {
		m := meshapi.MessageEvent{LeaseID: lease, JobID: job, Seq: i, Text: fmt.Sprintf("msg %d", i)}
		g.fake.Message(job, m)
		data, _ := json.Marshal(m)
		waitFor(t, "the stream carries it", func() bool { return g.fake.Stream(meshapi.NodeEvent{Event: meshapi.EventMessage, Data: data}) > 0 })
		if n := g.fake.Streams(); n != 1 {
			t.Fatalf("after message %d, %d event streams are connected", i, n)
		}
	}
	waitFor(t, "every message in the session", func() bool { return len(sess.lines()) == 3 })
	waitFor(t, "a renewal more", func() bool { return g.fake.MessagesSeen(job) == 3 })
	if n, calls := g.fake.Streams(), len(g.fake.Calls("events")); n != 1 || calls != 1 {
		t.Fatalf("%d event streams connected, %d calls to the stream; want one of each", n, calls)
	}
	close(sess.stop)
	select {
	case <-done:
	case <-time.After(20 * time.Second):
		t.Fatal("the runtime did not stop")
	}
}

// Each hop of a message is stamped: Mesh's queued_at and sent_at as it
// said them, then the node's received_at and mailbox_at; a hop Mesh did
// not stamp is "-".
func TestMessageHops(t *testing.T) {
	queued := time.Date(2026, 12, 4, 9, 0, 0, 0, time.UTC)
	m := meshapi.MessageEvent{QueuedAt: queued, SentAt: queued.Add(time.Second)}
	got := messageHops(m, queued.Add(2*time.Second), queued.Add(3*time.Second))
	want := "queued_at 2026-12-04T09:00:00Z sent_at 2026-12-04T09:00:01Z received_at 2026-12-04T09:00:02Z mailbox_at 2026-12-04T09:00:03Z"
	if got != want {
		t.Fatalf("got  %q\nwant %q", got, want)
	}
	if got := messageHops(meshapi.MessageEvent{}, queued, queued); !strings.HasPrefix(got, "queued_at - sent_at - received_at 2026") {
		t.Fatalf("unstamped hops: %q", got)
	}
}

// A Mesh that does not take messages_seen yet refuses the renewal: the
// lease renews again without it, still saying turns_seen, so a thread's
// turns keep their renewal backstop, and messages_seen is not said again.
func TestARenewalRefusingMessagesSeenKeepsTurns(t *testing.T) {
	sess := &turnSession{stop: make(chan struct{})}
	g := newRig(t, sess)
	g.rt.HeartbeatEvery = time.Hour
	g.fake.RefuseMessagesSeen = true
	job := g.offer(t, func(b *meshapi.Brief) {
		b.TurnTool = "turn"
		b.Thread = &meshapi.Thread{ParkAfterS: 60}
		b.LastTurn = &meshapi.Turn{TurnID: "t-1", Seq: 1}
		b.RenewEveryS = 1
	})
	done := make(chan error, 1)
	go func() { done <- g.rt.Run(context.Background()) }()
	waitFor(t, "the lease's first renewal", func() bool { return g.fake.TurnsSeen(job) == 1 })
	g.fake.Turn(job, meshapi.Turn{TurnID: "t-2", Seq: 2})
	waitFor(t, "turns_seen 2", func() bool { return g.fake.TurnsSeen(job) == 2 })
	close(sess.stop)
	select {
	case <-done:
	case <-time.After(20 * time.Second):
		t.Fatal("the runtime did not stop")
	}
	if got := sess.lines(); len(got) != 1 || got[0] != "turn 2 arrived: read it with mcp__conform__turn(t-2)" {
		t.Fatalf("the session was given %q", got)
	}
	said := 0
	for _, c := range g.fake.Calls("renew") {
		if strings.Contains(string(c.Body), "messages_seen") {
			said++
		}
	}
	if said != 1 || g.fake.MessagesSeen(job) != -1 {
		t.Fatalf("%d renewals said messages_seen, Mesh holds %d; want 1 refused, none held", said, g.fake.MessagesSeen(job))
	}
}
