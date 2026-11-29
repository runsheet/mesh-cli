package replay

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// gitRun runs git in dir on a fixed test identity, failing the test on
// an error.
func gitRun(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "user.name=Test", "-c", "user.email=test@example.com", "-c", "init.defaultBranch=main"}, args...)...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v: %s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// fixtureRepo makes a one-commit git repository under t.TempDir, its
// BaseSHA the commit it answers.
func fixtureRepo(t *testing.T) (repo, baseSHA string) {
	t.Helper()
	repo = t.TempDir()
	gitRun(t, repo, "init", "-q")
	if err := os.WriteFile(filepath.Join(repo, "widget.txt"), []byte("one\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitRun(t, repo, "add", "-A")
	gitRun(t, repo, "commit", "-q", "-m", "initial")
	return repo, gitRun(t, repo, "rev-parse", "HEAD")
}

// spy counts calls a replayed session must never make: this package
// holds no push, hand_back or meshapi Finish/HandBack of its own for a
// session to reach, so these stay at zero through every case below.
type spy struct{ push, handBack, finish int }

// editSession is a scripted Session double: it writes want to file in
// the workspace it is given, the way a past build job's session edited
// it, and never touches spy — nothing in Run gives it the means to.
type editSession struct {
	file, want string
	spy        *spy
}

func (e *editSession) Run(_ context.Context, spec Spec) error {
	return os.WriteFile(filepath.Join(spec.Workspace, e.file), []byte(e.want), 0o644)
}

func TestRunMatchesARecordsDiff(t *testing.T) {
	repo, base := fixtureRepo(t)
	rec := Record{Repo: repo, BaseSHA: base, Prompt: "edit widget.txt", Diff: expectedDiff(t, repo, base, "widget.txt", "one\ntwo\n")}
	sp := &spy{}
	sess := &editSession{file: "widget.txt", want: "one\ntwo\n", spy: sp}
	report, err := Run(context.Background(), t.TempDir(), rec, sess)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if !report.Matched {
		t.Fatalf("Matched = false, Diff:\n%s\nwant:\n%s", report.Diff, rec.Diff)
	}
	if report.Diff != rec.Diff {
		t.Fatalf("Diff = %q, want %q", report.Diff, rec.Diff)
	}
	if sp.push != 0 || sp.handBack != 0 || sp.finish != 0 {
		t.Fatalf("spy saw calls: %+v", sp)
	}
}

func TestRunDivergesFromARecordsDiff(t *testing.T) {
	repo, base := fixtureRepo(t)
	rec := Record{Repo: repo, BaseSHA: base, Prompt: "edit widget.txt", Diff: expectedDiff(t, repo, base, "widget.txt", "one\ntwo\n")}
	sp := &spy{}
	// this session's edit does not match the record's: a different line
	sess := &editSession{file: "widget.txt", want: "one\nthree\n", spy: sp}
	report, err := Run(context.Background(), t.TempDir(), rec, sess)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if report.Matched {
		t.Fatalf("Matched = true, want false")
	}
	if report.Diff == rec.Diff {
		t.Fatalf("Diff equals the record's diff, want the replay's own")
	}
	if !strings.Contains(report.Diff, "three") {
		t.Fatalf("Diff = %q, want it to carry the replay's own edit", report.Diff)
	}
	if sp.push != 0 || sp.handBack != 0 || sp.finish != 0 {
		t.Fatalf("spy saw calls: %+v", sp)
	}
}

// envEchoSession writes the value of an environment variable (read from
// spec.Env alone, never the process's own os.Environ) into a file: a
// stand-in for a session that might echo its environment, to prove a
// planted secret in the node's own process environment never reaches it.
type envEchoSession struct {
	file, key string
}

func (e *envEchoSession) Run(_ context.Context, spec Spec) error {
	for _, kv := range spec.Env {
		if name, v, ok := strings.Cut(kv, "="); ok && name == e.key {
			// only a session that actually found the variable writes
			// anything: with none to find (the isolation holds) the
			// workspace, and so the diff, stays untouched
			return os.WriteFile(filepath.Join(spec.Workspace, e.file), []byte(v), 0o644)
		}
	}
	return nil
}

func TestRunNeverLeaksTheNodesOwnEnvironment(t *testing.T) {
	const secretVar, secretValue = "MESH_REPLAY_TEST_SECRET", "s3cr3t-planted-value"
	t.Setenv(secretVar, secretValue)

	repo, base := fixtureRepo(t)
	// the record's own environment carries no secret
	rec := Record{Repo: repo, BaseSHA: base, Prompt: "noop", Diff: ""}

	stdout, stderr := captureStd(t)
	report, err := Run(context.Background(), t.TempDir(), rec, &envEchoSession{file: "widget.txt", key: secretVar})
	gotStdout, gotStderr := stdout(), stderr()
	if err != nil {
		t.Fatalf("Run: %v", err)
	}

	if strings.Contains(report.Diff, secretValue) {
		t.Fatalf("Report.Diff carries the planted secret: %q", report.Diff)
	}
	if strings.Contains(gotStdout, secretValue) || strings.Contains(gotStderr, secretValue) {
		t.Fatalf("replay.Run wrote the planted secret to stdout/stderr")
	}
	if !report.Matched {
		t.Fatalf("Matched = false, Diff:\n%s", report.Diff)
	}
}

// expectedDiff is the diff a replay must answer for file edited to
// content, against base in repo: built the same way Run computes its
// own, in a scratch clone left untouched by the test's own repo.
func expectedDiff(t *testing.T, repo, base, file, content string) string {
	t.Helper()
	ws := filepath.Join(t.TempDir(), "want")
	gitRun(t, "", "clone", "--quiet", "--no-local", repo, ws)
	gitRun(t, ws, "checkout", "--quiet", "--detach", base)
	if err := os.WriteFile(filepath.Join(ws, file), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	gitRun(t, ws, "add", "-A")
	return gitRun(t, ws, "diff", "--cached", base)
}

// captureStd redirects os.Stdout and os.Stderr for the caller's test,
// restoring them on cleanup, and answers functions that each read
// everything written to their stream, once both have been called.
func captureStd(t *testing.T) (stdout, stderr func() string) {
	t.Helper()
	outR, outW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	errR, errW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	origOut, origErr := os.Stdout, os.Stderr
	os.Stdout, os.Stderr = outW, errW
	outCh, errCh := make(chan string, 1), make(chan string, 1)
	go func() { outCh <- drain(outR) }()
	go func() { errCh <- drain(errR) }()
	var once sync.Once
	var out, errs string
	finish := func() {
		once.Do(func() {
			os.Stdout, os.Stderr = origOut, origErr
			outW.Close()
			errW.Close()
			out, errs = <-outCh, <-errCh
		})
	}
	t.Cleanup(finish)
	return func() string { finish(); return out }, func() string { finish(); return errs }
}

func drain(r *os.File) string {
	var b strings.Builder
	buf := make([]byte, 4096)
	for {
		n, err := r.Read(buf)
		if n > 0 {
			b.Write(buf[:n])
		}
		if err != nil {
			return b.String()
		}
	}
}
