package fees

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"

	"encore.dev/beta/errs"
	"encore.dev/rlog"

	"go.temporal.io/api/enums/v1"
	"go.temporal.io/api/serviceerror"
	"go.temporal.io/sdk/client"

	"encore.app/billing"
	"encore.app/money"
)

// Bill is a bill as the API shows it. For an OPEN or CLOSING bill the data
// comes from its workflow; for a CLOSED bill it comes from the invoice.
type Bill struct {
	HTTPStatus  int                 `json:"-" encore:"httpstatus"`
	BillID      string              `json:"bill_id"`
	CustomerID  string              `json:"customer_id"`
	PeriodStart string              `json:"period_start"`
	PeriodEnd   string              `json:"period_end"`
	Status      billing.Status      `json:"status"`
	LineItems   []Item              `json:"line_items"`
	Totals      []billing.Total     `json:"totals"`
	CloseReason billing.CloseReason `json:"close_reason,omitempty"`
	InvoiceID   string              `json:"invoice_id,omitempty"`
	// IsRecurring, PreviousBillID and NextBillID describe a recurring chain
	// (R29, R30). A bill that does not recur shows none of them.
	IsRecurring    bool   `json:"is_recurring,omitempty"`
	PreviousBillID string `json:"previous_bill_id,omitempty"`
	NextBillID     string `json:"next_bill_id,omitempty"`
}

// Item is a line item as the API shows it. The Idempotency-Key is a request
// header only: the workflow and the invoice keep it to answer retries (R12),
// but no response body carries it.
type Item struct {
	TransactionID         string                  `json:"transaction_id"`
	TransactionType       billing.TransactionType `json:"transaction_type"`
	AmountMicros          money.Micros            `json:"amount_micros"`
	Currency              money.Currency          `json:"currency"`
	Description           string                  `json:"description"`
	RefundedTransactionID string                  `json:"refunded_transaction_id,omitempty"`
	AddedAt               time.Time               `json:"added_at"`
}

func toItem(li billing.LineItem) Item {
	return Item{TransactionID: li.TransactionID, TransactionType: li.TransactionType, AmountMicros: li.AmountMicros,
		Currency: li.Currency, Description: li.Description, RefundedTransactionID: li.RefundedTransactionID,
		AddedAt: li.AddedAt}
}

func toItems(ls []billing.LineItem) []Item {
	out := make([]Item, 0, len(ls))
	for _, li := range ls {
		out = append(out, toItem(li))
	}
	return out
}

// Invoice is an invoice as the API shows it.
type Invoice struct {
	InvoiceID   string              `json:"invoice_id"`
	BillID      string              `json:"bill_id"`
	CustomerID  string              `json:"customer_id"`
	PeriodStart string              `json:"period_start"`
	PeriodEnd   string              `json:"period_end"`
	LineItems   []Item              `json:"line_items"`
	Totals      []billing.Total     `json:"totals"`
	CloseReason billing.CloseReason `json:"close_reason"`
	ClosedAt    time.Time           `json:"closed_at"`
}

// CreateBillParams opens a bill.
type CreateBillParams struct {
	IdempotencyKey string `header:"Idempotency-Key"`
	CustomerID     string `json:"customer_id"`
	PeriodStart    string `json:"period_start"`
	PeriodEnd      string `json:"period_end"`
	// IsRecurring: when the period ends, the system opens the next monthly
	// cycle (R29, R30). The period must then be one monthly cycle.
	IsRecurring bool `json:"is_recurring,omitempty"`
}

