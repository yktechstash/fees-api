package billing

import (
	"errors"
	"fmt"
	"time"

	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/workflow"

	"encore.app/money"
)

const (
	// TaskQueue is the Temporal task queue of the Bill workflow.
	TaskQueue = "fees"

	// UpdateAddLineItem adds a Line Item (R7).
	UpdateAddLineItem = "add-line-item"
	// SignalCloseBill closes the Bill before its period ends (R6).
	SignalCloseBill = "close-bill"
	// QueryGetBill returns the BillState (R18).
	QueryGetBill = "get-bill"

	// Application error types. The API maps them to HTTP status codes.
	ErrTypeBillNotOpen       = "BillNotOpen"       // 409 (R8)
	ErrTypeInvalidArgument   = "InvalidArgument"   // 400 (R9, R10, R14)
	ErrTypeTransactionExists = "TransactionExists" // 409 (R11)
)

// activityOptions: no limit on attempts; the interval goes from 1 s to 1 min (R17).
var activityOptions = workflow.ActivityOptions{
	StartToCloseTimeout: 30 * time.Second,
	RetryPolicy: &temporal.RetryPolicy{
		InitialInterval:    time.Second,
		BackoffCoefficient: 2,
		MaximumInterval:    time.Minute,
		MaximumAttempts:    0,
	},
}

