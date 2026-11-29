package nodev1

// toolcache_integration_test.go proves, end to end, what toolcache.go
// exists for: TestTwoPodsReuseTerraformProviderCache runs a real
// `terraform init` for one small public provider under two leases of
// the same tenant, modelled on warmcache_integration_test.go's
// TestTwoSequentialLeasesReuseModuleCache, and shows the second needs
// no download at all, because promoteLeaseCache merged the first
// lease's overlay writes into the tenant's shared cache before the
// second started. TestCrossTenantToolCacheIsolation shows a second
// tenant's lease never reuses the first tenant's cached provider —
// the fix for this item's finding that a single, globally shared
// plugin cache let one tenant's lease plant a package another
// tenant's lease would silently trust and run, since a plugin cache
// entry is keyed only by provider namespace/type/version/platform, a
// public, guessable path, not a content hash.
//
// Run against the host's real terraform binary and filesystem, never
// a pod: leaseToolCacheMounts' mount is a plain read-only bind of a
// generated CLI config (cachemount_test.go's testRuntime, which has no
// container runtime either, so the overlay mount itself is never
// exercised here — only the CLI config and env a lease's pod would
// actually run with).
//
// Neither test mounts a real OverlayFS, for the same reason
// warmcache_integration_test.go's tests do not: a cold lease's
// effective plugin_cache_dir is simulated as its own overlay upper dir
// (where its downloads would really land, since the tenant's shared
// lower starts empty), and a lease starting warm, with nothing of its
// own yet written, as the tenant's shared lower dir directly (what it
// would transparently see through an empty overlay upper).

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

// terraformCacheEnv writes the CLI config leaseToolCacheMounts would
// generate for cacheDir and answers the env a lease's pod would
// actually run `terraform init` with.
func terraformCacheEnv(t *testing.T, cacheDir string) []string {
	t.Helper()
	configPath := terraformCLIConfigPath(cacheDir)
	if err := writeTerraformCLIConfig(configPath, cacheDir); err != nil {
		t.Fatalf("terraform cli config: %v", err)
	}
	return []string{"TF_CLI_CONFIG_FILE=" + configPath, "CHECKPOINT_DISABLE=1"}
}

func TestTwoPodsReuseTerraformProviderCache(t *testing.T) {
	if _, err := exec.LookPath("terraform"); err != nil {
		t.Skip("no terraform on PATH")
	}

	root := t.TempDir()
	tc := NewTenantCache(root, CacheConfig{})
	rt := &Runtime{WorkRoot: root, TenantCache: tc, Logf: t.Logf}
	const tenant = "acme"

	dirs, err := tc.Dirs(tenant)
	if err != nil {
		t.Fatalf("Dirs(%s): %v", tenant, err)
	}

	// Lease 1: cold. Its overlay upper dir (where a real write under an
	// overlay mount would land, since the tenant's shared lower starts
	// empty) is where this lease's terraform actually writes.
	leaseDir1 := rt.leaseDir("lease-1")
	mount1, err := rt.overlayMount(leaseDir1, "terraform", dirs.Terraform)
	if err != nil {
		t.Fatalf("overlayMount(lease-1): %v", err)
	}
	dir1 := t.TempDir()
	terraformModuleRequiringRandom(t, dir1)
	out1, err := terraformInit(t, dir1, terraformCacheEnv(t, mount1.Upper))
	if err != nil {
		t.Fatalf("lease 1 init: %v\n%s", err, out1)
	}
	if !strings.Contains(out1, "Installing hashicorp/random") {
		t.Fatalf("lease 1 (cold cache) should have installed the provider fresh, got:\n%s", out1)
	}

	// The lease ends: promote its overlay writes into the tenant's
	// shared cache, as work() does for a non-actor lease (lease.go,
	// promoteLeaseCache, called when a == nil).
	rt.promoteLeaseCache(&meshapi.Brief{Tenant: tenant, LeaseID: "lease-1"}, leaseDir1)

	// Lease 2: a later lease of the SAME tenant, starting from the warm
	// shared cache. Its own overlay upper is still empty, so what it
	// would see through the overlay is the tenant's shared lower
	// unchanged — dirs.Terraform itself.
	leaseDir2 := rt.leaseDir("lease-2")
	if _, err := rt.overlayMount(leaseDir2, "terraform", dirs.Terraform); err != nil {
		t.Fatalf("overlayMount(lease-2): %v", err)
	}
	dir2 := t.TempDir()
	terraformModuleRequiringRandom(t, dir2)
	out2, err := terraformInit(t, dir2, terraformCacheEnv(t, dirs.Terraform))
	if err != nil {
		t.Fatalf("lease 2 init: %v\n%s", err, out2)
	}
	if strings.Contains(out2, "Downloading") || strings.Contains(out2, "Installing hashicorp/random") {
		t.Fatalf("lease 2 should reuse the tenant's warm plugin cache with no download, got:\n%s", out2)
	}
}

func TestCrossTenantToolCacheIsolation(t *testing.T) {
	if _, err := exec.LookPath("terraform"); err != nil {
		t.Skip("no terraform on PATH")
	}

	root := t.TempDir()
	tc := NewTenantCache(root, CacheConfig{})
	rt := &Runtime{WorkRoot: root, TenantCache: tc, Logf: t.Logf}

	dirsA, err := tc.Dirs("acme")
	if err != nil {
		t.Fatalf("Dirs(acme): %v", err)
	}
	dirsB, err := tc.Dirs("globex")
	if err != nil {
		t.Fatalf("Dirs(globex): %v", err)
	}

	// Tenant acme's lease warms its own cache, exactly as lease 1 does
	// in TestTwoPodsReuseTerraformProviderCache.
	leaseDirA := rt.leaseDir("lease-a")
	mountA, err := rt.overlayMount(leaseDirA, "terraform", dirsA.Terraform)
	if err != nil {
		t.Fatalf("overlayMount(acme): %v", err)
	}
	dirA := t.TempDir()
	terraformModuleRequiringRandom(t, dirA)
	outA, err := terraformInit(t, dirA, terraformCacheEnv(t, mountA.Upper))
	if err != nil {
		t.Fatalf("tenant acme init: %v\n%s", err, outA)
	}
	if !strings.Contains(outA, "Installing hashicorp/random") {
		t.Fatalf("tenant acme (cold cache) should have installed the provider fresh, got:\n%s", outA)
	}
	rt.promoteLeaseCache(&meshapi.Brief{Tenant: "acme", LeaseID: "lease-a"}, leaseDirA)

	// Tenant acme's cache is now warm. Tenant globex's lease mounts its
	// own, separate overlay — never acme's — so it still has to
	// install the provider fresh: no mount or env of globex's ever
	// names acme's cache dir.
	leaseDirB := rt.leaseDir("lease-b")
	mountB, err := rt.overlayMount(leaseDirB, "terraform", dirsB.Terraform)
	if err != nil {
		t.Fatalf("overlayMount(globex): %v", err)
	}
	if mountB.Source == mountA.Source || mountB.Target == mountA.Target {
		t.Fatalf("tenant globex's overlay names tenant acme's cache dir: %+v vs %+v", mountB, mountA)
	}
	dirB := t.TempDir()
	terraformModuleRequiringRandom(t, dirB)
	outB, err := terraformInit(t, dirB, terraformCacheEnv(t, mountB.Upper))
	if err != nil {
		t.Fatalf("tenant globex init: %v\n%s", err, outB)
	}
	if !strings.Contains(outB, "Installing hashicorp/random") {
		t.Fatalf("tenant globex should not reuse tenant acme's cached provider; isolation broken. output:\n%s", outB)
	}
}
