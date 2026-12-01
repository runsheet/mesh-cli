package nodev1

import "sync"

// sessionRefNote is the lease's own live session ref (its harness
// SessionID), captured off the session's own event stream as soon as it
// starts (SessionSpec.OnEvent fires with it on the stream's first event,
// before any tool call is possible) and read by the push tool for the
// checkpoint it posts after each push. A nil note answers "".
type sessionRefNote struct {
	mu  sync.Mutex
	ref string
}

func (n *sessionRefNote) set(ref string) {
	if n == nil || ref == "" {
		return
	}
	n.mu.Lock()
	n.ref = ref
	n.mu.Unlock()
}

func (n *sessionRefNote) get() string {
	if n == nil {
		return ""
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.ref
}
