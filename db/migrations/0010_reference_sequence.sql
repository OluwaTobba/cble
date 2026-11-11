-- +goose Up
-- Transaction references come from a sequence. Migration 0008 built them from 8 random hex characters (32 bits).
-- By the birthday bound, about 100,000 transactions make a collision likely, and a collision fails the unlucky
-- request with 23505 on journal_transactions_reference_key. The stress test reached it at about 104,000 rows.
-- CREATE OR REPLACE keeps the owner and the EXECUTE grant to ledger_app from migration 0009.

CREATE SEQUENCE ledger.transaction_reference_seq AS bigint START WITH 1 INCREMENT BY 1 NO CYCLE;

-- +goose StatementBegin
CREATE OR REPLACE FUNCTION ledger.submit_money_request(
    p_actor            uuid,
    p_idempotency_key  text,
    p_request_id       text,
    p_kind             text,
    p_currency         char(3),
    p_description      text,
    p_reversal_of      uuid,
    p_reversal_reason  text,
    p_entries          jsonb
) RETURNS jsonb
LANGUAGE plpgsql SECURITY DEFINER SET search_path = ledger, pg_catalog AS $$
DECLARE
    v_fingerprint  text;
    v_row          ledger.idempotency_keys%ROWTYPE;
    v_journal      uuid := gen_random_uuid();
    v_reference    text;
    v_seq          text;
    v_currency     char(3);
    v_entries      jsonb;
    v_built        jsonb;
    v_state        text;
    v_amount_bad   boolean;
