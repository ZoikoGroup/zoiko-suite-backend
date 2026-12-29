-- Migration: 000027_period_reperform_grants.up.sql
-- ACC-14 / BNK-05 BR-17h, CTO directive ZS-BNK05-CTO-001 D3 (proposed 2026-12-09; owner sign-off pending; the routes are
-- off until FINCLOSE_REPERFORM_GRANTS is set). A short-lived, single-use grant that lets bank-reconciliation-svc supersede
-- and reperform ONE certified run inside a period that currently accepts ordinary activity (OPEN, or reopened inside an
-- approved window). A read-only period status is not an authorization; this is.
--
-- Scope: tenant, legal entity, period, bank account, action and run (a run has exactly one certificate), bound to the
-- period's REVISION at issue: the number of rows in period_state_transitions, which only ever grows. A grant is consumed
-- once, atomically with the period row locked; consumption fails if the period changed state since issue, if the grant
-- expired, or if the scope differs. Re-sending the same consume request returns the same consumption, never a second.
--
-- The database enforces expiry, the revision check and the lifecycle at the moment of consumption, against raw SQL.
-- Grants are never deleted. Re-runnable; no existing row is validated.

BEGIN;

SET LOCAL lock_timeout = '10s';

CREATE TABLE IF NOT EXISTS period_reperform_grants (
    grant_id           UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id          VARCHAR(255) NOT NULL,
    legal_entity_id    VARCHAR(255) NOT NULL,
    fiscal_period_id   UUID NOT NULL REFERENCES fiscal_periods (fiscal_period_id),
    action             VARCHAR(64) NOT NULL DEFAULT 'BANKREC_RUN_REPERFORM',
    bank_account_id    VARCHAR(255) NOT NULL,
    run_id             VARCHAR(255) NOT NULL,
    period_revision    BIGINT NOT NULL,
    reason             TEXT NOT NULL,
    issued_by          VARCHAR(255) NOT NULL,
    issued_at          TIMESTAMPTZ NOT NULL DEFAULT now(),
    expires_at         TIMESTAMPTZ NOT NULL,
    status             VARCHAR(16) NOT NULL DEFAULT 'ISSUED',
    consumed_by        VARCHAR(255),
    consumed_at        TIMESTAMPTZ,
    consume_request_id VARCHAR(255),
    revoked_by         VARCHAR(255),
    revoked_at         TIMESTAMPTZ,
    revoke_reason      TEXT,
    correlation_id     VARCHAR(255) NOT NULL DEFAULT '',
    CONSTRAINT period_reperform_grants_action CHECK (action = 'BANKREC_RUN_REPERFORM'),
    CONSTRAINT period_reperform_grants_status CHECK (status IN ('ISSUED', 'CONSUMED', 'REVOKED')),
    CONSTRAINT period_reperform_grants_reason CHECK (length(btrim(reason)) > 0),
    CONSTRAINT period_reperform_grants_ttl CHECK (expires_at > issued_at AND expires_at <= issued_at + interval '1 hour'),
    CONSTRAINT period_reperform_grants_consumed CHECK (
        (status = 'CONSUMED') = (consumed_by IS NOT NULL AND consumed_at IS NOT NULL AND consume_request_id IS NOT NULL)),
    CONSTRAINT period_reperform_grants_revoked CHECK (
        (status = 'REVOKED') = (revoked_by IS NOT NULL AND revoked_at IS NOT NULL AND revoke_reason IS NOT NULL))
);

-- At most one live grant per run, and one consumption per consumer request.
CREATE UNIQUE INDEX IF NOT EXISTS uq_period_reperform_grants_live
    ON period_reperform_grants (tenant_id, run_id) WHERE status = 'ISSUED';
CREATE UNIQUE INDEX IF NOT EXISTS uq_period_reperform_grants_request
    ON period_reperform_grants (tenant_id, consume_request_id) WHERE consume_request_id IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_period_reperform_grants_period ON period_reperform_grants (tenant_id, fiscal_period_id);

ALTER TABLE period_reperform_grants ENABLE ROW LEVEL SECURITY;
ALTER TABLE period_reperform_grants FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS tenant_isolation_policy ON period_reperform_grants;
CREATE POLICY tenant_isolation_policy ON period_reperform_grants FOR ALL
    USING (tenant_id = current_setting('app.tenant_id', true))
    WITH CHECK (tenant_id = current_setting('app.tenant_id', true));

CREATE OR REPLACE FUNCTION period_revision_of(p_tenant VARCHAR, p_period UUID) RETURNS BIGINT
LANGUAGE sql STABLE AS $$
    SELECT count(*) FROM period_state_transitions WHERE tenant_id = p_tenant AND fiscal_period_id = p_period
$$;

CREATE OR REPLACE FUNCTION guard_period_reperform_grant() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'period_reperform_grants are append-only evidence: DELETE is not permitted';
    END IF;

    IF TG_OP = 'INSERT' THEN
        IF NEW.status <> 'ISSUED' THEN
            RAISE EXCEPTION 'a reperform grant starts as ISSUED' USING ERRCODE = '23514';
        END IF;
        IF NEW.period_revision IS DISTINCT FROM period_revision_of(NEW.tenant_id, NEW.fiscal_period_id) THEN
            RAISE EXCEPTION 'the grant must carry the period''s current revision' USING ERRCODE = '23514';
        END IF;
        RETURN NEW;
    END IF;

    IF (NEW.grant_id, NEW.tenant_id, NEW.legal_entity_id, NEW.fiscal_period_id, NEW.action, NEW.bank_account_id,
        NEW.run_id, NEW.period_revision, NEW.reason, NEW.issued_by, NEW.issued_at, NEW.expires_at)
       IS DISTINCT FROM
       (OLD.grant_id, OLD.tenant_id, OLD.legal_entity_id, OLD.fiscal_period_id, OLD.action, OLD.bank_account_id,
        OLD.run_id, OLD.period_revision, OLD.reason, OLD.issued_by, OLD.issued_at, OLD.expires_at) THEN
        RAISE EXCEPTION 'period_reperform_grants: the grant''s scope and facts are immutable' USING ERRCODE = '23514';
    END IF;
    IF OLD.status <> 'ISSUED' THEN
        RAISE EXCEPTION 'period_reperform_grants: a % grant is final', OLD.status USING ERRCODE = '23514';
    END IF;
    IF NEW.status = 'CONSUMED' THEN
        IF NEW.consumed_at >= OLD.expires_at THEN
            RAISE EXCEPTION 'period_reperform_grants: the grant has expired' USING ERRCODE = '23514';
        END IF;
        IF OLD.period_revision IS DISTINCT FROM period_revision_of(OLD.tenant_id, OLD.fiscal_period_id) THEN
            RAISE EXCEPTION 'period_reperform_grants: the period changed state since the grant was issued' USING ERRCODE = '23514';
        END IF;
    ELSIF NEW.status <> 'REVOKED' THEN
        RAISE EXCEPTION 'period_reperform_grants: ISSUED -> % is not allowed', NEW.status USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END $$;

DROP TRIGGER IF EXISTS trg_guard_period_reperform_grant ON period_reperform_grants;
CREATE TRIGGER trg_guard_period_reperform_grant
    BEFORE INSERT OR UPDATE OR DELETE ON period_reperform_grants
    FOR EACH ROW EXECUTE FUNCTION guard_period_reperform_grant();

COMMIT;
