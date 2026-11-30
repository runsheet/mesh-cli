package nodetools

import (
	"context"
	"fmt"
	"regexp"
	"strings"
)

// claudeTrailerLine matches a Co-Authored-By trailer naming Claude, the
// same line adr-024's prepare-commit-msg hook strips from a session's
// own commit as it is made. That hook belongs to the legacy node's
// Workspacer alone: a v1 session never runs it (no HooksDir, no
// core.hooksPath), so a commit built outside it — a bare commit-tree, a
// cherry-pick of history that already carries the trailer, or a
// --no-verify commit — can still reach the push tool with one. This is
// that second, defensive layer: it never trusts the hook ran.
var claudeTrailerLine = regexp.MustCompile(`(?im)^co-authored-by:[[:space:]]*claude.*<noreply@anthropic\.com>[[:space:]]*$`)

func hasClaudeTrailer(message string) bool {
	return claudeTrailerLine.MatchString(message)
}

// stripClaudeTrailerLines answers message with every Claude
// Co-Authored-By line removed, every other line — including a
// Signed-off-by one — kept as it was.
func stripClaudeTrailerLines(message string) string {
	lines := strings.Split(message, "\n")
	kept := make([]string, 0, len(lines))
	for _, line := range lines {
		if claudeTrailerLine.MatchString(line) {
			continue
		}
		kept = append(kept, line)
	}
	return strings.Join(kept, "\n")
}

// commitInfo is sha's own fields, read once so a rewrite can recreate
// the commit with an identical tree and authorship and only its message
// (and, for a descendant, its parent) changed.
type commitInfo struct {
	tree, parent                        string
	authorName, authorEmail, authorDate string
	commitName, commitEmail, commitDate string
	message                             string
}

// merge says whether sha was a merge commit (more than one parent): the
// push tool never rewrites a merge, since choosing which parent stays
// mainline is out of scope for a defensive strip.
func (c commitInfo) merge() bool {
	return strings.Contains(strings.TrimSpace(c.parent), " ")
}

func readCommit(ctx context.Context, workspace, sha string) (commitInfo, error) {
	out, err := git(ctx, workspace, "show", "-s",
		"--format=%T%n%P%n%an%n%ae%n%ad%n%cn%n%ce%n%cd", "--date=raw", sha)
	if err != nil {
		return commitInfo{}, err
	}
	fields := strings.SplitN(strings.TrimRight(out, "\n"), "\n", 8)
	if len(fields) != 8 {
		return commitInfo{}, fmt.Errorf("git show %s: unexpected output %q", sha, out)
	}
	message, err := git(ctx, workspace, "show", "-s", "--format=%B", sha)
	if err != nil {
		return commitInfo{}, err
	}
	return commitInfo{
		tree: fields[0], parent: fields[1],
		authorName: fields[2], authorEmail: fields[3], authorDate: fields[4],
		commitName: fields[5], commitEmail: fields[6], commitDate: fields[7],
		message: strings.TrimSuffix(message, "\n"),
	}, nil
}

// commitTree recreates c with parent and message, its tree and
// authorship untouched: a commit identical to the one read, but for the
// message a trailer was stripped from and the parent a rewritten
// ancestor replaced.
func commitTree(ctx context.Context, workspace string, c commitInfo, parent, message string) (string, error) {
	extra := []string{
		"GIT_AUTHOR_NAME=" + c.authorName,
		"GIT_AUTHOR_EMAIL=" + c.authorEmail,
		"GIT_AUTHOR_DATE=" + c.authorDate,
		"GIT_COMMITTER_NAME=" + c.commitName,
		"GIT_COMMITTER_EMAIL=" + c.commitEmail,
		"GIT_COMMITTER_DATE=" + c.commitDate,
	}
	args := []string{"commit-tree", c.tree}
	if parent != "" {
		args = append(args, "-p", parent)
	}
	cmd := gitCmd(ctx, workspace, extra, args...)
	cmd.Stdin = strings.NewReader(message)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("commit-tree %s: %s", c.tree, out)
	}
	return strings.TrimSpace(string(out)), nil
}

// remoteRefHead is ref's current head on origin — the checkout's own
// remote, through the lease's relay whether the push tool pushes via a
// sidecar Pusher or a Grant's loopback (nodev1.remoteHead reads it the
// same way for the same reason) — "" when origin has no such ref yet, or
// cannot be read.
func remoteRefHead(ctx context.Context, workspace, ref string) string {
	out, err := git(ctx, workspace, "ls-remote", "origin", ref)
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(out, "\n") {
		if f := strings.Fields(line); len(f) == 2 && f[1] == ref {
			return f[0]
		}
	}
	return ""
}

// stripClaudeTrailers rewrites the range of sha not yet on ref's remote
// (origin's current head of ref, read fresh) dropping any Claude
// Co-Authored-By trailer a commit in it carries, preserving every tree,
// author and committer exactly and every other trailer (a Signed-off-by
// line included). It answers the rewritten sha — sha itself, unchanged,
// when nothing in the range carries the trailer — and how many commits
// it rewrote.
//
// It fails open: no remote head for ref yet (a brand-new branch), a
// remote head that is not sha's own ancestor, a merge commit anywhere in
// the range, or any git error, all leave sha exactly as it was and
// answer 0 — this is a second, defensive layer behind the session's own
// commit hook (AGENTS.md, adr-024), never the push's only guard, and it
// must never fail a push that would otherwise succeed.
func (p *Push) stripClaudeTrailers(ctx context.Context, ref, sha string) (string, int) {
	old := remoteRefHead(ctx, p.Workspace, ref)
	if old == "" || old == sha {
		return sha, 0
	}
	if _, err := git(ctx, p.Workspace, "merge-base", "--is-ancestor", old, sha); err != nil {
		return sha, 0
	}
	out, err := git(ctx, p.Workspace, "rev-list", "--reverse", old+".."+sha)
	if err != nil {
		return sha, 0
	}
	commits := strings.Fields(out)
	if len(commits) == 0 {
		return sha, 0
	}
	infos := make([]commitInfo, len(commits))
	for i, c := range commits {
		info, err := readCommit(ctx, p.Workspace, c)
		if err != nil || info.merge() {
			return sha, 0
		}
		infos[i] = info
	}
	rewritten := false
	count := 0
	parent := old
	for i, info := range infos {
		if !rewritten {
			if !hasClaudeTrailer(info.message) {
				parent = commits[i]
				continue
			}
			rewritten = true
		}
		message := info.message
		if hasClaudeTrailer(message) {
			message = stripClaudeTrailerLines(message)
			count++
		}
		newSHA, err := commitTree(ctx, p.Workspace, info, parent, message)
		if err != nil {
			return sha, 0
		}
		parent = newSHA
	}
	if !rewritten {
		return sha, 0
	}
	return parent, count
}
