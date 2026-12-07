// Package pricing holds the relay's versioned model price table
// (mesh-specs ADR 022 item 5, "the relay meters every call, live,
// against a budget split down the tree": "it prices them in cents from
// a versioned price table"). A model's price can change — a vendor
// raises or lowers its list price, or an operator prices a model for
// the first time — but a call already priced under an earlier revision
// must keep reporting that revision's price and id forever, so Set
// never edits a price in place: it opens a new revision, carrying every
// other model's price forward unchanged from the one before it.
package pricing

import "sync"

// Price is a model's list price in cents per million tokens, by kind:
// the same shape internal/harness's tokenPrice and CodexPrice already
// use in dollars, here in cents (adr-022's common unit) so a relay call
// prices straight off the vendor's own per-token usage without a
// dollars-to-cents conversion at the call site. A vendor with no
// separate cache-write price (OpenAI, Google) simply never sets
// CacheWrite; a model no revision has ever priced costs 0 (adr-015: "a
// provider's price table is the only one its models are costed at ...
// only list_cost_cents is zero for an unpriced model").
type Price struct {
	Input      float64
	Output     float64
	CacheRead  float64
	CacheWrite float64
}

// Cost is usage's price at p, in cents.
func (p Price) Cost(inputTokens, outputTokens, cacheReadTokens, cacheWriteTokens int64) float64 {
	return (float64(inputTokens)*p.Input + float64(outputTokens)*p.Output +
		float64(cacheReadTokens)*p.CacheRead + float64(cacheWriteTokens)*p.CacheWrite) / 1e6
}

// revision is one immutable snapshot of every model Set has ever
// priced, as of this revision.
type revision struct {
	id     int
	prices map[string]Price
}

// Table is a versioned price table. Its zero value is not usable; call
// NewTable.
type Table struct {
	mu   sync.Mutex
	revs []revision
}

// NewTable is an empty table, its first revision 1.
func NewTable() *Table {
	return &Table{revs: []revision{{id: 1, prices: map[string]Price{}}}}
}

// Set is model's price from now on, answering the revision it now holds
// at. A price equal to model's current one changes nothing and answers
// the table's current revision unchanged; any other price — raised,
// lowered, or model's first price — opens a new revision one past the
// table's current one, carrying every other model's price forward
// unchanged, so a call priced under the revision before it still reads
// that revision's price for model, never this one's.
func (t *Table) Set(model string, p Price) int {
	t.mu.Lock()
	defer t.mu.Unlock()
	cur := t.revs[len(t.revs)-1]
	if existing, ok := cur.prices[model]; ok && existing == p {
		return cur.id
	}
	next := revision{id: cur.id + 1, prices: make(map[string]Price, len(cur.prices)+1)}
	for k, v := range cur.prices {
		next.prices[k] = v
	}
	next.prices[model] = p
	t.revs = append(t.revs, next)
	return next.id
}

// Current is model's price at the table's latest revision, and that
// revision's id; ok is false for a model no revision has ever priced
// (adr-015: it still records tokens, at 0).
func (t *Table) Current(model string) (Price, int, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	cur := t.revs[len(t.revs)-1]
	p, ok := cur.prices[model]
	return p, cur.id, ok
}

// Revision is model's price as revision id priced it, so a call priced
// under an earlier revision can still be asked what it was; ok is false
// when no such revision exists, or that revision never priced model.
func (t *Table) Revision(id int, model string) (Price, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, r := range t.revs {
		if r.id == id {
			p, ok := r.prices[model]
			return p, ok
		}
	}
	return Price{}, false
}
