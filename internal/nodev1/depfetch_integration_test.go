package nodev1

// depfetch_integration_test.go proves, end to end, what
// validate.ClassifyDependencyFetchRefusal exists for (goal
// a-refused-module-or-package-or-tool-fetch-fails-its-step-as-infrastructure):
// a real `go build` needing a module it does not already have, with its
// fetch refused by a CONNECT proxy standing in for the relay's own
// egress refusal (ADR-045, egress.InjectRule's hosts), fails its step
// ClassInfrastructure, naming the refused host — never the code's own
// failure. Guarded the way warmcache_integration_test.go's tests are:
// skipped with no `go` on PATH, no container runtime needed since
// nothing here runs in a pod.

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"projectmesh.io/mesh-cli/internal/validate"
)

// refusingConnectProxy answers every CONNECT with 403 Forbidden,
// never tunnelling anywhere: Go's own http.Transport, told of it
// through HTTPS_PROXY, reads the non-200 CONNECT response's status
// line alone and discards its body, so the module fetch's error names
// only "Forbidden" — the proxy's own why never reaches the client, the
// same shape a real refused host leaves in a step's output.
func refusingConnectProxy(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "refused", http.StatusForbidden)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// filteredEnv is base less any variable named (case-insensitively) in
// drop, so overriding HTTPS_PROXY (and its lowercase form, which Go's
// own proxy lookup also honours) actually takes hold rather than
// losing to a value this process already inherited.
func filteredEnv(base []string, drop ...string) []string {
	out := make([]string, 0, len(base))
	for _, kv := range base {
		name, _, _ := strings.Cut(kv, "=")
		keep := true
		for _, d := range drop {
			if strings.EqualFold(name, d) {
				keep = false
				break
			}
		}
		if keep {
			out = append(out, kv)
		}
	}
	return out
}

func TestRefusedModuleFetchIsInfrastructure(t *testing.T) {
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("no go on PATH")
	}

	proxy := refusingConnectProxy(t)

	dir := t.TempDir()
	buildModuleDir(t, dir)

	env := filteredEnv(os.Environ(), "HTTPS_PROXY", "https_proxy", "HTTP_PROXY", "http_proxy", "NO_PROXY", "no_proxy", "GOPROXY", "GOFLAGS", "GOSUMDB", "GOMODCACHE")
	env = append(env,
		"HTTPS_PROXY="+proxy.URL,
		"https_proxy="+proxy.URL,
		"GOFLAGS=-mod=mod",
		"GOSUMDB=off",
		"GOMODCACHE="+t.TempDir(),
	)

	step := validate.Step{Name: "build", Kind: validate.KindBuild, Command: "go build -o out .", Timeout: 30 * time.Second}
	runner := validate.HostRunner{Dir: dir, Env: env}
	results, err := validate.Run(context.Background(), []validate.Step{step}, runner, validate.Options{Dir: dir})
	if err != nil {
		t.Fatalf("validate.Run: %v", err)
	}
	if len(results) != 1 {
		t.Fatalf("validate.Run: %d results, want 1", len(results))
	}
	sr := results[0]
	if sr.ExitCode == 0 {
		t.Fatalf("build should have failed to fetch the module through a refusing proxy, exited 0:\n%s", sr.Output)
	}
	if sr.Class != validate.ClassInfrastructure {
		t.Fatalf("Class = %q, want %q; output:\n%s", sr.Class, validate.ClassInfrastructure, sr.Output)
	}
	if !strings.Contains(sr.Reason, "proxy.golang.org") {
		t.Fatalf("Reason = %q, does not name proxy.golang.org; output:\n%s", sr.Reason, sr.Output)
	}
}
