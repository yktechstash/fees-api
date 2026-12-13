package fees

import (
	"context"
	"errors"

	"encore.dev/beta/errs"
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

// fromTemporal maps an error of the Temporal connection.
func fromTemporal(err error) error {
	if errors.Is(err, context.DeadlineExceeded) {
		return errs.B().Code(errs.DeadlineExceeded).Cause(err).Msg("Temporal did not answer in time; retry with the same Idempotency-Key").Err()
	}
	return errs.B().Code(errs.Unavailable).Cause(err).Msg("Temporal not available").Err()
}
