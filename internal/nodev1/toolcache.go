package nodev1

// toolcache.go: each tenant's own Terraform plugin cache, mounted into
// its leases' pods the same way cachemount.go mounts a tenant's
// GOMODCACHE, npm cache and pnpm store — a read-only overlay whose
// lower is the tenant's shared cache dir and whose upper and work dirs
// are this lease's own, so two leases of the same tenant running at
// once each write without racing the other, and no mount or env of
// one lease ever names another lease's or another tenant's path.
//
// A Terraform plugin cache entry is not content-addressed the way a Go
// module or a GOCACHE entry is: it is addressed only by provider
// namespace/type/version/platform, a public, guessable path, not a
// hash of its own bytes. Sharing one cache dir across every tenant
// (as GOCACHE safely does) would let one tenant's lease plant an
// arbitrary package at that known path and have another tenant's
// later lease silently link and run it — so this cache gets the same
// per-tenant overlay and TenantCache.PromoteAll promotion step the
// gomod, npm and pnpm caches get, never GOCACHE's plain shared mount.
//
// Terraform's own CLI config (terraformCLIConfig) points a lease's
// `terraform` at its tenant's cache (plugin_cache_dir, the overlay's
// Target — the same path whichever lease of that tenant mounts it),
// turns off its checkpoint phone-home (disable_checkpoint, backed up
// by CHECKPOINT_DISABLE for a terraform binary that reads the
// environment before it reads the config) and lets the cache serve a
// provider the lease's own dependency lock file does not yet name
// (plugin_cache_may_break_dependency_lock_file) — safe here because
// the cache a lease trusts this way is its own tenant's alone, the
// same trust boundary its GOMODCACHE, npm cache and pnpm store already
// share, never another tenant's.

import (
	"fmt"
	"os"
	"path/filepath"

	"projectmesh.io/mesh-cli/internal/meshapi"
	"projectmesh.io/mesh-cli/internal/resources"
	"projectmesh.io/mesh-cli/internal/sandbox"
)

// terraformCLIConfigPath is the CLI config leaseToolCacheMounts
// generates for cacheDir — a tenant's own Terraform plugin cache dir —
// and every lease of that tenant's TF_CLI_CONFIG_FILE names: beside
// the cache dir itself, never under any one lease's own directory,
// since its content never varies lease to lease for that tenant — one
// file per tenant, made once, mounted read-only into every lease of
// that tenant.
func terraformCLIConfigPath(cacheDir string) string {
	return filepath.Join(filepath.Dir(cacheDir), "cli-config.tfrc")
}

// terraformCLIConfig is the CLI config's contents: cacheDir as its
// plugin_cache_dir, checkpoint off, and the lock-file override a
// tenant's own cache needs so a provider the cache already holds, but
// the lease's own dependency lock file does not yet name, is still
// served from it rather than re-downloaded.
func terraformCLIConfig(cacheDir string) string {
	return fmt.Sprintf(
		"plugin_cache_dir   = %q\ndisable_checkpoint = true\nplugin_cache_may_break_dependency_lock_file = true\n",
		cacheDir,
	)
}

