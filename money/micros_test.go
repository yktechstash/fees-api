package money

import (
	"errors"
	"math"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestMicrosAdd(t *testing.T) {
	tests := []struct {
		name    string
		a, b    Micros
		want    Micros
		wantErr bool
	}{
		{name: "positive sum", a: 1_500_000, b: 2_000_000, want: 3_500_000},
		{name: "zero", a: 0, b: 0, want: 0},
		{name: "negative result", a: 1_000_000, b: -3_000_000, want: -2_000_000},
		{name: "both negative", a: -1, b: -2, want: -3},
		{name: "max plus zero", a: math.MaxInt64, b: 0, want: math.MaxInt64},
		{name: "max plus one overflows", a: math.MaxInt64, b: 1, wantErr: true},
		{name: "max plus max overflows", a: math.MaxInt64, b: math.MaxInt64, wantErr: true},
		{name: "min plus minus one overflows", a: math.MinInt64, b: -1, wantErr: true},
		{name: "min plus min overflows", a: math.MinInt64, b: math.MinInt64, wantErr: true},
		{name: "min plus max is exact", a: math.MinInt64, b: math.MaxInt64, want: -1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := tt.a.Add(tt.b)
			if tt.wantErr {
				require.Error(t, err)
				require.True(t, errors.Is(err, ErrOverflow))
				require.Equal(t, Micros(0), got)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tt.want, got)
		})
	}
}

func TestMicrosSub(t *testing.T) {
	tests := []struct {
		name    string
		a, b    Micros
		want    Micros
		wantErr bool
	}{
		{name: "positive difference", a: 3_000_000, b: 1_000_000, want: 2_000_000},
		{name: "zero", a: 0, b: 0, want: 0},
		{name: "negative result", a: 1_000_000, b: 3_000_000, want: -2_000_000},
		{name: "subtract negative", a: 5, b: -5, want: 10},
		{name: "min minus one overflows", a: math.MinInt64, b: 1, wantErr: true},
		{name: "min minus max overflows", a: math.MinInt64, b: math.MaxInt64, wantErr: true},
		{name: "max minus negative one overflows", a: math.MaxInt64, b: -1, wantErr: true},
		{name: "max minus min overflows", a: math.MaxInt64, b: math.MinInt64, wantErr: true},
		{name: "max minus max is exact", a: math.MaxInt64, b: math.MaxInt64, want: 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := tt.a.Sub(tt.b)
			if tt.wantErr {
				require.Error(t, err)
				require.True(t, errors.Is(err, ErrOverflow))
				require.Equal(t, Micros(0), got)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tt.want, got)
		})
	}
}
