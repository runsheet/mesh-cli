package nodev1

import (
	"context"
	"fmt"
	"net/url"
	"os/exec"
	"slices"
	"strings"

	"projectmesh.io/mesh-cli/internal/githarden"
	"projectmesh.io/mesh-cli/internal/gitrelay"
	"projectmesh.io/mesh-cli/internal/meshapi"
	"projectmesh.io/mesh-cli/internal/resources"
)

// gitEnvUnset are the variables that could hand git or a session a
// credential of the node's own: none reaches a lease's git or session.
var gitEnvUnset = []string{"GIT_ASKPASS", "SSH_ASKPASS", "GH_TOKEN", "GITHUB_TOKEN", "GIT_CONFIG_PARAMETERS"}

// leaseGit is one git command in dir, a lease's checkout, hardened
// (internal/githarden): its environment is the node's without any
// credential of the node's or system and global config, and no hook,
// fsmonitor, filter, driver or credential helper the checkout's config
// names runs as the node — a parked thread's or retried lease's
// checkout is one a session wrote to.
func leaseGit(ctx context.Context, dir string, args ...string) *exec.Cmd {
	return githarden.Command(ctx, dir, nil, args...)
}

// leaseGitRun runs one leaseGit command in dir and answers its output,
// or an error with its last lines: the git checkout and resumePushed run.
func leaseGitRun(ctx context.Context) func(dir string, args ...string) (string, error) {
	return func(dir string, args ...string) (string, error) {
		out, err := leaseGit(ctx, dir, args...).CombinedOutput()
		if err != nil {
			return "", fmt.Errorf("git %s: %v: %s", args[0], err, strings.TrimSpace(lastLines(string(out), 5)))
		}
		return strings.TrimSpace(string(out)), nil
	}
}

// policyOf is the relay policy of the brief's git: its vendor and base,
// its repository, read or write, the refs a push may touch, each
// fast-forward-only unless the brief's rule says false, and its
// read_repos, which the relay serves read-only on read tokens of their
// own. Only a write policy names push rules, and only a write policy
// has its relay mint a write token, and only for its own repository
// (MintSource with the policy's access).
func policyOf(g *meshapi.Git) gitrelay.Policy {
	p := gitrelay.Policy{Repo: g.Repo, Access: gitrelay.Read, Vendor: g.Vendor, Base: baseOf(g),
		ReadRepos: slices.Clone(g.ReadRepos)}
	if g.Access == string(gitrelay.Write) {
		p.Access = gitrelay.Write
		for _, r := range g.Push {
			ff := r.FastForwardOnly == nil || *r.FastForwardOnly
			p.Push = append(p.Push, gitrelay.RefRule{Ref: r.Ref, CreateOnly: r.CreateOnly, FastForwardOnly: ff})
		}
	}
	return p
}

// sourceRequest is the mint of the brief's git token: the vendor and
// base_url exactly as the brief's git has them — Latchkey compares them
// with the job's git as Mesh answers it — (none for GitHub at its own
// origin), the repository, and the policy's access.
func sourceRequest(g *meshapi.Git, p gitrelay.Policy) SourceRequest {
	return sourceRequestFor(g, g.Repo, p.Access)
}

// sourceRequestFor is the mint of a token for repo at access on the
// brief's git's vendor and base: the relay's Mint, for the job's own
// repository or one of its read_repos (always at read, which Latchkey
// allows for a read repo and nothing more).
func sourceRequestFor(g *meshapi.Git, repo string, access gitrelay.Access) SourceRequest {
	return SourceRequest{Vendor: g.Vendor, BaseURL: g.BaseURL, Repository: repo, Access: string(access)}
}

// baseOf is the git origin the brief's git names, which the checkout
// dials (mesh-specs gap 29, amended in #202): https://<host> when it
// names the host, else the origin of its base_url — the code host's API
// root (https://gitlab.acme.test/api/v4) is not where git is served, so
// its path is dropped and a public vendor's API host is its git host
// (gitrelay.GitHostOf) —
// else "" for the vendor's own (gitrelay.Vendor.Origin).
func baseOf(g *meshapi.Git) string {
	if h := strings.TrimSpace(g.Host); h != "" {
		return "https://" + strings.TrimRight(h, "/")
	}
	if b := strings.TrimSpace(g.BaseURL); b != "" {
		return gitOrigin(b)
	}
	return ""
}

// gitOrigin is the git origin of a code host's API root: its scheme and
// host, a public vendor's API host read as its git host
// (gitrelay.GitHostOf). A base_url that is no URL is answered as it is,
// for the relay to refuse (gitrelay.upstreamOf).
func gitOrigin(base string) string {
	u, err := url.Parse(base)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return base
	}
	return u.Scheme + "://" + gitrelay.GitHostOf(u.Host)
}

