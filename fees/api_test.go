package fees

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"encore.dev/beta/errs"
	"github.com/stretchr/testify/require"
	"go.temporal.io/api/enums/v1"
	querypb "go.temporal.io/api/query/v1"
	"go.temporal.io/api/serviceerror"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/temporal"

	"encore.app/billing"
	"encore.app/money"
)

// fakeTemporal records calls and gives programmed answers.
type fakeTemporal struct {
	starts   []client.StartWorkflowOptions
	inputs   []billing.WorkflowInput
	startErr error
	onStart  func()

	updates []client.UpdateWorkflowOptions
	// updateErr is what UpdateWorkflow gives (the SDK gives a time-out
	// here, because it waits for the Completed stage).
	updateErr error
	updateFn  func(req billing.AddLineItemRequest) (billing.LineItem, error)

	signals   []string
	signalErr error
	onSignal  func()

	queries  []string
	state    billing.BillState
	queryErr error
	complete bool // the workflow is complete: Temporal rejects the query
}

// The errors the real SDK v1.41 gives when our time limit ends (checked
// against the dev server): query, signal and start give
// *serviceerror.DeadlineExceeded; update wraps it.
func deadlineErr() error { return serviceerror.NewDeadlineExceeded("context deadline exceeded") }
func updateDeadlineErr() error {
	return client.NewWorkflowUpdateServiceTimeoutOrCanceledError(deadlineErr())
}

func (f *fakeTemporal) ExecuteWorkflow(_ context.Context, o client.StartWorkflowOptions, _ interface{}, args ...interface{}) (client.WorkflowRun, error) {
	f.starts = append(f.starts, o)
	if len(args) == 1 {
		if in, ok := args[0].(billing.WorkflowInput); ok {
			f.inputs = append(f.inputs, in)
		}
	}
	if f.onStart != nil {
		f.onStart()
	}
	return nil, f.startErr
}

func (f *fakeTemporal) UpdateWorkflow(_ context.Context, o client.UpdateWorkflowOptions) (client.WorkflowUpdateHandle, error) {
	f.updates = append(f.updates, o)
	if f.updateErr != nil {
		return nil, f.updateErr
	}
	item, err := f.updateFn(o.Args[0].(billing.AddLineItemRequest))
	return fakeHandle{item: item, err: err}, nil
}

func (f *fakeTemporal) SignalWorkflow(_ context.Context, id, _, name string, _ interface{}) error {
	f.signals = append(f.signals, id+":"+name)
	if f.onSignal != nil {
		f.onSignal()
	}
	return f.signalErr
}

func (f *fakeTemporal) QueryWorkflowWithOptions(_ context.Context, r *client.QueryWorkflowWithOptionsRequest) (*client.QueryWorkflowWithOptionsResponse, error) {
	f.queries = append(f.queries, r.WorkflowID)
	if r.QueryRejectCondition != enums.QUERY_REJECT_CONDITION_NOT_OPEN {
		panic("the API must reject queries on complete workflows")
	}
	if f.queryErr != nil {
		return nil, f.queryErr
	}
	if f.complete {
		return &client.QueryWorkflowWithOptionsResponse{QueryRejected: &querypb.QueryRejected{Status: enums.WORKFLOW_EXECUTION_STATUS_TERMINATED}}, nil
	}
	return &client.QueryWorkflowWithOptionsResponse{QueryResult: fakeValue{f.state}}, nil
}

type fakeHandle struct {
	item billing.LineItem
	err  error
}

func (fakeHandle) WorkflowID() string { return "" }
func (fakeHandle) RunID() string      { return "" }
func (fakeHandle) UpdateID() string   { return "" }
func (h fakeHandle) Get(_ context.Context, v interface{}) error {
	if h.err != nil {
		return h.err
	}
	*v.(*billing.LineItem) = h.item
	return nil
}

type fakeValue struct{ s billing.BillState }

func (fakeValue) HasValue() bool { return true }
func (v fakeValue) Get(p interface{}) error {
	*p.(*billing.BillState) = v.s
	return nil
}

var today = time.Date(2026, 12, 13, 8, 0, 0, 0, time.UTC)

func newService(t *testing.T) (*Service, *fakeTemporal) {
	t.Helper()
	f := &fakeTemporal{}
	return &Service{store: &Store{db: db}, temporal: f, now: func() time.Time { return today }, timeout: time.Second}, f
}

