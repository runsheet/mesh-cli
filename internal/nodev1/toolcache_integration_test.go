package nodev1

// toolcache_integration_test.go proves, end to end, what toolcache.go
// exists for: TestTwoPodsReuseTerraformProviderCache runs a real
// `terraform init` for one small public provider under two separate
// leases and shows the second needs no download at all, because the
// plugin cache dir leaseToolCacheMounts wires in is the one shared
// path for every lease, not an overlay with a separate upper per
// lease (unlike cachemount.go's tenant caches, the Go build cache's
// own precedent, cachemount.go's buildCacheDir).
//
// Run against the host's real terraform binary and filesystem, never
// a pod: leaseToolCacheMounts' mount is a plain read-write bind
// (cachemount_test.go's testRuntime, which has no container runtime
// either), so its env alone is enough to prove the cache itself works
// the way every lease's pod would use it.

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"projectmesh.io/mesh-cli/internal/meshapi"
)

// terraformModuleRequiringRandom writes a module under dir that
// requires hashicorp/random — a small, stable, dependency-free public
// provider — so a cold cache prints "Installing hashicorp/random" and
// a warm one does not.
func terraformModuleRequiringRandom(t *testing.T, dir string) {
	t.Helper()
	cfg := `terraform {
  required_providers {
    random = {
      source  = "hashicorp/random"
      version = "~> 3.6"
    }
  }
}
`
	if err := os.WriteFile(filepath.Join(dir, "main.tf"), []byte(cfg), 0o600); err != nil {
		t.Fatalf("main.tf: %v", err)
	}
}

// terraformInit runs `terraform init` at dir with env added to the
// test process's own environment, answering its combined output.
func terraformInit(t *testing.T, dir string, env []string) (string, error) {
	t.Helper()
	cmd := exec.CommandContext(context.Background(), "terraform", "init", "-input=false", "-no-color")
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), env...)
	b, err := cmd.CombinedOutput()
	return string(b), err
}

func TestTwoPodsReuseTerraformProviderCache(t *testing.T) {
	if _, err := exec.LookPath("terraform"); err != nil {
		t.Skip("no terraform on PATH")
	}

	root := t.TempDir()
	rt := &Runtime{WorkRoot: root, Logf: t.Logf}

	// Lease 1: the shared cache starts empty.
	_, env1 := rt.leaseToolCacheMounts(&meshapi.Brief{Tenant: "acme", LeaseID: "lease-1"})
	dir1 := t.TempDir()
	terraformModuleRequiringRandom(t, dir1)
	out1, err := terraformInit(t, dir1, env1)
	if err != nil {
		t.Fatalf("lease 1 init: %v\n%s", err, out1)
	}
	if !strings.Contains(out1, "Installing hashicorp/random") {
		t.Fatalf("lease 1 (cold cache) should have installed the provider fresh, got:\n%s", out1)
	}

	// Lease 2: a different lease, of a different tenant, mounting the
	// same shared cache dir leaseToolCacheMounts always answers — no
	// promotion step, unlike the tenant-scoped overlays.
	_, env2 := rt.leaseToolCacheMounts(&meshapi.Brief{Tenant: "globex", LeaseID: "lease-2"})
	dir2 := t.TempDir()
	terraformModuleRequiringRandom(t, dir2)
	out2, err := terraformInit(t, dir2, env2)
	if err != nil {
		t.Fatalf("lease 2 init: %v\n%s", err, out2)
	}
	if strings.Contains(out2, "Downloading") || strings.Contains(out2, "Installing hashicorp/random") {
		t.Fatalf("lease 2 should reuse the shared plugin cache with no download, got:\n%s", out2)
	}
}
