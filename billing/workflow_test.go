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
	"go.temporal.io/sdk/client"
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
	openFailures int // RecordBillOpened fails this many times first
	nextFailures int // OpenNextBill fails this many times first
	nextBills    []BillRecord
	nextFrom     []string // previous bill ID of each OpenNextBill
	events       []string // "opened", "invoice" and "next", in the order they happened
}

func (s *fakeStore) OpenNextBill(_ context.Context, previousBillID string, next BillRecord) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.nextFailures > 0 {
		s.nextFailures--
		return errors.New("postgres not available")
	}
	s.nextBills = append(s.nextBills, next)
	s.nextFrom = append(s.nextFrom, previousBillID)
	s.events = append(s.events, "next")
	return nil
}

// fakeStarter records the workflows that OpenNextBill starts.
type fakeStarter struct {
	mu      sync.Mutex
	started []WorkflowInput
}

func (f *fakeStarter) StartBill(_ context.Context, in WorkflowInput) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.started = append(f.started, in)
	return nil
}

func newFakeStore() *fakeStore { return &fakeStore{txOwner: map[string]string{}} }

func (s *fakeStore) RecordBillOpened(_ context.Context, b BillRecord) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.openFailures > 0 {
		s.openFailures--
		return errors.New("postgres not available")
	}
	s.opened = append(s.opened, b)
	s.events = append(s.events, "opened")
	return nil
}

func (s *fakeStore) openedCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.opened)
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
	s.events = append(s.events, "invoice")
	return nil
}

var start = time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)

const (
	b1  = "b1b1b1b1-0000-4000-8000-000000000001"
	tx1 = "11111111-1111-4111-8111-111111111111"
	tx2 = "22222222-2222-4222-8222-222222222222"
	tx3 = "33333333-3333-4333-8333-333333333333"
	tx4 = "44444444-4444-4444-8444-444444444444"
)

func input() WorkflowInput {
	return WorkflowInput{BillID: b1, CustomerID: "c1", PeriodStart: "2026-12-01", PeriodEnd: "2026-12-31"}
}

func newEnv(t *testing.T) (*testsuite.TestWorkflowEnvironment, *fakeStore) {
	t.Helper()
	var suite testsuite.WorkflowTestSuite
	env := suite.NewTestWorkflowEnvironment()
	env.SetStartTime(start)
	env.SetStartWorkflowOptions(client.StartWorkflowOptions{ID: WorkflowID(input().BillID)})
	store := newFakeStore()
	env.RegisterWorkflow(BillWorkflow)
	env.RegisterActivity(&Activities{Store: store, Starter: &fakeStarter{}})
	return env, store
}

// newRecurringEnv is newEnv with access to the starter.
func newRecurringEnv(t *testing.T) (*testsuite.TestWorkflowEnvironment, *fakeStore, *fakeStarter) {
	t.Helper()
	return newRecurringEnvFor(t, input().BillID)
}

// newRecurringEnvFor runs the workflow with the given Bill ID as its ID.
func newRecurringEnvFor(t *testing.T, billID string) (*testsuite.TestWorkflowEnvironment, *fakeStore, *fakeStarter) {
	t.Helper()
	var suite testsuite.WorkflowTestSuite
	env := suite.NewTestWorkflowEnvironment()
	env.SetStartTime(start)
	env.SetStartWorkflowOptions(client.StartWorkflowOptions{ID: WorkflowID(billID)})
	store, starter := newFakeStore(), &fakeStarter{}
	env.RegisterWorkflow(BillWorkflow)
	env.RegisterActivity(&Activities{Store: store, Starter: starter})
	return env, store, starter
}

func recurringInput() WorkflowInput {
	in := input() // 2026-12-01 to 2026-12-31
	in.IsRecurring, in.CycleDay = true, 1
	return in
}

type result struct {
	item     LineItem
	rejected error // validator rejection
	failed   error // handler error
	done     bool
}