// CreateBill opens a bill and starts its workflow (spec: create a bill).
//
//encore:api public method=POST path=/bills
func (s *Service) CreateBill(ctx context.Context, p *CreateBillParams) (*Bill, error) {
	if strings.TrimSpace(p.IdempotencyKey) == "" {
		return nil, invalid("the Idempotency-Key header is required") // R3
	}
	if strings.TrimSpace(p.CustomerID) == "" {
		return nil, invalid("customer_id is required")
	}
	period, err := billing.ParsePeriod(p.PeriodStart, p.PeriodEnd)
	if err != nil {
		return nil, invalid(err.Error())
	}
	cycleDay := 0
	if p.IsRecurring {
		cycleDay = period.Start.Day()
		if !period.IsMonthlyCycle(cycleDay) { // R29
			return nil, invalid("a recurring bill must be one monthly cycle: period_end must be the day before the same day of the next month (for example 2027-01-15 to 2027-02-14)")
		}
	}
	billID := billing.NewBillID(p.CustomerID, p.IdempotencyKey)

	// R21: a bill that exists is the answer. The API does not apply R4 to it.
	if row, found, err := s.store.getBill(ctx, billID); err != nil {
		return nil, fromStore(err)
	} else if found {
		return s.existingBill(ctx, row, p)
	}

	if err := period.CheckNotEnded(s.now()); err != nil {
		return nil, invalid(err.Error()) // R4
	}

	// R22. Without WorkflowExecutionErrorWhenAlreadyStarted the SDK hides
	// AlreadyStarted and gives the run of the existing workflow, so a request
	// could not know that a different request started it.
	in := billing.WorkflowInput{BillID: billID, CustomerID: p.CustomerID, PeriodStart: p.PeriodStart, PeriodEnd: p.PeriodEnd,
		IsRecurring: p.IsRecurring, CycleDay: cycleDay}
	tctx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()
	_, err = s.temporal.ExecuteWorkflow(tctx, client.StartWorkflowOptions{
		ID:                                       billing.WorkflowID(billID),
		TaskQueue:                                billing.TaskQueue,
		WorkflowIDReusePolicy:                    enums.WORKFLOW_ID_REUSE_POLICY_REJECT_DUPLICATE,
		WorkflowExecutionErrorWhenAlreadyStarted: true,
	}, billing.BillWorkflow, in)
	var started *serviceerror.WorkflowExecutionAlreadyStarted
	switch {
	case errors.As(err, &started):
		return s.createStartedElsewhere(ctx, billID, p)
	case err != nil:
		return nil, fromTemporal(tctx, err)
	}

	// This request started the workflow, so its body is the workflow input.
	// The workflow writes the same row; the API writes it so that a GET right
	// after the create finds the bill.
	rec := billing.BillRecord{BillID: billID, CustomerID: p.CustomerID, PeriodStart: p.PeriodStart, PeriodEnd: p.PeriodEnd,
		IsRecurring: p.IsRecurring}
	if err := s.store.RecordBillOpened(ctx, rec); err != nil {
		return nil, fromStore(err)
	}
	row, _, err := s.store.getBill(ctx, billID)
	if err != nil {
		return nil, fromStore(err)
	}
	if !sameBody(row, p) {
		return nil, bodyReused()
	}
	return &Bill{
		HTTPStatus: http.StatusCreated, BillID: row.BillID, CustomerID: row.CustomerID,
		PeriodStart: row.PeriodStart, PeriodEnd: row.PeriodEnd, Status: billing.StatusOpen,
		LineItems: []Item{}, Totals: []billing.Total{}, IsRecurring: row.IsRecurring,
	}, nil
}

