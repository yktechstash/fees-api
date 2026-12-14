package billing

import (
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/google/uuid"

	"encore.app/money"
)

// Status is the lifecycle state of a Bill.
type Status string

const (
	// StatusOpen: the Bill accepts Line Items.
	StatusOpen Status = "OPEN"
	// StatusClosing: the Bill rejects new Line Items and is making its Invoice.
	StatusClosing Status = "CLOSING"
	// StatusClosed: the Invoice is saved. Nothing on the Bill changes again.
	StatusClosed Status = "CLOSED"
)

// CloseReason records what closed a Bill.
type CloseReason string

const (
	// ClosePeriodEnded: the timer at the end of the Billing Period fired (R5).
	ClosePeriodEnded CloseReason = "PERIOD_ENDED"
	// CloseRequested: the caller sent a close request (R6).
	CloseRequested CloseReason = "REQUESTED"
)

// TransactionType says whether a Line Item adds to or removes from a total.
type TransactionType string

const (
	Charge TransactionType = "CHARGE"
	Refund TransactionType = "REFUND"
)

// DateLayout is the only date format the API accepts and returns (R4).
const DateLayout = "2006-01-02"

// uuidNamespace scopes the name-based UUIDs this package makes.
var uuidNamespace = uuid.MustParse("6f1c3f0e-5b8e-4a55-9a52-6c7d0b3e9a10")

// NewBillID makes the Bill ID from the customer ID and the create request's
// Idempotency Key, so a retried create finds the same Bill (R2).
func NewBillID(customerID, idempotencyKey string) string {
	// Length-prefix the customer ID so ("a/b","c") and ("a","b/c") differ.
	name := fmt.Sprintf("bill:%d:%s:%s", len(customerID), customerID, idempotencyKey)
	return uuid.NewSHA1(uuidNamespace, []byte(name)).String()
}

// InvoiceID makes the Invoice ID from the Bill ID, so a retried save writes
// the same Invoice (R16).
func InvoiceID(billID string) string {
	return uuid.NewSHA1(uuidNamespace, []byte("invoice:"+billID)).String()
}

// WorkflowID is the Temporal workflow ID of a Bill: the Bill ID itself (R1).
// The workflow refuses to run unless the Bill ID is a canonical UUID and its
// workflow ID equals it, so the API can find a workflow started by hand (for
// example from the Temporal UI).
func WorkflowID(billID string) string { return billID }

// IsCanonicalID reports whether id is a UUID in its one canonical spelling:
// lower case with hyphens (R1, R28).
func IsCanonicalID(id string) bool {
	u, err := uuid.Parse(id)
	return err == nil && u.String() == id
}

// Period is a Billing Period: two calendar dates, both included.
type Period struct {
	Start time.Time // 00:00 UTC on the first day
	End   time.Time // 00:00 UTC on the last day
}

// ParsePeriod parses a Billing Period and checks that End is not before
// Start (R4).
func ParsePeriod(start, end string) (Period, error) {
	s, err := time.Parse(DateLayout, start)
	if err != nil {
		return Period{}, fmt.Errorf("period_start must be YYYY-MM-DD: %q", start)
	}
	e, err := time.Parse(DateLayout, end)
	if err != nil {
		return Period{}, fmt.Errorf("period_end must be YYYY-MM-DD: %q", end)
	}
	if e.Before(s) {
		return Period{}, errors.New("period_end must not be before period_start")
	}
	return Period{Start: s, End: e}, nil
}

// CheckNotEnded returns an error if the last day of p is before the UTC date
// of now (R4). The API calls it when a Bill is created.
func (p Period) CheckNotEnded(now time.Time) error {
	u := now.UTC()
	today := time.Date(u.Year(), u.Month(), u.Day(), 0, 0, 0, 0, time.UTC)
	if p.End.Before(today) {
		return errors.New("period_end must not be before today")
	}
	return nil
}

// CloseAt is when the period-end timer closes the Bill: 00:00 UTC on the day
// after the last day (R5).
func (p Period) CloseAt() time.Time { return p.End.AddDate(0, 0, 1) }

// cycleDate is the given day of a month. A day past the month's last day
// becomes the last day, so cycle day 31 is 28 February. time.Date normalizes
// month 13 to January of the next year.
func cycleDate(year int, month time.Month, day int) time.Time {
	if last := time.Date(year, month+1, 0, 0, 0, 0, 0, time.UTC).Day(); day > last {
		day = last
	}
	return time.Date(year, month, day, 0, 0, 0, 0, time.UTC)
}

