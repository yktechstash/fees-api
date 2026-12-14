package fees

import (
	"context"
	"errors"
	"fmt"
	"time"

	"encore.dev/storage/sqldb"

	"encore.app/billing"
	"encore.app/money"
)

// db holds the bill index, transaction-ID reservations and invoices.
var db = sqldb.NewDatabase("fees", sqldb.DatabaseConfig{Migrations: "./migrations"})

// Store is the Postgres implementation of billing.Store, plus the reads the
// API needs. Every write is idempotent, because Temporal retries activities.
type Store struct {
	db *sqldb.Database
}

var _ billing.Store = (*Store)(nil)

// billRow is one row of the bills table.
type billRow struct {
	BillID      string
	CustomerID  string
	PeriodStart string
	PeriodEnd   string
	Status      billing.Status // OPEN or CLOSED
	InvoiceID   string

	IsRecurring    bool
	PreviousBillID string
	NextBillID     string
}

// RecordBillOpened writes an OPEN row. An existing row stays as it is.
func (s *Store) RecordBillOpened(ctx context.Context, b billing.BillRecord) error {
	_, err := s.db.Exec(ctx, insertOpenBill,
		b.BillID, b.CustomerID, b.PeriodStart, b.PeriodEnd, b.IsRecurring, b.PreviousBillID)
	return err
}

const insertOpenBill = `
	INSERT INTO bills (bill_id, customer_id, period_start, period_end, status, is_recurring, previous_bill_id)
	VALUES ($1, $2, $3, $4, 'OPEN', $5, NULLIF($6, '')::uuid)
	ON CONFLICT (bill_id) DO NOTHING`

// OpenNextBill writes the OPEN row of the next bill of a recurring chain and
// sets next_bill_id on the previous bill, in one database transaction (R30).
// A retry changes nothing.
func (s *Store) OpenNextBill(ctx context.Context, previousBillID string, next billing.BillRecord) (err error) {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			_ = tx.Rollback()
		}
	}()
	if _, err = tx.Exec(ctx, insertOpenBill,
		next.BillID, next.CustomerID, next.PeriodStart, next.PeriodEnd, next.IsRecurring, next.PreviousBillID); err != nil {
		return err
	}
	if _, err = tx.Exec(ctx, `UPDATE bills SET next_bill_id = $2 WHERE bill_id = $1`, previousBillID, next.BillID); err != nil {
		return err
	}
	return tx.Commit()
}

// ReserveTransaction claims a transaction ID for a bill (R11). It succeeds
// again for the same bill.
//
// It uses two statements on purpose. If a concurrent transaction inserts the
// same ID, the INSERT waits for it and then does nothing. A SELECT in the
// same statement would use the snapshot from before that wait and find no
// row. A second statement takes a new snapshot (READ COMMITTED), so it sees
// the committed owner.
func (s *Store) ReserveTransaction(ctx context.Context, transactionID, billID string) error {
	if _, err := s.db.Exec(ctx, `
		INSERT INTO transactions (transaction_id, bill_id) VALUES ($1, $2)
		ON CONFLICT (transaction_id) DO NOTHING`, transactionID, billID); err != nil {
		return err
	}
	var owner string
	if err := s.db.QueryRow(ctx, `
		SELECT bill_id::text FROM transactions WHERE transaction_id = $1`, transactionID).Scan(&owner); err != nil {
		return err
	}
	if owner != billID {
		return billing.ErrTransactionExists
	}
	return nil
}

// SaveInvoice writes the invoice, its totals and line items, and sets the
// bill row to CLOSED, in one database transaction (R16). If the invoice
// exists, it only makes sure the row is CLOSED.
func (s *Store) SaveInvoice(ctx context.Context, inv billing.Invoice) (err error) {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			_ = tx.Rollback()
		}
	}()

	res, err := tx.Exec(ctx, `
		INSERT INTO invoices (invoice_id, bill_id, customer_id, period_start, period_end, close_reason, closed_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7)
		ON CONFLICT (invoice_id) DO NOTHING`,
		inv.InvoiceID, inv.BillID, inv.CustomerID, inv.PeriodStart, inv.PeriodEnd, string(inv.CloseReason), inv.ClosedAt)
	if err != nil {
		return err
	}
	if res.RowsAffected() == 1 {
		for _, t := range inv.Totals {
			if _, err = tx.Exec(ctx, `
				INSERT INTO invoice_totals (invoice_id, currency, amount_micros) VALUES ($1, $2, $3)`,
				inv.InvoiceID, string(t.Currency), int64(t.AmountMicros)); err != nil {
				return err
			}
		}
		for i, li := range inv.LineItems {
			if _, err = tx.Exec(ctx, `
				INSERT INTO invoice_line_items (invoice_id, position, idempotency_key, transaction_id,
					transaction_type, amount_micros, currency, description, refunded_transaction_id, added_at)
				VALUES ($1, $2, $3, $4, $5, $6, $7, $8, NULLIF($9, ''), $10)`,
				inv.InvoiceID, i, li.IdempotencyKey, li.TransactionID, string(li.TransactionType),
				int64(li.AmountMicros), string(li.Currency), li.Description, li.RefundedTransactionID, li.AddedAt); err != nil {
				return err
			}
		}
	}
	// The row can be missing if the API and the open activity both failed.
	if _, err = tx.Exec(ctx, `
		INSERT INTO bills (bill_id, customer_id, period_start, period_end, status, invoice_id)
		VALUES ($1, $2, $3, $4, 'CLOSED', $5)
		ON CONFLICT (bill_id) DO UPDATE SET status = 'CLOSED', invoice_id = EXCLUDED.invoice_id`,
		inv.BillID, inv.CustomerID, inv.PeriodStart, inv.PeriodEnd, inv.InvoiceID); err != nil {
		return err
	}
	return tx.Commit()
}

