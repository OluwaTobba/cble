-- +goose Up
-- Phase 2 baseline. Creates no ledger objects. The schema "ledger" is created by the
-- bootstrap script, owned by ledger_owner (architecture section 15.2). The statement below
-- only proves the migration path runs under the owner role.
SELECT 1;

-- +goose Down
SELECT 1;