// createStartedElsewhere is R22 when Temporal says that the workflow ID is
// used: an earlier request with this key started the workflow. This request
// must not write the row from its own body, because its period can be
// different from the workflow input.
func (s *Service) createStartedElsewhere(ctx context.Context, billID string, p *CreateBillParams) (*Bill, error) {
	row, found, err := s.store.getBill(ctx, billID)
	if err != nil {
		return nil, fromStore(err)
	}
	if found {
		return s.existingBill(ctx, row, p)
	}

	// No row yet: the workflow input is the truth. Any query failure
	// (including "not found") gives 503 or 504, and the caller retries.
	tctx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()
	state, running, err := s.query(tctx, billID)
	if err != nil {
		return nil, fromTemporal(tctx, err)
	}
	if !running {
		// The workflow is complete, but the invoice write also writes the
		// row. Only an operator can cause this.
		rlog.Error("workflow is complete but the bill has no row", "bill_id", billID)
		return nil, errs.B().Code(errs.Unavailable).Msg("bill " + billID + " has a complete workflow but no row; an operator must examine it").Err()
	}
	if state.PeriodStart != p.PeriodStart || state.PeriodEnd != p.PeriodEnd || state.IsRecurring != p.IsRecurring {
		return nil, bodyReused()
	}
	rec := billing.BillRecord{BillID: billID, CustomerID: state.CustomerID, PeriodStart: state.PeriodStart, PeriodEnd: state.PeriodEnd,
		IsRecurring: state.IsRecurring, PreviousBillID: state.PreviousBillID}
	if err := s.store.RecordBillOpened(ctx, rec); err != nil {
		return nil, fromStore(err)
	}
	if row, found, err = s.store.getBill(ctx, billID); err != nil || !found {
		return nil, fromStore(errors.Join(err, errors.New("bill row missing after insert")))
	}
	return s.existingBill(ctx, row, p)
}

// existingBill answers a create for a bill that has a row (R21): 400 if the
// period is different (R12), else 201 with the bill's current state, as
// GET /bills/:id gives it (so a CLOSING bill shows as CLOSING).
func (s *Service) existingBill(ctx context.Context, row billRow, p *CreateBillParams) (*Bill, error) {
	if !sameBody(row, p) {
		return nil, bodyReused()
	}
	b, err := s.billFromRow(ctx, row)
	if err != nil {
		return nil, err
	}
	b.HTTPStatus = http.StatusCreated
	return b, nil
}

// sameBody reports whether the bill row was made from a create with this
// body: the same period and the same is_recurring (R12).
func sameBody(row billRow, p *CreateBillParams) bool {
	return row.PeriodStart == p.PeriodStart && row.PeriodEnd == p.PeriodEnd && row.IsRecurring == p.IsRecurring
}

func bodyReused() error {
	return keyReused("this Idempotency-Key was used for a bill with a different period or is_recurring") // R12
}

// AddLineItemParams adds a line item.
type AddLineItemParams struct {
	IdempotencyKey        string                  `header:"Idempotency-Key"`
	TransactionID         string                  `json:"transaction_id"`
	TransactionType       billing.TransactionType `json:"transaction_type"`
	AmountMicros          money.Micros            `json:"amount_micros"`
	Currency              money.Currency          `json:"currency"`
	Description           string                  `json:"description"`
	RefundedTransactionID string                  `json:"refunded_transaction_id,omitempty"`
}

// LineItem is the response of AddLineItem: an Item with its HTTP status.
type LineItem struct {
	HTTPStatus            int                     `json:"-" encore:"httpstatus"`
	TransactionID         string                  `json:"transaction_id"`
	TransactionType       billing.TransactionType `json:"transaction_type"`
	AmountMicros          money.Micros            `json:"amount_micros"`
	Currency              money.Currency          `json:"currency"`
	Description           string                  `json:"description"`
	RefundedTransactionID string                  `json:"refunded_transaction_id,omitempty"`
	AddedAt               time.Time               `json:"added_at"`
}

func lineItemResponse(li billing.LineItem) *LineItem {
	return &LineItem{HTTPStatus: http.StatusCreated,
		TransactionID: li.TransactionID, TransactionType: li.TransactionType, AmountMicros: li.AmountMicros,
		Currency: li.Currency, Description: li.Description, RefundedTransactionID: li.RefundedTransactionID,
		AddedAt: li.AddedAt}
}

