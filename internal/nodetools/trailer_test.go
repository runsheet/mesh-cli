package nodetools

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/cgi"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"projectmesh.io/mesh-cli/internal/gitrelay"
)

// trailerRelay sets up the "GitHub" side (a bare acme/app.git with one
// commit on main) behind a real gitrelay.Relay fronted by httptest, the
// way gitrelay.TestRelayWithRealGit does, and a work checkout cloned
// through the relay — so "origin" is the relay itself, as a lease's own
// checkout's is. relay's push rule allows ref (the job's push_to) and
// refs/pins/*, as a kind's would; main carries no rule, so it is always
// refused, the same as before this feature.
func trailerRelay(t *testing.T, ref string) (work string) {
	t.Helper()
	gitBin, err := exec.LookPath("git")
	if err != nil {
		t.Skip("no git")
	}
	execPath, err := exec.Command(gitBin, "--exec-path").Output()
	if err != nil {
		t.Skip("git --exec-path: " + err.Error())
	}
	backend := filepath.Join(strings.TrimSpace(string(execPath)), "git-http-backend")
	if _, err := os.Stat(backend); err != nil {
		t.Skip("no git-http-backend")
	}
	root := t.TempDir()
	served := filepath.Join(root, "served")
	if err := os.MkdirAll(filepath.Join(served, "acme"), 0o755); err != nil {
		t.Fatal(err)
	}
	bare := filepath.Join(served, "acme", "app.git")
	gitIn(t, root, "init", "-q", "--bare", "-b", "main", bare)
	gitIn(t, bare, "config", "http.receivepack", "true")
	seed := filepath.Join(root, "seed")
	gitIn(t, root, "init", "-q", "-b", "main", seed)
	os.WriteFile(filepath.Join(seed, "a.txt"), []byte("one\n"), 0o644)
	gitIn(t, seed, "add", ".")
	gitIn(t, seed, "commit", "-qm", "one")
	gitIn(t, seed, "push", "-q", bare, "main")

	gh := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		(&cgi.Handler{Path: backend, Env: []string{"GIT_PROJECT_ROOT=" + served, "GIT_HTTP_EXPORT_ALL=1", "REMOTE_USER=x-access-token"}}).ServeHTTP(w, r)
	}))
	t.Cleanup(gh.Close)

	relay := &gitrelay.Relay{
		Policy:   gitrelay.Policy{Repo: "acme/app", Access: gitrelay.Write, Push: []gitrelay.RefRule{{Ref: ref}, {Ref: "refs/pins/*", CreateOnly: true}}},
		Upstream: gh.URL,
		Mint: func(context.Context, string, gitrelay.Access) (gitrelay.Token, error) {
			return gitrelay.Token{Value: "job-token", ExpiresAt: time.Now().Add(time.Hour)}, nil
		},
	}
	front := httptest.NewServer(relay)
	t.Cleanup(front.Close)

	work = filepath.Join(root, "work")
	gitIn(t, root, "clone", "-q", front.URL+"/git/acme/app.git", work)
	return work
}

// withTrailer is a commit message carrying a Claude Co-Authored-By
// trailer and a Signed-off-by line, the shape adr-024's hook strips as
// a session commits and this item's push tool strips a second time if
// one still reaches it.
func withTrailer(subject string) string {
	return subject + "\n\nSigned-off-by: Dev Erson <dev@acme.example>\nCo-Authored-By: Claude <noreply@anthropic.com>\n"
}

