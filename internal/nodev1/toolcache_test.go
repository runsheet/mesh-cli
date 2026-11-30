package nodev1

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"projectmesh.io/mesh-cli/internal/meshapi"
)

// TestTerraformCLIConfigDisablesCheckpointAndSetsPluginCache proves
// leaseCacheMounts' Terraform wiring (toolcache.go): the generated CLI
// config points plugin_cache_dir at the lease's tenant's own cache
// dir, disables Terraform's checkpoint phone-home and lets the cache
// serve a provider the lease's own dependency lock file does not yet
// name; the env it returns points TF_CLI_CONFIG_FILE at that file and
// backs disable_checkpoint up with CHECKPOINT_DISABLE for a terraform
// binary that reads the environment before it reads the config.
func TestTerraformCLIConfigDisablesCheckpointAndSetsPluginCache(t *testing.T) {
	root := t.TempDir()
	rt := &Runtime{WorkRoot: root, Logf: t.Logf}
	b := &meshapi.Brief{Tenant: "acme", LeaseID: "lease-1"}

	_, env := rt.leaseCacheMounts(b, rt.leaseDir("lease-1"))

	tc := NewTenantCache(root, CacheConfig{})
	dirs, err := tc.Dirs("acme")
	if err != nil {
		t.Fatalf("Dirs(acme): %v", err)
	}
	cacheDir := dirs.Terraform
	configPath := terraformCLIConfigPath(cacheDir)
	data, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatalf("terraform cli config %s: %v", configPath, err)
	}
	content := string(data)
	if !strings.Contains(content, fmt.Sprintf("plugin_cache_dir   = %q", cacheDir)) {
		t.Fatalf("cli config does not set plugin_cache_dir to %s:\n%s", cacheDir, content)
	}
	if !strings.Contains(content, "disable_checkpoint = true") {
		t.Fatalf("cli config does not disable checkpoint:\n%s", content)
	}
	if !strings.Contains(content, "plugin_cache_may_break_dependency_lock_file = true") {
		t.Fatalf("cli config does not allow the shared cache past the dependency lock file:\n%s", content)
	}

	var cliConfigEnv, checkpointEnv string
	for _, e := range env {
		if strings.HasPrefix(e, "TF_CLI_CONFIG_FILE=") {
			cliConfigEnv = e
		}
		if e == "CHECKPOINT_DISABLE=1" {
			checkpointEnv = e
		}
	}
	if cliConfigEnv != "TF_CLI_CONFIG_FILE="+configPath {
		t.Fatalf("TF_CLI_CONFIG_FILE=%q, want %q", cliConfigEnv, "TF_CLI_CONFIG_FILE="+configPath)
	}
	if checkpointEnv == "" {
		t.Fatalf("CHECKPOINT_DISABLE=1 missing from env: %v", env)
	}
}

// TestLeaseToolCacheMountsCountsHitsAndMisses proves
// leaseToolCacheMounts' own hit/miss bookkeeping (Status's ToolCache):
// the first lease of a tenant to open against that tenant's Terraform
// cache, empty so far, is a miss; a later lease of the SAME tenant
// opening once something is already in it is a hit. A different
// tenant's lease, even once the first tenant's cache is warm, is still
// a miss: its own cache dir is empty, proving the per-tenant isolation
// this item's fix exists for (no mount or env of one tenant's lease
// ever names another tenant's cache dir).
func TestLeaseToolCacheMountsCountsHitsAndMisses(t *testing.T) {
	root := t.TempDir()
	rt := &Runtime{WorkRoot: root, Logf: t.Logf}
	tc := NewTenantCache(root, CacheConfig{})

	acme, err := tc.Dirs("acme")
	if err != nil {
		t.Fatalf("Dirs(acme): %v", err)
	}

	rt.leaseToolCacheMounts(&meshapi.Brief{Tenant: "acme", LeaseID: "lease-1"}, acme.Terraform)
	st := rt.toolCacheStatus()
	if st.Misses != 1 || st.Hits != 0 {
		t.Fatalf("after the first (cold) lease: hits=%d misses=%d, want hits=0 misses=1", st.Hits, st.Misses)
	}

	// simulate the first lease's terraform init downloading a provider
	// into its tenant's own shared cache (what promoteLeaseCache would
	// have landed there once the lease ended)
	if err := os.WriteFile(filepath.Join(acme.Terraform, "provider.zip"), []byte("x"), 0o600); err != nil {
		t.Fatalf("seeding the cache: %v", err)
	}

	rt.leaseToolCacheMounts(&meshapi.Brief{Tenant: "acme", LeaseID: "lease-2"}, acme.Terraform)
	st = rt.toolCacheStatus()
	if st.Misses != 1 || st.Hits != 1 {
		t.Fatalf("after the second (warm, same tenant) lease: hits=%d misses=%d, want hits=1 misses=1", st.Hits, st.Misses)
	}

	// tenant globex's lease never sees acme's warm cache: its own cache
	// dir is still empty, so it is a miss, not a hit.
	globex, err := tc.Dirs("globex")
	if err != nil {
		t.Fatalf("Dirs(globex): %v", err)
	}
	rt.leaseToolCacheMounts(&meshapi.Brief{Tenant: "globex", LeaseID: "lease-3"}, globex.Terraform)
	st = rt.toolCacheStatus()
	if st.Misses != 2 || st.Hits != 1 {
		t.Fatalf("after a different tenant's (cold) lease: hits=%d misses=%d, want hits=1 misses=2", st.Hits, st.Misses)
	}
}

