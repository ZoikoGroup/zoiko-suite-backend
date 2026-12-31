-- CTO round-2 directive Q8 (ZS-LEG-CTO-002 s6): supervised reconciliation of QUARANTINED dispute cases.
--
-- Migration 000010 quarantined the rows the outcome taxonomy cannot represent (a RESOLVED case with outcome WITHDRAWN, a
-- WITHDRAWN case with a merits outcome) and left them flagged reconciliation_status = QUARANTINED; no command could clear
-- the flag. This migration adds the only way: a maker-checker reconciliation.
--
--   * obligation_dispute_quarantine_reconciliations: one reviewer PROPOSES the correct state/outcome mapping (reason,
--     evidence, rule version, decision and effective dates, remedy refs under the Q8 rules); a DIFFERENT principal who is
--     also independent of the principal who raised the case APPROVES or REJECTS it. A proposal's facts never change; its
--     decision is written once (PROPOSED -> APPROVED | REJECTED); rows are never deleted. One proposal may wait per case.
--   * Only an approval moves the case row's reconciliation_status QUARANTINED -> RECONCILED (and records which
--     reconciliation did it in quarantine_reconciliation_id). The guard on obligation_disputes still refuses every other
--     change to a closed case: for that one transition it allows nothing but the reconciliation columns, the version and
--     updated_at to differ, and only when the approved reconciliation exists. status, outcome_code and every decision fact
--     of the case row stay exactly as they were recorded; the reconciled mapping is read from the reconciliation record.
--   * obligation_dispute_quarantine (the copy of the row as it was) becomes append-only.
--   * The obligation is not touched: no status, due date, breach, tolling or waiver change.
BEGIN;

ALTER TABLE obligation_disputes ADD COLUMN IF NOT EXISTS quarantine_reconciliation_id TEXT;

-- A RECONCILED case keeps the status/outcome pair it was quarantined for; the pair is only legal while quarantined or once
-- an approved reconciliation is recorded on the row.
ALTER TABLE obligation_disputes DROP CONSTRAINT IF EXISTS ck_obl_dispute_state_outcome;
ALTER TABLE obligation_disputes ADD CONSTRAINT ck_obl_dispute_state_outcome CHECK (
       (status IN ('OPEN','IN_REVIEW','ESCALATED') AND outcome_code IS NULL)
    OR (status = 'WITHDRAWN' AND (COALESCE(outcome_code, '') = 'WITHDRAWN'
         OR reconciliation_status = 'QUARANTINED' OR quarantine_reconciliation_id IS NOT NULL))
    OR (status = 'RESOLVED' AND (COALESCE(outcome_code, '') IN ('UPHELD','REJECTED','PARTIALLY_UPHELD','SETTLED')
         OR ((legacy_origin OR reconciliation_status = 'QUARANTINED' OR quarantine_reconciliation_id IS NOT NULL)
             AND (outcome_code IS NULL OR outcome_code = 'WITHDRAWN')))));
ALTER TABLE obligation_disputes DROP CONSTRAINT IF EXISTS ck_obl_dispute_quarantine_reconciliation;
ALTER TABLE obligation_disputes ADD CONSTRAINT ck_obl_dispute_quarantine_reconciliation CHECK (
    quarantine_reconciliation_id IS NULL OR reconciliation_status = 'RECONCILED');

