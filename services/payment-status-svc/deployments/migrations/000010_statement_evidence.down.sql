-- Migration 000010 down. Refused while anything depends on it: dropping the matches or the attempt
-- subjects would forget bank evidence; narrowing the finality CHECK would orphan statement
-- settlements; restoring the old trigger would strand a raised conflict on a terminal payment that
-- nothing could then close. Manual rollback only.
--
-- Every table checked is FORCE ROW LEVEL SECURITY, so row security is turned off first: a role
-- that may bypass it sees every tenant's rows, and one that may not fails the query instead, which
-- is a refusal, never a silent pass on an empty view.
SET LOCAL row_security = off;

DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM statement_payment_matches) THEN
        RAISE EXCEPTION 'cannot roll back 000010: statement payment matches exist';
    END IF;
    IF EXISTS (SELECT 1 FROM payment_attempt_subjects) THEN
        RAISE EXCEPTION 'cannot roll back 000010: payment attempt subjects exist';
    END IF;
    IF EXISTS (SELECT 1 FROM payment_finality_evidence WHERE finality_source = 'STATEMENT') THEN
        RAISE EXCEPTION 'cannot roll back 000010: statement finality evidence exists';
    END IF;
    IF EXISTS (SELECT 1 FROM payment_execution_states
                WHERE has_open_conflict AND status IN ('REJECTED', 'CANCELLED', 'RETURNED')) THEN
        RAISE EXCEPTION 'cannot roll back 000010: a terminal payment has an open conflict';
    END IF;
END $$;

CREATE OR REPLACE FUNCTION reject_execution_state_mutation() RETURNS TRIGGER AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'payment_execution_states rows are never deleted';
    END IF;

    IF OLD.status IN ('REJECTED', 'CANCELLED', 'RETURNED') THEN
        RAISE EXCEPTION 'payment % is in terminal status % and cannot be modified', OLD.payment_id, OLD.status
            USING ERRCODE = 'ZK002';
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

ALTER TABLE payment_finality_evidence
    DROP CONSTRAINT IF EXISTS payment_finality_evidence_finality_source_check;
ALTER TABLE payment_finality_evidence
    ADD CONSTRAINT payment_finality_evidence_finality_source_check
    CHECK (finality_source IN ('MANUAL_CONFIRMATION', 'MANUAL_REJECTION'));

DROP TABLE IF EXISTS statement_payment_matches;
DROP TABLE IF EXISTS payment_attempt_subjects;
