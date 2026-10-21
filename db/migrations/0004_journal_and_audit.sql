-- +goose Up
-- Journal, idempotency, and audit tables (architecture 4.1). Immutability and posting guards are in 0005.

CREATE TABLE ledger.journal_transactions (
    id                        UUID PRIMARY KEY,
    reference                 TEXT NOT NULL UNIQUE,
    kind                      TEXT NOT NULL CHECK (kind IN ('DEPOSIT', 'WITHDRAWAL', 'TRANSFER', 'REVERSAL')),
    currency                  CHAR(3) NOT NULL REFERENCES ledger.currencies (code),
    description               TEXT CHECK (length(description) <= 280),
    reversal_of_id            UUID NULL REFERENCES ledger.journal_transactions (id),
    reversal_reason           TEXT CHECK (length(reversal_reason) BETWEEN 1 AND 280),
    initiated_by_customer_id  UUID NULL REFERENCES ledger.customers (id),
    request_id                TEXT NULL,
    posted_at                 TIMESTAMPTZ NOT NULL,
    CHECK ((kind = 'REVERSAL') = (reversal_of_id IS NOT NULL)),
    CHECK ((kind = 'REVERSAL') = (reversal_reason IS NOT NULL)),
    CHECK (reversal_of_id IS NULL OR reversal_of_id <> id)
);

-- A transaction can be reversed at most once (architecture 11.1, rule 3).
CREATE UNIQUE INDEX journal_transactions_one_reversal
    ON ledger.journal_transactions (reversal_of_id) WHERE reversal_of_id IS NOT NULL;

CREATE TABLE ledger.journal_entries (
    id                      UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    seq                     BIGINT GENERATED ALWAYS AS IDENTITY UNIQUE,
    journal_transaction_id  UUID NOT NULL REFERENCES ledger.journal_transactions (id),
    ledger_account_id       UUID NOT NULL,
    account_id              UUID NULL REFERENCES ledger.accounts (id),
    currency                CHAR(3) NOT NULL,
    direction               TEXT NOT NULL CHECK (direction IN ('DEBIT', 'CREDIT')),
    amount_minor            BIGINT NOT NULL CHECK (amount_minor BETWEEN 1 AND 1000000000000),
    balance_after_minor     BIGINT NULL CHECK (balance_after_minor BETWEEN 0 AND 10000000000000),
    posted_at               TIMESTAMPTZ NOT NULL,
    FOREIGN KEY (ledger_account_id, currency) REFERENCES ledger.ledger_accounts (id, currency),
    CHECK ((account_id IS NULL) = (balance_after_minor IS NULL))
);

CREATE INDEX journal_entries_account_seq ON ledger.journal_entries (account_id, seq);
CREATE INDEX journal_entries_transaction ON ledger.journal_entries (journal_transaction_id);

-- Idempotency outcomes reference immutable rows. No response bodies are stored (decision D25).
CREATE TABLE ledger.idempotency_keys (
    id                      UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    customer_id             UUID NOT NULL REFERENCES ledger.customers (id),
    idempotency_key         TEXT NOT NULL CHECK (idempotency_key ~ '^[!-~]{1,255}$'),
    operation               TEXT NOT NULL CHECK (operation IN ('DEPOSIT', 'WITHDRAWAL', 'TRANSFER', 'REVERSAL')),
    request_fingerprint     CHAR(64) NOT NULL CHECK (request_fingerprint ~ '^[0-9a-f]{64}$'),
    outcome                 TEXT NOT NULL CHECK (outcome IN ('COMPLETED', 'REJECTED')),
    journal_transaction_id  UUID NULL REFERENCES ledger.journal_transactions (id),
    error_code              TEXT NULL,
    created_at              TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (customer_id, idempotency_key),
    CHECK ((outcome = 'COMPLETED') = (journal_transaction_id IS NOT NULL)),
    CHECK ((outcome = 'REJECTED') = (error_code IS NOT NULL))
);

CREATE TABLE ledger.audit_events (
    id                      UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    seq                     BIGINT GENERATED ALWAYS AS IDENTITY UNIQUE,
    occurred_at             TIMESTAMPTZ NOT NULL,
    event_type              TEXT NOT NULL CHECK (event_type IN ('POSTED', 'ACCOUNT_CREATED', 'STATUS_CHANGED')),
    actor_customer_id       UUID NULL,
    journal_transaction_id  UUID NULL REFERENCES ledger.journal_transactions (id),
    account_ids             UUID[] NOT NULL DEFAULT '{}',
    currency                CHAR(3) NULL,
    amount_minor            BIGINT NULL CHECK (amount_minor BETWEEN 1 AND 1000000000000),
    request_id              TEXT NULL,
    details                 JSONB NOT NULL DEFAULT '{}'
);

-- +goose Down
DROP TABLE ledger.audit_events;
DROP TABLE ledger.idempotency_keys;
DROP TABLE ledger.journal_entries;
DROP TABLE ledger.journal_transactions;
