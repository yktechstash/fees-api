package billing

import (
	"context"
	"errors"
	"math"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/testsuite"

	"encore.app/money"
)

// fakeStore is an in-memory Store.
type fakeStore struct {
	mu           sync.Mutex
	opened       []BillRecord
	txOwner      map[string]string // transaction ID -> bill ID
	invoices     []Invoice
	saveFailures int // SaveInvoice fails this many times first
}

func newFakeStore() *fakeStore { return &fakeStore{txOwner: map[string]string{}} }

func (s *fakeStore) RecordBillOpened(_ context.Context, b BillRecord) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.opened = append(s.opened, b)
	return nil
}

func (s *fakeStore) ReserveTransaction(_ context.Context, tx, billID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if owner, ok := s.txOwner[tx]; ok && owner != billID {
		return ErrTransactionExists
	}
	s.txOwner[tx] = billID
	return nil
}

func (s *fakeStore) SaveInvoice(_ context.Context, inv Invoice) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.saveFailures > 0 {
		s.saveFailures--
		return errors.New("postgres not available")
	}
	s.invoices = append(s.invoices, inv)
	return nil
}

var start = time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)

const (
	tx1 = "11111111-1111-4111-8111-111111111111"
	tx2 = "22222222-2222-4222-8222-222222222222"
	tx3 = "33333333-3333-4333-8333-333333333333"
	tx4 = "44444444-4444-4444-8444-444444444444"
)

func input() WorkflowInput {
	return WorkflowInput{BillID: "b1", CustomerID: "c1", PeriodStart: "2026-12-01", PeriodEnd: "2026-12-31"}
}

func newEnv(t *testing.T) (*testsuite.TestWorkflowEnvironment, *fakeStore) {
	t.Helper()
	var suite testsuite.WorkflowTestSuite
	env := suite.NewTestWorkflowEnvironment()
	env.SetStartTime(start)
	store := newFakeStore()
	env.RegisterWorkflow(BillWorkflow)
	env.RegisterActivity(&Activities{Store: store})
	return env, store
}

type result struct {
	item     LineItem
	rejected error // validator rejection
	failed   error // handler error
	done     bool
}

func update(env *testsuite.TestWorkflowEnvironment, req AddLineItemRequest, out *result) {
	env.UpdateWorkflow(UpdateAddLineItem, req.IdempotencyKey, &testsuite.TestUpdateCallback{
		OnAccept: func() {},
		OnReject: func(err error) { out.rejected = err; out.done = true },
		OnComplete: func(v interface{}, err error) {
			out.failed, out.done = err, true
			if li, ok := v.(LineItem); ok {
				out.item = li
			}
		},
	}, req)
}

func at(env *testsuite.TestWorkflowEnvironment, d time.Duration, f func()) {
	env.RegisterDelayedCallback(f, d)
}

func charge(key, tx string, amt money.Micros, c money.Currency) AddLineItemRequest {
	return AddLineItemRequest{IdempotencyKey: key, TransactionID: tx, TransactionType: Charge, AmountMicros: amt, Currency: c, Description: "wire fee"}
}

func refund(key, tx, of string, amt money.Micros, c money.Currency) AddLineItemRequest {
	return AddLineItemRequest{IdempotencyKey: key, TransactionID: tx, TransactionType: Refund, AmountMicros: amt, Currency: c, Description: "refund", RefundedTransactionID: of}
}

func errType(err error) string {
	var appErr *temporal.ApplicationError
	if errors.As(err, &appErr) {
		return appErr.Type()
	}
	return ""
}

func invoiceOf(t *testing.T, env *testsuite.TestWorkflowEnvironment) Invoice {
	t.Helper()
	require.True(t, env.IsWorkflowCompleted())
	require.NoError(t, env.GetWorkflowError())
	var inv Invoice
	require.NoError(t, env.GetWorkflowResult(&inv))
	return inv
}

