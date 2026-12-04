package nodev1

import (
	"errors"
	"fmt"
	"sync"
	"time"

	"projectmesh.io/mesh-cli/internal/meshapi"
)

// A queued message reaches the live session over the node's event
// stream, and, for one the stream missed (it was down when the message
// was queued), in the answer of the lease's next renewal — the same
// backstop a thread's turn uses (turns.go), but every lease's own: a
// job needs no thread and no turn tool to take a queued message. Each
// renewal says how far the session has the lease's messages
// (messages_seen), which Mesh takes as the node's ack of every message
// at or below it, and records as delivered. Whichever way a message
// comes, the session is given it once: the lease's messageLedger keeps
// the seqs it was given.
//
// A text message (Kind "") goes in as a new user turn (MsgTurn), read
// the moment the session's loop is free to read its mailbox — not
// gated on any hook or tool the session's harness carries, so a bare
// Claude session with neither still has it by the end of its turn in
// flight at the latest. A stop (Kind MessageKindStop) carries no text:
// it is MsgInterrupt alone, stopping the turn in flight at once,
// without the session reading anything.

// messageLedger is one lease's record of the queued messages its
// session was given. seen is the newest seq at or below which the
// session has every message: raised by each renewal's answer once
// every message of it is in the session. given holds the seqs above
// seen the session was given.
type messageLedger struct {
	mu    sync.Mutex
	seen  int64
	given map[int64]bool
	// unsaid is a ledger whose Mesh refused messages_seen: its renewals
	// say nothing of messages.
	unsaid bool
}

// newMessageLedger is the ledger of a lease's mailbox: every lease's
// own, unlike turns, so never nil.
func newMessageLedger() *messageLedger {
	return &messageLedger{given: map[int64]bool{}}
}

// MessagesSeen is the renewal's messages_seen.
func (l *messageLedger) MessagesSeen() *int64 {
	if l == nil {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.unsaid {
		return nil
	}
	seen := l.seen
	return &seen
}

// off stops the ledger's renewals saying messages_seen.
func (l *messageLedger) off() {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.unsaid = true
}

// give posts the message to the session's mailbox through post, once:
// a seq at or below seen, or already given, is skipped. It answers
// whether post was called.
func (l *messageLedger) give(seq int64, post func() error) (bool, error) {
	l.mu.Lock()
	if seq <= l.seen || l.given[seq] {
		l.mu.Unlock()
		return false, nil
	}
	l.mu.Unlock()
	if err := post(); err != nil {
		return true, err
	}
	l.mu.Lock()
	l.given[seq] = true
	l.mu.Unlock()
	return true, nil
}

// through raises seen to through once the session has every message
// the renewal answered; the seqs at or below it are forgotten.
func (l *messageLedger) through(msgs []meshapi.MessageEvent, through int64) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, m := range msgs {
		if m.Seq > l.seen && !l.given[m.Seq] {
			return
		}
	}
	if through <= l.seen {
		return
	}
	l.seen = through
	for seq := range l.given {
		if seq <= through {
			delete(l.given, seq)
		}
	}
}

// deliverMessage gives the lease's session the queued message, once:
// from the event stream or a renewal's answer, whichever comes first.
// A text message is a new user turn; a stop is a bare interrupt,
// neither waiting on the other.
func (r *Runtime) deliverMessage(leaseID string, m meshapi.MessageEvent, via string) {
	received := time.Now()
	l := r.leaseMessages(leaseID)
	if l == nil {
		return
	}
	posted, err := l.give(m.Seq, func() error {
		if m.Kind == meshapi.MessageKindStop {
			return r.deliver(leaseID, Message{Kind: MsgInterrupt})
		}
		return r.deliver(leaseID, Message{Kind: MsgTurn, Text: m.Text})
	})
	switch {
	case errors.Is(err, errInputClosed):
		r.logf("nodev1: lease %s: message %s (seq %d) came after the session's input closed; it is not the session's and stays unacked",
			leaseID, m.MessageID, m.Seq)
	case err != nil:
		r.logf("nodev1: message %s for lease %s: %v", m.MessageID, leaseID, err)
	case posted:
		hops := messageHops(m, received, time.Now())
		r.logf("nodev1: lease %s: message %s (seq %d, %s) went to the session's mailbox, from %s; %s",
			leaseID, m.MessageID, m.Seq, orMessage(m.Kind), via, hops)
		if m.Kind != meshapi.MessageKindStop {
			r.leaseMessageGate(leaseID).offer(m.Text, hops)
		}
	}
}

// messageHops is a message's timestamp at each hop: queued and sent by
// Mesh (when it said), received by the node, and in the mailbox.
func messageHops(m meshapi.MessageEvent, received, mailbox time.Time) string {
	stamp := func(t time.Time) string {
		if t.IsZero() {
			return "-"
		}
		return t.UTC().Format(time.RFC3339Nano)
	}
	return fmt.Sprintf("queued_at %s sent_at %s received_at %s mailbox_at %s", stamp(m.QueuedAt), stamp(m.SentAt), stamp(received), stamp(mailbox))
}

// orMessage is a message's kind, text when Mesh named none.
func orMessage(kind string) string {
	if kind == "" {
		return "text"
	}
	return kind
}

// leaseMessages is the message ledger of the lease's mailbox, nil for a
// lease the node does not hold.
func (r *Runtime) leaseMessages(leaseID string) *messageLedger {
	r.mu.Lock()
	defer r.mu.Unlock()
	if l := r.lease(leaseID); l != nil && l.mailbox != nil {
		return l.mailbox.messages
	}
	return nil
}

// leaseMessageGate is the message gate of the lease's mailbox
// (messagehook.go), nil for a lease the node does not hold or whose
// gate could not open; offer on a nil gate is a no-op.
func (r *Runtime) leaseMessageGate(leaseID string) *messageGate {
	r.mu.Lock()
	defer r.mu.Unlock()
	if l := r.lease(leaseID); l != nil && l.mailbox != nil {
		return l.mailbox.msgGate
	}
	return nil
}

// renewMessagesSeen is the lease's renewal's messages_seen, nil for a
// lease the node does not hold.
func (r *Runtime) renewMessagesSeen(leaseID string) *int64 {
	return r.leaseMessages(leaseID).MessagesSeen()
}

// renewedMessages gives the session the messages a renewal answered,
// then moves the lease's messages_seen on to the seq Mesh looked
// through.
func (r *Runtime) renewedMessages(leaseID string, resp *meshapi.RenewResponse) {
	l := r.leaseMessages(leaseID)
	if l == nil || resp == nil {
		return
	}
	for _, m := range resp.Messages {
		r.deliverMessage(leaseID, m, "the renewal")
	}
	l.through(resp.Messages, resp.MessagesThrough)
}
