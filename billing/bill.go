package billing

import (
	"fmt"
	"time"

	"encore.app/money"
)

// BillStatus is whether a Bill is still open for Line Items.
type BillStatus string

const (
	// BillOpen is the status of a Bill that still accepts Line Items.
	BillOpen BillStatus = "OPEN"
	// BillClosed is the status of a Bill that no longer accepts changes.
	BillClosed BillStatus = "CLOSED"
)

// BillID returns the ID of the sequence-th Bill of the Customer customerID.
func BillID(customerID string, sequence int) string {
	return fmt.Sprintf("%s-%d", customerID, sequence)
}

// Bill is the open record of everything a Customer is being charged during one
// Billing Period. Its Totals are the exact net Amount per Currency of its Line Items.
type Bill struct {
	ID         string       `json:"id"`
	CustomerID string       `json:"customer_id"`
	Sequence   int          `json:"sequence"`
	Period     Period       `json:"period"`
	Status     BillStatus   `json:"status"`
	LineItems  []LineItem   `json:"line_items"`
	Totals     money.Totals `json:"totals"`
}

// NewBill returns an open Bill for the Customer customerID, with no Line Items
// and zero Totals. It is the sequence-th Bill of that Customer and covers period.
func NewBill(customerID string, sequence int, period Period) *Bill {
	return &Bill{
		ID:         BillID(customerID, sequence),
		CustomerID: customerID,
		Sequence:   sequence,
		Period:     period,
		Status:     BillOpen,
		LineItems:  []LineItem{},
		Totals:     money.Totals{},
	}
}

// AddLineItem records the Line Item described by req on b at time now and
// returns it. If a Line Item with the same IdempotencyKey already exists and
// req has the same payload, that Line Item is returned and b is unchanged. A
// reused key with a different payload returns an error wrapping
// ErrIdempotencyConflict. A closed Bill returns an error wrapping ErrBillClosed.
// An invalid request returns an error wrapping ErrInvalidRequest. On any error
// b is unchanged.
func (b *Bill) AddLineItem(req LineItemRequest, now time.Time) (LineItem, error) {
	if b.Status != BillOpen {
		return LineItem{}, fmt.Errorf("%w: %s", ErrBillClosed, b.ID)
	}
	for _, li := range b.LineItems {
		if li.IdempotencyKey != req.IdempotencyKey {
			continue
		}
		if !li.matches(req) {
			return LineItem{}, fmt.Errorf("%w: key %q", ErrIdempotencyConflict, req.IdempotencyKey)
		}
		return li, nil
	}
	if err := req.Validate(); err != nil {
		return LineItem{}, err
	}
	totals := b.Totals.Clone()
	if err := totals.Add(req.Currency, req.Amount); err != nil {
		return LineItem{}, fmt.Errorf("add line item to bill %s: %w", b.ID, err)
	}
	li := LineItem{
		ID:             fmt.Sprintf("%s-li-%04d", b.ID, len(b.LineItems)+1),
		BillID:         b.ID,
		IdempotencyKey: req.IdempotencyKey,
		Category:       req.Category,
		Description:    req.Description,
		Amount:         req.Amount,
		Currency:       req.Currency,
		Reference:      req.Reference,
		AddedAt:        now.UTC(),
	}
	b.LineItems = append(b.LineItems, li)
	b.Totals = totals
	return li, nil
}
