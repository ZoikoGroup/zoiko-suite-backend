-- Tracker PY-06: bank-statement evidence confirms or contradicts a payment automatically.
--
-- BNK-07 resolves finality from "authenticated callbacks, polls, bank reports and statement
-- evidence", and "conflicting provider/statement evidence raises exception rather than silent
-- overwrite". Until now a statement could only be linked by a caller (LinkStatementConfirmation,
-- B9), and nothing called it.
--
-- 1. payment_attempt_subjects: what each BNK-06 attempt was sent as (amount, currency, payer
--    account, end-to-end id, provider reference), from BNK-06's own outcome events. It is keyed by
--    the attempt, not by the execution state, so it is recorded whether or not the caller has
--    created the BNK-07 row yet, and whatever state that row has reached. Append-only.
-- 2. statement_payment_matches: one row per bank-statement line this service matched to a
--    payment's reference, with what it decided. UNIQUE (tenant, statement line) makes a
--    redelivered or re-announced line a no-op. Append-only.
-- 3. payment_finality_evidence may now record finality_source STATEMENT: a statement settlement
--    writes the same CONFIRM_SETTLEMENT evidence a manual confirmation does, with the statement
--    line as its evidence reference and the bank's reference as bank_reference, so BNK-05's
--    settlement-alias lookup (B13) finds it.
-- 4. The execution-state trigger lets a conflict be RAISED (and closed keeping the status) on a
--    REJECTED, CANCELLED or RETURNED payment (SPEC_DEVIATIONS A11). The most important statement
--    conflict is exactly that one: the bank shows the money left, this service says it did not.
--    Status, finality basis and mapping version stay frozen on those rows.

CREATE TABLE IF NOT EXISTS payment_attempt_subjects (
    tenant_id          UUID         NOT NULL,
    attempt_id         TEXT         NOT NULL CHECK (attempt_id <> ''),
    legal_entity_id    UUID         NOT NULL,
    source_reference   TEXT         NOT NULL CHECK (source_reference <> ''),
    end_to_end_id      TEXT         NOT NULL DEFAULT '',
    provider_ref       TEXT         NOT NULL DEFAULT '',
    -- Unscaled NUMERIC: the exact amount as sent, never rounded to a column scale.
    amount             NUMERIC      NOT NULL CHECK (amount > 0),
    currency           TEXT         NOT NULL CHECK (currency <> ''),
    payer_account_ref  TEXT         NOT NULL CHECK (payer_account_ref <> ''),
    recorded_at        TIMESTAMPTZ  NOT NULL DEFAULT now(),
    PRIMARY KEY (tenant_id, attempt_id),
    CONSTRAINT payment_attempt_subjects_has_reference CHECK (end_to_end_id <> '' OR provider_ref <> '')
);

CREATE INDEX IF NOT EXISTS idx_payment_attempt_subjects_e2e
    ON payment_attempt_subjects (tenant_id, legal_entity_id, end_to_end_id) WHERE end_to_end_id <> '';
CREATE INDEX IF NOT EXISTS idx_payment_attempt_subjects_provider_ref
    ON payment_attempt_subjects (tenant_id, legal_entity_id, provider_ref) WHERE provider_ref <> '';

CREATE TABLE IF NOT EXISTS statement_payment_matches (
    match_id             UUID         PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id            UUID         NOT NULL,
    legal_entity_id      UUID         NOT NULL,
    statement_line_id    TEXT         NOT NULL CHECK (statement_line_id <> ''),
    transaction_id       TEXT         NOT NULL,
    statement_id         TEXT         NOT NULL,
    bank_account_id      TEXT         NOT NULL,
    transaction_date     TIMESTAMPTZ  NOT NULL,
    amount               NUMERIC      NOT NULL, -- exact as the bank stated it, never rounded
    currency             TEXT         NOT NULL,
    raw_reference        TEXT         NOT NULL CHECK (raw_reference <> ''),
    payment_id           UUID         NULL REFERENCES payment_execution_states (payment_id),
    attempt_id           TEXT         NOT NULL DEFAULT '',
    outcome              TEXT         NOT NULL CHECK (outcome IN
                             ('SETTLED', 'CONFIRMED', 'CONFLICT', 'HELD', 'AMBIGUOUS', 'UNLINKED')),
    detail               TEXT         NOT NULL DEFAULT '',
    actor_principal_id   TEXT         NOT NULL,
    created_at           TIMESTAMPTZ  NOT NULL DEFAULT now(),
    -- A decision about one payment names it; AMBIGUOUS and UNLINKED are the outcomes that cannot.
    CONSTRAINT statement_payment_matches_payment CHECK ((payment_id IS NULL) = (outcome IN ('AMBIGUOUS', 'UNLINKED')))
);

