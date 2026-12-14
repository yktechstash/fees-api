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
	// OpenNextBill writes the OPEN row of the next bill of a recurring chain
	// and links the previous bill to it, in one database transaction. If the
	// row exists, it changes nothing (R30).
	OpenNextBill(ctx context.Context, previousBillID string, next BillRecord) error
}

// Starter starts a Bill workflow. If the workflow ID is already used, it
// succeeds and changes nothing, so a retry is safe (R30).
type Starter interface {
	StartBill(ctx context.Context, in WorkflowInput) error
}

// Activities adapts a Store and a Starter to Temporal activities.
type Activities struct {
	Store   Store
	Starter Starter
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

// OpenNextBill opens the next bill of a recurring chain (R30): first its
// Postgres row, so the API finds it at once, then its workflow. Both steps
// are idempotent, so Temporal can retry the activity.
func (a *Activities) OpenNextBill(ctx context.Context, previousBillID string, next WorkflowInput) error {
	rec := BillRecord{BillID: next.BillID, CustomerID: next.CustomerID, PeriodStart: next.PeriodStart,
		PeriodEnd: next.PeriodEnd, IsRecurring: next.IsRecurring, PreviousBillID: next.PreviousBillID}
	if err := a.Store.OpenNextBill(ctx, previousBillID, rec); err != nil {
		return err
	}
	return a.Starter.StartBill(ctx, next)
}