// canonicalID gives the one spelling of a path ID (R28). Bill and invoice
// IDs are UUIDs in lower case; Postgres ignores case but Temporal workflow
// IDs do not, so "ABC…" is not "abc…". ok=false means the ID is
// not a UUID, so it cannot exist.
func canonicalID(id string) (string, bool) {
	if len(id) != 36 {
		return "", false
	}
	u, err := uuid.Parse(id)
	if err != nil {
		return "", false
	}
	return u.String(), true
}

// AddLineItem adds a charge or a refund with the add-line-item update (R7).
//
//encore:api public method=POST path=/bills/:id/line-items
func (s *Service) AddLineItem(ctx context.Context, id string, p *AddLineItemParams) (*LineItem, error) {
	id, ok := canonicalID(id)
	if !ok {
		return nil, notFound("bill does not exist: the ID is not a UUID")
	}
	req := billing.AddLineItemRequest{
		IdempotencyKey: p.IdempotencyKey, TransactionID: p.TransactionID, TransactionType: p.TransactionType,
		AmountMicros: p.AmountMicros, Currency: p.Currency, Description: p.Description,
		RefundedTransactionID: p.RefundedTransactionID,
	}
	if err := req.Validate(); err != nil {
		return nil, invalid(err.Error())
	}

	tctx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()
	item, err := s.update(tctx, id, req)
	if err != nil {
		if apiErr, ok := fromWorkflow(err, id); ok {
			return nil, apiErr
		}
		if !isGone(err) {
			return nil, fromTemporal(tctx, err)
		}
		// R24: no running workflow. Postgres says what happened.
		if item, err = s.lineItemOfClosedBill(ctx, id, req.IdempotencyKey); err != nil {
			return nil, err
		}
	}
	if !sameLineItem(item, req) {
		return nil, keyReused("this Idempotency-Key was used for a different line item") // R12
	}
	return lineItemResponse(item), nil
}

func (s *Service) update(ctx context.Context, billID string, req billing.AddLineItemRequest) (billing.LineItem, error) {
	h, err := s.temporal.UpdateWorkflow(ctx, client.UpdateWorkflowOptions{
		WorkflowID:   billing.WorkflowID(billID),
		UpdateID:     req.IdempotencyKey, // R12: Temporal also drops a repeated update ID
		UpdateName:   billing.UpdateAddLineItem,
		Args:         []interface{}{req},
		WaitForStage: client.WorkflowUpdateStageCompleted,
	})
	if err != nil {
		return billing.LineItem{}, err
	}
	var item billing.LineItem
	err = h.Get(ctx, &item)
	return item, err
}

func (s *Service) lineItemOfClosedBill(ctx context.Context, billID, key string) (billing.LineItem, error) {
	row, found, err := s.store.getBill(ctx, billID)
	switch {
	case err != nil:
		return billing.LineItem{}, fromStore(err)
	case !found:
		return billing.LineItem{}, notFound("bill " + billID + " does not exist")
	case row.Status != billing.StatusClosed:
		return billing.LineItem{}, inconsistent(billID)
	}
	item, found, err := s.store.findInvoiceLineItem(ctx, row.InvoiceID, key)
	if err != nil {
		return billing.LineItem{}, fromStore(err)
	}
	if !found {
		return billing.LineItem{}, notOpen(billID)
	}
	return item, nil
}

// sameLineItem reports whether item was made from a request with this body.
// The workflow and Postgres keep transaction IDs as
// billing.NormalizeTransactionID gives them, so the request's IDs are
// normalized before the compare.
func sameLineItem(item billing.LineItem, req billing.AddLineItemRequest) bool {
	return item.TransactionID == billing.NormalizeTransactionID(req.TransactionID) &&
		item.TransactionType == req.TransactionType &&
		item.AmountMicros == req.AmountMicros &&
		item.Currency == req.Currency &&
		item.Description == req.Description &&
		item.RefundedTransactionID == billing.NormalizeTransactionID(req.RefundedTransactionID)
}

