-- Scoped emergency containment switches (Round 2 directive Q13; ZS-LEG-DEC-055 L21 base) for filing-tracker-svc.
-- Only certification-type commands are classes (see internal/containment/classes.go): never an ENTITY_INITIATED suspension and
-- never the recording of an AUTHORITY_ORDERED act (L13). Deploy this migration BEFORE the code that reads it: with the tables
-- missing, every gated command answers 503.
--
-- A switch only BLOCKS one command class (see internal/containment/classes.go) for one legal entity. It is never a way to
-- skip a gate: nothing in this schema or in the code that reads it makes a command succeed that would otherwise be
-- refused. Engaging needs two different actors; lifting needs recorded evidence, an independent review and a backlog
-- reconciliation reference from actors who are none of the engagers. Expiry is a review deadline, not a release: an
-- ENGAGED switch past expires_at keeps blocking until it is restored. Every change is versioned and audited.
-- The rules are enforced here, in the database, as well as in the store, so a caller that bypasses the store is held to them.
BEGIN;

CREATE TABLE IF NOT EXISTS legal_containment_switches (
    switch_id          TEXT        NOT NULL,
    tenant_id          TEXT        NOT NULL,
    legal_entity_id    TEXT        NOT NULL,
    command_class      TEXT        NOT NULL,
    status             TEXT        NOT NULL DEFAULT 'PROPOSED',
    purpose            TEXT        NOT NULL,
    requested_by       TEXT        NOT NULL,
    requested_at       TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
    approved_by        TEXT,
    approved_at        TIMESTAMPTZ,
    expires_at         TIMESTAMPTZ NOT NULL,
    evidence_ref       TEXT,
    review_ref         TEXT,
    reviewed_by        TEXT,
    reviewed_at        TIMESTAMPTZ,
    reconciliation_ref TEXT,
    restored_by        TEXT,
    restored_at        TIMESTAMPTZ,
    row_version        BIGINT      NOT NULL DEFAULT 1,
    PRIMARY KEY (switch_id, tenant_id),
    CONSTRAINT ck_containment_status CHECK (status IN ('PROPOSED','ENGAGED','RESTORED','CANCELLED')),
    CONSTRAINT ck_containment_class CHECK (command_class IN ('PERMIT_EVIDENCE_VERIFICATION','PERMIT_CONFLICT_RESOLUTION')),
    CONSTRAINT ck_containment_purpose CHECK (length(btrim(purpose)) >= 10),
    CONSTRAINT ck_containment_scope CHECK (btrim(legal_entity_id) <> ''),
    CONSTRAINT ck_containment_window CHECK (expires_at > requested_at AND expires_at <= requested_at + INTERVAL '30 days'),
    -- dual approval: once past PROPOSED, an approver exists and is not the requester
    CONSTRAINT ck_containment_dual CHECK (status IN ('PROPOSED','CANCELLED') OR (approved_by IS NOT NULL AND approved_at IS NOT NULL AND approved_by <> requested_by)),
    -- restore: evidence, review, reconciliation, and a restorer independent of requester, approver and reviewer
    CONSTRAINT ck_containment_restore CHECK (status <> 'RESTORED' OR (
        btrim(coalesce(evidence_ref,'')) <> '' AND btrim(coalesce(review_ref,'')) <> '' AND reviewed_by IS NOT NULL
        AND btrim(coalesce(reconciliation_ref,'')) <> '' AND restored_by IS NOT NULL AND restored_at IS NOT NULL
        AND restored_by <> requested_by AND restored_by <> approved_by AND restored_by <> reviewed_by
        AND reviewed_by <> requested_by AND reviewed_by <> approved_by)),
    CONSTRAINT ck_containment_review CHECK (reviewed_by IS NULL OR (reviewed_by <> requested_by AND reviewed_by IS DISTINCT FROM approved_by))
);

-- At most one open (PROPOSED or ENGAGED) switch per entity and command class: concurrent engages cannot both succeed.
CREATE UNIQUE INDEX IF NOT EXISTS uq_containment_open ON legal_containment_switches (tenant_id, legal_entity_id, command_class)
    WHERE status IN ('PROPOSED','ENGAGED');
CREATE INDEX IF NOT EXISTS idx_containment_engaged ON legal_containment_switches (tenant_id, legal_entity_id, command_class) WHERE status = 'ENGAGED';

