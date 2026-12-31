-- Tenant-wide emergency containment (CTO directive ZS-LEG-DEC-055, item L21).
--
-- A tenant-wide switch BLOCKS every command class of this service (see internal/containment/classes.go, including
-- classes added later; for filing-tracker-svc these are the certification-type classes only: a tenant-wide switch never stops an
-- ENTITY_INITIATED suspension or the recording of an AUTHORITY_ORDERED act, L13) for every legal entity of one tenant. It is separate from the per-entity switches in
-- legal_containment_switches (000018): own tables, own actions, own stricter flow. It never relaxes a gate: nothing here
-- makes a command succeed that would otherwise be refused, and lifting returns every command to exactly its normal gates.
--
-- Flow (each step a different person, enforced below as well as in the store):
--   PROPOSE (A) -> APPROVE (B) -> ENGAGED -> REVIEW (C, evidence_ref + review_ref) -> RESTORE-APPROVE (D) -> RESTORE (E,
--   reconciliation_ref) -> RESTORED. A PROPOSED switch may be CANCELLED. An ENGAGED switch is lifted only by RESTORE.
-- Expiry is a review deadline, not a release: an ENGAGED switch past expires_at keeps blocking (reported as overdue).
-- Down is refused while any switch is open, so a rollback can never silently release a containment.
-- Deploy this migration BEFORE the code that reads it: with the table missing, every gated command answers 503.
BEGIN;

CREATE TABLE IF NOT EXISTS legal_tenant_containment (
    tenant_switch_id    TEXT        NOT NULL,
    tenant_id           TEXT        NOT NULL,
    status              TEXT        NOT NULL DEFAULT 'PROPOSED',
    incident_ref        TEXT        NOT NULL,
    purpose             TEXT        NOT NULL,
    requested_by        TEXT        NOT NULL,
    requested_at        TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
    approved_by         TEXT,
    approved_at         TIMESTAMPTZ,
    expires_at          TIMESTAMPTZ NOT NULL,
    evidence_ref        TEXT,
    review_ref          TEXT,
    reviewed_by         TEXT,
    reviewed_at         TIMESTAMPTZ,
    restore_approved_by TEXT,
    restore_approved_at TIMESTAMPTZ,
    reconciliation_ref  TEXT,
    restored_by         TEXT,
    restored_at         TIMESTAMPTZ,
    row_version         BIGINT      NOT NULL DEFAULT 1,
    PRIMARY KEY (tenant_switch_id, tenant_id),
    CONSTRAINT ck_tenant_containment_status CHECK (status IN ('PROPOSED','ENGAGED','RESTORED','CANCELLED')),
    CONSTRAINT ck_tenant_containment_scope CHECK (btrim(tenant_id) <> ''),
    CONSTRAINT ck_tenant_containment_incident CHECK (btrim(incident_ref) <> ''),
    CONSTRAINT ck_tenant_containment_purpose CHECK (length(btrim(purpose)) >= 10),
    CONSTRAINT ck_tenant_containment_window CHECK (expires_at > requested_at AND expires_at <= requested_at + INTERVAL '30 days'),
    -- engage: an approver exists and is not the requester
    CONSTRAINT ck_tenant_containment_dual CHECK (status IN ('PROPOSED','CANCELLED') OR (approved_by IS NOT NULL AND approved_at IS NOT NULL AND approved_by <> requested_by)),
    -- review: evidence and review on record, by someone who is neither requester nor approver
    CONSTRAINT ck_tenant_containment_review CHECK (reviewed_by IS NULL OR (
        status IN ('ENGAGED','RESTORED') AND approved_by IS NOT NULL AND reviewed_at IS NOT NULL
        AND btrim(coalesce(evidence_ref,'')) <> '' AND btrim(coalesce(review_ref,'')) <> ''
        AND reviewed_by <> requested_by AND reviewed_by <> approved_by)),
    -- independent restore approval: after a review, by someone who is none of requester, approver, reviewer
    CONSTRAINT ck_tenant_containment_restore_approval CHECK (restore_approved_by IS NULL OR (
        status IN ('ENGAGED','RESTORED') AND approved_by IS NOT NULL AND reviewed_by IS NOT NULL AND restore_approved_at IS NOT NULL
        AND restore_approved_by <> requested_by AND restore_approved_by <> approved_by AND restore_approved_by <> reviewed_by)),
    -- restore: everything above on record, a reconciliation reference, and a restorer who is none of the four before
    CONSTRAINT ck_tenant_containment_restore CHECK (status <> 'RESTORED' OR (
        restore_approved_by IS NOT NULL AND reviewed_by IS NOT NULL AND btrim(coalesce(reconciliation_ref,'')) <> ''
        AND restored_by IS NOT NULL AND restored_at IS NOT NULL
        AND restored_by <> requested_by AND restored_by <> approved_by AND restored_by <> reviewed_by AND restored_by <> restore_approved_by)),
    CONSTRAINT ck_tenant_containment_restore_fields CHECK (status = 'RESTORED' OR (restored_by IS NULL AND restored_at IS NULL AND reconciliation_ref IS NULL))
);

