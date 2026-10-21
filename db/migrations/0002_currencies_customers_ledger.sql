-- +goose Up
-- Reference data and ledger classification (architecture 4.1). Runs as ledger_owner (SET ROLE).

CREATE TABLE ledger.currencies (
    code            CHAR(3) PRIMARY KEY CHECK (code ~ '^[A-Z]{3}$'),
    minor_exponent  SMALLINT NOT NULL CHECK (minor_exponent BETWEEN 0 AND 4),
    is_enabled      BOOLEAN NOT NULL DEFAULT true
);

INSERT INTO ledger.currencies (code, minor_exponent) VALUES ('NGN', 2);

CREATE TABLE ledger.customers (
    id          UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    full_name   TEXT NOT NULL CHECK (length(full_name) BETWEEN 1 AND 200),
    email       TEXT NOT NULL UNIQUE CHECK (email = lower(email)),
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE ledger.ledger_accounts (
    id                      UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    code                    TEXT NOT NULL UNIQUE,
    type                    TEXT NOT NULL CHECK (type IN ('ASSET', 'LIABILITY', 'EQUITY', 'REVENUE', 'EXPENSE')),
    normal_balance          TEXT NOT NULL CHECK (normal_balance IN ('DEBIT', 'CREDIT')),
    currency                CHAR(3) NOT NULL REFERENCES ledger.currencies (code),
    customer_owned          BOOLEAN NOT NULL,
    is_settlement_clearing  BOOLEAN NOT NULL DEFAULT false,
    created_at              TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (id, currency),
    CHECK ((type IN ('ASSET', 'EXPENSE')) = (normal_balance = 'DEBIT')),
    CHECK (NOT customer_owned OR type = 'LIABILITY'),
    CHECK (NOT (customer_owned AND is_settlement_clearing))
);

-- At most one settlement clearing account per currency.
CREATE UNIQUE INDEX ledger_accounts_one_clearing_per_currency
    ON ledger.ledger_accounts (currency) WHERE is_settlement_clearing;

INSERT INTO ledger.ledger_accounts (code, type, normal_balance, currency, customer_owned, is_settlement_clearing)
VALUES ('NGN-SETTLEMENT-CLEARING', 'ASSET', 'DEBIT', 'NGN', false, true);

-- +goose Down
DROP TABLE ledger.ledger_accounts;
DROP TABLE ledger.customers;
DROP TABLE ledger.currencies;