// gitHost is the host the brief's git reaches: its origin's, the
// vendor's own when it names none.
func gitHost(g *meshapi.Git) string {
	origin := baseOf(g)
	if origin == "" {
		v, err := gitrelay.VendorNamed(g.Vendor)
		if err != nil {
			return ""
		}
		origin = v.Origin()
	}
	u, err := url.Parse(origin)
	if err != nil {
		return ""
	}
	return u.Hostname()
}

// resumePoint is where a retried lease's checkout starts instead of the
// base: a ref an earlier lease of the job pushed, and its commit. LeaseN
// is the lease that pushed it, 0 when only push_to says so. FromCheckpoint
// says it came from the brief's own checkpoint (resumeCheckpoint) rather
// than its pushed history (resumePushed): only then may the session
// itself resume too, since only the checkpoint carries a session ref
// and the harness it ran on.
type resumePoint struct {
	Ref            string
	SHA            string
	LeaseN         int
	FromCheckpoint bool
}

// checkout clones the lease's repository through its grant into
// workspace and checks out the brief's base — or, for a retried write
// lease, what an earlier lease of the job pushed (resumePushed), which it
// answers: origin is the relay's capability URL, and no credential
// helper, askpass or token is in the checkout's config or git's
// environment. With mirrors, the tenant's mirror of the repository is
// first brought up to date through the same grant and the clone borrows
// its objects, then copies them (--dissociate), so the checkout never
// depends on the mirror; a mirror that cannot be synced is skipped and
// logged. A mirror that syncs clean but still fails the clone — the
// fetch tolerates damage a --reference clone does not — is named in the
// log with the clone's error, set aside (resources.Mirrors.SetAside) so
// the next lease builds a fresh one, and the clone is retried without it
// (goal a-bad-mirror-never-stops-a-checkout). An un-pinned base_ref of
// literal "main" — Mesh's own guess when it does not know the item's
// real base — is never fetched blind (guessedMain, below): the clone's
// own HEAD, whatever branch that is, already stands.
func checkout(ctx context.Context, grant *gitrelay.Grant, b *meshapi.Brief, workspace string, mirrors *resources.Mirrors, logf func(string, ...any)) (*resumePoint, error) {
	git := leaseGitRun(ctx)
	origin := grant.Base() + b.Git.Repo + ".git"
	clone := []string{"clone", "-q"}
	var mirrorKey resources.MirrorKey
	var mirrorDir string
	usingMirror := false
	if mirrors != nil {
		pol := grant.Policy()
		mirrorKey = resources.MirrorKey{Tenant: b.Tenant, Vendor: pol.Vendor, Base: pol.Base, Repo: b.Git.Repo}
		if dir, err := mirrors.Sync(ctx, mirrorKey, origin); err != nil {
			logf("nodev1: lease %s: the mirror of %s is not used: %v", b.LeaseID, b.Git.Repo, err)
		} else {
			mirrorDir = dir
			usingMirror = true
			clone = append(clone, "--reference", dir, "--dissociate")
		}
	}
	if _, err := git(workspace, append(clone, origin, ".")...); err != nil {
		if !usingMirror {
			return nil, err
		}
		logf("nodev1: lease %s: the mirror of %s at %s broke the clone: %v", b.LeaseID, b.Git.Repo, mirrorDir, err)
		if _, asideErr := mirrors.SetAside(mirrorKey); asideErr != nil {
			logf("nodev1: lease %s: setting aside the mirror of %s at %s: %v", b.LeaseID, b.Git.Repo, mirrorDir, asideErr)
		}
		plain := []string{"clone", "-q", origin, "."}
		if _, err := git(workspace, plain...); err != nil {
			return nil, err
		}
	}
	if b.Code == nil {
		return nil, nil
	}
	// A replacement build whose brief carries a checkpoint moves onto it
	// before the base is ever fetched or checked out, so it starts
	// exactly where its own job's last session left it, not at the base
	// (goal a-build-session-checkpoints-after-each-push-and-carries-its-generation,
	// item 2). A checkpoint whose work_ref the host no longer has falls
	// through to the base and resumePushed below, same as a brief with
	// no checkpoint at all.
	if at, err := resumeCheckpoint(git, b, workspace, logf); err != nil {
		return nil, err
	} else if at != nil {
		return at, nil
	}
	// guessedMain is Mesh naming "main" as the item's base when it does
	// not actually know one -- the same guess resolve.go's and baseOf's
	// BaseRef once made before goal
	// a-job-checks-out-the-repos-default-branch-never-a-hard-coded-main
	// stopped them making it. With no base_sha pinning it, that literal
	// name is never fetched blind: the clone already checked out
	// origin's own HEAD, whatever branch that is, and an un-pinned
	// "main" that isn't really there would cost a fetch this checkout
	// does not need and the job a refusal (refGoneError, below) it does
	// not deserve.
	guessedMain := b.Code.BaseRef == "main" && b.Code.BaseSHA == ""
	if ref := b.Code.BaseRef; ref != "" && !guessedMain {
		if _, err := git(workspace, "fetch", "-q", "origin", ref); err != nil {
			if refGone(git, workspace, ref, err) {
				return nil, &refGoneError{repo: b.Git.Repo, ref: ref, err: err}
			}
			return nil, err
		}
	}
	target := b.Code.BaseSHA
	switch {
	case target != "":
		// The clone's default refspecs name only refs/heads/* and tags, so
		// a base reachable only through an out-of-band ref -- a changeset
		// pin, refs/runsheet/changesets/<id> -- was never transferred, and
		// --dissociate copies only what the clone fetched: the mirror's
		// own copy (resources.Mirrors.Sync) does not reach the workspace
		// either. The SHA is the tip of its pin ref on origin, so a fetch
		// naming it directly is answered without the ref's name.
		if _, err := git(workspace, "fetch", "-q", "origin", target); err != nil {
			return nil, err
		}
	case b.Code.BaseRef != "" && !guessedMain:
		target = "FETCH_HEAD"
	}
	if target != "" {
		if _, err := git(workspace, "checkout", "-q", "--detach", target); err != nil {
			return nil, err
		}
	}
	return resumePushed(git, b, workspace, logf)
}