-- At most one open (PROPOSED or ENGAGED) tenant-wide switch per tenant: concurrent engages cannot both succeed.
CREATE UNIQUE INDEX IF NOT EXISTS uq_tenant_containment_open ON legal_tenant_containment (tenant_id) WHERE status IN ('PROPOSED','ENGAGED');
CREATE INDEX IF NOT EXISTS idx_tenant_containment_engaged ON legal_tenant_containment (tenant_id) WHERE status = 'ENGAGED';

CREATE TABLE IF NOT EXISTS legal_tenant_containment_audit (
    audit_id         BIGSERIAL   PRIMARY KEY,
    tenant_switch_id TEXT        NOT NULL,
    tenant_id        TEXT        NOT NULL,
    incident_ref     TEXT        NOT NULL,
    action           TEXT        NOT NULL,
    actor_id         TEXT        NOT NULL,
    correlation_id   TEXT        NOT NULL DEFAULT '',
    from_status      TEXT        NOT NULL DEFAULT '',
    to_status        TEXT        NOT NULL,
    row_version      BIGINT      NOT NULL,
    detail           JSONB       NOT NULL DEFAULT '{}'::jsonb,
    at               TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
    CONSTRAINT ck_tenant_containment_audit_actor CHECK (btrim(actor_id) <> '')
);
CREATE INDEX IF NOT EXISTS idx_tenant_containment_audit_switch ON legal_tenant_containment_audit (tenant_id, tenant_switch_id, audit_id);

-- Transition guard: identity columns never change, the lifecycle only moves forward, each ENGAGED step is one of the
-- governed steps in order (review -> restore approval -> restore), the version moves by exactly one.
CREATE OR REPLACE FUNCTION legal_tenant_containment_guard() RETURNS trigger AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'tenant-wide containment switches are never deleted' USING ERRCODE = '23000';
    END IF;
    IF TG_OP = 'INSERT' THEN
        IF NEW.status <> 'PROPOSED' OR NEW.approved_by IS NOT NULL OR NEW.row_version <> 1
           OR NEW.reviewed_by IS NOT NULL OR NEW.restore_approved_by IS NOT NULL OR NEW.restored_by IS NOT NULL THEN
            RAISE EXCEPTION 'a tenant-wide containment switch starts PROPOSED, unapproved, at version 1' USING ERRCODE = '23514';
        END IF;
        RETURN NEW;
    END IF;
    IF NEW.tenant_switch_id <> OLD.tenant_switch_id OR NEW.tenant_id <> OLD.tenant_id OR NEW.incident_ref <> OLD.incident_ref
       OR NEW.purpose <> OLD.purpose OR NEW.requested_by <> OLD.requested_by OR NEW.requested_at <> OLD.requested_at
       OR NEW.expires_at <> OLD.expires_at THEN
        RAISE EXCEPTION 'tenant-wide containment identity, incident, purpose and expiry are immutable' USING ERRCODE = '23514';
    END IF;
    IF NOT ((OLD.status = 'PROPOSED' AND NEW.status IN ('ENGAGED','CANCELLED'))
         OR (OLD.status = 'ENGAGED'  AND NEW.status IN ('ENGAGED','RESTORED'))) THEN
        RAISE EXCEPTION 'tenant-wide containment switch cannot move from % to %', OLD.status, NEW.status USING ERRCODE = '23514';
    END IF;
    IF OLD.status = 'PROPOSED' THEN
        IF NEW.reviewed_by IS NOT NULL OR NEW.evidence_ref IS NOT NULL OR NEW.review_ref IS NOT NULL
           OR NEW.restore_approved_by IS NOT NULL OR NEW.restored_by IS NOT NULL OR NEW.reconciliation_ref IS NOT NULL THEN
            RAISE EXCEPTION 'a proposed tenant-wide switch can only be approved or cancelled' USING ERRCODE = '23514';
        END IF;
        IF NEW.status = 'ENGAGED' AND now() >= OLD.expires_at THEN
            RAISE EXCEPTION 'a proposal cannot be approved after its expiry' USING ERRCODE = '23514';
        END IF;
    ELSE
        IF NEW.approved_by IS DISTINCT FROM OLD.approved_by OR NEW.approved_at IS DISTINCT FROM OLD.approved_at THEN
            RAISE EXCEPTION 'the approval of an engaged tenant-wide switch is immutable' USING ERRCODE = '23514';
        END IF;
        IF OLD.restore_approved_by IS NOT NULL AND (NEW.restore_approved_by IS DISTINCT FROM OLD.restore_approved_by
           OR NEW.restore_approved_at IS DISTINCT FROM OLD.restore_approved_at) THEN
            RAISE EXCEPTION 'the restore approval is immutable once given' USING ERRCODE = '23514';
        END IF;
        IF OLD.restore_approved_by IS NOT NULL AND (NEW.reviewed_by IS DISTINCT FROM OLD.reviewed_by
           OR NEW.evidence_ref IS DISTINCT FROM OLD.evidence_ref OR NEW.review_ref IS DISTINCT FROM OLD.review_ref
           OR NEW.reviewed_at IS DISTINCT FROM OLD.reviewed_at) THEN
            RAISE EXCEPTION 'the review cannot change after the restore was approved' USING ERRCODE = '23514';
        END IF;
        IF NEW.status = 'ENGAGED' THEN
            IF NEW.restored_by IS NOT NULL OR NEW.reconciliation_ref IS NOT NULL THEN
                RAISE EXCEPTION 'restore fields are set only by the restore step' USING ERRCODE = '23514';
            END IF;
            IF NEW.restore_approved_by IS NOT DISTINCT FROM OLD.restore_approved_by
               AND NEW.reviewed_by IS NOT DISTINCT FROM OLD.reviewed_by AND NEW.evidence_ref IS NOT DISTINCT FROM OLD.evidence_ref
               AND NEW.review_ref IS NOT DISTINCT FROM OLD.review_ref THEN
                RAISE EXCEPTION 'an engaged tenant-wide switch changes only by review, restore approval or restore' USING ERRCODE = '23514';
            END IF;
        ELSE
            IF OLD.restore_approved_by IS NULL THEN
                RAISE EXCEPTION 'a tenant-wide switch is restored only after an independent restore approval' USING ERRCODE = '23514';
            END IF;
            IF NEW.reviewed_by IS DISTINCT FROM OLD.reviewed_by OR NEW.evidence_ref IS DISTINCT FROM OLD.evidence_ref
               OR NEW.review_ref IS DISTINCT FROM OLD.review_ref THEN
                RAISE EXCEPTION 'the review cannot change while restoring' USING ERRCODE = '23514';
            END IF;
        END IF;
    END IF;
    NEW.row_version := OLD.row_version + 1;
    RETURN NEW;
