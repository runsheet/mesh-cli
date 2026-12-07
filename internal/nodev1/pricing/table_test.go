package pricing

import "testing"

// Raising a price in the table creates a new revision, and a call
// already priced from the revision before it keeps reporting its
// original price and revision: Entry is read and kept by value, so
// nothing the table does after reaches it.
func TestRaisingAPriceCreatesANewRevisionPriorCallsKeepTheirs(t *testing.T) {
	tb := NewTable()
	rev1 := tb.Set("claude-x", Price{Input: 300, Output: 1500, CacheRead: 30, CacheWrite: 375})
	e1, ok := tb.Entry("claude-x")
	if !ok || e1.Revision != rev1 {
		t.Fatalf("entry after the first Set: %+v, ok %v", e1, ok)
	}
	u := Usage{Input: 1_000_000, Output: 1_000_000, CacheRead: 1_000_000, CacheWrite: 1_000_000}
	cents1 := e1.Price.Cents(u)

	rev2 := tb.Set("claude-x", Price{Input: 600, Output: 3000, CacheRead: 60, CacheWrite: 750})
	if rev2 == rev1 {
		t.Fatalf("raising the price did not create a new revision: %d == %d", rev2, rev1)
	}
	e2, ok := tb.Entry("claude-x")
	if !ok || e2.Revision != rev2 {
		t.Fatalf("entry after the second Set: %+v, ok %v", e2, ok)
	}
	cents2 := e2.Price.Cents(u)
	if cents2 != 2*cents1 {
		t.Fatalf("the raised price's cents = %v, want %v (double %v)", cents2, 2*cents1, cents1)
	}

	// e1 was read before the raise; it still reports its own revision
	// and price, unaffected by the table's price for the model now.
	if e1.Revision != rev1 || e1.Price.Cents(u) != cents1 {
		t.Fatalf("a call's entry from before the raise changed: now %+v (cents %v), was revision %d cents %v",
			e1, e1.Price.Cents(u), rev1, cents1)
	}
}

func TestEntryOfAnUnpricedModelIsNotFound(t *testing.T) {
	tb := NewTable()
	if _, ok := tb.Entry("nobody-prices-this"); ok {
		t.Fatal("an unpriced model answered an entry")
	}
}

func TestCentsIsZeroForAZeroPrice(t *testing.T) {
	var p Price
	if got := p.Cents(Usage{Input: 1000, Output: 1000, CacheRead: 1000, CacheWrite: 1000}); got != 0 {
		t.Fatalf("got %v, want 0", got)
	}
}

// Setting another model's price also raises the table's own revision
// counter, so two models' revisions stay ordered the way the operator
// set them, not independent per model.
func TestSetRaisesTheTablesOwnRevisionAcrossModels(t *testing.T) {
	tb := NewTable()
	r1 := tb.Set("model-a", Price{Input: 100})
	r2 := tb.Set("model-b", Price{Input: 200})
	r3 := tb.Set("model-a", Price{Input: 150})
	if !(r1 < r2 && r2 < r3) {
		t.Fatalf("revisions not strictly increasing: %d, %d, %d", r1, r2, r3)
	}
}
