-- Migration: 000044_journal_corrections.up.sql
--
-- Tracker TR-05d1 (CTO directive ZS-FIN-CTO-003 Q8; SPEC_DEVIATIONS B34). A posted journal is corrected by a new journal
-- linked to it: POST /v1/postings/events with a `correction` names the journal it corrects, and each of its lines that
-- reverses principal names the original line it reverses. Posted history is never edited ("corrections preserve posted
-- history"); the original stays FINALIZED.
--
-- journal_corrections: one row per correcting journal (type, reason, evidence, source event).
-- journal_correction_allocations: how much of each original line a correcting line reverses. The database keeps the
-- cumulative allocation of an original line within its amount, on the opposite side, in its journal's currency, for a
-- FINALIZED original only; both tables are append-only. A journal with corrections can no longer be reversed whole (the
-- reversal would double the part already corrected), and a REVERSED journal cannot be corrected.

BEGIN;

SET LOCAL lock_timeout = '10s';

CREATE TABLE journal_corrections (
    correction_journal_id UUID PRIMARY KEY REFERENCES journal_headers (journal_id),
    tenant_id             UUID NOT NULL,
    legal_entity_id       UUID NOT NULL,
    corrects_journal_id   UUID NOT NULL REFERENCES journal_headers (journal_id),
    correction_type       VARCHAR(20) NOT NULL CHECK (correction_type IN ('EXACT_REVERSAL', 'ADJUSTMENT')),
    correction_reason     TEXT NOT NULL CHECK (btrim(correction_reason) <> ''),
    evidence_ref          TEXT NOT NULL CHECK (btrim(evidence_ref) <> ''),
    source_event_id       VARCHAR(255) NOT NULL CHECK (btrim(source_event_id) <> ''),
    created_at            TIMESTAMP WITH TIME ZONE NOT NULL,
    created_by_principal_id VARCHAR(255) NOT NULL,
    CONSTRAINT journal_correction_not_itself CHECK (correction_journal_id <> corrects_journal_id)
);
CREATE UNIQUE INDEX idx_journal_corrections_source ON journal_corrections (tenant_id, source_event_id);
-- At most one exact reversal of a journal, and only as its first correction (checked by the trigger below).
CREATE UNIQUE INDEX idx_journal_corrections_one_exact ON journal_corrections (tenant_id, corrects_journal_id)
    WHERE correction_type = 'EXACT_REVERSAL';
CREATE INDEX idx_journal_corrections_original ON journal_corrections (tenant_id, corrects_journal_id);

CREATE TABLE journal_correction_allocations (
    correction_line_id    UUID PRIMARY KEY REFERENCES journal_lines (journal_line_id),
    tenant_id             UUID NOT NULL,
    correction_journal_id UUID NOT NULL REFERENCES journal_corrections (correction_journal_id),
    corrects_journal_id   UUID NOT NULL REFERENCES journal_headers (journal_id),
    original_line_id      UUID NOT NULL REFERENCES journal_lines (journal_line_id),
    currency_code         CHAR(3) NOT NULL,
    amount                NUMERIC NOT NULL CHECK (amount > 0)
);
CREATE INDEX idx_journal_correction_allocations_original ON journal_correction_allocations (tenant_id, original_line_id);

-- Every rule an allocation must satisfy, for any writer. The original journal's row is locked first, so corrections of
-- one journal (and a whole-journal reversal of it) are serialized and the cumulative sum below cannot race.
CREATE OR REPLACE FUNCTION guard_journal_correction_allocation() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE
    orig_status    VARCHAR(20);
    orig_currency  VARCHAR(3);
    orig_debit     NUMERIC;
    orig_credit    NUMERIC;
    orig_journal   UUID;
    corr_debit     NUMERIC;
    corr_credit    NUMERIC;
    corr_journal   UUID;
    link_original  UUID;
    already        NUMERIC;
BEGIN
    SELECT status, currency_code INTO orig_status, orig_currency
      FROM journal_headers WHERE journal_id = NEW.corrects_journal_id AND tenant_id = NEW.tenant_id FOR UPDATE;
    IF orig_status IS DISTINCT FROM 'FINALIZED' THEN
        RAISE EXCEPTION 'journal %: only a FINALIZED journal can be corrected (it is %)', NEW.corrects_journal_id,
            COALESCE(orig_status, 'missing') USING ERRCODE = 'P0001';
    END IF;
    SELECT corrects_journal_id INTO link_original FROM journal_corrections
     WHERE correction_journal_id = NEW.correction_journal_id AND tenant_id = NEW.tenant_id;
    IF link_original IS DISTINCT FROM NEW.corrects_journal_id THEN
        RAISE EXCEPTION 'allocation names journal % but its correction corrects %', NEW.corrects_journal_id, link_original
            USING ERRCODE = 'P0001';
    END IF;
    SELECT journal_id, debit_amount, credit_amount INTO orig_journal, orig_debit, orig_credit
      FROM journal_lines WHERE journal_line_id = NEW.original_line_id AND tenant_id = NEW.tenant_id;
    IF orig_journal IS DISTINCT FROM NEW.corrects_journal_id THEN
        RAISE EXCEPTION 'line % is not a line of journal %', NEW.original_line_id, NEW.corrects_journal_id USING ERRCODE = 'P0001';
    END IF;
    SELECT journal_id, debit_amount, credit_amount INTO corr_journal, corr_debit, corr_credit
      FROM journal_lines WHERE journal_line_id = NEW.correction_line_id AND tenant_id = NEW.tenant_id;
    IF corr_journal IS DISTINCT FROM NEW.correction_journal_id THEN
        RAISE EXCEPTION 'line % is not a line of correcting journal %', NEW.correction_line_id, NEW.correction_journal_id
            USING ERRCODE = 'P0001';
    END IF;
    IF NEW.currency_code IS DISTINCT FROM orig_currency THEN
        RAISE EXCEPTION 'allocation currency % differs from journal % currency %', NEW.currency_code, NEW.corrects_journal_id,
            orig_currency USING ERRCODE = 'P0001';
    END IF;
    -- The correcting line reverses: opposite side of the original line, and its amount is the allocation.
    IF NOT ((orig_debit > 0 AND corr_credit = NEW.amount AND corr_debit = 0)
         OR (orig_credit > 0 AND corr_debit = NEW.amount AND corr_credit = 0)) THEN
        RAISE EXCEPTION 'line % does not reverse line % by %', NEW.correction_line_id, NEW.original_line_id, NEW.amount
            USING ERRCODE = 'P0001';
    END IF;
    SELECT COALESCE(sum(amount), 0) INTO already FROM journal_correction_allocations
     WHERE tenant_id = NEW.tenant_id AND original_line_id = NEW.original_line_id;
    IF already + NEW.amount > orig_debit + orig_credit THEN
        RAISE EXCEPTION 'line % would be corrected by % in all, more than its % (already %)', NEW.original_line_id,
            already + NEW.amount, orig_debit + orig_credit, already USING ERRCODE = 'P0001';
    END IF;
    RETURN NEW;
END $$;

CREATE TRIGGER trg_guard_journal_correction_allocation BEFORE INSERT ON journal_correction_allocations
    FOR EACH ROW EXECUTE FUNCTION guard_journal_correction_allocation();

-- An exact reversal is the journal's first correction.
CREATE OR REPLACE FUNCTION guard_journal_correction() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF NEW.correction_type = 'EXACT_REVERSAL' AND EXISTS (
        SELECT 1 FROM journal_corrections WHERE tenant_id = NEW.tenant_id AND corrects_journal_id = NEW.corrects_journal_id) THEN
        RAISE EXCEPTION 'journal % already has a correction: an exact reversal must be the first', NEW.corrects_journal_id
            USING ERRCODE = 'P0001';
    END IF;
    RETURN NEW;
END $$;

CREATE TRIGGER trg_guard_journal_correction BEFORE INSERT ON journal_corrections
    FOR EACH ROW EXECUTE FUNCTION guard_journal_correction();

CREATE OR REPLACE FUNCTION reject_journal_correction_mutation() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    RAISE EXCEPTION '% is append-only: % is not permitted', TG_TABLE_NAME, TG_OP;
END $$;

CREATE TRIGGER trg_reject_journal_correction_mutation BEFORE UPDATE OR DELETE ON journal_corrections
    FOR EACH ROW EXECUTE FUNCTION reject_journal_correction_mutation();
CREATE TRIGGER trg_reject_journal_correction_allocation_mutation BEFORE UPDATE OR DELETE ON journal_correction_allocations
    FOR EACH ROW EXECUTE FUNCTION reject_journal_correction_mutation();

-- A journal with corrections is not reversed whole: the reversal would undo the corrected part twice.
CREATE OR REPLACE FUNCTION guard_reversal_of_corrected_journal() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF NEW.status = 'REVERSED' AND OLD.status IS DISTINCT FROM 'REVERSED' AND EXISTS (
        SELECT 1 FROM journal_corrections WHERE tenant_id = NEW.tenant_id AND corrects_journal_id = NEW.journal_id) THEN
        RAISE EXCEPTION 'journal % has linked corrections and cannot be reversed whole', NEW.journal_id USING ERRCODE = 'P0001';
    END IF;
    RETURN NEW;
END $$;

CREATE TRIGGER trg_guard_reversal_of_corrected_journal BEFORE UPDATE OF status ON journal_headers
    FOR EACH ROW EXECUTE FUNCTION guard_reversal_of_corrected_journal();

ALTER TABLE journal_corrections ENABLE ROW LEVEL SECURITY;
ALTER TABLE journal_corrections FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation_policy ON journal_corrections
    FOR ALL
    USING (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::UUID)
    WITH CHECK (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::UUID);
ALTER TABLE journal_correction_allocations ENABLE ROW LEVEL SECURITY;
ALTER TABLE journal_correction_allocations FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation_policy ON journal_correction_allocations
    FOR ALL
    USING (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::UUID)
    WITH CHECK (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::UUID);

COMMIT;
