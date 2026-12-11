package billingflow

import (
	"context"
	"testing"
	"time"

	"encore.app/billing"
	"encore.app/money"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"go.temporal.io/sdk/converter"
	"go.temporal.io/sdk/testsuite"
	"go.temporal.io/sdk/workflow"
)

var (
	testStart  = time.Date(2026, 1, 10, 0, 0, 0, 0, time.UTC)
	testInput  = BillWorkflowInput{CustomerID: "cust-1", Sequence: 1, Timezone: "Asia/Tbilisi"}
	monthEnd   = time.Date(2026, 1, 31, 20, 0, 0, 0, time.UTC) // Feb 1 00:00 in Asia/Tbilisi.
	billOneID  = billing.BillID("cust-1", 1)
	billTwoID  = billing.BillID("cust-1", 2)
	usdRequest = lineItemRequest("key-usd", money.USD, 1_500_000)
	gelRequest = lineItemRequest("key-gel", money.GEL, 2_000_000)
)

// fakeStore is an in-memory Store that records what the activities saved.
type fakeStore struct {
	opened   []billing.Bill
	invoices []billing.Invoice
}

func (s *fakeStore) RecordBillOpened(_ context.Context, b billing.Bill) error {
	s.opened = append(s.opened, b)
	return nil
}

func (s *fakeStore) SaveInvoice(_ context.Context, inv billing.Invoice) error {
	s.invoices = append(s.invoices, inv)
	return nil
}

// updateOutcome is what the update callbacks reported for one add-line-item call.
type updateOutcome struct {
	li       billing.LineItem
	err      error
	rejected bool
}

// queryResult is the outcome of a get-bill query.
type queryResult struct {
	bill billing.Bill
	err  error
}

// newEnv returns a test environment with BillWorkflow and the activities
// registered against a fresh fakeStore, starting at testStart.
func newEnv(t *testing.T) (*testsuite.TestWorkflowEnvironment, *fakeStore) {
	t.Helper()
	var suite testsuite.WorkflowTestSuite
	env := suite.NewTestWorkflowEnvironment()
	env.SetStartTime(testStart)
	store := &fakeStore{}
	env.RegisterWorkflow(BillWorkflow)
	env.RegisterActivity(&Activities{Store: store})
	return env, store
}

// sendAddLineItem sends an add-line-item update to the running workflow after the
// given delay and returns where its outcome is recorded.
func sendAddLineItem(env *testsuite.TestWorkflowEnvironment, after time.Duration, u AddLineItemUpdate) *updateOutcome {
	out := &updateOutcome{}
	env.RegisterDelayedCallback(func() {
		env.UpdateWorkflow(UpdateAddLineItem, "", &testsuite.TestUpdateCallback{
			OnReject: func(err error) {
				out.err, out.rejected = err, true
			},
			OnComplete: func(v interface{}, err error) {
				out.err = err
				if li, ok := v.(billing.LineItem); ok {
					out.li = li
				}
			},
		}, u)
	}, after)
	return out
}

// sendCloseBill sends a close-bill signal for billID after the given delay.
func sendCloseBill(env *testsuite.TestWorkflowEnvironment, after time.Duration, billID string) {
	env.RegisterDelayedCallback(func() {
		env.SignalWorkflow(SignalCloseBill, CloseBillSignal{BillID: billID})
	}, after)
}

// queryBill runs the get-bill query after the given delay and returns where its
// result is recorded.
func queryBill(env *testsuite.TestWorkflowEnvironment, after time.Duration) *queryResult {
	out := &queryResult{}
	env.RegisterDelayedCallback(func() {
		val, err := env.QueryWorkflow(QueryGetBill)
		if err == nil {
			err = val.Get(&out.bill)
		}
		out.err = err
	}, after)
	return out
}

// lineItemRequest returns a valid WIRE_TRANSFER request for amount in currency.
func lineItemRequest(key string, currency money.Currency, amount money.Micros) billing.LineItemRequest {
	return billing.LineItemRequest{
		IdempotencyKey: key,
		Category:       billing.CategoryWireTransfer,
		Description:    "wire transfer fee",
		Amount:         amount,
		Currency:       currency,
	}
}

// continuedInput returns the input of the ContinueAsNew that ended the run.
func continuedInput(t *testing.T, env *testsuite.TestWorkflowEnvironment) BillWorkflowInput {
	t.Helper()
	var can *workflow.ContinueAsNewError
	require.ErrorAs(t, env.GetWorkflowError(), &can)
	var in BillWorkflowInput
	require.NoError(t, converter.GetDefaultDataConverter().FromPayloads(can.Input, &in))
	return in
}

func TestMonthEndTimerClosesBill(t *testing.T) {
	env, store := newEnv(t)
	usd := sendAddLineItem(env, time.Minute, AddLineItemUpdate{Request: usdRequest})
	replay := sendAddLineItem(env, 2*time.Minute, AddLineItemUpdate{Request: usdRequest})
	gel := sendAddLineItem(env, time.Minute, AddLineItemUpdate{Request: gelRequest})

	env.ExecuteWorkflow(BillWorkflow, testInput)

	require.NoError(t, usd.err)
	require.NoError(t, replay.err)
	require.Equal(t, usd.li.ID, replay.li.ID, "replayed request returns the same Line Item")
	require.NoError(t, gel.err)
	require.Len(t, store.invoices, 1)
	inv := store.invoices[0]
	require.Equal(t, billOneID, inv.BillID)
	require.Equal(t, monthEnd, inv.ClosedAt)
	require.Len(t, inv.LineItems, 2)
	require.Equal(t, money.Totals{money.USD: 1_500_000, money.GEL: 2_000_000}, inv.Totals)
	require.Equal(t, 2, continuedInput(t, env).Sequence)
}

