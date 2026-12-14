# Fees API

A fees API built with [Encore](https://encore.dev) and [Temporal](https://temporal.io). Each bill is one Temporal workflow. The workflow opens at the start of a billing period, accrues charges and refunds, and closes into an invoice. The close happens when the period ends or when a caller asks for it.

- **Spec:** [`docs/spec.html`](docs/spec.html) has rules R1–R28, the API, sequence diagrams with every failure path, and a failure and recovery table. It is written in ASD-STE100 Simplified Technical English. A rendered copy is at https://claude.ai/artifact/Gs7skQayjkQP8SQnpn6B5b.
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
```

| Endpoint | Success | Errors |
|---|---|---|
| `POST /bills` | 201 | 400 body not valid, or same key with a different period (FailedPrecondition); 503 Temporal or Postgres not available, or row OPEN and workflow not running (R24); 504 time limit |
| `POST /bills/:id/line-items` | 201 | 400 body not valid, or same key with a different body; 404 no bill, or ID not a UUID; 409 bill not open, or transaction ID used; 503 Temporal or Postgres not available, or row OPEN and workflow not running; 504 time limit |
| `POST /bills/:id/close` | 202 | 404 no bill, or ID not a UUID; 503 Temporal or Postgres not available, or row OPEN and workflow not running; 504 time limit |
| `GET /bills/:id` | 200 | 404 no bill, or ID not a UUID; 503 Temporal or Postgres not available, or row OPEN and workflow not running; 504 time limit |
| `GET /bills?customer_id=&status=` | 200 | 400 `customer_id` missing or `status` not OPEN/CLOSED; 503 Postgres not available |
| `GET /invoices/:id` | 200 | 404 no invoice, or ID not a UUID; 503 Postgres not available |

On 503 or 504, send the same request again with the same Idempotency-Key. A path ID is a UUID in any case; the API uses its lower-case form.

## Design in one screen

```
caller ──REST──▶ Fees API (Encore) ──start / update / signal / query──▶ Bill workflow (Temporal)
                     │                                                        │ activities
                     └──────────── read closed bills ───▶ Postgres ◀──────────┘ (index, transaction IDs, invoices)
```

- **Temporal is the store of state for an open bill.** Line items and totals live in the workflow. The API reads them with the `get-bill` query.
- **Add line item = update** (`add-line-item`). Its validator rejects bad requests before they reach history. Handlers run one at a time under a workflow mutex. The idempotency key is the update ID.
- **Close = signal** (`close-bill`), or a durable timer at 00:00 UTC after `period_end`. On close the workflow goes CLOSING, so new updates are rejected. It waits for accepted updates to finish, then writes the invoice to Postgres in one transaction and completes.
- **Postgres** holds three things: an index row per bill (for lists, and for reads after Temporal's retention deletes a closed workflow), one row per transaction ID (each ID is used once, on all bills), and the invoices. Every write is idempotent, because Temporal retries activities.
- **Idempotency.** `bill_id` = UUIDv5(customer_id, key), so a retried create finds the same workflow. A retried add gives the first line item, even after the bill closed, because the invoice keeps each item's key. A reused key with a different body gives 400.

The spec has the full sequence diagrams, including failures: Temporal down, Postgres down, a worker crash, a lost response, a late line item, and retention.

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

Collecting the money, carrying a negative total to the next bill, checking that a refund matches a real charge, separate bills per category or currency, currency conversion, and auth.
