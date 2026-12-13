-- Index of all bills. The state of an OPEN bill lives in its Temporal
-- workflow; this row only finds it. A CLOSED row points at its invoice.
CREATE TABLE bills (
    bill_id      UUID PRIMARY KEY,
    customer_id  TEXT NOT NULL,
    period_start DATE NOT NULL,
    period_end   DATE NOT NULL,
    status       TEXT NOT NULL CHECK (status IN ('OPEN', 'CLOSED')),
    invoice_id   UUID,
    created_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    CHECK ((status = 'CLOSED') = (invoice_id IS NOT NULL))
);
CREATE INDEX bills_customer_status ON bills (customer_id, status, period_start);

-- One row per transaction ID, for all bills and all time (R11).
CREATE TABLE transactions (
    transaction_id UUID PRIMARY KEY,
    bill_id        UUID NOT NULL,
    reserved_at    TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- Invoices never change after the insert (R16).
CREATE TABLE invoices (
    invoice_id   UUID PRIMARY KEY,
    bill_id      UUID NOT NULL UNIQUE,
    customer_id  TEXT NOT NULL,
    period_start DATE NOT NULL,
    period_end   DATE NOT NULL,
    close_reason TEXT NOT NULL,
    closed_at    TIMESTAMPTZ NOT NULL
);

CREATE TABLE invoice_totals (
    invoice_id    UUID NOT NULL REFERENCES invoices (invoice_id),
    currency      TEXT NOT NULL,
    amount_micros BIGINT NOT NULL,
    PRIMARY KEY (invoice_id, currency)
);

CREATE TABLE invoice_line_items (
    invoice_id              UUID NOT NULL REFERENCES invoices (invoice_id),
    position                INT NOT NULL,
    idempotency_key         TEXT NOT NULL,
    transaction_id          UUID NOT NULL,
    transaction_type        TEXT NOT NULL CHECK (transaction_type IN ('CHARGE', 'REFUND')),
    amount_micros           BIGINT NOT NULL CHECK (amount_micros > 0),
    currency                TEXT NOT NULL,
    description             TEXT NOT NULL,
    refunded_transaction_id UUID,
    added_at                TIMESTAMPTZ NOT NULL,
    PRIMARY KEY (invoice_id, position),
    UNIQUE (invoice_id, idempotency_key),
    UNIQUE (transaction_id)
);
