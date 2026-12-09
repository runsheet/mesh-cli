package nodev1

// config.go: defaults for the per-tenant cache (cache.go), the way
// internal/resources/cachetrim.go names DefaultTrimEvery and
// DefaultTrimWait beside the type they bound; and for the pressure
// gate (pressure.go), the way valreserve.go names the validation
// reserve's own node.yaml block beside the type it bounds.

import (
	"fmt"
	"os"
	"path"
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

// DefaultMemoryFullAvg10Max is memory.pressure's `full` avg10 (every
// task, not just some, stalled on memory) PressureGate.Refuse reads
// as memory pressure when PressureSettings names no
// MemoryFullAvg10Max of its own.
const DefaultMemoryFullAvg10Max = 5.0

// DefaultCPUSomeAvg10Max is cpu.pressure's `some` avg10
// PressureGate.Refuse reads as CPU pressure when PressureSettings
// names no CPUSomeAvg10Max of its own.
const DefaultCPUSomeAvg10Max = 40.0

// DefaultPressureSustained is how long a reading must stay over its
// threshold before PressureGate.Refuse gates on it, when
// PressureSettings names no Sustained of its own — long enough that a
// brief spike never gates.
const DefaultPressureSustained = 30 * time.Second

// DefaultMaxFrozen is how long freeze.go leaves a lease frozen before
// handing it back infrastructure, when PressureSettings names no
// MaxFrozen of its own: long enough that a lease survives a pressure
// spell this node can actually relieve, short enough that a host stuck
// hot does not sit on a job's place forever.
const DefaultMaxFrozen = 20 * time.Minute

// PressureSettings is v1.pressure's settings (ReadPressureSettings):
// pressure.go's admission gate's thresholds and sustained window,
// PressurePriority's ranking of which kind pays for sustained
// pressure first, and each kind's Freezable flag — whether a later
// item's freeze (pausing a running lease to relieve pressure, rather
// than refusing a new one) may ever touch a lease of that kind. Each
// numeric field left zero takes its Default; FreezableKinds left nil
// answers every kind unfreezable (Freezable).
type PressureSettings struct {
	MemoryFullAvg10Max float64
	CPUSomeAvg10Max    float64
	Sustained          time.Duration
	// Priority is PressurePriority: kind names, lowest priority
	// first. Sustained pressure refuses only Priority[0] — every
	// other kind, named in Priority or not, is left alone. Empty
	// ties every kind but the node's own validation kinds
	// (PressureGate.ValidationKinds) for lowest, and all of them are
	// refused alike.
	Priority []string
	// FreezableKinds is v1.pressure.freezable: a kind name's entry,
	// true, says a later item's freeze may pause a running lease of
	// that kind; absent, Freezable answers false — the node's own
	// harness/session kinds ("claude-code", "codex") included, same
	// as any job kind.
	FreezableKinds map[string]bool
	// MaxFrozen is how long freeze.go leaves a lease frozen before
	// handing it back cause infrastructure, rather than leaving it
	// paused indefinitely. DefaultMaxFrozen when zero.
	MaxFrozen time.Duration
}

func (s PressureSettings) memoryMax() float64 {
	if s.MemoryFullAvg10Max > 0 {
		return s.MemoryFullAvg10Max
	}
	return DefaultMemoryFullAvg10Max
}

func (s PressureSettings) cpuMax() float64 {
	if s.CPUSomeAvg10Max > 0 {
		return s.CPUSomeAvg10Max
	}
	return DefaultCPUSomeAvg10Max
}

func (s PressureSettings) sustainedFor() time.Duration {
	if s.Sustained > 0 {
		return s.Sustained
	}
	return DefaultPressureSustained
}

// Freezable is whether kind's FreezableKinds entry is true; false
// with no entry, or with FreezableKinds nil — so no kind is frozen
// until an operator's v1.pressure.freezable names it.
func (s PressureSettings) Freezable(kind string) bool {
	return s.FreezableKinds[path.Base(kind)]
}

func (s PressureSettings) maxFrozen() time.Duration {
	if s.MaxFrozen > 0 {
		return s.MaxFrozen
	}
	return DefaultMaxFrozen
}

// thawMemoryMax and thawCPUMax are half memoryMax/cpuMax: the freeze
// watcher's own floor for thawing a frozen lease, well under the
// admission gate's own threshold so a reading that merely dipped under
// the admission floor does not thaw a lease only to have the next
// reading refreeze it.
func (s PressureSettings) thawMemoryMax() float64 { return s.memoryMax() / 2 }
func (s PressureSettings) thawCPUMax() float64    { return s.cpuMax() / 2 }

// thawSustainedFor is double sustainedFor: thawing waits for a longer
// calm than admission waits for a pressure spell, so a lease is not
// thawed only to be refrozen a few seconds later.
func (s PressureSettings) thawSustainedFor() time.Duration { return 2 * s.sustainedFor() }

type nodeYAMLPressure struct {
	V1 struct {
		Pressure *struct {
			MemoryFullAvg10Max *float64        `yaml:"memory_full_avg10_max"`
			CPUSomeAvg10Max    *float64        `yaml:"cpu_some_avg10_max"`
			Sustained          string          `yaml:"sustained"`
			Priority           []string        `yaml:"priority"`
			Freezable          map[string]bool `yaml:"freezable"`
			MaxFrozen          string          `yaml:"max_frozen"`
		} `yaml:"pressure"`
	} `yaml:"v1"`
}

// ReadPressureSettings is def with every field node.yaml's
// `v1.pressure` sets substituted for its own; def itself when the
// file or the block is missing. Sustained parses as a Go duration
// string ("30s"); an unparsable one is refused and def is answered
// with the error.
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
	if p.MemoryFullAvg10Max != nil {
		out.MemoryFullAvg10Max = *p.MemoryFullAvg10Max
	}
	if p.CPUSomeAvg10Max != nil {
		out.CPUSomeAvg10Max = *p.CPUSomeAvg10Max
	}
	if p.Sustained != "" {
		d, err := time.ParseDuration(p.Sustained)
		if err != nil {
			return def, fmt.Errorf("v1.pressure.sustained: %w", err)
		}
		out.Sustained = d
	}
	if p.Priority != nil {
		out.Priority = p.Priority
	}
	if p.Freezable != nil {
		out.FreezableKinds = p.Freezable
	}
	if p.MaxFrozen != "" {
		d, err := time.ParseDuration(p.MaxFrozen)
		if err != nil {
			return def, fmt.Errorf("v1.pressure.max_frozen: %w", err)
		}
		out.MaxFrozen = d
	}
	return out, nil
}