const billColumns = `bill_id::text, customer_id, to_char(period_start, 'YYYY-MM-DD'),
	to_char(period_end, 'YYYY-MM-DD'), status, COALESCE(invoice_id::text, ''),
	is_recurring, COALESCE(previous_bill_id::text, ''), COALESCE(next_bill_id::text, '')`

func scanBill(row interface{ Scan(...any) error }) (billRow, error) {
	var b billRow
	var status string
	err := row.Scan(&b.BillID, &b.CustomerID, &b.PeriodStart, &b.PeriodEnd, &status, &b.InvoiceID,
		&b.IsRecurring, &b.PreviousBillID, &b.NextBillID)
	b.Status = billing.Status(status)
	return b, err
}

// getBill returns the bill row, or found=false if there is none.
func (s *Store) getBill(ctx context.Context, billID string) (b billRow, found bool, err error) {
	b, err = scanBill(s.db.QueryRow(ctx, `SELECT `+billColumns+` FROM bills WHERE bill_id = $1`, billID))
	if errors.Is(err, sqldb.ErrNoRows) {
		return billRow{}, false, nil
	}
	return b, err == nil, err
}

// listBills returns the bills of a customer, oldest period first. An empty
// status means all statuses.
func (s *Store) listBills(ctx context.Context, customerID string, status billing.Status) ([]billRow, error) {
	rows, err := s.db.Query(ctx, `
		SELECT `+billColumns+` FROM bills
		WHERE customer_id = $1 AND ($2 = '' OR status = $2)
		ORDER BY period_start, created_at, bill_id`, customerID, string(status))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []billRow{}
	for rows.Next() {
		b, err := scanBill(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

// getInvoice returns the invoice, or found=false if there is none.
func (s *Store) getInvoice(ctx context.Context, invoiceID string) (inv billing.Invoice, found bool, err error) {
	var reason string
	err = s.db.QueryRow(ctx, `
		SELECT invoice_id::text, bill_id::text, customer_id, to_char(period_start, 'YYYY-MM-DD'),
			to_char(period_end, 'YYYY-MM-DD'), close_reason, closed_at
		FROM invoices WHERE invoice_id = $1`, invoiceID).
		Scan(&inv.InvoiceID, &inv.BillID, &inv.CustomerID, &inv.PeriodStart, &inv.PeriodEnd, &reason, &inv.ClosedAt)
	if errors.Is(err, sqldb.ErrNoRows) {
		return billing.Invoice{}, false, nil
	}
	if err != nil {
		return billing.Invoice{}, false, err
	}
	inv.CloseReason = billing.CloseReason(reason)
	inv.ClosedAt = inv.ClosedAt.UTC()
	if inv.Totals, err = s.invoiceTotals(ctx, invoiceID); err != nil {
		return billing.Invoice{}, false, err
	}
	if inv.LineItems, err = s.invoiceLineItems(ctx, invoiceID, ""); err != nil {
		return billing.Invoice{}, false, err
	}
	return inv, true, nil
}

func (s *Store) invoiceTotals(ctx context.Context, invoiceID string) ([]billing.Total, error) {
	rows, err := s.db.Query(ctx, `
		SELECT currency, amount_micros FROM invoice_totals WHERE invoice_id = $1 ORDER BY currency`, invoiceID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []billing.Total{}
	for rows.Next() {
		var c string
		var m int64
		if err := rows.Scan(&c, &m); err != nil {
			return nil, err
		}
		out = append(out, billing.Total{Currency: money.Currency(c), AmountMicros: money.Micros(m)})
	}
	return out, rows.Err()
}

// invoiceLineItems returns the line items of an invoice in order. A key
// that is not empty returns only the line item with that idempotency key.
func (s *Store) invoiceLineItems(ctx context.Context, invoiceID, key string) ([]billing.LineItem, error) {
	rows, err := s.db.Query(ctx, `
		SELECT idempotency_key, transaction_id::text, transaction_type, amount_micros, currency,
			description, COALESCE(refunded_transaction_id::text, ''), added_at
		FROM invoice_line_items
		WHERE invoice_id = $1 AND ($2 = '' OR idempotency_key = $2)
		ORDER BY position`, invoiceID, key)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []billing.LineItem{}
	for rows.Next() {
		var li billing.LineItem
		var typ, cur string
		var amt int64
		var at time.Time
		if err := rows.Scan(&li.IdempotencyKey, &li.TransactionID, &typ, &amt, &cur,
			&li.Description, &li.RefundedTransactionID, &at); err != nil {
			return nil, err
		}
		li.TransactionType = billing.TransactionType(typ)
		li.AmountMicros = money.Micros(amt)
		li.Currency = money.Currency(cur)
		li.AddedAt = at.UTC()
		out = append(out, li)
	}
	return out, rows.Err()
}

// findInvoiceLineItem returns the line item with this idempotency key on the
// invoice of a closed bill (R24).
func (s *Store) findInvoiceLineItem(ctx context.Context, invoiceID, key string) (billing.LineItem, bool, error) {
	if key == "" {
		return billing.LineItem{}, false, fmt.Errorf("empty idempotency key")
	}
	items, err := s.invoiceLineItems(ctx, invoiceID, key)
	if err != nil || len(items) == 0 {
		return billing.LineItem{}, false, err
	}
	return items[0], true, nil
}
