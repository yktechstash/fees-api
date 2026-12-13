package money

import (
	"errors"
	"fmt"
)

// Currency is the code of the currency an Amount is denominated in.
type Currency string

const (
	// USD is the US dollar currency.
	USD Currency = "USD"
	// GEL is the Georgian lari currency.
	GEL Currency = "GEL"
)

// ErrUnsupportedCurrency is returned when a value is not a supported currency.
var ErrUnsupportedCurrency = errors.New("unsupported currency")

// ParseCurrency returns the Currency whose code exactly matches s. Matching is
// case-sensitive and does not trim whitespace. Unsupported codes yield an error
// wrapping ErrUnsupportedCurrency.
func ParseCurrency(s string) (Currency, error) {
	c := Currency(s)
	if !c.Valid() {
		return "", fmt.Errorf("%w: %q", ErrUnsupportedCurrency, s)
	}
	return c, nil
}

// Valid reports whether c is a supported currency for Amounts.
func (c Currency) Valid() bool {
	switch c {
	case USD, GEL:
		return true
	default:
		return false
	}
}