func code(err error) errs.ErrCode { return errs.Code(err) }

func createParams(key string) *CreateBillParams {
	return &CreateBillParams{IdempotencyKey: key, CustomerID: "cust-api", PeriodStart: "2026-12-01", PeriodEnd: "2026-12-31"}
}

const (
	txA = "aaaaaaaa-0000-4000-8000-000000000001"
	txB = "aaaaaaaa-0000-4000-8000-000000000002"
)

func addParams(key, tx string) *AddLineItemParams {
	return &AddLineItemParams{IdempotencyKey: key, TransactionID: tx, TransactionType: billing.Charge,
		AmountMicros: 2_500_000, Currency: money.GEL, Description: "fx fee"}
}

func itemFor(p *AddLineItemParams) billing.LineItem {
	return billing.LineItem{IdempotencyKey: p.IdempotencyKey, TransactionID: p.TransactionID, TransactionType: p.TransactionType,
		AmountMicros: p.AmountMicros, Currency: p.Currency, Description: p.Description, AddedAt: today}
}

// closeInStore makes a CLOSED bill with one line item, as the workflow would.
func closeInStore(t *testing.T, billID, key, tx string) {
	t.Helper()
	p := addParams(key, tx)
	item := itemFor(p)
	inv := billing.Invoice{InvoiceID: billing.InvoiceID(billID), BillID: billID, CustomerID: "cust-api",
		PeriodStart: "2026-12-01", PeriodEnd: "2026-12-31", LineItems: []billing.LineItem{item},
		Totals: []billing.Total{{Currency: money.GEL, AmountMicros: p.AmountMicros}}, CloseReason: billing.CloseRequested, ClosedAt: today}
	require.NoError(t, (&Store{db: db}).SaveInvoice(context.Background(), inv))
}

func openState(billID string, p *CreateBillParams) billing.BillState {
	return billing.BillState{BillID: billID, CustomerID: p.CustomerID, PeriodStart: p.PeriodStart, PeriodEnd: p.PeriodEnd,
		Status: billing.StatusOpen, LineItems: []billing.LineItem{}, Totals: []billing.Total{}}
}

func TestCreateBill(t *testing.T) {
	ctx := context.Background()
	s, f := newService(t)
	key := "create-" + t.Name()

	b, err := s.CreateBill(ctx, createParams(key))
	require.NoError(t, err)
	require.Equal(t, http.StatusCreated, b.HTTPStatus)
	require.Equal(t, billing.NewBillID("cust-api", key), b.BillID)
	require.Equal(t, billing.StatusOpen, b.Status)
	require.Len(t, f.starts, 1)
	require.Equal(t, billing.WorkflowID(b.BillID), f.starts[0].ID)
	require.Equal(t, enums.WORKFLOW_ID_REUSE_POLICY_REJECT_DUPLICATE, f.starts[0].WorkflowIDReusePolicy)
	require.True(t, f.starts[0].WorkflowExecutionErrorWhenAlreadyStarted, "else the SDK hides AlreadyStarted")
	require.Empty(t, f.queries, "a new bill needs no query")

	// R21: a retry finds the row and does not start a second workflow,
	// even after the period ended. It gives the current state: CLOSING here.
	f.state = openState(b.BillID, createParams(key))
	f.state.Status = billing.StatusClosing
	f.state.LineItems = []billing.LineItem{itemFor(addParams("k", txA))}
	s.now = func() time.Time { return time.Date(2027, 3, 1, 0, 0, 0, 0, time.UTC) }
	again, err := s.CreateBill(ctx, createParams(key))
	require.NoError(t, err)
	require.Equal(t, http.StatusCreated, again.HTTPStatus)
	require.Equal(t, b.BillID, again.BillID)
	require.Equal(t, billing.StatusClosing, again.Status)
	require.Len(t, again.LineItems, 1)
	require.Len(t, f.starts, 1)

	// R12: the same key with a different period.
	other := createParams(key)
	other.PeriodEnd = "2026-12-30"
	_, err = s.CreateBill(ctx, other)
	require.Equal(t, errs.FailedPrecondition, code(err))

	// A CLOSED bill: 201 with the invoice data.
	closeInStore(t, b.BillID, "k", billing.NewBillID("tx", t.Name()))
	again, err = s.CreateBill(ctx, createParams(key))
	require.NoError(t, err)
	require.Equal(t, http.StatusCreated, again.HTTPStatus)
	require.Equal(t, billing.StatusClosed, again.Status)
	require.Equal(t, billing.InvoiceID(b.BillID), again.InvoiceID)
}

