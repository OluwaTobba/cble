-- +goose Up
-- Customer accounts and the balance projection (architecture 4.1). The projection is written only by
-- posting functions (migration 0005 guards it; migration 0009 withholds write privileges from the app).

CREATE TABLE ledger.accounts (
    id                UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    customer_id       UUID NOT NULL REFERENCES ledger.customers (id),
    account_number    CHAR(10) NOT NULL UNIQUE CHECK (account_number ~ '^[0-9]{10}$'),
    currency          CHAR(3) NOT NULL REFERENCES ledger.currencies (code),
    status            TEXT NOT NULL CHECK (status IN ('ACTIVE', 'FROZEN', 'CLOSED')),
    ledger_account_id UUID NOT NULL UNIQUE,
    balance_minor     BIGINT NOT NULL DEFAULT 0 CHECK (balance_minor BETWEEN 0 AND 10000000000000),
    last_posted_at    TIMESTAMPTZ NULL,
    created_at        TIMESTAMPTZ NOT NULL DEFAULT now(),
    closed_at         TIMESTAMPTZ NULL,
    FOREIGN KEY (ledger_account_id, currency) REFERENCES ledger.ledger_accounts (id, currency),
    CHECK (status <> 'CLOSED' OR balance_minor = 0),
    CHECK (balance_minor = 0 OR last_posted_at IS NOT NULL)
);

CREATE INDEX accounts_customer_idx ON ledger.accounts (customer_id);

-- +goose Down
DROP TABLE ledger.accounts;