// IsMonthlyCycle reports whether p is one card-style monthly cycle for the
// cycle day (R29): it starts on the cycle day of its month and ends on the
// day before the cycle day of the next month. For cycle day 15 that is
// 15 January to 14 February; for cycle day 1 it is a calendar month.
func (p Period) IsMonthlyCycle(cycleDay int) bool {
	if cycleDay < 1 || cycleDay > 31 {
		return false
	}
	y, m := p.Start.Year(), p.Start.Month()
	return p.Start.Equal(cycleDate(y, m, cycleDay)) && p.End.Equal(cycleDate(y, m+1, cycleDay).AddDate(0, 0, -1))
}

// NextCycle is the monthly cycle after p (R30). It starts on the day after
// p ends and keeps the cycle day: 15 January to 14 February gives
// 15 February to 14 March. p must be a monthly cycle for cycleDay.
func (p Period) NextCycle(cycleDay int) Period {
	s := p.End.AddDate(0, 0, 1)
	return Period{Start: s, End: cycleDate(s.Year(), s.Month()+1, cycleDay).AddDate(0, 0, -1)}
}

// NextBillID is the Bill ID of the bill that a recurring bill opens when its
// period ends (R30). It depends only on the previous Bill ID, so a retried
// open finds the same bill. The "next-bill:" prefix keeps it apart from the
// IDs that NewBillID makes.
func NextBillID(previousBillID string) string {
	return uuid.NewSHA1(uuidNamespace, []byte("next-bill:"+previousBillID)).String()
}

// Next is the input of the next bill in a recurring chain (R30).
func (in WorkflowInput) Next(p Period) WorkflowInput {
	n := p.NextCycle(in.CycleDay)
	return WorkflowInput{
		BillID: NextBillID(in.BillID), CustomerID: in.CustomerID,
		PeriodStart: n.Start.Format(DateLayout), PeriodEnd: n.End.Format(DateLayout),
		IsRecurring: true, CycleDay: in.CycleDay, PreviousBillID: in.BillID,
	}
}

// WorkflowInput starts a Bill workflow.
type WorkflowInput struct {
	BillID      string `json:"bill_id"`
	CustomerID  string `json:"customer_id"`
	PeriodStart string `json:"period_start"`
	PeriodEnd   string `json:"period_end"`
	// IsRecurring: when the period ends, the workflow opens the next bill
	// (R30). CycleDay is the day of the month that each cycle starts on.
	IsRecurring bool `json:"is_recurring,omitempty"`
	CycleDay    int  `json:"cycle_day,omitempty"`
	// PreviousBillID is set on a bill that a recurring bill opened.
	PreviousBillID string `json:"previous_bill_id,omitempty"`
}

// LineItem is one entry on a Bill. TransactionID and RefundedTransactionID
// are stored as NormalizeTransactionID gives them (R11), so a caller that
// compares a request body with a LineItem must normalize the request's IDs
// first.
type LineItem struct {
	// IdempotencyKey is the key of the request that added the Line Item. The
	// API uses it to answer a retry after the Bill closed (R12).
	IdempotencyKey        string          `json:"idempotency_key"`
	TransactionID         string          `json:"transaction_id"`
	TransactionType       TransactionType `json:"transaction_type"`
	AmountMicros          money.Micros    `json:"amount_micros"`
	Currency              money.Currency  `json:"currency"`
	Description           string          `json:"description"`
	RefundedTransactionID string          `json:"refunded_transaction_id,omitempty"`
	AddedAt               time.Time       `json:"added_at"`
}

// AddLineItemRequest is the payload of the add-line-item update. The
// Idempotency Key is also the Temporal update ID (R12).
type AddLineItemRequest struct {
	IdempotencyKey        string          `json:"idempotency_key"`
	TransactionID         string          `json:"transaction_id"`
	TransactionType       TransactionType `json:"transaction_type"`
	AmountMicros          money.Micros    `json:"amount_micros"`
	Currency              money.Currency  `json:"currency"`
	Description           string          `json:"description"`
	RefundedTransactionID string          `json:"refunded_transaction_id,omitempty"`
}

// Validate checks the shape of the request (R3, R9, R10). It does not look
// at the Bill.
func (r AddLineItemRequest) Validate() error {
	switch {
	case strings.TrimSpace(r.IdempotencyKey) == "":
		return errors.New("idempotency key is required")
	case !validTransactionID(r.TransactionID):
		return errors.New(txIDRule("transaction_id"))
	case r.TransactionType != Charge && r.TransactionType != Refund:
		return fmt.Errorf("transaction_type must be CHARGE or REFUND, not %q", r.TransactionType)
	case r.AmountMicros <= 0:
		return errors.New("amount_micros must be positive")
	case !r.Currency.Valid():
		return fmt.Errorf("currency must be GEL or USD, not %q", r.Currency)
	case strings.TrimSpace(r.Description) == "":
		return errors.New("description is required")
	}
	// R10: the refunded Transaction ID must be there on a REFUND, and it is
	// not examined further.
	if r.TransactionType == Refund {
		if !validTransactionID(r.RefundedTransactionID) {
			return errors.New("a REFUND must have a refunded_transaction_id: " + txIDRule("refunded_transaction_id"))
		}
	} else if r.RefundedTransactionID != "" {
		return errors.New("a CHARGE must not have a refunded_transaction_id")
	}
	return nil
}

