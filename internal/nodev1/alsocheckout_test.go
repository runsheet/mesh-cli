package nodev1

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"projectmesh.io/mesh-cli/internal/meshapi"
	"projectmesh.io/mesh-cli/internal/nodetools"
)

// A validate lease whose brief names also_checkout: the node fetches
// the partner repository's pinned sha into a sibling directory, beside
// the job's own workspace, through the relay on a token scoped to that
// repository alone, and names the directory to every suite run by its
// own env var. This is the no-session machine-validate path
// (validatelease.go) so the suite that reads the sibling directory runs
// with no model in the loop.
func TestAValidateLeaseFetchesAlsoCheckoutIntoASiblingDirReadOnly(t *testing.T) {
	sess := &stubSession{result: SessionResult{SessionID: "sess-unused"}}
	g := newRig(t, sess)
	g.rt.HostSuites = true

	lib := g.github.addRepo(t, "acme/lib")
	scratch := t.TempDir()
	cmd := "OUT=" + scratch +
		"; cp $CONFORM_ALSO_LIB_DIR/README.md $OUT/readme.txt" +
		"; git -C $CONFORM_ALSO_LIB_DIR config --get remote.origin.url > $OUT/origin.txt" +
		"; git -C $CONFORM_ALSO_LIB_DIR config --list > $OUT/gitconfig.txt" +
		"; env > $OUT/env.txt" +
		// the push probe runs while the lease, and its grant, are still
		// live: the capability answers 404 the moment the lease ends
		// (release.go), so a push attempt made after run() returns would
		// prove nothing about the policy's own refusal.
		"; git -C $CONFORM_ALSO_LIB_DIR push origin HEAD:refs/heads/mesh-probe > $OUT/push.txt 2>&1" +
		"; echo exit:$? >> $OUT/push.txt"
	cfg := "suites:\n  - name: a\n    kind: lint\n    command: \"" + cmd + "\"\n"
	newHead := seedOnBranch(t, g.github.bare, g.github.head, map[string]string{".runsheet/validate.yml": cfg}, "main")

	job := g.offer(t, func(b *meshapi.Brief) {
		b.Kind = "conform/validate"
		b.Subject = meshapi.Subject{Type: "candidate", ID: "batch-1"}
		b.NodeTools = []string{nodetools.RunSuiteTool, "progress", "hand_back"}
		b.Code.BaseSHA = newHead
		b.Git.AlsoCheckout = []meshapi.AlsoCheckout{{Repo: "acme/lib", SHA: lib}}
	})
	if err := run(t, g, context.Background()); err != nil {
		t.Fatal(err)
	}
	lease := g.fake.LeaseOf(job)
	if g.fake.Ended(lease) != "finish" {
		t.Fatalf("lease %s ended %q; hand-backs %+v; fails %+v", lease, g.fake.Ended(lease), g.fake.Calls("hand-back"), g.fake.Calls("fail"))
	}

	// check 1: the sibling directory held the pinned sha, named by its
	// own env var to the suite, and the fetched sha is in the job's
	// recorded evidence.
	readme, err := os.ReadFile(filepath.Join(scratch, "readme.txt"))
	if err != nil || string(readme) != "the partner\n" {
		t.Fatalf("the sibling dir's README: %v %q", err, readme)
	}
	var records []meshapi.AccessRecord
	for _, c := range g.fake.Calls("access") {
		var a meshapi.AccessRequest
		if json.Unmarshal(c.Body, &a) == nil {
			records = append(records, a.Records...)
		}
	}
	var sawEvidence bool
	for _, rec := range records {
		if rec.Repo == "acme/lib" && len(rec.Refs) > 0 && rec.Refs[0] == lib {
			sawEvidence = true
		}
	}
	if !sawEvidence {
		t.Fatalf("the access records carry no also_checkout sha for acme/lib: %+v", records)
	}

	// check 3: the sibling dir's own git config, and the suite's own
	// process environment, name no credential helper, askpass, or token
	// of the job's own repo or the landing credential — only the relay's
	// capability URL and the sibling dir's path.
	origin, err := os.ReadFile(filepath.Join(scratch, "origin.txt"))
	if err != nil {
		t.Fatal(err)
	}
	originURL := strings.TrimSpace(string(origin))
	if !strings.HasPrefix(originURL, "http://127.0.0.1:") || !strings.Contains(originURL, "/j/") || !strings.Contains(originURL, "acme/lib") {
		t.Fatalf("the sibling dir's origin is %q, not the relay's capability for acme/lib", originURL)
	}
	gitConfig, err := os.ReadFile(filepath.Join(scratch, "gitconfig.txt"))
	if err != nil {
		t.Fatal(err)
	}
	minted, _, lkFailures := g.latchkey.snapshot()
	if len(lkFailures) > 0 {
		t.Fatalf("Latchkey refused: %v", lkFailures)
	}
	for _, secret := range append(append([]string(nil), minted...), "helper", "askpass", "lksr_", "mst_", "ghs_") {
		if strings.Contains(strings.ToLower(string(gitConfig)), strings.ToLower(secret)) {
			t.Fatalf("the sibling dir's git config names %q:\n%s", secret, gitConfig)
		}
	}
	env, err := os.ReadFile(filepath.Join(scratch, "env.txt"))
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range append(append([]string(nil), minted...), "lksr_", "mst_", "ghs_", "GIT_ASKPASS=") {
		if strings.Contains(string(env), secret) {
			t.Fatalf("the suite's environment carries %q:\n%s", secret, env)
		}
	}
	if !strings.Contains(string(env), "CONFORM_ALSO_LIB_DIR=") {
		t.Fatalf("the suite's environment does not name the sibling dir:\n%s", env)
	}

	// check 2: the also_checkout token differs from the job's own, and a
	// write to the also_checkout repository is refused.
	g.latchkey.mu.Lock()
	mints := slices.Clone(g.latchkey.mints)
	g.latchkey.mu.Unlock()
	var libMints []SourceRequest
	for _, m := range mints {
		if m.Repository == "acme/lib" {
			libMints = append(libMints, m)
		}
	}
	if len(libMints) != 1 || libMints[0].Access != "read" {
		t.Fatalf("mints %+v, want exactly one read token for acme/lib", mints)
	}
	libAuths := g.github.authsForRepo("acme/lib")
	fixtureAuths := g.github.authsForRepo("acme/fixture")
	if len(libAuths) == 0 {
		t.Fatal("the fake git host saw no request for acme/lib")
	}
	for _, a := range libAuths {
		if slices.Contains(fixtureAuths, a) {
			t.Fatalf("acme/lib's fetch reused the job's own token %q", a)
		}
	}
	push, err := os.ReadFile(filepath.Join(scratch, "push.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(push), "exit:0") || !strings.Contains(string(push), "403") {
		t.Fatalf("the push with the also_checkout token was not refused:\n%s", push)
	}
}

// A validate lease whose brief's also_checkout names a sha the partner
// repository does not have: the fetch fails before anything of the
// lease's own suites is ever opened, and the lease is handed back
// cannot_run, naming the repository and the missing sha, never run to a
// session or a suite.
func TestAnAlsoCheckoutShaThatCannotBeFetchedFailsCannotRunBeforeAnySuite(t *testing.T) {
	sess := &stubSession{result: SessionResult{SessionID: "sess-unused"}}
	g := newRig(t, sess)
	g.rt.HostSuites = true

	g.github.addRepo(t, "acme/lib")
	missing := "deadbeefdeadbeefdeadbeefdeadbeefdeadbeef"
	cfg := "suites:\n  - name: a\n    kind: lint\n    command: \"true\"\n"
	newHead := seedOnBranch(t, g.github.bare, g.github.head, map[string]string{".runsheet/validate.yml": cfg}, "main")

	job := g.offer(t, func(b *meshapi.Brief) {
		b.Kind = "conform/validate"
		b.Subject = meshapi.Subject{Type: "candidate", ID: "batch-1"}
		b.NodeTools = []string{nodetools.RunSuiteTool, "progress", "hand_back"}
		b.Code.BaseSHA = newHead
		b.Git.AlsoCheckout = []meshapi.AlsoCheckout{{Repo: "acme/lib", SHA: missing}}
	})
	if err := run(t, g, context.Background()); err != nil {
		t.Fatal(err)
	}
	lease := g.fake.LeaseOf(job)
	if g.fake.Ended(lease) != "hand-back" {
		t.Fatalf("lease %s ended %q; finishes %+v, fails %+v", lease, g.fake.Ended(lease), g.fake.Calls("finish"), g.fake.Calls("fail"))
	}
	calls := g.fake.Calls("hand-back")
	if len(calls) != 1 {
		t.Fatalf("hand-backs %+v", calls)
	}
	var hb meshapi.HandBackRequest
	if err := json.Unmarshal(calls[0].Body, &hb); err != nil {
		t.Fatal(err)
	}
	if hb.Cause != meshapi.CauseCannotRun {
		t.Fatalf("cause %q, want %q (reason %q)", hb.Cause, meshapi.CauseCannotRun, hb.Reason)
	}
	if !strings.Contains(hb.Reason, "acme/lib") || !strings.Contains(hb.Reason, missing) {
		t.Fatalf("the reason %q names neither the repo nor the missing sha", hb.Reason)
	}
	if n := len(sess.specsSoFar()); n != 0 {
		t.Fatalf("the session ran (%d specs); the checkout should have failed first", n)
	}
}
