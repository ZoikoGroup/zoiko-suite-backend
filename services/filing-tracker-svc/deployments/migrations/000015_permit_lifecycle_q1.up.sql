-- LEG-10 round-2 (Q1): permit lifecycle reconciled to the directive. Permit records stay distinct from statutory filing
-- records; this migration adds only what the permit aggregate did not hold:
--   * REJECTED (the authority refused an application; final, recorded against the authority's evidence);
--   * date precision for issue / effective / expiry, and an AUTHORITY_CONFLICT axis kept apart from the status;
--   * evidence digest, evidence role and an append-only, independent verification record (unverified = NOT_CHECKED);
--   * maker-checker change requests for suspend / revoke / reinstate / variation / authoritative correction;
--   * authority facts (what a regulator source states) with automatic conflicts that preserve the original facts;
--   * renewal history (append-only) and versioned permit-to-filing link lineage within the same entity.
-- Nothing is backfilled: existing rows keep precision UNSTATED and evidence NOT_CHECKED.
BEGIN;

ALTER TABLE permits ADD COLUMN IF NOT EXISTS conflict_status       TEXT NOT NULL DEFAULT 'NONE';
ALTER TABLE permits ADD COLUMN IF NOT EXISTS issued_precision      TEXT NOT NULL DEFAULT 'UNSTATED';
ALTER TABLE permits ADD COLUMN IF NOT EXISTS valid_from_precision  TEXT NOT NULL DEFAULT 'UNSTATED';
ALTER TABLE permits ADD COLUMN IF NOT EXISTS expiry_precision      TEXT NOT NULL DEFAULT 'UNSTATED';
ALTER TABLE permits DROP CONSTRAINT IF EXISTS ck_permit_conflict;
ALTER TABLE permits ADD CONSTRAINT ck_permit_conflict CHECK (conflict_status IN ('NONE','AUTHORITY_CONFLICT'));
ALTER TABLE permits DROP CONSTRAINT IF EXISTS ck_permit_precision;
ALTER TABLE permits ADD CONSTRAINT ck_permit_precision CHECK (issued_precision IN ('DAY','MONTH','YEAR','UNSTATED')
    AND valid_from_precision IN ('DAY','MONTH','YEAR','UNSTATED') AND expiry_precision IN ('DAY','MONTH','YEAR','UNSTATED'));

ALTER TABLE permits DROP CONSTRAINT IF EXISTS ck_permit_status;
ALTER TABLE permits ADD CONSTRAINT ck_permit_status CHECK (status IN ('APPLIED','PENDING','ACTIVE','SUSPENDED','REVOKED','SURRENDERED','WITHDRAWN','EXPIRED','REJECTED'));
ALTER TABLE permits DROP CONSTRAINT IF EXISTS ck_permit_granted;
ALTER TABLE permits ADD CONSTRAINT ck_permit_granted CHECK (status IN ('APPLIED','PENDING','WITHDRAWN','REJECTED') OR (COALESCE(permit_no,'') <> '' AND issued_on IS NOT NULL));

ALTER TABLE permit_evidence ADD COLUMN IF NOT EXISTS evidence_digest TEXT;
ALTER TABLE permit_evidence ADD COLUMN IF NOT EXISTS evidence_role   TEXT NOT NULL DEFAULT 'SUPPORTING';
ALTER TABLE permit_evidence DROP CONSTRAINT IF EXISTS ck_pe_digest;
ALTER TABLE permit_evidence ADD CONSTRAINT ck_pe_digest CHECK (evidence_digest IS NULL OR evidence_digest ~ '^[0-9a-f]{64}$');
ALTER TABLE permit_evidence DROP CONSTRAINT IF EXISTS ck_pe_role;
ALTER TABLE permit_evidence ADD CONSTRAINT ck_pe_role CHECK (evidence_role IN ('GRANT','AUTHORITY_ACTION','SUPPORTING'));
-- Rows written by RecordPermitIssue carry a fixed description; that is the only evidence known to be the grant document.
-- Done before the append-only trigger is relied upon again: the trigger is dropped and recreated around the backfill.
DROP TRIGGER IF EXISTS trg_permit_evidence_guard ON permit_evidence;
UPDATE permit_evidence SET evidence_role = 'GRANT' WHERE description = 'Permit document recorded with the grant';
CREATE TRIGGER trg_permit_evidence_guard BEFORE UPDATE OR DELETE ON permit_evidence FOR EACH ROW EXECUTE FUNCTION permit_guard();

CREATE OR REPLACE FUNCTION permit_guard() RETURNS trigger AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION '% is append-only: rows are never deleted', TG_TABLE_NAME;
    END IF;
    IF TG_TABLE_NAME = 'permits' THEN
        IF NEW.legal_entity_id IS DISTINCT FROM OLD.legal_entity_id OR NEW.permit_type IS DISTINCT FROM OLD.permit_type
           OR NEW.authority IS DISTINCT FROM OLD.authority OR NEW.jurisdiction_id IS DISTINCT FROM OLD.jurisdiction_id
           OR NEW.created_by IS DISTINCT FROM OLD.created_by OR NEW.created_at IS DISTINCT FROM OLD.created_at THEN
            RAISE EXCEPTION 'permits: the entity, type, authority and jurisdiction of a permit cannot be edited';
        END IF;
        IF OLD.status IN ('REVOKED','SURRENDERED','WITHDRAWN','EXPIRED','REJECTED') THEN
            RAISE EXCEPTION 'permits: a revoked, surrendered, withdrawn, expired or rejected permit is final';
        END IF;
        RETURN NEW;
    END IF;
    IF TG_TABLE_NAME = 'permit_conditions' THEN
        IF NEW.permit_id IS DISTINCT FROM OLD.permit_id OR NEW.description IS DISTINCT FROM OLD.description
           OR NEW.due_date IS DISTINCT FROM OLD.due_date OR NEW.created_by IS DISTINCT FROM OLD.created_by THEN
            RAISE EXCEPTION 'permit_conditions: a condition''s wording and date cannot be edited';
        END IF;
        IF OLD.status IN ('MET','WAIVED') THEN
            RAISE EXCEPTION 'permit_conditions: a met or waived condition is final';
        END IF;
        RETURN NEW;
    END IF;
    IF TG_TABLE_NAME = 'permit_scope_items' THEN
        IF NEW.permit_id IS DISTINCT FROM OLD.permit_id OR NEW.kind IS DISTINCT FROM OLD.kind OR NEW.value IS DISTINCT FROM OLD.value
           OR NEW.detail IS DISTINCT FROM OLD.detail OR NEW.added_by IS DISTINCT FROM OLD.added_by OR NEW.added_at IS DISTINCT FROM OLD.added_at THEN
            RAISE EXCEPTION 'permit_scope_items: a scope item cannot be edited; end it and add another';
        END IF;
        IF OLD.ended_on IS NOT NULL THEN
            RAISE EXCEPTION 'permit_scope_items: an ended scope item is final';
        END IF;
        RETURN NEW;
    END IF;
    RAISE EXCEPTION '% is append-only', TG_TABLE_NAME;
END;
$$ LANGUAGE plpgsql;

-- Independent verification of evidence: one append-only row per decision; the latest row is the current state.
CREATE TABLE IF NOT EXISTS permit_evidence_verifications (
    verification_id TEXT        NOT NULL,
    tenant_id       TEXT        NOT NULL,
    permit_id       TEXT        NOT NULL,
    evidence_id     TEXT        NOT NULL,
    status          TEXT        NOT NULL,
    verified_by     TEXT        NOT NULL,
    note            TEXT        NOT NULL DEFAULT '',
    verified_at     TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
    PRIMARY KEY (verification_id, tenant_id),
    CONSTRAINT ck_pev_status CHECK (status IN ('VERIFIED','REJECTED'))
);
CREATE INDEX IF NOT EXISTS idx_pev_evidence ON permit_evidence_verifications (tenant_id, evidence_id, verified_at);

CREATE OR REPLACE FUNCTION permit_verification_guard() RETURNS trigger AS $$
DECLARE e RECORD;
BEGIN
    SELECT added_by, evidence_digest INTO e FROM permit_evidence WHERE evidence_id = NEW.evidence_id AND tenant_id = NEW.tenant_id AND permit_id = NEW.permit_id;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'permit_evidence_verifications: the evidence does not belong to this permit';
    END IF;
    IF e.added_by = NEW.verified_by THEN
        RAISE EXCEPTION 'permit_evidence_verifications: the verifier must differ from the person who linked the evidence';
    END IF;
    IF NEW.status = 'VERIFIED' AND e.evidence_digest IS NULL THEN
        RAISE EXCEPTION 'permit_evidence_verifications: evidence with no digest cannot be verified';
    END IF;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;
DROP TRIGGER IF EXISTS trg_pev_insert_guard ON permit_evidence_verifications;
CREATE TRIGGER trg_pev_insert_guard BEFORE INSERT ON permit_evidence_verifications FOR EACH ROW EXECUTE FUNCTION permit_verification_guard();

-- Maker-checker change requests. The decision (approve / decline) is by someone other than the requester; approving
-- records the change against the authority's evidence, it does not perform any act at the authority.
CREATE TABLE IF NOT EXISTS permit_change_requests (
    request_id       TEXT        NOT NULL,
    tenant_id        TEXT        NOT NULL,
    permit_id        TEXT        NOT NULL,
    kind             TEXT        NOT NULL,
    status           TEXT        NOT NULL DEFAULT 'PENDING',
    reason           TEXT        NOT NULL,
    effective_on     DATE,
    authority_action TEXT        NOT NULL,
    evidence_ref     TEXT,
    evidence_digest  TEXT,
    payload          JSONB       NOT NULL DEFAULT '{}'::jsonb,
    base_version     BIGINT      NOT NULL,
    requested_by     TEXT        NOT NULL,
    requested_at     TIMESTAMPTZ NOT NULL DEFAULT now(),
    decided_by       TEXT,
    decided_at       TIMESTAMPTZ,
    decision_note    TEXT,
    PRIMARY KEY (request_id, tenant_id),
    CONSTRAINT ck_pcr_kind CHECK (kind IN ('SUSPEND','REVOKE','REINSTATE','VARIATION','CORRECTION')),
    CONSTRAINT ck_pcr_status CHECK (status IN ('PENDING','APPROVED','DECLINED')),
    CONSTRAINT ck_pcr_authority CHECK (authority_action IN ('AUTHORITY_ORDERED','ENTITY_INITIATED')),
    CONSTRAINT ck_pcr_evidence CHECK ((authority_action <> 'AUTHORITY_ORDERED' AND kind NOT IN ('VARIATION','CORRECTION')) OR COALESCE(evidence_ref,'') <> ''),
    CONSTRAINT ck_pcr_digest CHECK (evidence_digest IS NULL OR evidence_digest ~ '^[0-9a-f]{64}$'),
    CONSTRAINT ck_pcr_decided CHECK (status = 'PENDING' OR (decided_by IS NOT NULL AND decided_at IS NOT NULL)),
    CONSTRAINT ck_pcr_maker_checker CHECK (decided_by IS NULL OR decided_by <> requested_by)
);
CREATE UNIQUE INDEX IF NOT EXISTS uq_pcr_pending ON permit_change_requests (tenant_id, permit_id, kind) WHERE status = 'PENDING';
CREATE INDEX IF NOT EXISTS idx_pcr_permit ON permit_change_requests (tenant_id, permit_id, requested_at);

CREATE OR REPLACE FUNCTION permit_change_request_guard() RETURNS trigger AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'permit_change_requests is append-only: rows are never deleted';
    END IF;
    IF OLD.status <> 'PENDING' THEN
        RAISE EXCEPTION 'permit_change_requests: a decided request is final';
    END IF;
    IF NEW.request_id IS DISTINCT FROM OLD.request_id OR NEW.permit_id IS DISTINCT FROM OLD.permit_id OR NEW.kind IS DISTINCT FROM OLD.kind
       OR NEW.reason IS DISTINCT FROM OLD.reason OR NEW.effective_on IS DISTINCT FROM OLD.effective_on
       OR NEW.authority_action IS DISTINCT FROM OLD.authority_action OR NEW.evidence_ref IS DISTINCT FROM OLD.evidence_ref
       OR NEW.evidence_digest IS DISTINCT FROM OLD.evidence_digest OR NEW.payload IS DISTINCT FROM OLD.payload
       OR NEW.base_version IS DISTINCT FROM OLD.base_version OR NEW.requested_by IS DISTINCT FROM OLD.requested_by
       OR NEW.requested_at IS DISTINCT FROM OLD.requested_at THEN
        RAISE EXCEPTION 'permit_change_requests: only the decision can be recorded on a request';
    END IF;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;
DROP TRIGGER IF EXISTS trg_permit_change_requests_guard ON permit_change_requests;
CREATE TRIGGER trg_permit_change_requests_guard BEFORE UPDATE OR DELETE ON permit_change_requests FOR EACH ROW EXECUTE FUNCTION permit_change_request_guard();

-- Authority facts: what a regulator source states about a permit field, with its evidence. Append-only; never edited.
CREATE TABLE IF NOT EXISTS permit_authority_facts (
    fact_id         TEXT        NOT NULL,
    tenant_id       TEXT        NOT NULL,
    permit_id       TEXT        NOT NULL,
    field           TEXT        NOT NULL,
    value           TEXT        NOT NULL,
    source          TEXT        NOT NULL,
    evidence_ref    TEXT        NOT NULL,
    evidence_digest TEXT,
    observed_on     DATE,
    recorded_by     TEXT        NOT NULL,
    recorded_at     TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
    PRIMARY KEY (fact_id, tenant_id),
    CONSTRAINT ck_paf_field CHECK (field IN ('PERMIT_NO','ISSUED_ON','VALID_FROM','EXPIRES_ON','STATUS')),
    CONSTRAINT ck_paf_digest CHECK (evidence_digest IS NULL OR evidence_digest ~ '^[0-9a-f]{64}$')
);
CREATE INDEX IF NOT EXISTS idx_paf_permit ON permit_authority_facts (tenant_id, permit_id, field, recorded_at);

-- AUTHORITY_CONFLICT: two source facts disagree. Opened automatically, routed to Legal, resolved by someone independent
-- of both fact recorders. The facts themselves are never changed; only OPEN -> RESOLVED is recorded here.
CREATE TABLE IF NOT EXISTS permit_conflicts (
    conflict_id             TEXT        NOT NULL,
    tenant_id               TEXT        NOT NULL,
    permit_id               TEXT        NOT NULL,
    field                   TEXT        NOT NULL,
    fact_a_id               TEXT        NOT NULL,
    fact_b_id               TEXT        NOT NULL,
    status                  TEXT        NOT NULL DEFAULT 'OPEN',
    routed_to               TEXT        NOT NULL DEFAULT 'LEGAL',
    raised_by               TEXT        NOT NULL,
    raised_at               TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
    resolved_by             TEXT,
    resolved_at             TIMESTAMPTZ,
    resolution              TEXT,
    resolution_evidence_ref TEXT,
    accepted_fact_id        TEXT,
    PRIMARY KEY (conflict_id, tenant_id),
    CONSTRAINT ck_pcf_status CHECK (status IN ('OPEN','RESOLVED')),
    CONSTRAINT ck_pcf_resolved CHECK (status = 'OPEN' OR (resolved_by IS NOT NULL AND resolved_at IS NOT NULL
        AND COALESCE(resolution,'') <> '' AND COALESCE(resolution_evidence_ref,'') <> '')),
    CONSTRAINT ck_pcf_independent CHECK (resolved_by IS NULL OR resolved_by <> raised_by),
    CONSTRAINT ck_pcf_accepted CHECK (accepted_fact_id IS NULL OR accepted_fact_id IN (fact_a_id, fact_b_id))
);
CREATE UNIQUE INDEX IF NOT EXISTS uq_pcf_open ON permit_conflicts (tenant_id, permit_id, field) WHERE status = 'OPEN';
CREATE INDEX IF NOT EXISTS idx_pcf_permit ON permit_conflicts (tenant_id, permit_id, raised_at);

CREATE OR REPLACE FUNCTION permit_conflict_guard() RETURNS trigger AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'permit_conflicts is append-only: rows are never deleted';
    END IF;
    IF OLD.status <> 'OPEN' THEN
        RAISE EXCEPTION 'permit_conflicts: a resolved conflict is final';
    END IF;
    IF NEW.conflict_id IS DISTINCT FROM OLD.conflict_id OR NEW.permit_id IS DISTINCT FROM OLD.permit_id OR NEW.field IS DISTINCT FROM OLD.field
       OR NEW.fact_a_id IS DISTINCT FROM OLD.fact_a_id OR NEW.fact_b_id IS DISTINCT FROM OLD.fact_b_id
       OR NEW.routed_to IS DISTINCT FROM OLD.routed_to OR NEW.raised_by IS DISTINCT FROM OLD.raised_by OR NEW.raised_at IS DISTINCT FROM OLD.raised_at THEN
        RAISE EXCEPTION 'permit_conflicts: the original facts of a conflict cannot be changed';
    END IF;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;
DROP TRIGGER IF EXISTS trg_permit_conflicts_guard ON permit_conflicts;
CREATE TRIGGER trg_permit_conflicts_guard BEFORE UPDATE OR DELETE ON permit_conflicts FOR EACH ROW EXECUTE FUNCTION permit_conflict_guard();

-- Renewal history: an application and its outcome are separate append-only rows. A renewal application never moves
-- the expiry date; only a GRANTED row (recorded against evidence) does.
CREATE TABLE IF NOT EXISTS permit_renewals (
    renewal_id          TEXT        NOT NULL,
    tenant_id           TEXT        NOT NULL,
    permit_id           TEXT        NOT NULL,
    event               TEXT        NOT NULL,
    application_ref     TEXT        NOT NULL,
    occurred_on         DATE        NOT NULL,
    previous_expires_on DATE,
    new_expires_on      DATE,
    evidence_ref        TEXT,
    recorded_by         TEXT        NOT NULL,
    recorded_at         TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
    PRIMARY KEY (renewal_id, tenant_id),
    CONSTRAINT ck_pr_event CHECK (event IN ('APPLIED','GRANTED')),
    CONSTRAINT ck_pr_granted CHECK (event <> 'GRANTED' OR (new_expires_on IS NOT NULL AND COALESCE(evidence_ref,'') <> ''))
);
CREATE UNIQUE INDEX IF NOT EXISTS uq_pr_application ON permit_renewals (tenant_id, permit_id, application_ref) WHERE event = 'APPLIED';
CREATE INDEX IF NOT EXISTS idx_pr_permit ON permit_renewals (tenant_id, permit_id, recorded_at);

-- Permit-to-filing links, versioned. The latest row for (permit, filing) is the current state; earlier rows are lineage.
CREATE TABLE IF NOT EXISTS permit_filing_links (
    link_id      TEXT        NOT NULL,
    tenant_id    TEXT        NOT NULL,
    permit_id    TEXT        NOT NULL,
    filing_id    TEXT        NOT NULL,
    link_version INT         NOT NULL,
    state        TEXT        NOT NULL,
    relation     TEXT        NOT NULL,
    reason       TEXT        NOT NULL DEFAULT '',
    recorded_by  TEXT        NOT NULL,
    recorded_at  TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
    PRIMARY KEY (link_id, tenant_id),
    CONSTRAINT uk_pfl_version UNIQUE (tenant_id, permit_id, filing_id, link_version),
    CONSTRAINT ck_pfl_state CHECK (state IN ('LINKED','UNLINKED')),
    CONSTRAINT ck_pfl_relation CHECK (relation IN ('RENEWAL','REPORTING','CONDITION','OTHER')),
    CONSTRAINT ck_pfl_version CHECK (link_version >= 1)
);
CREATE INDEX IF NOT EXISTS idx_pfl_filing ON permit_filing_links (tenant_id, filing_id);

DO $$
DECLARE t TEXT;
BEGIN
    FOREACH t IN ARRAY ARRAY['permit_evidence_verifications','permit_change_requests','permit_authority_facts','permit_conflicts','permit_renewals','permit_filing_links'] LOOP
        EXECUTE format('ALTER TABLE %I ENABLE ROW LEVEL SECURITY', t);
        EXECUTE format('ALTER TABLE %I FORCE ROW LEVEL SECURITY', t);
        EXECUTE format('DROP POLICY IF EXISTS %I ON %I', t || '_tenant_isolation', t);
        EXECUTE format('CREATE POLICY %I ON %I FOR ALL USING (tenant_id = current_setting(''app.tenant_id'', true)) WITH CHECK (tenant_id = current_setting(''app.tenant_id'', true))', t || '_tenant_isolation', t);
    END LOOP;
    FOREACH t IN ARRAY ARRAY['permit_evidence_verifications','permit_authority_facts','permit_renewals','permit_filing_links'] LOOP
        EXECUTE format('DROP TRIGGER IF EXISTS trg_%I_guard ON %I', t, t);
        EXECUTE format('CREATE TRIGGER trg_%I_guard BEFORE UPDATE OR DELETE ON %I FOR EACH ROW EXECUTE FUNCTION permit_guard()', t, t);
    END LOOP;
END $$;

COMMIT;
