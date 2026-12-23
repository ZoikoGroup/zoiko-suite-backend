-- CTO round-2 directive Q8 (ZS-LEG-CTO-002 s6): obligation dispute lifecycle and outcome taxonomy.
--
--   * Stored states become the directive's names: RAISED -> OPEN, UNDER_REVIEW -> IN_REVIEW. Lifecycle:
--     OPEN -> IN_REVIEW -> ESCALATED (optional) -> RESOLVED | WITHDRAWN (OPEN may also be WITHDRAWN). The guard trigger
--     refuses every other transition, so a state cannot drift even if a writer bypasses the service.
--   * Outcome codes: UPHELD, REJECTED, PARTIALLY_UPHELD, SETTLED are merits outcomes and the only ones a RESOLVED case may
--     carry. WITHDRAWN is the outcome of a WITHDRAWN case and of nothing else; it is never a merits resolution.
--   * A decision (decision_model 2) must carry reason, itemised scope (PARTIALLY_UPHELD), evidence, adjudicator (already
--     independent of the originator by ck_obl_dispute_checker / ck_obl_dispute_subject_checker), policy (rule) version,
--     decision date, effective date and, for every outcome that grants something, remedy references. Rows decided before
--     this migration are decision_model 1 and keep what they have; nothing is back-filled with invented values.
--   * A finalised decision is never edited. A correction is a new, versioned row in obligation_dispute_successors
--     (append-only; version n supersedes n-1; version 0 is the original decision on the case row).
--   * Existing data: states are mapped, WITHDRAWN cases get outcome WITHDRAWN where it was missing, and rows that cannot be
--     mapped (a RESOLVED case recorded with outcome WITHDRAWN, a WITHDRAWN case with a merits outcome) are copied to
--     obligation_dispute_quarantine and flagged reconciliation_status = QUARANTINED for supervised reconciliation. Nothing
--     is deleted. History rows in obligation_dispute_events are append-only and keep the names they were written with.
BEGIN;

-- Maintenance window: the service role is subject to FORCE RLS and the guard refuses edits to closed cases. Both are
-- lifted for this migration only (owner-only, as 000008 already requires) and restored below.
ALTER TABLE obligation_disputes NO FORCE ROW LEVEL SECURITY;
ALTER TABLE obligation_disputes DISABLE TRIGGER trg_obligation_disputes_guard;

ALTER TABLE obligation_disputes
    ADD COLUMN IF NOT EXISTS scope_items              JSONB    NOT NULL DEFAULT '[]'::jsonb,
    ADD COLUMN IF NOT EXISTS resolution_evidence_refs JSONB    NOT NULL DEFAULT '[]'::jsonb,
    ADD COLUMN IF NOT EXISTS decision_date            DATE,
    ADD COLUMN IF NOT EXISTS effective_date           DATE;
-- Every row that exists now was decided (or is being decided) before the directive: the default marks them model 1
-- without an UPDATE; new rows default to 2.
ALTER TABLE obligation_disputes ADD COLUMN IF NOT EXISTS decision_model SMALLINT NOT NULL DEFAULT 1;
ALTER TABLE obligation_disputes ALTER COLUMN decision_model SET DEFAULT 2;

-- State rename (open rows only carry the old names).
ALTER TABLE obligation_disputes DROP CONSTRAINT IF EXISTS ck_obl_dispute_status;
DROP INDEX IF EXISTS uq_obl_dispute_one_open;
UPDATE obligation_disputes SET status = 'OPEN'      WHERE status = 'RAISED';
UPDATE obligation_disputes SET status = 'IN_REVIEW' WHERE status = 'UNDER_REVIEW';
ALTER TABLE obligation_disputes ALTER COLUMN status SET DEFAULT 'OPEN';
ALTER TABLE obligation_disputes ADD CONSTRAINT ck_obl_dispute_status
    CHECK (status IN ('OPEN','IN_REVIEW','ESCALATED','RESOLVED','WITHDRAWN'));
-- One open case per occurrence: a partial unique index over every non-terminal state, so two concurrent creations
-- cannot both succeed whatever the writer.
CREATE UNIQUE INDEX uq_obl_dispute_one_open ON obligation_disputes (tenant_id, obligation_id)
    WHERE status IN ('OPEN','IN_REVIEW','ESCALATED');

-- Quarantine of rows the new taxonomy cannot represent.
ALTER TABLE obligation_disputes DROP CONSTRAINT IF EXISTS ck_obl_dispute_reconciliation;
ALTER TABLE obligation_disputes ADD CONSTRAINT ck_obl_dispute_reconciliation
    CHECK (reconciliation_status IN ('NONE','NEEDS_RECONCILIATION','RECONCILED','QUARANTINED'));

CREATE TABLE IF NOT EXISTS obligation_dispute_quarantine (
    quarantine_id  BIGSERIAL   PRIMARY KEY,
    tenant_id      TEXT        NOT NULL,
    dispute_id     TEXT        NOT NULL,
    reason         TEXT        NOT NULL,
    row_snapshot   JSONB       NOT NULL,
    quarantined_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (tenant_id, dispute_id)
);

