package billingflow

import (
	"fmt"
	"slices"
	"strings"
	"time"
	_ "time/tzdata" // Keeps time.LoadLocation deterministic on every host.

	"encore.app/billing"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/workflow"
)

// billRun is one BillWorkflow run: its open Bill, its close state and the options
// of its activities.
type billRun struct {
	bill        *billing.Bill
	actCtx      workflow.Context
	closing     bool
	offboarding bool
}

// BillWorkflow runs one Bill of a Customer. It returns nil and continues as new
// with the next sequence once the Bill closes and its Invoice is saved. After an
// offboard signal it returns the Invoice instead and does not continue.
func BillWorkflow(ctx workflow.Context, in BillWorkflowInput) (*billing.Invoice, error) {
	if err := validateInput(in); err != nil {
		return nil, toAppError(err)
	}
	loc, err := time.LoadLocation(in.Timezone)
	if err != nil {
		return nil, toAppError(fmt.Errorf("%w: timezone %q: %v", billing.ErrInvalidRequest, in.Timezone, err))
	}

	actCtx := workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
		StartToCloseTimeout: 30 * time.Second,
		RetryPolicy: &temporal.RetryPolicy{
			InitialInterval:    time.Second,
			BackoffCoefficient: 2,
			MaximumInterval:    time.Minute,
		},
	})
	run := &billRun{
		bill:   billing.NewBill(in.CustomerID, in.Sequence, billing.NewPeriod(workflow.Now(ctx), loc)),
		actCtx: actCtx,
	}
	if err := registerHandlers(ctx, run); err != nil {
		return nil, err
	}
	if err := workflow.ExecuteActivity(actCtx, (*Activities)(nil).RecordBillOpened, *run.bill).Get(ctx, nil); err != nil {
		return nil, err
	}

	offboard, err := waitForClose(ctx, run.bill)
	if err != nil {
		return nil, err
	}
	run.offboarding = offboard
	return finish(ctx, run, in)
}

// validateInput returns an error wrapping billing.ErrInvalidRequest if in cannot
// open a Bill.
func validateInput(in BillWorkflowInput) error {
	if strings.TrimSpace(in.CustomerID) == "" {
		return fmt.Errorf("%w: customer id is required", billing.ErrInvalidRequest)
	}
	if in.Sequence < 1 {
		return fmt.Errorf("%w: sequence must be at least 1", billing.ErrInvalidRequest)
	}
	return nil
}

// registerHandlers binds the get-bill query and the add-line-item and add-credit
// updates to run.
func registerHandlers(ctx workflow.Context, run *billRun) error {
	if err := workflow.SetQueryHandler(ctx, QueryGetBill, func() (billing.Bill, error) {
		b := *run.bill
		b.LineItems = slices.Clone(run.bill.LineItems)
		b.Credits = slices.Clone(run.bill.Credits)
		b.Totals = run.bill.Totals.Clone()
		return b, nil
	}); err != nil {
		return err
	}
	if err := workflow.SetUpdateHandlerWithOptions(ctx, UpdateAddLineItem,
		func(ctx workflow.Context, req AddLineItemUpdate) (billing.LineItem, error) {
			li, err := run.bill.AddLineItem(req.Request, workflow.Now(ctx))
			return li, toAppError(err)
		},
		workflow.UpdateHandlerOptions{
			Validator: func(req AddLineItemUpdate) error {
				return toAppError(checkAddLineItem(req, run))
			},
		},
	); err != nil {
		return err
	}
	return workflow.SetUpdateHandlerWithOptions(ctx, UpdateAddCredit,
		func(ctx workflow.Context, req AddCreditUpdate) (billing.Credit, error) {
			return addCredit(ctx, run, req.Request)
		},
		workflow.UpdateHandlerOptions{
			Validator: func(req AddCreditUpdate) error {
				return toAppError(checkAddCredit(req, run))
			},
		},
	)
}

// checkAddLineItem validates req without changing run. It rejects requests that
// target another Bill, arrive while the Bill is closing, or break a request rule.
func checkAddLineItem(req AddLineItemUpdate, run *billRun) error {
	if run.closing {
		if req.BillID != "" {
			return fmt.Errorf("%w: %s", billing.ErrBillClosed, run.bill.ID)
		}
		return errBillClosing
	}
	if req.BillID != "" && req.BillID != run.bill.ID {
		return fmt.Errorf("%w: %s", billing.ErrBillClosed, req.BillID)
	}
	return req.Request.Validate()
}

// checkAddCredit validates req without changing run. It rejects requests made while
// the Bill is closing, which includes an offboarding Bill, and requests that break a
// rule.
func checkAddCredit(req AddCreditUpdate, run *billRun) error {
	if run.closing {
		return errBillClosing
	}
	return req.Request.Validate()
}