// writeTerraformCLIConfig makes path's directory and writes the CLI
// config there, only when it does not already hold exactly that
// content: two leases racing to prepare it never see a half-written
// file, since each writes its own uniquely-named temp file before
// renaming it onto path — two concurrent renames onto the same path
// never collide on each other's temp file the way a single shared
// "path+.tmp" name would — and a node restart never rewrites a file no
// lease's mount depends on having changed.
func writeTerraformCLIConfig(path, cacheDir string) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("nodev1: terraform cli config: %w", err)
	}
	want := terraformCLIConfig(cacheDir)
	if got, err := os.ReadFile(path); err == nil && string(got) == want {
		return nil
	}
	tmp, err := os.CreateTemp(dir, filepath.Base(path)+".tmp-*")
	if err != nil {
		return fmt.Errorf("nodev1: terraform cli config: %w", err)
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write([]byte(want)); err != nil {
		tmp.Close()
		return fmt.Errorf("nodev1: terraform cli config: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("nodev1: terraform cli config: %w", err)
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		return fmt.Errorf("nodev1: terraform cli config: %w", err)
	}
	return nil
}

// leaseToolCacheMounts is the CLI config mount and environment that
// put a lease's pod on its tenant's Terraform plugin cache at
// cacheDir — cachemount.go's leaseCacheMounts, which makes the overlay
// mount itself (dirs.Terraform its lower, this lease's own upper and
// work dirs under leaseDir, never another lease's or another tenant's):
// a read-only bind of the generated CLI config, TF_CLI_CONFIG_FILE
// naming it and CHECKPOINT_DISABLE backing disable_checkpoint up. A
// CLI config that cannot be made is logged and left out — terraform
// runs cold rather than refusing the lease.
//
// It also updates the node's hit/miss count (Status's ToolCache,
// recordToolCacheProbe): a lease whose tenant's cache dir already
// holds at least one entry is a hit, one opening against an empty or
// not-yet-made cache dir is a miss. It is a reading of cacheDir's
// warmth at the moment this lease's pod opens, not a parse of what
// that lease's own `terraform init` goes on to do — the node cannot
// see inside the pod to tell a lease that never touches terraform
// apart from one that does.
func (r *Runtime) leaseToolCacheMounts(b *meshapi.Brief, cacheDir string) ([]sandbox.Mount, []string) {
	warm, err := dirHasEntries(cacheDir)
	if err != nil {
		r.logf("nodev1: lease %s: terraform cache: %v", b.LeaseID, err)
	}
	r.recordToolCacheProbe(warm)

	configPath := terraformCLIConfigPath(cacheDir)
	if err := writeTerraformCLIConfig(configPath, cacheDir); err != nil {
		r.logf("nodev1: lease %s: terraform cache: %v", b.LeaseID, err)
		return nil, nil
	}
	mounts := []sandbox.Mount{{Source: configPath, Target: configPath, ReadOnly: true}}
	env := []string{
		"TF_CLI_CONFIG_FILE=" + configPath,
		"CHECKPOINT_DISABLE=1",
	}
	return mounts, env
}

// dirHasEntries reports whether dir has at least one entry; a dir that
// does not exist yet has none, not an error.
func dirHasEntries(dir string) (bool, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, fmt.Errorf("nodev1: terraform cache: %w", err)
	}
	return len(entries) > 0, nil
}

// recordToolCacheProbe counts warm as a hit, a cold or unmade cache dir
// as a miss, toward the node's own lifetime count (toolCacheStatus).
func (r *Runtime) recordToolCacheProbe(warm bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if warm {
		r.toolCacheHits++
	} else {
		r.toolCacheMisses++
	}
}

// toolCacheStatus is every tenant's Terraform plugin cache dirs'
// combined byte size (resources.DirSize, summed) and this node's
// lifetime hit/miss count, for Status. It takes r.mu only to read the
// counters, never across the directory walk, so a large cache's
// DirSize never holds Status up for anything else locked on r.mu.
func (r *Runtime) toolCacheStatus() ToolCacheStatus {
	tc := r.TenantCache
	if tc == nil {
		tc = NewTenantCache(r.WorkRoot, CacheConfig{})
	}
	var bytes int64
	if entries, err := os.ReadDir(tc.Root); err == nil {
		for _, e := range entries {
			if !e.IsDir() {
				continue
			}
			if n, err := resources.DirSize(filepath.Join(tc.Root, e.Name(), "terraform")); err == nil {
				bytes += n
			}
		}
	}
	r.mu.Lock()
	hits, misses := r.toolCacheHits, r.toolCacheMisses
	r.mu.Unlock()
	return ToolCacheStatus{Bytes: bytes, Hits: hits, Misses: misses}
}