func TestCreateBillValidation(t *testing.T) {
	s, f := newService(t)
	cases := map[string]func(*CreateBillParams){
		"no key":         func(p *CreateBillParams) { p.IdempotencyKey = "" },
		"no customer":    func(p *CreateBillParams) { p.CustomerID = " " },
		"bad date":       func(p *CreateBillParams) { p.PeriodStart = "2026/12/01" },
		"end before":     func(p *CreateBillParams) { p.PeriodEnd = "2026-11-30" },
		"period ended":   func(p *CreateBillParams) { p.PeriodStart, p.PeriodEnd = "2026-11-01", "2026-11-30" },
		"time in a date": func(p *CreateBillParams) { p.PeriodEnd = "2026-12-31T00:00:00Z" },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			p := createParams("validation-" + name)
			mutate(p)
			_, err := s.CreateBill(context.Background(), p)
			require.Equal(t, errs.InvalidArgument, code(err))
		})
	}
	require.Empty(t, f.starts)
}

func TestCreateBillTemporalErrors(t *testing.T) {
	ctx := context.Background()
	s, f := newService(t)

	// Temporal not available or too slow: 503 or 504, and no row.
	for _, c := range []struct {
		err  error
		want errs.ErrCode
	}{
		{serviceerror.NewUnavailable("down"), errs.Unavailable},
		{deadlineErr(), errs.DeadlineExceeded},
	} {
		f.startErr = c.err
		key := "down-" + c.want.String() + t.Name()
		_, err := s.CreateBill(ctx, createParams(key))
		require.Equal(t, c.want, code(err))
		_, found, err := s.store.getBill(ctx, billing.NewBillID("cust-api", key))
		require.NoError(t, err)
		require.False(t, found)
	}
}

// R22: Temporal says that the workflow ID is used. This request did not
// start the workflow, so it must not write the row from its own body.
func TestCreateBillAlreadyStarted(t *testing.T) {
	ctx := context.Background()
	s, f := newService(t)
	f.startErr = serviceerror.NewWorkflowExecutionAlreadyStarted("started", "", "")

	rowOf := func(key string) (billRow, bool) {
		row, found, err := s.store.getBill(ctx, billing.NewBillID("cust-api", key))
		require.NoError(t, err)
		return row, found
	}

	// No row, and the workflow has a different period (the first request
	// used Dec 1–31; this retry says Dec 1–15): 400, and no row.
	key := "diff-" + t.Name()
	f.state = openState(billing.NewBillID("cust-api", key), createParams(key))
	retry := createParams(key)
	retry.PeriodEnd = "2026-12-15"
	_, err := s.CreateBill(ctx, retry)
	require.Equal(t, errs.FailedPrecondition, code(err))
	_, found := rowOf(key)
	require.False(t, found)

	// No row, same period: 201, and the row comes from the query data.
	b, err := s.CreateBill(ctx, createParams(key))
	require.NoError(t, err)
	require.Equal(t, http.StatusCreated, b.HTTPStatus)
	require.Equal(t, billing.StatusOpen, b.Status)
	row, found := rowOf(key)
	require.True(t, found)
	require.Equal(t, "2026-12-31", row.PeriodEnd)

	// The query fails: 503 or 504 (also "not found"), and no row.
	for _, c := range []struct {
		err  error
		want errs.ErrCode
	}{
		{serviceerror.NewUnavailable("down"), errs.Unavailable},
		{serviceerror.NewNotFound("gone"), errs.Unavailable},
		{deadlineErr(), errs.DeadlineExceeded},
	} {
		f.queryErr = c.err
		key := "qfail-" + c.err.Error() + t.Name()
		_, err := s.CreateBill(ctx, createParams(key))
		require.Equal(t, c.want, code(err), "query error %v", c.err)
		_, found := rowOf(key)
		require.False(t, found)
	}

	// The workflow is complete but has no row (only an operator can do
	// this): 503.
	f.queryErr, f.complete = nil, true
	_, err = s.CreateBill(ctx, createParams("complete-"+t.Name()))
	require.Equal(t, errs.Unavailable, code(err))
}