END
$$ LANGUAGE plpgsql;
DROP TRIGGER IF EXISTS trg_legal_tenant_containment_guard ON legal_tenant_containment;
CREATE TRIGGER trg_legal_tenant_containment_guard BEFORE INSERT OR UPDATE OR DELETE ON legal_tenant_containment
    FOR EACH ROW EXECUTE FUNCTION legal_tenant_containment_guard();

CREATE OR REPLACE FUNCTION legal_tenant_containment_audit_guard() RETURNS trigger AS $$
BEGIN
    RAISE EXCEPTION 'legal_tenant_containment_audit is append-only' USING ERRCODE = '23000';
END
$$ LANGUAGE plpgsql;
DROP TRIGGER IF EXISTS trg_legal_tenant_containment_audit_guard ON legal_tenant_containment_audit;
CREATE TRIGGER trg_legal_tenant_containment_audit_guard BEFORE UPDATE OR DELETE ON legal_tenant_containment_audit
    FOR EACH ROW EXECUTE FUNCTION legal_tenant_containment_audit_guard();

-- Forced RLS on app.tenant_id. NULLIF: a pooled connection keeps a custom GUC as '' after a transaction-local reset, and
-- an empty context must match nothing.
ALTER TABLE legal_tenant_containment ENABLE ROW LEVEL SECURITY;
ALTER TABLE legal_tenant_containment FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS legal_tenant_containment_tenant_isolation ON legal_tenant_containment;
CREATE POLICY legal_tenant_containment_tenant_isolation ON legal_tenant_containment FOR ALL
    USING (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')) WITH CHECK (tenant_id = NULLIF(current_setting('app.tenant_id', true), ''));
ALTER TABLE legal_tenant_containment_audit ENABLE ROW LEVEL SECURITY;
ALTER TABLE legal_tenant_containment_audit FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS legal_tenant_containment_audit_tenant_isolation ON legal_tenant_containment_audit;
CREATE POLICY legal_tenant_containment_audit_tenant_isolation ON legal_tenant_containment_audit FOR ALL
    USING (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')) WITH CHECK (tenant_id = NULLIF(current_setting('app.tenant_id', true), ''));

COMMIT;