// BillWorkflow keeps one Bill from open to Invoice:
//
//  1. It starts the write of the Bill's index row (RecordBillOpened) and
//     does not wait for it.
//  2. It accepts Line Items through the add-line-item update, one at a time.
//  3. It waits for the period-end timer or the close-bill signal.
//  4. It rejects new Line Items and waits for accepted updates and for
//     RecordBillOpened. Then it makes the Invoice and saves it (SaveInvoice).
//     The Invoice is the result.
func BillWorkflow(ctx workflow.Context, in WorkflowInput) (*Invoice, error) {
	// R1: the Bill ID is a lower-case UUID and the workflow ID is the Bill
	// ID. Check both before any write, so a workflow started by hand leaves
	// no Bill row that the API cannot reach.
	if !IsCanonicalID(in.BillID) {
		return nil, temporal.NewNonRetryableApplicationError(
			fmt.Sprintf("bill_id %q must be a lower-case UUID", in.BillID), ErrTypeInvalidArgument, nil)
	}
	if id := workflow.GetInfo(ctx).WorkflowExecution.ID; id != WorkflowID(in.BillID) {
		return nil, temporal.NewNonRetryableApplicationError(
			fmt.Sprintf("workflow ID %q must be the bill_id %q", id, in.BillID), ErrTypeInvalidArgument, nil)
	}

	period, err := ParsePeriod(in.PeriodStart, in.PeriodEnd)
	if err != nil {
		return nil, temporal.NewNonRetryableApplicationError(err.Error(), ErrTypeInvalidArgument, nil)
	}
	// R29: a recurring bill is one monthly cycle, so the next cycle is defined.
	if in.IsRecurring && !period.IsMonthlyCycle(in.CycleDay) {
		return nil, temporal.NewNonRetryableApplicationError(
			fmt.Sprintf("a recurring bill must be one monthly cycle for cycle day %d", in.CycleDay), ErrTypeInvalidArgument, nil)
	}
	// R30: only OpenNextBill makes a bill with a previous bill, and its ID is
	// fixed by the previous ID. So a workflow started by hand cannot take the
	// place of the real next bill in a chain.
	if in.PreviousBillID != "" && (!in.IsRecurring || in.BillID != NextBillID(in.PreviousBillID)) {
		return nil, temporal.NewNonRetryableApplicationError(
			fmt.Sprintf("bill %q is not the next bill of %q", in.BillID, in.PreviousBillID), ErrTypeInvalidArgument, nil)
	}
	// R31: the first bill of a chain must not have ended (R4). Otherwise one
	// start in the distant past would open one empty bill for each missed
	// cycle. A next bill can have ended: the chain then catches up after an
	// outage, one empty CLOSED bill for each missed cycle.
	//
	// The check uses the workflow start time, which a worker outage does not
	// move, and allows one day: the API checked R4 a moment before the start,
	// so a create at 23:59:59 on the last day can start after midnight. A
	// bill that the API accepted must never fail here.
	if in.IsRecurring && in.PreviousBillID == "" {
		if err := period.CheckNotEnded(workflow.GetInfo(ctx).WorkflowStartTime.AddDate(0, 0, -1)); err != nil {
			return nil, temporal.NewNonRetryableApplicationError(
				"the first bill of a recurring chain: "+err.Error(), ErrTypeInvalidArgument, nil)
		}
	}

	b := &bill{
		state: BillState{
			BillID:         in.BillID,
			CustomerID:     in.CustomerID,
			PeriodStart:    in.PeriodStart,
			PeriodEnd:      in.PeriodEnd,
			Status:         StatusOpen,
			LineItems:      []LineItem{},
			Totals:         []Total{},
			IsRecurring:    in.IsRecurring,
			PreviousBillID: in.PreviousBillID,
		},
		totals: money.Totals{},
		byKey:  map[string]LineItem{},
		byTx:   map[string]bool{},
		mu:     workflow.NewMutex(ctx),
	}

	if err := workflow.SetQueryHandler(ctx, QueryGetBill, func() (BillState, error) {
		return b.snapshot(), nil
	}); err != nil {
		return nil, err
	}
	if err := workflow.SetUpdateHandlerWithOptions(ctx, UpdateAddLineItem, b.add,
		workflow.UpdateHandlerOptions{Validator: b.validate}); err != nil {
		return nil, err
	}

	actx := workflow.WithActivityOptions(ctx, activityOptions)
	var a *Activities

	// The index row write retries with no limit (R17). The workflow does not
	// wait for it here: the timer and the close signal must work at once, or a
	// slow Postgres would keep the Bill OPEN after a close (R5, R6, R8). The
	// workflow waits for it before SaveInvoice.
	rec := BillRecord{BillID: in.BillID, CustomerID: in.CustomerID, PeriodStart: in.PeriodStart, PeriodEnd: in.PeriodEnd,
		IsRecurring: in.IsRecurring, PreviousBillID: in.PreviousBillID}
	recorded := workflow.ExecuteActivity(actx, a.RecordBillOpened, rec)

	// Wait for the end of the period or a close request. The selector takes one
	// close signal. A second signal, and signals that come after this point,
	// stay in the channel and are dropped when the workflow completes. That is
	// correct: a second close does not change the Bill (R19).
	reason := ClosePeriodEnded
	if wait := period.CloseAt().Sub(workflow.Now(ctx)); wait > 0 {
		timerCtx, cancelTimer := workflow.WithCancel(ctx)
		sel := workflow.NewSelector(ctx)
		sel.AddFuture(workflow.NewTimer(timerCtx, wait), func(workflow.Future) {})
		sel.AddReceive(workflow.GetSignalChannel(ctx, SignalCloseBill), func(c workflow.ReceiveChannel, _ bool) {
			c.Receive(ctx, nil)
			reason = CloseRequested
			cancelTimer()
		})
		sel.Select(ctx)
	}

	// R15: stop new Line Items, then let every accepted update finish.
	b.state.Status = StatusClosing
	b.state.CloseReason = reason
	if err := workflow.Await(ctx, func() bool { return workflow.AllHandlersFinished(ctx) }); err != nil {
		return nil, err
	}

	// The Invoice sets the index row to CLOSED, so the row must exist first.
	if err := recorded.Get(ctx, nil); err != nil {
		return nil, err
	}

	inv := Invoice{
		InvoiceID:   InvoiceID(in.BillID),
		BillID:      in.BillID,
		CustomerID:  in.CustomerID,
		PeriodStart: in.PeriodStart,
		PeriodEnd:   in.PeriodEnd,
		LineItems:   append([]LineItem{}, b.state.LineItems...),
		Totals:      sortedTotals(b.totals),
		CloseReason: reason,
		ClosedAt:    workflow.Now(ctx).UTC(),
	}
	if err := workflow.ExecuteActivity(actx, a.SaveInvoice, inv).Get(ctx, nil); err != nil {
		return nil, err
	}

	b.state.Status = StatusClosed
	b.state.InvoiceID = inv.InvoiceID
	workflow.GetLogger(ctx).Info("bill closed", "bill_id", in.BillID, "invoice_id", inv.InvoiceID, "items", len(inv.LineItems))

	// R30: a recurring bill whose period ended opens the next cycle. An early
	// close (the close-bill signal) ends the chain. Old workflows have
	// IsRecurring false, so their replay does not reach this activity.
	if in.IsRecurring && reason == ClosePeriodEnded {
		next := in.Next(period)
		if err := workflow.ExecuteActivity(actx, a.OpenNextBill, in.BillID, next).Get(ctx, nil); err != nil {
			return nil, err
		}
		b.state.NextBillID = next.BillID
		workflow.GetLogger(ctx).Info("next bill opened", "bill_id", in.BillID, "next_bill_id", next.BillID)
	}
	return &inv, nil
}

