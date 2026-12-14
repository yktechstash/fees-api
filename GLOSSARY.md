# Glossary

These terms have the same meanings in `docs/spec.html`. The spec adds the formats and the API names.

**Bill**
The record of what one customer owes for one billing period. A bill is Open, Closing or Closed. An Open bill accepts line items. A Closing bill accepts no new line items, and its invoice is not yet made. A Closed bill has its invoice. A customer can have more than one open bill for the same period.

**Recurring bill**
A bill that opens the next bill when its period ends. The next bill covers the next monthly cycle, and it is also recurring. An early close ends the chain.

**Monthly cycle**
A billing period from a cycle day to the day before the same day of the next month, for example 15 January to 14 February. The spec gives the exact rule.

**Billing period**
Two calendar dates: the first day and the last day. The bill includes the two dates. Usually a billing period is one month.

**Line item**
One entry on a bill. It has a transaction ID, a transaction type, an amount, a currency and a description. A bill can have line items in different currencies.

**Transaction type**
Charge or Refund. A Charge adds to the amount that the customer owes. A Refund removes from the amount that the customer owes.

**Transaction ID**
The identifier of the real transaction that a line item bills. The caller's system decides its format. You can use a transaction ID on one line item only, on all bills, for all time.

**Refunded transaction ID**
On a refund, the transaction ID of the charge that the refund reverses. That charge can be on an earlier bill.

**Idempotency key**
A key that the caller sends to identify one request. If the caller sends the same request again with the same key, the system does not do the work again. It gives the first result. The key identifies a request. It does not identify a transaction.

**Close**
The end of a bill. A close occurs when the caller sends a close request, or when the billing period ends. A bill that closes accepts no new line items.

**Invoice**
The final statement that the system makes when a bill closes. It has all line items and one total for each currency. Nobody can change an invoice. Each bill has one invoice. A total can be less than zero, because a refund can be on a later bill than its charge.

**Micros**
The unit for money. One micro is one millionth of the major unit of a currency. 1 USD is 1,000,000 micros.
