-- +goose Up
-- Internal posting functions (architecture 5.1, 5.2). Neither function is executable by ledger_app
-- (migration 0009). Both run as ledger_owner through SECURITY DEFINER.

-- Posts one balanced journal transaction under account locks. Returns the posted timestamp.
-- p_entries is a JSON array of {ledger_account_id, account_id|null, direction, amount_minor}.
-- Error codes are the LG codes in architecture 5.6.
-- +goose StatementBegin
CREATE FUNCTION ledger.post_journal(
    p_journal_id      uuid,
    p_reference       text,
    p_kind            text,
    p_currency        char(3),
    p_description     text,
    p_actor           uuid,
    p_request_id      text,
    p_reversal_of     uuid,
    p_reversal_reason text,
    p_entries         jsonb
) RETURNS timestamptz
LANGUAGE plpgsql SECURITY DEFINER SET search_path = ledger, pg_catalog AS $$
DECLARE
    r               record;
    v_entry         jsonb;
    v_account       ledger.accounts%ROWTYPE;
    v_delta         bigint;
    v_candidate     bigint;
    v_authorized    boolean := false;
    v_posted        timestamptz;
    v_entry_count   integer;
    v_debits        numeric;
    v_credits       numeric;
    v_duplicates    bigint;
BEGIN
    -- Shape checks (LG031, LG014, LG020-class balance failures are raised as LG014 here; the deferred
    -- trigger is the authority for balance at COMMIT).
    IF p_kind NOT IN ('DEPOSIT', 'WITHDRAWAL', 'TRANSFER', 'REVERSAL') THEN
        RAISE EXCEPTION 'unknown kind %', p_kind USING ERRCODE = 'LG014';
    END IF;
    v_entry_count := jsonb_array_length(p_entries);
    IF v_entry_count < 2 OR v_entry_count > 10 THEN
        RAISE EXCEPTION 'entry count % outside 2 to 10', v_entry_count USING ERRCODE = 'LG031';
    END IF;
    SELECT coalesce(sum((e->>'amount_minor')::numeric) FILTER (WHERE e->>'direction' = 'DEBIT'), 0),
           coalesce(sum((e->>'amount_minor')::numeric) FILTER (WHERE e->>'direction' = 'CREDIT'), 0),
           count(e->>'account_id') - count(DISTINCT e->>'account_id')
      INTO v_debits, v_credits, v_duplicates
      FROM jsonb_array_elements(p_entries) AS e;
    IF v_debits <> v_credits THEN
        RAISE EXCEPTION 'posting does not balance' USING ERRCODE = 'LG014';
    END IF;
    IF v_duplicates > 0 THEN
        RAISE EXCEPTION 'two customer entries for one account' USING ERRCODE = 'LG014';
    END IF;

    -- 1. Lock customer accounts one at a time, in ascending id order (architecture 5.2, step 1).
    FOR r IN SELECT DISTINCT (e->>'account_id')::uuid AS id
               FROM jsonb_array_elements(p_entries) AS e
              WHERE e->>'account_id' IS NOT NULL
              ORDER BY 1
    LOOP
        PERFORM 1 FROM ledger.accounts WHERE id = r.id FOR UPDATE;
    END LOOP;

    -- 2. Status, currency, bounds, and funds for each customer entry, under the locks.
    FOR v_entry IN SELECT value FROM jsonb_array_elements(p_entries) LOOP
        IF v_entry->>'account_id' IS NULL THEN
            CONTINUE;
        END IF;
        SELECT * INTO v_account FROM ledger.accounts WHERE id = (v_entry->>'account_id')::uuid;
        IF NOT FOUND THEN
            RAISE EXCEPTION 'account not found' USING ERRCODE = 'LG014';
        END IF;
        IF v_account.status <> 'ACTIVE' THEN
            RAISE EXCEPTION 'account is not active' USING ERRCODE = 'LG010';
        END IF;
        IF v_account.currency <> p_currency THEN
            RAISE EXCEPTION 'account currency differs from transaction currency' USING ERRCODE = 'LG011';
        END IF;
        v_delta := CASE WHEN v_entry->>'direction' = 'CREDIT'
                        THEN (v_entry->>'amount_minor')::bigint
                        ELSE -(v_entry->>'amount_minor')::bigint END;
        v_candidate := v_account.balance_minor + v_delta;
        IF v_candidate < 0 THEN
            RAISE EXCEPTION 'insufficient funds' USING ERRCODE = 'LG012';
        END IF;
        IF v_candidate > 10000000000000 THEN
            RAISE EXCEPTION 'balance limit exceeded' USING ERRCODE = 'LG030';
        END IF;
    END LOOP;

    -- 3. Authorization against the supplied actor (architecture 8.2). NULL actor fails closed.
    IF p_actor IS NULL THEN
        RAISE EXCEPTION 'actor is required' USING ERRCODE = 'LG015';
    END IF;
    IF p_kind = 'DEPOSIT' THEN
        SELECT EXISTS (
            SELECT 1 FROM jsonb_array_elements(p_entries) AS e
              JOIN ledger.accounts a ON a.id = (e->>'account_id')::uuid
             WHERE e->>'direction' = 'CREDIT' AND a.customer_id = p_actor
        ) INTO v_authorized;
    ELSIF p_kind IN ('WITHDRAWAL', 'TRANSFER') THEN
        SELECT EXISTS (
            SELECT 1 FROM jsonb_array_elements(p_entries) AS e
              JOIN ledger.accounts a ON a.id = (e->>'account_id')::uuid
             WHERE e->>'direction' = 'DEBIT' AND a.customer_id = p_actor
        ) INTO v_authorized;
    ELSE
        SELECT EXISTS (
            SELECT 1 FROM jsonb_array_elements(p_entries) AS e
              JOIN ledger.accounts a ON a.id = (e->>'account_id')::uuid
             WHERE a.customer_id = p_actor
        ) INTO v_authorized;
    END IF;
    IF NOT v_authorized THEN
        RAISE EXCEPTION 'actor does not own the accounts for this operation' USING ERRCODE = 'LG015';
    END IF;

    -- 4. Strictly increasing posting time per account (architecture 12.1).
    SELECT greatest(clock_timestamp(),
                    coalesce(max(a.last_posted_at), '-infinity'::timestamptz) + interval '1 microsecond')
      INTO v_posted
      FROM ledger.accounts a
     WHERE a.id IN (SELECT (e->>'account_id')::uuid FROM jsonb_array_elements(p_entries) AS e
                     WHERE e->>'account_id' IS NOT NULL);

    -- 5. Posting marker for the TRG-1 and TRG-2 guards. Transaction-local.
    PERFORM set_config('ledger.posting_id', p_journal_id::text, true);

    -- 6. Header first (foreign keys require it), then entries with balance_after_minor.
    INSERT INTO ledger.journal_transactions (
        id, reference, kind, currency, description, reversal_of_id, reversal_reason,
        initiated_by_customer_id, request_id, posted_at)
    VALUES (
        p_journal_id, p_reference, p_kind, p_currency, p_description, p_reversal_of, p_reversal_reason,
        p_actor, p_request_id, v_posted);

    FOR v_entry IN SELECT value FROM jsonb_array_elements(p_entries) LOOP
        v_delta := CASE WHEN v_entry->>'direction' = 'CREDIT'
                        THEN (v_entry->>'amount_minor')::bigint
                        ELSE -(v_entry->>'amount_minor')::bigint END;
        IF v_entry->>'account_id' IS NULL THEN
            INSERT INTO ledger.journal_entries (
                journal_transaction_id, ledger_account_id, account_id, currency, direction,
                amount_minor, balance_after_minor, posted_at)
            VALUES (
                p_journal_id, (v_entry->>'ledger_account_id')::uuid, NULL, p_currency,
                v_entry->>'direction', (v_entry->>'amount_minor')::bigint, NULL, v_posted);
        ELSE
            SELECT * INTO v_account FROM ledger.accounts WHERE id = (v_entry->>'account_id')::uuid;
            v_candidate := v_account.balance_minor + v_delta;
            INSERT INTO ledger.journal_entries (
                journal_transaction_id, ledger_account_id, account_id, currency, direction,
                amount_minor, balance_after_minor, posted_at)
            VALUES (
                p_journal_id, (v_entry->>'ledger_account_id')::uuid, v_account.id, p_currency,
                v_entry->>'direction', (v_entry->>'amount_minor')::bigint, v_candidate, v_posted);
            -- 7. Projection update, same transaction (architecture 6.5).
            UPDATE ledger.accounts
               SET balance_minor = v_candidate, last_posted_at = v_posted
             WHERE id = v_account.id;
        END IF;
    END LOOP;

    -- 8. Audit event, same transaction.
    INSERT INTO ledger.audit_events (
        occurred_at, event_type, actor_customer_id, journal_transaction_id, account_ids,
        currency, amount_minor, request_id, details)
    VALUES (
        v_posted, 'POSTED', p_actor, p_journal_id,
        ARRAY(SELECT (e->>'account_id')::uuid FROM jsonb_array_elements(p_entries) AS e
               WHERE e->>'account_id' IS NOT NULL),
        p_currency, v_debits::bigint, p_request_id,
        jsonb_build_object('kind', p_kind, 'reference', p_reference));

    RETURN v_posted;
