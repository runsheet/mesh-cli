package nodev1

import (
	"context"
	"fmt"
	"path"
	"strings"
	"sync"
	"testing"
	"time"

	"projectmesh.io/mesh-cli/internal/meshapi"
	"projectmesh.io/mesh-cli/internal/scheduler"
	"projectmesh.io/mesh-cli/internal/validate"
)

// validationBrief, lanesOf and leaseOf are shared fixtures for tests
// of lane admission (admit.go, lanes.go) and lease usage tracking
// (usage.go) below and in admit_noroom_test.go, admiton_test.go,
// hostreport_test.go and learnedrequest_test.go.

func validationBrief(id, subject, repo string) *meshapi.Brief {
	return &meshapi.Brief{LeaseID: id, JobID: "job-" + id, Kind: "runsheet/validate", Subject: meshapi.Subject{Type: subject, ID: id},
		Code: &meshapi.Code{Repo: meshapi.Repo{FullName: repo}}, Resources: meshapi.Resources{CPUs: 4, MemGB: 8}}
}

func lanesOf(prefix string, n int, cpus float64, mem string) []validate.LaneSize {
	out := make([]validate.LaneSize, n)
	for i := range out {
		out[i] = validate.LaneSize{Name: fmt.Sprintf("%s-%d", prefix, i), Resources: validate.Resources{CPUs: cpus, Memory: mem}}
	}
	return out
}

func leaseOf(id string) *meshapi.Lease { return &meshapi.Lease{LeaseID: id, RenewEveryS: 30} }

// fakeMeter is a UsageMeter whose containers each use cores CPUs from
// their first reading on, and hold mem now and peak bytes.
type fakeMeter struct {
	mu    sync.Mutex
	first time.Time
	// containers by name: cores, now, peak
	cs map[string][3]float64
}

func (m *fakeMeter) Read(context.Context) ([]ContainerUse, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := time.Now()
	if m.first.IsZero() {
		m.first = now
	}
	var out []ContainerUse
	for name, c := range m.cs {
		out = append(out, ContainerUse{Name: name, CPUUsec: uint64(c[0] * 1e6 * now.Sub(m.first).Seconds()), MemNow: uint64(c[1]), MemPeak: uint64(c[2])})
	}
	return out, nil
}

// Two leases of a kind run at once, their containers read while they
// run; once they finish, the node's report has the kind's CPU and
// memory peaks and that two ran at once.
func TestLeasePeaksAreRecordedByKind(t *testing.T) {
	sess := &stubSession{calls: []string{"conform/submit"}, hold: make(chan struct{})}
	g := newRig(t, sess)
	g.rt.Once = false
	g.rt.Node.CapacityTotal = meshapi.Capacity{CPUs: 16, MemGB: 32}
	g.rt.Scheduler = scheduler.New(scheduler.Capacity{CPUs: 16, MemGB: 32})
	meter := &fakeMeter{cs: map[string][3]float64{}}
	g.rt.Meter = meter
	g.offer(t, func(b *meshapi.Brief) { b.Resources = meshapi.Resources{CPUs: 2, MemGB: 4} })
	g.offer(t, func(b *meshapi.Brief) { b.Resources = meshapi.Resources{CPUs: 2, MemGB: 4} })
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	done := make(chan error, 1)
	go func() { done <- g.rt.Run(ctx) }()
	waitFor(t, "both sessions", func() bool { return len(sess.specsSoFar()) == 2 })

	st := g.rt.Status()
	if len(st.Leases) != 2 {
		t.Fatalf("%d leases running, want 2", len(st.Leases))
	}
	kind := path.Base(st.Leases[0].Kind)
	const gib = 1 << 30
	meter.mu.Lock()
	// one lease: an agent of 2 cpus with a 3 GiB peak; the other: an
	// agent and a postgres, 5 GiB held together at once
	meter.cs[PodName(st.Leases[0].LeaseID)+"-agent"] = [3]float64{2, 1 * gib, 3 * gib}
	meter.cs[PodName(st.Leases[1].LeaseID)+"-agent"] = [3]float64{1, 3 * gib, 3.5 * gib}
	meter.cs[PodName(st.Leases[1].LeaseID)+"-postgres"] = [3]float64{0.5, 2 * gib, 2 * gib}
	meter.cs["someone-elses-container"] = [3]float64{40, 100 * gib, 100 * gib}
	meter.mu.Unlock()
	g.rt.readPeaks(ctx)
	time.Sleep(300 * time.Millisecond)
	g.rt.readPeaks(ctx)

	close(sess.hold)
	waitFor(t, "both finishes", func() bool { return len(g.fake.Calls("finish")) == 2 })
	waitFor(t, "both leases out of the registry", func() bool { return g.rt.leases.Len() == 0 })
	var u *KindUsage
	for _, k := range g.rt.Status().Usage {
		if k.Kind == kind {
			u = &k
		}
	}
	if u == nil {
		t.Fatalf("the report has no usage of kind %s: %+v", kind, g.rt.Status().Usage)
	}
	if u.Ended != 2 || u.Running != 0 || u.MaxAtOnce != 2 || u.Measured != 2 {
		t.Fatalf("usage %+v, want 2 ended, 2 at once, 2 measured", *u)
	}
	if u.CPUMax < 1.8 || u.CPUMax > 2.2 || u.CPUP50 < 1.3 || u.CPUP50 > 1.7 {
		t.Fatalf("cpu peaks %+v, want the highest about 2 and the median about 1.5 cores", *u)
	}
	if u.MemGBMax != 5 || u.MemGBP50 != 3 {
		t.Fatalf("memory peaks %+v, want the highest 5 GB (two containers at once) and the median 3", *u)
	}
	if lines := strings.Join(g.rt.Status().DrainLines(time.Now()), "\n"); !strings.Contains(lines, kind+"  2 ended, 0 running, 2 at most at once; 2 measured") {
		t.Fatalf("mesh node status does not report the kind's usage:\n%s", lines)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the runtime did not stop")
	}
}

// A lease's first reading is a baseline: the CPU its containers used
// before it (a lease adopted across a restart, its containers hours
// old) is never read as one window's, and the next reading's window is
// what it used since.
func TestALeasesFirstReadingIsABaseline(t *testing.T) {
	var p leasePeaks
	t0 := time.Now()
	// adopted: an agent that has used 2 hours of CPU since long before
	p.add(t0, []ContainerUse{{Name: "a", CPUUsec: 7200e6, MemNow: 1 << 30}})
	if p.cpu != 0 || p.mem != 1<<30 {
		t.Fatalf("after the first reading: cpu %g, mem %d; want no cpu, the memory read", p.cpu, p.mem)
	}
	// 10 s later it has used 20 s more: 2 cores; a step started since
	// used 5 s: half a core
	p.add(t0.Add(10*time.Second), []ContainerUse{{Name: "a", CPUUsec: 7220e6}, {Name: "step", CPUUsec: 5e6}})
	if p.cpu < 2.49 || p.cpu > 2.51 {
		t.Fatalf("cpu peak %g after the second reading, want 2.5 cores", p.cpu)
	}
}