func TestAddLineItem(t *testing.T) {
	ctx := context.Background()
	s, f := newService(t)
	b, err := s.CreateBill(ctx, createParams("add-"+t.Name()))
	require.NoError(t, err)

	p := addParams("li-1", txA)
	f.updateFn = func(req billing.AddLineItemRequest) (billing.LineItem, error) { return itemFor(p), nil }
	li, err := s.AddLineItem(ctx, b.BillID, p)
	require.NoError(t, err)
	require.Equal(t, http.StatusCreated, li.HTTPStatus)
	require.Equal(t, txA, li.TransactionID)
	require.Equal(t, "li-1", f.updates[0].UpdateID)
	require.Equal(t, billing.UpdateAddLineItem, f.updates[0].UpdateName)
	require.Equal(t, client.WorkflowUpdateStageCompleted, f.updates[0].WaitForStage)

	// R12: the workflow gave the first item, but this body is different.
	changed := addParams("li-1", txA)
	changed.AmountMicros = 1
	_, err = s.AddLineItem(ctx, b.BillID, changed)
	require.Equal(t, errs.FailedPrecondition, code(err))
}

func TestAddLineItemErrorMapping(t *testing.T) {
	ctx := context.Background()
	s, f := newService(t)
	b, err := s.CreateBill(ctx, createParams("map-"+t.Name()))
	require.NoError(t, err)

	cases := []struct {
		err  error
		want errs.ErrCode
	}{
		{temporal.NewNonRetryableApplicationError("closed", billing.ErrTypeBillNotOpen, nil), errs.Aborted},
		{temporal.NewNonRetryableApplicationError("used", billing.ErrTypeTransactionExists, nil), errs.AlreadyExists},
		{temporal.NewNonRetryableApplicationError("overflow", billing.ErrTypeInvalidArgument, nil), errs.InvalidArgument},
		{serviceerror.NewUnavailable("down"), errs.Unavailable},
	}
	for _, c := range cases {
		f.updateFn = func(billing.AddLineItemRequest) (billing.LineItem, error) { return billing.LineItem{}, c.err }
		_, err := s.AddLineItem(ctx, b.BillID, addParams("k", txB))
		require.Equal(t, c.want, code(err), "error %v", c.err)
	}

	// Our time limit ends: the SDK gives the error from UpdateWorkflow.
	f.updateErr = updateDeadlineErr()
	_, err = s.AddLineItem(ctx, b.BillID, addParams("k", txB))
	require.Equal(t, errs.DeadlineExceeded, code(err))
	f.updateErr = serviceerror.NewUnavailable("down")
	_, err = s.AddLineItem(ctx, b.BillID, addParams("k", txB))
	require.Equal(t, errs.Unavailable, code(err))
	f.updateErr = nil

	// The body is checked before Temporal is called.
	n := len(f.updates)
	bad := addParams("k", txB)
	bad.Currency = "EUR"
	_, err = s.AddLineItem(ctx, b.BillID, bad)
	require.Equal(t, errs.InvalidArgument, code(err))
	_, err = s.AddLineItem(ctx, b.BillID, &AddLineItemParams{TransactionID: txB, TransactionType: billing.Charge, AmountMicros: 1, Currency: money.USD, Description: "x"})
	require.Equal(t, errs.InvalidArgument, code(err), "no Idempotency-Key")
	_, err = s.AddLineItem(ctx, "not-a-uuid", addParams("k", txB))
	require.Equal(t, errs.NotFound, code(err))
	require.Len(t, f.updates, n)
}

