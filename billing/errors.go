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
