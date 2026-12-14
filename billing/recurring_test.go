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
