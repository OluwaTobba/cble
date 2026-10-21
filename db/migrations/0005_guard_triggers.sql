-- +goose Up
-- Immutability and posting guards (architecture 5.3, TRG-1 to TRG-6). Every trigger is ENABLE ALWAYS, so
-- it still fires under session_replication_role = replica (decision D19). Trigger functions pin search_path.

-- The posting marker is set by post_journal with set_config(..., true), so it is transaction-local.
-- After the transaction ends, current_setting returns '' (the placeholder default), so an empty value
-- means "no posting in progress".
-- +goose StatementBegin
CREATE FUNCTION ledger.posting_marker() RETURNS text
LANGUAGE sql STABLE SET search_path = ledger, pg_catalog AS $$
    SELECT NULLIF(current_setting('ledger.posting_id', true), '')
$$;
-- +goose StatementEnd

-- TRG-1: a header may only be inserted by the posting in progress for that header.
-- +goose StatementBegin
CREATE FUNCTION ledger.guard_journal_transaction_insert() RETURNS trigger
LANGUAGE plpgsql SET search_path = ledger, pg_catalog AS $$
BEGIN
    IF ledger.posting_marker() IS DISTINCT FROM NEW.id::text THEN
        RAISE EXCEPTION 'journal transaction written outside a posting' USING ERRCODE = 'LG002';
    END IF;
    RETURN NEW;
END
$$;
-- +goose StatementEnd

-- TRG-2: an entry must belong to the posting in progress, map to the right ledger account,
-- and use the header's currency.
-- +goose StatementBegin
CREATE FUNCTION ledger.guard_journal_entry_insert() RETURNS trigger
LANGUAGE plpgsql SET search_path = ledger, pg_catalog AS $$
DECLARE
    v_customer_owned  boolean;
    v_clearing        boolean;
    v_account_ledger  uuid;
    v_header_currency char(3);
BEGIN
    IF ledger.posting_marker() IS DISTINCT FROM NEW.journal_transaction_id::text THEN
        RAISE EXCEPTION 'journal entry written outside a posting' USING ERRCODE = 'LG002';
    END IF;

    SELECT customer_owned, is_settlement_clearing
      INTO v_customer_owned, v_clearing
      FROM ledger.ledger_accounts
     WHERE id = NEW.ledger_account_id;

    IF v_customer_owned THEN
        IF NEW.account_id IS NULL THEN
            RAISE EXCEPTION 'customer ledger entry has no account' USING ERRCODE = 'LG014';
        END IF;
        SELECT ledger_account_id INTO v_account_ledger FROM ledger.accounts WHERE id = NEW.account_id;
        IF v_account_ledger IS DISTINCT FROM NEW.ledger_account_id THEN
            RAISE EXCEPTION 'entry account does not own its ledger account' USING ERRCODE = 'LG014';
        END IF;
    ELSIF NEW.account_id IS NOT NULL OR NOT v_clearing THEN
        RAISE EXCEPTION 'system entry must use the settlement clearing account without an account'
            USING ERRCODE = 'LG014';
    END IF;

    SELECT currency INTO v_header_currency FROM ledger.journal_transactions WHERE id = NEW.journal_transaction_id;
    IF NEW.currency IS DISTINCT FROM v_header_currency THEN
        RAISE EXCEPTION 'entry currency differs from transaction currency' USING ERRCODE = 'LG011';
    END IF;
    RETURN NEW;
END
$$;
-- +goose StatementEnd

-- TRG-3 and TRG-4 (rows and statements) and TRG-6: posted history cannot be changed or removed.
-- +goose StatementBegin
CREATE FUNCTION ledger.forbid_change() RETURNS trigger
LANGUAGE plpgsql SET search_path = ledger, pg_catalog AS $$
BEGIN
    RAISE EXCEPTION 'table % is immutable (% attempted)', TG_TABLE_NAME, TG_OP USING ERRCODE = 'LG001';
    RETURN NULL;
END
$$;
-- +goose StatementEnd

-- TRG-5: balance and last-posted time change only inside a posting.
-- +goose StatementBegin
CREATE FUNCTION ledger.guard_account_projection() RETURNS trigger
LANGUAGE plpgsql SET search_path = ledger, pg_catalog AS $$
BEGIN
    IF (NEW.balance_minor IS DISTINCT FROM OLD.balance_minor
        OR NEW.last_posted_at IS DISTINCT FROM OLD.last_posted_at)
       AND ledger.posting_marker() IS NULL THEN
        RAISE EXCEPTION 'account projection changed outside a posting' USING ERRCODE = 'LG003';
    END IF;
    RETURN NEW;
END
$$;
-- +goose StatementEnd

-- journal_transactions
CREATE TRIGGER journal_transactions_marker BEFORE INSERT ON ledger.journal_transactions
    FOR EACH ROW EXECUTE FUNCTION ledger.guard_journal_transaction_insert();
CREATE TRIGGER journal_transactions_immutable BEFORE UPDATE OR DELETE ON ledger.journal_transactions
    FOR EACH ROW EXECUTE FUNCTION ledger.forbid_change();
CREATE TRIGGER journal_transactions_no_truncate BEFORE TRUNCATE ON ledger.journal_transactions
    FOR EACH STATEMENT EXECUTE FUNCTION ledger.forbid_change();
ALTER TABLE ledger.journal_transactions ENABLE ALWAYS TRIGGER journal_transactions_marker;
ALTER TABLE ledger.journal_transactions ENABLE ALWAYS TRIGGER journal_transactions_immutable;
ALTER TABLE ledger.journal_transactions ENABLE ALWAYS TRIGGER journal_transactions_no_truncate;

