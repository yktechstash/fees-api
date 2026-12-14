# Fees API

A fees API built with [Encore](https://encore.dev) and [Temporal](https://temporal.io). Each bill is one Temporal workflow. The workflow opens at the start of a billing period, accrues charges and refunds, and closes into an invoice. The close happens when the period ends or when a caller asks for it.

- **Spec:** [`docs/spec.html`](docs/spec.html) has rules R1–R31, the API, sequence diagrams with every failure path, and a failure and recovery table. It is written in ASD-STE100 Simplified Technical English. A rendered copy is at https://claude.ai/artifact/Gs7skQayjkQP8SQnpn6B5b.
- **Terms:** [`GLOSSARY.md`](GLOSSARY.md).

## Run it

You need Go 1.24, Docker (Encore runs Postgres in it), the [Encore CLI v1](https://encore.dev/docs/install) and the [Temporal CLI](https://docs.temporal.io/cli).

```sh
mkdir -p .temporal
temporal server start-dev --db-filename .temporal/fees.db   # Temporal on localhost:7233, UI on http://localhost:8233
encore run                                                  # API on http://localhost:4000
```

Set `TEMPORAL_ADDRESS` to use another Temporal server.

**Always pass `--db-filename`.** Without it the dev server keeps every workflow in memory, and a restart deletes them. The Postgres rows stay, so every open bill then answers 503 (R24: OPEN row, no running workflow). With the file, Temporal and Postgres (a Docker volume that Encore keeps) both survive restarts and crashes. Stop both and start them again: open bills, their line items, pending close signals and period-end timers are all still there. To start from nothing: stop Temporal, delete `.temporal/`, run `encore db reset fees`, then run the commands above again.

### Why not Temporalite?

The challenge asks for Temporalite. Its last release, v0.3.0, bundles Temporal **server 1.18.1**. That server has no [workflow updates](https://docs.temporal.io/encyclopedia/workflow-message-passing#sending-updates), and adding a line item uses an update (R7) so that the API can reject a line item synchronously. Temporal folded Temporalite into the Temporal CLI as `temporal server start-dev`. It is the same thing: one local process, with no other dependencies.

(If you do want Temporalite: `go install` refuses it because of its `replace` directives. Build it from a clone at tag v0.3.0 with `go build ./cmd/temporalite`.)

## Try it

This needs `curl` and `jq`. Each run makes a new bill, because the key and the transaction IDs are new.

```sh
B=http://localhost:4000                           # the URL that `encore run` prints
KEY="demo-$(date -u +%s)"                         # a new idempotency key per run
START=$(date -u +%F)                              # the period must not end before today (R4)
END=$(date -u -v+30d +%F 2>/dev/null || date -u -d '+30 days' +%F)   # macOS or GNU date
TX1="tx-$KEY-1"; TX2="tx-$KEY-2"                  # any unique string is a transaction ID

# Open a bill and keep its ID. The same Idempotency-Key always gives the same bill.
BILL=$(curl -s -X POST $B/bills -H "Idempotency-Key: $KEY" \
  -d "{\"customer_id\":\"acme\",\"period_start\":\"$START\",\"period_end\":\"$END\"}" | jq -r .bill_id)
echo "bill $BILL"

# Add a charge and a refund (amounts are int64 micros: 1 USD = 1,000,000).
curl -s -X POST $B/bills/$BILL/line-items -H "Idempotency-Key: $KEY-li-1" \
  -d "{\"transaction_id\":\"$TX1\",\"transaction_type\":\"CHARGE\",
       \"amount_micros\":1500000,\"currency\":\"USD\",\"description\":\"wire fee\"}"
curl -s -X POST $B/bills/$BILL/line-items -H "Idempotency-Key: $KEY-li-2" \
  -d "{\"transaction_id\":\"$TX2\",\"transaction_type\":\"REFUND\",
       \"amount_micros\":500000,\"currency\":\"USD\",\"description\":\"refund\",
       \"refunded_transaction_id\":\"$TX1\"}"

curl -s $B/bills/$BILL                            # OPEN: line items and a total per currency
curl -s -X POST $B/bills/$BILL/close              # 202 with the bill at close time (CLOSING or CLOSED)
sleep 2                                           # the workflow writes the invoice
INVOICE=$(curl -s $B/bills/$BILL | jq -r .invoice_id)
echo "invoice $INVOICE"
curl -s "$B/bills?customer_id=acme&status=CLOSED"
curl -s $B/invoices/$INVOICE

# A recurring bill: one monthly cycle (15th to 14th) that opens the next cycle when it ends.
curl -s -X POST $B/bills -H "Idempotency-Key: $KEY-recurring" \
  -d '{"customer_id":"acme","period_start":"2027-01-15","period_end":"2027-02-14","is_recurring":true}'
```

| Endpoint | Success | Errors |
|---|---|---|
| `POST /bills` | 201 | 400 body not valid, recurring period not one monthly cycle, or same key with a different period or `is_recurring` (FailedPrecondition); 503 Temporal or Postgres not available, or row OPEN and workflow not running (R24); 504 time limit |
| `POST /bills/:id/line-items` | 201 | 400 body not valid, or same key with a different body; 404 no bill, or ID not a UUID; 409 bill not open, or transaction ID used; 503 Temporal or Postgres not available, or row OPEN and workflow not running; 504 time limit |
| `POST /bills/:id/close` | 202 | 404 no bill, or ID not a UUID; 503 Temporal or Postgres not available, or row OPEN and workflow not running; 504 time limit |
| `GET /bills/:id` | 200 | 404 no bill, or ID not a UUID; 503 Temporal or Postgres not available, or row OPEN and workflow not running; 504 time limit |
| `GET /bills?customer_id=&status=` | 200 | 400 `customer_id` missing or `status` not OPEN/CLOSED; 503 Postgres not available |
| `GET /invoices/:id` | 200 | 404 no invoice, or ID not a UUID; 503 Postgres not available |

On 503 or 504, send the same request again with the same Idempotency-Key. A path ID is a UUID in any case; the API uses its lower-case form.

## Assumptions and rationale

The challenge leaves many choices open. This section lists each assumption, why we made it, and the rule in [`docs/spec.html`](docs/spec.html) that enforces it.

### The billing cycle

**1. A bill covers an explicit period: `period_start` to `period_end`.**
A card statement works the same way: each statement covers a fixed cycle with a closing date. The cycle does not have to be a calendar month. A card cycle can run from the 15th to the 14th, and a bill can do the same. The caller sends both dates. The bill includes both dates, and all dates are UTC (R4, R5). The brief says "monthly bill" and "each month", but it does not say "calendar month". The API does not check the length of the period: a one-day period and a multi-year period are both accepted. The caller picks the cycle.

**2. The bill closes itself when the period ends (a timer).**
A card statement closes on its closing date without any action from the cardholder. The bill workflow has a durable Temporal timer for 00:00 UTC on the day after `period_end` (R5). The timer survives restarts and deploys (locally only with `--db-filename`, see [Run it](#run-it)), so no cron job or sweeper is necessary. The timer follows the period: the last day of the period still accepts line items, and from 00:00 UTC on the next day the bill accepts none.

The brief has the caller close the bill: "each month we will start a bill and add items to the bill before finally signalling that the end of the month has been reached". We keep that signal (assumption 3). We add the timer so that a bill still closes on time if the caller never sends the signal.

**3. A caller can close a bill early (a Temporal signal).**
Some events must end a cycle before its date: the account closes, the customer leaves, or an invoice is needed now. The brief asks to "close an active bill" and says "Use temporal signals". `POST /bills/:id/close` sends the `close-bill` signal, and the timer is cancelled (R6). A signal is fire-and-forget, so the API gives **202 Accepted** with the bill at that moment (CLOSING or CLOSED), not 200 (R19). A second close changes nothing.

**4. A new bill must not end in the past.**
`period_end` must not be before today (R4). A bill for a finished period could never accept line items, because its timer would close it at once. `period_start` can be in the past, for example for a customer who joins in the middle of a cycle. The one exception is the next bill of a recurring chain after a long outage: it closes at once, empty, and the chain catches up (R30). The first bill of a chain is checked again in the workflow (R31), so a chain cannot start in the past.

**5. Only a recurring bill opens the next bill, and only when its period ends.**
The brief says: "For each of our customers, each month we will start a bill and add items to the bill before finally signalling that the end of the month has been reached and we now want to collect the money." So by default the calling service opens each bill with `POST /bills`. The same sentence gives the end-of-month signal to the caller; assumption 2 says how we handle that part. A customer can also have more than one open bill for the same dates, for example if the calling service bills two fee types separately.

A caller that does not want to open every cycle itself sets `"is_recurring": true` on the create (R29, R30). A card account works this way: each statement opens the next one until the account closes. The next bill opens automatically when **all** of these are true:
- The bill was created with `is_recurring: true` (or was opened by a recurring bill).
- The bill closed because its **period ended** (the timer, `close_reason: PERIOD_ENDED`).
- The invoice is saved. The next bill opens after the invoice, never before it.

The next bill covers the **next monthly cycle**, with the same cycle day: 15 January to 14 February is followed by 15 February to 14 March. Cycle day 1 gives calendar months. A month without the cycle day uses its last day (cycle day 31 gives 28 February). So a recurring bill must be one monthly cycle, or the create gives 400. The next bill is recurring too. `previous_bill_id` and `next_bill_id` link the bills of a chain.

An **early close** (`POST /bills/:id/close`) ends the chain. It opens no next bill, because an early close usually means that the account is closing. Without this rule, a chain could never stop. The early close also ends the current cycle at once: there is no "bill this month, then stop". A later `stop-recurring` signal could add that.

If the chain is held up for more than one cycle (a long outage), each missed cycle gets an empty CLOSED bill, and the chain continues from the current cycle (R30).

**Do not roll back** to a version before recurring bills while a recurring bill is open. The old worker cannot replay a history that has `OpenNextBill`, and it ignores `is_recurring`, so a chain would stop.

### Line items

**6. A closed bill cannot change.**
A card statement does not change after its closing date. Charges after that date go on the next statement. When the close starts, the bill goes to CLOSING and rejects every new line item with **409** (R8). It finishes the updates that it accepted before the close, and then makes the invoice (R15). The invoice is written once and never changes (R16).

**7. Line items cannot be edited or deleted. A correction is a refund.**
An amount is always positive, and the type gives the sign: a `CHARGE` adds and a `REFUND` subtracts (R9, R13). A ledger does not overwrite its entries. It adds new ones. The API has no update or delete endpoint for line items. To reverse a charge, add a `REFUND` line item that names the charge in `refunded_transaction_id` (R10). The refund can be on a later bill, as on a card statement. The system records the refunded transaction ID, but it does not check it against the charge. So a refund is not limited to the amount of its charge, and it can name a charge on another customer's bill. The caller is responsible for these checks.

**8. A total can be negative, and it is not carried forward.**
A refund on a later bill can make that bill's total negative, as a card statement can show a credit. The total is charges minus refunds, for each currency (R13). Moving a credit to the next bill is a decision for the collection step, which is not in scope.

**9. Each transaction ID can be billed once, on all bills, for all time.**
One real transaction must never be charged twice, also when two different requests send it. A second use gives **409** (R11). The ID is the caller's own string: 1 to 255 bytes of UTF-8, with no white space at the start or end and no control characters (R9). IDs are compared byte for byte, except that a UUID is not case-sensitive (R11).

**10. Every add is accepted or rejected at once (a Temporal update, not a signal).**
The caller must know whether the fee is on the bill. A signal cannot return a result. An update can, so the API answers synchronously: 201 with the line item, or an error (400, 404, 409), or 503/504 if it cannot know (R7, R12).

**11. The caller decides which bill a line item goes on.**
A line item has no transaction date, so the system does not check it against the period. An OPEN bill accepts any line item, also one sent before `period_start`. No spec rule covers this: it is a gap that a transaction date would close.

**12. `customer_id` is opaque.**
The system does not check it against a customer registry. The caller owns customers. A create key is scoped to one customer, because `bill_id` = UUIDv5(customer_id, key) (R2).

### Money and currency

**13. Money is int64 micros.** These are millionths of the major unit, the same in Go, JSON and Postgres. They are exact, and they fit sub-cent fees. Floats are never used (R20). Each sum is checked for overflow (R14). See [Money](#money).

**14. GEL and USD only, with a total for each currency (R9, R13).** The brief says "assume GEL and USD". A bill can mix the two, and each currency has its own total. The system does not convert between currencies.

### Reliability

**15. Every write can be retried safely.**
Each create and add needs an `Idempotency-Key` (R3, R12). A create retry finds the same bill (R21, R22), and the invoice is written once (R16). A close needs no key, because a second close changes nothing (R19). Every Postgres write is idempotent. See [Idempotency](#idempotency).

**16. The API refuses rather than guess (consistency before availability).**
A billing system must not show a wrong total. If Temporal or Postgres cannot answer, the API gives 503 or 504, and the caller retries (R24 for Temporal; for Postgres, see the spec's failure table). Closed bills and invoices come from Postgres, so they stay readable while Temporal is down (R18).

**17. The local Temporal server is the Temporal CLI dev server, not Temporalite.**
Temporalite's last release does not have workflow updates, and assumption 10 needs them (R27). See [Why not Temporalite?](#why-not-temporalite).

## Architecture

```mermaid
flowchart LR
    C[Caller service] -- REST --> API["Fees API<br/>(Encore service fees)"]
    API -- "start, update, signal, query" --> T[("Temporal server")]
    T <-- "workflow and activity tasks<br/>(task queue fees)" --> W["Bill workflow worker<br/>(same Encore process)"]
    W -- "activities" --> PG[("Postgres")]
    API -- "reads, and the index row on create" --> PG
```

The challenge treats Temporal as a first-class store of state, and it asks for one workflow per monthly bill. So each bill is one Temporal workflow, and the workflow ID is the `bill_id`. The open bill lives only in its workflow. Postgres holds only what Temporal cannot hold: uniqueness across bills, lists, and records that must stay after Temporal's retention. The worker runs in the Encore process, so `encore run` starts the API and the worker together. The API never talks to the worker directly: every request and reply goes through the Temporal server.

### Which store does what

| | Temporal | Postgres |
|---|---|---|
| Open bill: line items, totals, status | **Source of truth** (workflow state, read with the `get-bill` query) | Index row only (`bills`, status OPEN) |
| Period-end close | Durable timer at 00:00 UTC on the day after `period_end` (R5) | |
| One change at a time per bill | Updates run one by one under a workflow mutex | |
| Duplicate requests | Idempotency-Key = Temporal update ID | `bill_id` = UUIDv5(customer_id, key). After the close, `invoice_line_items (invoice_id, idempotency_key)` answers retries |
| Transaction ID used once | The validator rejects a reuse on the same bill at once, from workflow state | `transactions` primary key (`ReserveTransaction`) for all bills |
| List bills of a customer | | `bills` table |
| Closed bill, invoice | | **Source of truth** (`invoices`, `invoice_totals`, `invoice_line_items`), never changed |
| Recurring chain | The workflow opens the next bill with the `OpenNextBill` activity when the period ends | `bills.is_recurring`, `previous_bill_id`, `next_bill_id` |

Every write from the workflow is an activity. Temporal retries activities with no attempt limit (R17), so every activity is idempotent. The API also writes the OPEN index row on create, with the same idempotent insert.

### 1. Create a bill

```mermaid
sequenceDiagram
    autonumber
    participant C as Caller
    participant A as Fees API
    participant P as Postgres
    participant T as Temporal
    participant W as Bill workflow

    C->>A: POST /bills (Idempotency-Key, customer_id, period)
    A->>A: bill_id = UUIDv5(customer_id, key)
    A->>P: read bill row by bill_id
    alt row exists (a retry, R21)
        A-->>C: 201 the bill as GET gives it (400 if the period is different)
    else no row
        A->>A: period_end not before today (400, R4)
        A->>T: StartWorkflow(ID = bill_id, RejectDuplicate)
        alt started
            T-->>A: started
            par the API does not wait for the workflow
                A->>P: insert the bill row (no change if it exists)
                A->>P: read the row again, compare the period (400 if different)
                A-->>C: 201 bill, status OPEN
            and
                T->>W: run BillWorkflow
                W-)P: activity RecordBillOpened (started, not awaited)
                W->>W: start the timer for 00:00 UTC on the day after period_end
            end
        else workflow ID already used (R22)
            T-->>A: already started
            A->>P: read the row (or query the workflow if there is no row yet)
            A-->>C: 201 the bill, or 400 if the period is different
        end
    end
```

The workflow does not wait for `RecordBillOpened` before it arms the timer and the close signal. A slow Postgres must not keep a bill OPEN after a close (R5, R6, R8). The workflow waits for that activity only before it saves the invoice (diagram 3). `RejectDuplicate` stops a second run while Temporal keeps the history (R22). After retention, the row check in step 3 finds the bill first (R21).

### 2. Add a line item (Temporal update)

```mermaid
sequenceDiagram
    autonumber
    participant C as Caller
    participant A as Fees API
    participant T as Temporal
    participant W as Bill workflow
    participant P as Postgres

    C->>A: POST /bills/{id}/line-items (Idempotency-Key, body)
    A->>A: ID is a UUID (404), body valid (400)
    A->>T: UpdateWorkflow(add-line-item, update ID = key, wait until completed)
    alt Temporal knows this update ID
        T-->>A: the stored result of the first request
        A-->>C: 201 the first line item (400 if the body is different), or the first failure
    else workflow complete or not found
        T-->>A: not found
        A->>P: read the bill row, find the line item on the invoice by key
        A-->>C: no row: 404. Row OPEN: 503 (R24). Key on invoice: 201 first item (400 if the body is different). Else 409
    else new update ID
        T->>W: validator
        Note over W: key already on the bill: accept (R25).<br/>Else status OPEN (409), body valid (400),<br/>transaction ID not on this bill (409), no overflow (400)
        alt rejected
            W-->>T: error. Nothing goes into the history
            T-->>A: error
            A-->>C: 400 or 409
        else accepted
            W->>W: handler takes the mutex and checks again
            W->>P: activity ReserveTransaction(transaction_id, bill_id)
            alt transaction ID is on another bill
                P-->>W: TransactionExists
                W-->>T: update fails
                T-->>A: TransactionExists
                A-->>C: 409 transaction ID used
            else reserved
                W->>W: add the line item, update the totals
                W-->>T: the line item
                T-->>A: the line item
                A->>A: compare the item with the request body (400 if different)
                A-->>C: 201 line item
            end
        end
    end
```

An update gives a result to the caller, so the API can reject a line item at once. A signal cannot give a result. The validator runs before Temporal writes the update to history, so a rejected request does not change the bill. The validator checks the key first, so a retry of an accepted item still gets 201 after the bill starts to close.

### 3. Close the bill and make the invoice

```mermaid
sequenceDiagram
    autonumber
    participant C as Caller
    participant A as Fees API
    participant T as Temporal
    participant W as Bill workflow
    participant P as Postgres

    alt the caller closes early
        C->>A: POST /bills/{id}/close
        A->>P: read bill row (no row: 404)
        alt row OPEN
            A->>T: signal close-bill
            T->>W: close-bill
        else row CLOSED
            Note over A: no signal
        end
        A->>A: build the body as GET /bills/{id} does (R18)
        A-->>C: 202 bill (CLOSING or CLOSED)
    else the period ends
        Note over W: the timer fires at 00:00 UTC on the day after period_end
    end
    W->>W: status CLOSING. New line items get 409
    W->>W: wait until all accepted updates finish
    W->>W: wait until RecordBillOpened finishes
    W->>P: activity SaveInvoice: insert invoice, totals and items, set the row CLOSED (one transaction)
    W->>W: status CLOSED
    opt is_recurring and the period ended (not an early close)
        W->>P: activity OpenNextBill: insert the next OPEN row, set next_bill_id (one transaction)
        W->>T: start the next bill's workflow (RejectDuplicate, already started counts as success)
    end
    W->>W: the workflow completes with the invoice as its result
```

A second close signal changes nothing (R19). If `SaveInvoice` runs twice, Postgres still has one invoice, because the invoice ID is UUIDv5(`invoice:{bill_id}`). The next bill of a recurring chain has ID UUIDv5(`next-bill:{bill_id}`), so a retried `OpenNextBill` opens the same bill (R30).

### 4. Read a bill

```mermaid
sequenceDiagram
    autonumber
    participant C as Caller
    participant A as Fees API
    participant P as Postgres
    participant T as Temporal

    C->>A: GET /bills/{id}
    A->>P: read bill row (no row: 404)
    alt row CLOSED
        A->>P: read the invoice
        A-->>C: 200 closed bill (Temporal is not needed)
    else row OPEN
        A->>T: query get-bill (only a running workflow answers)
        alt workflow running, status OPEN or CLOSING
            T-->>A: line items, totals, status
            A-->>C: 200 bill (OPEN or CLOSING)
        else workflow complete, not found, or status CLOSED
            A->>P: read bill row again
            A-->>C: CLOSED now: 200 from the invoice. Still OPEN: 503 (R24)
        end
    end
```

The API refuses rather than guess. If Postgres fails, the API gives 503. If Temporal is not available, it gives 503, and if Temporal does not answer within the API's 10 s limit, it gives 504. The caller retries.

### 5. Postgres outage during a close

```mermaid
sequenceDiagram
    autonumber
    participant C as Caller
    participant A as Fees API
    participant W as Bill workflow
    participant P as Postgres

    W->>P: activity SaveInvoice
    P--xW: connection refused
    loop retry: 1 s, 2 s, 4 s, ... up to 1 min, no attempt limit
        W->>P: activity SaveInvoice
    end
    C->>A: GET /bills/{id}
    A-->>C: 503 (Postgres not available)
    P-->>W: success
    W->>W: status CLOSED, workflow completes
```

The workflow state is in Temporal, so the outage loses nothing. The bill stays CLOSING and finishes when Postgres is back. The same retries cover `RecordBillOpened` and `ReserveTransaction`. An add line item during the outage waits in `ReserveTransaction`. The API gives 504 after 10 s, and the caller retries with the same key. A close waits for that update. If Temporal is down, the API gives 503 or 504 and nothing changes. The caller sends the same request again with the same key.

### Idempotency

A caller cannot tell a lost request from a lost response. After a timeout or a 503, the fee may or may not be on the bill. The caller must be able to send the request again without the risk of a second charge. So each create and each add-line-item request must have an `Idempotency-Key` header (R3). A retry sends the same key with the same body. The server does the work once, and gives the first result to every later request with that key. A request that the validator rejects leaves no trace, so a retry of it is checked again: a line item rejected for overflow can pass after a later refund.

| Endpoint | Mechanism | Scope of the key |
|---|---|---|
| `POST /bills` | `bill_id` = UUIDv5(customer_id, key). A retry gives the same `bill_id`. The API reads the bill row first, and Temporal's `RejectDuplicate` stops a second run. | one customer |
| `POST /bills/:id/line-items` | The key is the Temporal **update ID**. Temporal keeps the result of each accepted update ID and gives it again. After the close, the invoice keeps each item's key, and the API finds the item in Postgres. | one bill |
| `POST /bills/:id/close`, `GET …` | Idempotent by nature: a second close changes nothing (R19). No key. | |

```mermaid
sequenceDiagram
    autonumber
    participant C as Caller
    participant A as Fees API
    participant T as Temporal
    participant W as Bill workflow

    C->>A: POST /bills/{id}/line-items (key k1, tx-1)
    A->>T: update ID k1
    T->>W: run the update
    W-->>T: line item (added_at 01:54:00)
    T-->>A: line item
    A--xC: response lost (time-out)
    C->>A: POST /bills/{id}/line-items again (key k1, tx-1)
    A->>T: update ID k1
    Note over T: k1 is known. Temporal does not run the update again
    T-->>A: the stored result
    A-->>C: 201 the first line item (added_at 01:54:00)
```

The bill has one line item. The retry gets **201** and the **same body**, with the same `added_at`. A retry gets the response that the first request would have got, so the caller does not need to know whether the first request arrived.

**Same key, different body.** The key identifies one request. It is not a transaction ID that the caller can use again (R12).
- If the first request succeeded, the API compares the stored result with the new body. If they are different, it gives **400** `FailedPrecondition`: the key was used for a different request. The same is true for a create with a different period.
- If the first request failed in the update handler (for example **409** `TransactionExists`), every request with that key gets the same failure, whatever its body. Temporal gives the stored outcome before our code runs. After the close, the same key gets 409 "bill not open" instead. Send the new request with a new key.

**Key and transaction ID guard against different errors.**

| Guard | Stops | Scope |
|---|---|---|
| `Idempotency-Key` | the same request sent again (a retry) | one bill (for create: one customer) |
| `transaction_id` | the same real transaction on two line items, also from two different requests | all bills, for all time (409) |

A client bug that sends one transaction with two new keys still cannot bill it twice.

**Inside the system.** Temporal retries an activity until it succeeds or gives a non-retryable error (such as `TransactionExists`), so every Postgres write is idempotent:
- `RecordBillOpened` inserts the bill row, or does nothing if the row exists.
- `ReserveTransaction` inserts the transaction ID, then checks which bill owns it. A retry for the same bill succeeds.
- `SaveInvoice` uses invoice ID = UUIDv5(`invoice:{bill_id}`). A second run cannot make a second invoice.
- `OpenNextBill` uses next bill ID = UUIDv5(`next-bill:{bill_id}`). It inserts the row or does nothing, and a workflow ID that is already used counts as success.

### Why both stores

The brief asks for Temporal as the store of state, and this design follows it. The honest trade-off: Postgres alone could also store bills and line items. It would use a row lock per bill, unique constraints for keys and transaction IDs, and a cron job for the period end. That design would be simpler, and it would have one source of truth. Temporal pays for itself in the work around the data:

- **Durable time:** period ends, and in a full product grace periods and payment retries ("try again in 3 days"), are timers in code that survive restarts.
- **Steps that must finish:** the close is a sequence of steps that must all happen, also across crashes and outages. In a full product the next step is to collect the money from other systems (ledger, payments), and no single database transaction covers those.
- **One history per bill:** every accepted line item, close signal and activity result (with its attempt count) is in the workflow history until retention ends. That helps audits and debugging.

The cost is two stores that must agree. When they do not (an OPEN row and no running workflow, R24), the API gives 503 rather than a guess. The spec's failure table lists each case.

The spec has every sequence with all its failure paths: Temporal down, Postgres down, a worker crash, a lost response, a late line item, and retention.

## Money

Amounts are **int64 micros** (millionths of the major unit) in the API, the workflow and Postgres (`BIGINT`).

| Type | Why / why not |
|---|---|
| **int64 micros (used)** | Exact, fast, and the same in Go, JSON and Postgres. Six decimals fit FX-rate fees and sub-cent fees. Limit about ±9.2 trillion units; every sum is overflow-checked (R14). |
| int64 minor units | Exact, but two decimals only: no 0.005 USD fee. |
| big integer / decimal string | No limit, but slow, and every operation must parse. Not needed for fees. |
| float | Not exact (0.1 + 0.2 ≠ 0.3). Never for money. |

JavaScript clients lose precision above 2^53 micros (about 9 billion units). Parse with a BigInt-aware JSON reader if you need more.

Totals are per currency (GEL, USD). There is no FX conversion. A total can be negative: a refund can land on a later bill than its charge.

## Tests

```sh
go test ./billing/ ./money/        # workflow (Temporal test suite) and money: no infrastructure
encore test ./...                  # adds the store and API tests against a real Postgres
```

- `billing`: the workflow under Temporal's test environment. It covers multi-currency totals, negative totals, the period-end timer, close by signal, a late line item, an accepted update that finishes before the invoice, idempotency, transaction ID reuse on one bill and across bills, validation, overflow, and invoice save retries.
- `fees`: the store (idempotent writes, concurrent reservations, invoice round trip) and the API with a fake Temporal client that gives the error types of the real SDK (503/504 mapping, R21/R22 create paths, R24 fallbacks, path ID case, key reuse).

## Not in scope

Collecting the money, carrying a negative total to the next bill, checking that a refund matches a real charge, currency conversion, and auth.
