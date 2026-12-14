package fees

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"encore.app/billing"
	"encore.app/money"
)

func newStore() *Store { return &Store{db: db} }

func uuidFor(n string) string { return billing.NewBillID("store-test", n) }

func rec(billID, customer string) billing.BillRecord {
	return billing.BillRecord{BillID: billID, CustomerID: customer, PeriodStart: "2026-12-01", PeriodEnd: "2026-12-31"}
}

func TestRecordBillOpenedIsIdempotent(t *testing.T) {
	ctx, s := context.Background(), newStore()
	id := uuidFor(t.Name())
	require.NoError(t, s.RecordBillOpened(ctx, rec(id, "c-open")))
	require.NoError(t, s.RecordBillOpened(ctx, rec(id, "c-open")))
	b, found, err := s.getBill(ctx, id)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, billRow{BillID: id, CustomerID: "c-open", PeriodStart: "2026-12-01", PeriodEnd: "2026-12-31", Status: billing.StatusOpen}, b)

	_, found, err = s.getBill(ctx, uuidFor("missing"))
	require.NoError(t, err)
	require.False(t, found)
}

// Migration 2: Postgres itself refuses a transaction ID that is empty or
// longer than 255 bytes (SQLSTATE 23514, check_violation).
func TestTransactionIDLengthChecks(t *testing.T) {
	ctx := context.Background()
	bill := uuidFor(t.Name())
	for _, id := range []string{"", strings.Repeat("x", 256)} {
		_, err := db.Exec(ctx, `INSERT INTO transactions (transaction_id, bill_id) VALUES ($1, $2)`, id, bill)
		require.ErrorContains(t, err, "transactions_transaction_id_len", "len %d", len(id))
		require.ErrorContains(t, err, "23514", "len %d", len(id))
	}
	_, err := db.Exec(ctx, `INSERT INTO transactions (transaction_id, bill_id) VALUES ($1, $2)`, strings.Repeat("x", 255), bill)
	require.NoError(t, err, "255 bytes is the limit")
	var names []string
	rows, err := db.Query(ctx, `SELECT conname FROM pg_constraint WHERE conname LIKE '%transaction_id_len' ORDER BY conname`)
	require.NoError(t, err)
	for rows.Next() {
		var n string
		require.NoError(t, rows.Scan(&n))
		names = append(names, n)
	}
	require.NoError(t, rows.Err())
	require.Equal(t, []string{"invoice_line_items_refunded_transaction_id_len", "invoice_line_items_transaction_id_len", "transactions_transaction_id_len"}, names)
}

func TestReserveTransaction(t *testing.T) {
	ctx, s := context.Background(), newStore()
	tx, b1, b2 := t.Name()+"/Tx-1", uuidFor(t.Name()+"b1"), uuidFor(t.Name()+"b2")
	require.NoError(t, s.ReserveTransaction(ctx, tx, b1))
	require.NoError(t, s.ReserveTransaction(ctx, tx, b1), "a retry for the same bill succeeds")
	require.ErrorIs(t, s.ReserveTransaction(ctx, tx, b2), billing.ErrTransactionExists)
}

// Concurrent reservations of one ID: exactly one bill wins, and no call
// fails with an infrastructure error.
func TestReserveTransactionConcurrent(t *testing.T) {
	ctx, s := context.Background(), newStore()
	for round := 0; round < 20; round++ {
		tx := uuidFor(fmt.Sprintf("%s-tx-%d", t.Name(), round))
		const n = 8
		errsCh := make(chan error, n)
		var wg sync.WaitGroup
		for i := 0; i < n; i++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				errsCh <- s.ReserveTransaction(ctx, tx, uuidFor(fmt.Sprintf("%s-b-%d-%d", t.Name(), round, i)))
			}(i)
		}
		wg.Wait()
		close(errsCh)
		won := 0
		for err := range errsCh {
			if err == nil {
				won++
				continue
			}
			require.ErrorIs(t, err, billing.ErrTransactionExists)
		}
		require.Equal(t, 1, won)
	}
}

