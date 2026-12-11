package billingflow

import (
	"context"
	"time"

	"encore.app/billing"
)

// Store persists Bills, Invoices and offboarding. Implementations must be idempotent
// because Temporal retries activities.
type Store interface {
	// RecordBillOpened stores b as the open Bill of its Customer.
	RecordBillOpened(ctx context.Context, b billing.Bill) error
	// SaveInvoice stores inv, the final statement of a closed Bill.
	SaveInvoice(ctx context.Context, inv billing.Invoice) error
	// LookupCreditTarget returns the Line Item lineItemID of customerID from a closed
	// Bill, with the Amount already credited against it. It returns an error wrapping
	// billing.ErrLineItemNotFound if the Customer has no such Line Item.
	LookupCreditTarget(ctx context.Context, customerID, lineItemID string) (billing.CreditTarget, error)
	// MarkOffboarded records that customerID was offboarded at the time at.
	MarkOffboarded(ctx context.Context, customerID string, at time.Time) error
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

// LookupCreditTarget returns the CreditTarget of the Line Item lineItemID through
// Store. A Line Item the Customer does not have is a non-retryable error, so
// Temporal does not retry it.
func (a *Activities) LookupCreditTarget(ctx context.Context, customerID, lineItemID string) (billing.CreditTarget, error) {
	target, err := a.Store.LookupCreditTarget(ctx, customerID, lineItemID)
	return target, toAppError(err)
}

// MarkOffboarded records the offboarding of customerID at the time at through Store.
func (a *Activities) MarkOffboarded(ctx context.Context, customerID string, at time.Time) error {
	return a.Store.MarkOffboarded(ctx, customerID, at)
}
