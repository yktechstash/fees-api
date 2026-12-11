package billing

import (
	"encoding/json"
	"math"
	"testing"
	"time"

	"encore.app/money"
	"github.com/stretchr/testify/require"
)

var (
	testNow    = time.Date(2026, 5, 14, 10, 30, 0, 0, time.UTC)
	testPeriod = NewPeriod(testNow, time.UTC)
)

func wireRequest(key string, amount money.Micros, c money.Currency) LineItemRequest {
	return LineItemRequest{
		IdempotencyKey: key,
		Category:       CategoryWireTransfer,
		Description:    "Outgoing wire",
		Amount:         amount,
		Currency:       c,
		Reference:      "ref-" + key,
	}
}

func TestNewBill(t *testing.T) {
	b := NewBill("cust-1", 1, testPeriod)
	require.Equal(t, "cust-1-1", b.ID)
	require.Equal(t, "cust-1", b.CustomerID)
	require.Equal(t, 1, b.Sequence)
	require.Equal(t, testPeriod, b.Period)
	require.Equal(t, BillOpen, b.Status)
	require.NotNil(t, b.LineItems)
	require.Empty(t, b.LineItems)
	require.NotNil(t, b.Totals)
	require.Empty(t, b.Totals)
}

func TestBillAddLineItem(t *testing.T) {
	b := NewBill("cust-1", 1, testPeriod)
	added := time.Date(2026, 5, 14, 6, 0, 0, 0, time.FixedZone("+04", 4*60*60))
	usd := wireRequest("a", 1_000_000, money.USD)

	li, err := b.AddLineItem(usd, added)
	require.NoError(t, err)
	require.Equal(t, "cust-1-1-li-0001", li.ID)
	require.Equal(t, b.ID, li.BillID)
	require.Equal(t, usd.IdempotencyKey, li.IdempotencyKey)
	require.Equal(t, usd.Category, li.Category)
	require.Equal(t, usd.Description, li.Description)
	require.Equal(t, usd.Amount, li.Amount)
	require.Equal(t, usd.Currency, li.Currency)
	require.Equal(t, usd.Reference, li.Reference)
	require.True(t, added.Equal(li.AddedAt))
	require.Equal(t, time.UTC, li.AddedAt.Location())

	li2, err := b.AddLineItem(wireRequest("b", 2_000_000, money.GEL), testNow)
	require.NoError(t, err)
	require.Equal(t, "cust-1-1-li-0002", li2.ID)
	li3, err := b.AddLineItem(wireRequest("c", 500_000, money.USD), testNow)
	require.NoError(t, err)
	require.Equal(t, "cust-1-1-li-0003", li3.ID)

	replay, err := b.AddLineItem(usd, testNow.Add(time.Hour))
	require.NoError(t, err)
	require.Equal(t, li, replay)

	li4, err := b.AddLineItem(wireRequest("d", 1, money.GEL), testNow)
	require.NoError(t, err)
	require.Equal(t, "cust-1-1-li-0004", li4.ID, "replay must not consume an ID")

	require.Len(t, b.LineItems, 4)
	require.Equal(t, money.Totals{money.USD: 1_500_000, money.GEL: 2_000_001}, b.Totals)
}

func TestBillAddLineItemIdempotency(t *testing.T) {
	tests := []struct {
		name    string
		second  LineItemRequest
		wantErr error
	}{
		{name: "identical replay returns original", second: wireRequest("evt-1", 1_000_000, money.USD)},
		{name: "same key different amount conflicts", second: wireRequest("evt-1", 2_000_000, money.USD), wantErr: ErrIdempotencyConflict},
		{name: "same key invalid payload conflicts", second: wireRequest("evt-1", 0, money.USD), wantErr: ErrIdempotencyConflict},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b := NewBill("cust-1", 1, testPeriod)
			first, err := b.AddLineItem(wireRequest("evt-1", 1_000_000, money.USD), testNow)
			require.NoError(t, err)
			before := b.Totals.Clone()

			got, err := b.AddLineItem(tt.second, testNow.Add(time.Hour))
			if tt.wantErr != nil {
				require.ErrorIs(t, err, tt.wantErr)
				require.Equal(t, LineItem{}, got)
			} else {
				require.NoError(t, err)
				require.Equal(t, first, got)
			}
			require.Len(t, b.LineItems, 1)
			require.Equal(t, before, b.Totals)
		})
	}
}

func TestBillAddLineItemRejections(t *testing.T) {
	tests := []struct {
		name    string
		setup   func(b *Bill)
		req     LineItemRequest
		wantErr error
	}{
		{
			name:    "closed bill",
			setup:   func(b *Bill) { b.Status = BillClosed },
			req:     wireRequest("k", 1, money.USD),
			wantErr: ErrBillClosed,
		},
		{
			name:    "overflow",
			setup:   func(b *Bill) { b.Totals[money.USD] = math.MaxInt64 },
			req:     wireRequest("k", 1, money.USD),
			wantErr: money.ErrOverflow,
		},
		{
			name:    "blank description",
			setup:   func(b *Bill) {},
			req:     LineItemRequest{IdempotencyKey: "k", Category: CategoryWireTransfer, Description: " ", Amount: 1, Currency: money.USD},
			wantErr: ErrInvalidRequest,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b := NewBill("cust-1", 1, testPeriod)
			tt.setup(b)
			before := *b
			before.Totals = b.Totals.Clone()

			_, err := b.AddLineItem(tt.req, testNow)
			require.ErrorIs(t, err, tt.wantErr)
			require.Equal(t, before, *b)
		})
	}
}

func TestBillJSONRoundTrip(t *testing.T) {
	original := NewBill("cust-1", 1, testPeriod)
	_, err := original.AddLineItem(wireRequest("a", 1_000_000, money.USD), testNow)
	require.NoError(t, err)
	_, err = original.AddLineItem(wireRequest("b", 3_500_000, money.GEL), testNow.Add(time.Minute))
	require.NoError(t, err)

	data, err := json.Marshal(original)
	require.NoError(t, err)
	var got Bill
	require.NoError(t, json.Unmarshal(data, &got))
	require.Equal(t, *original, got)
}
