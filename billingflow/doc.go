// Package billingflow runs the Temporal workflow that owns a Customer's Bills.
// Each workflow run is one Bill: it accepts Line Items until the Billing Period
// ends or a close-bill signal arrives, persists the Invoice, then continues as
// new to open the Customer's next Bill.
package billingflow