CREATE TABLE IF NOT EXISTS obligation_dispute_quarantine_reconciliations (
    reconciliation_id        TEXT        NOT NULL,
    tenant_id                TEXT        NOT NULL,
    dispute_id               TEXT        NOT NULL,
    obligation_id            TEXT        NOT NULL,
    legal_entity_id          TEXT        NOT NULL,
    status                   TEXT        NOT NULL DEFAULT 'PROPOSED',
    case_status_at_proposal  TEXT        NOT NULL,
    case_outcome_at_proposal TEXT,
    case_row_version_at_proposal BIGINT  NOT NULL,
    target_state             TEXT        NOT NULL,
    outcome_code             TEXT        NOT NULL,
    reason                   TEXT        NOT NULL,
    scope_items              JSONB       NOT NULL DEFAULT '[]'::jsonb,
    evidence_refs            JSONB       NOT NULL DEFAULT '[]'::jsonb,
    policy_version           TEXT        NOT NULL,
    decision_date            DATE        NOT NULL,
    effective_date           DATE        NOT NULL,
    remedy_command_refs      JSONB       NOT NULL DEFAULT '[]'::jsonb,
    proposed_by              TEXT        NOT NULL,
    proposed_subject         TEXT        NOT NULL,
    proposed_at              TIMESTAMPTZ NOT NULL DEFAULT now(),
    decided_by               TEXT,
    decided_subject          TEXT,
    decided_at               TIMESTAMPTZ,
    decision_note            TEXT,
    correlation_id           TEXT        NOT NULL DEFAULT '',
    row_version              BIGINT      NOT NULL DEFAULT 1,
    PRIMARY KEY (tenant_id, reconciliation_id),
    CONSTRAINT ck_obl_qrec_status CHECK (status IN ('PROPOSED','APPROVED','REJECTED')),
    -- exactly the controlled taxonomy: RESOLVED needs a merits outcome, WITHDRAWN is withdrawn and nothing else
    CONSTRAINT ck_obl_qrec_mapping CHECK (
           (target_state = 'RESOLVED'  AND outcome_code IN ('UPHELD','REJECTED','PARTIALLY_UPHELD','SETTLED'))
        OR (target_state = 'WITHDRAWN' AND outcome_code = 'WITHDRAWN')),
    CONSTRAINT ck_obl_qrec_text CHECK (btrim(reason) <> '' AND btrim(policy_version) <> '' AND btrim(proposed_by) <> '' AND btrim(proposed_subject) <> ''),
    CONSTRAINT ck_obl_qrec_evidence CHECK (jsonb_typeof(evidence_refs) = 'array' AND jsonb_array_length(evidence_refs) > 0),
    CONSTRAINT ck_obl_qrec_items CHECK (
        (outcome_code = 'PARTIALLY_UPHELD' AND jsonb_typeof(scope_items) = 'array' AND jsonb_array_length(scope_items) > 0)
        OR (outcome_code <> 'PARTIALLY_UPHELD' AND jsonb_array_length(scope_items) = 0)),
    CONSTRAINT ck_obl_qrec_remedy CHECK (
        (outcome_code IN ('UPHELD','PARTIALLY_UPHELD','SETTLED') AND jsonb_typeof(remedy_command_refs) = 'array' AND jsonb_array_length(remedy_command_refs) > 0)
        OR (outcome_code IN ('REJECTED','WITHDRAWN') AND jsonb_array_length(remedy_command_refs) = 0)),
    CONSTRAINT ck_obl_qrec_decided CHECK (
        (status = 'PROPOSED' AND decided_by IS NULL AND decided_subject IS NULL AND decided_at IS NULL)
        OR (status IN ('APPROVED','REJECTED') AND btrim(COALESCE(decided_by, '')) <> '' AND btrim(COALESCE(decided_subject, '')) <> '' AND decided_at IS NOT NULL)),
    CONSTRAINT ck_obl_qrec_reject_note CHECK (status <> 'REJECTED' OR btrim(COALESCE(decision_note, '')) <> '')
);

-- One proposal waits per case, whatever the writer: two concurrent proposals cannot both succeed.
CREATE UNIQUE INDEX IF NOT EXISTS uq_obl_qrec_one_pending ON obligation_dispute_quarantine_reconciliations (tenant_id, dispute_id)
    WHERE status = 'PROPOSED';
CREATE INDEX IF NOT EXISTS ix_obl_qrec_dispute ON obligation_dispute_quarantine_reconciliations (tenant_id, dispute_id, proposed_at);

