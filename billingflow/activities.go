package billingflow

import (
	"context"

	"encore.app/billing"
)

// Store persists Bills and Invoices. Implementations must be idempotent because
// Temporal retries activities.
type Store interface {
	// RecordBillOpened stores b as the open Bill of its Customer.
	RecordBillOpened(ctx context.Context, b billing.Bill) error
	// SaveInvoice stores inv, the final statement of a closed Bill.
	SaveInvoice(ctx context.Context, inv billing.Invoice) error
}

// Activities holds the activities of BillWorkflow. Each delegates to Store.
type Activities struct {
	Store Store
}

// RecordBillOpened stores the opened Bill b through Store.
func (a *Activities) RecordBillOpened(ctx context.Context, b billing.Bill) error {
	return a.Store.RecordBillOpened(ctx, b)
}

// SaveInvoice stores the Invoice inv through Store.
func (a *Activities) SaveInvoice(ctx context.Context, inv billing.Invoice) error {
	return a.Store.SaveInvoice(ctx, inv)
}
