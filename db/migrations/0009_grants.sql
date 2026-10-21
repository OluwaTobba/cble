-- +goose Up
-- Least-privilege grants (architecture 15.1, 15.4). Everything is withdrawn from PUBLIC first, then granted
-- explicitly. ledger_app can read ledger tables, insert customers, and execute three public functions.
-- It cannot write journal, audit, account, ledger-account, or idempotency tables directly, and it cannot
-- execute post_journal or build_reversal_entries.

REVOKE ALL ON ALL TABLES IN SCHEMA ledger FROM PUBLIC;
REVOKE ALL ON ALL SEQUENCES IN SCHEMA ledger FROM PUBLIC;
REVOKE ALL ON ALL FUNCTIONS IN SCHEMA ledger FROM PUBLIC;

-- Read access for the application and the reconciliation role.
GRANT SELECT ON ALL TABLES IN SCHEMA ledger TO ledger_app, ledger_readonly;

-- The only direct write the application makes: creating a customer. Email uniqueness is enforced by the table.
GRANT INSERT ON ledger.customers TO ledger_app;

-- The application's functions. Nothing else is executable by ledger_app.
GRANT EXECUTE ON FUNCTION ledger.submit_money_request(uuid, text, text, text, char, text, uuid, text, jsonb)
    TO ledger_app;
GRANT EXECUTE ON FUNCTION ledger.create_account(uuid, uuid, char) TO ledger_app;
GRANT EXECUTE ON FUNCTION ledger.change_account_status(uuid, uuid, text, text) TO ledger_app;

-- +goose Down
REVOKE EXECUTE ON FUNCTION ledger.change_account_status(uuid, uuid, text, text) FROM ledger_app;
REVOKE EXECUTE ON FUNCTION ledger.create_account(uuid, uuid, char) FROM ledger_app;
REVOKE EXECUTE ON FUNCTION ledger.submit_money_request(uuid, text, text, text, char, text, uuid, text, jsonb)
    FROM ledger_app;
REVOKE INSERT ON ledger.customers FROM ledger_app;
REVOKE SELECT ON ALL TABLES IN SCHEMA ledger FROM ledger_app, ledger_readonly;