CREATE TABLE IF NOT EXISTS legal_containment_audit (
    audit_id       BIGSERIAL   PRIMARY KEY,
    switch_id      TEXT        NOT NULL,
    tenant_id      TEXT        NOT NULL,
    action         TEXT        NOT NULL,
    actor_id       TEXT        NOT NULL,
    correlation_id TEXT        NOT NULL DEFAULT '',
    from_status    TEXT        NOT NULL DEFAULT '',
    to_status      TEXT        NOT NULL,
    row_version    BIGINT      NOT NULL,
    detail         JSONB       NOT NULL DEFAULT '{}'::jsonb,
    at             TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
    CONSTRAINT ck_containment_audit_actor CHECK (btrim(actor_id) <> '')
);
CREATE INDEX IF NOT EXISTS idx_containment_audit_switch ON legal_containment_audit (tenant_id, switch_id, audit_id);

-- Transition guard: identity columns never change, the lifecycle only moves forward, the version moves by exactly one.
CREATE OR REPLACE FUNCTION legal_containment_switch_guard() RETURNS trigger AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'containment switches are never deleted' USING ERRCODE = '23000';
    END IF;
    IF TG_OP = 'INSERT' THEN
        IF NEW.status <> 'PROPOSED' OR NEW.approved_by IS NOT NULL OR NEW.row_version <> 1 THEN
            RAISE EXCEPTION 'a containment switch starts PROPOSED, unapproved, at version 1' USING ERRCODE = '23514';
        END IF;
        RETURN NEW;
    END IF;
    IF NEW.switch_id <> OLD.switch_id OR NEW.tenant_id <> OLD.tenant_id OR NEW.legal_entity_id <> OLD.legal_entity_id
       OR NEW.command_class <> OLD.command_class OR NEW.purpose <> OLD.purpose OR NEW.requested_by <> OLD.requested_by
       OR NEW.requested_at <> OLD.requested_at OR NEW.expires_at <> OLD.expires_at THEN
        RAISE EXCEPTION 'containment switch identity, scope, purpose and expiry are immutable' USING ERRCODE = '23514';
    END IF;
    IF NOT ((OLD.status = 'PROPOSED' AND NEW.status IN ('ENGAGED','CANCELLED'))
         OR (OLD.status = 'ENGAGED'  AND NEW.status IN ('ENGAGED','RESTORED'))) THEN
        RAISE EXCEPTION 'containment switch cannot move from % to %', OLD.status, NEW.status USING ERRCODE = '23514';
    END IF;
    IF OLD.status = 'ENGAGED' AND (NEW.approved_by IS DISTINCT FROM OLD.approved_by OR NEW.approved_at IS DISTINCT FROM OLD.approved_at) THEN
        RAISE EXCEPTION 'the approval of an engaged containment switch is immutable' USING ERRCODE = '23514';
    END IF;
    IF OLD.status = 'PROPOSED' AND NEW.status = 'ENGAGED' AND now() >= OLD.expires_at THEN
        RAISE EXCEPTION 'a proposal cannot be approved after its expiry' USING ERRCODE = '23514';
    END IF;
    NEW.row_version := OLD.row_version + 1;
    RETURN NEW;
END
$$ LANGUAGE plpgsql;
DROP TRIGGER IF EXISTS trg_legal_containment_switch_guard ON legal_containment_switches;
CREATE TRIGGER trg_legal_containment_switch_guard BEFORE INSERT OR UPDATE OR DELETE ON legal_containment_switches
    FOR EACH ROW EXECUTE FUNCTION legal_containment_switch_guard();

CREATE OR REPLACE FUNCTION legal_containment_audit_guard() RETURNS trigger AS $$
BEGIN
    RAISE EXCEPTION 'legal_containment_audit is append-only' USING ERRCODE = '23000';
END
$$ LANGUAGE plpgsql;
DROP TRIGGER IF EXISTS trg_legal_containment_audit_guard ON legal_containment_audit;
CREATE TRIGGER trg_legal_containment_audit_guard BEFORE UPDATE OR DELETE ON legal_containment_audit
    FOR EACH ROW EXECUTE FUNCTION legal_containment_audit_guard();

ALTER TABLE legal_containment_switches ENABLE ROW LEVEL SECURITY;
ALTER TABLE legal_containment_switches FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS legal_containment_switches_tenant_isolation ON legal_containment_switches;
CREATE POLICY legal_containment_switches_tenant_isolation ON legal_containment_switches FOR ALL
    USING (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')) WITH CHECK (tenant_id = NULLIF(current_setting('app.tenant_id', true), ''));
ALTER TABLE legal_containment_audit ENABLE ROW LEVEL SECURITY;
ALTER TABLE legal_containment_audit FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS legal_containment_audit_tenant_isolation ON legal_containment_audit;
CREATE POLICY legal_containment_audit_tenant_isolation ON legal_containment_audit FOR ALL
    USING (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')) WITH CHECK (tenant_id = NULLIF(current_setting('app.tenant_id', true), ''));

COMMIT;
