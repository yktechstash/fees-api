# Glossary

**Bill**
The running record of what one customer owes for one billing period. It is Open while line items accrue and Closed once the period ends. Identified by a bill ID.

**Billing period**
The span of calendar dates (normally a month) a bill covers, first and last day both included.

**Line item**
One entry on a bill: an amount, a currency, a description and a transaction type. A bill may carry line items in different currencies.

**Transaction type**
Whether a line item is a Charge (adds to what the customer owes) or a Refund (reduces it).

**Transaction ID**
The unique identifier of the real-world transaction a line item bills for. Never reused: one transaction appears on at most one line item. A refund also names the transaction ID it reverses, which may sit on an earlier bill.

**Close**
Ending a bill, either because its billing period ended or because it was explicitly closed. A Closed bill accepts no further line items.

**Invoice**
The final, unchangeable statement produced when a bill closes: its line items and one total per currency. One invoice per bill. A currency's total may be negative, because a refund can land on a later bill than the charge it reverses.

**Idempotency key**
A caller-supplied key that makes a request safe to retry: repeating it has no further effect and returns the original result. It identifies a request, not a transaction.

**Micros**
The unit for money amounts: millionths of a currency's major unit (1 USD = 1,000,000 micros).
