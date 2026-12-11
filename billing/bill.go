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
// Billing Period. Its Totals are the exact net Amount per Currency of its Line
// Items minus its Credits.
type Bill struct {
	ID         string       `json:"id"`
	CustomerID string       `json:"customer_id"`
	Sequence   int          `json:"sequence"`
	Period     Period       `json:"period"`
	Status     BillStatus   `json:"status"`
	LineItems  []LineItem   `json:"line_items"`
	Credits    []Credit     `json:"credits"`
	Totals     money.Totals `json:"totals"`
}

// NewBill returns an open Bill for the Customer customerID, with no Line Items,
// no Credits and zero Totals. It is the sequence-th Bill of that Customer and
// covers period.
func NewBill(customerID string, sequence int, period Period) *Bill {
	return &Bill{
		ID:         BillID(customerID, sequence),
		CustomerID: customerID,
		Sequence:   sequence,
		Period:     period,
		Status:     BillOpen,
		LineItems:  []LineItem{},
		Credits:    []Credit{},
		Totals:     money.Totals{},
	}
}

// FindLineItem returns the Line Item of b with the given ID and whether it exists.
func (b *Bill) FindLineItem(id string) (LineItem, bool) {
	for _, li := range b.LineItems {
		if li.ID == id {
			return li, true
		}
	}
	return LineItem{}, false
}

// FindCreditByKey returns the Credit of b with the given IdempotencyKey and
// whether it exists.
func (b *Bill) FindCreditByKey(key string) (Credit, bool) {
	for _, c := range b.Credits {
		if c.IdempotencyKey == key {
			return c, true
		}
	}
	return Credit{}, false
}

// AddCredit records req on b at time now as a Credit against target and returns
// it. A reused IdempotencyKey with the same payload returns the original Credit
// and b is unchanged, without checking target; a reused key with a different
// payload returns an error wrapping ErrIdempotencyConflict. A closed Bill returns
// an error wrapping ErrBillClosed. An invalid request returns an error wrapping
// ErrInvalidRequest. A target owned by another Customer, or not matching
// req.LineItemID, returns an error wrapping ErrLineItemNotFound. A Credit that
// would make the Credits against its Line Item exceed its Amount returns an error
// wrapping ErrCreditExceedsLineItem. On any error b is unchanged.
func (b *Bill) AddCredit(req CreditRequest, target CreditTarget, now time.Time) (Credit, error) {
	if b.Status != BillOpen {
		return Credit{}, fmt.Errorf("%w: %s", ErrBillClosed, b.ID)
	}
	for _, c := range b.Credits {
		if c.IdempotencyKey != req.IdempotencyKey {
			continue
		}
		if !c.matches(req) {
			return Credit{}, fmt.Errorf("%w: key %q", ErrIdempotencyConflict, req.IdempotencyKey)
		}
		return c, nil
	}
	if err := req.Validate(); err != nil {
		return Credit{}, err
	}
	if target.CustomerID != b.CustomerID || target.LineItem.ID != req.LineItemID {
		return Credit{}, fmt.Errorf("%w: %s", ErrLineItemNotFound, req.LineItemID)
	}
	if target.CreditedElsewhere < 0 || target.LineItem.Amount <= 0 {
		return Credit{}, fmt.Errorf("%w: invalid credit target", ErrLineItemNotFound)
	}
	remaining, err := target.LineItem.Amount.Sub(target.CreditedElsewhere)
	if err != nil {
		return Credit{}, fmt.Errorf("add credit to bill %s: %w", b.ID, err)
	}
	for _, c := range b.Credits {
		if c.LineItemID != req.LineItemID {
			continue
		}
		if remaining, err = remaining.Sub(c.Amount); err != nil {
			return Credit{}, fmt.Errorf("add credit to bill %s: %w", b.ID, err)
		}
	}
	if req.Amount > remaining {
		return Credit{}, fmt.Errorf("%w: %d micros remaining", ErrCreditExceedsLineItem, remaining)
	}
	totals := b.Totals.Clone()
	if err := totals.Sub(target.LineItem.Currency, req.Amount); err != nil {
		return Credit{}, fmt.Errorf("add credit to bill %s: %w", b.ID, err)
	}
	c := Credit{
		ID:             fmt.Sprintf("%s-cr-%04d", b.ID, len(b.Credits)+1),
		BillID:         b.ID,
		IdempotencyKey: req.IdempotencyKey,
		LineItemID:     req.LineItemID,
		OriginalBillID: target.LineItem.BillID,
		Reason:         req.Reason,
		Amount:         req.Amount,
		Currency:       target.LineItem.Currency,
		Category:       target.LineItem.Category,
		AddedAt:        now.UTC(),
	}
	b.Credits = append(b.Credits, c)
	b.Totals = totals
	return c, nil
}

// Close closes b at time now and returns its Invoice. The Invoice holds copies of
// b's Line Items, Credits and Totals, so later changes to b do not affect it. A
// closed Bill returns an error wrapping ErrBillClosed. If the Totals of b do not
// equal its Line Items minus its Credits, Close returns an error and leaves b open.
func (b *Bill) Close(now time.Time) (Invoice, error) {
	if b.Status != BillOpen {
		return Invoice{}, fmt.Errorf("%w: %s", ErrBillClosed, b.ID)
	}
	totals := money.Totals{}
	for _, li := range b.LineItems {
		if err := totals.Add(li.Currency, li.Amount); err != nil {
			return Invoice{}, fmt.Errorf("close bill %s: %w", b.ID, err)
		}
	}
	for _, c := range b.Credits {
		if err := totals.Sub(c.Currency, c.Amount); err != nil {
			return Invoice{}, fmt.Errorf("close bill %s: %w", b.ID, err)
		}
	}
	if !totalsEqual(totals, b.Totals) {
		return Invoice{}, fmt.Errorf("bill %s: %w", b.ID, ErrTotalsInvariant)
	}
	b.Status = BillClosed
	return Invoice{
		BillID:     b.ID,
		CustomerID: b.CustomerID,
		Sequence:   b.Sequence,
		Period:     b.Period,
		ClosedAt:   now.UTC(),
		LineItems:  append([]LineItem{}, b.LineItems...),
		Credits:    append([]Credit{}, b.Credits...),
		Totals:     b.Totals.Clone(),
	}, nil
}

// totalsEqual reports whether a and b hold the same Amount in every Currency. A
// missing Currency counts as zero.
func totalsEqual(a, b money.Totals) bool {
	for c, m := range a {
		if b[c] != m {
			return false
		}
	}
	for c, m := range b {
		if a[c] != m {
			return false
		}
	}
	return true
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