// CloseBill sends the close-bill signal (R6) and gives the bill at the time
// of the close (R19). The invoice has the final totals.
//
//encore:api public method=POST path=/bills/:id/close
func (s *Service) CloseBill(ctx context.Context, id string) (*Bill, error) {
	id, ok := canonicalID(id)
	if !ok {
		return nil, notFound("bill does not exist: the ID is not a UUID")
	}
	row, found, err := s.store.getBill(ctx, id)
	if err != nil {
		return nil, fromStore(err)
	}
	if !found {
		return nil, notFound("bill " + id + " does not exist")
	}
	if row.Status == billing.StatusOpen {
		tctx, cancel := context.WithTimeout(ctx, s.timeout)
		defer cancel()
		err := s.temporal.SignalWorkflow(tctx, billing.WorkflowID(id), "", billing.SignalCloseBill, nil)
		if err != nil && !isGone(err) {
			return nil, fromTemporal(tctx, err)
		}
		// Not found: the bill closed, or R24. billFromRow tells which.
	}
	b, err := s.billFromRow(ctx, row)
	if err != nil {
		return nil, err
	}
	b.HTTPStatus = http.StatusAccepted
	return b, nil
}

// GetBill gives a bill with its line items and totals (R18).
//
//encore:api public method=GET path=/bills/:id
func (s *Service) GetBill(ctx context.Context, id string) (*Bill, error) {
	id, ok := canonicalID(id)
	if !ok {
		return nil, notFound("bill does not exist: the ID is not a UUID")
	}
	row, found, err := s.store.getBill(ctx, id)
	if err != nil {
		return nil, fromStore(err)
	}
	if !found {
		return nil, notFound("bill " + id + " does not exist")
	}
	return s.billFromRow(ctx, row)
}

// query sends the get-bill query to a running workflow. running=false means
// the workflow is complete (it closed, or an operator terminated it): Temporal
// rejects the query, because a complete workflow still answers queries with
// its last state, and a terminated bill would show as OPEN.
func (s *Service) query(tctx context.Context, billID string) (state billing.BillState, running bool, err error) {
	resp, err := s.temporal.QueryWorkflowWithOptions(tctx, &client.QueryWorkflowWithOptionsRequest{
		WorkflowID:           billing.WorkflowID(billID),
		QueryType:            billing.QueryGetBill,
		QueryRejectCondition: enums.QUERY_REJECT_CONDITION_NOT_OPEN,
	})
	if err != nil {
		return state, false, err
	}
	if resp.QueryRejected != nil {
		return state, false, nil
	}
	return state, true, resp.QueryResult.Get(&state)
}

// billFromRow gives the bill as R18 says: a CLOSED row from the invoice, an
// OPEN row from the workflow. A row that was OPEN is read again if the
// workflow is gone or CLOSED.
func (s *Service) billFromRow(ctx context.Context, row billRow) (*Bill, error) {
	if row.Status == billing.StatusClosed {
		return s.closedBill(ctx, row)
	}

	tctx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()
	state, running, err := s.query(tctx, row.BillID)
	if err != nil && !isGone(err) {
		return nil, fromTemporal(tctx, err)
	}
	if !running || state.Status == billing.StatusClosed {
		// The bill closed after the first read, or R24. Postgres tells.
		row, _, err := s.store.getBill(ctx, row.BillID)
		if err != nil {
			return nil, fromStore(err)
		}
		if row.Status != billing.StatusClosed {
			return nil, inconsistent(row.BillID) // R24
		}
		return s.closedBill(ctx, row)
	}
	return &Bill{
		HTTPStatus: http.StatusOK, BillID: state.BillID, CustomerID: state.CustomerID,
		PeriodStart: state.PeriodStart, PeriodEnd: state.PeriodEnd, Status: state.Status,
		LineItems: toItems(state.LineItems), Totals: state.Totals, CloseReason: state.CloseReason,
		IsRecurring: state.IsRecurring, PreviousBillID: state.PreviousBillID, NextBillID: state.NextBillID,
	}, nil
}