END
$$;
-- +goose StatementEnd

-- Locks the original journal transaction and returns the mirrored entries of a reversal.
-- Returns {"currency": "...", "entries": [...]}. The caller passes entries to post_journal.
-- +goose StatementBegin
CREATE FUNCTION ledger.build_reversal_entries(p_original uuid) RETURNS jsonb
LANGUAGE plpgsql SECURITY DEFINER SET search_path = ledger, pg_catalog AS $$
DECLARE
    v_orig ledger.journal_transactions%ROWTYPE;
BEGIN
    SELECT * INTO v_orig FROM ledger.journal_transactions WHERE id = p_original FOR UPDATE;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'original transaction not found' USING ERRCODE = 'LG017';
    END IF;
    IF v_orig.kind NOT IN ('DEPOSIT', 'WITHDRAWAL', 'TRANSFER') THEN
        RAISE EXCEPTION 'transaction kind % is not reversible', v_orig.kind USING ERRCODE = 'LG016';
    END IF;
    IF EXISTS (SELECT 1 FROM ledger.journal_transactions WHERE reversal_of_id = p_original) THEN
        RAISE EXCEPTION 'transaction already reversed' USING ERRCODE = 'LG013';
    END IF;

    RETURN jsonb_build_object(
        'currency', v_orig.currency,
        'entries', coalesce((
            SELECT jsonb_agg(jsonb_build_object(
                       'ledger_account_id', e.ledger_account_id,
                       'account_id', e.account_id,
                       'direction', CASE e.direction WHEN 'DEBIT' THEN 'CREDIT' ELSE 'DEBIT' END,
                       'amount_minor', e.amount_minor)
                   ORDER BY e.seq)
              FROM ledger.journal_entries e
             WHERE e.journal_transaction_id = p_original
        ), '[]'::jsonb));
END
$$;
-- +goose StatementEnd

-- +goose Down
DROP FUNCTION ledger.build_reversal_entries(uuid);
DROP FUNCTION ledger.post_journal(uuid, text, text, char, text, uuid, text, uuid, text, jsonb);
