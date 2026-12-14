package fees

import (
	"context"
	"net/http"
	"testing"

	"encore.dev/beta/errs"
	"github.com/stretchr/testify/require"
	"go.temporal.io/api/enums/v1"
	"go.temporal.io/api/serviceerror"

	"encore.app/billing"
)

func recurringParams(key string) *CreateBillParams {
	p := createParams(key) // 2026-12-01 to 2026-12-31
	p.IsRecurring = true
	return p
}

// R29: a recurring create must be one monthly cycle. The workflow input
// carries the cycle day, and the response shows is_recurring.
func TestCreateRecurringBill(t *testing.T) {
	ctx := context.Background()
	s, f := newService(t)

	bad := recurringParams("rec-bad-" + t.Name())
	bad.PeriodEnd = "2026-12-30"
	_, err := s.CreateBill(ctx, bad)
	require.Equal(t, errs.InvalidArgument, code(err))
	require.Empty(t, f.starts)

	p := recurringParams("rec-" + t.Name())
	b, err := s.CreateBill(ctx, p)
	require.NoError(t, err)
	require.Equal(t, http.StatusCreated, b.HTTPStatus)
	require.True(t, b.IsRecurring)
	require.Len(t, f.inputs, 1)
	require.True(t, f.inputs[0].IsRecurring)
	require.Equal(t, 1, f.inputs[0].CycleDay)

	row, found, err := s.store.getBill(ctx, b.BillID)
	require.NoError(t, err)
	require.True(t, found)
	require.True(t, row.IsRecurring)

	// R12: the same key with a different is_recurring is a different body.
	other := recurringParams("rec-" + t.Name())
	other.IsRecurring = false
	_, err = s.CreateBill(ctx, other)
	require.Equal(t, errs.FailedPrecondition, code(err))

	// The cycle day is the day of period_start, also when it is clamped.
	for _, c := range []struct {
		start, end string
		day        int
	}{{"2027-01-15", "2027-02-14", 15}, {"2027-02-28", "2027-03-27", 28}} {
		cp := recurringParams("rec-day-" + c.start + t.Name())
		cp.PeriodStart, cp.PeriodEnd = c.start, c.end
		_, err := s.CreateBill(ctx, cp)
		require.NoError(t, err, c.start)
		require.Equal(t, c.day, f.inputs[len(f.inputs)-1].CycleDay)
	}
	wrong := recurringParams("rec-wrong-" + t.Name())
	wrong.PeriodStart, wrong.PeriodEnd = "2027-02-28", "2027-03-30" // cycle day 28, not 31
	_, err = s.CreateBill(ctx, wrong)
	require.Equal(t, errs.InvalidArgument, code(err))

	// A bill that does not recur has cycle day 0 and no is_recurring.
	plain, err := s.CreateBill(ctx, createParams("plain-"+t.Name()))
	require.NoError(t, err)
	require.False(t, plain.IsRecurring)
	require.Equal(t, 0, f.inputs[len(f.inputs)-1].CycleDay)
}

// R22 with is_recurring: the workflow was started by an earlier request and
// there is no row yet. The row comes from the query data, with is_recurring.
// A retry with a different is_recurring gives 400.
func TestCreateRecurringAlreadyStarted(t *testing.T) {
	ctx := context.Background()
	s, f := newService(t)
	f.startErr = serviceerror.NewWorkflowExecutionAlreadyStarted("started", "", "")

	key := "rec-r22-" + t.Name()
	f.state = openState(billing.NewBillID("cust-api", key), createParams(key))
	f.state.IsRecurring = true

	_, err := s.CreateBill(ctx, createParams(key)) // is_recurring false
	require.Equal(t, errs.FailedPrecondition, code(err))

	b, err := s.CreateBill(ctx, recurringParams(key))
	require.NoError(t, err)
	require.Equal(t, http.StatusCreated, b.HTTPStatus)
	require.True(t, b.IsRecurring)
	row, found, err := s.store.getBill(ctx, b.BillID)
	require.NoError(t, err)
	require.True(t, found)
	require.True(t, row.IsRecurring)
}