func TestCloseBillSignals(t *testing.T) {
	tests := []struct {
		name     string
		signalID string
		wantAt   time.Time
	}{
		{"matching bill closes early", billOneID, testStart.Add(48 * time.Hour)},
		{"other bill is ignored", billTwoID, monthEnd},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env, store := newEnv(t)
			sendCloseBill(env, 48*time.Hour, tt.signalID)

			env.ExecuteWorkflow(BillWorkflow, testInput)

			require.Len(t, store.invoices, 1)
			require.Equal(t, tt.wantAt, store.invoices[0].ClosedAt)
			require.Equal(t, 2, continuedInput(t, env).Sequence)
		})
	}
}

func TestUpdateRejections(t *testing.T) {
	bad := usdRequest
	bad.Amount = 0
	tests := []struct {
		name     string
		update   AddLineItemUpdate
		wantType string
	}{
		{"invalid request", AddLineItemUpdate{Request: bad}, ErrTypeInvalidRequest},
		{"another bill", AddLineItemUpdate{BillID: billTwoID, Request: usdRequest}, ErrTypeBillClosed},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env, store := newEnv(t)
			out := sendAddLineItem(env, time.Minute, tt.update)

			env.ExecuteWorkflow(BillWorkflow, testInput)

			require.True(t, out.rejected)
			require.Equal(t, tt.wantType, appErrType(t, out.err))
			require.Empty(t, store.invoices[0].LineItems)
		})
	}
}

func TestGetBillQueryReflectsLineItemsAndTotals(t *testing.T) {
	env, _ := newEnv(t)
	sendAddLineItem(env, time.Minute, AddLineItemUpdate{Request: usdRequest})
	sendAddLineItem(env, 2*time.Minute, AddLineItemUpdate{Request: gelRequest})
	query := queryBill(env, 3*time.Minute)

	env.ExecuteWorkflow(BillWorkflow, testInput)

	require.NoError(t, query.err)
	require.Equal(t, billOneID, query.bill.ID)
	require.Len(t, query.bill.LineItems, 2)
	require.Equal(t, money.Totals{money.USD: 1_500_000, money.GEL: 2_000_000}, query.bill.Totals)
}

func TestInvalidInputFailsWithInvalidRequest(t *testing.T) {
	tests := []struct {
		name  string
		input BillWorkflowInput
	}{
		{"empty customer id", BillWorkflowInput{Sequence: 1, Timezone: "Asia/Tbilisi"}},
		{"sequence zero", BillWorkflowInput{CustomerID: "cust-1", Timezone: "Asia/Tbilisi"}},
		{"unknown timezone", BillWorkflowInput{CustomerID: "cust-1", Sequence: 1, Timezone: "Nowhere/Land"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env, store := newEnv(t)

			env.ExecuteWorkflow(BillWorkflow, tt.input)

			require.Equal(t, ErrTypeInvalidRequest, appErrType(t, env.GetWorkflowError()))
			require.Empty(t, store.opened)
			require.Empty(t, store.invoices)
		})
	}
}

func TestLineItemsRejectedWhileClosing(t *testing.T) {
	env, store := newEnv(t)
	var saved []billing.Invoice
	env.OnActivity("SaveInvoice", mock.Anything, mock.Anything).
		Run(func(args mock.Arguments) { saved = append(saved, args.Get(1).(billing.Invoice)) }).
		After(time.Hour).Return(nil)
	sendCloseBill(env, time.Minute, billOneID)
	closing := sendAddLineItem(env, 30*time.Minute, AddLineItemUpdate{Request: usdRequest})
	closed := sendAddLineItem(env, 30*time.Minute, AddLineItemUpdate{BillID: billOneID, Request: gelRequest})
	sendCloseBill(env, 40*time.Minute, billOneID)

	env.ExecuteWorkflow(BillWorkflow, testInput)

	require.True(t, closing.rejected)
	require.Equal(t, ErrTypeBillClosing, appErrType(t, closing.err))
	require.True(t, closed.rejected)
	require.Equal(t, ErrTypeBillClosed, appErrType(t, closed.err))
	require.Len(t, saved, 1)
	require.Empty(t, saved[0].LineItems)
	require.Empty(t, store.invoices, "the mocked SaveInvoice replaces the fake store")
	require.Equal(t, 2, continuedInput(t, env).Sequence)
}

func TestPeriodElapsedDuringActivityClosesAtOnce(t *testing.T) {
	env, store := newEnv(t)
	env.OnActivity("RecordBillOpened", mock.Anything, mock.Anything).After(40 * 24 * time.Hour).Return(nil)
	sendAddLineItem(env, time.Hour, AddLineItemUpdate{Request: usdRequest})

	env.ExecuteWorkflow(BillWorkflow, testInput)

	require.Len(t, store.invoices, 1)
	inv := store.invoices[0]
	require.Equal(t, testStart.Add(40*24*time.Hour), inv.ClosedAt)
	require.Len(t, inv.LineItems, 1)
	require.Equal(t, money.Totals{money.USD: 1_500_000}, inv.Totals)
}
