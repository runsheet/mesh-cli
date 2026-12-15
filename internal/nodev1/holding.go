package nodev1

import (
	"fmt"
	"math"
	"strings"
	"time"
)

// The node's holding report: `mesh node status` names every ask
// waiting for the scheduler's room, and what each kind's leases used.
// The node draws no reserve of its own for a lease it is given (Mesh's
// own take alone decides that), so the only asks that ever wait here
// are run_suite's own lanes (reserveLanes/TakeAllYielding, admit.go,
// lanes.go) sizing room within a lease already held.

// holding is the scheduler's waiting asks, none without a scheduler.
func (r *Runtime) holding() []WaitingStatus {
	if r.Scheduler == nil {
		return nil
	}
	var ws []WaitingStatus
	for _, w := range r.Scheduler.Waiting() {
		lease, lane, _ := strings.Cut(w.Owner, "/lane-")
		ws = append(ws, WaitingStatus{LeaseID: lease, Lane: lane, Reserve: w.Reserve, Person: w.Person, Room: w.Room(),
			CPUs: w.CPUs, MemGB: w.MemGB, Since: w.Since.UTC(), Why: w.Why})
	}
	return ws
}

// holdingLines are the status's waiting asks and kinds' usage as `mesh
// node status` prints them.
func (s Status) holdingLines(now time.Time) []string {
	var out []string
	if len(s.Waiting) > 0 {
		out = append(out, fmt.Sprintf("Waiting for room: %d:", len(s.Waiting)))
		for _, w := range s.Waiting {
			who := w.LeaseID
			if w.Lane != "" {
				who += " lane " + w.Lane
			}
			out = append(out, fmt.Sprintf("  %s  %g cpus, %s GB  on %s  for %s: %s", who, num2f(w.CPUs), num2(w.MemGB), w.Room, now.Sub(w.Since).Round(time.Second), w.Why))
		}
	}
	if len(s.Usage) > 0 {
		out = append(out, "Use by kind (cpus, GB: median / p95 / highest per lease):")
		for _, u := range s.Usage {
			out = append(out, fmt.Sprintf("  %s  %d ended, %d running, %d at most at once; %d measured: cpus %g / %g / %g, GB %g / %g / %g",
				u.Kind, u.Ended, u.Running, u.MaxAtOnce, u.Measured, u.CPUP50, u.CPUP95, u.CPUMax, u.MemGBP50, u.MemGBP95, u.MemGBMax))
		}
	}
	return out
}

func num2f(f float64) float64 { return math.Round(f*100) / 100 }
