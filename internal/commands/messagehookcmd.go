package commands

import (
	"errors"
	"fmt"
	"os"

	"github.com/spf13/cobra"

	"projectmesh.io/mesh-cli/internal/nodev1"
)

var messageHookSocket string

// messageHookCmd is a v1 session's Claude Code PreToolUse and
// PostToolUse hook (the message gate, messagehook.go, modeled on the
// Stop hook above): it asks the lease's message gate, on the socket the
// node named, for a message queued mid turn, and prints the gate's
// answer for claude to read. Anything that goes wrong prints nothing:
// the tool call runs, or its result stands, unchanged, and the
// mailbox's own turn still carries the message by the end of the
// session's turn in flight.
var messageHookCmd = &cobra.Command{
	Use:          nodev1.MessageHookCommand + " --socket <path>",
	Short:        "A v1 session's PreToolUse/PostToolUse hook: hand it a message queued mid turn",
	Hidden:       true,
	Args:         cobra.NoArgs,
	SilenceUsage: true,
	RunE: func(cmd *cobra.Command, args []string) error {
		if messageHookSocket == "" {
			return errors.New(nodev1.MessageHookCommand + ": --socket is required")
		}
		if err := nodev1.RunMessageHook(cmd.Context(), messageHookSocket, os.Stdin, cmd.OutOrStdout()); err != nil {
			fmt.Fprintf(cmd.ErrOrStderr(), "%s: %v\n", nodev1.MessageHookCommand, err)
		}
		return nil
	},
}

func init() {
	messageHookCmd.Flags().StringVar(&messageHookSocket, "socket", "", "the lease's message gate socket")
	rootCmd.AddCommand(messageHookCmd)
}