-- journal_entries
CREATE TRIGGER journal_entries_guard BEFORE INSERT ON ledger.journal_entries
    FOR EACH ROW EXECUTE FUNCTION ledger.guard_journal_entry_insert();
CREATE TRIGGER journal_entries_immutable BEFORE UPDATE OR DELETE ON ledger.journal_entries
    FOR EACH ROW EXECUTE FUNCTION ledger.forbid_change();
CREATE TRIGGER journal_entries_no_truncate BEFORE TRUNCATE ON ledger.journal_entries
    FOR EACH STATEMENT EXECUTE FUNCTION ledger.forbid_change();
ALTER TABLE ledger.journal_entries ENABLE ALWAYS TRIGGER journal_entries_guard;
ALTER TABLE ledger.journal_entries ENABLE ALWAYS TRIGGER journal_entries_immutable;
ALTER TABLE ledger.journal_entries ENABLE ALWAYS TRIGGER journal_entries_no_truncate;

-- audit_events
CREATE TRIGGER audit_events_immutable BEFORE UPDATE OR DELETE ON ledger.audit_events
    FOR EACH ROW EXECUTE FUNCTION ledger.forbid_change();
CREATE TRIGGER audit_events_no_truncate BEFORE TRUNCATE ON ledger.audit_events
    FOR EACH STATEMENT EXECUTE FUNCTION ledger.forbid_change();
ALTER TABLE ledger.audit_events ENABLE ALWAYS TRIGGER audit_events_immutable;
ALTER TABLE ledger.audit_events ENABLE ALWAYS TRIGGER audit_events_no_truncate;

-- idempotency_keys
CREATE TRIGGER idempotency_keys_immutable BEFORE UPDATE OR DELETE ON ledger.idempotency_keys
    FOR EACH ROW EXECUTE FUNCTION ledger.forbid_change();
CREATE TRIGGER idempotency_keys_no_truncate BEFORE TRUNCATE ON ledger.idempotency_keys
    FOR EACH STATEMENT EXECUTE FUNCTION ledger.forbid_change();
ALTER TABLE ledger.idempotency_keys ENABLE ALWAYS TRIGGER idempotency_keys_immutable;
ALTER TABLE ledger.idempotency_keys ENABLE ALWAYS TRIGGER idempotency_keys_no_truncate;

-- ledger_accounts
CREATE TRIGGER ledger_accounts_immutable BEFORE UPDATE OR DELETE ON ledger.ledger_accounts
    FOR EACH ROW EXECUTE FUNCTION ledger.forbid_change();
CREATE TRIGGER ledger_accounts_no_truncate BEFORE TRUNCATE ON ledger.ledger_accounts
    FOR EACH STATEMENT EXECUTE FUNCTION ledger.forbid_change();
ALTER TABLE ledger.ledger_accounts ENABLE ALWAYS TRIGGER ledger_accounts_immutable;
ALTER TABLE ledger.ledger_accounts ENABLE ALWAYS TRIGGER ledger_accounts_no_truncate;

-- accounts: projection guard (TRG-5) and no delete (TRG-6)
CREATE TRIGGER accounts_projection_guard BEFORE UPDATE ON ledger.accounts
    FOR EACH ROW EXECUTE FUNCTION ledger.guard_account_projection();
CREATE TRIGGER accounts_no_delete BEFORE DELETE ON ledger.accounts
    FOR EACH ROW EXECUTE FUNCTION ledger.forbid_change();
CREATE TRIGGER accounts_no_truncate BEFORE TRUNCATE ON ledger.accounts
    FOR EACH STATEMENT EXECUTE FUNCTION ledger.forbid_change();
ALTER TABLE ledger.accounts ENABLE ALWAYS TRIGGER accounts_projection_guard;
ALTER TABLE ledger.accounts ENABLE ALWAYS TRIGGER accounts_no_delete;
ALTER TABLE ledger.accounts ENABLE ALWAYS TRIGGER accounts_no_truncate;

-- +goose Down
DROP TRIGGER accounts_no_truncate ON ledger.accounts;
DROP TRIGGER accounts_no_delete ON ledger.accounts;
DROP TRIGGER accounts_projection_guard ON ledger.accounts;
DROP TRIGGER ledger_accounts_no_truncate ON ledger.ledger_accounts;
DROP TRIGGER ledger_accounts_immutable ON ledger.ledger_accounts;
DROP TRIGGER idempotency_keys_no_truncate ON ledger.idempotency_keys;
DROP TRIGGER idempotency_keys_immutable ON ledger.idempotency_keys;
DROP TRIGGER audit_events_no_truncate ON ledger.audit_events;
DROP TRIGGER audit_events_immutable ON ledger.audit_events;
DROP TRIGGER journal_entries_no_truncate ON ledger.journal_entries;
DROP TRIGGER journal_entries_immutable ON ledger.journal_entries;
DROP TRIGGER journal_entries_guard ON ledger.journal_entries;
DROP TRIGGER journal_transactions_no_truncate ON ledger.journal_transactions;
DROP TRIGGER journal_transactions_immutable ON ledger.journal_transactions;
DROP TRIGGER journal_transactions_marker ON ledger.journal_transactions;
DROP FUNCTION ledger.guard_account_projection();
DROP FUNCTION ledger.forbid_change();
DROP FUNCTION ledger.guard_journal_entry_insert();
DROP FUNCTION ledger.guard_journal_transaction_insert();
DROP FUNCTION ledger.posting_marker();
