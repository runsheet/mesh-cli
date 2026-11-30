package nodev1

import (
	"testing"
	"time"
)

// dependencyFetchRefusedSuite's one lint suite fails, its own output
// naming a dependency fetch refused by proxy.golang.org — the same
// words validate.ClassifyDependencyFetchRefusal reads a step's
// EnvironmentKindOf failures by, no go test -json events needed.
const dependencyFetchRefusedSuite = "suites:\n  - name: fetch\n    kind: lint\n    command: \"echo proxy.golang.org refused Forbidden 1>&2; exit 1\"\n"

// A validation whose step's own output names a dependency fetch
// refused by its host counts that host on `mesh node status` for the
// next 24 hours, then ages it out silently once the clock moves past
// that window — nothing marks the moment it goes (goal
// a-refused-module-or-package-or-tool-fetch-fails-its-step-as-infrastructure).
func TestStatusCountsARefusedDependencyFetchForADayThenAgesItOut(t *testing.T) {
	sess := &stubSession{result: SessionResult{SessionID: "sess-unused"}}
	g := newRig(t, sess)
	clock := &fakeClock{t: time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)}
	g.rt.now = clock.now

	lease := runChain(t, g, map[string]string{".runsheet/validate.yml": dependencyFetchRefusedSuite})
	if g.fake.Ended(lease) != "finish" {
		t.Fatalf("lease %s ended %q; hand-backs %+v; fails %+v", lease, g.fake.Ended(lease), g.fake.Calls("hand-back"), g.fake.Calls("fail"))
	}
	finish := finishOf(t, g)
	if finish["green"] != false {
		t.Fatalf("green %v, want false: %+v", finish["green"], finish)
	}

	hosts := g.rt.Status().RefusedHosts
	if len(hosts) != 1 || hosts[0].Host != "proxy.golang.org" || hosts[0].Count != 1 {
		t.Fatalf("Status().RefusedHosts = %+v, want one proxy.golang.org at count 1", hosts)
	}

	clock.add(25 * time.Hour)
	if hosts := g.rt.Status().RefusedHosts; len(hosts) != 0 {
		t.Fatalf("Status().RefusedHosts = %+v after 25h, want none: the refusal should have aged out", hosts)
	}
}
