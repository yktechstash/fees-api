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

// billRun is the state of one BillWorkflow run: its open Bill and whether it is
// closing. Once closing, no new Line Item is accepted.
type billRun struct {
	bill    *billing.Bill
	closing bool
}

// BillWorkflow runs one Bill of a Customer. It returns nil and continues as new
// with the next sequence once the Bill closes and its Invoice is saved.
func BillWorkflow(ctx workflow.Context, in BillWorkflowInput) (*billing.Invoice, error) {
	if err := validateInput(in); err != nil {
		return nil, toAppError(err)
	}
	loc, err := time.LoadLocation(in.Timezone)
	if err != nil {
		return nil, toAppError(fmt.Errorf("%w: timezone %q: %v", billing.ErrInvalidRequest, in.Timezone, err))
	}

	run := &billRun{bill: billing.NewBill(in.CustomerID, in.Sequence, billing.NewPeriod(workflow.Now(ctx), loc))}
	if err := registerHandlers(ctx, run); err != nil {
		return nil, err
	}

	actCtx := workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
		StartToCloseTimeout: 30 * time.Second,
		RetryPolicy: &temporal.RetryPolicy{
			InitialInterval:    time.Second,
			BackoffCoefficient: 2,
			MaximumInterval:    time.Minute,
		},
	})
	if err := workflow.ExecuteActivity(actCtx, (*Activities)(nil).RecordBillOpened, *run.bill).Get(ctx, nil); err != nil {
		return nil, err
	}

	if err := waitForClose(ctx, run.bill); err != nil {
		return nil, err
	}
	return finish(ctx, actCtx, run, in)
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

// registerHandlers binds the get-bill query and the add-line-item update to run.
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
	return workflow.SetUpdateHandlerWithOptions(ctx, UpdateAddLineItem,
		func(ctx workflow.Context, req AddLineItemUpdate) (billing.LineItem, error) {
			li, err := run.bill.AddLineItem(req.Request, workflow.Now(ctx))
			return li, toAppError(err)
		},
		workflow.UpdateHandlerOptions{
			Validator: func(req AddLineItemUpdate) error {
				return toAppError(checkAddLineItem(req, run))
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

// waitForClose blocks until the Billing Period of bill ends or a close-bill signal
// names bill. Signals for other Bills are logged and ignored. It returns an error
// if the wait is cancelled, in which case the Bill is not closed.
func waitForClose(ctx workflow.Context, bill *billing.Bill) error {
	remaining := bill.Period.End.Sub(workflow.Now(ctx))
	if remaining <= 0 {
		return nil
	}
	timerCtx, cancel := workflow.WithCancel(ctx)
	defer cancel()
	timer := workflow.NewTimer(timerCtx, remaining)
	signals := workflow.GetSignalChannel(ctx, SignalCloseBill)
	for {
		closeNow := false
		var timerErr error
		sel := workflow.NewSelector(ctx)
		sel.AddFuture(timer, func(f workflow.Future) {
			timerErr = f.Get(ctx, nil)
			closeNow = true
		})
		sel.AddReceive(signals, func(c workflow.ReceiveChannel, _ bool) {
			var sig CloseBillSignal
			c.Receive(ctx, &sig)
			if sig.BillID == bill.ID {
				closeNow = true
				return
			}
			workflow.GetLogger(ctx).Info("ignoring close-bill for another bill", "bill_id", sig.BillID)
		})
		sel.Select(ctx)
		if closeNow {
			return timerErr
		}
	}
}

// finish closes the Bill of run, saves its Invoice and continues as new with the
// Customer's next Bill. Updates still running are let finish, and close-bill
// signals that arrive meanwhile are discarded.
func finish(ctx workflow.Context, actCtx workflow.Context, run *billRun, in BillWorkflowInput) (*billing.Invoice, error) {
	run.closing = true
	if err := workflow.Await(ctx, func() bool { return workflow.AllHandlersFinished(ctx) }); err != nil {
		return nil, err
	}
	drainCloseSignals(ctx, run.bill.ID)

	inv, err := run.bill.Close(workflow.Now(ctx))
	if err != nil {
		return nil, err
	}
	if err := workflow.ExecuteActivity(actCtx, (*Activities)(nil).SaveInvoice, inv).Get(ctx, nil); err != nil {
		return nil, err
	}
	drainCloseSignals(ctx, run.bill.ID)

	return nil, workflow.NewContinueAsNewError(ctx, BillWorkflow, BillWorkflowInput{
		CustomerID: in.CustomerID,
		Sequence:   in.Sequence + 1,
		Timezone:   in.Timezone,
	})
}

// drainCloseSignals discards close-bill signals received while the Bill is
// closing. The Bill is already closing, so they have no effect.
func drainCloseSignals(ctx workflow.Context, billID string) {
	signals := workflow.GetSignalChannel(ctx, SignalCloseBill)
	for {
		var sig CloseBillSignal
		if !signals.ReceiveAsync(&sig) {
			return
		}
		workflow.GetLogger(ctx).Info("discarding close-bill received while closing", "bill_id", billID, "signal_bill_id", sig.BillID)
	}
}