// R5, R13: charges and refunds in two currencies; the timer closes the Bill
// at 00:00 UTC after period_end; a total can be negative.
func TestMultiCurrencyTotalsAndPeriodEndClose(t *testing.T) {
	env, store := newEnv(t)
	var r1, r2, r3, r4 result
	at(env, time.Hour, func() { update(env, charge("k1", tx1, 1_500_000, money.USD), &r1) })
	at(env, 2*time.Hour, func() { update(env, charge("k2", tx2, 40_000_000, money.GEL), &r2) })
	at(env, 3*time.Hour, func() { update(env, refund("k3", tx3, tx1, 500_000, money.USD), &r3) })
	// A refund for a charge on an earlier Bill: the USD total goes negative.
	at(env, 4*time.Hour, func() { update(env, refund("k4", tx4, tx2, 3_000_000, money.USD), &r4) })
	var mid BillState
	at(env, 5*time.Hour, func() {
		v, err := env.QueryWorkflow(QueryGetBill)
		require.NoError(t, err)
		require.NoError(t, v.Get(&mid))
	})

	env.ExecuteWorkflow(BillWorkflow, input())
	inv := invoiceOf(t, env)

	for _, r := range []result{r1, r2, r3, r4} {
		require.NoError(t, r.rejected)
		require.NoError(t, r.failed)
	}
	want := []Total{{money.GEL, 40_000_000}, {money.USD, -2_000_000}}
	require.Equal(t, StatusOpen, mid.Status)
	require.Equal(t, want, mid.Totals)
	require.Len(t, mid.LineItems, 4)

	require.Equal(t, want, inv.Totals)
	require.Len(t, inv.LineItems, 4)
	require.Equal(t, ClosePeriodEnded, inv.CloseReason)
	require.Equal(t, time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC), inv.ClosedAt)
	require.Equal(t, InvoiceID("b1"), inv.InvoiceID)
	require.Equal(t, tx1, inv.LineItems[2].RefundedTransactionID)

	require.Len(t, store.opened, 1)
	require.Len(t, store.invoices, 1)
}

// R6, R8: a close request ends the Bill early; a later Line Item is rejected.
func TestCloseRequestThenLateLineItem(t *testing.T) {
	env, store := newEnv(t)
	var r1, late result
	at(env, time.Minute, func() { update(env, charge("k1", tx1, 10, money.USD), &r1) })
	at(env, time.Hour, func() { env.SignalWorkflow(SignalCloseBill, nil) })
	// The Invoice save is slow, so the Bill is still CLOSING when this arrives.
	env.OnActivity((&Activities{}).SaveInvoice, mock.Anything, mock.Anything).After(time.Hour).Return(nil)
	at(env, 90*time.Minute, func() { update(env, charge("k2", tx2, 10, money.USD), &late) })
	var closing BillState
	at(env, 91*time.Minute, func() {
		v, err := env.QueryWorkflow(QueryGetBill)
		require.NoError(t, err)
		require.NoError(t, v.Get(&closing))
	})

	env.ExecuteWorkflow(BillWorkflow, input())
	inv := invoiceOf(t, env)

	require.Equal(t, CloseRequested, inv.CloseReason)
	require.Equal(t, start.Add(time.Hour), inv.ClosedAt)
	require.Len(t, inv.LineItems, 1)
	require.Equal(t, StatusClosing, closing.Status)
	require.Equal(t, ErrTypeBillNotOpen, errType(late.rejected))
	require.Empty(t, store.invoices) // the mock replaced the store's save
}

// R15: an update accepted before the close finishes and is on the Invoice.
func TestAcceptedUpdateFinishesBeforeInvoice(t *testing.T) {
	env, _ := newEnv(t)
	var r result
	env.OnActivity((&Activities{}).ReserveTransaction, mock.Anything, tx1, "b1").After(time.Hour).Return(nil)
	at(env, time.Minute, func() { update(env, charge("k1", tx1, 7, money.USD), &r) })
	at(env, 2*time.Minute, func() { env.SignalWorkflow(SignalCloseBill, nil) })

	env.ExecuteWorkflow(BillWorkflow, input())
	inv := invoiceOf(t, env)

	require.NoError(t, r.failed)
	require.Len(t, inv.LineItems, 1)
	require.Equal(t, []Total{{money.USD, 7}}, inv.Totals)
}

// R12: the same Idempotency Key gives the first result and adds nothing.
func TestIdempotencyKeyGivesFirstResult(t *testing.T) {
	env, _ := newEnv(t)
	var r1, r2 result
	at(env, time.Minute, func() { update(env, charge("k1", tx1, 99, money.USD), &r1) })
	// Same key, different body: still the first result.
	at(env, 2*time.Minute, func() { update(env, charge("k1", tx2, 5, money.GEL), &r2) })

	env.ExecuteWorkflow(BillWorkflow, input())
	inv := invoiceOf(t, env)

	require.NoError(t, r2.rejected)
	require.NoError(t, r2.failed)
	require.Equal(t, r1.item, r2.item)
	require.Len(t, inv.LineItems, 1)
}

// R11: a Transaction ID is on one Line Item only, on this Bill and on others.
func TestTransactionIDUsedOnce(t *testing.T) {
	env, store := newEnv(t)
	store.txOwner[tx2] = "other-bill"
	var sameBill, otherBill, upper result
	at(env, time.Minute, func() { update(env, charge("k1", tx1, 1, money.USD), &result{}) })
	at(env, 2*time.Minute, func() { update(env, charge("k2", tx1, 1, money.USD), &sameBill) })
	at(env, 3*time.Minute, func() { update(env, charge("k3", tx2, 1, money.USD), &otherBill) })
	// Upper case is the same UUID.
	at(env, 4*time.Minute, func() { update(env, charge("k4", txLetters, 1, money.USD), &result{}) })
	at(env, 5*time.Minute, func() { update(env, charge("k5", strings.ToUpper(txLetters), 1, money.USD), &upper) })

	env.ExecuteWorkflow(BillWorkflow, input())
	inv := invoiceOf(t, env)

	require.Equal(t, ErrTypeTransactionExists, errType(sameBill.rejected))
	require.Equal(t, ErrTypeTransactionExists, errType(otherBill.failed))
	require.Equal(t, ErrTypeTransactionExists, errType(upper.rejected))
	require.Len(t, inv.LineItems, 2)
	require.Equal(t, []Total{{money.USD, 2}}, inv.Totals)
}

