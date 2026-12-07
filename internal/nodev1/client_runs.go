package nodev1

import (
	"context"
	"time"

	"projectmesh.io/mesh-cli/internal/meshapi"
)

// runCallTimeout bounds one RecordRunCall: it never holds a model
// answer's own Read or Close open past this, so a slow or dead Mesh
// loses at most this call's own fold — the lease's own Usage report at
// the lease's end still carries every call's spend regardless (ADR-022
// §5's own backstop).
const runCallTimeout = 10 * time.Second

// reportRunCall is the lease's own forwarder for sessionAccount.report
// (modelrelay.go): each call meteringTransport meters is posted to
// Mesh as its own RecordRunCall, off the caller's own goroutine, so a
// slow Mesh never adds latency to the model answer it came from. A
// failure is logged and dropped, never retried.
func (r *Runtime) reportRunCall(leaseID string) func(MeterRecord) {
	if r.API == nil {
		return nil
	}
	return func(rec MeterRecord) {
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), runCallTimeout)
			defer cancel()
			req := meshapi.RunCallRequest{
				RunID:            rec.RunID,
				Provider:         rec.Provider,
				Model:            rec.Model,
				TokensInput:      rec.Usage.Input,
				TokensOutput:     rec.Usage.Output,
				TokensCacheRead:  rec.Usage.CacheRead,
				TokensCacheWrite: rec.Usage.CacheWrite,
				CostCents:        rec.Cents,
				Revision:         rec.Revision,
			}
			if err := r.API.RecordRunCall(ctx, leaseID, req); err != nil {
				r.logf("nodev1: lease %s: record run call %s on %s: %v", leaseID, rec.RunID, rec.Model, err)
			}
		}()
	}
}