// R11, R12: the API compares the request with the item the workflow gives
// after it normalizes the IDs the same way. A mixed-case ID that is not a
// UUID stays as sent; an upper-case UUID becomes lower case. Each gives 201,
// also on a retry after the bill closes.
func TestAddLineItemTransactionIDSpelling(t *testing.T) {
	ctx := context.Background()
	s, f := newService(t)
	b, err := s.CreateBill(ctx, createParams("spell-"+t.Name()))
	require.NoError(t, err)
	f.updateFn = func(req billing.AddLineItemRequest) (billing.LineItem, error) {
		item := itemFor(&AddLineItemParams{IdempotencyKey: req.IdempotencyKey, TransactionID: billing.NormalizeTransactionID(req.TransactionID),
			TransactionType: req.TransactionType, AmountMicros: req.AmountMicros, Currency: req.Currency, Description: req.Description})
		item.RefundedTransactionID = billing.NormalizeTransactionID(req.RefundedTransactionID)
		return item, nil
	}
	for _, tc := range []struct{ tx, want string }{
		{"Pay-42", "Pay-42"},
		{strings.ToUpper(txA), txA},
	} {
		li, err := s.AddLineItem(ctx, b.BillID, addParams("k-"+tc.tx, tc.tx))
		require.NoError(t, err, tc.tx)
		require.Equal(t, http.StatusCreated, li.HTTPStatus)
		require.Equal(t, tc.want, li.TransactionID)
	}
	ref := addParams("k-ref", "Rf-1")
	ref.TransactionType, ref.RefundedTransactionID = billing.Refund, "Pay-42"
	li, err := s.AddLineItem(ctx, b.BillID, ref)
	require.NoError(t, err)
	require.Equal(t, "Pay-42", li.RefundedTransactionID)

	// After the close, the retry is answered from Postgres.
	f.updateFn = func(billing.AddLineItemRequest) (billing.LineItem, error) {
		return billing.LineItem{}, serviceerror.NewNotFound("workflow execution already completed")
	}
	closed := billing.NewBillID("cust-api", "spell-closed-"+t.Name())
	tx := "Pay-" + t.Name()
	closeInStore(t, closed, "first", tx)
	li, err = s.AddLineItem(ctx, closed, addParams("first", tx))
	require.NoError(t, err)
	require.Equal(t, tx, li.TransactionID)
}

// R24: Temporal has no running workflow; Postgres decides.
func TestAddLineItemAfterWorkflowIsGone(t *testing.T) {
	ctx := context.Background()
	s, f := newService(t)
	f.updateFn = func(billing.AddLineItemRequest) (billing.LineItem, error) {
		return billing.LineItem{}, serviceerror.NewNotFound("workflow execution already completed")
	}

	_, err := s.AddLineItem(ctx, billing.NewBillID("cust-api", "never-"+t.Name()), addParams("k", txA))
	require.Equal(t, errs.NotFound, code(err), "no bill")

	billID := billing.NewBillID("cust-api", "gone-"+t.Name())
	tx := billing.NewBillID("tx", t.Name())
	closeInStore(t, billID, "first", tx)

	li, err := s.AddLineItem(ctx, billID, addParams("first", tx))
	require.NoError(t, err, "a retry of an item on the invoice gives the first result")
	require.Equal(t, tx, li.TransactionID)

	changed := addParams("first", tx)
	changed.Description = "other"
	_, err = s.AddLineItem(ctx, billID, changed)
	require.Equal(t, errs.FailedPrecondition, code(err))

	_, err = s.AddLineItem(ctx, billID, addParams("new-key", txB))
	require.Equal(t, errs.Aborted, code(err), "a new item on a closed bill")

	// R24: the row is OPEN but the workflow is gone: 503 (and a log entry).
	open, err := s.CreateBill(ctx, createParams("r24-"+t.Name()))
	require.NoError(t, err)
	_, err = s.AddLineItem(ctx, open.BillID, addParams("k", txB))
	require.Equal(t, errs.Unavailable, code(err))
}

