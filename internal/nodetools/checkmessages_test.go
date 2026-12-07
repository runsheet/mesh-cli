package nodetools

import (
	"context"
	"encoding/json"
	"testing"
)

// check_messages answers the one pending message, once, and {"message":
// null} once there is none or Pending is nil (a lease whose gate could
// not open).
func TestCheckMessagesAnswersThePendingMessage(t *testing.T) {
	calls := 0
	c := &CheckMessages{Pending: func() (string, bool) {
		calls++
		if calls == 1 {
			return "read the brief again", true
		}
		return "", false
	}}
	tool := c.Tool()
	if tool.Name != CheckMessagesTool {
		t.Fatalf("tool name %q, want %q", tool.Name, CheckMessagesTool)
	}

	text, err := tool.Call(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := json.Unmarshal([]byte(text), &got); err != nil {
		t.Fatalf("answer %q: %v", text, err)
	}
	if got["message"] != "read the brief again" {
		t.Fatalf("answer %q", text)
	}

	text, err = tool.Call(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(text), &got); err != nil {
		t.Fatalf("answer %q: %v", text, err)
	}
	if got["message"] != nil {
		t.Fatalf("a second call with nothing pending: %q", text)
	}
}

// A lease whose gate could not open wires check_messages with no
// Pending func at all; the tool still answers nothing pending rather
// than panicking.
func TestCheckMessagesWithNoPendingFunc(t *testing.T) {
	c := &CheckMessages{}
	text, err := c.Tool().Call(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := json.Unmarshal([]byte(text), &got); err != nil {
		t.Fatalf("answer %q: %v", text, err)
	}
	if got["message"] != nil {
		t.Fatalf("answer %q", text)
	}
}
