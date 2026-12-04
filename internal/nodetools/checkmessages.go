package nodetools

import (
	"context"
	"encoding/json"

	"projectmesh.io/mesh-cli/internal/mcptool"
)

// A harness with no PreToolUse/PostToolUse hook to ask the node's
// message gate (internal/nodev1's messagehook.go) between tool calls —
// Codex, or any harness besides Claude Code — still reaches the same
// fast lane through an explicit tool call: check_messages. The
// mailbox's own turn still carries whatever text the gate holds, read
// by the end of the session's turn in flight at the latest
// (messages.go); this tool is only a faster, harness-agnostic way to
// read it sooner, same as the hook is for Claude Code.

// CheckMessagesTool is the check_messages node tool's name, as a
// kind's node_tools names it.
const CheckMessagesTool = "check_messages"

// CheckMessages is one lease's check_messages tool.
type CheckMessages struct {
	// Pending answers the one message waiting for the session, if any,
	// marking it delivered; false when none is pending.
	Pending func() (text string, ok bool)
}

// Tool is check_messages {} -> {"message": <text>} or {"message": null}.
func (c *CheckMessages) Tool() mcptool.Tool {
	return mcptool.Tool{
		Name: CheckMessagesTool,
		Description: "Check for a message queued for you by a person or the platform. Your harness carries no hook that " +
			"delivers one automatically between tool calls, so call this between steps to read one sooner; a message still " +
			"reaches you as a new turn by the end of what you are doing either way.",
		Schema: map[string]any{"type": "object", "properties": map[string]any{}},
		Call: func(_ context.Context, _ map[string]any) (string, error) {
			var text *string
			if c.Pending != nil {
				if t, ok := c.Pending(); ok {
					text = &t
				}
			}
			out, _ := json.Marshal(map[string]any{"message": text})
			return string(out), nil
		},
	}
}
