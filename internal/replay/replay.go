package replay

import (
	"context"
	"fmt"
	"os/exec"
	"path/filepath"
	"strings"
)

// Spec is one replayed session: the sandbox workspace to edit, the
// record's own prompt, and its whole environment — Record.Env, nothing
// added — mirroring how a live lease's SessionSpec.Env isolates a
// session (internal/nodev1/session.go): none of the node's own
// variables reach a replayed session either.
type Spec struct {
	Workspace string
	Prompt    string
	Env       []string
}

// Session is a replay's own session: given spec, it edits spec.Workspace's
// files the way a past build job's session would, on spec.Prompt alone.
// Run computes the diff from the workspace afterward; Session answers
// only whether it ran to its end.
type Session interface {
	Run(ctx context.Context, spec Spec) error
}

// Report is how a replay's own diff compared to its record's.
type Report struct {
	// Matched is whether the replay reproduced rec.Diff exactly.
	Matched bool
	// Diff is the replay's own diff — rec.Diff's own text when Matched,
	// a different one otherwise.
	Diff string
}

// Run replays rec: a fresh checkout of rec.Repo at rec.BaseSHA under
// workdir, sess run there on rec.Prompt with rec.Env as its whole
// environment, and the resulting tree's diff against rec.BaseSHA
// compared to rec.Diff.
//
// Run calls no push, hand_back or meshapi Finish/HandBack, and mints no
// relay credential: sess is given no MCP servers and no vendor token, so
// none of those tools is reachable from the replayed session, and Run
// itself calls none of them either. A replay only reports whether a
// session would do the same thing again; it is never the way a job
// itself finishes (adr-054).
func Run(ctx context.Context, workdir string, rec Record, sess Session) (Report, error) {
	ws := filepath.Join(workdir, "sandbox")
	if err := checkout(ctx, rec.Repo, rec.BaseSHA, ws); err != nil {
		return Report{}, fmt.Errorf("replay: checkout %s at %s: %w", rec.Repo, shortSHA(rec.BaseSHA), err)
	}
	spec := Spec{Workspace: ws, Prompt: rec.Prompt, Env: append([]string(nil), rec.Env...)}
	if err := sess.Run(ctx, spec); err != nil {
		return Report{}, fmt.Errorf("replay: session: %w", err)
	}
	diff, err := diffAgainst(ctx, ws, rec.BaseSHA)
	if err != nil {
		return Report{}, fmt.Errorf("replay: diff: %w", err)
	}
	return Report{Matched: diff == rec.Diff, Diff: diff}, nil
}

// checkout makes a fresh, full clone of repo at dest and checks it out
// detached at sha: no network (repo is a local path) and no credential.
func checkout(ctx context.Context, repo, sha, dest string) error {
	if _, err := git(ctx, "", "clone", "--quiet", "--no-local", repo, dest); err != nil {
		return err
	}
	_, err := git(ctx, dest, "checkout", "--quiet", "--detach", sha)
	return err
}

// diffAgainst is ws's whole diff against base — staged, unstaged and
// untracked changes alike — the same shape a job's own Record.Diff is
// taken in.
func diffAgainst(ctx context.Context, ws, base string) (string, error) {
	if _, err := git(ctx, ws, "add", "-A"); err != nil {
		return "", err
	}
	return git(ctx, ws, "diff", "--cached", base)
}

// git runs one git command in dir and answers its trimmed stdout, or an
// error naming the command and its output.
func git(ctx context.Context, dir string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return strings.TrimSpace(string(out)), nil
}

func shortSHA(sha string) string {
	if len(sha) > 12 {
		return sha[:12]
	}
	return sha
}