// update sends the update with the Idempotency Key as the update ID, as the
// API does.
func update(env *testsuite.TestWorkflowEnvironment, req AddLineItemRequest, out *result) {
	updateWithID(env, req.IdempotencyKey, req, out)
}

// updateWithID sends the update with a chosen update ID. The test environment
// gives the cached result for an update ID that it knows, before the
// validator runs, so a retry with a new update ID is what reaches the
// workflow's own idempotency code (R25).
func updateWithID(env *testsuite.TestWorkflowEnvironment, updateID string, req AddLineItemRequest, out *result) {
	env.UpdateWorkflow(UpdateAddLineItem, updateID, &testsuite.TestUpdateCallback{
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

// requireAdded asserts that each update ran and added its Line Item.
func requireAdded(t *testing.T, rs ...*result) {
	t.Helper()
	for i, r := range rs {
		require.True(t, r.done, "update %d did not finish", i)
		require.NoError(t, r.rejected, "update %d", i)
		require.NoError(t, r.failed, "update %d", i)
	}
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

	requireAdded(t, &r1, &r2, &r3, &r4)
	want := []Total{{money.GEL, 40_000_000}, {money.USD, -2_000_000}}
	require.Equal(t, StatusOpen, mid.Status)
	require.Equal(t, want, mid.Totals)
	require.Len(t, mid.LineItems, 4)

	require.Equal(t, want, inv.Totals)
	require.Len(t, inv.LineItems, 4)
	require.Equal(t, ClosePeriodEnded, inv.CloseReason)
	require.Equal(t, time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC), inv.ClosedAt)
	require.Equal(t, InvoiceID(b1), inv.InvoiceID)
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
	requireAdded(t, &r1)
	require.Len(t, inv.LineItems, 1)
	require.Equal(t, StatusClosing, closing.Status)
	require.True(t, late.done)
	require.Equal(t, ErrTypeBillNotOpen, errType(late.rejected))
	require.Empty(t, store.invoices) // the mock replaced the store's save
}

// R15: an update accepted before the close finishes and is on the Invoice.
func TestAcceptedUpdateFinishesBeforeInvoice(t *testing.T) {
	env, _ := newEnv(t)
	var r result
	env.OnActivity((&Activities{}).ReserveTransaction, mock.Anything, tx1, b1).After(time.Hour).Return(nil)
	at(env, time.Minute, func() { update(env, charge("k1", tx1, 7, money.USD), &r) })
	at(env, 2*time.Minute, func() { env.SignalWorkflow(SignalCloseBill, nil) })

	env.ExecuteWorkflow(BillWorkflow, input())
	inv := invoiceOf(t, env)

	requireAdded(t, &r)
	require.Len(t, inv.LineItems, 1)
	require.Equal(t, []Total{{money.USD, 7}}, inv.Totals)
}

// R12, R23, R25: a retry with the same Idempotency Key gives the first Line
// Item and adds nothing, while the Bill is OPEN and while it is CLOSING. Each
// retry has a new update ID, so the workflow's own check runs (the test
// environment would answer a known update ID from its cache). The Invoice
// keeps the key of each Line Item.
func TestIdempotencyKeyGivesFirstResult(t *testing.T) {
	env, _ := newEnv(t)
	first := charge("k1", tx1, 99, money.USD)
	var r1, openSame, openDiff, closing, late result
	at(env, time.Minute, func() { update(env, first, &r1) })
	// OPEN: the same body, and a different body. The workflow gives the first
	// Line Item for both; the API compares the body (R12).
	at(env, 2*time.Minute, func() { updateWithID(env, "k1-retry-1", first, &openSame) })
	at(env, 3*time.Minute, func() { updateWithID(env, "k1-retry-2", charge("k1", tx2, 5, money.GEL), &openDiff) })
	at(env, time.Hour, func() { env.SignalWorkflow(SignalCloseBill, nil) })
	// The Invoice save is slow, so the Bill is CLOSING at 90 min.
	env.OnActivity((&Activities{}).SaveInvoice, mock.Anything, mock.Anything).After(time.Hour).Return(nil)
	at(env, 90*time.Minute, func() { updateWithID(env, "k1-retry-3", first, &closing) })
	// A new key in CLOSING is still rejected: the key check does not open the Bill.
	at(env, 91*time.Minute, func() { update(env, charge("k2", tx2, 5, money.USD), &late) })

	env.ExecuteWorkflow(BillWorkflow, input())
	inv := invoiceOf(t, env)

	requireAdded(t, &r1, &openSame, &openDiff, &closing)
	require.Equal(t, "k1", r1.item.IdempotencyKey)
	for _, r := range []result{openSame, openDiff, closing} {
		require.Equal(t, r1.item, r.item)
	}
	require.True(t, late.done)
	require.Equal(t, ErrTypeBillNotOpen, errType(late.rejected))

	require.Len(t, inv.LineItems, 1)
	require.Equal(t, r1.item, inv.LineItems[0])
	require.Equal(t, "k1", inv.LineItems[0].IdempotencyKey)
	require.Equal(t, []Total{{money.USD, 99}}, inv.Totals)
}

// R26: accepted updates run one at a time, and the handler examines the
// Transaction ID and the totals again. ReserveTransaction is slow, so both
// updates pass the validator before the first one adds its Line Item.
func TestConcurrentUpdatesRunOneAtATime(t *testing.T) {
	t.Run("same transaction ID", func(t *testing.T) {
		env, _ := newEnv(t)
		env.OnActivity((&Activities{}).ReserveTransaction, mock.Anything, mock.Anything, mock.Anything).After(time.Minute).Return(nil)
		var a, b result
		at(env, time.Minute, func() {
			update(env, charge("k1", tx1, 10, money.USD), &a)
			update(env, charge("k2", tx1, 20, money.USD), &b)
		})

		env.ExecuteWorkflow(BillWorkflow, input())
		inv := invoiceOf(t, env)

		ok, bad := oneAdded(t, &a, &b)
		require.Equal(t, ErrTypeTransactionExists, errType(bad.failed))
		require.Len(t, inv.LineItems, 1)
		require.Equal(t, ok.item, inv.LineItems[0])
		require.Equal(t, []Total{{money.USD, ok.item.AmountMicros}}, inv.Totals)
		env.AssertNumberOfCalls(t, "ReserveTransaction", 1)
	})
	t.Run("sum overflows", func(t *testing.T) {
		env, _ := newEnv(t)
		env.OnActivity((&Activities{}).ReserveTransaction, mock.Anything, mock.Anything, mock.Anything).After(time.Minute).Return(nil)
		half := money.Micros(math.MaxInt64/2 + 1)
		var a, b result
		at(env, time.Minute, func() {
			update(env, charge("k1", tx1, half, money.USD), &a)
			update(env, charge("k2", tx2, half, money.USD), &b)
		})

		env.ExecuteWorkflow(BillWorkflow, input())
		inv := invoiceOf(t, env)

		ok, bad := oneAdded(t, &a, &b)
		require.Equal(t, ErrTypeInvalidArgument, errType(bad.failed))
		require.Len(t, inv.LineItems, 1)
		require.Equal(t, ok.item, inv.LineItems[0])
		require.Equal(t, []Total{{money.USD, half}}, inv.Totals)
		// The handler examines the totals again before the reservation, so the
		// failed update does not leave its Transaction ID reserved in Postgres.
		env.AssertNumberOfCalls(t, "ReserveTransaction", 1)
	})
}

// oneAdded asserts that both updates passed the validator, that exactly one
// added its Line Item and that the other failed in the handler. It returns
// them in that order.
func oneAdded(t *testing.T, a, b *result) (ok, bad *result) {
	t.Helper()
	require.True(t, a.done)
	require.True(t, b.done)
	require.NoError(t, a.rejected)
	require.NoError(t, b.rejected)
	switch {
	case a.failed == nil && b.failed != nil:
		return a, b
	case b.failed == nil && a.failed != nil:
		return b, a
	}
	t.Fatalf("want exactly one update to fail in the handler; got %v and %v", a.failed, b.failed)
	return nil, nil
}

// R5, R6, R8, R17: the Bill closes at once on a close signal, also while
// RecordBillOpened still retries. The Invoice is saved only after the index
// row is written.
func TestCloseDoesNotWaitForRecordBillOpened(t *testing.T) {
	env, store := newEnv(t)
	// The retry interval goes 1 s, 2 s, 4 s, ... up to 1 min, so 8 failures
	// last about 3 min. (The test environment stops a retry with no attempt
	// limit after 10 attempts.)
	store.openFailures = 8
	var early, late result
	var closing BillState
	var openedAtClose int
	at(env, 30*time.Second, func() { update(env, charge("k1", tx1, 10, money.USD), &early) })
	at(env, time.Minute, func() { env.SignalWorkflow(SignalCloseBill, nil) })
	at(env, 2*time.Minute, func() {
		update(env, charge("k2", tx2, 10, money.USD), &late)
		v, err := env.QueryWorkflow(QueryGetBill)
		require.NoError(t, err)
		require.NoError(t, v.Get(&closing))
		openedAtClose = store.openedCount()
	})

	env.ExecuteWorkflow(BillWorkflow, input())
	inv := invoiceOf(t, env)

	require.Equal(t, 0, openedAtClose, "RecordBillOpened must still be retrying at 2 min")
	require.Equal(t, StatusClosing, closing.Status)
	require.Equal(t, CloseRequested, closing.CloseReason)
	requireAdded(t, &early)
	require.True(t, late.done)
	require.Equal(t, ErrTypeBillNotOpen, errType(late.rejected))

	require.Equal(t, CloseRequested, inv.CloseReason)
	// The Invoice is made after the index row is written, about 3 min in.
	require.True(t, inv.ClosedAt.After(start.Add(2*time.Minute)), inv.ClosedAt)
	require.Len(t, inv.LineItems, 1)
	require.Equal(t, []string{"opened", "invoice"}, store.events)
	require.Zero(t, store.openFailures)
}

// R9: an ID that is not valid UTF-8 is rejected. JSON cannot carry such an
// ID (the decoder puts U+FFFD in its place), so this calls Validate directly.
func TestValidateRejectsInvalidUTF8(t *testing.T) {
	req := charge("k", "a\xffb", 1, money.USD)
	require.Error(t, req.Validate())
	req = refund("k", tx1, "a\xffb", 1, money.USD)
	require.Error(t, req.Validate())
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

	require.True(t, sameBill.done && otherBill.done && upper.done)
	require.Equal(t, ErrTypeTransactionExists, errType(sameBill.rejected))
	require.Equal(t, ErrTypeTransactionExists, errType(otherBill.failed))
	require.Equal(t, ErrTypeTransactionExists, errType(upper.rejected))
	require.Len(t, inv.LineItems, 2)
	require.Equal(t, []Total{{money.USD, 2}}, inv.Totals)
}

const txLetters = "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee"

// R9, R11: a Transaction ID need not be a UUID. Any other ID is kept as sent
// and compared byte for byte, so a change of case is a different ID. Only the
// 36-character UUID form is lower-cased; a braced UUID is kept as sent. The
// longest allowed ID, also in multi-byte UTF-8, is accepted.
func TestTransactionIDNotUUID(t *testing.T) {
	env, store := newEnv(t)
	long := strings.Repeat("x", MaxTransactionIDLen)
	braced := "{" + strings.ToUpper(txLetters) + "}"
	var a, dup, other, max, ref, br, utf result
	at(env, 6*time.Minute, func() { update(env, charge("k6", braced, 1, money.USD), &br) })
	at(env, 7*time.Minute, func() { update(env, charge("k7", "zahlung-ü-€", 1, money.USD), &utf) })
	at(env, time.Minute, func() { update(env, charge("k1", "Pay-42", 1, money.USD), &a) })
	at(env, 2*time.Minute, func() { update(env, charge("k2", "Pay-42", 1, money.USD), &dup) })
	at(env, 3*time.Minute, func() { update(env, charge("k3", "pay-42", 1, money.USD), &other) })
	at(env, 4*time.Minute, func() { update(env, charge("k4", long, 1, money.USD), &max) })
	at(env, 5*time.Minute, func() { update(env, refund("k5", "rf-1", "Pay-42", 1, money.USD), &ref) })

	env.ExecuteWorkflow(BillWorkflow, input())
	inv := invoiceOf(t, env)

	requireAdded(t, &a)
	require.True(t, dup.done)
	require.Equal(t, ErrTypeTransactionExists, errType(dup.rejected))
	requireAdded(t, &other)
	requireAdded(t, &max)
	requireAdded(t, &ref, &br, &utf)
	require.Len(t, inv.LineItems, 6)
	ids := make([]string, len(inv.LineItems))
	for i, li := range inv.LineItems {
		ids[i] = li.TransactionID
	}
	require.Equal(t, []string{"Pay-42", "pay-42", long, "rf-1", braced, "zahlung-ü-€"}, ids)
	require.Equal(t, "Pay-42", inv.LineItems[3].RefundedTransactionID)
	require.Contains(t, store.txOwner, "Pay-42")
	require.Contains(t, store.txOwner, "pay-42")
}

// R9, R10: the validator rejects a request with a bad shape.
func TestValidatorRejectsBadRequests(t *testing.T) {
	good := charge("k", tx1, 5, money.USD)
	cases := map[string]func(*AddLineItemRequest){
		"no key":                 func(r *AddLineItemRequest) { r.IdempotencyKey = " " },
		"tx empty":               func(r *AddLineItemRequest) { r.TransactionID = "" },
		"tx leading space":       func(r *AddLineItemRequest) { r.TransactionID = " tx-1" },
		"tx trailing space":      func(r *AddLineItemRequest) { r.TransactionID = "tx-1\t" },
		"tx too long":            func(r *AddLineItemRequest) { r.TransactionID = strings.Repeat("x", MaxTransactionIDLen+1) },
		"tx NUL":                 func(r *AddLineItemRequest) { r.TransactionID = "a\x00b" },
		"tx control char":        func(r *AddLineItemRequest) { r.TransactionID = "a\nb" },
		"bad type":               func(r *AddLineItemRequest) { r.TransactionType = "DEBIT" },
		"zero amount":            func(r *AddLineItemRequest) { r.AmountMicros = 0 },
		"negative amount":        func(r *AddLineItemRequest) { r.AmountMicros = -1 },
		"bad currency":           func(r *AddLineItemRequest) { r.Currency = "EUR" },
		"empty description":      func(r *AddLineItemRequest) { r.Description = "  " },
		"charge with refund ref": func(r *AddLineItemRequest) { r.RefundedTransactionID = tx2 },
		"refund without ref":     func(r *AddLineItemRequest) { r.TransactionType = Refund },
		"refund ref space":       func(r *AddLineItemRequest) { r.TransactionType = Refund; r.RefundedTransactionID = " " },
		"refund ref NUL":         func(r *AddLineItemRequest) { r.TransactionType = Refund; r.RefundedTransactionID = "a\x00b" },
		"refund ref control":     func(r *AddLineItemRequest) { r.TransactionType = Refund; r.RefundedTransactionID = "a\u0085b" },
		"refund ref too long": func(r *AddLineItemRequest) {
			r.TransactionType = Refund
			r.RefundedTransactionID = strings.Repeat("x", MaxTransactionIDLen+1)
		},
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
			require.True(t, r.done)
			require.Equal(t, ErrTypeInvalidArgument, errType(r.rejected))
			require.Empty(t, inv.LineItems)
		})
	}
}