// R30: OpenNextBill writes the next row and links both bills. A retry
// changes nothing. GET and list show the links.
func TestOpenNextBillLinksTheChain(t *testing.T) {
	ctx := context.Background()
	s, f := newService(t)
	b, err := s.CreateBill(ctx, recurringParams("chain-"+t.Name()))
	require.NoError(t, err)

	next := billing.BillRecord{BillID: billing.NextBillID(b.BillID), CustomerID: "cust-api",
		PeriodStart: "2027-01-01", PeriodEnd: "2027-01-31", IsRecurring: true, PreviousBillID: b.BillID}
	require.NoError(t, s.store.OpenNextBill(ctx, b.BillID, next))
	require.NoError(t, s.store.OpenNextBill(ctx, b.BillID, next), "a retry changes nothing")

	prev, _, err := s.store.getBill(ctx, b.BillID)
	require.NoError(t, err)
	require.Equal(t, next.BillID, prev.NextBillID)
	row, found, err := s.store.getBill(ctx, next.BillID)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, billing.StatusOpen, row.Status)
	require.True(t, row.IsRecurring)
	require.Equal(t, b.BillID, row.PreviousBillID)
	require.Equal(t, "2027-01-01", row.PeriodStart)

	// The open bill is read from its workflow; the state carries the links.
	f.state = openState(next.BillID, &CreateBillParams{CustomerID: "cust-api", PeriodStart: "2027-01-01", PeriodEnd: "2027-01-31"})
	f.state.IsRecurring, f.state.PreviousBillID = true, b.BillID
	got, err := s.GetBill(ctx, next.BillID)
	require.NoError(t, err)
	require.True(t, got.IsRecurring)
	require.Equal(t, b.BillID, got.PreviousBillID)

	// A CLOSED bill is read from Postgres; its row carries the link.
	require.NoError(t, s.store.SaveInvoice(ctx, billing.Invoice{InvoiceID: billing.InvoiceID(b.BillID), BillID: b.BillID,
		CustomerID: "cust-api", PeriodStart: "2026-12-01", PeriodEnd: "2026-12-31", LineItems: []billing.LineItem{},
		Totals: []billing.Total{}, CloseReason: billing.ClosePeriodEnded, ClosedAt: today}))
	closed, err := s.GetBill(ctx, b.BillID)
	require.NoError(t, err)
	require.Equal(t, billing.StatusClosed, closed.Status)
	require.True(t, closed.IsRecurring)
	require.Equal(t, next.BillID, closed.NextBillID)

	list, err := s.ListBills(ctx, &ListBillsParams{CustomerID: "cust-api"})
	require.NoError(t, err)
	var sawPrev, sawNext bool
	for _, x := range list.Bills {
		if x.BillID == b.BillID {
			sawPrev = x.NextBillID == next.BillID && x.IsRecurring
		}
		if x.BillID == next.BillID {
			sawNext = x.PreviousBillID == b.BillID && x.IsRecurring
		}
	}
	require.True(t, sawPrev && sawNext)
}

// R30: the starter uses the create options, and a workflow ID that is
// already used counts as success, so the activity can be retried.
func TestBillStarter(t *testing.T) {
	f := &fakeTemporal{}
	st := billStarter{f}
	in := billing.WorkflowInput{BillID: billing.NextBillID("p"), CustomerID: "c", PeriodStart: "2027-01-01", PeriodEnd: "2027-01-31", IsRecurring: true, CycleDay: 1}
	require.NoError(t, st.StartBill(context.Background(), in))
	require.Equal(t, billing.WorkflowID(in.BillID), f.starts[0].ID)
	require.Equal(t, billing.TaskQueue, f.starts[0].TaskQueue)
	require.Equal(t, enums.WORKFLOW_ID_REUSE_POLICY_REJECT_DUPLICATE, f.starts[0].WorkflowIDReusePolicy)
	require.True(t, f.starts[0].WorkflowExecutionErrorWhenAlreadyStarted)
	require.Equal(t, in, f.inputs[0])

	f.startErr = serviceerror.NewWorkflowExecutionAlreadyStarted("started", "", "")
	require.NoError(t, st.StartBill(context.Background(), in))

	f.startErr = serviceerror.NewUnavailable("down")
	require.Error(t, st.StartBill(context.Background(), in))
}