// TestToolCacheStatusReportsByteSize proves toolCacheStatus' byte size
// is every tenant's own Terraform cache dir's size on disk, combined,
// growing as leases fill them.
func TestToolCacheStatusReportsByteSize(t *testing.T) {
	root := t.TempDir()
	rt := &Runtime{WorkRoot: root, Logf: t.Logf}

	if st := rt.toolCacheStatus(); st.Bytes != 0 {
		t.Fatalf("an empty cache reports %d bytes, want 0", st.Bytes)
	}

	tc := NewTenantCache(root, CacheConfig{})
	dirs, err := tc.Dirs("acme")
	if err != nil {
		t.Fatalf("Dirs(acme): %v", err)
	}
	rt.leaseToolCacheMounts(&meshapi.Brief{Tenant: "acme", LeaseID: "lease-1"}, dirs.Terraform)
	payload := []byte(strings.Repeat("x", 4096))
	if err := os.WriteFile(filepath.Join(dirs.Terraform, "provider.zip"), payload, 0o600); err != nil {
		t.Fatalf("seeding the cache: %v", err)
	}

	st := rt.toolCacheStatus()
	if st.Bytes != int64(len(payload)) {
		t.Fatalf("toolCacheStatus().Bytes = %d, want %d", st.Bytes, len(payload))
	}
}

// TestWriteTerraformCLIConfigConcurrentLeasesDoNotRace proves
// writeTerraformCLIConfig safe for two leases preparing their pods at
// once (TestV1UpgradeAdoptsSidecarLeases in internal/commands found
// this racing in practice): concurrent callers writing the same
// configPath must each see a nil error, never the other's temp file
// renamed out from under them.
func TestWriteTerraformCLIConfigConcurrentLeasesDoNotRace(t *testing.T) {
	root := t.TempDir()
	configPath := filepath.Join(root, "cli-config.tfrc")

	const n = 20
	var wg sync.WaitGroup
	errs := make([]error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			errs[i] = writeTerraformCLIConfig(configPath, "/cache")
		}(i)
	}
	wg.Wait()

	for i, err := range errs {
		if err != nil {
			t.Fatalf("writer %d: %v", i, err)
		}
	}
	if _, err := os.ReadFile(configPath); err != nil {
		t.Fatalf("reading %s after concurrent writers: %v", configPath, err)
	}
}

// TestStatusReportsTheTerraformToolCache proves what `mesh node status`
// reads (Status's JSON, written by writeV1Status, and DrainLines): once
// a tenant's lease has opened against its own Terraform cache and
// filled it, both carry the cache's combined byte size and its
// hit/miss count.
func TestStatusReportsTheTerraformToolCache(t *testing.T) {
	root := t.TempDir()
	rt := &Runtime{WorkRoot: root, Logf: t.Logf}
	tc := NewTenantCache(root, CacheConfig{})
	dirs, err := tc.Dirs("acme")
	if err != nil {
		t.Fatalf("Dirs(acme): %v", err)
	}
	rt.leaseToolCacheMounts(&meshapi.Brief{Tenant: "acme", LeaseID: "lease-1"}, dirs.Terraform)
	if err := os.WriteFile(filepath.Join(dirs.Terraform, "provider.zip"), make([]byte, 2048), 0o600); err != nil {
		t.Fatalf("seeding the cache: %v", err)
	}
	rt.leaseToolCacheMounts(&meshapi.Brief{Tenant: "acme", LeaseID: "lease-2"}, dirs.Terraform)

	st := rt.Status()
	data, err := json.Marshal(st)
	if err != nil {
		t.Fatalf("marshal status: %v", err)
	}
	if want := `"tool_cache":{"bytes":2048,"hits":1,"misses":1}`; !strings.Contains(string(data), want) {
		t.Fatalf("status JSON %s lacks %s", data, want)
	}
	lines := strings.Join(st.DrainLines(time.Now()), "\n")
	if want := "Terraform tool cache: 2.0 KiB, 1 hit(s), 1 miss(es)."; !strings.Contains(lines, want) {
		t.Fatalf("status lines\n%s\nlack %q", lines, want)
	}
}
