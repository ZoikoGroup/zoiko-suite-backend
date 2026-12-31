-- Directive ZS-LEG-DEC-083 items B9, D4, D5 and F6 (obligation-tracking-svc).
--
-- B9  A legal hold is not a bar to withdrawing a dispute, but when the hold source cannot answer (UNAVAILABLE) or is not
--     configured (NOT_CONFIGURED) the withdrawal does not complete: it becomes a WITHDRAWAL REVIEW request that a DIFFERENT
--     authorised person approves or declines. The dispute stays open with its clock; nothing is deleted or extinguished.
--     withdrawal_legal_hold_check gains NOT_CONFIGURED (NOT_CONNECTED stays valid for rows recorded before this migration).
-- D4  Controlled expedited escalation: OPEN -> ESCALATED only through the urgent command (escalation_urgent = true, with a
--     mandatory reason). The ordinary OPEN -> IN_REVIEW -> ESCALATED flow is unchanged. Nothing here touches an obligation.
-- D5  Remedy ordered is separate from remedy fulfilled: an append-only table of recorded fulfilments. The decision record
--     (remedy_command_refs on the case or a successor) is untouched. Evidence is always UNVERIFIED (no verifier exists).
-- F6  Review-overdue scan of ENGAGED containment switches across tenants through SELECT-only policies that name themselves
--     with app.containment_overdue_scan (the pattern of 000005's due scan). The sweep never writes to a switch.
-- Deploy this migration BEFORE the code that reads it.
BEGIN;

ALTER TABLE obligation_disputes DROP CONSTRAINT IF EXISTS obligation_disputes_withdrawal_hold_check_ck;
ALTER TABLE obligation_disputes ADD CONSTRAINT obligation_disputes_withdrawal_hold_check_ck CHECK (
    withdrawal_legal_hold_check IS NULL
    OR (status = 'WITHDRAWN' AND withdrawal_legal_hold_check IN ('HELD','NOT_HELD','UNAVAILABLE','NOT_CONFIGURED','NOT_CONNECTED')));

ALTER TABLE obligation_disputes ADD COLUMN IF NOT EXISTS escalation_urgent BOOLEAN NOT NULL DEFAULT false;
ALTER TABLE obligation_disputes DROP CONSTRAINT IF EXISTS obligation_disputes_urgent_ck;
ALTER TABLE obligation_disputes ADD CONSTRAINT obligation_disputes_urgent_ck CHECK (
    NOT escalation_urgent
    OR (status IN ('ESCALATED','RESOLVED','WITHDRAWN') AND escalated_at IS NOT NULL AND btrim(coalesce(escalation_reason,'')) <> ''));

-- ------------------------------------------------------------------------------------------------------------------
-- B9: withdrawal review requests
-- ------------------------------------------------------------------------------------------------------------------
CREATE TABLE IF NOT EXISTS obligation_dispute_withdrawal_reviews (
    review_id               TEXT        NOT NULL,
    tenant_id               TEXT        NOT NULL,
    dispute_id              TEXT        NOT NULL,
    obligation_id           TEXT        NOT NULL,
    legal_entity_id         TEXT        NOT NULL,
    status                  TEXT        NOT NULL DEFAULT 'PENDING',
    withdrawal_reason       TEXT        NOT NULL,
    hold_check_at_request   TEXT        NOT NULL,
    requested_by            TEXT        NOT NULL,
    requested_subject       TEXT        NOT NULL,
    requested_at            TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
    request_correlation_id  TEXT        NOT NULL DEFAULT '',
    decided_by              TEXT,
    decided_subject         TEXT,
    decided_at              TIMESTAMPTZ,
    decision_note           TEXT,
    hold_check_at_decision  TEXT,
    row_version             BIGINT      NOT NULL DEFAULT 1,
    PRIMARY KEY (review_id, tenant_id),
    CONSTRAINT ck_obl_wreview_status CHECK (status IN ('PENDING','APPROVED','DECLINED')),
    CONSTRAINT ck_obl_wreview_reason CHECK (btrim(withdrawal_reason) <> '' AND btrim(requested_by) <> ''),
    CONSTRAINT ck_obl_wreview_hold_request CHECK (hold_check_at_request IN ('UNAVAILABLE','NOT_CONFIGURED')),
    CONSTRAINT ck_obl_wreview_hold_decision CHECK (hold_check_at_decision IS NULL OR hold_check_at_decision IN ('HELD','NOT_HELD','UNAVAILABLE','NOT_CONFIGURED')),
    -- a decision names a different person than the requester, with a recorded note
    CONSTRAINT ck_obl_wreview_decided CHECK (
        (status = 'PENDING' AND decided_by IS NULL AND decided_at IS NULL AND decision_note IS NULL AND hold_check_at_decision IS NULL)
        OR (status IN ('APPROVED','DECLINED') AND decided_by IS NOT NULL AND decided_subject IS NOT NULL AND decided_at IS NOT NULL
            AND btrim(coalesce(decision_note,'')) <> '' AND hold_check_at_decision IS NOT NULL
            AND decided_by <> requested_by AND decided_by <> requested_subject
            AND decided_subject <> requested_by AND decided_subject <> requested_subject))
);
-- At most one pending review per dispute: a second request is refused while one is queued.
CREATE UNIQUE INDEX IF NOT EXISTS uq_obl_wreview_one_pending ON obligation_dispute_withdrawal_reviews (tenant_id, dispute_id) WHERE status = 'PENDING';
CREATE INDEX IF NOT EXISTS idx_obl_wreview_dispute ON obligation_dispute_withdrawal_reviews (tenant_id, dispute_id, requested_at);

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
DROP TRIGGER IF EXISTS trg_obl_wreviews_guard ON obligation_dispute_withdrawal_reviews;
CREATE TRIGGER trg_obl_wreviews_guard BEFORE INSERT OR UPDATE OR DELETE ON obligation_dispute_withdrawal_reviews
    FOR EACH ROW EXECUTE FUNCTION obligation_dispute_withdrawal_reviews_guard();

ALTER TABLE obligation_dispute_withdrawal_reviews ENABLE ROW LEVEL SECURITY;
ALTER TABLE obligation_dispute_withdrawal_reviews FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS obligation_dispute_withdrawal_reviews_tenant_isolation ON obligation_dispute_withdrawal_reviews;
CREATE POLICY obligation_dispute_withdrawal_reviews_tenant_isolation ON obligation_dispute_withdrawal_reviews FOR ALL
    USING (tenant_id = current_setting('app.tenant_id', true))
    WITH CHECK (tenant_id = current_setting('app.tenant_id', true));

-- ------------------------------------------------------------------------------------------------------------------
-- D5: remedy fulfilment records (append-only). The ordered remedy stays on the decision; this is only the record that a
-- named remedy was carried out, with its evidence reference. It completes, tolls and reverses nothing.
-- ------------------------------------------------------------------------------------------------------------------
CREATE TABLE IF NOT EXISTS obligation_dispute_remedy_fulfilments (
    fulfilment_id         TEXT        NOT NULL,
    tenant_id             TEXT        NOT NULL,
    dispute_id            TEXT        NOT NULL,
    obligation_id         TEXT        NOT NULL,
    legal_entity_id       TEXT        NOT NULL,
    remedy_ref            TEXT        NOT NULL,
    evidence_ref          TEXT        NOT NULL,
    evidence_verification TEXT        NOT NULL DEFAULT 'UNVERIFIED',
    note                  TEXT        NOT NULL DEFAULT '',
    recorded_by           TEXT        NOT NULL,
    recorded_subject      TEXT        NOT NULL,
    recorded_at           TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
    idempotency_key       TEXT        NOT NULL,
    correlation_id        TEXT        NOT NULL DEFAULT '',
    PRIMARY KEY (fulfilment_id, tenant_id),
    CONSTRAINT uq_obl_fulfilment_idem UNIQUE (tenant_id, dispute_id, idempotency_key),
    CONSTRAINT ck_obl_fulfilment_text CHECK (btrim(remedy_ref) <> '' AND btrim(evidence_ref) <> '' AND btrim(idempotency_key) <> '' AND btrim(recorded_by) <> ''),
    -- no verifier exists in this service: a recorded fulfilment is never marked verified here
    CONSTRAINT ck_obl_fulfilment_verification CHECK (evidence_verification = 'UNVERIFIED')
);
CREATE INDEX IF NOT EXISTS idx_obl_fulfilment_dispute ON obligation_dispute_remedy_fulfilments (tenant_id, dispute_id, recorded_at);

CREATE OR REPLACE FUNCTION obligation_dispute_remedy_fulfilments_guard() RETURNS trigger AS $$
DECLARE
    st TEXT;
BEGIN
    IF TG_OP <> 'INSERT' THEN
        RAISE EXCEPTION 'obligation_dispute_remedy_fulfilments is append-only';
    END IF;
    SELECT status INTO st FROM obligation_disputes WHERE tenant_id = NEW.tenant_id AND dispute_id = NEW.dispute_id;
    IF NOT FOUND OR st <> 'RESOLVED' THEN
        RAISE EXCEPTION 'a remedy fulfilment needs a RESOLVED case';
    END IF;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;
DROP TRIGGER IF EXISTS trg_obl_fulfilments_guard ON obligation_dispute_remedy_fulfilments;
CREATE TRIGGER trg_obl_fulfilments_guard BEFORE INSERT OR UPDATE OR DELETE ON obligation_dispute_remedy_fulfilments
    FOR EACH ROW EXECUTE FUNCTION obligation_dispute_remedy_fulfilments_guard();

ALTER TABLE obligation_dispute_remedy_fulfilments ENABLE ROW LEVEL SECURITY;
ALTER TABLE obligation_dispute_remedy_fulfilments FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS obligation_dispute_remedy_fulfilments_tenant_isolation ON obligation_dispute_remedy_fulfilments;
CREATE POLICY obligation_dispute_remedy_fulfilments_tenant_isolation ON obligation_dispute_remedy_fulfilments FOR ALL
    USING (tenant_id = current_setting('app.tenant_id', true))
    WITH CHECK (tenant_id = current_setting('app.tenant_id', true));

-- ------------------------------------------------------------------------------------------------------------------
-- F6: cross-tenant SELECT-only scan of ENGAGED switches for the review-overdue sweep.
-- ------------------------------------------------------------------------------------------------------------------
DROP POLICY IF EXISTS legal_containment_switches_overdue_scan ON legal_containment_switches;
CREATE POLICY legal_containment_switches_overdue_scan ON legal_containment_switches FOR SELECT
    USING (COALESCE(NULLIF(current_setting('app.containment_overdue_scan', true), ''), 'false') = 'true');
DROP POLICY IF EXISTS legal_tenant_containment_overdue_scan ON legal_tenant_containment;
CREATE POLICY legal_tenant_containment_overdue_scan ON legal_tenant_containment FOR SELECT
    USING (COALESCE(NULLIF(current_setting('app.containment_overdue_scan', true), ''), 'false') = 'true');

-- ------------------------------------------------------------------------------------------------------------------
-- Guard of the case row: the 000016 guard, plus (D4) OPEN -> ESCALATED only as an urgent escalation, an immutable urgent
-- flag, and (B9) a withdrawal recorded with an UNAVAILABLE or NOT_CONFIGURED hold check only after an APPROVED review.
-- ------------------------------------------------------------------------------------------------------------------
CREATE OR REPLACE FUNCTION obligation_disputes_guard() RETURNS trigger AS $$
DECLARE
    recon TEXT[] := ARRAY['reconciliation_status','reconciliation_note','reconciled_by','reconciled_at','quarantine_reconciliation_id','updated_at','row_version'];
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'obligation_disputes rows are never deleted';
    END IF;
    IF OLD.status IN ('RESOLVED','WITHDRAWN') THEN
        -- The only change a closed case ever takes: a quarantined case is marked RECONCILED by an approved reconciliation.
        -- Nothing but the reconciliation columns, the version and updated_at may differ.
        IF OLD.reconciliation_status = 'QUARANTINED' AND NEW.reconciliation_status = 'RECONCILED'
           AND OLD.quarantine_reconciliation_id IS NULL AND NEW.quarantine_reconciliation_id IS NOT NULL
           AND NEW.status = OLD.status AND NEW.outcome_code IS NOT DISTINCT FROM OLD.outcome_code
           AND (to_jsonb(NEW) - recon) = (to_jsonb(OLD) - recon)
           AND EXISTS (SELECT 1 FROM obligation_dispute_quarantine_reconciliations r
                        WHERE r.tenant_id = OLD.tenant_id AND r.reconciliation_id = NEW.quarantine_reconciliation_id
                          AND r.dispute_id = OLD.dispute_id AND r.status = 'APPROVED') THEN
            NEW.row_version = OLD.row_version + 1;
            RETURN NEW;
        END IF;
        RAISE EXCEPTION 'a closed obligation dispute cannot change';
    END IF;
    IF NEW.status <> OLD.status AND NOT (
           (OLD.status = 'OPEN'      AND NEW.status IN ('IN_REVIEW','WITHDRAWN'))
        OR (OLD.status = 'OPEN'      AND NEW.status = 'ESCALATED' AND NEW.escalation_urgent AND OLD.review_started_at IS NULL
            AND btrim(coalesce(NEW.escalation_reason,'')) <> '')
        OR (OLD.status = 'IN_REVIEW' AND NEW.status IN ('ESCALATED','RESOLVED','WITHDRAWN'))
        OR (OLD.status = 'ESCALATED' AND NEW.status IN ('RESOLVED','WITHDRAWN'))) THEN
        RAISE EXCEPTION 'illegal obligation dispute transition % -> %', OLD.status, NEW.status;
    END IF;
    IF NEW.escalation_urgent IS DISTINCT FROM OLD.escalation_urgent AND NOT (
           OLD.status = 'OPEN' AND NEW.status = 'ESCALATED' AND NEW.escalation_urgent) THEN
        RAISE EXCEPTION 'the urgent flag is set only by an urgent escalation from OPEN and cannot change';
    END IF;
    IF NEW.dispute_id <> OLD.dispute_id OR NEW.tenant_id <> OLD.tenant_id OR NEW.obligation_id <> OLD.obligation_id
       OR NEW.raised_by <> OLD.raised_by OR NEW.reason <> OLD.reason OR NEW.raised_at <> OLD.raised_at
       OR NEW.disputed_scope <> OLD.disputed_scope OR NEW.legacy_origin <> OLD.legacy_origin
       OR NEW.decision_model <> OLD.decision_model
       OR NEW.obligation_revision IS DISTINCT FROM OLD.obligation_revision
       OR NEW.obligation_status_at_raise IS DISTINCT FROM OLD.obligation_status_at_raise
       OR NEW.breach_snapshot IS DISTINCT FROM OLD.breach_snapshot
       OR NEW.originator_subject IS DISTINCT FROM OLD.originator_subject THEN
        RAISE EXCEPTION 'the facts of a raised obligation dispute cannot change';
    END IF;
    IF NEW.quarantine_reconciliation_id IS DISTINCT FROM OLD.quarantine_reconciliation_id THEN
        RAISE EXCEPTION 'only the quarantine reconciliation of a closed case sets quarantine_reconciliation_id';
    END IF;
    IF OLD.override_at IS NOT NULL AND (NEW.override_at IS DISTINCT FROM OLD.override_at
       OR NEW.override_revised_due_date IS DISTINCT FROM OLD.override_revised_due_date
       OR NEW.override_authority IS DISTINCT FROM OLD.override_authority) THEN
        RAISE EXCEPTION 'a recorded deadline override cannot change';
    END IF;
    IF OLD.withdrawal_legal_hold_check IS NOT NULL AND NEW.withdrawal_legal_hold_check IS DISTINCT FROM OLD.withdrawal_legal_hold_check THEN
        RAISE EXCEPTION 'the recorded legal hold check of a withdrawal cannot change';
    END IF;
    IF NEW.status = 'WITHDRAWN' AND OLD.status <> 'WITHDRAWN' AND NEW.withdrawal_legal_hold_check IN ('UNAVAILABLE','NOT_CONFIGURED')
       AND NOT EXISTS (SELECT 1 FROM obligation_dispute_withdrawal_reviews r
                        WHERE r.tenant_id = OLD.tenant_id AND r.dispute_id = OLD.dispute_id AND r.status = 'APPROVED') THEN
        RAISE EXCEPTION 'a withdrawal with an unavailable or unconfigured legal hold source needs an approved withdrawal review';
    END IF;
    NEW.row_version = OLD.row_version + 1;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;

COMMIT;
