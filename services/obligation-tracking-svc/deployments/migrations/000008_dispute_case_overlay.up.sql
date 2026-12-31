-- CTO directive Q1-Q4 (LEG-07 obligation disputes). Extends the dispute aggregate of migration 000007; additive only.
--
--   Q1  A case is linked to one obligation occurrence and the exact revision it was raised against
--       (obligation_revision, obligation_status_at_raise). The obligation keeps its own fulfilment/breach state; DISPUTED
--       is an overlay derived from an open case in the API, not a stored terminal flag. The legacy "mark DISPUTED"
--       command now creates a case through the same path. Rows that pre-date this migration are kept as they are and
--       flagged (legacy_origin, reconciliation_status) for a reviewer to reconcile; nothing is deleted.
--   Q2  Resolution carries an outcome code, reason (resolution), evidence, decision-maker (resolved_by + subject), scope,
--       policy version and timestamp. Independence from the originator is also checked on subject identity.
--       remedy_command_refs only REFERENCES a separate, separately authorised remedy command; nothing is applied.
--   Q4  deadline override: original date, revised date, authority and evidence, once per case. It is recorded, never
--       applied automatically.
BEGIN;

ALTER TABLE obligation_disputes
    ADD COLUMN IF NOT EXISTS obligation_revision        BIGINT,
    ADD COLUMN IF NOT EXISTS obligation_status_at_raise TEXT,
    ADD COLUMN IF NOT EXISTS breach_snapshot            JSONB,
    ADD COLUMN IF NOT EXISTS disputed_scope             TEXT        NOT NULL DEFAULT 'OBLIGATION',
    ADD COLUMN IF NOT EXISTS originator_subject         TEXT,
    ADD COLUMN IF NOT EXISTS reviewer_id                TEXT,
    ADD COLUMN IF NOT EXISTS reviewer_subject           TEXT,
    ADD COLUMN IF NOT EXISTS resolved_subject           TEXT,
    ADD COLUMN IF NOT EXISTS outcome_code               TEXT,
    ADD COLUMN IF NOT EXISTS resolution_scope           TEXT,
    ADD COLUMN IF NOT EXISTS policy_version             TEXT,
    ADD COLUMN IF NOT EXISTS remedy_command_refs        JSONB       NOT NULL DEFAULT '[]'::jsonb,
    ADD COLUMN IF NOT EXISTS override_original_due_date DATE,
    ADD COLUMN IF NOT EXISTS override_revised_due_date  DATE,
    ADD COLUMN IF NOT EXISTS override_authority         TEXT,
    ADD COLUMN IF NOT EXISTS override_evidence_refs     JSONB,
    ADD COLUMN IF NOT EXISTS override_by                TEXT,
    ADD COLUMN IF NOT EXISTS override_at                TIMESTAMPTZ,
    ADD COLUMN IF NOT EXISTS reconciliation_status      TEXT        NOT NULL DEFAULT 'NONE',
    ADD COLUMN IF NOT EXISTS reconciliation_note        TEXT,
    ADD COLUMN IF NOT EXISTS reconciled_by              TEXT,
    ADD COLUMN IF NOT EXISTS reconciled_at              TIMESTAMPTZ;

-- Every row that exists now pre-dates the directive: the default marks them legacy without an UPDATE (which the
-- closed-case guard would refuse); new rows default to FALSE.
ALTER TABLE obligation_disputes ADD COLUMN IF NOT EXISTS legacy_origin BOOLEAN NOT NULL DEFAULT TRUE;
ALTER TABLE obligation_disputes ALTER COLUMN legacy_origin SET DEFAULT FALSE;

ALTER TABLE obligation_disputes DROP CONSTRAINT IF EXISTS ck_obl_dispute_scope;
ALTER TABLE obligation_disputes ADD CONSTRAINT ck_obl_dispute_scope
    CHECK (disputed_scope IN ('OBLIGATION','BREACH','FULFILMENT','DUE_DATE'));
ALTER TABLE obligation_disputes DROP CONSTRAINT IF EXISTS ck_obl_dispute_outcome;
ALTER TABLE obligation_disputes ADD CONSTRAINT ck_obl_dispute_outcome
    CHECK (outcome_code IS NULL OR outcome_code IN ('UPHELD','REJECTED','PARTIALLY_UPHELD','SETTLED','WITHDRAWN'));
ALTER TABLE obligation_disputes DROP CONSTRAINT IF EXISTS ck_obl_dispute_decision;
ALTER TABLE obligation_disputes ADD CONSTRAINT ck_obl_dispute_decision
    CHECK (status <> 'RESOLVED' OR legacy_origin OR
           (outcome_code IS NOT NULL AND policy_version IS NOT NULL AND btrim(policy_version) <> '' AND resolution_scope IS NOT NULL));
ALTER TABLE obligation_disputes DROP CONSTRAINT IF EXISTS ck_obl_dispute_subject_checker;
ALTER TABLE obligation_disputes ADD CONSTRAINT ck_obl_dispute_subject_checker
    CHECK (originator_subject IS NULL OR
           ((resolved_subject IS NULL OR resolved_subject <> originator_subject) AND
            (reviewer_subject IS NULL OR reviewer_subject <> originator_subject)));