-- Map: a WITHDRAWN case with no recorded outcome has the outcome WITHDRAWN by definition.
UPDATE obligation_disputes SET outcome_code = 'WITHDRAWN' WHERE status = 'WITHDRAWN' AND outcome_code IS NULL;

-- Unmappable: a merits resolution recorded with outcome WITHDRAWN, or a withdrawal recorded with a merits outcome.
INSERT INTO obligation_dispute_quarantine (tenant_id, dispute_id, reason, row_snapshot)
SELECT d.tenant_id, d.dispute_id,
       CASE WHEN d.status = 'RESOLVED' THEN 'RESOLVED case recorded with outcome WITHDRAWN: a withdrawal is not a merits resolution'
            ELSE 'WITHDRAWN case recorded with merits outcome ' || d.outcome_code END,
       to_jsonb(d)
  FROM obligation_disputes d
 WHERE (d.status = 'RESOLVED' AND d.outcome_code = 'WITHDRAWN')
    OR (d.status = 'WITHDRAWN' AND d.outcome_code <> 'WITHDRAWN')
ON CONFLICT (tenant_id, dispute_id) DO NOTHING;
UPDATE obligation_disputes d SET reconciliation_status = 'QUARANTINED',
       reconciliation_note = 'quarantined by migration 000010: ' || q.reason || '; see obligation_dispute_quarantine'
  FROM obligation_dispute_quarantine q
 WHERE q.tenant_id = d.tenant_id AND q.dispute_id = d.dispute_id;

ALTER TABLE obligation_disputes DROP CONSTRAINT IF EXISTS ck_obl_dispute_state_outcome;
ALTER TABLE obligation_disputes ADD CONSTRAINT ck_obl_dispute_state_outcome CHECK (
       (status IN ('OPEN','IN_REVIEW','ESCALATED') AND outcome_code IS NULL)
    OR (status = 'WITHDRAWN' AND (COALESCE(outcome_code, '') = 'WITHDRAWN' OR reconciliation_status = 'QUARANTINED'))
    OR (status = 'RESOLVED' AND (COALESCE(outcome_code, '') IN ('UPHELD','REJECTED','PARTIALLY_UPHELD','SETTLED')
         OR ((legacy_origin OR reconciliation_status = 'QUARANTINED') AND (outcome_code IS NULL OR outcome_code = 'WITHDRAWN')))));

ALTER TABLE obligation_disputes DROP CONSTRAINT IF EXISTS ck_obl_dispute_decision_complete;
ALTER TABLE obligation_disputes ADD CONSTRAINT ck_obl_dispute_decision_complete CHECK (
    status <> 'RESOLVED' OR decision_model < 2 OR (
        decision_date IS NOT NULL AND effective_date IS NOT NULL
        AND resolution IS NOT NULL AND btrim(resolution) <> ''
        AND resolved_by IS NOT NULL AND resolved_subject IS NOT NULL
        AND jsonb_typeof(resolution_evidence_refs) = 'array' AND jsonb_array_length(resolution_evidence_refs) > 0
        AND (outcome_code <> 'PARTIALLY_UPHELD' OR (jsonb_typeof(scope_items) = 'array' AND jsonb_array_length(scope_items) > 0))
        AND (outcome_code = 'REJECTED' OR (jsonb_typeof(remedy_command_refs) = 'array' AND jsonb_array_length(remedy_command_refs) > 0))));

-- Guard: the 000008 guard plus the transition matrix.
CREATE OR REPLACE FUNCTION obligation_disputes_guard() RETURNS trigger AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'obligation_disputes rows are never deleted';
    END IF;
    IF OLD.status IN ('RESOLVED','WITHDRAWN') THEN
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
    IF OLD.override_at IS NOT NULL AND (NEW.override_at IS DISTINCT FROM OLD.override_at
       OR NEW.override_revised_due_date IS DISTINCT FROM OLD.override_revised_due_date
       OR NEW.override_authority IS DISTINCT FROM OLD.override_authority) THEN
        RAISE EXCEPTION 'a recorded deadline override cannot change';
    END IF;
    NEW.row_version = OLD.row_version + 1;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;

ALTER TABLE obligation_disputes ENABLE TRIGGER trg_obligation_disputes_guard;
ALTER TABLE obligation_disputes FORCE ROW LEVEL SECURITY;