const txLetters = "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee"

// R9, R10: the validator rejects a request with a bad shape.
func TestValidatorRejectsBadRequests(t *testing.T) {
	good := charge("k", tx1, 5, money.USD)
	cases := map[string]func(*AddLineItemRequest){
		"no key":                 func(r *AddLineItemRequest) { r.IdempotencyKey = " " },
		"tx not uuid":            func(r *AddLineItemRequest) { r.TransactionID = "abc" },
		"bad type":               func(r *AddLineItemRequest) { r.TransactionType = "DEBIT" },
		"zero amount":            func(r *AddLineItemRequest) { r.AmountMicros = 0 },
		"negative amount":        func(r *AddLineItemRequest) { r.AmountMicros = -1 },
		"bad currency":           func(r *AddLineItemRequest) { r.Currency = "EUR" },
		"empty description":      func(r *AddLineItemRequest) { r.Description = "  " },
		"charge with refund ref": func(r *AddLineItemRequest) { r.RefundedTransactionID = tx2 },
		"refund without ref":     func(r *AddLineItemRequest) { r.TransactionType = Refund },
		"refund of itself":       func(r *AddLineItemRequest) { r.TransactionType = Refund; r.RefundedTransactionID = tx1 },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			env, _ := newEnv(t)
			req := good
			mutate(&req)
			var r result
			at(env, time.Minute, func() { update(env, req, &r) })
			env.ExecuteWorkflow(BillWorkflow, input())
			inv := invoiceOf(t, env)
			require.Equal(t, ErrTypeInvalidArgument, errType(r.rejected))
			require.Empty(t, inv.LineItems)
		})
	}
}

// R14: a Line Item that takes a total out of the int64 range is rejected.
func TestOverflowRejected(t *testing.T) {
	env, _ := newEnv(t)
	var r1, r2 result
	at(env, time.Minute, func() { update(env, charge("k1", tx1, math.MaxInt64, money.USD), &r1) })
	at(env, 2*time.Minute, func() { update(env, charge("k2", tx2, 1, money.USD), &r2) })
	env.ExecuteWorkflow(BillWorkflow, input())
	inv := invoiceOf(t, env)
	require.NoError(t, r1.rejected)
	require.Equal(t, ErrTypeInvalidArgument, errType(r2.rejected))
	require.Equal(t, []Total{{money.USD, math.MaxInt64}}, inv.Totals)
}

// R17: the Invoice save retries until Postgres is back.
func TestSaveInvoiceRetries(t *testing.T) {
	env, store := newEnv(t)
	store.saveFailures = 3
	env.ExecuteWorkflow(BillWorkflow, input())
	inv := invoiceOf(t, env)
	require.Len(t, store.invoices, 1)
	require.Equal(t, inv.InvoiceID, store.invoices[0].InvoiceID)
	require.Empty(t, inv.Totals)
}

func TestIDsAreStable(t *testing.T) {
	require.Equal(t, NewBillID("c1", "k1"), NewBillID("c1", "k1"))
	require.NotEqual(t, NewBillID("c1", "k1"), NewBillID("c1", "k2"))
	require.NotEqual(t, NewBillID("a/b", "c"), NewBillID("a", "b/c"))
	require.NotEqual(t, InvoiceID("b1"), InvoiceID("b2"))
	require.Equal(t, "bill-b1", WorkflowID("b1"))
}

func TestParsePeriod(t *testing.T) {
	p, err := ParsePeriod("2026-12-01", "2026-12-31")
	require.NoError(t, err)
	require.Equal(t, time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC), p.CloseAt())

	_, err = ParsePeriod("2026-12-31", "2026-12-01")
	require.Error(t, err)
	_, err = ParsePeriod("2026-12", "2026-12-31")
	require.Error(t, err)
	_, err = ParsePeriod("2026-12-01", "2026-12-01T00:00:00Z")
	require.Error(t, err)

	one, err := ParsePeriod("2026-12-10", "2026-12-10")
	require.NoError(t, err)
	require.NoError(t, one.CheckNotEnded(time.Date(2026, 12, 10, 23, 59, 0, 0, time.UTC)))
	require.Error(t, one.CheckNotEnded(time.Date(2026, 12, 11, 0, 0, 0, 0, time.UTC)))
}
