package pricing

import "testing"

// A model's price, once raised, opens a new revision; a call already
// priced under the prior revision — which kept that revision's own id
// and price when it was made — still reads its original price and
// revision id unchanged after the raise, by asking the table for that
// revision by id rather than its current one.
func TestRaisingAPriceOpensANewRevisionLeavingThePriorOneUnchanged(t *testing.T) {
	tb := NewTable()
	first := Price{Input: 2, Output: 10, CacheRead: 0.2, CacheWrite: 2.5}
	rev1 := tb.Set("gpt-5", first)

	// the call: priced at the table's current revision when it was made
	gotFirst, gotRev1, ok := tb.Current("gpt-5")
	if !ok || gotFirst != first || gotRev1 != rev1 {
		t.Fatalf("Current before the raise = %+v, revision %d, ok %v; want %+v, %d, true", gotFirst, gotRev1, ok, first, rev1)
	}

	raised := Price{Input: 4, Output: 20, CacheRead: 0.4, CacheWrite: 5}
	rev2 := tb.Set("gpt-5", raised)
	if rev2 == rev1 {
		t.Fatalf("raising the price did not open a new revision: still %d", rev1)
	}

	// the table's current price and revision moved
	gotRaised, gotRev2, ok := tb.Current("gpt-5")
	if !ok || gotRaised != raised || gotRev2 != rev2 {
		t.Fatalf("Current after the raise = %+v, revision %d, ok %v; want %+v, %d, true", gotRaised, gotRev2, ok, raised, rev2)
	}

	// the call recorded under the prior revision reports its original
	// price and revision id unchanged
	gotPrior, ok := tb.Revision(rev1, "gpt-5")
	if !ok || gotPrior != first {
		t.Fatalf("Revision(%d, gpt-5) = %+v, ok %v; want %+v, true (the prior call's own price, unmoved by the raise)", rev1, gotPrior, ok, first)
	}
}

// Setting the same price again changes nothing: no new revision opens,
// and the table's current revision answers it unchanged.
func TestSettingTheSamePriceAgainOpensNoRevision(t *testing.T) {
	tb := NewTable()
	p := Price{Input: 1, Output: 5}
	rev1 := tb.Set("claude-haiku", p)
	rev2 := tb.Set("claude-haiku", p)
	if rev1 != rev2 {
		t.Fatalf("an unchanged price opened a new revision: %d -> %d", rev1, rev2)
	}
}

// A model no revision has ever priced costs 0 and is not refused
// (adr-015): Current answers ok false, naming only the table's current
// revision, so a caller can still record the call's tokens at 0 cents
// and that revision's id.
func TestAnUnpricedModelIsNotRefused(t *testing.T) {
	tb := NewTable()
	rev := tb.Set("priced-model", Price{Input: 1})
	p, gotRev, ok := tb.Current("unpriced-model")
	if ok {
		t.Fatalf("Current(unpriced-model) = %+v, ok true; want ok false", p)
	}
	if gotRev != rev {
		t.Fatalf("Current(unpriced-model) revision = %d, want the table's current revision %d", gotRev, rev)
	}
	if cost := p.Cost(1000, 1000, 1000, 1000); cost != 0 {
		t.Fatalf("an unpriced Price costed %v tokens at %v cents, want 0", 1000, cost)
	}
}

// Price.Cost prices each kind of token at its own rate, per million
// tokens, cents in and cents out.
func TestPriceCost(t *testing.T) {
	p := Price{Input: 2, Output: 10, CacheRead: 0.2, CacheWrite: 2.5}
	got := p.Cost(1_000_000, 500_000, 2_000_000, 100_000)
	want := 2.0 + 5.0 + 0.4 + 0.25
	if got != want {
		t.Fatalf("Cost = %v, want %v", got, want)
	}
}

// Two revisions back, a call's own revision still answers its own
// price: Revision does not drift to whichever revision is nearest.
func TestRevisionReadsTheExactRevisionNamed(t *testing.T) {
	tb := NewTable()
	rev1 := tb.Set("m", Price{Input: 1})
	rev2 := tb.Set("m", Price{Input: 2})
	rev3 := tb.Set("m", Price{Input: 3})
	for _, c := range []struct {
		rev  int
		want float64
	}{{rev1, 1}, {rev2, 2}, {rev3, 3}} {
		p, ok := tb.Revision(c.rev, "m")
		if !ok || p.Input != c.want {
			t.Errorf("Revision(%d, m) = %+v, ok %v; want Input %v, true", c.rev, p, ok, c.want)
		}
	}
	if _, ok := tb.Revision(rev3+1, "m"); ok {
		t.Fatalf("Revision named a revision that does not exist and was not refused")
	}
}