// TestPush_StripsClaudeTrailer covers the push tool's defensive strip:
// two new commits reach push_to, the first carrying a Claude trailer,
// and the push lands with it removed, the Signed-off-by line kept, both
// commits' trees unchanged, and only the rewritten commit's own sha and
// its descendant's sha different from what the session built locally.
// The tool's answer notes the strip only on this push, not on the
// ordinary one before it that carried no trailer (acceptance 1 and 3).
func TestPush_StripsClaudeTrailer(t *testing.T) {
	const branch = "mesh/g-1"
	ref := "refs/heads/" + branch
	work := trailerRelay(t, ref)

	gitIn(t, work, "checkout", "-q", "-b", branch)
	os.WriteFile(filepath.Join(work, "b.txt"), []byte("two\n"), 0o644)
	gitIn(t, work, "add", "-A")
	gitIn(t, work, "commit", "-qm", "two")

	m := &fakeMesh{}
	rec, _ := recorder(t, m)
	var strippedN int
	p := &Push{Grant: relayGrant{base: relayBaseOf(t, work)}, Repo: "acme/app", Workspace: work, Recorder: rec, PushTo: branch,
		Refusal: func(time.Time) string { return "" }, OnTrailerStripped: func(n int) { strippedN += n }}

	// an ordinary first push: no trailer anywhere, nothing to note.
	text, err := p.Tool().Call(context.Background(), map[string]any{})
	if err != nil {
		t.Fatalf("the first push: %v", err)
	}
	var first map[string]any
	if err := json.Unmarshal([]byte(text), &first); err != nil {
		t.Fatalf("answer %q: %v", text, err)
	}
	if _, ok := first["trailer_removed"]; ok {
		t.Fatalf("the first push, with no trailer, answered %q, want no trailer_removed key", text)
	}
	if strippedN != 0 {
		t.Fatalf("OnTrailerStripped fired on a push with no trailer: %d", strippedN)
	}

	// two new commits: c2 carries the trailer, c3 is its child.
	os.WriteFile(filepath.Join(work, "c.txt"), []byte("three\n"), 0o644)
	gitIn(t, work, "add", "-A")
	gitIn(t, work, "commit", "-qm", withTrailer("three"))
	c2 := gitIn(t, work, "rev-parse", "HEAD")
	c2Tree := gitIn(t, work, "rev-parse", "HEAD^{tree}")
	os.WriteFile(filepath.Join(work, "d.txt"), []byte("four\n"), 0o644)
	gitIn(t, work, "add", "-A")
	gitIn(t, work, "commit", "-qm", "four")
	c3 := gitIn(t, work, "rev-parse", "HEAD")
	c3Tree := gitIn(t, work, "rev-parse", "HEAD^{tree}")

	text, err = p.Tool().Call(context.Background(), map[string]any{})
	if err != nil {
		t.Fatalf("the second push: %v", err)
	}
	var second struct {
		Pushed         bool   `json:"pushed"`
		SHA            string `json:"sha"`
		TrailerRemoved string `json:"trailer_removed"`
	}
	if err := json.Unmarshal([]byte(text), &second); err != nil {
		t.Fatalf("answer %q: %v", text, err)
	}
	if !second.Pushed {
		t.Fatalf("answered %q, want pushed", text)
	}
	if second.TrailerRemoved == "" {
		t.Fatalf("answered %q, want a non-empty trailer_removed note", text)
	}
	if second.SHA == c3 {
		t.Fatalf("the pushed sha %s is the session's own c3, want it rewritten", second.SHA)
	}
	if strippedN != 1 {
		t.Fatalf("OnTrailerStripped reported %d, want 1", strippedN)
	}

	newC2 := gitIn(t, work, "rev-parse", second.SHA+"^")
	if newC2 == c2 {
		t.Fatalf("the rewritten commit's own sha is unchanged (%s), want it to differ", newC2)
	}
	if parent := gitIn(t, work, "rev-parse", newC2+"^"); parent != first["sha"] {
		t.Fatalf("the rewritten commit's parent is %s, want the untouched first push %v", parent, first["sha"])
	}
	newC2Tree := gitIn(t, work, "rev-parse", newC2+"^{tree}")
	if newC2Tree != c2Tree {
		t.Fatalf("the rewritten commit's tree is %s, want the original %s", newC2Tree, c2Tree)
	}
	newC2Msg := gitIn(t, work, "show", "-s", "--format=%B", newC2)
	if strings.Contains(strings.ToLower(newC2Msg), "co-authored-by") {
		t.Fatalf("the rewritten commit's message still carries the trailer: %q", newC2Msg)
	}
	if !strings.Contains(newC2Msg, "Signed-off-by: Dev Erson") {
		t.Fatalf("the rewritten commit's message lost its Signed-off-by line: %q", newC2Msg)
	}
	newC3Tree := gitIn(t, work, "rev-parse", second.SHA+"^{tree}")
	if newC3Tree != c3Tree {
		t.Fatalf("the descendant's tree is %s, want the original %s", newC3Tree, c3Tree)
	}

	// what landed on the vendor, read back through the relay
	remote := strings.TrimSpace(gitIn(t, work, "ls-remote", "origin", ref))
	fields := strings.Fields(remote)
	if len(fields) != 2 || fields[0] != second.SHA {
		t.Fatalf("the vendor's %s is %q, want %s", ref, remote, second.SHA)
	}
}

