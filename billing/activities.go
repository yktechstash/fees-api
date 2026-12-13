package billing

import (
	"context"
	"errors"

	"go.temporal.io/sdk/temporal"
)

// ErrTransactionExists is returned by Store.ReserveTransaction when the
// Transaction ID is already on a different Bill (R11).
var ErrTransactionExists = errors.New("transaction ID is already used")

// Store is the Postgres side of the workflow. Temporal retries activities, so
// every method must be idempotent.
type Store interface {
	// RecordBillOpened writes the Bill's index row as OPEN. If the row
	// exists, it does nothing.
	RecordBillOpened(ctx context.Context, b BillRecord) error
	// ReserveTransaction claims a Transaction ID for a Bill. It succeeds again
	// for the same Bill and returns ErrTransactionExists for a different one.
	ReserveTransaction(ctx context.Context, transactionID, billID string) error
	// SaveInvoice writes the Invoice and sets the Bill's row to CLOSED in one
	// database transaction. If the Invoice exists, it does nothing (R16).
	SaveInvoice(ctx context.Context, inv Invoice) error
}

// Activities adapts a Store to Temporal activities.
type Activities struct {
	Store Store
}

func (a *Activities) RecordBillOpened(ctx context.Context, b BillRecord) error {
	return a.Store.RecordBillOpened(ctx, b)
}

// ReserveTransaction turns ErrTransactionExists into a non-retryable error,
// so Temporal does not retry a conflict that cannot go away.
func (a *Activities) ReserveTransaction(ctx context.Context, transactionID, billID string) error {
	err := a.Store.ReserveTransaction(ctx, transactionID, billID)
	if errors.Is(err, ErrTransactionExists) {
		return temporal.NewNonRetryableApplicationError(err.Error(), ErrTypeTransactionExists, err)
	}
	return err
}

func (a *Activities) SaveInvoice(ctx context.Context, inv Invoice) error {
	return a.Store.SaveInvoice(ctx, inv)
}
