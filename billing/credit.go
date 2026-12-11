package billing

import (
	"fmt"
	"strings"
	"time"

	"encore.app/money"
)

// CreditReason is why a Credit reverses all or part of a Line Item.
type CreditReason string

const (
	// CreditRefund is the CreditReason for money returned to the Customer.
	CreditRefund CreditReason = "REFUND"
	// CreditChargeback is the CreditReason for a Line Item reversed by a chargeback.
	CreditChargeback CreditReason = "CHARGEBACK"
	// CreditCorrection is the CreditReason for an earlier Line Item that was wrong.
	CreditCorrection CreditReason = "CORRECTION"
)

// Valid reports whether r is one of the fixed CreditReasons.
func (r CreditReason) Valid() bool {
	switch r {
	case CreditRefund, CreditChargeback, CreditCorrection:
		return true
	default:
		return false
	}
}

// CreditRequest is a request to reverse all or part of an earlier Line Item.
type CreditRequest struct {
	IdempotencyKey string       `json:"idempotency_key"`
	LineItemID     string       `json:"line_item_id"`
	Amount         money.Micros `json:"amount"`
	Reason         CreditReason `json:"reason"`
}

// Validate returns nil if r is a valid request for a Credit. Otherwise it returns
// an error wrapping ErrInvalidRequest that names the failing field.
func (r CreditRequest) Validate() error {
	if strings.TrimSpace(r.IdempotencyKey) == "" {
		return fmt.Errorf("%w: idempotency key is required", ErrInvalidRequest)
	}
	if strings.TrimSpace(r.LineItemID) == "" {
		return fmt.Errorf("%w: line item id is required", ErrInvalidRequest)
	}
	if r.Amount <= 0 {
		return fmt.Errorf("%w: amount must be positive", ErrInvalidRequest)
	}
	if !r.Reason.Valid() {
		return fmt.Errorf("%w: unknown reason %q", ErrInvalidRequest, string(r.Reason))
	}
	return nil
}

// Credit is a reversal of all or part of an earlier Line Item, recorded on the
// Bill that is open when it is made. Its Currency and Category are those of the
// original Line Item.
type Credit struct {
	ID             string         `json:"id"`
	BillID         string         `json:"bill_id"`
	IdempotencyKey string         `json:"idempotency_key"`
	LineItemID     string         `json:"line_item_id"`
	OriginalBillID string         `json:"original_bill_id"`
	Reason         CreditReason   `json:"reason"`
	Amount         money.Micros   `json:"amount"`
	Currency       money.Currency `json:"currency"`
	Category       Category       `json:"category"`
	AddedAt        time.Time      `json:"added_at"`
}

// matches reports whether c holds the same payload as r. The IdempotencyKey is
// not compared here.
func (c Credit) matches(r CreditRequest) bool {
	return c.LineItemID == r.LineItemID && c.Amount == r.Amount && c.Reason == r.Reason
}

// CreditTarget is the original Line Item a Credit reverses: its owning Customer,
// the Line Item itself, and the Amount already credited against it on other
// (closed) Bills.
type CreditTarget struct {
	CustomerID        string       `json:"customer_id"`
	LineItem          LineItem     `json:"line_item"`
	CreditedElsewhere money.Micros `json:"credited_elsewhere"`
}
