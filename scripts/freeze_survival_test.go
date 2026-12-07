// Tests scripts/freeze-survival.sh against a fake runtime: a v1 node
// status naming a librarian and a build lease, a fake podman answering
// the librarian lease's label with a pid, a fake /proc naming that
// pid's cgroup, and a fake cgroup directory whose cpu.stat a fake
// session process advances only while its cgroup.freeze reads 0 — so a
// session that survives the pause uses CPU again after the thaw, and
// one that dies when frozen never does. No real cgroup, podman or node.
package scripts

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// fakeFreezeRuntime builds the fake runtime under t.TempDir and starts
// its fake session: dies says the session exits the moment it sees
// itself frozen, the way a kind that cannot survive a pause would.
// It answers the environment the script runs with and the cgroup dir.
func fakeFreezeRuntime(t *testing.T, dies bool) ([]string, string) {
	t.Helper()
	root := t.TempDir()
	write := func(name, body string, mode os.FileMode) {
		t.Helper()
		p := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), mode); err != nil {
			t.Fatal(err)
		}
	}
	write("node.status", `{"leases":[`+
		`{"lease_id":"lease-build","job_id":"j1","kind":"build","since":"2026-12-01T00:00:00Z"},`+
		`{"lease_id":"lease-lib","job_id":"j2","kind":"librarian","since":"2026-12-01T00:01:00Z"}]}`+"\n", 0o644)
	write("podman", `#!/usr/bin/env bash
case "$*" in
  *"label=mesh.v1.lease=lease-lib"*) echo 0; echo 4242 ;;
esac
`, 0o755)
	write("proc/4242/cgroup", "0::/mesh/lease-lib\n", 0o644)
	cg := filepath.Join(root, "cgroup", "mesh", "lease-lib")
	write("cgroup/mesh/lease-lib/cgroup.freeze", "0\n", 0o644)
	write("cgroup/mesh/lease-lib/cpu.stat", "usage_usec 0\nuser_usec 0\n", 0o644)

	onFrozen := ":"
	if dies {
		onFrozen = "exit 0"
	}
	session := `n=0
while :; do
  if [ "$(cat cgroup.freeze)" = 0 ]; then
    n=$((n + 1000))
    printf 'usage_usec %d\nuser_usec %d\n' "$n" "$n" > cpu.stat.tmp && mv cpu.stat.tmp cpu.stat
  else
    ` + onFrozen + `
  fi
  sleep 0.02
done`
	ctx, cancel := context.WithCancel(context.Background())
	cmd := exec.CommandContext(ctx, "bash", "-c", session)
	cmd.Dir = cg
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cancel(); _ = cmd.Wait() })

	env := append(os.Environ(),
		"MESH_STATUS="+filepath.Join(root, "node.status"),
		"PODMAN="+filepath.Join(root, "podman"),
		"PROC="+filepath.Join(root, "proc"),
		"CGROUP_ROOT="+filepath.Join(root, "cgroup"),
		"RESUME_WAIT=0.5",
	)
	// the fake session has used CPU before the script freezes it
	deadline := time.Now().Add(5 * time.Second)
	for {
		b, _ := os.ReadFile(filepath.Join(cg, "cpu.stat"))
		if !strings.HasPrefix(string(b), "usage_usec 0\n") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the fake session never started using CPU")
		}
		time.Sleep(20 * time.Millisecond)
	}
	return env, cg
}

func runFreezeSurvival(t *testing.T, env []string, args ...string) (string, error) {
	t.Helper()
	cmd := exec.Command("bash", append([]string{"freeze-survival.sh"}, args...)...)
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// A librarian lease's session frozen 0.3s and thawed uses CPU again:
// the script names the librarian lease (not the build one), shows the
// usage held still while frozen, prints resumed: yes, and leaves the
// cgroup thawed.
func TestFreezeSurvivalSessionResumes(t *testing.T) {
	env, cg := fakeFreezeRuntime(t, false)
	out, err := runFreezeSurvival(t, env, "librarian", "0.3")
	if err != nil {
		t.Fatalf("freeze-survival.sh: %v\n%s", err, out)
	}
	if !strings.Contains(out, "lease lease-lib (librarian) cgroup "+cg+"\n") {
		t.Fatalf("output does not name the librarian lease's cgroup:\n%s", out)
	}
	if !strings.HasSuffix(out, "resumed: yes\n") {
		t.Fatalf("output does not end resumed: yes:\n%s", out)
	}
	if b, _ := os.ReadFile(filepath.Join(cg, "cgroup.freeze")); strings.TrimSpace(string(b)) != "0" {
		t.Fatalf("cgroup.freeze = %q after the run, want thawed (0)", b)
	}
}

// A session that exits when frozen never uses CPU again: resumed: no,
// and still exit 0 and the cgroup thawed — the script reports, it does
// not judge.
func TestFreezeSurvivalSessionDoesNotResume(t *testing.T) {
	env, cg := fakeFreezeRuntime(t, true)
	out, err := runFreezeSurvival(t, env, "librarian", "0.3")
	if err != nil {
		t.Fatalf("freeze-survival.sh: %v\n%s", err, out)
	}
	if !strings.HasSuffix(out, "resumed: no\n") {
		t.Fatalf("output does not end resumed: no:\n%s", out)
	}
	if b, _ := os.ReadFile(filepath.Join(cg, "cgroup.freeze")); strings.TrimSpace(string(b)) != "0" {
		t.Fatalf("cgroup.freeze = %q after the run, want thawed (0)", b)
	}
}

// No lease of the kind runs: exit 1, naming it.
func TestFreezeSurvivalNoLeaseOfKind(t *testing.T) {
	env, _ := fakeFreezeRuntime(t, false)
	out, err := runFreezeSurvival(t, env, "plan", "0.1")
	if err == nil {
		t.Fatalf("freeze-survival.sh plan: exit 0, want 1\n%s", out)
	}
	if !strings.Contains(out, "no running lease of kind plan") {
		t.Fatalf("output does not name the missing kind:\n%s", out)
	}
}
