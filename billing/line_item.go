package billing

import (
	"fmt"
	"strings"
	"time"

	"encore.app/money"
)

// LineItemRequest is a request to record a Line Item on a Bill.
type LineItemRequest struct {
	IdempotencyKey string         `json:"idempotency_key"`
	Category       Category       `json:"category"`
	Description    string         `json:"description"`
	Amount         money.Micros   `json:"amount"`
	Currency       money.Currency `json:"currency"`
	Reference      string         `json:"reference"`
}

// Validate returns nil if r is a valid request for a Line Item. Otherwise it
// returns an error wrapping ErrInvalidRequest that names the failing field.
func (r LineItemRequest) Validate() error {
	if strings.TrimSpace(r.IdempotencyKey) == "" {
		return fmt.Errorf("%w: idempotency key is required", ErrInvalidRequest)
	}
	if !r.Category.Valid() {
		return fmt.Errorf("%w: unknown category %q", ErrInvalidRequest, string(r.Category))
	}
	if strings.TrimSpace(r.Description) == "" {
		return fmt.Errorf("%w: description is required", ErrInvalidRequest)
	}
	if r.Amount <= 0 {
		return fmt.Errorf("%w: amount must be positive", ErrInvalidRequest)
	}
	if !r.Currency.Valid() {
		return fmt.Errorf("%w: unsupported currency %q", ErrInvalidRequest, string(r.Currency))
	}
	return nil
}

// LineItem is a single charge, in one currency and of one Category, on a Bill.
type LineItem struct {
	ID             string         `json:"id"`
	BillID         string         `json:"bill_id"`
	IdempotencyKey string         `json:"idempotency_key"`
	Category       Category       `json:"category"`
	Description    string         `json:"description"`
	Amount         money.Micros   `json:"amount"`
	Currency       money.Currency `json:"currency"`
	Reference      string         `json:"reference"`
	AddedAt        time.Time      `json:"added_at"`
}

// matches reports whether li holds the same payload as r. The IdempotencyKey
// is not compared here.
func (li LineItem) matches(r LineItemRequest) bool {
	return li.Category == r.Category &&
		li.Description == r.Description &&
		li.Amount == r.Amount &&
		li.Currency == r.Currency &&
		li.Reference == r.Reference
}
