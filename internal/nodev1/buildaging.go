package nodev1

import (
	"fmt"
	"os"
	"time"

	"gopkg.in/yaml.v3"
)

// How long a Build ask waits behind a waiting gate validation before
// the scheduler grants it anyway (Scheduler.BuildAging,
// scheduler/buildgate.go), so a gate backlog that never clears cannot
// starve every build behind it forever (goal
// a-waiting-gate-validation-goes-ahead-of-new-builds-on-the-node-8):
// `mesh node run --build-aging`, or node.yaml's `v1.build_aging`, which
// wins over the flag. 20 minutes by default; "0" or "off" never ages a
// build past a gate.

// DefaultBuildAging is the flag's own default.
const DefaultBuildAging = 20 * time.Minute

type nodeYAMLBuildAging struct {
	V1 struct {
		BuildAging *string `yaml:"build_aging"`
	} `yaml:"v1"`
}

// ReadBuildAging is node.yaml's v1.build_aging when it sets one, else
// def (the flag's value); "0" or "off" either way is no aging at all.
func ReadBuildAging(file string, def time.Duration) (time.Duration, error) {
	b, err := os.ReadFile(file)
	if err != nil {
		if os.IsNotExist(err) {
			return def, nil
		}
		return def, err
	}
	var cfg nodeYAMLBuildAging
	if err := yaml.Unmarshal(b, &cfg); err != nil {
		return def, err
	}
	if cfg.V1.BuildAging == nil {
		return def, nil
	}
	v := *cfg.V1.BuildAging
	if v == "" || v == "0" || v == "off" {
		return 0, nil
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		return def, fmt.Errorf("v1.build_aging %q: %w", v, err)
	}
	return d, nil
}
