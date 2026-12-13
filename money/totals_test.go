package money

import (
	"errors"
	"math"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestTotalsAdd(t *testing.T) {
	tests := []struct {
		name    string
		start   Totals
		c       Currency
		m       Micros
		want    Totals
		wantErr error
	}{
		{name: "add to empty USD", start: Totals{}, c: USD, m: 1_000_000, want: Totals{USD: 1_000_000}},
		{name: "add to existing GEL", start: Totals{GEL: 2_000_000}, c: GEL, m: 500_000, want: Totals{GEL: 2_500_000}},
		{name: "add keeps other currency", start: Totals{USD: 7}, c: GEL, m: 3, want: Totals{USD: 7, GEL: 3}},
		{name: "negative amount reduces", start: Totals{USD: 1}, c: USD, m: -3, want: Totals{USD: -2}},
		{name: "invalid currency rejected", start: Totals{USD: 1}, c: "EUR", m: 1, want: Totals{USD: 1}, wantErr: ErrUnsupportedCurrency},
		{name: "lowercase currency rejected", start: Totals{}, c: "usd", m: 1, want: Totals{}, wantErr: ErrUnsupportedCurrency},
		{name: "overflow leaves totals unchanged", start: Totals{USD: math.MaxInt64}, c: USD, m: 1, want: Totals{USD: math.MaxInt64}, wantErr: ErrOverflow},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.start.Add(tt.c, tt.m)
			if tt.wantErr != nil {
				require.True(t, errors.Is(err, tt.wantErr))
			} else {
				require.NoError(t, err)
			}
			require.Equal(t, tt.want, tt.start)
		})
	}
}

func TestTotalsSub(t *testing.T) {
	tests := []struct {
		name    string
		start   Totals
		c       Currency
		m       Micros
		want    Totals
		wantErr error
	}{
		{name: "subtract from USD", start: Totals{USD: 5_000_000}, c: USD, m: 2_000_000, want: Totals{USD: 3_000_000}},
		{name: "subtract from empty goes negative", start: Totals{}, c: GEL, m: 1_000_000, want: Totals{GEL: -1_000_000}},
		{name: "subtract keeps other currency", start: Totals{USD: 7, GEL: 4}, c: GEL, m: 4, want: Totals{USD: 7, GEL: 0}},
		{name: "invalid currency rejected", start: Totals{USD: 1}, c: "XYZ", m: 1, want: Totals{USD: 1}, wantErr: ErrUnsupportedCurrency},
		{name: "overflow leaves totals unchanged", start: Totals{USD: math.MinInt64}, c: USD, m: 1, want: Totals{USD: math.MinInt64}, wantErr: ErrOverflow},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.start.Sub(tt.c, tt.m)
			if tt.wantErr != nil {
				require.True(t, errors.Is(err, tt.wantErr))
			} else {
				require.NoError(t, err)
			}
			require.Equal(t, tt.want, tt.start)
		})
	}
}

func TestTotalsClone(t *testing.T) {
	tests := []struct {
		name  string
		start Totals
	}{
		{name: "empty", start: Totals{}},
		{name: "one currency", start: Totals{USD: 10}},
		{name: "both currencies", start: Totals{USD: 10, GEL: -20}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			original := tt.start.Clone()
			require.Equal(t, tt.start, original)

			clone := original.Clone()
			require.NoError(t, clone.Add(USD, 1))
			require.Equal(t, tt.start, original, "mutating clone must not change original")

			require.NoError(t, original.Sub(GEL, 1))
			require.NotEqual(t, tt.start, original)
			require.Equal(t, tt.start[USD], original[USD], "mutating original must not change clone")
		})
	}
}
