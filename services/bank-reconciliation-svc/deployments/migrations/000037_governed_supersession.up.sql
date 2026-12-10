-- Migration: 000037_governed_supersession.up.sql
-- BR-17h, per CTO directive ZS-BNK05-CTO-001 D3 (proposed 2026-12-09; owner sign-off pending; the service flag
-- BANKREC_RUN_SUPERSEDE_GOVERNED is OFF until authorized). A CERTIFIED run is corrected only through a governed
-- request: one principal requests, a DIFFERENT principal approves, the requester or a third party executes, each step
-- an append-only fact. The database enforces the separation of duties and the lifecycle itself, so raw SQL or a
-- second writer cannot get round the service.
--
--   request    REQUESTED -> APPROVED | REJECTED | CANCELLED
--   approved   APPROVED  -> EXECUTED | CANCELLED   (execution also records the period authorization reference and
--                                                   the successor run)
-- Rules: only a CERTIFIED run can be the subject; requester, approver and the ORIGINAL certifier are pairwise
-- different; one open (REQUESTED/APPROVED) request per run; a finished request never changes.
-- Re-runnable; no existing row is validated.

BEGIN;

SET LOCAL lock_timeout = '10s';

CREATE TABLE IF NOT EXISTS run_supersession_requests (
    request_id               UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id                UUID NOT NULL,
    legal_entity_id          UUID NOT NULL,
    run_id                   UUID NOT NULL REFERENCES reconciliation_runs (run_id),
    original_certifier       VARCHAR(255) NOT NULL,
    requested_by             VARCHAR(255) NOT NULL,
    reason                   TEXT NOT NULL,
    status                   VARCHAR(16) NOT NULL DEFAULT 'REQUESTED',
    decided_by               VARCHAR(255),
    decided_at               TIMESTAMPTZ,
    decision_note            TEXT,
    approval_expires_at      TIMESTAMPTZ,
    executed_by              VARCHAR(255),
    executed_at              TIMESTAMPTZ,
    successor_run_id         UUID REFERENCES reconciliation_runs (run_id),
    period_authorization_ref VARCHAR(255),
    correlation_id           VARCHAR(255) NOT NULL DEFAULT '',
    version                  BIGINT NOT NULL DEFAULT 1,
    created_at               TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at               TIMESTAMPTZ NOT NULL DEFAULT now(),
    CONSTRAINT run_supersession_status CHECK (status IN ('REQUESTED','APPROVED','REJECTED','CANCELLED','EXECUTED')),
    CONSTRAINT run_supersession_reason CHECK (length(btrim(reason)) > 0),
    CONSTRAINT run_supersession_sod_requester CHECK (requested_by <> original_certifier),
    CONSTRAINT run_supersession_sod_approver CHECK (
        decided_by IS NULL OR status = 'CANCELLED' OR (decided_by <> requested_by AND decided_by <> original_certifier)),
    CONSTRAINT run_supersession_decided CHECK (
        (status IN ('REQUESTED','CANCELLED')) OR (decided_by IS NOT NULL AND decided_at IS NOT NULL)),
    CONSTRAINT run_supersession_executed CHECK (
        (status = 'EXECUTED') = (executed_by IS NOT NULL AND executed_at IS NOT NULL
                                 AND successor_run_id IS NOT NULL AND period_authorization_ref IS NOT NULL))
);

CREATE UNIQUE INDEX IF NOT EXISTS uq_run_supersession_open
    ON run_supersession_requests (run_id) WHERE status IN ('REQUESTED','APPROVED');
CREATE INDEX IF NOT EXISTS idx_run_supersession_tenant ON run_supersession_requests (tenant_id, run_id);
CREATE INDEX IF NOT EXISTS idx_run_supersession_successor ON run_supersession_requests (successor_run_id)
    WHERE successor_run_id IS NOT NULL;

CREATE TABLE IF NOT EXISTS run_supersession_events (
    event_id        UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id       UUID NOT NULL,
    request_id      UUID NOT NULL REFERENCES run_supersession_requests (request_id),
    event_type      VARCHAR(16) NOT NULL,
    actor           VARCHAR(255) NOT NULL,
    detail          JSONB NOT NULL DEFAULT '{}'::jsonb,
    occurred_at     TIMESTAMPTZ NOT NULL DEFAULT now(),
    CONSTRAINT run_supersession_event_type CHECK (event_type IN ('REQUESTED','APPROVED','REJECTED','CANCELLED','EXECUTED'))
);
CREATE INDEX IF NOT EXISTS idx_run_supersession_events ON run_supersession_events (tenant_id, request_id, occurred_at);