ALTER TABLE obligation_disputes DROP CONSTRAINT IF EXISTS ck_obl_dispute_override;
ALTER TABLE obligation_disputes ADD CONSTRAINT ck_obl_dispute_override
    CHECK ((override_at IS NULL AND override_original_due_date IS NULL AND override_revised_due_date IS NULL
            AND override_authority IS NULL AND override_evidence_refs IS NULL AND override_by IS NULL)
        OR (override_at IS NOT NULL AND override_original_due_date IS NOT NULL AND override_revised_due_date IS NOT NULL
            AND override_revised_due_date <> override_original_due_date
            AND override_authority IS NOT NULL AND btrim(override_authority) <> ''
            AND override_evidence_refs IS NOT NULL AND jsonb_array_length(override_evidence_refs) > 0 AND override_by IS NOT NULL));
ALTER TABLE obligation_disputes DROP CONSTRAINT IF EXISTS ck_obl_dispute_reconciliation;
ALTER TABLE obligation_disputes ADD CONSTRAINT ck_obl_dispute_reconciliation
    CHECK (reconciliation_status IN ('NONE','NEEDS_RECONCILIATION','RECONCILED'));

-- The guard of 000007 plus the new facts that never change once a case exists, and the one-shot deadline override.
CREATE OR REPLACE FUNCTION obligation_disputes_guard() RETURNS trigger AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'obligation_disputes rows are never deleted';
    END IF;
    IF OLD.status IN ('RESOLVED','WITHDRAWN') THEN
        RAISE EXCEPTION 'a closed obligation dispute cannot change';
    END IF;
    IF NEW.dispute_id <> OLD.dispute_id OR NEW.tenant_id <> OLD.tenant_id OR NEW.obligation_id <> OLD.obligation_id
       OR NEW.raised_by <> OLD.raised_by OR NEW.reason <> OLD.reason OR NEW.raised_at <> OLD.raised_at
       OR NEW.disputed_scope <> OLD.disputed_scope OR NEW.legacy_origin <> OLD.legacy_origin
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

-- Reconcile pre-existing data. The service role is subject to FORCE row level security, so lift it for this
-- migration only (re-forced below); both statements need the table owner, as migration 000002 already does.
ALTER TABLE obligations NO FORCE ROW LEVEL SECURITY;
ALTER TABLE obligation_disputes NO FORCE ROW LEVEL SECURITY;
ALTER TABLE obligation_dispute_events NO FORCE ROW LEVEL SECURITY;

-- An open case on an obligation that the legacy command also marked DISPUTED is ambiguous: the status before DISPUTED
-- was never recorded. Flag it; do not guess.
UPDATE obligation_disputes d SET reconciliation_status = 'NEEDS_RECONCILIATION',
       reconciliation_note = 'obligation carries the legacy terminal DISPUTED status as well as this open case; its status before DISPUTED was not recorded'
 WHERE d.status IN ('RAISED','UNDER_REVIEW','ESCALATED')
   AND EXISTS (SELECT 1 FROM obligations o WHERE o.tenant_id = d.tenant_id AND o.obligation_id = d.obligation_id AND o.status = 'DISPUTED');

-- A legacy DISPUTED obligation with no case gets one, built only from what the legacy command recorded.
INSERT INTO obligation_disputes (dispute_id, tenant_id, obligation_id, legal_entity_id, status, reason, evidence_refs, raised_by, raised_at,
                                 legacy_origin, reconciliation_status, reconciliation_note, obligation_status_at_raise, updated_at)
SELECT 'dsp-legacy-' || o.obligation_id, o.tenant_id, o.obligation_id, o.legal_entity_id, 'RAISED',
       COALESCE(NULLIF(btrim(o.dispute_reason), ''), 'legacy dispute: no reason was recorded'), '[]'::jsonb,
       COALESCE(NULLIF(o.disputed_by, ''), o.created_by), COALESCE(o.disputed_at, o.updated_at),
       TRUE, 'NEEDS_RECONCILIATION',
       'migrated from the legacy terminal DISPUTED status; the status before DISPUTED was not recorded and no evidence was attached',
       'DISPUTED', now()
  FROM obligations o
 WHERE o.status = 'DISPUTED'
   AND NOT EXISTS (SELECT 1 FROM obligation_disputes d WHERE d.tenant_id = o.tenant_id AND d.obligation_id = o.obligation_id
                    AND d.status IN ('RAISED','UNDER_REVIEW','ESCALATED'));

INSERT INTO obligation_dispute_events (tenant_id, dispute_id, seq, obligation_id, from_status, to_status, actor_id, note, evidence_refs, occurred_at)
SELECT d.tenant_id, d.dispute_id, 1, d.obligation_id, '', 'RAISED', d.raised_by, 'migrated from the legacy DISPUTED status', '[]'::jsonb, d.raised_at
  FROM obligation_disputes d
 WHERE d.dispute_id LIKE 'dsp-legacy-%'
   AND NOT EXISTS (SELECT 1 FROM obligation_dispute_events e WHERE e.tenant_id = d.tenant_id AND e.dispute_id = d.dispute_id);

ALTER TABLE obligation_dispute_events FORCE ROW LEVEL SECURITY;
ALTER TABLE obligation_disputes FORCE ROW LEVEL SECURITY;
ALTER TABLE obligations FORCE ROW LEVEL SECURITY;

COMMIT;