// bill is the workflow's in-memory state. Temporal rebuilds it by replay.
type bill struct {
	state  BillState
	totals money.Totals
	byKey  map[string]LineItem // Idempotency Key -> Line Item (R12)
	byTx   map[string]bool     // Transaction IDs on this Bill (R11)
	mu     workflow.Mutex      // one Line Item at a time
}

func (b *bill) snapshot() BillState {
	s := b.state
	s.LineItems = append([]LineItem{}, b.state.LineItems...)
	s.Totals = sortedTotals(b.totals)
	return s
}

// validate runs before Temporal writes the update to history, so a rejection
// leaves no trace (spec: add a line item).
func (b *bill) validate(_ workflow.Context, req AddLineItemRequest) error {
	if _, seen := b.byKey[req.IdempotencyKey]; seen {
		return nil // R12: the handler gives the first result.
	}
	if b.state.Status != StatusOpen {
		return temporal.NewNonRetryableApplicationError(
			fmt.Sprintf("bill %s is %s; it does not accept line items", b.state.BillID, b.state.Status),
			ErrTypeBillNotOpen, nil)
	}
	if err := req.Validate(); err != nil {
		return invalidArg(err.Error())
	}
	return b.check(req)
}

// check holds the rules that depend on the Bill's current Line Items.
func (b *bill) check(req AddLineItemRequest) error {
	if b.byTx[NormalizeTransactionID(req.TransactionID)] {
		return txExists(req.TransactionID)
	}
	if err := applyLineItem(b.totals.Clone(), req.TransactionType, req.Currency, req.AmountMicros); err != nil {
		return invalidArg(fmt.Sprintf("the %s total would leave the int64 range", req.Currency))
	}
	return nil
}

// add runs for each accepted update. The mutex makes accepted updates run one
// after another, so the checks below see every earlier Line Item.
func (b *bill) add(ctx workflow.Context, req AddLineItemRequest) (LineItem, error) {
	if err := b.mu.Lock(ctx); err != nil {
		return LineItem{}, err
	}
	defer b.mu.Unlock()

	if item, seen := b.byKey[req.IdempotencyKey]; seen {
		return item, nil
	}
	// An earlier update in the queue can have changed the Bill.
	if err := b.check(req); err != nil {
		return LineItem{}, err
	}

	txID := NormalizeTransactionID(req.TransactionID)
	actx := workflow.WithActivityOptions(ctx, activityOptions)
	var a *Activities
	if err := workflow.ExecuteActivity(actx, a.ReserveTransaction, txID, b.state.BillID).Get(ctx, nil); err != nil {
		var appErr *temporal.ApplicationError
		if errors.As(err, &appErr) && appErr.Type() == ErrTypeTransactionExists {
			return LineItem{}, txExists(req.TransactionID)
		}
		return LineItem{}, err
	}

	// check above passed under the mutex, so this cannot fail. It stays as a
	// guard: the totals must never leave the int64 range (R14).
	totals := b.totals.Clone()
	if err := applyLineItem(totals, req.TransactionType, req.Currency, req.AmountMicros); err != nil {
		return LineItem{}, invalidArg(err.Error())
	}
	item := LineItem{
		IdempotencyKey:        req.IdempotencyKey,
		TransactionID:         txID,
		TransactionType:       req.TransactionType,
		AmountMicros:          req.AmountMicros,
		Currency:              req.Currency,
		Description:           req.Description,
		RefundedTransactionID: NormalizeTransactionID(req.RefundedTransactionID),
		AddedAt:               workflow.Now(ctx).UTC(),
	}
	b.state.LineItems = append(b.state.LineItems, item)
	b.totals = totals
	b.byKey[req.IdempotencyKey] = item
	b.byTx[txID] = true
	return item, nil
}

func invalidArg(msg string) error {
	return temporal.NewNonRetryableApplicationError(msg, ErrTypeInvalidArgument, nil)
}

func txExists(txID string) error {
	return temporal.NewNonRetryableApplicationError(
		fmt.Sprintf("transaction %s is already on a line item", txID), ErrTypeTransactionExists, nil)
}