DO $$
DECLARE t text;
BEGIN
    FOREACH t IN ARRAY ARRAY['run_supersession_requests','run_supersession_events'] LOOP
        EXECUTE format('ALTER TABLE %I ENABLE ROW LEVEL SECURITY', t);
        EXECUTE format('ALTER TABLE %I FORCE ROW LEVEL SECURITY', t);
        EXECUTE format('DROP POLICY IF EXISTS tenant_isolation_policy ON %I', t);
        EXECUTE format($p$CREATE POLICY tenant_isolation_policy ON %I FOR ALL
            USING (tenant_id = current_setting('app.tenant_id', true)::UUID)
            WITH CHECK (tenant_id = current_setting('app.tenant_id', true)::UUID)$p$, t);
    END LOOP;
END $$;

CREATE OR REPLACE FUNCTION guard_run_supersession_request() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE
    subject RECORD;
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'run_supersession_requests are append-only evidence: DELETE is not permitted';
    END IF;

    IF TG_OP = 'INSERT' THEN
        SELECT status, tenant_id, certified_by_principal_id INTO subject FROM reconciliation_runs WHERE run_id = NEW.run_id;
        IF subject.status IS DISTINCT FROM 'CERTIFIED' OR subject.tenant_id IS DISTINCT FROM NEW.tenant_id THEN
            RAISE EXCEPTION 'only a CERTIFIED run can be superseded through a governed request' USING ERRCODE = '23514';
        END IF;
        IF NEW.status <> 'REQUESTED' THEN
            RAISE EXCEPTION 'a supersession request starts as REQUESTED' USING ERRCODE = '23514';
        END IF;
        IF NEW.original_certifier IS DISTINCT FROM subject.certified_by_principal_id THEN
            RAISE EXCEPTION 'original_certifier must be the run''s recorded certifier' USING ERRCODE = '23514';
        END IF;
        RETURN NEW;
    END IF;

    IF (NEW.request_id, NEW.tenant_id, NEW.legal_entity_id, NEW.run_id, NEW.original_certifier, NEW.requested_by,
        NEW.reason, NEW.created_at)
       IS DISTINCT FROM
       (OLD.request_id, OLD.tenant_id, OLD.legal_entity_id, OLD.run_id, OLD.original_certifier, OLD.requested_by,
        OLD.reason, OLD.created_at) THEN
        RAISE EXCEPTION 'run_supersession_requests: the request facts are immutable' USING ERRCODE = '23514';
    END IF;
    IF OLD.status IN ('REJECTED','CANCELLED','EXECUTED') THEN
        RAISE EXCEPTION 'run_supersession_requests: a % request is final', OLD.status USING ERRCODE = '23514';
    END IF;
    IF NOT ((OLD.status = 'REQUESTED' AND NEW.status IN ('APPROVED','REJECTED','CANCELLED'))
         OR (OLD.status = 'APPROVED'  AND NEW.status IN ('EXECUTED','CANCELLED'))) THEN
        RAISE EXCEPTION 'run_supersession_requests: % -> % is not allowed', OLD.status, NEW.status USING ERRCODE = '23514';
    END IF;
    IF OLD.status = 'APPROVED' AND (NEW.decided_by, NEW.decided_at, NEW.approval_expires_at)
       IS DISTINCT FROM (OLD.decided_by, OLD.decided_at, OLD.approval_expires_at) THEN
        RAISE EXCEPTION 'run_supersession_requests: the approval is immutable' USING ERRCODE = '23514';
    END IF;
    IF NEW.status = 'EXECUTED' AND NEW.approval_expires_at < now() THEN
        RAISE EXCEPTION 'run_supersession_requests: the approval has expired' USING ERRCODE = '23514';
    END IF;
    IF NEW.version <> OLD.version + 1 THEN
        RAISE EXCEPTION 'run_supersession_requests: version must advance by one' USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END $$;

DROP TRIGGER IF EXISTS trg_guard_run_supersession_request ON run_supersession_requests;
CREATE TRIGGER trg_guard_run_supersession_request
    BEFORE INSERT OR UPDATE OR DELETE ON run_supersession_requests
    FOR EACH ROW EXECUTE FUNCTION guard_run_supersession_request();

CREATE OR REPLACE FUNCTION guard_run_supersession_event() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    RAISE EXCEPTION 'run_supersession_events are append-only evidence' USING ERRCODE = '23514';
END $$;

DROP TRIGGER IF EXISTS trg_guard_run_supersession_event ON run_supersession_events;
CREATE TRIGGER trg_guard_run_supersession_event
    BEFORE UPDATE OR DELETE ON run_supersession_events
    FOR EACH ROW EXECUTE FUNCTION guard_run_supersession_event();

COMMIT;
