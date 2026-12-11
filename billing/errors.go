package billing

import "errors"

// ErrInvalidRequest is returned, wrapped with detail, when a request breaks a
// rule of the Fees domain, such as a missing description or a non-positive Amount.
var ErrInvalidRequest = errors.New("invalid request")

// ErrBillClosed is returned when a change is made to a Bill that is no longer open.
var ErrBillClosed = errors.New("bill is closed")

// ErrIdempotencyConflict is returned when an IdempotencyKey is reused for a
// request whose payload differs from the original.
var ErrIdempotencyConflict = errors.New("idempotency key reused with a different request")

// ErrLineItemNotFound is returned when a Credit names a Line Item that does not
// exist for the Customer.
var ErrLineItemNotFound = errors.New("line item not found")

// ErrCreditExceedsLineItem is returned when a Credit would make the Credits against
// a Line Item total more than its Amount.
var ErrCreditExceedsLineItem = errors.New("credits would exceed the line item amount")

// ErrTotalsInvariant is returned when closing a Bill finds that its Totals do not
// equal its Line Items minus its Credits.
var ErrTotalsInvariant = errors.New("totals invariant violated")
