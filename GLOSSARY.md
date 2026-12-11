# Fees

Records the already-priced charges Pave makes to a customer over a billing period and turns them into an Invoice at the end of it. It never prices charges, converts currencies or collects money.

## Language

**Customer**:
A Pave customer who is charged; has at most one open Bill at any time.

**Offboarding**:
Ending a Customer's billing: their open Bill closes, no next Bill is opened, and nothing further (Bills, Line Items or Credits) is accepted for them.
_Avoid_: Closing (which always opens the next Bill), deactivation

**Amount**:
A quantity of money in one currency, counted in whole micros (millionths of the currency's major unit).
_Avoid_: Cents, minor units, value

**Billing Period**:
The span a Bill covers, always ending at the end of a calendar month in the single billing timezone Pave sets for all Customers: the whole month, or what is left of it after an early close.
_Avoid_: Fee period, cycle

**Bill**:
The open record of everything a Customer is being charged during one Billing Period; it holds charges in any supported currency until it is closed, at the end of the period or early. Closing always opens the Customer's next Bill, and a Customer's first Bill opens with their first Line Item if not created before.
_Avoid_: Invoice (for the open record), statement

**Line Item**:
A single charge, in one currency and of one Category, on a Bill.
_Avoid_: Fee, charge, entry

**Category**:
The kind of charge a Line Item is (for example wire fee or FX fee), drawn from a fixed list owned by this context.
_Avoid_: Fee type, tag

**Credit**:
A reversal of all or part of an earlier Line Item (for example a refund or chargeback), recorded on the Customer's current open Bill even when the original Line Item is on an older Invoice; it carries a reason and is always in the original Line Item's currency.
_Avoid_: Negative line item, refund line

**Invoice**:
The final, immutable statement produced when a Bill closes, stating the exact total in each currency and every Line Item and Credit behind it; a total may be negative, meaning Pave owes the Customer. Rounding to a collectable amount, and collecting it, are outside this context.
_Avoid_: Closed bill, final bill, charged bill