func TestSaveInvoiceIsIdempotentAndClosesRow(t *testing.T) {
	ctx, s := context.Background(), newStore()
	billID := uuidFor(t.Name())
	require.NoError(t, s.RecordBillOpened(ctx, rec(billID, "c-inv")))
	at := time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)
	inv := billing.Invoice{
		InvoiceID: billing.InvoiceID(billID), BillID: billID, CustomerID: "c-inv",
		PeriodStart: "2026-12-01", PeriodEnd: "2026-12-31",
		LineItems: []billing.LineItem{
			{IdempotencyKey: "k1", TransactionID: uuidFor(t.Name() + "t1"), TransactionType: billing.Charge, AmountMicros: 1_500_000, Currency: money.USD, Description: "wire fee", AddedAt: at},
			{IdempotencyKey: "k2", TransactionID: t.Name() + "/Refund-2", TransactionType: billing.Refund, AmountMicros: 3_000_000, Currency: money.USD, Description: "refund", RefundedTransactionID: t.Name() + "/Old-1", AddedAt: at},
		},
		Totals:      []billing.Total{{Currency: money.USD, AmountMicros: -1_500_000}},
		CloseReason: billing.ClosePeriodEnded,
		ClosedAt:    time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC),
	}
	require.NoError(t, s.SaveInvoice(ctx, inv))
	require.NoError(t, s.SaveInvoice(ctx, inv), "a retry does not make a second invoice")

	got, found, err := s.getInvoice(ctx, inv.InvoiceID)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, inv, got)

	b, _, err := s.getBill(ctx, billID)
	require.NoError(t, err)
	require.Equal(t, billing.StatusClosed, b.Status)
	require.Equal(t, inv.InvoiceID, b.InvoiceID)

	li, found, err := s.findInvoiceLineItem(ctx, inv.InvoiceID, "k2")
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, inv.LineItems[1], li)
	_, found, err = s.findInvoiceLineItem(ctx, inv.InvoiceID, "nope")
	require.NoError(t, err)
	require.False(t, found)
}

func TestSaveInvoiceWithoutOpenRow(t *testing.T) {
	ctx, s := context.Background(), newStore()
	billID := uuidFor(t.Name())
	inv := billing.Invoice{InvoiceID: billing.InvoiceID(billID), BillID: billID, CustomerID: "c-norow",
		PeriodStart: "2026-12-01", PeriodEnd: "2026-12-31", LineItems: []billing.LineItem{}, Totals: []billing.Total{},
		CloseReason: billing.CloseRequested, ClosedAt: time.Date(2026, 12, 3, 0, 0, 0, 0, time.UTC)}
	require.NoError(t, s.SaveInvoice(ctx, inv))
	b, found, err := s.getBill(ctx, billID)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, billing.StatusClosed, b.Status)
}

func TestListBills(t *testing.T) {
	ctx, s := context.Background(), newStore()
	customer := "c-list-" + t.Name()
	open, closed := uuidFor(t.Name()+"open"), uuidFor(t.Name()+"closed")
	require.NoError(t, s.RecordBillOpened(ctx, rec(open, customer)))
	require.NoError(t, s.SaveInvoice(ctx, billing.Invoice{InvoiceID: billing.InvoiceID(closed), BillID: closed, CustomerID: customer,
		PeriodStart: "2026-11-01", PeriodEnd: "2026-11-30", CloseReason: billing.ClosePeriodEnded, ClosedAt: time.Now().UTC()}))

	all, err := s.listBills(ctx, customer, "")
	require.NoError(t, err)
	require.Len(t, all, 2)
	require.Equal(t, closed, all[0].BillID, "oldest period first")

	onlyOpen, err := s.listBills(ctx, customer, billing.StatusOpen)
	require.NoError(t, err)
	require.Len(t, onlyOpen, 1)
	require.Equal(t, open, onlyOpen[0].BillID)

	none, err := s.listBills(ctx, "nobody", "")
	require.NoError(t, err)
	require.Empty(t, none)
}
