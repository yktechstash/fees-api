package money

import "fmt"

// Totals holds the exact net amount for each currency. Add and Sub write to the
// map, so t must be non-nil: make it with make(Totals) or Clone. Reading a nil
// Totals is safe.
type Totals map[Currency]Micros

// Add increases the amount in currency c by m. An unsupported currency yields an
// error wrapping ErrUnsupportedCurrency; an overflow yields an error wrapping
// ErrOverflow. On any error, t is left unchanged.
func (t Totals) Add(c Currency, m Micros) error {
	if !c.Valid() {
		return fmt.Errorf("%w: %q", ErrUnsupportedCurrency, string(c))
	}
	sum, err := t[c].Add(m)
	if err != nil {
		return err
	}
	t[c] = sum
	return nil
}

// Sub decreases the amount in currency c by m. An unsupported currency yields an
// error wrapping ErrUnsupportedCurrency; an overflow yields an error wrapping
// ErrOverflow. On any error, t is left unchanged. The resulting amount can be
// negative.
func (t Totals) Sub(c Currency, m Micros) error {
	if !c.Valid() {
		return fmt.Errorf("%w: %q", ErrUnsupportedCurrency, string(c))
	}
	diff, err := t[c].Sub(m)
	if err != nil {
		return err
	}
	t[c] = diff
	return nil
}

// Clone returns an independent copy of t.
func (t Totals) Clone() Totals {
	out := make(Totals, len(t))
	for c, m := range t {
		out[c] = m
	}
	return out
}
