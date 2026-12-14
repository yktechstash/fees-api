package billing

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"encore.app/money"
)

func day(s string) time.Time {
	d, err := time.Parse(DateLayout, s)
	if err != nil {
		panic(err)
	}
	return d
}

// R29: a recurring period is one card-style monthly cycle.
func TestIsMonthlyCycle(t *testing.T) {
	cases := []struct {
		start, end string
		cycleDay   int
		want       bool
	}{
		{"2027-01-15", "2027-02-14", 15, true},
		{"2026-12-01", "2026-12-31", 1, true},   // calendar month
		{"2027-02-01", "2027-02-28", 1, true},   // short month
		{"2028-02-01", "2028-02-29", 1, true},   // leap year
		{"2027-01-31", "2027-02-27", 31, true},  // the day before 28 Feb (31 clamped)
		{"2027-02-28", "2027-03-30", 31, true},  // a clamped start
		{"2026-12-15", "2027-01-14", 15, true},  // across the year end
		{"2027-01-15", "2027-02-15", 15, false}, // one day too long
		{"2027-01-15", "2027-02-13", 15, false}, // one day too short
		{"2027-01-14", "2027-02-14", 15, false}, // start is not the cycle day
		{"2027-01-01", "2027-03-31", 1, false},  // three months
		{"2027-01-15", "2027-02-14", 0, false},
		{"2027-01-15", "2027-02-14", 32, false},
	}
	for _, c := range cases {
		p := Period{Start: day(c.start), End: day(c.end)}
		require.Equal(t, c.want, p.IsMonthlyCycle(c.cycleDay), "%s..%s day %d", c.start, c.end, c.cycleDay)
	}
}

// R30: the next cycle starts the day after the period and keeps the cycle
// day. Every period in a chain is itself a monthly cycle.
func TestNextCycle(t *testing.T) {
	chain := func(start, end string, cycleDay, n int) []string {
		p := Period{Start: day(start), End: day(end)}
		out := []string{}
		for i := 0; i < n; i++ {
			p = p.NextCycle(cycleDay)
			require.True(t, p.IsMonthlyCycle(cycleDay), "%v", p)
			out = append(out, p.Start.Format(DateLayout)+".."+p.End.Format(DateLayout))
		}
		return out
	}
	require.Equal(t, []string{"2027-02-15..2027-03-14", "2027-03-15..2027-04-14"},
		chain("2027-01-15", "2027-02-14", 15, 2))
	require.Equal(t, []string{"2027-01-01..2027-01-31", "2027-02-01..2027-02-28", "2027-03-01..2027-03-31"},
		chain("2026-12-01", "2026-12-31", 1, 3))
	// Cycle day 31 keeps returning to the 31st when the month has one.
	require.Equal(t, []string{"2027-02-28..2027-03-30", "2027-03-31..2027-04-29", "2027-04-30..2027-05-30"},
		chain("2027-01-31", "2027-02-27", 31, 3))
}

// R30: the next bill's ID depends only on the previous one, and it never
// equals an ID that a create request makes.
func TestNextBillID(t *testing.T) {
	require.Equal(t, NextBillID(b1), NextBillID(b1))
	require.NotEqual(t, NextBillID(b1), NextBillID(NextBillID(b1)))
	require.True(t, IsCanonicalID(NextBillID(b1)))
	require.NotEqual(t, NextBillID(b1), NewBillID("c1", "next-bill:"+b1))
}

