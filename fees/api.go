package fees

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"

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
	LineItems   []billing.LineItem  `json:"line_items"`
	Totals      []billing.Total     `json:"totals"`
	CloseReason billing.CloseReason `json:"close_reason,omitempty"`
	InvoiceID   string              `json:"invoice_id,omitempty"`
}

// CreateBillParams opens a bill.
type CreateBillParams struct {
	IdempotencyKey string `header:"Idempotency-Key"`
	CustomerID     string `json:"customer_id"`
	PeriodStart    string `json:"period_start"`
	PeriodEnd      string `json:"period_end"`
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
	billID := billing.NewBillID(p.CustomerID, p.IdempotencyKey)

	// R21: a bill that exists is the answer, with no other check.
	if row, found, err := s.store.getBill(ctx, billID); err != nil {
		return nil, fromStore(err)
	} else if found {
		if row.PeriodStart != p.PeriodStart || row.PeriodEnd != p.PeriodEnd {
			return nil, keyReused("this Idempotency-Key was used for a bill with a different period") // R12
		}
		return s.billCreated(ctx, row)
	}

	if err := period.CheckNotEnded(s.now()); err != nil {
		return nil, invalid(err.Error()) // R4
	}

	in := billing.WorkflowInput{BillID: billID, CustomerID: p.CustomerID, PeriodStart: p.PeriodStart, PeriodEnd: p.PeriodEnd}
	tctx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()
	_, err = s.temporal.ExecuteWorkflow(tctx, client.StartWorkflowOptions{
		ID:                    billing.WorkflowID(billID),
		TaskQueue:             billing.TaskQueue,
		WorkflowIDReusePolicy: enums.WORKFLOW_ID_REUSE_POLICY_REJECT_DUPLICATE, // R22
	}, billing.BillWorkflow, in)
	var started *serviceerror.WorkflowExecutionAlreadyStarted
	if err != nil && !errors.As(err, &started) {
		return nil, fromTemporal(err)
	}

	// The workflow writes this row too; the API writes it so a GET right
	// after the create finds the bill.
	rec := billing.BillRecord{BillID: billID, CustomerID: p.CustomerID, PeriodStart: p.PeriodStart, PeriodEnd: p.PeriodEnd}
	if err := s.store.RecordBillOpened(ctx, rec); err != nil {
		return nil, fromStore(err)
	}
	row, _, err := s.store.getBill(ctx, billID)
	if err != nil {
		return nil, fromStore(err)
	}
	// A concurrent create with the same key can have written the row first.
	if row.PeriodStart != p.PeriodStart || row.PeriodEnd != p.PeriodEnd {
		return nil, keyReused("this Idempotency-Key was used for a bill with a different period") // R12
	}
	return s.billCreated(ctx, row)
}

