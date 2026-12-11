package billingflow

import (
	"errors"

	"encore.app/billing"
	"go.temporal.io/sdk/temporal"
)

// TaskQueue is the Temporal task queue that serves BillWorkflow.
const TaskQueue = "fees"

// UpdateAddLineItem is the name of the update that records a Line Item on a Bill.
const UpdateAddLineItem = "add-line-item"

// UpdateAddCredit is the name of the update that records a Credit on the open Bill.
const UpdateAddCredit = "add-credit"

// SignalCloseBill is the name of the signal that closes a Bill early.
const SignalCloseBill = "close-bill"

// SignalOffboard is the name of the signal that offboards a Customer: its open Bill
// closes and no next Bill opens.
const SignalOffboard = "offboard"

// QueryGetBill is the name of the query that returns the open Bill.
const QueryGetBill = "get-bill"

// Application error types carried by workflow and update failures. The API maps
// them to response codes.
const (
	// ErrTypeInvalidRequest is the type of a request that breaks a Fees rule.
	ErrTypeInvalidRequest = "InvalidRequest"
	// ErrTypeBillClosed is the type of a change made to a Bill that is no longer open.
	ErrTypeBillClosed = "BillClosed"
	// ErrTypeBillClosing is the type of a change made while the Customer's Bill is
	// closing. Retrying lands the change on the Customer's next Bill.
	ErrTypeBillClosing = "BillClosing"
	// ErrTypeIdempotencyConflict is the type of an IdempotencyKey reused with a
	// different payload.
	ErrTypeIdempotencyConflict = "IdempotencyConflict"
	// ErrTypeLineItemNotFound is the type of a Credit that names a Line Item the
	// Customer does not have.
	ErrTypeLineItemNotFound = "LineItemNotFound"
	// ErrTypeCreditExceedsLineItem is the type of a Credit that would make the
	// Credits against a Line Item total more than its Amount.
	ErrTypeCreditExceedsLineItem = "CreditExceedsLineItem"
)

// WorkflowID returns the ID of the workflow that owns the Bills of customerID.
func WorkflowID(customerID string) string {
	return "customer-" + customerID
}

// errBillClosing is returned for a change made while the Customer's Bill is closing.
var errBillClosing = errors.New("bill is closing; retry for the next bill")

// toAppError converts a billing error into a non-retryable Temporal application
// error with the matching error type. Errors that are not billing rules are
// returned unchanged.
func toAppError(err error) error {
	var typ string
	switch {
	case err == nil:
		return nil
	case errors.Is(err, billing.ErrInvalidRequest):
		typ = ErrTypeInvalidRequest
	case errors.Is(err, billing.ErrBillClosed):
		typ = ErrTypeBillClosed
	case errors.Is(err, billing.ErrIdempotencyConflict):
		typ = ErrTypeIdempotencyConflict
	case errors.Is(err, errBillClosing):
		typ = ErrTypeBillClosing
	case errors.Is(err, billing.ErrLineItemNotFound):
		typ = ErrTypeLineItemNotFound
	case errors.Is(err, billing.ErrCreditExceedsLineItem):
		typ = ErrTypeCreditExceedsLineItem
	default:
		return err
	}
	return temporal.NewNonRetryableApplicationError(err.Error(), typ, nil)
}
