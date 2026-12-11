package billingflow

import "encore.app/billing"

// BillWorkflowInput is the input of BillWorkflow: the Customer and the sequence
// number of the Bill this run opens.
type BillWorkflowInput struct {
	CustomerID string `json:"customer_id"`
	Sequence   int    `json:"sequence"`
	Timezone   string `json:"timezone"`
}

// AddLineItemUpdate is the input of the add-line-item update. An empty BillID
// targets the Customer's open Bill; a set BillID targets only that Bill.
type AddLineItemUpdate struct {
	BillID  string                  `json:"bill_id"`
	Request billing.LineItemRequest `json:"request"`
}

// CloseBillSignal is the input of the close-bill signal. A BillID that is not the
// running Bill's ID is ignored, so a stale close never closes the next Bill.
type CloseBillSignal struct {
	BillID string `json:"bill_id"`
}

// AddCreditUpdate is the input of the add-credit update. It targets the Customer's
// open Bill.
type AddCreditUpdate struct {
	Request billing.CreditRequest `json:"request"`
}

// OffboardSignal is the input of the offboard signal. It has no fields: receiving it
// closes the Customer's open Bill for good.
type OffboardSignal struct{}