func (s *Service) billCreated(ctx context.Context, row billRow) (*Bill, error) {
	if row.Status == billing.StatusClosed {
		b, err := s.closedBill(ctx, row)
		if err != nil {
			return nil, err
		}
		b.HTTPStatus = http.StatusCreated
		return b, nil
	}
	return &Bill{
		HTTPStatus: http.StatusCreated, BillID: row.BillID, CustomerID: row.CustomerID,
		PeriodStart: row.PeriodStart, PeriodEnd: row.PeriodEnd, Status: billing.StatusOpen,
		LineItems: []billing.LineItem{}, Totals: []billing.Total{},
	}, nil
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

// LineItem is the response of AddLineItem.
type LineItem struct {
	HTTPStatus            int                     `json:"-" encore:"httpstatus"`
	IdempotencyKey        string                  `json:"idempotency_key"`
	TransactionID         string                  `json:"transaction_id"`
	TransactionType       billing.TransactionType `json:"transaction_type"`
	AmountMicros          money.Micros            `json:"amount_micros"`
	Currency              money.Currency          `json:"currency"`
	Description           string                  `json:"description"`
	RefundedTransactionID string                  `json:"refunded_transaction_id,omitempty"`
	AddedAt               time.Time               `json:"added_at"`
}

func lineItemResponse(li billing.LineItem) *LineItem {
	return &LineItem{HTTPStatus: http.StatusCreated, IdempotencyKey: li.IdempotencyKey,
		TransactionID: li.TransactionID, TransactionType: li.TransactionType, AmountMicros: li.AmountMicros,
		Currency: li.Currency, Description: li.Description, RefundedTransactionID: li.RefundedTransactionID,
		AddedAt: li.AddedAt}
}

// validID: bill and invoice IDs are UUIDs. Any other ID cannot exist.
func validID(id string) bool {
	_, err := uuid.Parse(id)
	return err == nil && len(id) == 36
}

// AddLineItem adds a charge or a refund with the add-line-item update (R7).
//
//encore:api public method=POST path=/bills/:id/line-items
func (s *Service) AddLineItem(ctx context.Context, id string, p *AddLineItemParams) (*LineItem, error) {
	if !validID(id) {
		return nil, notFound("bill " + id + " does not exist")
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
			return nil, fromTemporal(err)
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
		return billing.LineItem{}, fromTemporal(errors.New("the workflow of an open bill was not found"))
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
func sameLineItem(item billing.LineItem, req billing.AddLineItemRequest) bool {
	return strings.EqualFold(item.TransactionID, req.TransactionID) &&
		item.TransactionType == req.TransactionType &&
		item.AmountMicros == req.AmountMicros &&
		item.Currency == req.Currency &&
		item.Description == req.Description &&
		strings.EqualFold(item.RefundedTransactionID, req.RefundedTransactionID)
}

// CloseBill sends the close-bill signal (R6) and gives the bill at the time
// of the close (R20). The invoice has the final totals.
//
//encore:api public method=POST path=/bills/:id/close
func (s *Service) CloseBill(ctx context.Context, id string) (*Bill, error) {
	if !validID(id) {
		return nil, notFound("bill " + id + " does not exist")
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
		if err := s.temporal.SignalWorkflow(tctx, billing.WorkflowID(id), "", billing.SignalCloseBill, nil); err != nil && !isGone(err) {
			return nil, fromTemporal(err)
		}
	}
	b, err := s.getBill(ctx, id)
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
	return s.getBill(ctx, id)
}

func (s *Service) getBill(ctx context.Context, id string) (*Bill, error) {
	if !validID(id) {
		return nil, notFound("bill " + id + " does not exist")
	}
	row, found, err := s.store.getBill(ctx, id)
	if err != nil {
		return nil, fromStore(err)
	}
	if !found {
		return nil, notFound("bill " + id + " does not exist")
	}
	if row.Status == billing.StatusClosed {
		return s.closedBill(ctx, row)
	}

	tctx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()
	v, err := s.temporal.QueryWorkflow(tctx, billing.WorkflowID(id), "", billing.QueryGetBill)
	var state billing.BillState
	if err == nil {
		err = v.Get(&state)
	}
	if err != nil {
		if !isGone(err) {
			return nil, fromTemporal(err)
		}
		state.Status = billing.StatusClosed
	}
	if state.Status == billing.StatusClosed {
		// The bill closed after the first read. Postgres has the invoice.
		row, _, err := s.store.getBill(ctx, id)
		if err != nil {
			return nil, fromStore(err)
		}
		if row.Status != billing.StatusClosed {
			return nil, fromTemporal(errors.New("the workflow of an open bill was not found"))
		}
		return s.closedBill(ctx, row)
	}
	return &Bill{
		HTTPStatus: http.StatusOK, BillID: state.BillID, CustomerID: state.CustomerID,
		PeriodStart: state.PeriodStart, PeriodEnd: state.PeriodEnd, Status: state.Status,
		LineItems: state.LineItems, Totals: state.Totals, CloseReason: state.CloseReason,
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
		LineItems: inv.LineItems, Totals: inv.Totals, CloseReason: inv.CloseReason, InvoiceID: inv.InvoiceID,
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
			PeriodStart: r.PeriodStart, PeriodEnd: r.PeriodEnd, Status: r.Status, InvoiceID: r.InvoiceID})
	}
	return out, nil
}

// GetInvoice gives an invoice.
//
//encore:api public method=GET path=/invoices/:id
func (s *Service) GetInvoice(ctx context.Context, id string) (*billing.Invoice, error) {
	if !validID(id) {
		return nil, notFound("invoice " + id + " does not exist")
	}
	inv, found, err := s.store.getInvoice(ctx, id)
	if err != nil {
		return nil, fromStore(err)
	}
	if !found {
		return nil, notFound("invoice " + id + " does not exist")
	}
	return &inv, nil
}