func TestCloseBill(t *testing.T) {
	ctx := context.Background()
	s, f := newService(t)

	_, err := s.CloseBill(ctx, billing.NewBillID("cust-api", "none-"+t.Name()))
	require.Equal(t, errs.NotFound, code(err))

	b, err := s.CreateBill(ctx, createParams("close-"+t.Name()))
	require.NoError(t, err)
	f.state = billing.BillState{BillID: b.BillID, CustomerID: "cust-api", PeriodStart: "2026-12-01", PeriodEnd: "2026-12-31",
		Status: billing.StatusClosing, LineItems: []billing.LineItem{itemFor(addParams("k", txA))},
		Totals: []billing.Total{{Currency: money.GEL, AmountMicros: 2_500_000}}, CloseReason: billing.CloseRequested}
	got, err := s.CloseBill(ctx, b.BillID)
	require.NoError(t, err)
	require.Equal(t, http.StatusAccepted, got.HTTPStatus)
	require.Equal(t, []string{billing.WorkflowID(b.BillID) + ":" + billing.SignalCloseBill}, f.signals)
	require.Equal(t, billing.StatusClosing, got.Status)
	require.Equal(t, f.state.Totals, got.Totals)

	// A close on a CLOSED bill: 202 from the invoice, no signal.
	closeInStore(t, b.BillID, "k", billing.NewBillID("tx", t.Name()))
	got, err = s.CloseBill(ctx, b.BillID)
	require.NoError(t, err)
	require.Equal(t, http.StatusAccepted, got.HTTPStatus)
	require.Equal(t, billing.StatusClosed, got.Status)
	require.Equal(t, billing.InvoiceID(b.BillID), got.InvoiceID)
	require.Len(t, f.signals, 1)

	// Temporal not available: 503, so the caller retries.
	b2, err := s.CreateBill(ctx, createParams("close2-"+t.Name()))
	require.NoError(t, err)
	f.signalErr = serviceerror.NewUnavailable("down")
	_, err = s.CloseBill(ctx, b2.BillID)
	require.Equal(t, errs.Unavailable, code(err))
}

func TestGetBill(t *testing.T) {
	ctx := context.Background()
	s, f := newService(t)
	b, err := s.CreateBill(ctx, createParams("get-"+t.Name()))
	require.NoError(t, err)

	f.state = billing.BillState{BillID: b.BillID, CustomerID: "cust-api", PeriodStart: "2026-12-01", PeriodEnd: "2026-12-31",
		Status: billing.StatusOpen, LineItems: []billing.LineItem{}, Totals: []billing.Total{}}
	got, err := s.GetBill(ctx, b.BillID)
	require.NoError(t, err)
	require.Equal(t, billing.StatusOpen, got.Status)

	f.queryErr = serviceerror.NewUnavailable("down")
	_, err = s.GetBill(ctx, b.BillID)
	require.Equal(t, errs.Unavailable, code(err))

	// The bill closed between the two reads: the API reads Postgres again.
	closeInStore(t, b.BillID, "k", billing.NewBillID("tx", t.Name()))
	f.queryErr = serviceerror.NewNotFound("gone")
	got, err = s.GetBill(ctx, b.BillID)
	require.NoError(t, err)
	require.Equal(t, billing.StatusClosed, got.Status)
	require.Len(t, got.LineItems, 1)

	_, err = s.GetBill(ctx, "nope")
	require.Equal(t, errs.NotFound, code(err))
}

func TestListBillsAndGetInvoice(t *testing.T) {
	ctx := context.Background()
	s, _ := newService(t)
	p := createParams("list-" + t.Name())
	p.CustomerID = "cust-list-" + t.Name()
	b, err := s.CreateBill(ctx, p)
	require.NoError(t, err)

	list, err := s.ListBills(ctx, &ListBillsParams{CustomerID: p.CustomerID, Status: "OPEN"})
	require.NoError(t, err)
	require.Len(t, list.Bills, 1)
	require.Equal(t, b.BillID, list.Bills[0].BillID)

	_, err = s.ListBills(ctx, &ListBillsParams{CustomerID: p.CustomerID, Status: "CLOSING"})
	require.Equal(t, errs.InvalidArgument, code(err))
	_, err = s.ListBills(ctx, &ListBillsParams{})
	require.Equal(t, errs.InvalidArgument, code(err))

	_, err = s.GetInvoice(ctx, billing.InvoiceID(b.BillID))
	require.Equal(t, errs.NotFound, code(err))
	closeInStore(t, b.BillID, "k", billing.NewBillID("tx", t.Name()))
	inv, err := s.GetInvoice(ctx, billing.InvoiceID(b.BillID))
	require.NoError(t, err)
	require.Equal(t, b.BillID, inv.BillID)
}

// R22, scenario B: a concurrent request with the same key and another
// period started the workflow and wrote the row between our first read and
// our start. This request gets 400, and the row keeps the winner's period.
func TestCreateBillLosesStartRace(t *testing.T) {
	ctx := context.Background()
	s, f := newService(t)
	key := "race-" + t.Name()
	winner := createParams(key)
	winner.PeriodEnd = "2026-12-15"
	f.onStart = func() {
		require.NoError(t, s.store.RecordBillOpened(ctx, billing.BillRecord{BillID: billing.NewBillID("cust-api", key),
			CustomerID: winner.CustomerID, PeriodStart: winner.PeriodStart, PeriodEnd: winner.PeriodEnd}))
	}
	f.startErr = serviceerror.NewWorkflowExecutionAlreadyStarted("started", "", "")
	_, err := s.CreateBill(ctx, createParams(key))
	require.Equal(t, errs.FailedPrecondition, code(err))
	row, _, err := s.store.getBill(ctx, billing.NewBillID("cust-api", key))
	require.NoError(t, err)
	require.Equal(t, "2026-12-15", row.PeriodEnd)
	require.Empty(t, f.queries, "the row answers; no query")
}

