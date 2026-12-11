package billing

import (
	"testing"
	"time"

	"encore.app/money"
	"github.com/stretchr/testify/require"
)

func TestBillCloseBuildsInvoice(t *testing.T) {
	b, usd := openBillWithWireItem(t)
	gel, err := b.AddLineItem(wireRequest("gel", 2_000_000, money.GEL), testNow)
	require.NoError(t, err)
	_, err = b.AddCredit(creditRequest("cr-1", usd.ID, 400_000, CreditRefund), targetFor(usd), testNow)
	require.NoError(t, err)

	inv, err := b.Close(testNow.In(time.FixedZone("+04", 4*60*60)))
	require.NoError(t, err)
	require.Equal(t, BillClosed, b.Status)
	require.Equal(t, time.UTC, inv.ClosedAt.Location())
	require.Equal(t, Invoice{
		BillID:     b.ID,
		CustomerID: "cust-1",
		Sequence:   1,
		Period:     testPeriod,
		ClosedAt:   testNow,
		LineItems:  []LineItem{usd, gel},
		Credits:    b.Credits,
		Totals:     money.Totals{money.USD: 600_000, money.GEL: 2_000_000},
	}, inv)
}

func TestCloseEmptyBillInvoiceSlicesNotNil(t *testing.T) {
	inv, err := NewBill("cust-1", 1, testPeriod).Close(testNow)
	require.NoError(t, err)
	require.NotNil(t, inv.LineItems)
	require.Empty(t, inv.LineItems)
	require.NotNil(t, inv.Credits)
	require.Empty(t, inv.Credits)
}

func TestBillClosedRejectsChanges(t *testing.T) {
	b, _ := openBillWithWireItem(t)
	_, err := b.Close(testNow)
	require.NoError(t, err)
	before := snapshot(b)

	_, err = b.Close(testNow)
	require.ErrorIs(t, err, ErrBillClosed)
	_, err = b.AddLineItem(wireRequest("late", 1, money.USD), testNow)
	require.ErrorIs(t, err, ErrBillClosed)
	require.Equal(t, before, *b)
}

func TestInvoiceIsIndependentOfBill(t *testing.T) {
	b, li := openBillWithWireItem(t)
	_, err := b.AddCredit(creditRequest("cr-1", li.ID, 400_000, CreditRefund), targetFor(li), testNow)
	require.NoError(t, err)
	inv, err := b.Close(testNow)
	require.NoError(t, err)

	b.Totals[money.USD] = 0
	b.LineItems[0].Amount = 0
	b.Credits[0].Amount = 0

	require.Equal(t, money.Totals{money.USD: 600_000}, inv.Totals)
	require.Equal(t, li, inv.LineItems[0])
	require.Equal(t, money.Micros(400_000), inv.Credits[0].Amount)
}

func TestBillCloseDetectsTamperedTotals(t *testing.T) {
	b, _ := openBillWithWireItem(t)
	b.Totals[money.USD]++

	_, err := b.Close(testNow)
	require.ErrorIs(t, err, ErrTotalsInvariant)
	require.Equal(t, BillOpen, b.Status)
}

func TestTotalsEqual(t *testing.T) {
	tests := []struct {
		name string
		a, b money.Totals
		want bool
	}{
		{name: "both empty", a: money.Totals{}, b: money.Totals{}, want: true},
		{name: "zero entry equals missing", a: money.Totals{money.USD: 0}, b: money.Totals{}, want: true},
		{name: "missing vs non-zero differs", a: money.Totals{}, b: money.Totals{money.GEL: 5}, want: false},
		{name: "differing values", a: money.Totals{money.USD: 1}, b: money.Totals{money.USD: 2}, want: false},
		{name: "extra non-zero key on left", a: money.Totals{money.USD: 1, money.GEL: 5}, b: money.Totals{money.USD: 1}, want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, totalsEqual(tt.a, tt.b))
			require.Equal(t, tt.want, totalsEqual(tt.b, tt.a))
		})
	}
}
