package fees

import (
	"context"
	"errors"

	"encore.dev/beta/errs"
	"encore.dev/rlog"
	"go.temporal.io/api/serviceerror"
	"go.temporal.io/sdk/temporal"

	"encore.app/billing"
)

func invalid(msg string) error  { return errs.B().Code(errs.InvalidArgument).Msg(msg).Err() }
func notFound(msg string) error { return errs.B().Code(errs.NotFound).Msg(msg).Err() }
func notOpen(billID string) error {
	return errs.B().Code(errs.Aborted).Msg("bill " + billID + " is not open; it does not accept line items").Err()
}
func keyReused(msg string) error { return errs.B().Code(errs.FailedPrecondition).Msg(msg).Err() }

// fromStore maps a Postgres error. All of them mean the database is not
// available for now, so the caller can retry.
func fromStore(err error) error {
	return errs.B().Code(errs.Unavailable).Cause(err).Msg("database not available").Err()
}

// fromWorkflow maps a business error that the workflow gave (rejection or
// handler failure). It returns ok=false for any other error.
func fromWorkflow(err error, billID string) (error, bool) {
	var appErr *temporal.ApplicationError
	if !errors.As(err, &appErr) {
		return nil, false
	}
	switch appErr.Type() {
	case billing.ErrTypeBillNotOpen:
		return notOpen(billID), true
	case billing.ErrTypeInvalidArgument:
		return invalid(appErr.Message()), true
	case billing.ErrTypeTransactionExists:
		return errs.B().Code(errs.AlreadyExists).Msg(appErr.Message()).Err(), true
	}
	return nil, false
}

// isGone reports whether Temporal has no running workflow to talk to: it was
// never started, it completed, or its history was deleted.
func isGone(err error) bool {
	var nf *serviceerror.NotFound
	return errors.As(err, &nf)
}

// timedOut reports whether a Temporal call ended because of our time limit.
// The SDK (v1.41) never returns context.DeadlineExceeded itself: query,
// signal and start give *serviceerror.DeadlineExceeded, and update wraps that
// in *client.WorkflowUpdateServiceTimeoutOrCanceledError. The server can also
// give DeadlineExceeded a moment before tctx expires, so both checks are
// needed.
func timedOut(tctx context.Context, err error) bool {
	if errors.Is(tctx.Err(), context.DeadlineExceeded) || errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var de *serviceerror.DeadlineExceeded
	return errors.As(err, &de)
}

// fromTemporal maps an error of a Temporal call made with tctx: 504 if our
// time limit ended, else 503.
func fromTemporal(tctx context.Context, err error) error {
	if timedOut(tctx, err) {
		return errs.B().Code(errs.DeadlineExceeded).Cause(err).Msg("Temporal did not answer in time; send the request again").Err()
	}
	return errs.B().Code(errs.Unavailable).Cause(err).Msg("Temporal not available").Err()
}

// inconsistent is R24: the bill row is OPEN, but Temporal has no running
// workflow (for example, an operator terminated it). An operator must
// examine it, so the API writes a log entry and gives 503.
func inconsistent(billID string) error {
	rlog.Error("bill row is OPEN but its workflow is not running", "bill_id", billID, "workflow_id", billing.WorkflowID(billID))
	return errs.B().Code(errs.Unavailable).
		Msg("bill " + billID + " is OPEN but its workflow is not running; an operator must examine it").Err()
}
