-- Migration: 000041_run_review_requirements.up.sql
-- BR-17h, CTO directive D3.4: "before promotion identify affected downstream certificates ... mark review/restatement
-- required and block affected close completion until governed resolution." Executing a governed supersession finds the
-- later runs of the same bank account that relied on the superseded run's reconciling items (items it declared that
-- they cleared, or approved items that a later CERTIFIED run carried forward) and records one OPEN review requirement
-- per affected run. Period close reads them from period-status. Resolution is a separate, independent act: the resolver
-- must differ from the request's requester and executor. Append-only facts; the one allowed change is OPEN -> RESOLVED.
-- Re-runnable; no existing row is validated.

BEGIN;

SET LOCAL lock_timeout = '10s';

CREATE TABLE IF NOT EXISTS run_review_requirements (
    requirement_id      UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id           UUID NOT NULL,
    legal_entity_id     UUID NOT NULL,
    bank_account_id     UUID NOT NULL,
    run_id              UUID NOT NULL REFERENCES reconciliation_runs (run_id),
    caused_by_request_id UUID NOT NULL REFERENCES run_supersession_requests (request_id),
    caused_by_run_id    UUID NOT NULL REFERENCES reconciliation_runs (run_id),
    reason              TEXT NOT NULL,
    status              VARCHAR(16) NOT NULL DEFAULT 'OPEN',
    resolved_by         VARCHAR(255),
    resolved_at         TIMESTAMPTZ,
    resolution_note     TEXT,
    created_at          TIMESTAMPTZ NOT NULL DEFAULT now(),
    CONSTRAINT run_review_status CHECK (status IN ('OPEN','RESOLVED')),
    CONSTRAINT run_review_resolved CHECK (
        (status = 'RESOLVED') = (resolved_by IS NOT NULL AND resolved_at IS NOT NULL
                                 AND resolution_note IS NOT NULL AND btrim(resolution_note) <> '')),
    CONSTRAINT run_review_distinct CHECK (run_id <> caused_by_run_id)
);

CREATE UNIQUE INDEX IF NOT EXISTS uq_run_review_once ON run_review_requirements (run_id, caused_by_request_id);
CREATE INDEX IF NOT EXISTS idx_run_review_open ON run_review_requirements (tenant_id, bank_account_id) WHERE status = 'OPEN';

ALTER TABLE run_review_requirements ENABLE ROW LEVEL SECURITY;
ALTER TABLE run_review_requirements FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS tenant_isolation_policy ON run_review_requirements;
CREATE POLICY tenant_isolation_policy ON run_review_requirements FOR ALL
    USING (tenant_id = current_setting('app.tenant_id', true)::UUID)
    WITH CHECK (tenant_id = current_setting('app.tenant_id', true)::UUID);

CREATE OR REPLACE FUNCTION guard_run_review_requirement() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE
    req RECORD;
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'run_review_requirements are append-only evidence: DELETE is not permitted' USING ERRCODE = '23514';
    END IF;
    IF OLD.status <> 'OPEN' THEN
        RAISE EXCEPTION 'run_review_requirements: a resolved requirement is final' USING ERRCODE = '23514';
    END IF;
    IF (NEW.requirement_id, NEW.tenant_id, NEW.legal_entity_id, NEW.bank_account_id, NEW.run_id, NEW.caused_by_request_id,
        NEW.caused_by_run_id, NEW.reason, NEW.created_at)
       IS DISTINCT FROM
       (OLD.requirement_id, OLD.tenant_id, OLD.legal_entity_id, OLD.bank_account_id, OLD.run_id, OLD.caused_by_request_id,
        OLD.caused_by_run_id, OLD.reason, OLD.created_at) THEN
        RAISE EXCEPTION 'run_review_requirements: the requirement facts are immutable' USING ERRCODE = '23514';
    END IF;
    IF NEW.status <> 'RESOLVED' THEN
        RAISE EXCEPTION 'run_review_requirements: only OPEN -> RESOLVED is allowed' USING ERRCODE = '23514';
    END IF;
    SELECT requested_by, executed_by INTO req FROM run_supersession_requests WHERE request_id = NEW.caused_by_request_id;
    IF NEW.resolved_by IS NOT DISTINCT FROM req.requested_by OR NEW.resolved_by IS NOT DISTINCT FROM req.executed_by THEN
        RAISE EXCEPTION 'run_review_requirements: the resolver must differ from the request''s requester and executor'
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END $$;

DROP TRIGGER IF EXISTS trg_guard_run_review_requirement ON run_review_requirements;
CREATE TRIGGER trg_guard_run_review_requirement BEFORE UPDATE OR DELETE ON run_review_requirements
    FOR EACH ROW EXECUTE FUNCTION guard_run_review_requirement();

COMMIT;