func (s *Service) closedBill(ctx context.Context, row billRow) (*Bill, error) {
	inv, found, err := s.store.getInvoice(ctx, row.InvoiceID)
	if err != nil {
		return nil, fromStore(err)
	}
	if !found {
		return nil, fromStore(errors.New("invoice of a CLOSED bill is missing"))
	}
	return &Bill{
		HTTPStatus: http.StatusOK, BillID: row.BillID, CustomerID: row.CustomerID,
		PeriodStart: row.PeriodStart, PeriodEnd: row.PeriodEnd, Status: billing.StatusClosed,
		LineItems: toItems(inv.LineItems), Totals: inv.Totals, CloseReason: inv.CloseReason, InvoiceID: inv.InvoiceID,
		IsRecurring: row.IsRecurring, PreviousBillID: row.PreviousBillID, NextBillID: row.NextBillID,
	}, nil
}

// ListBillsParams filters the list of bills.
type ListBillsParams struct {
	CustomerID string `query:"customer_id"`
	Status     string `query:"status"`
}

// BillSummary is one bill in a list. It has no line items.
type BillSummary struct {
	BillID      string         `json:"bill_id"`
	CustomerID  string         `json:"customer_id"`
	PeriodStart string         `json:"period_start"`
	PeriodEnd   string         `json:"period_end"`
	Status      billing.Status `json:"status"`
	InvoiceID   string         `json:"invoice_id,omitempty"`

	IsRecurring    bool   `json:"is_recurring,omitempty"`
	PreviousBillID string `json:"previous_bill_id,omitempty"`
	NextBillID     string `json:"next_bill_id,omitempty"`
}

// BillList is the response of ListBills.
type BillList struct {
	Bills []BillSummary `json:"bills"`
}

// ListBills gives the bills of a customer. A CLOSING bill shows as OPEN.
//
//encore:api public method=GET path=/bills
func (s *Service) ListBills(ctx context.Context, p *ListBillsParams) (*BillList, error) {
	if strings.TrimSpace(p.CustomerID) == "" {
		return nil, invalid("customer_id is required")
	}
	status := billing.Status(p.Status)
	if status != "" && status != billing.StatusOpen && status != billing.StatusClosed {
		return nil, invalid("status must be OPEN or CLOSED")
	}
	rows, err := s.store.listBills(ctx, p.CustomerID, status)
	if err != nil {
		return nil, fromStore(err)
	}
	out := &BillList{Bills: make([]BillSummary, 0, len(rows))}
	for _, r := range rows {
		out.Bills = append(out.Bills, BillSummary{BillID: r.BillID, CustomerID: r.CustomerID,
			PeriodStart: r.PeriodStart, PeriodEnd: r.PeriodEnd, Status: r.Status, InvoiceID: r.InvoiceID,
			IsRecurring: r.IsRecurring, PreviousBillID: r.PreviousBillID, NextBillID: r.NextBillID})
	}
	return out, nil
}

// GetInvoice gives an invoice.
//
//encore:api public method=GET path=/invoices/:id
func (s *Service) GetInvoice(ctx context.Context, id string) (*Invoice, error) {
	id, ok := canonicalID(id)
	if !ok {
		return nil, notFound("invoice does not exist: the ID is not a UUID")
	}
	inv, found, err := s.store.getInvoice(ctx, id)
	if err != nil {
		return nil, fromStore(err)
	}
	if !found {
		return nil, notFound("invoice " + id + " does not exist")
	}
	return &Invoice{InvoiceID: inv.InvoiceID, BillID: inv.BillID, CustomerID: inv.CustomerID,
		PeriodStart: inv.PeriodStart, PeriodEnd: inv.PeriodEnd, LineItems: toItems(inv.LineItems),
		Totals: inv.Totals, CloseReason: inv.CloseReason, ClosedAt: inv.ClosedAt}, nil
}
