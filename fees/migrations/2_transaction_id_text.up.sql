-- A Transaction ID is any string of 1 to 255 bytes, not only a UUID (R9).
-- The API checks the length; the CHECKs keep the database safe on their own.
ALTER TABLE transactions
    ALTER COLUMN transaction_id TYPE TEXT,
    ADD CONSTRAINT transactions_transaction_id_len
        CHECK (octet_length(transaction_id) BETWEEN 1 AND 255);

ALTER TABLE invoice_line_items
    ALTER COLUMN transaction_id TYPE TEXT,
    ALTER COLUMN refunded_transaction_id TYPE TEXT,
    ADD CONSTRAINT invoice_line_items_transaction_id_len
        CHECK (octet_length(transaction_id) BETWEEN 1 AND 255),
    ADD CONSTRAINT invoice_line_items_refunded_transaction_id_len
        CHECK (octet_length(refunded_transaction_id) BETWEEN 1 AND 255);
