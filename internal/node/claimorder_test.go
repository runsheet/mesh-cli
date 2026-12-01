package node

import "testing"

// A normal-priority deploy and a normal-priority build wait on the
// same slot: deploy is a finishing kind (adr-005's amendment), so it
// ranks ahead of build at equal priority, whichever order they are
// listed in.
func TestNextClaimDeployVsNormalBuild(t *testing.T) {
	deploy := ClaimCandidate{Priority: "normal", Kind: "deploy"}
	build := ClaimCandidate{Priority: "normal", Kind: "build"}
	for _, c := range []struct {
		name       string
		candidates []ClaimCandidate
	}{
		{"deploy listed first", []ClaimCandidate{deploy, build}},
		{"build listed first", []ClaimCandidate{build, deploy}},
	} {
		t.Run(c.name, func(t *testing.T) {
			got, ok := NextClaim(c.candidates)
			if !ok || got.Kind != "deploy" {
				t.Fatalf("NextClaim = %+v (ok=%v), want the deploy candidate", got, ok)
			}
		})
	}
}

// A build at a stricter priority than a normal deploy still takes the
// slot: priority ranks before kind, so neither an urgent nor a high
// build is beaten by a normal deploy's standing as a finishing kind.
func TestNextClaimUrgentOrHighBuildBeatsNormalDeploy(t *testing.T) {
	deploy := ClaimCandidate{Priority: "normal", Kind: "deploy"}
	for _, buildPriority := range []string{"urgent", "high"} {
		t.Run(buildPriority, func(t *testing.T) {
			build := ClaimCandidate{Priority: buildPriority, Kind: "build"}
			got, ok := NextClaim([]ClaimCandidate{deploy, build})
			if !ok || got.Kind != "build" {
				t.Fatalf("NextClaim(normal deploy, %s build) = %+v (ok=%v), want the build candidate", buildPriority, got, ok)
			}
		})
	}
}

// A normal deploy against a normal evaluation — both finishing kinds
// — resolves the way two finishing kinds already resolved before
// deploy existed: a tie neither priority nor the finishing-kind rule
// breaks goes to the one listed first. A companion case proves
// evaluation's own rank against build is unchanged by deploy's
// addition to the finishing-kind group.
func TestNextClaimDeployAndEvaluationOrderUnchanged(t *testing.T) {
	deploy := ClaimCandidate{Priority: "normal", Kind: "deploy"}
	evaluate := ClaimCandidate{Priority: "normal", Kind: "evaluate"}

	t.Run("evaluate listed first", func(t *testing.T) {
		got, ok := NextClaim([]ClaimCandidate{evaluate, deploy})
		if !ok || got.Kind != "evaluate" {
			t.Fatalf("NextClaim(evaluate, deploy) = %+v (ok=%v), want the first-listed evaluate candidate", got, ok)
		}
	})
	t.Run("deploy listed first", func(t *testing.T) {
		got, ok := NextClaim([]ClaimCandidate{deploy, evaluate})
		if !ok || got.Kind != "deploy" {
			t.Fatalf("NextClaim(deploy, evaluate) = %+v (ok=%v), want the first-listed deploy candidate", got, ok)
		}
	})

	t.Run("evaluate still beats build", func(t *testing.T) {
		build := ClaimCandidate{Priority: "normal", Kind: "build"}
		got, ok := NextClaim([]ClaimCandidate{build, evaluate})
		if !ok || got.Kind != "evaluate" {
			t.Fatalf("NextClaim(build, evaluate) = %+v (ok=%v), want evaluate: deploy's addition to the finishing-kind group must not change evaluate's rank against build", got, ok)
		}
	})
}

// NextClaim on no candidates finds nothing to claim.
func TestNextClaimEmpty(t *testing.T) {
	if _, ok := NextClaim(nil); ok {
		t.Fatalf("NextClaim(nil) ok = true, want false")
	}
}