BEGIN
    -- 1. Input validation that does not depend on ledger state. Failures here are NOT stored (architecture 7.4).
    IF p_actor IS NULL THEN
        RAISE EXCEPTION 'actor is required' USING ERRCODE = 'LG015';
    END IF;
    IF NOT EXISTS (SELECT 1 FROM ledger.customers WHERE id = p_actor) THEN
        RAISE EXCEPTION 'unknown customer' USING ERRCODE = 'LG015';
    END IF;
    IF p_idempotency_key IS NULL OR p_idempotency_key !~ '^[!-~]{1,255}$' THEN
        RAISE EXCEPTION 'invalid idempotency key' USING ERRCODE = 'LG033';
    END IF;
    IF p_kind NOT IN ('DEPOSIT', 'WITHDRAWAL', 'TRANSFER', 'REVERSAL') THEN
        RAISE EXCEPTION 'unknown kind' USING ERRCODE = 'LG014';
    END IF;

    IF p_kind = 'REVERSAL' THEN
        IF p_reversal_of IS NULL OR p_reversal_reason IS NULL
           OR length(p_reversal_reason) NOT BETWEEN 1 AND 280 OR p_entries IS NOT NULL THEN
            RAISE EXCEPTION 'reversal requires an original transaction and a reason' USING ERRCODE = 'LG014';
        END IF;
    ELSE
        IF NOT EXISTS (SELECT 1 FROM ledger.currencies WHERE code = p_currency AND is_enabled) THEN
            RAISE EXCEPTION 'unsupported currency' USING ERRCODE = 'LG014';
        END IF;
        IF jsonb_typeof(p_entries) IS DISTINCT FROM 'array'
           OR jsonb_array_length(p_entries) NOT BETWEEN 2 AND 10 THEN
            RAISE EXCEPTION 'entry count outside 2 to 10' USING ERRCODE = 'LG031';
        END IF;
        SELECT bool_or((e->>'amount_minor')::numeric NOT BETWEEN 1 AND 1000000000000)
          INTO v_amount_bad
          FROM jsonb_array_elements(p_entries) AS e;
        IF v_amount_bad THEN
            RAISE EXCEPTION 'entry amount outside 1 to 10^12' USING ERRCODE = 'LG032';
        END IF;
        IF (SELECT coalesce(sum((e->>'amount_minor')::numeric) FILTER (WHERE e->>'direction' = 'DEBIT'), 0)
                  - coalesce(sum((e->>'amount_minor')::numeric) FILTER (WHERE e->>'direction' = 'CREDIT'), 0)
              FROM jsonb_array_elements(p_entries) AS e) <> 0 THEN
            RAISE EXCEPTION 'entries do not balance' USING ERRCODE = 'LG014';
        END IF;
        IF (SELECT count(e->>'account_id') - count(DISTINCT e->>'account_id')
              FROM jsonb_array_elements(p_entries) AS e) > 0 THEN
            RAISE EXCEPTION 'two customer entries for one account' USING ERRCODE = 'LG014';
        END IF;
    END IF;

    -- 2. Serialize requests with the same (actor, key). Transaction-scoped; released at COMMIT or ROLLBACK.
    PERFORM pg_advisory_xact_lock(hashtextextended(p_actor::text || ':' || p_idempotency_key, 0));

    -- 3. Fingerprint over the financial inputs (decision D26). Entries are canonical jsonb text.
    v_fingerprint := encode(sha256(convert_to(concat_ws(E'\x1f',
        p_kind,
        coalesce(p_currency::text, ''),
        coalesce(p_description, ''),
        coalesce(p_reversal_of::text, ''),
        coalesce(p_reversal_reason, ''),
        coalesce(p_entries::text, '')), 'UTF8')), 'hex');

    -- 4. Existing outcome for this (actor, key).
    SELECT * INTO v_row FROM ledger.idempotency_keys
     WHERE customer_id = p_actor AND idempotency_key = p_idempotency_key;
    IF FOUND THEN
        IF v_row.request_fingerprint <> v_fingerprint THEN
            RETURN jsonb_build_object('status', 'KEY_REUSED', 'replayed', false,
                                      'journal_transaction_id', NULL, 'error_code', NULL);
        END IF;
        IF v_row.outcome = 'COMPLETED' THEN
            RETURN jsonb_build_object('status', 'COMPLETED', 'replayed', true,
                                      'journal_transaction_id', v_row.journal_transaction_id, 'error_code', NULL);
        END IF;
        RETURN jsonb_build_object('status', 'REJECTED', 'replayed', true,
                                  'journal_transaction_id', NULL, 'error_code', v_row.error_code);
    END IF;

    -- 5. New request. Business rejections are stored; anything else aborts the statement and stores nothing.
    -- The reference comes from a sequence, so two transactions can never share one. It is at least 10 digits, which
    -- no earlier 8 character random reference can equal. Rolled-back requests leave gaps, which is acceptable.
    v_seq := nextval('ledger.transaction_reference_seq')::text;
    v_reference := 'TXN-' || to_char(now() AT TIME ZONE 'UTC', 'YYYY') || '-'
                   || repeat('0', greatest(0, 10 - length(v_seq))) || v_seq;
    BEGIN
        IF p_kind = 'REVERSAL' THEN
            v_built := ledger.build_reversal_entries(p_reversal_of);
            v_currency := (v_built->>'currency')::char(3);
            v_entries := v_built->'entries';
        ELSE
            v_currency := p_currency;
            v_entries := p_entries;
        END IF;

        PERFORM ledger.post_journal(v_journal, v_reference, p_kind, v_currency, p_description,
                                    p_actor, p_request_id, p_reversal_of, p_reversal_reason, v_entries);

        INSERT INTO ledger.idempotency_keys (customer_id, idempotency_key, operation, request_fingerprint,
                                             outcome, journal_transaction_id)
        VALUES (p_actor, p_idempotency_key, p_kind, v_fingerprint, 'COMPLETED', v_journal);

        RETURN jsonb_build_object('status', 'COMPLETED', 'replayed', false,
                                  'journal_transaction_id', v_journal, 'error_code', NULL);
    EXCEPTION
        WHEN SQLSTATE 'LG010' OR SQLSTATE 'LG011' OR SQLSTATE 'LG012' OR SQLSTATE 'LG013'
          OR SQLSTATE 'LG014' OR SQLSTATE 'LG015' OR SQLSTATE 'LG016' OR SQLSTATE 'LG017'
          OR SQLSTATE 'LG030' THEN
            GET STACKED DIAGNOSTICS v_state = RETURNED_SQLSTATE;
            INSERT INTO ledger.idempotency_keys (customer_id, idempotency_key, operation, request_fingerprint,
                                                 outcome, error_code)
            VALUES (p_actor, p_idempotency_key, p_kind, v_fingerprint, 'REJECTED', v_state);
            RETURN jsonb_build_object('status', 'REJECTED', 'replayed', false,
                                      'journal_transaction_id', NULL, 'error_code', v_state);
    END;
