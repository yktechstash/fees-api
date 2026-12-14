-- Recurring bills (R29, R30). A recurring bill opens the next monthly cycle
-- when its period ends; the two rows link to each other.
ALTER TABLE bills
    ADD COLUMN is_recurring     BOOLEAN NOT NULL DEFAULT false,
    ADD COLUMN previous_bill_id UUID UNIQUE,
    ADD COLUMN next_bill_id     UUID UNIQUE;
