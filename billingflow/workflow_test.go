package billingflow

import (
	"context"
	"errors"
	"fmt"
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
	// currentLineID is the ID of usdRequest's Line Item on the first Bill.
	currentLineID = billOneID + "-li-0001"
	// olderLine is a Line Item of a closed Bill that the Customer does not have on
	// the open Bill.
	olderLine   = billing.LineItem{ID: billing.BillID("cust-1", 0) + "-li-0001", BillID: billing.BillID("cust-1", 0), Category: billing.CategoryWireTransfer, Amount: 2_000_000, Currency: money.USD}
	olderTarget = billing.CreditTarget{CustomerID: "cust-1", LineItem: olderLine}
)

// fakeStore is an in-memory Store that records what the activities saved.
type fakeStore struct {
	opened     []billing.Bill
	invoices   []billing.Invoice
	targets    map[string]billing.CreditTarget // closed Bills' Line Items by ID
	lookups    int
	failures   int // lookups that fail with a transient error before succeeding
	offboarded []time.Time
}

func (s *fakeStore) RecordBillOpened(_ context.Context, b billing.Bill) error {
	s.opened = append(s.opened, b)
	return nil
}

func (s *fakeStore) SaveInvoice(_ context.Context, inv billing.Invoice) error {
	s.invoices = append(s.invoices, inv)
	return nil
}

func (s *fakeStore) LookupCreditTarget(_ context.Context, _, lineItemID string) (billing.CreditTarget, error) {
	s.lookups++
	if s.failures > 0 {
		s.failures--
		return billing.CreditTarget{}, errors.New("transient lookup failure")
	}
	t, ok := s.targets[lineItemID]
	if !ok {
		return billing.CreditTarget{}, fmt.Errorf("%w: %s", billing.ErrLineItemNotFound, lineItemID)
	}
	return t, nil
}

func (s *fakeStore) MarkOffboarded(_ context.Context, _ string, at time.Time) error {
	s.offboarded = append(s.offboarded, at)
	return nil
}