-- Successor decisions: the only way a finalised decision is corrected. Append-only; the previous decision stays.
CREATE TABLE IF NOT EXISTS obligation_dispute_successors (
    tenant_id          TEXT        NOT NULL,
    dispute_id         TEXT        NOT NULL,
    successor_version  INTEGER     NOT NULL,
    supersedes_version INTEGER     NOT NULL,
    obligation_id      TEXT        NOT NULL,
    legal_entity_id    TEXT        NOT NULL,
    outcome_code       TEXT        NOT NULL,
    reason             TEXT        NOT NULL,
    resolution_scope   TEXT        NOT NULL,
    scope_items        JSONB       NOT NULL DEFAULT '[]'::jsonb,
    evidence_refs      JSONB       NOT NULL DEFAULT '[]'::jsonb,
    adjudicator_id     TEXT        NOT NULL,
    adjudicator_subject TEXT       NOT NULL,
    policy_version     TEXT        NOT NULL,
    decision_date      DATE        NOT NULL,
    effective_date     DATE        NOT NULL,
    remedy_command_refs JSONB      NOT NULL DEFAULT '[]'::jsonb,
    correlation_id     TEXT        NOT NULL DEFAULT '',
    recorded_at        TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (tenant_id, dispute_id, successor_version),
    CONSTRAINT ck_obl_successor_version CHECK (successor_version >= 1 AND supersedes_version = successor_version - 1),
    CONSTRAINT ck_obl_successor_outcome CHECK (outcome_code IN ('UPHELD','REJECTED','PARTIALLY_UPHELD','SETTLED')),
    CONSTRAINT ck_obl_successor_scope CHECK (resolution_scope IN ('OBLIGATION','BREACH','FULFILMENT','DUE_DATE')),
    CONSTRAINT ck_obl_successor_text CHECK (btrim(reason) <> '' AND btrim(policy_version) <> '' AND btrim(adjudicator_id) <> '' AND btrim(adjudicator_subject) <> ''),
    CONSTRAINT ck_obl_successor_evidence CHECK (jsonb_typeof(evidence_refs) = 'array' AND jsonb_array_length(evidence_refs) > 0),
    CONSTRAINT ck_obl_successor_items CHECK (outcome_code <> 'PARTIALLY_UPHELD' OR (jsonb_typeof(scope_items) = 'array' AND jsonb_array_length(scope_items) > 0)),
    CONSTRAINT ck_obl_successor_remedy CHECK (outcome_code = 'REJECTED' OR (jsonb_typeof(remedy_command_refs) = 'array' AND jsonb_array_length(remedy_command_refs) > 0))
);

CREATE OR REPLACE FUNCTION obligation_dispute_successors_guard() RETURNS trigger AS $$
DECLARE
    c      RECORD;
    latest INTEGER;
BEGIN
    IF TG_OP <> 'INSERT' THEN
        RAISE EXCEPTION 'obligation_dispute_successors is append-only';
    END IF;
    SELECT status, raised_by, originator_subject INTO c FROM obligation_disputes
     WHERE tenant_id = NEW.tenant_id AND dispute_id = NEW.dispute_id;
    IF NOT FOUND OR c.status <> 'RESOLVED' THEN
        RAISE EXCEPTION 'a successor decision needs a RESOLVED case';
    END IF;
    IF NEW.adjudicator_id = c.raised_by OR NEW.adjudicator_subject = c.raised_by
       OR (c.originator_subject IS NOT NULL AND (NEW.adjudicator_id = c.originator_subject OR NEW.adjudicator_subject = c.originator_subject)) THEN
        RAISE EXCEPTION 'the adjudicator of a successor decision must be independent of the principal who raised the case';
    END IF;
    SELECT COALESCE(MAX(successor_version), 0) INTO latest FROM obligation_dispute_successors
     WHERE tenant_id = NEW.tenant_id AND dispute_id = NEW.dispute_id;
    IF NEW.supersedes_version <> latest THEN
        RAISE EXCEPTION 'a successor decision must supersede the current decision (version %)', latest;
    END IF;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;
DROP TRIGGER IF EXISTS trg_obligation_dispute_successors_guard ON obligation_dispute_successors;
CREATE TRIGGER trg_obligation_dispute_successors_guard BEFORE INSERT OR UPDATE OR DELETE ON obligation_dispute_successors
    FOR EACH ROW EXECUTE FUNCTION obligation_dispute_successors_guard();

ALTER TABLE obligation_dispute_successors ENABLE ROW LEVEL SECURITY;
ALTER TABLE obligation_dispute_successors FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS obligation_dispute_successors_tenant_isolation ON obligation_dispute_successors;
CREATE POLICY obligation_dispute_successors_tenant_isolation ON obligation_dispute_successors FOR ALL
    USING (tenant_id = current_setting('app.tenant_id', true))
    WITH CHECK (tenant_id = current_setting('app.tenant_id', true));

ALTER TABLE obligation_dispute_quarantine ENABLE ROW LEVEL SECURITY;
ALTER TABLE obligation_dispute_quarantine FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS obligation_dispute_quarantine_tenant_isolation ON obligation_dispute_quarantine;
CREATE POLICY obligation_dispute_quarantine_tenant_isolation ON obligation_dispute_quarantine FOR ALL
    USING (tenant_id = current_setting('app.tenant_id', true))
    WITH CHECK (tenant_id = current_setting('app.tenant_id', true));

COMMIT;