// R28: a path ID is a UUID in any case; the API uses its one lower-case
// spelling for Postgres and for the workflow ID.
func TestPathIDsAreCanonical(t *testing.T) {
	ctx := context.Background()
	s, f := newService(t)
	b, err := s.CreateBill(ctx, createParams("case-"+t.Name()))
	require.NoError(t, err)
	upper := strings.ToUpper(b.BillID)
	f.state = openState(b.BillID, createParams("case-"+t.Name()))
	wfID := billing.WorkflowID(b.BillID)

	got, err := s.GetBill(ctx, upper)
	require.NoError(t, err)
	require.Equal(t, b.BillID, got.BillID)
	require.Equal(t, wfID, f.queries[len(f.queries)-1])

	p := addParams("case-k", txA)
	f.updateFn = func(billing.AddLineItemRequest) (billing.LineItem, error) { return itemFor(p), nil }
	upperTx := addParams("case-k", strings.ToUpper(txA))
	_, err = s.AddLineItem(ctx, upper, upperTx)
	require.NoError(t, err, "the workflow keeps the transaction ID in lower case; the retry compare must match")
	require.Equal(t, wfID, f.updates[0].WorkflowID)

	_, err = s.CloseBill(ctx, upper)
	require.NoError(t, err)
	require.Equal(t, []string{wfID + ":" + billing.SignalCloseBill}, f.signals)

	closeInStore(t, b.BillID, "k", billing.NewBillID("tx", t.Name()))
	inv, err := s.GetInvoice(ctx, strings.ToUpper(billing.InvoiceID(b.BillID)))
	require.NoError(t, err)
	require.Equal(t, billing.InvoiceID(b.BillID), inv.InvoiceID)

	for _, bad := range []string{"nope", "{" + b.BillID + "}", "urn:uuid:" + b.BillID, strings.ReplaceAll(b.BillID, "-", "")} {
		_, err = s.GetBill(ctx, bad)
		require.Equal(t, errs.NotFound, code(err), bad)
		_, err = s.GetInvoice(ctx, bad)
		require.Equal(t, errs.NotFound, code(err), bad)
	}
}

func TestCloseBillFailures(t *testing.T) {
	ctx := context.Background()
	s, f := newService(t)
	b, err := s.CreateBill(ctx, createParams("closefail-"+t.Name()))
	require.NoError(t, err)
	f.state = openState(b.BillID, createParams("closefail-"+t.Name()))

	// The signal times out: 504.
	f.signalErr = deadlineErr()
	_, err = s.CloseBill(ctx, b.BillID)
	require.Equal(t, errs.DeadlineExceeded, code(err))

	// The signal is sent but the query times out: 504.
	f.signalErr, f.queryErr = nil, deadlineErr()
	_, err = s.CloseBill(ctx, b.BillID)
	require.Equal(t, errs.DeadlineExceeded, code(err))

	// R24: the signal and the query find no workflow and the row is OPEN.
	f.signalErr, f.queryErr = serviceerror.NewNotFound("gone"), serviceerror.NewNotFound("gone")
	_, err = s.CloseBill(ctx, b.BillID)
	require.Equal(t, errs.Unavailable, code(err))

	// R24 with history kept: an operator terminated the workflow. The
	// signal gives "already completed" and Temporal rejects the query.
	f.queryErr, f.complete = nil, true
	_, err = s.CloseBill(ctx, b.BillID)
	require.Equal(t, errs.Unavailable, code(err))

	// The signal finds no workflow because the bill closed after our read:
	// 202 with the invoice data.
	f.onSignal = func() { closeInStore(t, b.BillID, "k", billing.NewBillID("tx", t.Name())) }
	got, err := s.CloseBill(ctx, b.BillID)
	require.NoError(t, err)
	require.Equal(t, http.StatusAccepted, got.HTTPStatus)
	require.Equal(t, billing.StatusClosed, got.Status)
	require.Equal(t, billing.InvoiceID(b.BillID), got.InvoiceID)
}