// addCredit records req on the open Bill of run. A Line Item on that Bill is used
// directly; any other Line Item is looked up through LookupCreditTarget. A key the
// Bill already holds is answered without a lookup.
func addCredit(ctx workflow.Context, run *billRun, req billing.CreditRequest) (billing.Credit, error) {
	target := billing.CreditTarget{}
	if _, ok := run.bill.FindCreditByKey(req.IdempotencyKey); !ok {
		var err error
		if target, err = creditTarget(ctx, run, req.LineItemID); err != nil {
			return billing.Credit{}, err
		}
	}
	c, err := run.bill.AddCredit(req, target, workflow.Now(ctx))
	return c, toAppError(err)
}

// creditTarget returns the Line Item lineItemID as the CreditTarget of the open Bill.
// A Line Item on that Bill is used directly; otherwise it is looked up on the
// Customer's closed Bills. A lookup error is returned as the activity returned it.
func creditTarget(ctx workflow.Context, run *billRun, lineItemID string) (billing.CreditTarget, error) {
	if li, ok := run.bill.FindLineItem(lineItemID); ok {
		return billing.CreditTarget{CustomerID: run.bill.CustomerID, LineItem: li}, nil
	}
	var target billing.CreditTarget
	err := workflow.ExecuteActivity(run.actCtx, (*Activities)(nil).LookupCreditTarget, run.bill.CustomerID, lineItemID).Get(ctx, &target)
	return target, err
}

// waitForClose blocks until the Billing Period of bill ends, a close-bill signal names
// bill, or an offboard signal arrives. It reports whether an offboard signal ended the
// wait. Close-bill signals for other Bills are logged and ignored. It returns an error
// if the wait is cancelled, in which case the Bill is not closed.
func waitForClose(ctx workflow.Context, bill *billing.Bill) (bool, error) {
	remaining := bill.Period.End.Sub(workflow.Now(ctx))
	if remaining <= 0 {
		return false, nil
	}
	timerCtx, cancel := workflow.WithCancel(ctx)
	defer cancel()
	timer := workflow.NewTimer(timerCtx, remaining)
	closeSignals := workflow.GetSignalChannel(ctx, SignalCloseBill)
	offboardSignals := workflow.GetSignalChannel(ctx, SignalOffboard)
	for {
		closeNow, offboard := false, false
		var timerErr error
		sel := workflow.NewSelector(ctx)
		sel.AddFuture(timer, func(f workflow.Future) {
			timerErr = f.Get(ctx, nil)
			closeNow = true
		})
		sel.AddReceive(closeSignals, func(c workflow.ReceiveChannel, _ bool) {
			var sig CloseBillSignal
			c.Receive(ctx, &sig)
			if sig.BillID == bill.ID {
				closeNow = true
				return
			}
			workflow.GetLogger(ctx).Info("ignoring close-bill for another bill", "bill_id", sig.BillID)
		})
		sel.AddReceive(offboardSignals, func(c workflow.ReceiveChannel, _ bool) {
			var sig OffboardSignal
			c.Receive(ctx, &sig)
			closeNow, offboard = true, true
		})
		sel.Select(ctx)
		if closeNow {
			return offboard, timerErr
		}
	}
}

// finish closes the Bill of run and saves its Invoice, then ends an offboarding run
// or continues as new with the Customer's next Bill.
func finish(ctx workflow.Context, run *billRun, in BillWorkflowInput) (*billing.Invoice, error) {
	run.closing = true
	if err := workflow.Await(ctx, func() bool { return workflow.AllHandlersFinished(ctx) }); err != nil {
		return nil, err
	}
	drainClosingSignals(ctx, run)

	inv, err := run.bill.Close(workflow.Now(ctx))
	if err != nil {
		return nil, err
	}
	if err := workflow.ExecuteActivity(run.actCtx, (*Activities)(nil).SaveInvoice, inv).Get(ctx, nil); err != nil {
		return nil, err
	}
	drainClosingSignals(ctx, run)

	if run.offboarding {
		if err := workflow.ExecuteActivity(run.actCtx, (*Activities)(nil).MarkOffboarded, in.CustomerID, inv.ClosedAt).Get(ctx, nil); err != nil {
			return nil, err
		}
		drainClosingSignals(ctx, run)
		return &inv, nil
	}
	return nil, workflow.NewContinueAsNewError(ctx, BillWorkflow, BillWorkflowInput{
		CustomerID: in.CustomerID,
		Sequence:   in.Sequence + 1,
		Timezone:   in.Timezone,
	})
}

// drainClosingSignals discards close-bill signals and marks run offboarding on an
// offboard signal. It runs after each close step so no signal is left unhandled.
func drainClosingSignals(ctx workflow.Context, run *billRun) {
	closeSignals := workflow.GetSignalChannel(ctx, SignalCloseBill)
	var closeSig CloseBillSignal
	for closeSignals.ReceiveAsync(&closeSig) {
		workflow.GetLogger(ctx).Info("discarding close-bill received while closing", "bill_id", run.bill.ID, "signal_bill_id", closeSig.BillID)
	}
	offboardSignals := workflow.GetSignalChannel(ctx, SignalOffboard)
	var offboardSig OffboardSignal
	for offboardSignals.ReceiveAsync(&offboardSig) {
		run.offboarding = true
	}
}
