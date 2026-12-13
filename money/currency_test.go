package money

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestParseCurrency(t *testing.T) {
	tests := []struct {
		name    string
		input   string
		want    Currency
		wantErr bool
	}{
		{name: "USD", input: "USD", want: USD},
		{name: "GEL", input: "GEL", want: GEL},
		{name: "lowercase rejected", input: "usd", wantErr: true},
		{name: "mixed case rejected", input: "Gel", wantErr: true},
		{name: "leading whitespace rejected", input: " USD", wantErr: true},
		{name: "trailing whitespace rejected", input: "GEL ", wantErr: true},
		{name: "empty rejected", input: "", wantErr: true},
		{name: "unknown code rejected", input: "EUR", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ParseCurrency(tt.input)
			if tt.wantErr {
				require.Error(t, err)
				require.True(t, errors.Is(err, ErrUnsupportedCurrency))
				require.Empty(t, got)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tt.want, got)
		})
	}
}

func TestCurrencyValid(t *testing.T) {
	tests := []struct {
		name string
		c    Currency
		want bool
	}{
		{name: "USD valid", c: USD, want: true},
		{name: "GEL valid", c: GEL, want: true},
		{name: "lowercase invalid", c: "usd", want: false},
		{name: "empty invalid", c: "", want: false},
		{name: "unknown invalid", c: "EUR", want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, tt.c.Valid())
		})
	}
}