// TestPush_DoesNotStripATrailerOnAnotherRef proves the strip is scoped
// to the job's own push_to alone: a push to main, carrying a Claude
// trailer, is refused by the relay's own push rules exactly as it was
// before this feature, and the commit the relay saw is byte-identical
// to the one the session built — nothing rewritten (acceptance 2).
func TestPush_DoesNotStripATrailerOnAnotherRef(t *testing.T) {
	const branch = "mesh/g-1"
	work := trailerRelay(t, "refs/heads/"+branch)

	os.WriteFile(filepath.Join(work, "b.txt"), []byte("two\n"), 0o644)
	gitIn(t, work, "add", "-A")
	gitIn(t, work, "commit", "-qm", withTrailer("two"))
	sha := gitIn(t, work, "rev-parse", "HEAD")

	m := &fakeMesh{}
	rec, _ := recorder(t, m)
	var strippedN int
	p := &Push{Grant: relayGrant{base: relayBaseOf(t, work)}, Repo: "acme/app", Workspace: work, Recorder: rec, PushTo: branch,
		Refusal: func(time.Time) string { return "" }, OnTrailerStripped: func(n int) { strippedN += n }}

	_, err := p.Tool().Call(context.Background(), map[string]any{"ref": "main"})
	if err == nil {
		t.Fatal("a push to main went through, want it refused")
	}
	if !strings.Contains(err.Error(), short(sha)) {
		t.Fatalf("the refusal %q does not name the session's own commit %s: the push attempted something else", err, short(sha))
	}
	if strippedN != 0 {
		t.Fatalf("OnTrailerStripped fired on a push to a ref that is not push_to: %d", strippedN)
	}
	// the commit git actually tried to push is still exactly what the
	// session built: nothing was rewritten before the attempt.
	stillLocal := gitIn(t, work, "rev-parse", "HEAD")
	if stillLocal != sha {
		t.Fatalf("HEAD moved to %s, want it still at %s", stillLocal, sha)
	}
	msg := gitIn(t, work, "show", "-s", "--format=%B", sha)
	if !strings.Contains(strings.ToLower(msg), "co-authored-by") {
		t.Fatalf("the commit the push attempted lost its trailer before ever reaching the relay: %q", msg)
	}
}

// relayGrant is a Grant whose Base is the work checkout's own "origin"
// remote (the relay's clone URL minus the repo's own "<owner>/<name>.git"
// suffix push.go's call appends), so the push tool's Grant-fallback path
// pushes through the same real relay the checkout was cloned through.
type relayGrant struct{ base string }

func (g relayGrant) Base() string { return g.base }

// relayBaseOf is work's "origin" URL with "acme/app.git" trimmed off,
// the Grant.Base() push.go's call reconstructs it from by appending
// Repo+".git" again.
func relayBaseOf(t *testing.T, work string) string {
	t.Helper()
	url := gitIn(t, work, "remote", "get-url", "origin")
	const suffix = "acme/app.git"
	if !strings.HasSuffix(url, suffix) {
		t.Fatalf("origin %q does not end in %s", url, suffix)
	}
	return strings.TrimSuffix(url, suffix)
}
