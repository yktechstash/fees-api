package billingflow

import (
	"errors"
	"testing"

	"encore.app/billing"
	"github.com/stretchr/testify/require"
	"go.temporal.io/sdk/temporal"
)

// appErrType returns the application error type carried by err.
func appErrType(t *testing.T, err error) string {
	t.Helper()
	var appErr *temporal.ApplicationError
	require.ErrorAs(t, err, &appErr)
	return appErr.Type()
}

func TestToAppError(t *testing.T) {
	unknown := errors.New("boom")
	tests := []struct {
		name     string
		err      error
		wantType string
	}{
		{"invalid request", billing.ErrInvalidRequest, ErrTypeInvalidRequest},
		{"bill closed", billing.ErrBillClosed, ErrTypeBillClosed},
		{"idempotency conflict", billing.ErrIdempotencyConflict, ErrTypeIdempotencyConflict},
		{"bill closing", errBillClosing, ErrTypeBillClosing},
		{"line item not found", billing.ErrLineItemNotFound, ErrTypeLineItemNotFound},
		{"credit exceeds line item", billing.ErrCreditExceedsLineItem, ErrTypeCreditExceedsLineItem},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := toAppError(errors.Join(errors.New("wrapped"), tt.err))
			require.Equal(t, tt.wantType, appErrType(t, got))
		})
	}
	t.Run("nil", func(t *testing.T) {
		require.NoError(t, toAppError(nil))
	})
	t.Run("unknown error unchanged", func(t *testing.T) {
		require.Same(t, unknown, toAppError(unknown))
	})
}
