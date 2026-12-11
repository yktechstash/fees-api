package billing

import (
	"encoding/json"
	"math"
	"slices"
	"testing"
	"time"

	"encore.app/money"
	"github.com/stretchr/testify/require"
)

func creditRequest(key, lineItemID string, amount money.Micros, reason CreditReason) CreditRequest {
	return CreditRequest{IdempotencyKey: key, LineItemID: lineItemID, Amount: amount, Reason: reason}
}

// openBillWithWireItem returns an open Bill holding one USD Line Item of 1 major
// unit, and that Line Item.
func openBillWithWireItem(t *testing.T) (*Bill, LineItem) {
	t.Helper()
	b := NewBill("cust-1", 1, testPeriod)
	li, err := b.AddLineItem(wireRequest("li", 1_000_000, money.USD), testNow)
	require.NoError(t, err)
	return b, li
}

func targetFor(li LineItem) CreditTarget {
	return CreditTarget{CustomerID: "cust-1", LineItem: li}
}

// snapshot returns a copy of b that later changes to b cannot alias.
func snapshot(b *Bill) Bill {
	c := *b
	c.Totals = b.Totals.Clone()
	c.LineItems = slices.Clone(b.LineItems)
	c.Credits = slices.Clone(b.Credits)
	return c
}

func TestCreditRequestValidate(t *testing.T) {
	valid := creditRequest("cr-1", "cust-1-1-li-0001", 1_000_000, CreditRefund)
	tests := []struct {
		name    string
		mutate  func(r *CreditRequest)
		wantErr bool
	}{
		{name: "valid request", mutate: func(r *CreditRequest) {}},
		{name: "blank idempotency key", mutate: func(r *CreditRequest) { r.IdempotencyKey = " " }, wantErr: true},
		{name: "blank line item id", mutate: func(r *CreditRequest) { r.LineItemID = "\t" }, wantErr: true},
		{name: "zero amount", mutate: func(r *CreditRequest) { r.Amount = 0 }, wantErr: true},
		{name: "unknown reason", mutate: func(r *CreditRequest) { r.Reason = "LATE_FEE" }, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := valid
			tt.mutate(&r)
			err := r.Validate()
			if tt.wantErr {
				require.ErrorIs(t, err, ErrInvalidRequest)
				return
			}
			require.NoError(t, err)
		})
	}
}

func TestAddCreditAgainstOlderBillGoesNegative(t *testing.T) {
	older := NewBill("cust-1", 1, testPeriod)
	li, err := older.AddLineItem(wireRequest("li", 1_000_000, money.USD), testNow)
	require.NoError(t, err)

	b := NewBill("cust-1", 2, testPeriod)
	added := time.Date(2026, 5, 14, 6, 0, 0, 0, time.FixedZone("+04", 4*60*60))
	cr, err := b.AddCredit(creditRequest("cr-1", li.ID, li.Amount, CreditChargeback), targetFor(li), added)
	require.NoError(t, err)

	require.Equal(t, "cust-1-2-cr-0001", cr.ID)
	require.Equal(t, "cust-1-1", cr.OriginalBillID)
	require.Equal(t, money.USD, cr.Currency)
	require.Equal(t, CategoryWireTransfer, cr.Category)
	require.Equal(t, added.UTC(), cr.AddedAt)
	require.Equal(t, time.UTC, cr.AddedAt.Location())
	require.Equal(t, money.Totals{money.USD: -1_000_000}, b.Totals)
}

func TestAddCreditPartialUpToAmount(t *testing.T) {
	b, li := openBillWithWireItem(t)
	_, err := b.AddCredit(creditRequest("cr-1", li.ID, 400_000, CreditCorrection), targetFor(li), testNow)
	require.NoError(t, err)
	_, err = b.AddCredit(creditRequest("cr-2", li.ID, 600_000, CreditCorrection), targetFor(li), testNow)
	require.NoError(t, err)
	require.Equal(t, money.Totals{money.USD: 0}, b.Totals)

	got, ok := b.FindLineItem(li.ID)
	require.True(t, ok)
	require.Equal(t, li, got)
	_, ok = b.FindLineItem("missing")
	require.False(t, ok)
	cr, ok := b.FindCreditByKey("cr-2")
	require.True(t, ok)
	require.Equal(t, "cust-1-1-cr-0002", cr.ID)
	_, ok = b.FindCreditByKey("missing")
	require.False(t, ok)

	before := snapshot(b)
	_, err = b.AddCredit(creditRequest("cr-3", li.ID, 1, CreditCorrection), targetFor(li), testNow)
	require.ErrorIs(t, err, ErrCreditExceedsLineItem)
	require.Equal(t, before, *b)
}

