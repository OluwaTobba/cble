-- +goose Up
-- Deferred balance checks (architecture 5.3, TRG-7 and TRG-8). They run at COMMIT, after every row of the
-- transaction is visible, so a transaction is inserted row by row and validated once.

-- +goose StatementBegin
CREATE FUNCTION ledger.assert_balanced(p_journal uuid) RETURNS void
LANGUAGE plpgsql SET search_path = ledger, pg_catalog AS $$
DECLARE
    v_entries   bigint;
    v_debits    numeric;
    v_credits   numeric;
    v_bad_ccy   bigint;
    v_duplicate bigint;
BEGIN
    SELECT count(e.id),
           coalesce(sum(e.amount_minor) FILTER (WHERE e.direction = 'DEBIT'), 0)::numeric,
           coalesce(sum(e.amount_minor) FILTER (WHERE e.direction = 'CREDIT'), 0)::numeric,
           count(e.id) FILTER (WHERE e.currency <> j.currency),
           count(e.account_id) - count(DISTINCT e.account_id)
      INTO v_entries, v_debits, v_credits, v_bad_ccy, v_duplicate
      FROM ledger.journal_transactions j
      LEFT JOIN ledger.journal_entries e ON e.journal_transaction_id = j.id
     WHERE j.id = p_journal;

    IF v_entries < 2 OR v_entries > 10 THEN
        RAISE EXCEPTION 'journal % has % entries (need 2 to 10)', p_journal, v_entries USING ERRCODE = 'LG020';
    END IF;
    IF v_debits <> v_credits THEN
        RAISE EXCEPTION 'journal % does not balance (debits %, credits %)', p_journal, v_debits, v_credits
            USING ERRCODE = 'LG020';
    END IF;
    IF v_bad_ccy > 0 THEN
        RAISE EXCEPTION 'journal % mixes currencies', p_journal USING ERRCODE = 'LG020';
    END IF;
    IF v_duplicate > 0 THEN
        RAISE EXCEPTION 'journal % has two customer entries for one account', p_journal USING ERRCODE = 'LG020';
    END IF;
END
$$;
-- +goose StatementEnd

-- +goose StatementBegin
-- SECURITY DEFINER: deferred triggers run at COMMIT, after the posting function has returned, so they run as the
-- session user (ledger_app for the API). They must still reach assert_balanced, which only the owner may execute.
CREATE FUNCTION ledger.check_transaction_balance() RETURNS trigger
LANGUAGE plpgsql SECURITY DEFINER SET search_path = ledger, pg_catalog AS $$
BEGIN
    PERFORM ledger.assert_balanced(NEW.id);
    RETURN NULL;
END
$$;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE FUNCTION ledger.check_entry_balance() RETURNS trigger
LANGUAGE plpgsql SECURITY DEFINER SET search_path = ledger, pg_catalog AS $$
BEGIN
    PERFORM ledger.assert_balanced(NEW.journal_transaction_id);
    RETURN NULL;
END
$$;
-- +goose StatementEnd

CREATE CONSTRAINT TRIGGER journal_transactions_balanced
    AFTER INSERT ON ledger.journal_transactions
    DEFERRABLE INITIALLY DEFERRED
    FOR EACH ROW EXECUTE FUNCTION ledger.check_transaction_balance();

CREATE CONSTRAINT TRIGGER journal_entries_balanced
    AFTER INSERT ON ledger.journal_entries
    DEFERRABLE INITIALLY DEFERRED
    FOR EACH ROW EXECUTE FUNCTION ledger.check_entry_balance();

ALTER TABLE ledger.journal_transactions ENABLE ALWAYS TRIGGER journal_transactions_balanced;
ALTER TABLE ledger.journal_entries ENABLE ALWAYS TRIGGER journal_entries_balanced;

-- +goose Down
DROP TRIGGER journal_entries_balanced ON ledger.journal_entries;
DROP TRIGGER journal_transactions_balanced ON ledger.journal_transactions;
DROP FUNCTION ledger.check_entry_balance();
DROP FUNCTION ledger.check_transaction_balance();
DROP FUNCTION ledger.assert_balanced(uuid);
