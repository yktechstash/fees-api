package billing

import (
	"time"

	"encore.app/money"
)

// Invoice is the final, immutable statement produced when a Bill closes. It states
// the exact Totals per Currency, which may be negative meaning Pave owes the
// Customer, and every Line Item and Credit behind them. Totals are never rounded.
type Invoice struct {
	BillID     string       `json:"bill_id"`
	CustomerID string       `json:"customer_id"`
	Sequence   int          `json:"sequence"`
	Period     Period       `json:"period"`
	ClosedAt   time.Time    `json:"closed_at"`
	LineItems  []LineItem   `json:"line_items"`
	Credits    []Credit     `json:"credits"`
	Totals     money.Totals `json:"totals"`
}
