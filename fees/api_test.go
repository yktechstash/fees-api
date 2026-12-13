package fees

import (
	"context"
	"net/http"
	"testing"
	"time"

	"encore.dev/beta/errs"
	"github.com/stretchr/testify/require"
	"go.temporal.io/api/enums/v1"
	"go.temporal.io/api/serviceerror"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/converter"
	"go.temporal.io/sdk/temporal"

	"encore.app/billing"
	"encore.app/money"
)

// fakeTemporal records calls and gives programmed answers.
type fakeTemporal struct {
	starts   []client.StartWorkflowOptions
	startErr error

	updates  []client.UpdateWorkflowOptions
	updateFn func(req billing.AddLineItemRequest) (billing.LineItem, error)

	signals   []string
	signalErr error

	state    billing.BillState
	queryErr error
}

func (f *fakeTemporal) ExecuteWorkflow(_ context.Context, o client.StartWorkflowOptions, _ interface{}, _ ...interface{}) (client.WorkflowRun, error) {
	f.starts = append(f.starts, o)
	return nil, f.startErr
}

func (f *fakeTemporal) UpdateWorkflow(_ context.Context, o client.UpdateWorkflowOptions) (client.WorkflowUpdateHandle, error) {
	f.updates = append(f.updates, o)
	item, err := f.updateFn(o.Args[0].(billing.AddLineItemRequest))
	return fakeHandle{item: item, err: err}, nil
}

func (f *fakeTemporal) SignalWorkflow(_ context.Context, id, _, name string, _ interface{}) error {
	f.signals = append(f.signals, id+":"+name)
	return f.signalErr
}

func (f *fakeTemporal) QueryWorkflow(context.Context, string, string, string, ...interface{}) (converter.EncodedValue, error) {
	if f.queryErr != nil {
		return nil, f.queryErr
	}
	return fakeValue{f.state}, nil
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

	// R21: a retry finds the row and does not start a second workflow,
	// even after the period ended.
	s.now = func() time.Time { return time.Date(2027, 3, 1, 0, 0, 0, 0, time.UTC) }
	again, err := s.CreateBill(ctx, createParams(key))
	require.NoError(t, err)
	require.Equal(t, b.BillID, again.BillID)
	require.Len(t, f.starts, 1)

	// R12: the same key with a different period.
	other := createParams(key)
	other.PeriodEnd = "2026-12-30"
	_, err = s.CreateBill(ctx, other)
	require.Equal(t, errs.FailedPrecondition, code(err))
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

	// The workflow ID is used already (an earlier attempt started it).
	f.startErr = serviceerror.NewWorkflowExecutionAlreadyStarted("started", "", "")
	b, err := s.CreateBill(ctx, createParams("started-"+t.Name()))
	require.NoError(t, err)
	require.Equal(t, billing.StatusOpen, b.Status)

	// Temporal is not available: 503 and no row.
	f.startErr = serviceerror.NewUnavailable("down")
	_, err = s.CreateBill(ctx, createParams("down-"+t.Name()))
	require.Equal(t, errs.Unavailable, code(err))
	_, found, err := s.store.getBill(ctx, billing.NewBillID("cust-api", "down-"+t.Name()))
	require.NoError(t, err)
	require.False(t, found)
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
		{context.DeadlineExceeded, errs.DeadlineExceeded},
	}
	for _, c := range cases {
		f.updateFn = func(billing.AddLineItemRequest) (billing.LineItem, error) { return billing.LineItem{}, c.err }
		_, err := s.AddLineItem(ctx, b.BillID, addParams("k", txB))
		require.Equal(t, c.want, code(err), "error %v", c.err)
	}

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
