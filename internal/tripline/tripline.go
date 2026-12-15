package tripline

// Build is the Reporter a runtime wires onto node.yaml's tripline:
// config: tripline.New, with a DSN it refuses logged through logf and
// reporting left off (ADR-034: "A DSN tripline.New refuses is logged
// and reporting is off; it never stops a start") rather than told back
// to the caller as an error that would stop it. A nil logf logs
// nothing. Every runtime that wires a Reporter onto its own node.yaml
// — the legacy node's and the v1 node's (nodev1.Runtime.Tripline)
// alike — shares this one fail-soft construction instead of each
// handling tripline.New's error itself.
func Build(cfg Config, nodeSlug, version string, logf func(string, ...any)) *Reporter {
	r, err := New(cfg, nodeSlug, version)
	if err != nil {
		if logf != nil {
			logf("tripline: %v; reporting off", err)
		}
		return &Reporter{node: nodeSlug}
	}
	return r
}