END
$$;
-- +goose StatementEnd

-- +goose Down
-- Restore the migration 0008 body exactly, then drop the sequence.
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION ledger.submit_money_request(
    p_actor            uuid,
    p_idempotency_key  text,
    p_request_id       text,
    p_kind             text,
    p_currency         char(3),
    p_description      text,
    p_reversal_of      uuid,
    p_reversal_reason  text,
    p_entries          jsonb
) RETURNS jsonb
LANGUAGE plpgsql SECURITY DEFINER SET search_path = ledger, pg_catalog AS $$
DECLARE
    v_fingerprint  text;
    v_row          ledger.idempotency_keys%ROWTYPE;
    v_journal      uuid := gen_random_uuid();
    v_reference    text;
    v_currency     char(3);
    v_entries      jsonb;
    v_built        jsonb;
    v_state        text;
    v_amount_bad   boolean;
BEGIN
    -- 1. Input validation that does not depend on ledger state. Failures here are NOT stored (architecture 7.4).
    IF p_actor IS NULL THEN
        RAISE EXCEPTION 'actor is required' USING ERRCODE = 'LG015';
    END IF;
    IF NOT EXISTS (SELECT 1 FROM ledger.customers WHERE id = p_actor) THEN
        RAISE EXCEPTION 'unknown customer' USING ERRCODE = 'LG015';
    END IF;
    IF p_idempotency_key IS NULL OR p_idempotency_key !~ '^[!-~]{1,255}$' THEN
        RAISE EXCEPTION 'invalid idempotency key' USING ERRCODE = 'LG033';
    END IF;
    IF p_kind NOT IN ('DEPOSIT', 'WITHDRAWAL', 'TRANSFER', 'REVERSAL') THEN
        RAISE EXCEPTION 'unknown kind' USING ERRCODE = 'LG014';
    END IF;

    IF p_kind = 'REVERSAL' THEN
        IF p_reversal_of IS NULL OR p_reversal_reason IS NULL
           OR length(p_reversal_reason) NOT BETWEEN 1 AND 280 OR p_entries IS NOT NULL THEN
            RAISE EXCEPTION 'reversal requires an original transaction and a reason' USING ERRCODE = 'LG014';
        END IF;
    ELSE
        IF NOT EXISTS (SELECT 1 FROM ledger.currencies WHERE code = p_currency AND is_enabled) THEN
            RAISE EXCEPTION 'unsupported currency' USING ERRCODE = 'LG014';
        END IF;
        IF jsonb_typeof(p_entries) IS DISTINCT FROM 'array'
           OR jsonb_array_length(p_entries) NOT BETWEEN 2 AND 10 THEN
            RAISE EXCEPTION 'entry count outside 2 to 10' USING ERRCODE = 'LG031';
        END IF;
        SELECT bool_or((e->>'amount_minor')::numeric NOT BETWEEN 1 AND 1000000000000)
          INTO v_amount_bad
          FROM jsonb_array_elements(p_entries) AS e;
        IF v_amount_bad THEN
            RAISE EXCEPTION 'entry amount outside 1 to 10^12' USING ERRCODE = 'LG032';
        END IF;
        IF (SELECT coalesce(sum((e->>'amount_minor')::numeric) FILTER (WHERE e->>'direction' = 'DEBIT'), 0)
                  - coalesce(sum((e->>'amount_minor')::numeric) FILTER (WHERE e->>'direction' = 'CREDIT'), 0)
              FROM jsonb_array_elements(p_entries) AS e) <> 0 THEN
            RAISE EXCEPTION 'entries do not balance' USING ERRCODE = 'LG014';
        END IF;
        IF (SELECT count(e->>'account_id') - count(DISTINCT e->>'account_id')
              FROM jsonb_array_elements(p_entries) AS e) > 0 THEN
            RAISE EXCEPTION 'two customer entries for one account' USING ERRCODE = 'LG014';
        END IF;
    END IF;

    -- 2. Serialize requests with the same (actor, key). Transaction-scoped; released at COMMIT or ROLLBACK.
    PERFORM pg_advisory_xact_lock(hashtextextended(p_actor::text || ':' || p_idempotency_key, 0));

    -- 3. Fingerprint over the financial inputs (decision D26). Entries are canonical jsonb text.
    v_fingerprint := encode(sha256(convert_to(concat_ws(E'\x1f',
        p_kind,
        coalesce(p_currency::text, ''),
        coalesce(p_description, ''),
        coalesce(p_reversal_of::text, ''),
        coalesce(p_reversal_reason, ''),
        coalesce(p_entries::text, '')), 'UTF8')), 'hex');

    -- 4. Existing outcome for this (actor, key).
    SELECT * INTO v_row FROM ledger.idempotency_keys
     WHERE customer_id = p_actor AND idempotency_key = p_idempotency_key;
    IF FOUND THEN
        IF v_row.request_fingerprint <> v_fingerprint THEN
            RETURN jsonb_build_object('status', 'KEY_REUSED', 'replayed', false,
                                      'journal_transaction_id', NULL, 'error_code', NULL);
        END IF;
        IF v_row.outcome = 'COMPLETED' THEN
            RETURN jsonb_build_object('status', 'COMPLETED', 'replayed', true,
                                      'journal_transaction_id', v_row.journal_transaction_id, 'error_code', NULL);
        END IF;
        RETURN jsonb_build_object('status', 'REJECTED', 'replayed', true,
                                  'journal_transaction_id', NULL, 'error_code', v_row.error_code);
    END IF;

    -- 5. New request. Business rejections are stored; anything else aborts the statement and stores nothing.
    v_reference := 'TXN-' || to_char(now() AT TIME ZONE 'UTC', 'YYYY') || '-'
                   || upper(substr(replace(gen_random_uuid()::text, '-', ''), 1, 8));
    BEGIN
        IF p_kind = 'REVERSAL' THEN
            v_built := ledger.build_reversal_entries(p_reversal_of);
            v_currency := (v_built->>'currency')::char(3);
            v_entries := v_built->'entries';
        ELSE
            v_currency := p_currency;
            v_entries := p_entries;
        END IF;

        PERFORM ledger.post_journal(v_journal, v_reference, p_kind, v_currency, p_description,
                                    p_actor, p_request_id, p_reversal_of, p_reversal_reason, v_entries);

        INSERT INTO ledger.idempotency_keys (customer_id, idempotency_key, operation, request_fingerprint,
                                             outcome, journal_transaction_id)
        VALUES (p_actor, p_idempotency_key, p_kind, v_fingerprint, 'COMPLETED', v_journal);

        RETURN jsonb_build_object('status', 'COMPLETED', 'replayed', false,
                                  'journal_transaction_id', v_journal, 'error_code', NULL);
    EXCEPTION
        WHEN SQLSTATE 'LG010' OR SQLSTATE 'LG011' OR SQLSTATE 'LG012' OR SQLSTATE 'LG013'
          OR SQLSTATE 'LG014' OR SQLSTATE 'LG015' OR SQLSTATE 'LG016' OR SQLSTATE 'LG017'
          OR SQLSTATE 'LG030' THEN
            GET STACKED DIAGNOSTICS v_state = RETURNED_SQLSTATE;
            INSERT INTO ledger.idempotency_keys (customer_id, idempotency_key, operation, request_fingerprint,
                                                 outcome, error_code)
            VALUES (p_actor, p_idempotency_key, p_kind, v_fingerprint, 'REJECTED', v_state);
            RETURN jsonb_build_object('status', 'REJECTED', 'replayed', false,
                                      'journal_transaction_id', NULL, 'error_code', v_state);
    END;
END
$$;
-- +goose StatementEnd

DROP SEQUENCE ledger.transaction_reference_seq;