func TestAddCreditCountsCreditedElsewhere(t *testing.T) {
	b, li := openBillWithWireItem(t)
	target := CreditTarget{CustomerID: "cust-1", LineItem: li, CreditedElsewhere: 700_000}

	before := snapshot(b)
	_, err := b.AddCredit(creditRequest("cr-1", li.ID, 400_000, CreditRefund), target, testNow)
	require.ErrorIs(t, err, ErrCreditExceedsLineItem)
	require.Equal(t, before, *b)

	cr, err := b.AddCredit(creditRequest("cr-2", li.ID, 300_000, CreditRefund), target, testNow)
	require.NoError(t, err)
	require.Equal(t, "cust-1-1-cr-0001", cr.ID)
}

func TestAddCreditLineItemsAreIndependent(t *testing.T) {
	b, a := openBillWithWireItem(t)
	bItem, err := b.AddLineItem(wireRequest("li-b", 2_000_000, money.USD), testNow)
	require.NoError(t, err)

	_, err = b.AddCredit(creditRequest("cr-a", a.ID, a.Amount, CreditRefund), targetFor(a), testNow)
	require.NoError(t, err)
	_, err = b.AddCredit(creditRequest("cr-b", bItem.ID, bItem.Amount, CreditRefund), targetFor(bItem), testNow)
	require.NoError(t, err)

	before := snapshot(b)
	_, err = b.AddCredit(creditRequest("cr-a2", a.ID, 1, CreditRefund), targetFor(a), testNow)
	require.ErrorIs(t, err, ErrCreditExceedsLineItem)
	require.Equal(t, before, *b)
}

func TestAddCreditIdempotentReplay(t *testing.T) {
	b, li := openBillWithWireItem(t)
	first, err := b.AddCredit(creditRequest("cr-1", li.ID, 300_000, CreditRefund), targetFor(li), testNow)
	require.NoError(t, err)
	before := snapshot(b)

	// The replay is checked before target checks, so an empty target is fine.
	got, err := b.AddCredit(creditRequest("cr-1", li.ID, 300_000, CreditRefund), CreditTarget{}, testNow.Add(time.Hour))
	require.NoError(t, err)
	require.Equal(t, first, got)
	require.Equal(t, before, *b)

	found, ok := b.FindCreditByKey("cr-1")
	require.True(t, ok)
	require.Equal(t, first, found)
	_, ok = b.FindLineItem("missing")
	require.False(t, ok)

	_, err = b.AddCredit(creditRequest("cr-1", li.ID, 400_000, CreditRefund), targetFor(li), testNow)
	require.ErrorIs(t, err, ErrIdempotencyConflict)
	require.Equal(t, before, *b)

	next, err := b.AddCredit(creditRequest("cr-2", li.ID, 100_000, CreditCorrection), targetFor(li), testNow)
	require.NoError(t, err)
	require.Equal(t, "cust-1-1-cr-0002", next.ID, "replay must not consume a Credit ID")
}

func TestAddCreditRejections(t *testing.T) {
	tests := []struct {
		name    string
		setup   func(b *Bill, tg *CreditTarget, r *CreditRequest)
		wantErr error
	}{
		{
			name:    "closed bill",
			setup:   func(b *Bill, _ *CreditTarget, _ *CreditRequest) { b.Status = BillClosed },
			wantErr: ErrBillClosed,
		},
		{
			name:    "target owned by another customer",
			setup:   func(_ *Bill, tg *CreditTarget, _ *CreditRequest) { tg.CustomerID = "cust-2" },
			wantErr: ErrLineItemNotFound,
		},
		{
			name:    "request names another line item",
			setup:   func(_ *Bill, _ *CreditTarget, r *CreditRequest) { r.LineItemID = "other-li" },
			wantErr: ErrLineItemNotFound,
		},
		{
			name:    "negative credited elsewhere",
			setup:   func(_ *Bill, tg *CreditTarget, _ *CreditRequest) { tg.CreditedElsewhere = -1 },
			wantErr: ErrLineItemNotFound,
		},
		{
			name:    "credited elsewhere above amount",
			setup:   func(_ *Bill, tg *CreditTarget, _ *CreditRequest) { tg.CreditedElsewhere = 1_000_001 },
			wantErr: ErrCreditExceedsLineItem,
		},
		{
			name:    "overflow in totals",
			setup:   func(b *Bill, _ *CreditTarget, _ *CreditRequest) { b.Totals[money.USD] = math.MinInt64 },
			wantErr: money.ErrOverflow,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b, li := openBillWithWireItem(t)
			tg := targetFor(li)
			r := creditRequest("cr-1", li.ID, 1_000_000, CreditRefund)
			tt.setup(b, &tg, &r)
			before := snapshot(b)

			_, err := b.AddCredit(r, tg, testNow)
			require.ErrorIs(t, err, tt.wantErr)
			require.Equal(t, before, *b)
		})
	}
}

func TestBillJSONRoundTripWithCredits(t *testing.T) {
	b, li := openBillWithWireItem(t)
	_, err := b.AddCredit(creditRequest("cr-1", li.ID, 400_000, CreditRefund), targetFor(li), testNow.Add(time.Minute))
	require.NoError(t, err)

	data, err := json.Marshal(b)
	require.NoError(t, err)
	var got Bill
	require.NoError(t, json.Unmarshal(data, &got))
	require.Equal(t, *b, got)
}
