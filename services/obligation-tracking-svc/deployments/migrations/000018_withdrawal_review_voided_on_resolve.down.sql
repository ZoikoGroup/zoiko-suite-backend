-- 000018 down. It REFUSES while any VOIDED withdrawal review exists (a legal record of what became moot and why). On an unused
-- schema it restores the 000017 shape of the review table and its guard. Each step is skipped when the table is gone, so a
-- repeated down (or one after the 000017 down) is a no-op.
BEGIN;

DO $do$
DECLARE
    n BIGINT;
BEGIN
    IF to_regclass('obligation_dispute_withdrawal_reviews') IS NULL THEN
        RETURN;
    END IF;
    IF EXISTS (SELECT 1 FROM information_schema.columns WHERE table_name = 'obligation_dispute_withdrawal_reviews' AND column_name = 'voided_at') THEN
        EXECUTE 'SELECT count(*) FROM obligation_dispute_withdrawal_reviews WHERE status = ''VOIDED''' INTO n;
        IF n > 0 THEN RAISE EXCEPTION '000018 down refused: voided withdrawal reviews exist and would be lost'; END IF;
    END IF;

    ALTER TABLE obligation_dispute_withdrawal_reviews DROP CONSTRAINT IF EXISTS ck_obl_wreview_decided;
    ALTER TABLE obligation_dispute_withdrawal_reviews DROP CONSTRAINT IF EXISTS ck_obl_wreview_status;
    ALTER TABLE obligation_dispute_withdrawal_reviews DROP COLUMN IF EXISTS voided_at;
    ALTER TABLE obligation_dispute_withdrawal_reviews DROP COLUMN IF EXISTS void_reason_code;
    ALTER TABLE obligation_dispute_withdrawal_reviews DROP COLUMN IF EXISTS void_outcome_code;
    ALTER TABLE obligation_dispute_withdrawal_reviews DROP COLUMN IF EXISTS voided_by;
    ALTER TABLE obligation_dispute_withdrawal_reviews DROP COLUMN IF EXISTS voided_subject;
    ALTER TABLE obligation_dispute_withdrawal_reviews DROP COLUMN IF EXISTS void_correlation_id;
    ALTER TABLE obligation_dispute_withdrawal_reviews ADD CONSTRAINT ck_obl_wreview_status CHECK (status IN ('PENDING','APPROVED','DECLINED'));
    ALTER TABLE obligation_dispute_withdrawal_reviews ADD CONSTRAINT ck_obl_wreview_decided CHECK (
        (status = 'PENDING' AND decided_by IS NULL AND decided_at IS NULL AND decision_note IS NULL AND hold_check_at_decision IS NULL)
        OR (status IN ('APPROVED','DECLINED') AND decided_by IS NOT NULL AND decided_subject IS NOT NULL AND decided_at IS NOT NULL
            AND btrim(coalesce(decision_note,'')) <> '' AND hold_check_at_decision IS NOT NULL
            AND decided_by <> requested_by AND decided_by <> requested_subject
            AND decided_subject <> requested_by AND decided_subject <> requested_subject));

    -- the 000017 guard
    CREATE OR REPLACE FUNCTION obligation_dispute_withdrawal_reviews_guard() RETURNS trigger AS $fn$
    DECLARE
        c RECORD;
    BEGIN
        IF TG_OP = 'DELETE' THEN
            RAISE EXCEPTION 'obligation_dispute_withdrawal_reviews rows are never deleted';
        END IF;
        SELECT status, raised_by, originator_subject INTO c FROM obligation_disputes
         WHERE tenant_id = NEW.tenant_id AND dispute_id = NEW.dispute_id;
        IF NOT FOUND THEN
            RAISE EXCEPTION 'a withdrawal review needs an existing dispute case';
        END IF;
        IF TG_OP = 'INSERT' THEN
            IF NEW.status <> 'PENDING' OR NEW.row_version <> 1 THEN
                RAISE EXCEPTION 'a withdrawal review starts PENDING at version 1';
            END IF;
            IF c.status NOT IN ('OPEN','IN_REVIEW','ESCALATED') THEN
                RAISE EXCEPTION 'a withdrawal review needs an open dispute case';
            END IF;
            RETURN NEW;
        END IF;
        IF OLD.status <> 'PENDING' THEN
            RAISE EXCEPTION 'a decided withdrawal review cannot change';
        END IF;
        IF NEW.review_id <> OLD.review_id OR NEW.tenant_id <> OLD.tenant_id OR NEW.dispute_id <> OLD.dispute_id
           OR NEW.obligation_id <> OLD.obligation_id OR NEW.legal_entity_id <> OLD.legal_entity_id
           OR NEW.withdrawal_reason <> OLD.withdrawal_reason OR NEW.hold_check_at_request <> OLD.hold_check_at_request
           OR NEW.requested_by <> OLD.requested_by OR NEW.requested_subject <> OLD.requested_subject
           OR NEW.requested_at <> OLD.requested_at OR NEW.request_correlation_id <> OLD.request_correlation_id THEN
            RAISE EXCEPTION 'the facts of a withdrawal review request cannot change';
        END IF;
        IF NEW.status = 'PENDING' THEN
            RAISE EXCEPTION 'a pending withdrawal review can only be approved or declined';
        END IF;
        IF NEW.decided_by = c.raised_by OR NEW.decided_subject = c.raised_by
           OR (c.originator_subject IS NOT NULL AND (NEW.decided_by = c.originator_subject OR NEW.decided_subject = c.originator_subject)) THEN
            RAISE EXCEPTION 'a withdrawal review must be decided by someone other than the principal who raised the case';
        END IF;
        IF NEW.status = 'APPROVED' AND c.status NOT IN ('OPEN','IN_REVIEW','ESCALATED') THEN
            RAISE EXCEPTION 'a withdrawal review can only be approved while the dispute case is open';
        END IF;
        NEW.row_version = OLD.row_version + 1;
        RETURN NEW;
    END;
    $fn$ LANGUAGE plpgsql;
END $do$;

COMMIT;
