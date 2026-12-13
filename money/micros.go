package money

import (
	"errors"
	"fmt"
	"math"
)

// MicrosPerUnit is the number of micros in one major unit of a currency.
const MicrosPerUnit Micros = 1_000_000

// ErrOverflow is returned when the result of an addition or a subtraction
// does not fit in Micros.
var ErrOverflow = errors.New("amount overflow")

// Micros is an amount counted in whole micros (millionths of a currency's major
// unit). It is signed: a negative total means the customer has a credit.
type Micros int64

// Add returns the sum of m and o. If the sum overflows int64 in either
// direction, it returns 0 and an error wrapping ErrOverflow.
func (m Micros) Add(o Micros) (Micros, error) {
	if (o > 0 && m > math.MaxInt64-o) || (o < 0 && m < math.MinInt64-o) {
		return 0, fmt.Errorf("%w: %d + %d", ErrOverflow, m, o)
	}
	return m + o, nil
}

// Sub returns the difference of m and o. If the difference overflows int64 in
// either direction, it returns 0 and an error wrapping ErrOverflow.
func (m Micros) Sub(o Micros) (Micros, error) {
	if (o < 0 && m > math.MaxInt64+o) || (o > 0 && m < math.MinInt64+o) {
		return 0, fmt.Errorf("%w: %d - %d", ErrOverflow, m, o)
	}
	return m - o, nil
}
