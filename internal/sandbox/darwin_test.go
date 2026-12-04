//go:build darwin

package sandbox

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"
)

// TestDarwinRuntimeUserLifecycle is the test a Mac mini actually runs:
// it is not compiled on Linux at all (the //go:build darwin tag
// above). It creates a pod, runs a trivial agent command as the
// lease's own user, and checks it ran as neither the operator account
// nor root; then removes the pod and checks dscl and the filesystem
// agree it is gone.
func TestDarwinRuntimeUserLifecycle(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("the darwin runtime creates and removes macOS users; this test needs root")
	}

	rt, err := NewDarwinRuntime()
	if err != nil {
		t.Fatalf("NewDarwinRuntime: %v", err)
	}
	d := rt.(*DarwinRuntime)
	d.HomesRoot = t.TempDir()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	podName := "test-" + strconv.FormatInt(time.Now().UnixNano(), 36)
	pod, err := d.CreatePod(ctx, PodSpec{Name: podName})
	if err != nil {
		t.Fatalf("CreatePod: %v", err)
	}

	u, ok := d.userFor(podName)
	if !ok {
		t.Fatal("CreatePod did not track the pod's own user")
	}

	operatorOut, err := exec.CommandContext(ctx, "whoami").Output()
	if err != nil {
		t.Fatalf("whoami (operator): %v", err)
	}
	operator := strings.TrimSpace(string(operatorOut))

	var out bytes.Buffer
	exit, err := d.RunAgent(ctx, pod, AgentSpec{
		Name:    podName + "-agent",
		Command: []string{"/bin/sh", "-c", "whoami; echo \"$HOME\""},
		Stdout:  &out,
	})
	if err != nil {
		t.Fatalf("RunAgent: %v", err)
	}
	if exit.Code != 0 {
		t.Fatalf("RunAgent: exit %d, output: %s", exit.Code, out.String())
	}

	lines := strings.Split(strings.TrimRight(out.String(), "\n"), "\n")
	if len(lines) != 2 {
		t.Fatalf("whoami/$HOME: got %q", out.String())
	}
	gotUser, gotHome := lines[0], lines[1]

	if gotUser == operator || gotUser == "root" {
		t.Fatalf("the agent ran as %q, not its own short-lived user", gotUser)
	}
	if gotUser != u.name {
		t.Fatalf("the agent ran as %q, want the pod's own user %q", gotUser, u.name)
	}
	if gotHome != u.home {
		t.Fatalf("$HOME inside the run was %q, want the pod's own home %q", gotHome, u.home)
	}

	if err := d.Remove(ctx, pod); err != nil {
		t.Fatalf("Remove: %v", err)
	}

	listOut, err := exec.CommandContext(ctx, "dscl", ".", "-list", "/Users").Output()
	if err != nil {
		t.Fatalf("dscl -list /Users: %v", err)
	}
	for _, name := range strings.Split(string(listOut), "\n") {
		if strings.TrimSpace(name) == u.name {
			t.Fatalf("dscl . -list /Users still names %q after Remove", u.name)
		}
	}
	if _, err := os.Stat(u.home); !os.IsNotExist(err) {
		t.Fatalf("home directory %q still exists after Remove (stat err %v)", u.home, err)
	}
	if _, err := os.Stat(u.tmp); !os.IsNotExist(err) {
		t.Fatalf("temp directory %q still exists after Remove (stat err %v)", u.tmp, err)
	}
}