// R30: when a recurring bill's period ends, the workflow saves the invoice
// and then opens the next cycle: its row (linked to this bill) and its
// workflow.
func TestRecurringBillOpensNextAtPeriodEnd(t *testing.T) {
	env, store, starter := newRecurringEnv(t)
	store.nextFailures = 2 // OpenNextBill is retried like every activity (R17)
	at(env, time.Minute, func() { update(env, charge("k1", tx1, 5, money.USD), &result{}) })
	env.ExecuteWorkflow(BillWorkflow, recurringInput())
	inv := invoiceOf(t, env)
	require.Equal(t, ClosePeriodEnded, inv.CloseReason)

	next := NextBillID(b1)
	require.Equal(t, []string{b1}, store.nextFrom)
	require.Equal(t, []BillRecord{{BillID: next, CustomerID: "c1", PeriodStart: "2027-01-01", PeriodEnd: "2027-01-31",
		IsRecurring: true, PreviousBillID: b1}}, store.nextBills)
	require.Equal(t, []WorkflowInput{{BillID: next, CustomerID: "c1", PeriodStart: "2027-01-01", PeriodEnd: "2027-01-31",
		IsRecurring: true, CycleDay: 1, PreviousBillID: b1}}, starter.started)
	require.Equal(t, []string{"opened", "invoice", "next"}, store.events, "the invoice comes first")
	require.True(t, store.opened[0].IsRecurring)

	var state BillState
	q, err := env.QueryWorkflow(QueryGetBill)
	require.NoError(t, err)
	require.NoError(t, q.Get(&state))
	require.Equal(t, next, state.NextBillID)
	require.True(t, state.IsRecurring)
}

// R30: an early close (the close-bill signal) ends the chain.
func TestRecurringBillEarlyCloseEndsChain(t *testing.T) {
	env, store, starter := newRecurringEnv(t)
	at(env, time.Hour, func() { env.SignalWorkflow(SignalCloseBill, nil) })
	env.ExecuteWorkflow(BillWorkflow, recurringInput())
	inv := invoiceOf(t, env)
	require.Equal(t, CloseRequested, inv.CloseReason)
	require.Empty(t, store.nextBills)
	require.Empty(t, starter.started)
}

// A bill that does not recur opens nothing when its period ends.
func TestNonRecurringBillOpensNothing(t *testing.T) {
	env, store, starter := newRecurringEnv(t)
	env.ExecuteWorkflow(BillWorkflow, input())
	inv := invoiceOf(t, env)
	require.Equal(t, ClosePeriodEnded, inv.CloseReason)
	require.Empty(t, store.nextBills)
	require.Empty(t, starter.started)
	require.False(t, store.opened[0].IsRecurring)
}

// R29: the workflow refuses a recurring input that is not one monthly cycle,
// before any write.
func TestRecurringInputMustBeMonthlyCycle(t *testing.T) {
	for name, mutate := range map[string]func(*WorkflowInput){
		"too short":    func(in *WorkflowInput) { in.PeriodEnd = "2026-12-30" },
		"no cycle day": func(in *WorkflowInput) { in.CycleDay = 0 },
		"wrong day":    func(in *WorkflowInput) { in.CycleDay = 2 },
	} {
		t.Run(name, func(t *testing.T) {
			env, store, _ := newRecurringEnv(t)
			in := recurringInput()
			mutate(&in)
			env.ExecuteWorkflow(BillWorkflow, in)
			require.True(t, env.IsWorkflowCompleted())
			require.Equal(t, ErrTypeInvalidArgument, errType(env.GetWorkflowError()))
			require.Empty(t, store.opened)
		})
	}
}

// R30: a next bill carries its previous bill in its row and its state. If
// its period already ended (the chain was held up by an outage), it closes
// at once and opens the cycle after it: the chain catches up.
func TestNextBillCatchesUp(t *testing.T) {
	prev := "0a0a0a0a-0000-4000-8000-000000000001"
	in := WorkflowInput{BillID: NextBillID(prev), CustomerID: "c1", PeriodStart: "2026-11-01", PeriodEnd: "2026-11-30",
		IsRecurring: true, CycleDay: 1, PreviousBillID: prev} // ended before the test's start time, 2026-12-01
	env, store, starter := newRecurringEnvFor(t, in.BillID)
	env.ExecuteWorkflow(BillWorkflow, in)
	inv := invoiceOf(t, env)
	require.Equal(t, ClosePeriodEnded, inv.CloseReason)
	require.Empty(t, inv.LineItems)
	require.Equal(t, prev, store.opened[0].PreviousBillID)
	require.True(t, store.opened[0].IsRecurring)
	require.Equal(t, []WorkflowInput{{BillID: NextBillID(in.BillID), CustomerID: "c1", PeriodStart: "2026-12-01",
		PeriodEnd: "2026-12-31", IsRecurring: true, CycleDay: 1, PreviousBillID: in.BillID}}, starter.started)

	var state BillState
	q, err := env.QueryWorkflow(QueryGetBill)
	require.NoError(t, err)
	require.NoError(t, q.Get(&state))
	require.Equal(t, prev, state.PreviousBillID)
}

