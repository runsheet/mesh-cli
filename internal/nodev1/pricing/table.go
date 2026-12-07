// Package pricing prices a model call's usage in cents, from a
// versioned price table the operator can raise or lower a model's
// price in (mesh-specs ADR 022 §5, "the relay meters every call, live,
// against a budget split down the tree" — the counting and pricing
// half of it; enforcement is a later item).
package pricing

import "sync"

// Usage is the tokens a model call spent. Codex's reasoning tokens,
// and a thinking model's own, are already folded into Output by the
// caller: pricing counts them as output, never a bucket of its own.
type Usage struct {
	Input, Output, CacheRead, CacheWrite int64
}

// Price is a model's price, in cents per million tokens of each kind.
type Price struct {
	Input, Output, CacheRead, CacheWrite float64
}

// Cents is u's price under p.
func (p Price) Cents(u Usage) float64 {
	return float64(u.Input)*p.Input/1e6 +
		float64(u.Output)*p.Output/1e6 +
		float64(u.CacheRead)*p.CacheRead/1e6 +
		float64(u.CacheWrite)*p.CacheWrite/1e6
}

// Entry is a model's price as of the table when it was read: the
// price itself and the revision it was set under. A call prices
// itself from one Entry, kept by value from here on, so raising the
// model's price later — a new revision — never reaches a call already
// priced from the one before it.
type Entry struct {
	Price    Price
	Revision int64
}

// Table is a versioned price table: every Set raises the table's own
// revision counter, whichever model it names, so two models' own
// revisions are always ordered the way the operator set them.
type Table struct {
	mu       sync.Mutex
	revision int64
	entries  map[string]Entry
}

// NewTable is an empty price table: a model it carries no price for
// prices a call at zero cents, its tokens still kept (the caller's
// meter, not this table, keeps them).
func NewTable() *Table {
	return &Table{entries: map[string]Entry{}}
}

// Set is model's price from here on: a new revision, table-wide, so a
// call already priced under the revision before it (an Entry read and
// kept by value, never a pointer into the table) keeps reporting that
// revision and that price, whatever Set does to the table after.
func (t *Table) Set(model string, price Price) int64 {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.revision++
	t.entries[model] = Entry{Price: price, Revision: t.revision}
	return t.revision
}

// Entry is model's current price and revision; false when the table
// carries none.
func (t *Table) Entry(model string) (Entry, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	e, ok := t.entries[model]
	return e, ok
}
