// Package route decides in which order the places that serve a model are tried. It is the seam for the
// allocation algorithm (docs/allocation.md): pure functions over a table, no I/O, no state.
package route

import "time"

// Row is one place in the table of one decision.
type Row struct {
	Channel  string
	Feasible bool
	Why      string    // why not, when it is not
	Until    time.Time // when it may be, if known
	Inflight int64
}

// Policy returns indices of rows in the order to try them. It must be pure.
type Policy func(rows []Row) []int

// Ordered tries the feasible rows in the owner's order.
func Ordered(rows []Row) []int {
	out := make([]int, 0, len(rows))
	for i, r := range rows {
		if r.Feasible {
			out = append(out, i)
		}
	}
	return out
}

// Apply runs a policy and keeps the promises of the seam whatever it does: only feasible rows, each once.
// A policy that panics or returns an index that does not exist falls back to Ordered; ok is false then.
func Apply(p Policy, rows []Row) (order []int, ok bool) {
	defer func() {
		if recover() != nil {
			order, ok = Ordered(rows), false
		}
	}()
	seen := make([]bool, len(rows))
	raw := p(rows)
	order = raw[:0:0]
	for _, i := range raw {
		if i < 0 || i >= len(rows) {
			return Ordered(rows), false
		}
		if rows[i].Feasible && !seen[i] {
			seen[i] = true
			order = append(order, i)
		}
	}
	return order, true
}

// Earliest is the first time any row may become feasible, zero if unknown.
func Earliest(rows []Row) time.Time {
	var t time.Time
	for _, r := range rows {
		if !r.Until.IsZero() && (t.IsZero() || r.Until.Before(t)) {
			t = r.Until
		}
	}
	return t
}