// refGoneError is a checkout whose base ref the code host no longer has
// (refGone): the branch was never pushed, or was deleted while the job
// was queued. Its text is the fetch's own, so a kind that still hands it
// back cannot_run says exactly what it said before; reason is what a
// validation that ends no_longer_needed on it says instead (lease.go,
// ADR-052 amendment 2026-11-16).
type refGoneError struct {
	repo, ref string
	err       error
}

func (e *refGoneError) Error() string { return e.err.Error() }
func (e *refGoneError) Unwrap() error { return e.err }

// reason is the no_longer_needed end's words for the gone ref.
func (e *refGoneError) reason() string {
	return fmt.Sprintf("%s %s is gone from the code host, so there is nothing left to validate: the job was to check out that ref", e.repo, e.ref)
}

// refGone says whether fetchErr, the base ref's fetch failing, is the
// code host having no such ref, and not anything else that fails a
// fetch: git said it could not find the remote ref, and a fresh
// ls-remote through the same origin answers, names the repository's
// HEAD — so the ref advertisement works and is not an empty answer from
// a relay or a code host that is not answering — and names no ref
// matching ref. A read that fails, or that finds the ref after all (it
// was pushed since the fetch), is not gone: the fetch's error stands.
func refGone(git func(string, ...string) (string, error), workspace, ref string, fetchErr error) bool {
	if fetchErr == nil || !strings.Contains(fetchErr.Error(), "couldn't find remote ref") {
		return false
	}
	out, err := git(workspace, "ls-remote", "origin", "HEAD", ref)
	if err != nil {
		return false
	}
	head := false
	for _, line := range strings.Split(out, "\n") {
		f := strings.Fields(line)
		if len(f) != 2 {
			continue
		}
		switch {
		case f[1] == "HEAD":
			head = true
		case f[1] == ref || strings.HasSuffix(f[1], "/"+ref):
			return false // there after all
		}
	}
	return head
}

// resumeCheckpoint moves a retried write lease's checkout onto the
// brief's own checkpoint — its job's newest known head, as an earlier
// lease's push left it (nodetools.Push, meshapi.CheckpointRequest) —
// without ever fetching or checking out the base first: it answers nil,
// nil for a read lease, a brief with no checkpoint, or one whose
// work_ref the code host no longer has (the branch was deleted, or
// never reached the vendor), so the caller falls back to the base and
// resumePushed exactly as it would with no checkpoint at all.
func resumeCheckpoint(git func(string, ...string) (string, error), b *meshapi.Brief, workspace string, logf func(string, ...any)) (*resumePoint, error) {
	cp := b.Checkpoint
	if cp == nil || cp.WorkRef == "" {
		return nil, nil
	}
	if b.Git == nil || b.Git.Access != string(gitrelay.Write) {
		return nil, nil
	}
	ref := fullRef(cp.WorkRef)
	if _, err := git(workspace, "fetch", "-q", "origin", ref); err != nil {
		logf("nodev1: lease %s: the checkpoint's %s is gone: the session starts fresh", b.LeaseID, ref)
		return nil, nil
	}
	if _, err := git(workspace, "checkout", "-q", "--detach", "FETCH_HEAD"); err != nil {
		return nil, err
	}
	sha, err := git(workspace, "rev-parse", "HEAD")
	if err != nil {
		return nil, err
	}
	return &resumePoint{Ref: ref, SHA: sha, FromCheckpoint: true}, nil
}