// R31 and R30: the workflow refuses, before any write, the first bill of a
// chain whose period ended, and a previous bill ID that OpenNextBill could
// not have made.
func TestRecurringInputGuards(t *testing.T) {
	prev := "0a0a0a0a-0000-4000-8000-000000000001"
	cases := map[string]WorkflowInput{
		"first bill ended": {BillID: b1, CustomerID: "c1", PeriodStart: "2026-10-01", PeriodEnd: "2026-10-31", IsRecurring: true, CycleDay: 1},
		"forged previous":  {BillID: b1, CustomerID: "c1", PeriodStart: "2026-12-01", PeriodEnd: "2026-12-31", IsRecurring: true, CycleDay: 1, PreviousBillID: prev},
		"previous, not recurring": {BillID: NextBillID(prev), CustomerID: "c1", PeriodStart: "2026-12-01", PeriodEnd: "2026-12-31",
			PreviousBillID: prev},
	}
	for name, in := range cases {
		t.Run(name, func(t *testing.T) {
			env, store, starter := newRecurringEnvFor(t, in.BillID)
			env.ExecuteWorkflow(BillWorkflow, in)
			require.True(t, env.IsWorkflowCompleted())
			require.Equal(t, ErrTypeInvalidArgument, errType(env.GetWorkflowError()))
			require.Empty(t, store.opened)
			require.Empty(t, starter.started)
		})
	}
	// R31 is for recurring bills only: the workflow does not check the period
	// of a bill that does not recur (R4 is a check of the API).
	env, _, _ := newRecurringEnvFor(t, b1)
	env.ExecuteWorkflow(BillWorkflow, WorkflowInput{BillID: b1, CustomerID: "c1", PeriodStart: "2026-11-01", PeriodEnd: "2026-11-30", CycleDay: 1})
	require.NoError(t, env.GetWorkflowError(), "a bill that does not recur keeps today's rules")
}

// R31 allows one day, so a create that the API accepted on the last day of
// the period never fails in the workflow, also when the worker picks up the
// first task after midnight UTC or after an outage. Such a bill closes at
// once and opens the next cycle.
func TestRecurringFirstBillStartedAfterMidnight(t *testing.T) {
	for name, startAt := range map[string]time.Time{
		"one second after midnight": time.Date(2027, 1, 1, 0, 0, 1, 0, time.UTC),
		"late in the next day":      time.Date(2027, 1, 1, 23, 59, 0, 0, time.UTC),
	} {
		t.Run(name, func(t *testing.T) {
			env, store, starter := newRecurringEnv(t)
			env.SetStartTime(startAt)
			env.ExecuteWorkflow(BillWorkflow, recurringInput()) // 2026-12-01 to 2026-12-31
			inv := invoiceOf(t, env)
			require.Equal(t, ClosePeriodEnded, inv.CloseReason)
			require.Len(t, store.opened, 1)
			require.Len(t, starter.started, 1)
			require.Equal(t, "2027-01-01", starter.started[0].PeriodStart)
		})
	}
	// Two days after the period: refused before any write.
	env, store, _ := newRecurringEnv(t)
	env.SetStartTime(time.Date(2027, 1, 2, 0, 0, 1, 0, time.UTC))
	env.ExecuteWorkflow(BillWorkflow, recurringInput())
	require.Equal(t, ErrTypeInvalidArgument, errType(env.GetWorkflowError()))
	require.Empty(t, store.opened)
}
