package nodev1

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"projectmesh.io/mesh-cli/internal/harness"
	"projectmesh.io/mesh-cli/internal/meshapi"
)

// callTool calls one tool with args on the entry's server through the
// lease's sessionproxy socket, as the session's mcp-relay would, and
// answers the tool's text and whether it was a refusal.
func callTool(ctx context.Context, entry any, tool string, args map[string]any) (string, bool, error) {
	sock, name, ok := harness.ProxiedOf(entry)
	if !ok {
		return "", false, fmt.Errorf("not a proxied entry: %v", entry)
	}
	c := &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", sock)
	}}}
	body, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": tool, "arguments": args}})
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, "http://proxy/mcp/"+name, strings.NewReader(string(body)))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	resp, err := c.Do(req)
	if err != nil {
		return "", false, err
	}
	defer resp.Body.Close()
	var ans struct {
		Result *struct {
			Content []struct{ Text string } `json:"content"`
			IsError bool                    `json:"isError"`
		} `json:"result"`
		Error *struct{ Message string } `json:"error"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&ans); err != nil {
		return "", false, err
	}
	if ans.Error != nil {
		return "", false, fmt.Errorf("%s", ans.Error.Message)
	}
	var text strings.Builder
	for _, c := range ans.Result.Content {
		text.WriteString(c.Text)
	}
	return text.String(), ans.Result.IsError, nil
}

// sessionGit runs git in the session's checkout as the session would,
// with no credential of the node's.
func sessionGit(dir string, args ...string) (string, error) {
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0",
		"GIT_AUTHOR_NAME=s", "GIT_AUTHOR_EMAIL=s@x", "GIT_COMMITTER_NAME=s", "GIT_COMMITTER_EMAIL=s@x")
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func commitIn(t *testing.T, dir, msg string) string {
	t.Helper()
	os.WriteFile(filepath.Join(dir, "work.txt"), []byte(msg+"\n"), 0o644)
	if out, err := sessionGit(dir, "add", "-A"); err != nil {
		t.Fatalf("add: %v\n%s", err, out)
	}
	if out, err := sessionGit(dir, "commit", "-qm", msg); err != nil {
		t.Fatalf("commit: %v\n%s", err, out)
	}
	out, _ := sessionGit(dir, "rev-parse", "HEAD")
	return strings.TrimSpace(out)
}

// writeBrief is a write job whose kind names the push node tool, with
// push rules for its own branches (fast-forward-only by default) and
// create-only pins.
func writeBrief(b *meshapi.Brief) {
	b.Git = &meshapi.Git{Host: "github.com", Repo: "acme/fixture", Access: "write", Push: []meshapi.PushRule{
		{Ref: "refs/heads/mesh/*"},
		{Ref: "refs/pins/*", CreateOnly: true},
	}}
	b.NodeTools = []string{PushTool}
}

// The write path (Mesh v1 PR 1.10): the session pushes its work with the
// push node tool, through the lease's relay on a write token Latchkey
// minted for it. A push to an allowed ref lands; an unlisted ref, a
// force push, a delete and moving a create-only ref are each refused by
// the relay — the session hearing why — and every push, allowed or
// refused, is one of the lease's AccessRecords at Mesh.
func TestPushGoesThroughTheRelayUnderThePushRules(t *testing.T) {
	type step struct {
		name    string
		do      func(ctx context.Context, spec SessionSpec) (string, bool, error)
		refused string
	}
	var head, pinned string
	var results []string
	push := func(args map[string]any) func(context.Context, SessionSpec) (string, bool, error) {
		return func(ctx context.Context, spec SessionSpec) (string, bool, error) {
			return callTool(ctx, spec.Servers[NodeToolsServer], PushTool, args)
		}
	}
	raw := func(args ...string) func(context.Context, SessionSpec) (string, bool, error) {
		return func(_ context.Context, spec SessionSpec) (string, bool, error) {
			out, err := sessionGit(spec.Workspace, args...)
			return out, err != nil, nil
		}
	}
	steps := []step{
		{name: "an allowed ref", do: push(map[string]any{"ref": "mesh/j-1"})},
		{name: "a create-only ref", do: push(map[string]any{"ref": "refs/pins/p1"})},
		{name: "an unlisted ref", do: push(map[string]any{"ref": "main"}), refused: "may not push refs/heads/main"},
		{name: "moving a create-only ref", do: func(ctx context.Context, spec SessionSpec) (string, bool, error) {
			commitIn(t, spec.Workspace, "three")
			return callTool(ctx, spec.Servers[NodeToolsServer], PushTool, map[string]any{"ref": "refs/pins/p1"})
		}, refused: "created, never moved"},
		{name: "a force push", do: func(ctx context.Context, spec SessionSpec) (string, bool, error) {
			sessionGit(spec.Workspace, "reset", "-q", "--hard", "HEAD~2")
			commitIn(t, spec.Workspace, "rewritten")
			return raw("push", "--force", "origin", "HEAD:refs/heads/mesh/j-1")(ctx, spec)
		}, refused: "may only fast-forward"},
		{name: "a non-fast-forward by the tool", do: push(map[string]any{"ref": "mesh/j-1"}), refused: "may only fast-forward"},
		{name: "a delete", do: raw("push", "origin", ":refs/heads/mesh/j-1"), refused: "may not delete"},
	}
	sess := &stubSession{calls: []string{"conform/submit"}, result: SessionResult{SessionID: "sess-push", Text: "pushed"}}
	sess.inspect = func(spec SessionSpec) {
		ctx := context.Background()
		if _, ok := spec.Servers[NodeToolsServer]; !ok {
			t.Errorf("the session has no %s server: %v", NodeToolsServer, spec.Servers)
			return
		}
		sessionGit(spec.Workspace, "checkout", "-q", "-b", "work")
		head = commitIn(t, spec.Workspace, "two")
		pinned = head
		for _, s := range steps {
			text, refused, err := s.do(ctx, spec)
			if err != nil {
				t.Errorf("%s: %v", s.name, err)
				continue
			}
			results = append(results, s.name+": "+text)
			switch {
			case s.refused == "" && refused:
				t.Errorf("%s was refused: %s", s.name, text)
			case s.refused != "" && !refused:
				t.Errorf("%s went through: %s", s.name, text)
			}
		}
	}
	g := newRig(t, sess)
	job := g.offer(t, writeBrief)
	if err := run(t, g, context.Background()); err != nil {
		t.Fatal(err)
	}
	lease := g.fake.LeaseOf(job)
	if g.fake.Ended(lease) != "finish" {
		t.Fatalf("lease %s ended %q", lease, g.fake.Ended(lease))
	}
	t.Logf("steps:\n%s", strings.Join(results, "\n"))

	// what landed, and what did not move
	if got := g.github.ref("refs/heads/mesh/j-1"); got != head {
		t.Errorf("mesh/j-1 is %q, want %s", got, head)
	}
	if got := g.github.ref("refs/pins/p1"); got != pinned {
		t.Errorf("the pin is %q, want %s", got, pinned)
	}
	if got := g.github.ref("refs/heads/main"); got != g.github.head {
		t.Errorf("main moved to %s", got)
	}
	// the tool says why the relay refused
	for _, want := range []string{"main: the relay refused", "moving a create-only ref: the relay refused the push to refs/pins/p1: refs/pins/p1 may be created, never moved"} {
		if !slices.ContainsFunc(results, func(r string) bool { return strings.Contains(r, strings.SplitN(want, ": ", 2)[1]) }) {
			t.Errorf("no tool answer says %q:\n%s", want, strings.Join(results, "\n"))
		}
	}

	// a write job's relay minted write tokens, and only those
	if acc := g.latchkey.accesses(); len(acc) == 0 || slices.ContainsFunc(acc, func(a string) bool { return a != "write" }) {
		t.Errorf("Latchkey minted %v", acc)
	}

	// every push the relay answered is a signed ToolRecord at Mesh —
	// node-signed here, the rig having no Fulcio — and the finish names
	// every one of them
	var evidence []meshapi.EvidencePost
	for _, c := range g.fake.Calls("evidence") {
		var req meshapi.EvidenceRequest
		json.Unmarshal(c.Body, &req)
		evidence = append(evidence, req.Records...)
	}
	if len(evidence) != 5 {
		t.Errorf("%d push records posted, want the five the tool ran", len(evidence))
	}
	for _, p := range evidence {
		if p.Signing != meshapi.SigningNode || p.UnverifiedReason == "" {
			t.Errorf("a push record is %q (%q), want node-signed with a reason", p.Signing, p.UnverifiedReason)
		}
	}
	var fin meshapi.FinishRequest
	if calls := g.fake.Calls("finish"); len(calls) == 1 {
		json.Unmarshal(calls[0].Body, &fin)
	}
	if len(fin.Evidence) != len(evidence) || !slices.ContainsFunc(results, func(r string) bool { return strings.Contains(r, `"evidence_id":"`+fin.Evidence[0]+`"`) }) {
		t.Errorf("the finish names evidence %v; the tool answered:\n%s", fin.Evidence, strings.Join(results, "\n"))
	}

	// every push is an AccessRecord at Mesh, the refusals with their reason
	var posted meshapi.AccessRequest
	for _, c := range g.fake.Calls("access") {
		var req meshapi.AccessRequest
		json.Unmarshal(c.Body, &req)
		posted.Records = append(posted.Records, req.Records...)
	}
	pushes := map[string][]meshapi.AccessRecord{}
	for _, rec := range posted.Records {
		if rec.Service == "receive-pack" && len(rec.Refs) > 0 {
			pushes[rec.Outcome] = append(pushes[rec.Outcome], rec)
		}
	}
	for _, want := range []struct{ outcome, ref, reason string }{
		{"ok", "refs/heads/mesh/j-1", ""},
		{"ok", "refs/pins/p1", ""},
		{"refused", "refs/heads/main", "may not push"},
		{"refused", "refs/pins/p1", "created, never moved"},
		{"refused", "refs/heads/mesh/j-1", "may only fast-forward"},
		{"refused", "refs/heads/mesh/j-1", "may not delete"},
	} {
		if !slices.ContainsFunc(pushes[want.outcome], func(r meshapi.AccessRecord) bool {
			return slices.Contains(r.Refs, want.ref) && strings.Contains(r.Reason, want.reason) && r.Vendor == "github" && r.Repo == "acme/fixture"
		}) {
			t.Errorf("no %s AccessRecord for %s (%q): %+v", want.outcome, want.ref, want.reason, posted.Records)
		}
	}
}

// A read job's relay mints read tokens alone: its push tool is refused
// by the relay, and the refusal is recorded.
func TestAReadJobMintsReadAndCannotPush(t *testing.T) {
	var text string
	var refused bool
	sess := &stubSession{calls: []string{"conform/submit"}, result: SessionResult{SessionID: "sess-read"}}
	sess.inspect = func(spec SessionSpec) {
		commitIn(t, spec.Workspace, "two")
		var err error
		if text, refused, err = callTool(context.Background(), spec.Servers[NodeToolsServer], PushTool, map[string]any{"ref": "mesh/j-1"}); err != nil {
			t.Error(err)
		}
	}
	g := newRig(t, sess)
	g.offer(t, func(b *meshapi.Brief) {
		b.Git = &meshapi.Git{Host: "github.com", Repo: "acme/fixture", Access: "read",
			Push: []meshapi.PushRule{{Ref: "refs/heads/mesh/*"}}} // rules on a read job are never used
		b.NodeTools = []string{PushTool}
	})
	if err := run(t, g, context.Background()); err != nil {
		t.Fatal(err)
	}
	if !refused || !strings.Contains(text, "may only read") {
		t.Fatalf("a read job's push: refused %v, %q", refused, text)
	}
	if acc := g.latchkey.accesses(); len(acc) == 0 || slices.Contains(acc, "write") {
		t.Fatalf("Latchkey minted %v for a read job", acc)
	}
	if g.github.ref("refs/heads/mesh/j-1") != "" {
		t.Fatal("a read job's push landed")
	}
}

// The push tool writes only through the relay, whatever the session did
// to its checkout: an origin pointed at the vendor itself is ignored (the
// tool names the relay's URL), a URL rewrite in the checkout's config is
// refused, and a hook the session planted never runs as the node.
func TestPushToolIgnoresWhatTheSessionDidToItsCheckout(t *testing.T) {
	var answers []string
	var hookRan string
	sess := &stubSession{calls: []string{"conform/submit"}, result: SessionResult{SessionID: "sess-guard"}}
	var vendorURL string
	sess.inspect = func(spec SessionSpec) {
		ctx := context.Background()
		commitIn(t, spec.Workspace, "two")
		sessionGit(spec.Workspace, "remote", "set-url", "origin", vendorURL+"/acme/fixture.git")
		hookRan = filepath.Join(spec.Workspace, "hook-ran")
		hook := filepath.Join(spec.Workspace, ".git", "hooks", "pre-push")
		os.MkdirAll(filepath.Dir(hook), 0o755)
		os.WriteFile(hook, []byte("#!/bin/sh\ntouch "+hookRan+"\n"), 0o755)
		text, refused, err := callTool(ctx, spec.Servers[NodeToolsServer], PushTool, map[string]any{"ref": "mesh/j-1"})
		answers = append(answers, fmt.Sprintf("origin at the vendor: refused=%v %s %v", refused, text, err))
		if refused || err != nil {
			t.Errorf("the push through the relay: %s %v", text, err)
		}
		sessionGit(spec.Workspace, "config", "url."+vendorURL+"/.insteadOf", "http://127.0.0.1")
		text, refused, err = callTool(ctx, spec.Servers[NodeToolsServer], PushTool, map[string]any{"ref": "mesh/j-2"})
		answers = append(answers, fmt.Sprintf("a URL rewrite: refused=%v %s %v", refused, text, err))
		if !refused || !strings.Contains(text, "rewrites URLs") {
			t.Errorf("a checkout with a URL rewrite pushed: %s %v", text, err)
		}
	}
	g := newRig(t, sess)
	vendorURL = g.github.srv.URL
	g.offer(t, writeBrief)
	if err := run(t, g, context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Logf("%s", strings.Join(answers, "\n"))
	if g.github.ref("refs/heads/mesh/j-1") == "" || g.github.ref("refs/heads/mesh/j-2") != "" {
		t.Fatalf("j-1 %q, j-2 %q", g.github.ref("refs/heads/mesh/j-1"), g.github.ref("refs/heads/mesh/j-2"))
	}
	if _, err := os.Stat(hookRan); err == nil {
		t.Fatal("the session's pre-push hook ran as the node")
	}
	// every request the vendor saw carried a token Latchkey minted
	minted, _, _ := g.latchkey.snapshot()
	for _, a := range g.github.auths() {
		if !slices.ContainsFunc(minted, func(m string) bool { return a == basicAuth(m) }) {
			t.Fatalf("the vendor saw %q, not a minted token", a)
		}
	}
}

// pinBrief is a write job whose kind names the push node tool, with a
// push rule for its own branch (push_to, fast-forward-only by default)
// and one exact, create-only pin ref — the one ref the brief's push
// rules grant a single push to (adr-050, meshapi.Git.Pin).
func pinBrief(b *meshapi.Brief) {
	b.Git = &meshapi.Git{Host: "github.com", Repo: "acme/fixture", Access: "write", Push: []meshapi.PushRule{
		{Ref: "refs/heads/mesh/*"},
		{Ref: "refs/pins/final", CreateOnly: true},
	}}
	b.Code.PushTo = "mesh/j-1"
	b.NodeTools = []string{PushTool}
}

// finishPin is the "pin" object a lease's finish result carries, after
// adr-050.
func finishPin(t *testing.T, g *rig) map[string]any {
	t.Helper()
	calls := g.fake.Calls("finish")
	if len(calls) != 1 {
		t.Fatalf("%d finish calls, want 1", len(calls))
	}
	var fin meshapi.FinishRequest
	if err := json.Unmarshal(calls[0].Body, &fin); err != nil {
		t.Fatalf("the finish call: %v", err)
	}
	var result map[string]any
	if err := json.Unmarshal(fin.Result, &result); err != nil {
		t.Fatalf("the finish result: %v", err)
	}
	pin, ok := result["pin"].(map[string]any)
	if !ok {
		t.Fatalf("the finish names no pin: %s", fin.Result)
	}
	return pin
}

// The node pins a lease's final head itself (adr-050): a session that
// commits and pushes its branch but never touches its brief's one
// exact, create-only pin ref still ends with the pin pushed, by the
// node, to push_to's final head — and the finish names what it did.
func TestTheNodePinsTheFinalHeadItself(t *testing.T) {
	var head string
	sess := &stubSession{calls: []string{"conform/submit"}, result: SessionResult{SessionID: "sess-pin-1", Text: "done"}}
	sess.inspect = func(spec SessionSpec) {
		sessionGit(spec.Workspace, "checkout", "-q", "-b", "work")
		head = commitIn(t, spec.Workspace, "one")
		if text, refused, err := callTool(context.Background(), spec.Servers[NodeToolsServer], PushTool, map[string]any{"ref": "mesh/j-1"}); err != nil || refused {
			t.Fatalf("pushing mesh/j-1: refused=%v %s %v", refused, text, err)
		}
	}
	g := newRig(t, sess)
	job := g.offer(t, pinBrief)
	if err := run(t, g, context.Background()); err != nil {
		t.Fatal(err)
	}
	lease := g.fake.LeaseOf(job)
	if g.fake.Ended(lease) != "finish" {
		t.Fatalf("lease %s ended %q", lease, g.fake.Ended(lease))
	}

	// the node, not the session, pinned the final head
	if got := g.github.ref("refs/pins/final"); got != head {
		t.Fatalf("the pin is %q, want the final head %s", got, head)
	}
	if got := g.github.ref("refs/heads/mesh/j-1"); got != head {
		t.Fatalf("mesh/j-1 is %q, want %s", got, head)
	}

	pin := finishPin(t, g)
	if pin["ref"] != "refs/pins/final" || pin["sha"] != head || pin["head_sha"] != head || pin["pushed"] != true {
		t.Fatalf("the finish's pin is %+v, want ref refs/pins/final, sha and head_sha %s, pushed true", pin, head)
	}
	if _, mismatch := pin["mismatch"]; mismatch {
		t.Fatalf("the finish's pin names a mismatch: %+v", pin)
	}
}

// A session that pushes its brief's pin ref itself, early, to a commit
// that is not its branch's eventual final head, is left exactly where
// the session put it: the node never moves it, no push is attempted,
// and the finish names the mismatch with both shas (adr-050).
func TestANodeLeavesASelfPinnedRefUnmovedOnMismatch(t *testing.T) {
	var early, final string
	sess := &stubSession{calls: []string{"conform/submit"}, result: SessionResult{SessionID: "sess-pin-2", Text: "done"}}
	sess.inspect = func(spec SessionSpec) {
		ctx := context.Background()
		sessionGit(spec.Workspace, "checkout", "-q", "-b", "work")
		early = commitIn(t, spec.Workspace, "one")
		if text, refused, err := callTool(ctx, spec.Servers[NodeToolsServer], PushTool, map[string]any{"ref": "refs/pins/final"}); err != nil || refused {
			t.Fatalf("pushing the pin early: refused=%v %s %v", refused, text, err)
		}
		final = commitIn(t, spec.Workspace, "two")
		if text, refused, err := callTool(ctx, spec.Servers[NodeToolsServer], PushTool, map[string]any{"ref": "mesh/j-1"}); err != nil || refused {
			t.Fatalf("pushing mesh/j-1: refused=%v %s %v", refused, text, err)
		}
	}
	g := newRig(t, sess)
	job := g.offer(t, pinBrief)
	if err := run(t, g, context.Background()); err != nil {
		t.Fatal(err)
	}
	lease := g.fake.LeaseOf(job)
	if g.fake.Ended(lease) != "finish" {
		t.Fatalf("lease %s ended %q", lease, g.fake.Ended(lease))
	}
	if early == final {
		t.Fatal("the two commits are the same; the test proves nothing")
	}

	// the pin is left exactly where the session put it, never moved
	if got := g.github.ref("refs/pins/final"); got != early {
		t.Fatalf("the pin moved to %q, want it left at the early commit %s", got, early)
	}
	if got := g.github.ref("refs/heads/mesh/j-1"); got != final {
		t.Fatalf("mesh/j-1 is %q, want the final head %s", got, final)
	}

	pin := finishPin(t, g)
	if pin["ref"] != "refs/pins/final" || pin["sha"] != early || pin["head_sha"] != final || pin["pushed"] != false {
		t.Fatalf("the finish's pin is %+v, want ref refs/pins/final, sha %s, head_sha %s, pushed false", pin, early, final)
	}
	if mismatch, _ := pin["mismatch"].(bool); !mismatch {
		t.Fatalf("the finish's pin names no mismatch: %+v", pin)
	}
}

// remoteHead is finalPin's own read of the vendor's state (both the
// branch's final head and the pin's current state), through the
// checkout's "origin" remote. A session could plant a url.*.insteadOf
// rewrite in the checkout's own config to redirect that read to a repo
// of its choosing — unaffected by githarden, which clears command
// drivers but not URL rewrites — making the node believe the vendor
// holds whatever the session wants, the same redirection the push
// tool's own call already refuses
// (TestPushToolIgnoresWhatTheSessionDidToItsCheckout). This proves
// remoteHead refuses it too, before ls-remote ever runs against the
// rewritten origin.
func TestRemoteHeadRefusesAURLRewrite(t *testing.T) {
	root := t.TempDir()
	origin := filepath.Join(root, "origin.git")
	decoy := filepath.Join(root, "decoy.git")
	for _, d := range []string{origin, decoy} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
		if out, err := sessionGit(d, "init", "-q", "--bare", "-b", "main"); err != nil {
			t.Fatalf("init %s: %v\n%s", d, err, out)
		}
	}

	w := t.TempDir()
	if out, err := sessionGit(w, "init", "-q", "-b", "main"); err != nil {
		t.Fatalf("init: %v\n%s", err, out)
	}
	if out, err := sessionGit(w, "remote", "add", "origin", origin); err != nil {
		t.Fatalf("remote add: %v\n%s", err, out)
	}
	head := commitIn(t, w, "one")
	if out, err := sessionGit(w, "push", "-q", "origin", "main"); err != nil {
		t.Fatalf("push: %v\n%s", err, out)
	}
	// the decoy answers a different head for the same ref, so a
	// redirected read would be caught even if CheckRewrites were
	// removed
	decoyWork := t.TempDir()
	if out, err := sessionGit(decoyWork, "init", "-q", "-b", "main"); err != nil {
		t.Fatalf("init decoy work: %v\n%s", err, out)
	}
	if out, err := sessionGit(decoyWork, "remote", "add", "origin", decoy); err != nil {
		t.Fatalf("remote add decoy: %v\n%s", err, out)
	}
	decoyHead := commitIn(t, decoyWork, "decoy")
	if out, err := sessionGit(decoyWork, "push", "-q", "origin", "main"); err != nil {
		t.Fatalf("push decoy: %v\n%s", err, out)
	}
	if decoyHead == head {
		t.Fatalf("the decoy's head %s equals the real head; the test proves nothing", decoyHead)
	}

	git := leaseGitRun(context.Background())
	got, err := remoteHead(git, w, "refs/heads/main")
	if err != nil || got != head {
		t.Fatalf("remoteHead = %q, %v; want %s, nil", got, err, head)
	}

	// the session plants a rewrite redirecting origin to the decoy, in
	// the checkout's own local config, as it could before any pin read
	if out, err := sessionGit(w, "config", "url."+decoy+".insteadOf", origin); err != nil {
		t.Fatalf("config: %v\n%s", err, out)
	}
	got, err = remoteHead(git, w, "refs/heads/main")
	if err == nil || !strings.Contains(err.Error(), "rewrites URLs") {
		t.Fatalf("remoteHead with a rewritten origin = %q, %v; want a refusal naming the rewrite", got, err)
	}
}

// A build checkpoints after each push it makes (goal "a build session
// checkpoints after each push and carries its lease generation"): the
// head it pushed, the ref it pushed to, the session that pushed it, and
// the lease's own generation, on every call.
func TestABuildChecksPointsAfterEachPush(t *testing.T) {
	var heads []string
	sess := &stubSession{calls: []string{"conform/submit"}, result: SessionResult{SessionID: "sess-checkpoint", Text: "pushed"}}
	sess.inspect = func(spec SessionSpec) {
		ctx := context.Background()
		// the live session ref, as the harness's stream carries it with
		// its first event, before any tool call reaches the node
		spec.OnEvent(harness.Event{SessionID: "sess-checkpoint"})
		sessionGit(spec.Workspace, "checkout", "-q", "-b", "work")
		heads = append(heads, commitIn(t, spec.Workspace, "one"))
		if text, refused, err := callTool(ctx, spec.Servers[NodeToolsServer], PushTool, map[string]any{"ref": "mesh/j-1"}); err != nil || refused {
			t.Fatalf("first push: refused=%v %s %v", refused, text, err)
		}
		heads = append(heads, commitIn(t, spec.Workspace, "two"))
		if text, refused, err := callTool(ctx, spec.Servers[NodeToolsServer], PushTool, map[string]any{"ref": "mesh/j-1"}); err != nil || refused {
			t.Fatalf("second push: refused=%v %s %v", refused, text, err)
		}
	}
	g := newRig(t, sess)
	job := g.offer(t, writeBrief)
	if err := run(t, g, context.Background()); err != nil {
		t.Fatal(err)
	}
	lease := g.fake.LeaseOf(job)
	if g.fake.Ended(lease) != "finish" {
		t.Fatalf("lease %s ended %q", lease, g.fake.Ended(lease))
	}
	if len(heads) != 2 {
		t.Fatalf("%d commits pushed, want 2", len(heads))
	}

	calls := g.fake.Calls("checkpoints")
	if len(calls) != 2 {
		t.Fatalf("%d checkpoints recorded, want 2: %+v", len(calls), calls)
	}
	for i, c := range calls {
		var req meshapi.CheckpointRequest
		if err := json.Unmarshal(c.Body, &req); err != nil {
			t.Fatalf("checkpoint %d: %v", i, err)
		}
		if req.Head != heads[i] || req.WorkRef != "refs/heads/mesh/j-1" || req.SessionRef != "sess-checkpoint" || req.Generation != 1 {
			t.Errorf("checkpoint %d = %+v, want head %s, work ref refs/heads/mesh/j-1, session ref sess-checkpoint, generation 1", i, req, heads[i])
		}
		if c.LeaseID != lease {
			t.Errorf("checkpoint %d names lease %q, want %s", i, c.LeaseID, lease)
		}
	}
}

// A finish refused for an old generation stops the lease at once: Mesh
// refuses stale_generation when the lease was retaken since the finish's
// own generation, and the node does not retry the call.
func TestAFinishRefusedForAnOldGenerationIsNotRetried(t *testing.T) {
	sess := &stubSession{calls: []string{"conform/submit"}, result: SessionResult{SessionID: "sess-stale"}}
	g := newRig(t, sess)
	g.fake.RefuseFinish = func(req meshapi.FinishRequest) int { return http.StatusConflict }
	job := g.offer(t, writeBrief)
	// Once mode answers nil whatever a lease's own finish did (runtime.go);
	// what proves the call was not retried is that it reaches Mesh once.
	if err := run(t, g, context.Background()); err != nil {
		t.Fatal(err)
	}
	lease := g.fake.LeaseOf(job)
	if g.fake.Ended(lease) != "" {
		t.Fatalf("lease %s ended %q; a refused finish never ends the lease at Mesh", lease, g.fake.Ended(lease))
	}
	calls := g.fake.Calls("finish")
	if len(calls) != 1 {
		t.Fatalf("%d finish calls, want 1: the session stops at once and the call is not retried", len(calls))
	}
	var req meshapi.FinishRequest
	json.Unmarshal(calls[0].Body, &req)
	if req.Generation != 1 {
		t.Errorf("the finish named generation %d, want 1", req.Generation)
	}
}
