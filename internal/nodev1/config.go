package nodev1

// config.go: defaults for the per-tenant cache (cache.go) and the
// admission gate's pressure settings (pressure.go), the way
// internal/resources/cachetrim.go names DefaultTrimEvery and
// DefaultTrimWait beside the type they bound.

import (
	"os"
	"path/filepath"
	"time"

	"gopkg.in/yaml.v3"
)

// DefaultTenantCacheMaxBytes is the per-tenant cap Trim holds each of
// GoMod, Npm and Pnpm under when the runtime names none of its own.
const DefaultTenantCacheMaxBytes = 2 << 30 // 2 GiB

// CacheConfig is the per-tenant cache's settings: Root, under the
// node's work root when empty, and MaxBytes, DefaultTenantCacheMaxBytes
// when <= 0.
type CacheConfig struct {
	Root     string
	MaxBytes int64
}

// NewTenantCache answers a TenantCache for workRoot and cfg, with
// CacheConfig's defaults applied.
func NewTenantCache(workRoot string, cfg CacheConfig) *TenantCache {
	root := cfg.Root
	if root == "" {
		root = filepath.Join(workRoot, "tenant-cache")
	}
	maxBytes := cfg.MaxBytes
	if maxBytes <= 0 {
		maxBytes = DefaultTenantCacheMaxBytes
	}
	return &TenantCache{Root: root, MaxBytes: maxBytes}
}

// nodeYAMLPressure is node.yaml's `v1.pressure` block: every field a
// pointer (or, for Priority and FreezableKinds, read only when the
// key is present) so ReadPressureSettings substitutes only what the
// file actually sets, def's own value otherwise.
type nodeYAMLPressure struct {
	V1 struct {
		Pressure *struct {
			CPUSomeAvg10Max *float64        `yaml:"cpu_some_avg10_max"`
			MemFullAvg10Max *float64        `yaml:"mem_full_avg10_max"`
			Window          *string         `yaml:"window"`
			Priority        []string        `yaml:"priority"`
			CPUFloor        *string         `yaml:"cpu_floor"`
			MemFloor        *string         `yaml:"mem_floor"`
			Freezable       map[string]bool `yaml:"freezable"`
		} `yaml:"pressure"`
	} `yaml:"v1"`
}

// ReadPressureSettings is def with every field node.yaml's
// `v1.pressure` sets substituted for its own; def itself when the
// file or the block is missing, or when `window` does not parse as a
// duration.
func ReadPressureSettings(file string, def PressureSettings) (PressureSettings, error) {
	b, err := os.ReadFile(file)
	if err != nil {
		if os.IsNotExist(err) {
			return def, nil
		}
		return def, err
	}
	var cfg nodeYAMLPressure
	if err := yaml.Unmarshal(b, &cfg); err != nil {
		return def, err
	}
	p := cfg.V1.Pressure
	if p == nil {
		return def, nil
	}
	out := def
	if p.CPUSomeAvg10Max != nil {
		out.CPUSomeAvg10Max = *p.CPUSomeAvg10Max
	}
	if p.MemFullAvg10Max != nil {
		out.MemFullAvg10Max = *p.MemFullAvg10Max
	}
	if p.Window != nil {
		d, err := time.ParseDuration(*p.Window)
		if err != nil {
			return def, err
		}
		out.Window = d
	}
	if p.Priority != nil {
		out.Priority = PressurePriority(p.Priority)
	}
	if p.CPUFloor != nil {
		out.CPUFloor = *p.CPUFloor
	}
	if p.MemFloor != nil {
		out.MemFloor = *p.MemFloor
	}
	if p.Freezable != nil {
		out.FreezableKinds = p.Freezable
	}
	return out, nil
}