// resumePushed moves a retried write lease's checkout onto what an
// earlier lease of its job pushed, when that is on top of the base, and
// answers where it moved to. A lease that pushed and then ended without
// finishing leaves its push at the vendor, and a run from the base again
// could only push a non-fast-forward the relay refuses.
//
// The brief's pushed (Mesh's record of the earlier leases' ok pushes,
// from their relays' AccessRecords) names the refs, the most recent
// last: the checkout starts from that ref as the vendor holds it now, so
// a ref that moved on since still gives a fast-forward. A brief from a
// Mesh that names no pushed falls back to the job's push_to (#1678). The
// first lease, a read lease, and a push that is not on top of the base
// keep the base.
func resumePushed(git func(string, ...string) (string, error), b *meshapi.Brief, workspace string, logf func(string, ...any)) (*resumePoint, error) {
	if b.Git == nil || b.Git.Access != string(gitrelay.Write) {
		return nil, nil
	}
	var at resumePoint
	switch {
	case len(b.Pushed) > 0:
		p := b.Pushed[len(b.Pushed)-1]
		at = resumePoint{Ref: p.Ref, SHA: p.SHA, LeaseN: p.LeaseN}
	case b.LeaseN > 1 && b.Code.PushTo != "":
		at = resumePoint{Ref: b.Code.PushTo}
	default:
		return nil, nil
	}
	if !strings.HasPrefix(at.Ref, "refs/") {
		at.Ref = "refs/heads/" + at.Ref
	}
	if _, err := git(workspace, "fetch", "-q", "origin", at.Ref); err != nil {
		if at.LeaseN > 0 {
			logf("nodev1: lease %s: %s, which lease %d pushed, is gone: the session starts from the base", b.LeaseID, at.Ref, at.LeaseN)
		}
		return nil, nil // nothing is there now
	}
	if _, err := git(workspace, "merge-base", "--is-ancestor", "HEAD", "FETCH_HEAD"); err != nil {
		logf("nodev1: lease %s: %s is not on top of the base: the session starts from the base", b.LeaseID, at.Ref)
		return nil, nil
	}
	if _, err := git(workspace, "checkout", "-q", "--detach", "FETCH_HEAD"); err != nil {
		return nil, err
	}
	sha, err := git(workspace, "rev-parse", "HEAD")
	if err != nil {
		return nil, err
	}
	at.SHA = sha
	return &at, nil
}

// fullRef is a brief's ref as git names it: a bare branch name is
// refs/heads/<name>.
func fullRef(ref string) string {
	ref = strings.TrimSpace(ref)
	if ref == "" || strings.HasPrefix(ref, "refs/") {
		return ref
	}
	return "refs/heads/" + ref
}

// pushHead is where the job found its push_to, the one ref a leased push
// may replace (gitrelay/lease.go; mesh-specs gaps, 35): the commit the
// latest of the job's earlier pushes left there (the brief's pushed),
// else the brief's own commit for it — its base when base_ref is
// push_to, or an apply's — else what the vendor holds there as the
// lease's checkout finds it, the zero id when nothing is. ref is "" for
// a brief with no push_to, or a read job's.
func pushHead(git func(string, ...string) (string, error), b *meshapi.Brief, workspace string) (ref, sha string, err error) {
	if b.Code == nil || b.Git == nil || b.Git.Access != string(gitrelay.Write) {
		return "", "", nil
	}
	ref = fullRef(b.Code.PushTo)
	if ref == "" {
		return "", "", nil
	}
	for i := len(b.Pushed) - 1; i >= 0; i-- {
		if fullRef(b.Pushed[i].Ref) == ref && b.Pushed[i].SHA != "" {
			return ref, b.Pushed[i].SHA, nil
		}
	}
	if fullRef(b.Code.BaseRef) == ref && b.Code.BaseSHA != "" {
		return ref, b.Code.BaseSHA, nil
	}
	for _, a := range b.Code.Apply {
		if fullRef(a.Ref) == ref && a.SHA != "" {
			return ref, a.SHA, nil
		}
	}
	out, err := git(workspace, "ls-remote", "origin", ref)
	if err != nil {
		return "", "", err
	}
	for _, line := range strings.Split(out, "\n") {
		if f := strings.Fields(line); len(f) == 2 && f[1] == ref {
			return ref, f[0], nil
		}
	}
	return ref, gitrelay.ZeroID, nil
}
