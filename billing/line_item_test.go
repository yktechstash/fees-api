package billing

import (
	"testing"

	"encore.app/money"
	"github.com/stretchr/testify/require"
)

func TestLineItemRequestValidate(t *testing.T) {
	valid := LineItemRequest{
		IdempotencyKey: "evt-1",
		Category:       CategoryWireTransfer,
		Description:    "Outgoing wire to ACME",
		Amount:         1_500_000,
		Currency:       money.USD,
		Reference:      "wire-42",
	}
	tests := []struct {
		name    string
		mutate  func(r *LineItemRequest)
		wantErr bool
	}{
		{name: "valid request", mutate: func(r *LineItemRequest) {}},
		{name: "valid without reference", mutate: func(r *LineItemRequest) { r.Reference = "" }},
		{name: "blank idempotency key", mutate: func(r *LineItemRequest) { r.IdempotencyKey = "  \t" }, wantErr: true},
		{name: "unknown category", mutate: func(r *LineItemRequest) { r.Category = "LATE_FEE" }, wantErr: true},
		{name: "whitespace description", mutate: func(r *LineItemRequest) { r.Description = "   " }, wantErr: true},
		{name: "zero amount", mutate: func(r *LineItemRequest) { r.Amount = 0 }, wantErr: true},
		{name: "negative amount", mutate: func(r *LineItemRequest) { r.Amount = -1 }, wantErr: true},
		{name: "unsupported currency", mutate: func(r *LineItemRequest) { r.Currency = "EUR" }, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := valid
			tt.mutate(&r)
			err := r.Validate()
			if tt.wantErr {
				require.ErrorIs(t, err, ErrInvalidRequest)
				return
			}
			require.NoError(t, err)
		})
	}
}