CREATE OR REPLACE FUNCTION obligation_dispute_qrec_guard() RETURNS trigger AS $$
DECLARE
    c        RECORD;
    raisers  TEXT[];
    proposer TEXT[];
    decider  TEXT[];
    fixed    TEXT[] := ARRAY['status','decided_by','decided_subject','decided_at','decision_note','row_version'];
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'quarantine reconciliations are never deleted';
    END IF;
    SELECT d.status, d.raised_by, d.originator_subject, d.reconciliation_status, d.row_version, d.outcome_code
      INTO c FROM obligation_disputes d WHERE d.tenant_id = NEW.tenant_id AND d.dispute_id = NEW.dispute_id;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'quarantine reconciliation needs an existing case';
    END IF;
    raisers := ARRAY(SELECT x FROM unnest(ARRAY[lower(btrim(c.raised_by)), lower(btrim(c.originator_subject))]) x WHERE x IS NOT NULL AND x <> '');

    IF TG_OP = 'INSERT' THEN
        IF NEW.status <> 'PROPOSED' THEN
            RAISE EXCEPTION 'a quarantine reconciliation starts as PROPOSED';
        END IF;
        IF c.status NOT IN ('RESOLVED','WITHDRAWN') OR c.reconciliation_status <> 'QUARANTINED'
           OR NOT EXISTS (SELECT 1 FROM obligation_dispute_quarantine q WHERE q.tenant_id = NEW.tenant_id AND q.dispute_id = NEW.dispute_id) THEN
            RAISE EXCEPTION 'only a quarantined case can be reconciled';
        END IF;
        IF NEW.case_status_at_proposal <> c.status OR NEW.case_outcome_at_proposal IS DISTINCT FROM c.outcome_code
           OR NEW.case_row_version_at_proposal <> c.row_version THEN
            RAISE EXCEPTION 'the proposal must state the quarantined case as it stands';
        END IF;
        proposer := ARRAY[lower(btrim(NEW.proposed_by)), lower(btrim(NEW.proposed_subject))];
        IF proposer && raisers THEN
            RAISE EXCEPTION 'the principal who raised the case may not propose its reconciliation';
        END IF;
        RETURN NEW;
    END IF;

    -- UPDATE: the one permitted change is the write-once decision of a pending proposal.
    IF OLD.status <> 'PROPOSED' THEN
        RAISE EXCEPTION 'a decided quarantine reconciliation cannot change';
    END IF;
    IF NEW.status NOT IN ('APPROVED','REJECTED') THEN
        RAISE EXCEPTION 'a pending quarantine reconciliation can only be approved or rejected';
    END IF;
    IF (to_jsonb(NEW) - fixed) <> (to_jsonb(OLD) - fixed) THEN
        RAISE EXCEPTION 'the facts of a quarantine reconciliation proposal cannot change';
    END IF;
    proposer := ARRAY[lower(btrim(OLD.proposed_by)), lower(btrim(OLD.proposed_subject))];
    decider  := ARRAY[lower(btrim(COALESCE(NEW.decided_by, ''))), lower(btrim(COALESCE(NEW.decided_subject, '')))];
    IF decider && proposer OR decider && raisers THEN
        RAISE EXCEPTION 'the adjudicator of a quarantine reconciliation must be independent of the proposer and of the principal who raised the case';
    END IF;
    IF NEW.status = 'APPROVED' AND (c.status NOT IN ('RESOLVED','WITHDRAWN') OR c.reconciliation_status <> 'QUARANTINED') THEN
        RAISE EXCEPTION 'only a quarantined case can be reconciled';
    END IF;
    NEW.row_version = OLD.row_version + 1;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;
DROP TRIGGER IF EXISTS trg_obligation_dispute_qrec_guard ON obligation_dispute_quarantine_reconciliations;
CREATE TRIGGER trg_obligation_dispute_qrec_guard BEFORE INSERT OR UPDATE OR DELETE ON obligation_dispute_quarantine_reconciliations
    FOR EACH ROW EXECUTE FUNCTION obligation_dispute_qrec_guard();

ALTER TABLE obligation_dispute_quarantine_reconciliations ENABLE ROW LEVEL SECURITY;
ALTER TABLE obligation_dispute_quarantine_reconciliations FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS obligation_dispute_qrec_tenant_isolation ON obligation_dispute_quarantine_reconciliations;
CREATE POLICY obligation_dispute_qrec_tenant_isolation ON obligation_dispute_quarantine_reconciliations FOR ALL
    USING (tenant_id = current_setting('app.tenant_id', true))
    WITH CHECK (tenant_id = current_setting('app.tenant_id', true));

-- The quarantine copy of the row as it was is evidence: append-only from here on.
CREATE OR REPLACE FUNCTION obligation_dispute_quarantine_guard() RETURNS trigger AS $$
BEGIN
    RAISE EXCEPTION 'obligation_dispute_quarantine is append-only';
END;
$$ LANGUAGE plpgsql;
DROP TRIGGER IF EXISTS trg_obligation_dispute_quarantine_guard ON obligation_dispute_quarantine;
CREATE TRIGGER trg_obligation_dispute_quarantine_guard BEFORE UPDATE OR DELETE ON obligation_dispute_quarantine
    FOR EACH ROW EXECUTE FUNCTION obligation_dispute_quarantine_guard();

-- Guard of the case row: the 000010 guard, plus one narrow exception for a closed case.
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
        OR (OLD.status = 'IN_REVIEW' AND NEW.status IN ('ESCALATED','RESOLVED','WITHDRAWN'))
        OR (OLD.status = 'ESCALATED' AND NEW.status IN ('RESOLVED','WITHDRAWN'))) THEN
        RAISE EXCEPTION 'illegal obligation dispute transition % -> %', OLD.status, NEW.status;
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
    NEW.row_version = OLD.row_version + 1;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;

COMMIT;
