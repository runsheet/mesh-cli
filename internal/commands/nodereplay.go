package commands

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"time"

	"github.com/spf13/cobra"

	"projectmesh.io/mesh-cli/internal/harness/session"
	"projectmesh.io/mesh-cli/internal/replay"
)

var nodeReplayCmd = &cobra.Command{
	Use:   "replay <record.json>",
	Short: "Replay a past build job's session from its record, in a fresh sandbox, and report whether it reproduces the job's diff",
	Long: `Reads a replay.Record (its repository, base commit, prompt, environment
and the diff its job produced) from the named JSON file, checks out the
repository at the record's base commit into a fresh temporary sandbox, runs
a one-shot claude session there on the record's own prompt and environment
alone, and reports whether the replay's own diff matches the record's.

The replayed session has no MCP servers, so it reaches no push, hand_back
or other node tool, and mints no relay credential: it can only edit the
sandbox's files, never finish or hand back anything (adr-054). Its
environment is the record's own, nothing added — none of this machine's
variables reach it.`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		data, err := os.ReadFile(args[0])
		if err != nil {
			return err
		}
		var rec replay.Record
		if err := json.Unmarshal(data, &rec); err != nil {
			return fmt.Errorf("%s: %w", args[0], err)
		}
		workdir, err := os.MkdirTemp("", "mesh-replay-")
		if err != nil {
			return err
		}
		defer os.RemoveAll(workdir)
		ctx, cancel := context.WithTimeout(cmd.Context(), 30*time.Minute)
		defer cancel()
		report, err := replay.Run(ctx, workdir, rec, &claudeReplaySession{})
		if err != nil {
			return err
		}
		out := cmd.OutOrStdout()
		if report.Matched {
			fmt.Fprintln(out, "matched: the replay reproduced the job's own diff")
			return nil
		}
		fmt.Fprintf(out, "diverged: the replay's diff differs from the job's record:\n%s\n", report.Diff)
		return nil
	},
}

// claudeReplaySession runs one `claude -p` session on a replay's own
// spec alone: its prompt and its whole environment, no MCP servers (so
// no push, hand_back or any other node tool is reachable) and no resume
// — a fresh session every replay.
type claudeReplaySession struct{}

func (c *claudeReplaySession) Run(ctx context.Context, spec replay.Spec) error {
	s, err := session.Start(ctx, session.Options{Dir: spec.Workspace, Env: spec.Env}, spec.Prompt)
	if err != nil {
		return fmt.Errorf("claude: %w", err)
	}
	s.CloseInput()
	res, err := s.Wait()
	if err != nil {
		return fmt.Errorf("claude: %w", err)
	}
	if !res.Success {
		return fmt.Errorf("claude: the session ended with an error: %s", res.Text)
	}
	return nil
}

func init() {
	nodeCmd.AddCommand(nodeReplayCmd)
}