func TestGetBillFailures(t *testing.T) {
	ctx := context.Background()
	s, f := newService(t)
	b, err := s.CreateBill(ctx, createParams("getfail-"+t.Name()))
	require.NoError(t, err)

	f.queryErr = deadlineErr()
	_, err = s.GetBill(ctx, b.BillID)
	require.Equal(t, errs.DeadlineExceeded, code(err))

	// R24: the query finds no workflow and the row is still OPEN.
	f.queryErr = serviceerror.NewNotFound("gone")
	_, err = s.GetBill(ctx, b.BillID)
	require.Equal(t, errs.Unavailable, code(err))

	// R24: an operator terminated the workflow. Temporal keeps its history
	// and would answer the query with status OPEN; the API rejects queries
	// on complete workflows, so it gives 503, not a bill that looks open.
	f.queryErr, f.complete = nil, true
	f.state = openState(b.BillID, createParams("getfail-"+t.Name()))
	_, err = s.GetBill(ctx, b.BillID)
	require.Equal(t, errs.Unavailable, code(err))

	// The workflow completed because the bill closed: the invoice.
	closeInStore(t, b.BillID, "k", billing.NewBillID("tx", t.Name()))
	got, err := s.GetBill(ctx, b.BillID)
	require.NoError(t, err)
	require.Equal(t, billing.StatusClosed, got.Status)
}

// fromTemporal: our own context deadline means 504 for any error shape.
func TestFromTemporalUsesContext(t *testing.T) {
	expired, cancel := context.WithTimeout(context.Background(), time.Nanosecond)
	defer cancel()
	<-expired.Done()
	require.Equal(t, errs.DeadlineExceeded, code(fromTemporal(expired, serviceerror.NewUnavailable("x"))))
	require.Equal(t, errs.DeadlineExceeded, code(fromTemporal(context.Background(), updateDeadlineErr())))
	require.Equal(t, errs.Unavailable, code(fromTemporal(context.Background(), serviceerror.NewUnavailable("x"))))
}

// R3, R12: the Idempotency-Key is a request header only. No response body
// carries it, on an open bill, a closed bill, an invoice or an add.
func TestNoIdempotencyKeyInResponses(t *testing.T) {
	ctx := context.Background()
	s, f := newService(t)
	b, err := s.CreateBill(ctx, createParams("nokey-"+t.Name()))
	require.NoError(t, err)
	p := addParams("secret-key-"+t.Name(), billing.NewBillID("tx", t.Name()))
	noKey := func(v any) {
		t.Helper()
		js, err := json.Marshal(v)
		require.NoError(t, err)
		require.NotContains(t, string(js), "idempotency_key")
		require.NotContains(t, string(js), p.IdempotencyKey)
	}

	f.updateFn = func(billing.AddLineItemRequest) (billing.LineItem, error) { return itemFor(p), nil }
	li, err := s.AddLineItem(ctx, b.BillID, p)
	require.NoError(t, err)
	noKey(li)

	f.state = openState(b.BillID, createParams("x"))
	f.state.LineItems = []billing.LineItem{itemFor(p)}
	open, err := s.GetBill(ctx, b.BillID)
	require.NoError(t, err)
	require.Len(t, open.LineItems, 1)
	noKey(open)

	closeInStore(t, b.BillID, p.IdempotencyKey, p.TransactionID)
	f.queryErr = serviceerror.NewNotFound("gone")
	closed, err := s.GetBill(ctx, b.BillID)
	require.NoError(t, err)
	require.Len(t, closed.LineItems, 1)
	noKey(closed)

	inv, err := s.GetInvoice(ctx, billing.InvoiceID(b.BillID))
	require.NoError(t, err)
	require.Len(t, inv.LineItems, 1)
	noKey(inv)

	cl, err := s.CloseBill(ctx, b.BillID)
	require.NoError(t, err)
	require.Len(t, cl.LineItems, 1)
	noKey(cl)

	retry, err := s.AddLineItem(ctx, b.BillID, p) // R12: answered from the invoice
	require.NoError(t, err)
	noKey(retry)
}