CREATE UNIQUE INDEX IF NOT EXISTS uq_statement_payment_matches_line
    ON statement_payment_matches (tenant_id, statement_line_id);
CREATE INDEX IF NOT EXISTS idx_statement_payment_matches_payment
    ON statement_payment_matches (payment_id, created_at) WHERE payment_id IS NOT NULL;

DROP TRIGGER IF EXISTS trg_reject_payment_attempt_subjects_mutation ON payment_attempt_subjects;
CREATE TRIGGER trg_reject_payment_attempt_subjects_mutation
    BEFORE UPDATE OR DELETE ON payment_attempt_subjects
    FOR EACH ROW EXECUTE FUNCTION reject_evidence_mutation();

DROP TRIGGER IF EXISTS trg_reject_statement_payment_matches_mutation ON statement_payment_matches;
CREATE TRIGGER trg_reject_statement_payment_matches_mutation
    BEFORE UPDATE OR DELETE ON statement_payment_matches
    FOR EACH ROW EXECUTE FUNCTION reject_evidence_mutation();

ALTER TABLE payment_attempt_subjects ENABLE ROW LEVEL SECURITY;
ALTER TABLE payment_attempt_subjects FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS tenant_isolation ON payment_attempt_subjects;
CREATE POLICY tenant_isolation ON payment_attempt_subjects FOR ALL
    USING (tenant_id::text = NULLIF(current_setting('app.tenant_id', true), ''))
    WITH CHECK (tenant_id::text = NULLIF(current_setting('app.tenant_id', true), ''));

ALTER TABLE statement_payment_matches ENABLE ROW LEVEL SECURITY;
ALTER TABLE statement_payment_matches FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS tenant_isolation ON statement_payment_matches;
CREATE POLICY tenant_isolation ON statement_payment_matches FOR ALL
    USING (tenant_id::text = NULLIF(current_setting('app.tenant_id', true), ''))
    WITH CHECK (tenant_id::text = NULLIF(current_setting('app.tenant_id', true), ''));

ALTER TABLE payment_finality_evidence
    DROP CONSTRAINT IF EXISTS payment_finality_evidence_finality_source_check;
ALTER TABLE payment_finality_evidence
    ADD CONSTRAINT payment_finality_evidence_finality_source_check
    CHECK (finality_source IN ('MANUAL_CONFIRMATION', 'MANUAL_REJECTION', 'STATEMENT'));

CREATE OR REPLACE FUNCTION reject_execution_state_mutation() RETURNS TRIGGER AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'payment_execution_states rows are never deleted';
    END IF;

    -- A terminal payment keeps its status, finality basis and mapping for good. What may still
    -- change is the conflict flag and its reason: late evidence that contradicts the payment is
    -- raised as an exception on it, and an operator may close that exception keeping the status.
    IF OLD.status IN ('REJECTED', 'CANCELLED', 'RETURNED') THEN
        IF NEW.status IS DISTINCT FROM OLD.status
            OR NEW.finality_source IS DISTINCT FROM OLD.finality_source
            OR NEW.mapping_version IS DISTINCT FROM OLD.mapping_version
            OR NEW.provider_key IS DISTINCT FROM OLD.provider_key
        THEN
            RAISE EXCEPTION 'payment % is in terminal status % and cannot be modified', OLD.payment_id, OLD.status
                USING ERRCODE = 'ZK002';
        END IF;
    END IF;

    IF OLD.status = 'SETTLED' AND NEW.status <> 'SETTLED' AND NEW.status <> 'RETURNED' THEN
        RAISE EXCEPTION 'payment % is settled; the only further transition allowed is RETURNED', OLD.payment_id
            USING ERRCODE = 'ZK002';
    END IF;

    IF NEW.tenant_id IS DISTINCT FROM OLD.tenant_id
        OR NEW.legal_entity_id IS DISTINCT FROM OLD.legal_entity_id
        OR NEW.provider_request_id IS DISTINCT FROM OLD.provider_request_id
        OR NEW.source_reference IS DISTINCT FROM OLD.source_reference
        OR NEW.created_by_principal_id IS DISTINCT FROM OLD.created_by_principal_id
        OR NEW.created_at IS DISTINCT FROM OLD.created_at
    THEN
        RAISE EXCEPTION 'payment % identity fields can never change', OLD.payment_id;
    END IF;

    RETURN NEW;
END;
$$ LANGUAGE plpgsql;
