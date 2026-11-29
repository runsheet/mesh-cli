package nodev1

// toolcache.go: a shared Terraform plugin cache mounted into every
// lease's pod (goal a-v1-lease-starts-from-a-warm-cache), the same
// precedent cachemount.go's buildCacheDir set for GOCACHE: a downloaded
// provider package is identical bytes whichever tenant's lease
// downloaded it, so it needs no per-tenant overlay and no promotion
// step — one plain read-write mount, made once, shared by every
// tenant's every lease.
//
// Terraform's own CLI config (terraformCLIConfig) points every lease's
// `terraform` at the shared cache (plugin_cache_dir), turns off its
// checkpoint phone-home (disable_checkpoint, backed up by
// CHECKPOINT_DISABLE for a terraform binary that reads the environment
// before it reads the config) and lets the cache serve a provider the
// lease's own dependency lock file does not yet name
// (plugin_cache_may_break_dependency_lock_file) — the shape Terraform's
// own docs ask of a shared plugin cache.

import (
	"fmt"
	"os"
	"path/filepath"

	"projectmesh.io/mesh-cli/internal/meshapi"
	"projectmesh.io/mesh-cli/internal/resources"
	"projectmesh.io/mesh-cli/internal/sandbox"
)

// terraformCacheDir is the node's one Terraform plugin cache: ToolCache,
// else WorkRoot/tool-cache/terraform — the path every lease mounts
// read-write, BuildCache's own precedent (buildCacheDir).
func (r *Runtime) terraformCacheDir() string {
	if r.ToolCache != "" {
		return r.ToolCache
	}
	return filepath.Join(r.WorkRoot, "tool-cache", "terraform")
}

// terraformCLIConfigPath is the CLI config leaseToolCacheMounts
// generates and every lease's TF_CLI_CONFIG_FILE names: beside the
// cache dir itself, never under any one lease's own directory, since
// its content never varies lease to lease — one file, made once,
// mounted into every lease the same read-only way the cache dir is
// mounted read-write.
func (r *Runtime) terraformCLIConfigPath() string {
	return filepath.Join(filepath.Dir(r.terraformCacheDir()), "cli-config.tfrc")
}

// terraformCLIConfig is the CLI config's contents: cacheDir as its
// plugin_cache_dir, checkpoint off, and the lock-file override a shared
// cache needs so a provider the cache already holds, but the lease's
// own dependency lock file does not yet name, is still served from it
// rather than re-downloaded.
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

// leaseToolCacheMounts is the mount and environment that puts a
// lease's pod on the node's one shared Terraform plugin cache: a plain
// read-write bind of the cache dir (never an overlay, and never scoped
// to the lease's tenant) and a read-only bind of its CLI config,
// TF_CLI_CONFIG_FILE naming it and CHECKPOINT_DISABLE backing
// disable_checkpoint up. A cache dir or CLI config that cannot be made
// is logged and left out — terraform runs cold rather than refusing
// the lease.
//
// Every call also updates the node's hit/miss count (Status's
// ToolCache, recordToolCacheProbe): a lease whose pod opens against a
// cache dir that already holds at least one entry is a hit, one
// opening against an empty or not-yet-made cache dir is a miss. It is a
// reading of the shared cache's warmth at the moment this lease's pod
// opens, not a parse of what that lease's own `terraform init` goes on
// to do — the node cannot see inside the pod to tell a lease that never
// touches terraform apart from one that does.
func (r *Runtime) leaseToolCacheMounts(b *meshapi.Brief) ([]sandbox.Mount, []string) {
	cacheDir := r.terraformCacheDir()
	warm, err := dirHasEntries(cacheDir)
	if err != nil {
		r.logf("nodev1: lease %s: terraform cache: %v", b.LeaseID, err)
	}
	r.recordToolCacheProbe(warm)

	if err := os.MkdirAll(cacheDir, 0o700); err != nil {
		r.logf("nodev1: lease %s: terraform cache: %v", b.LeaseID, err)
		return nil, nil
	}
	mounts := []sandbox.Mount{{Source: cacheDir, Target: cacheDir}}

	configPath := r.terraformCLIConfigPath()
	if err := writeTerraformCLIConfig(configPath, cacheDir); err != nil {
		r.logf("nodev1: lease %s: terraform cache: %v", b.LeaseID, err)
		return mounts, nil
	}
	mounts = append(mounts, sandbox.Mount{Source: configPath, Target: configPath, ReadOnly: true})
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

// toolCacheStatus is the Terraform plugin cache's current byte size
// (resources.DirSize) and this node's lifetime hit/miss count, for
// Status. It takes r.mu only to read the counters, never across the
// directory walk, so a large cache's DirSize never holds Status up for
// anything else locked on r.mu.
func (r *Runtime) toolCacheStatus() ToolCacheStatus {
	bytes, err := resources.DirSize(r.terraformCacheDir())
	if err != nil {
		bytes = 0
	}
	r.mu.Lock()
	hits, misses := r.toolCacheHits, r.toolCacheMisses
	r.mu.Unlock()
	return ToolCacheStatus{Bytes: bytes, Hits: hits, Misses: misses}
}