// R14: a Line Item that takes a total above or below the int64 range is
// rejected. A total can reach each limit exactly.
func TestOverflowRejected(t *testing.T) {
	t.Run("above", func(t *testing.T) {
		env, _ := newEnv(t)
		var r1, r2 result
		at(env, time.Minute, func() { update(env, charge("k1", tx1, math.MaxInt64, money.USD), &r1) })
		at(env, 2*time.Minute, func() { update(env, charge("k2", tx2, 1, money.USD), &r2) })
		env.ExecuteWorkflow(BillWorkflow, input())
		inv := invoiceOf(t, env)
		requireAdded(t, &r1)
		require.True(t, r2.done)
		require.Equal(t, ErrTypeInvalidArgument, errType(r2.rejected))
		require.Equal(t, []Total{{money.USD, math.MaxInt64}}, inv.Totals)
	})
	t.Run("below", func(t *testing.T) {
		env, _ := newEnv(t)
		var r1, r2, r3 result
		at(env, time.Minute, func() { update(env, refund("k1", tx1, tx4, math.MaxInt64, money.GEL), &r1) })
		at(env, 2*time.Minute, func() { update(env, refund("k2", tx2, tx4, 1, money.GEL), &r2) })
		at(env, 3*time.Minute, func() { update(env, refund("k3", tx3, tx4, 1, money.GEL), &r3) })
		env.ExecuteWorkflow(BillWorkflow, input())
		inv := invoiceOf(t, env)
		requireAdded(t, &r1, &r2)
		require.True(t, r3.done)
		require.Equal(t, ErrTypeInvalidArgument, errType(r3.rejected))
		require.Equal(t, []Total{{money.GEL, math.MinInt64}}, inv.Totals)
		require.Len(t, inv.LineItems, 2)
	})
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

// R4: the workflow fails at once on a period that is not valid.
func TestBadPeriodFailsWorkflow(t *testing.T) {
	env, store := newEnv(t)
	in := input()
	in.PeriodEnd = "2026-11-30"
	env.ExecuteWorkflow(BillWorkflow, in)
	require.True(t, env.IsWorkflowCompleted())
	require.Equal(t, ErrTypeInvalidArgument, errType(env.GetWorkflowError()))
	require.Empty(t, store.opened)
}

// R1: a workflow whose bill_id is not a lower-case UUID, or whose ID is not
// its bill_id, fails at once and writes nothing.
func TestWrongWorkflowIDFailsWorkflow(t *testing.T) {
	upper := strings.ToUpper(b1)
	cases := []struct{ name, wfID, billID string }{
		{"prefixed ID", "bill-" + b1, b1},
		{"other bill", "b2b2b2b2-0000-4000-8000-000000000002", b1},
		{"ID in upper case", upper, b1},
		{"upper-case UUID as both", upper, upper},
		{"non-UUID as both", "b1", "b1"},
		{"braced UUID as both", "{" + b1 + "}", "{" + b1 + "}"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			env, store := newEnv(t)
			env.SetStartWorkflowOptions(client.StartWorkflowOptions{ID: c.wfID})
			in := input()
			in.BillID = c.billID
			env.ExecuteWorkflow(BillWorkflow, in)
			require.True(t, env.IsWorkflowCompleted())
			require.Equal(t, ErrTypeInvalidArgument, errType(env.GetWorkflowError()))
			require.Empty(t, store.opened)
		})
	}
}

func TestIDsAreStable(t *testing.T) {
	require.Equal(t, NewBillID("c1", "k1"), NewBillID("c1", "k1"))
	require.NotEqual(t, NewBillID("c1", "k1"), NewBillID("c1", "k2"))
	require.NotEqual(t, NewBillID("a/b", "c"), NewBillID("a", "b/c"))
	require.NotEqual(t, InvoiceID("b1"), InvoiceID("b2"))
	require.Equal(t, b1, WorkflowID(b1))
	require.True(t, IsCanonicalID(b1))
	require.False(t, IsCanonicalID(strings.ToUpper(b1)))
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