// updateOutcome is what the update callbacks reported for one update call.
type updateOutcome struct {
	li       billing.LineItem
	cr       billing.Credit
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

// sendUpdate sends the update name with arg to the running workflow after the given
// delay and records its outcome in out.
func sendUpdate(env *testsuite.TestWorkflowEnvironment, after time.Duration, name string, arg interface{}, out *updateOutcome) {
	env.RegisterDelayedCallback(func() {
		env.UpdateWorkflow(name, "", &testsuite.TestUpdateCallback{
			OnReject: func(err error) {
				out.err, out.rejected = err, true
			},
			OnComplete: func(v interface{}, err error) {
				out.err = err
				switch v := v.(type) {
				case billing.LineItem:
					out.li = v
				case billing.Credit:
					out.cr = v
				}
			},
		}, arg)
	}, after)
}

// sendAddLineItem sends an add-line-item update after the given delay and returns
// where its outcome is recorded.
func sendAddLineItem(env *testsuite.TestWorkflowEnvironment, after time.Duration, u AddLineItemUpdate) *updateOutcome {
	out := &updateOutcome{}
	sendUpdate(env, after, UpdateAddLineItem, u, out)
	return out
}

// sendAddCredit sends an add-credit update after the given delay and returns where
// its outcome is recorded.
func sendAddCredit(env *testsuite.TestWorkflowEnvironment, after time.Duration, u AddCreditUpdate) *updateOutcome {
	out := &updateOutcome{}
	sendUpdate(env, after, UpdateAddCredit, u, out)
	return out
}

// sendCloseBill sends a close-bill signal for billID after the given delay.
func sendCloseBill(env *testsuite.TestWorkflowEnvironment, after time.Duration, billID string) {
	env.RegisterDelayedCallback(func() {
		env.SignalWorkflow(SignalCloseBill, CloseBillSignal{BillID: billID})
	}, after)
}

// sendOffboard sends an offboard signal after the given delay.
func sendOffboard(env *testsuite.TestWorkflowEnvironment, after time.Duration) {
	env.RegisterDelayedCallback(func() {
		env.SignalWorkflow(SignalOffboard, OffboardSignal{})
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

// creditRequest returns a valid REFUND request against lineItemID for amount.
func creditRequest(key, lineItemID string, amount money.Micros) billing.CreditRequest {
	return billing.CreditRequest{IdempotencyKey: key, LineItemID: lineItemID, Amount: amount, Reason: billing.CreditRefund}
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

func TestAddCreditRules(t *testing.T) {
	tests := []struct {
		name        string
		lineItemID  string
		amount      money.Micros
		wantType    string
		wantLookups int
	}{
		{"line item on current bill", currentLineID, 500_000, "", 0},
		{"line item on older invoice", olderLine.ID, 2_000_000, "", 1},
		{"unknown line item", "cust-1-9-li-0001", 1, ErrTypeLineItemNotFound, 1},
		{"credit exceeds line item", currentLineID, 2_000_000, ErrTypeCreditExceedsLineItem, 0},
		{"invalid request", currentLineID, 0, ErrTypeInvalidRequest, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env, store := newEnv(t)
			store.targets = map[string]billing.CreditTarget{olderLine.ID: olderTarget}
			sendAddLineItem(env, time.Minute, AddLineItemUpdate{Request: usdRequest})
			out := sendAddCredit(env, 2*time.Minute, AddCreditUpdate{Request: creditRequest("cr-1", tt.lineItemID, tt.amount)})

			env.ExecuteWorkflow(BillWorkflow, testInput)

			if tt.wantType == "" {
				require.NoError(t, out.err)
				require.Equal(t, billOneID+"-cr-0001", out.cr.ID)
				// The Bill holds the 1_500_000 Line Item less the Credit.
				require.Equal(t, money.Totals{money.USD: usdRequest.Amount - tt.amount}, store.invoices[0].Totals)
			} else {
				require.Equal(t, tt.wantType, appErrType(t, out.err))
			}
			require.Len(t, store.invoices, 1)
			require.Equal(t, tt.wantLookups, store.lookups)
		})
	}
}

func TestAddCreditIdempotency(t *testing.T) {
	env, store := newEnv(t)
	store.targets = map[string]billing.CreditTarget{olderLine.ID: olderTarget}
	sendAddLineItem(env, time.Minute, AddLineItemUpdate{Request: usdRequest})
	first := sendAddCredit(env, 2*time.Minute, AddCreditUpdate{Request: creditRequest("cr-1", olderLine.ID, 2_000_000)})
	replay := sendAddCredit(env, 3*time.Minute, AddCreditUpdate{Request: creditRequest("cr-1", olderLine.ID, 2_000_000)})
	conflict := sendAddCredit(env, 4*time.Minute, AddCreditUpdate{Request: creditRequest("cr-1", olderLine.ID, 1_000_000)})

	env.ExecuteWorkflow(BillWorkflow, testInput)

	require.NoError(t, first.err)
	require.NoError(t, replay.err)
	require.Equal(t, first.cr.ID, replay.cr.ID, "replayed request returns the same Credit")
	require.Equal(t, ErrTypeIdempotencyConflict, appErrType(t, conflict.err))
	require.Equal(t, 1, store.lookups, "a key already on the bill is not looked up again")
	require.Len(t, store.invoices[0].Credits, 1)
}

func TestCreditAcceptedBeforeCloseIsInvoiced(t *testing.T) {
	env, store := newEnv(t)
	// The lookup is still running when the close-bill arrives.
	env.OnActivity("LookupCreditTarget", mock.Anything, mock.Anything, mock.Anything).
		After(time.Hour).Return(olderTarget, nil)
	sendAddLineItem(env, time.Minute, AddLineItemUpdate{Request: usdRequest})
	accepted := sendAddCredit(env, 2*time.Minute, AddCreditUpdate{Request: creditRequest("cr-1", olderLine.ID, 2_000_000)})
	sendCloseBill(env, 30*time.Minute, billOneID)
	late := sendAddCredit(env, 40*time.Minute, AddCreditUpdate{Request: creditRequest("cr-2", olderLine.ID, 1)})

	env.ExecuteWorkflow(BillWorkflow, testInput)

	require.NoError(t, accepted.err)
	require.True(t, late.rejected)
	require.Equal(t, ErrTypeBillClosing, appErrType(t, late.err))
	require.Len(t, store.invoices, 1)
	inv := store.invoices[0]
	require.Equal(t, testStart.Add(62*time.Minute), inv.ClosedAt, "the Bill closes once the credit finishes")
	require.Len(t, inv.Credits, 1)
	require.Equal(t, money.Totals{money.USD: -500_000}, inv.Totals)
}

func TestOffboard(t *testing.T) {
	tests := []struct {
		name string
		at   time.Time
	}{
		{"during the period", testStart.Add(48 * time.Hour)},
		{"at the month-end instant", monthEnd},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env, store := newEnv(t)
			sendAddLineItem(env, time.Minute, AddLineItemUpdate{Request: usdRequest})
			sendOffboard(env, tt.at.Sub(testStart))

			env.ExecuteWorkflow(BillWorkflow, testInput)

			require.NoError(t, env.GetWorkflowError())
			var inv billing.Invoice
			require.NoError(t, env.GetWorkflowResult(&inv))
			require.Equal(t, billOneID, inv.BillID)
			require.Equal(t, tt.at, inv.ClosedAt)
			require.Len(t, store.invoices, 1)
			require.Equal(t, []time.Time{tt.at}, store.offboarded)
		})
	}
}

func TestOffboardDuringSaveInvoiceIsDrained(t *testing.T) {
	env, store := newEnv(t)
	env.OnActivity("SaveInvoice", mock.Anything, mock.Anything).After(time.Hour).Return(nil)
	sendCloseBill(env, time.Minute, billOneID)
	sendOffboard(env, 30*time.Minute)

	env.ExecuteWorkflow(BillWorkflow, testInput)

	require.NoError(t, env.GetWorkflowError())
	require.Equal(t, []time.Time{testStart.Add(time.Minute)}, store.offboarded)
}

func TestConcurrentCredits(t *testing.T) {
	// Every credit is in flight against the same older Line Item at once.
	tests := []struct {
		name        string
		reqs        []billing.CreditRequest
		wantSuccess int
		wantErrType string
	}{
		{
			name:        "different keys, only one fits",
			reqs:        []billing.CreditRequest{creditRequest("cr-a", olderLine.ID, 1_000_000), creditRequest("cr-b", olderLine.ID, 1_000_000)},
			wantSuccess: 1,
			wantErrType: ErrTypeCreditExceedsLineItem,
		},
		{
			name: "same key, identical and different",
			reqs: []billing.CreditRequest{
				creditRequest("cr-1", olderLine.ID, 1_000_000),
				creditRequest("cr-1", olderLine.ID, 1_000_000),
				creditRequest("cr-1", olderLine.ID, 500_000),
			},
			wantSuccess: 2,
			wantErrType: ErrTypeIdempotencyConflict,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env, store := newEnv(t)
			target := olderTarget
			target.LineItem.Amount = 1_000_000
			env.OnActivity("LookupCreditTarget", mock.Anything, mock.Anything, mock.Anything).
				After(time.Hour).Return(target, nil)
			var outs []*updateOutcome
			// One second apart, so the lookups finish in send order and the first
			// request to finish sets the payload its key must match.
			for i, req := range tt.reqs {
				outs = append(outs, sendAddCredit(env, time.Minute+time.Duration(i)*time.Second, AddCreditUpdate{Request: req}))
			}

			env.ExecuteWorkflow(BillWorkflow, testInput)

			var ids []string
			var errs int
			for _, out := range outs {
				if out.err == nil {
					ids = append(ids, out.cr.ID)
					continue
				}
				errs++
				require.Equal(t, tt.wantErrType, appErrType(t, out.err))
			}
			require.Len(t, ids, tt.wantSuccess)
			require.Len(t, outs, tt.wantSuccess+errs)
			for _, id := range ids {
				require.Equal(t, ids[0], id, "identical requests share one Credit")
			}
			require.Len(t, store.invoices[0].Credits, 1)
		})
	}
}

func TestAddCreditRetriesTransientLookupError(t *testing.T) {
	env, store := newEnv(t)
	store.targets = map[string]billing.CreditTarget{olderLine.ID: olderTarget}
	store.failures = 2
	out := sendAddCredit(env, time.Minute, AddCreditUpdate{Request: creditRequest("cr-1", olderLine.ID, 1_000_000)})

	env.ExecuteWorkflow(BillWorkflow, testInput)

	require.NoError(t, out.err)
	require.Equal(t, 3, store.lookups, "two transient failures are retried until the lookup succeeds")
	require.Len(t, store.invoices[0].Credits, 1)
}
