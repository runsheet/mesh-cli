package node

import "projectmesh.io/mesh-cli/internal/gateway"

// ClaimCandidate is one job waiting on the node's one open claim slot:
// its priority (urgent, high, normal or low) and its kind.
type ClaimCandidate struct {
	Priority string
	Kind     string
}

// NextClaim picks which of candidates takes the node's one open claim
// slot (adr-005's amendment, deploy ranks with evaluations and
// rebases ahead of new builds): a pure function of candidates alone,
// the way AccountToFinish is a pure function of accounts alone.
//
//   - Priority first: urgent, then high, then normal, then low.
//   - At equal priority, a finishing kind — evaluate, rebase or
//     deploy, work that finishes something already built rather than
//     starts a new one — ranks ahead of build. Plan is neither
//     finishing nor build: it ranks by priority alone, exactly as it
//     did before deploy existed.
//   - A tie neither rule breaks — two candidates of the same priority
//     that are both finishing kinds, or both plan, or both build —
//     goes to the one listed first.
//
// ok is false when candidates is empty.
func NextClaim(candidates []ClaimCandidate) (ClaimCandidate, bool) {
	if len(candidates) == 0 {
		return ClaimCandidate{}, false
	}
	best := 0
	for i := 1; i < len(candidates); i++ {
		if ranksAbove(candidates[i], candidates[best]) {
			best = i
		}
	}
	return candidates[best], true
}

// ranksAbove is whether a takes the node's claim slot over b: a's
// priority is stricter, or their priorities are equal and a is a
// finishing kind while b is not. Neither rule breaking a tie never
// ranks a above b, so NextClaim's forward scan keeps the
// earlier-listed candidate.
func ranksAbove(a, b ClaimCandidate) bool {
	pa, pb := gateway.PriorityRank(a.Priority), gateway.PriorityRank(b.Priority)
	if pa != pb {
		return pa < pb
	}
	return isFinishingKind(a.Kind) && !isFinishingKind(b.Kind)
}

// isFinishingKind is whether kind finishes work already built —
// evaluate, rebase or deploy — rather than starting new work, the
// group NextClaim ranks ahead of build at equal priority (adr-005's
// amendment). Plan is not in it: a plan ranks by priority alone, as
// it did before deploy existed.
func isFinishingKind(kind string) bool {
	switch kind {
	case "evaluate", "rebase", "deploy":
		return true
	default:
		return false
	}
}
