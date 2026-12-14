-- ZS-SVC-L-001 WFP-06 — governed waiver of a liability exception.
--
-- Every Zoiko-promoted result carries EMPLOYER_LIABILITIES_NOT_COMPUTED, recognition
-- raises an exception for it, and that exception had no way to close other than a
-- corrected result: the period close gate (WFP-CTRL-030) stayed shut forever. Decision
-- (owner): a GOVERNED WAIVER, mirroring the Wave 8 reconciliation-exception waiver.
--
--   * OPEN -> WAIVED only, with waived_by, waived_at, a reason and an evidence reference.
--   * Only codes on the allow-list (domain.waivableLiabilityExceptions) can be waived.
--   * Separation of duties: the waiver is neither the principal who raised the exception
--     (raised_by) nor the principal who received the payroll result (received_by).
--   * WAIVED is terminal and every column of a waived row is immutable afterwards.
--   * A waived exception no longer blocks the close gate; the gate lists it as a warning.

ALTER TABLE wfp_liability_exceptions
    -- Who raised (or last re-raised) the exception. NULL for rows raised by a command
    -- that carries no principal (liability reconciliation) or not recoverable below.
    ADD COLUMN IF NOT EXISTS raised_by           TEXT,
    ADD COLUMN IF NOT EXISTS waived_by           TEXT,
    ADD COLUMN IF NOT EXISTS waived_at           TIMESTAMPTZ,
    ADD COLUMN IF NOT EXISTS waiver_reason       TEXT,
    ADD COLUMN IF NOT EXISTS waiver_evidence_ref TEXT;

-- Best-effort backfill of raised_by from the outbox: every raise and re-raise enqueued a
-- payroll_reconciliation_exception_created event (source WFP-06) in the same transaction,
-- with the actor in the envelope. The latest one is the current raiser. (A role subject to
-- FORCE RLS sees no rows here; the store applies the same lookup at waiver time.)
UPDATE wfp_liability_exceptions e
   SET raised_by = (SELECT o.payload->>'actor_id' FROM wfp_outbox o
                     WHERE o.tenant_id = e.tenant_id
                       AND o.event_type = 'payroll_reconciliation_exception_created'
                       AND o.payload->'payload'->>'source' = 'WFP-06'
                       AND o.payload->'payload'->>'exception_id' = e.exception_id::text
                     ORDER BY o.outbox_id DESC LIMIT 1)
 WHERE e.raised_by IS NULL;

ALTER TABLE wfp_liability_exceptions DROP CONSTRAINT IF EXISTS wfp_exc_state;
ALTER TABLE wfp_liability_exceptions ADD CONSTRAINT wfp_exc_state CHECK (state IN ('OPEN', 'RESOLVED', 'WAIVED'));

ALTER TABLE wfp_liability_exceptions DROP CONSTRAINT IF EXISTS wfp_exc_resolved;
ALTER TABLE wfp_liability_exceptions ADD CONSTRAINT wfp_exc_resolved CHECK ((state IN ('RESOLVED', 'WAIVED')) = (resolved_at IS NOT NULL));

-- A waiver is complete evidence, by someone other than the raiser.
ALTER TABLE wfp_liability_exceptions ADD CONSTRAINT wfp_exc_waiver CHECK (state <> 'WAIVED' OR (
    waived_by IS NOT NULL AND waived_at IS NOT NULL AND raised_by IS NOT NULL AND waived_by <> raised_by
    AND length(btrim(waiver_reason)) > 0 AND length(btrim(waiver_evidence_ref)) > 0 AND resolution = 'WAIVED'));
-- Waiver fields exist only on a waived exception.
ALTER TABLE wfp_liability_exceptions ADD CONSTRAINT wfp_exc_waiver_fields CHECK (state = 'WAIVED' OR (
    waived_by IS NULL AND waived_at IS NULL AND waiver_reason IS NULL AND waiver_evidence_ref IS NULL));
-- The allow-list. Keep in step with domain.waivableLiabilityExceptions.
ALTER TABLE wfp_liability_exceptions ADD CONSTRAINT wfp_exc_waivable CHECK (state <> 'WAIVED' OR code IN ('EMPLOYER_LIABILITIES_NOT_COMPUTED'));

-- Exceptions are never deleted; identity never changes; OPEN <-> RESOLVED as before;
-- OPEN -> WAIVED only, never by the principal who received the result; WAIVED is terminal
-- and the whole row is frozen.
CREATE OR REPLACE FUNCTION wfp_exc_guard() RETURNS trigger AS $$
DECLARE received TEXT;
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'liability exceptions are never deleted' USING ERRCODE = 'integrity_constraint_violation';
    END IF;
    IF NEW.tenant_id IS DISTINCT FROM OLD.tenant_id OR NEW.result_id IS DISTINCT FROM OLD.result_id OR NEW.code IS DISTINCT FROM OLD.code
       OR NEW.subject_key IS DISTINCT FROM OLD.subject_key OR NEW.detail IS DISTINCT FROM OLD.detail THEN
        RAISE EXCEPTION 'an exception''s identity is immutable' USING ERRCODE = 'integrity_constraint_violation';
    END IF;
    IF OLD.state = 'WAIVED' THEN
        IF NEW IS DISTINCT FROM OLD THEN
            RAISE EXCEPTION 'a WAIVED liability exception is terminal' USING ERRCODE = 'integrity_constraint_violation';
        END IF;
        RETURN NEW;
    END IF;
    IF NEW.state = 'WAIVED' AND OLD.state IS DISTINCT FROM 'OPEN' THEN
        RAISE EXCEPTION 'only an OPEN liability exception can be waived (it is %)', OLD.state USING ERRCODE = 'integrity_constraint_violation';
    END IF;
    -- raised_by is set once; it is replaced only when a resolved exception is raised again
    -- (by whoever raised it again), and filled in once when it was not recorded.
    IF OLD.raised_by IS NOT NULL AND NEW.raised_by IS DISTINCT FROM OLD.raised_by
       AND NOT (OLD.state = 'RESOLVED' AND NEW.state = 'OPEN' AND NEW.raised_by IS NOT NULL) THEN
        RAISE EXCEPTION 'raised_by of a liability exception is immutable' USING ERRCODE = 'integrity_constraint_violation';
    END IF;
    IF NEW.state = 'WAIVED' THEN
        SELECT res.received_by INTO received FROM wfp_payroll_results res WHERE res.result_id = NEW.result_id;
        IF received IS NULL OR NEW.waived_by = received THEN
            RAISE EXCEPTION 'separation of duties: the principal who received the payroll result cannot waive its liability exception'
                USING ERRCODE = 'integrity_constraint_violation';
        END IF;
    END IF;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;
DROP TRIGGER IF EXISTS wfp_exc_guard_trg ON wfp_liability_exceptions;
CREATE TRIGGER wfp_exc_guard_trg BEFORE UPDATE OR DELETE ON wfp_liability_exceptions FOR EACH ROW EXECUTE FUNCTION wfp_exc_guard();

CREATE INDEX IF NOT EXISTS idx_wfp_exc_waived ON wfp_liability_exceptions (tenant_id, result_id) WHERE state = 'WAIVED';