// MaxTransactionIDLen is the longest Transaction ID, in bytes (R9).
const MaxTransactionIDLen = 255

// validTransactionID reports whether s can be a Transaction ID (R9): it is
// 1 to MaxTransactionIDLen bytes of valid UTF-8, it has no leading or
// trailing white space, and it has no control characters. Postgres TEXT
// cannot hold a NUL byte, so an ID with one could never be reserved or saved.
// The caller's ID system decides the format.
func validTransactionID(s string) bool {
	return s != "" && len(s) <= MaxTransactionIDLen && utf8.ValidString(s) &&
		strings.TrimSpace(s) == s && strings.IndexFunc(s, unicode.IsControl) < 0
}

func txIDRule(field string) string {
	return fmt.Sprintf("%s must be 1 to %d bytes of UTF-8, with no leading or trailing white space and no control characters", field, MaxTransactionIDLen)
}

func isUUID(s string) bool {
	_, err := uuid.Parse(s)
	return err == nil && len(s) == 36
}

// NormalizeTransactionID gives one spelling per Transaction ID (R11). A UUID
// in the 36-character form xxxxxxxx-xxxx-xxxx-xxxx-xxxxxxxxxxxx is not case
// sensitive, so "ABC..." and "abc..." are the same ID. Any other ID, also a
// UUID in another form, is compared byte for byte.
func NormalizeTransactionID(s string) string {
	if isUUID(s) {
		return strings.ToLower(s)
	}
	return s
}

// Total is the net amount in one currency.
type Total struct {
	Currency     money.Currency `json:"currency"`
	AmountMicros money.Micros   `json:"amount_micros"`
}

// sortedTotals turns a Totals map into a list in a fixed order.
func sortedTotals(t money.Totals) []Total {
	out := make([]Total, 0, len(t))
	for c, m := range t {
		out = append(out, Total{Currency: c, AmountMicros: m})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Currency < out[j].Currency })
	return out
}

// applyLineItem adds or removes a Line Item's amount in t (R13). It returns
// money.ErrOverflow if the total leaves the int64 range (R14).
func applyLineItem(t money.Totals, typ TransactionType, c money.Currency, m money.Micros) error {
	if typ == Refund {
		return t.Sub(c, m)
	}
	return t.Add(c, m)
}

// BillState is the Bill as the get-bill query returns it.
type BillState struct {
	BillID      string      `json:"bill_id"`
	CustomerID  string      `json:"customer_id"`
	PeriodStart string      `json:"period_start"`
	PeriodEnd   string      `json:"period_end"`
	Status      Status      `json:"status"`
	LineItems   []LineItem  `json:"line_items"`
	Totals      []Total     `json:"totals"`
	CloseReason CloseReason `json:"close_reason,omitempty"`
	InvoiceID   string      `json:"invoice_id,omitempty"`
	IsRecurring bool        `json:"is_recurring,omitempty"`
	// PreviousBillID and NextBillID link the bills of a recurring chain.
	PreviousBillID string `json:"previous_bill_id,omitempty"`
	NextBillID     string `json:"next_bill_id,omitempty"`
}

// BillRecord is the index row the workflow writes when the Bill opens.
type BillRecord struct {
	BillID         string `json:"bill_id"`
	CustomerID     string `json:"customer_id"`
	PeriodStart    string `json:"period_start"`
	PeriodEnd      string `json:"period_end"`
	IsRecurring    bool   `json:"is_recurring,omitempty"`
	PreviousBillID string `json:"previous_bill_id,omitempty"`
}

// Invoice is the final statement of a closed Bill. Nothing changes it.
type Invoice struct {
	InvoiceID   string      `json:"invoice_id"`
	BillID      string      `json:"bill_id"`
	CustomerID  string      `json:"customer_id"`
	PeriodStart string      `json:"period_start"`
	PeriodEnd   string      `json:"period_end"`
	LineItems   []LineItem  `json:"line_items"`
	Totals      []Total     `json:"totals"`
	CloseReason CloseReason `json:"close_reason"`
	ClosedAt    time.Time   `json:"closed_at"`
}
