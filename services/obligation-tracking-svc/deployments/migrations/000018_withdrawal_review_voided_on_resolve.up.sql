-- Round 2 decision Q6 (obligation-tracking-svc): when a dispute case is RESOLVED while a withdrawal review (B9, 000017) is still
-- PENDING, the review is VOIDED in the same transaction that resolves the case. It is moot and can no longer be decided.
--   * terminal status VOIDED, with the time, the actor, the fixed machine reason code DISPUTE_RESOLVED_BEFORE_REVIEW, the outcome
--     code of the resolving decision and the resolving command's correlation id (the case itself is the dispute_id of the row);
--   * a decided (APPROVED/DECLINED) review is never touched: only a PENDING one can become VOIDED, and only once the case is RESOLVED;
--   * rows are still never deleted, and the facts of the request still cannot change.
-- Deploy this migration BEFORE the code that reads it.
BEGIN;

ALTER TABLE obligation_dispute_withdrawal_reviews ADD COLUMN IF NOT EXISTS voided_at TIMESTAMPTZ;
ALTER TABLE obligation_dispute_withdrawal_reviews ADD COLUMN IF NOT EXISTS void_reason_code TEXT;
ALTER TABLE obligation_dispute_withdrawal_reviews ADD COLUMN IF NOT EXISTS void_outcome_code TEXT;
ALTER TABLE obligation_dispute_withdrawal_reviews ADD COLUMN IF NOT EXISTS voided_by TEXT;
ALTER TABLE obligation_dispute_withdrawal_reviews ADD COLUMN IF NOT EXISTS voided_subject TEXT;
ALTER TABLE obligation_dispute_withdrawal_reviews ADD COLUMN IF NOT EXISTS void_correlation_id TEXT;

ALTER TABLE obligation_dispute_withdrawal_reviews DROP CONSTRAINT IF EXISTS ck_obl_wreview_status;
ALTER TABLE obligation_dispute_withdrawal_reviews ADD CONSTRAINT ck_obl_wreview_status CHECK (status IN ('PENDING','APPROVED','DECLINED','VOIDED'));

ALTER TABLE obligation_dispute_withdrawal_reviews DROP CONSTRAINT IF EXISTS ck_obl_wreview_decided;
ALTER TABLE obligation_dispute_withdrawal_reviews ADD CONSTRAINT ck_obl_wreview_decided CHECK (
    (status = 'PENDING' AND decided_by IS NULL AND decided_at IS NULL AND decision_note IS NULL AND hold_check_at_decision IS NULL
        AND voided_at IS NULL AND void_reason_code IS NULL AND void_outcome_code IS NULL AND voided_by IS NULL AND voided_subject IS NULL AND void_correlation_id IS NULL)
    OR (status IN ('APPROVED','DECLINED') AND decided_by IS NOT NULL AND decided_subject IS NOT NULL AND decided_at IS NOT NULL
        AND btrim(coalesce(decision_note,'')) <> '' AND hold_check_at_decision IS NOT NULL
        AND decided_by <> requested_by AND decided_by <> requested_subject
        AND decided_subject <> requested_by AND decided_subject <> requested_subject
        AND voided_at IS NULL AND void_reason_code IS NULL AND void_outcome_code IS NULL AND voided_by IS NULL AND voided_subject IS NULL AND void_correlation_id IS NULL)
    OR (status = 'VOIDED' AND decided_by IS NULL AND decided_subject IS NULL AND decided_at IS NULL AND decision_note IS NULL AND hold_check_at_decision IS NULL
        AND voided_at IS NOT NULL AND void_reason_code = 'DISPUTE_RESOLVED_BEFORE_REVIEW'
        AND btrim(coalesce(void_outcome_code,'')) <> '' AND btrim(coalesce(voided_by,'')) <> '' AND voided_subject IS NOT NULL));

CREATE OR REPLACE FUNCTION obligation_dispute_withdrawal_reviews_guard() RETURNS trigger AS $$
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
        RAISE EXCEPTION 'a decided or voided withdrawal review cannot change';
    END IF;
    IF NEW.review_id <> OLD.review_id OR NEW.tenant_id <> OLD.tenant_id OR NEW.dispute_id <> OLD.dispute_id
       OR NEW.obligation_id <> OLD.obligation_id OR NEW.legal_entity_id <> OLD.legal_entity_id
       OR NEW.withdrawal_reason <> OLD.withdrawal_reason OR NEW.hold_check_at_request <> OLD.hold_check_at_request
       OR NEW.requested_by <> OLD.requested_by OR NEW.requested_subject <> OLD.requested_subject
       OR NEW.requested_at <> OLD.requested_at OR NEW.request_correlation_id <> OLD.request_correlation_id THEN
        RAISE EXCEPTION 'the facts of a withdrawal review request cannot change';
    END IF;
    IF NEW.status = 'PENDING' THEN
        RAISE EXCEPTION 'a pending withdrawal review can only be approved, declined or voided';
    END IF;
    IF NEW.status = 'VOIDED' THEN
        -- moot only once the case is decided: the voiding runs in the transaction that resolves the case
        IF c.status <> 'RESOLVED' THEN
            RAISE EXCEPTION 'a withdrawal review is voided only when its dispute case is resolved';
        END IF;
        NEW.row_version = OLD.row_version + 1;
        RETURN NEW;
    END IF;
    -- the decider is independent of the person who raised the case, as well as of the requester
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
$$ LANGUAGE plpgsql;

COMMIT;
