package nodev1

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"projectmesh.io/mesh-cli/internal/gitrelay"
	"projectmesh.io/mesh-cli/internal/meshapi"
)

// alsoCheckoutRepos are the repositories a brief's git names under
// also_checkout, nil for a brief with none or no git at all.
func alsoCheckoutRepos(b *meshapi.Brief) []meshapi.AlsoCheckout {
	if b.Git == nil {
		return nil
	}
	return b.Git.AlsoCheckout
}

// alsoCheckoutResult is one also_checkout entry's own fetch: the
// repository, the sha it landed the sibling directory on, that
// directory, and the env var naming it to every suite run.
type alsoCheckoutResult struct {
	Repo, SHA, Dir, EnvVar string
}

// shortRepoName is a repository's own name, the part of it after its
// last slash: "runsheet/runsheet" is "runsheet".
func shortRepoName(repo string) string {
	if i := strings.LastIndex(repo, "/"); i >= 0 {
		return repo[i+1:]
	}
	return repo
}

// envWord upper-cases s and turns every byte that is not a letter or
// digit into an underscore, so a repository's own name is always a
// well-formed word of an environment variable's name.
func envWord(s string) string {
	var out strings.Builder
	for _, r := range strings.ToUpper(s) {
		if r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' {
			out.WriteRune(r)
		} else {
			out.WriteByte('_')
		}
	}
	return out.String()
}

// alsoCheckoutEnvVar is the env var an also_checkout entry's sibling
// directory is named by in every suite run: <PRODUCT>_ALSO_<REPO>_DIR,
// e.g. RUNSHEET_ALSO_RUNSHEET_DIR for runsheet's own "runsheet/runsheet"
// also_checkout of a runsheet product job.
func alsoCheckoutEnvVar(product, repo string) string {
	return envWord(product) + "_ALSO_" + envWord(shortRepoName(repo)) + "_DIR"
}

// alsoCheckoutDir is the sibling directory, beside the lease's own
// workspace (never inside it), that an also_checkout entry's fetch
// lands in.
func alsoCheckoutDir(leaseDir, repo string) string {
	return filepath.Join(leaseDir, "also", shortRepoName(repo))
}

// fetchAlsoCheckout fetches every also_checkout entry the brief names,
// each read-only through grant, into its own sibling directory of the
// lease's workspace (leaseDir/also/<repo>, never the workspace itself):
// a shallow fetch of its own pinned sha alone, checked out detached, on
// leaseGit's hardened git — the same the job's own checkout runs on, so
// the sibling directory is left with no credential helper, askpass or
// token of its own, only the relay's capability URL as its origin
// (ADR-046). A repository the brief does not also carry in
// policy.ReadRepos is refused by the relay itself before this ever
// dials it (lease.go).
func fetchAlsoCheckout(ctx context.Context, grant *gitrelay.Grant, b *meshapi.Brief, leaseDir string, logf func(string, ...any)) ([]alsoCheckoutResult, error) {
	entries := alsoCheckoutRepos(b)
	if len(entries) == 0 {
		return nil, nil
	}
	git := leaseGitRun(ctx)
	results := make([]alsoCheckoutResult, 0, len(entries))
	for _, ac := range entries {
		dir := alsoCheckoutDir(leaseDir, ac.Repo)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return nil, fmt.Errorf("also_checkout %s: %w", ac.Repo, err)
		}
		origin := grant.Base() + ac.Repo + ".git"
		if _, err := git(dir, "init", "-q", "."); err != nil {
			return nil, fmt.Errorf("also_checkout %s: %w", ac.Repo, err)
		}
		if _, err := git(dir, "remote", "add", "origin", origin); err != nil {
			return nil, fmt.Errorf("also_checkout %s: %w", ac.Repo, err)
		}
		if _, err := git(dir, "fetch", "-q", "--depth", "1", "origin", ac.SHA); err != nil {
			return nil, fmt.Errorf("also_checkout %s: fetching %s: %w", ac.Repo, ac.SHA, err)
		}
		if _, err := git(dir, "checkout", "-q", "--detach", "FETCH_HEAD"); err != nil {
			return nil, fmt.Errorf("also_checkout %s: %w", ac.Repo, err)
		}
		sha, err := git(dir, "rev-parse", "HEAD")
		if err != nil {
			return nil, fmt.Errorf("also_checkout %s: %w", ac.Repo, err)
		}
		logf("nodev1: lease %s: also_checkout %s at %s into %s", b.LeaseID, ac.Repo, sha, dir)
		results = append(results, alsoCheckoutResult{Repo: ac.Repo, SHA: sha, Dir: dir, EnvVar: alsoCheckoutEnvVar(b.Product, ac.Repo)})
	}
	return results, nil
}

// alsoCheckoutEnv is every also_checkout entry's own env var, added to
// every suite run (nodetools.RunSuite.Env): <PRODUCT>_ALSO_<REPO>_DIR=<dir>.
// It names the sibling directory alone (alsoCheckoutDir), never a sha,
// so it is the same whether this lease just fetched it (fetchAlsoCheckout)
// or an earlier process did before a self-update handed the lease on
// (adopt.go), which never fetches again.
func alsoCheckoutEnv(b *meshapi.Brief, leaseDir string) []string {
	entries := alsoCheckoutRepos(b)
	if len(entries) == 0 {
		return nil
	}
	env := make([]string, 0, len(entries))
	for _, ac := range entries {
		env = append(env, alsoCheckoutEnvVar(b.Product, ac.Repo)+"="+alsoCheckoutDir(leaseDir, ac.Repo))
	}
	return env
}

// alsoCheckoutDirs is every also_checkout entry's own sibling directory
// (alsoCheckoutDir) alone, with no env var attached: what a sandboxed
// suite step mounts read-only beside its workspace (podsuites.go), so
// the env var alsoCheckoutEnv already carries into that step's own
// environment resolves inside its container exactly as it does on the
// host. Nil for a brief with no also_checkout, same as alsoCheckoutEnv.
func alsoCheckoutDirs(b *meshapi.Brief, leaseDir string) []string {
	entries := alsoCheckoutRepos(b)
	if len(entries) == 0 {
		return nil
	}
	dirs := make([]string, 0, len(entries))
	for _, ac := range entries {
		dirs = append(dirs, alsoCheckoutDir(leaseDir, ac.Repo))
	}
	return dirs
}

// alsoCheckoutAccess is one also_checkout entry's own AccessRecord: a
// plain fetch's relay Event carries no ref or sha (only a push's does),
// so the sha this landed the sibling directory on is recorded
// explicitly, the evidence a validate job's finish names (the Mesh v1
// node API's AccessRecord).
func alsoCheckoutAccess(res alsoCheckoutResult) meshapi.AccessRecord {
	return meshapi.AccessRecord{Kind: "git", Repo: res.Repo, Service: "also_checkout", Refs: []string{res.SHA}, Outcome: "ok", At: time.Now().UTC()}
}
