-- Migration 000029: durable became-stale timers for published cash positions (tracker TR-04, SPEC_DEVIATIONS A16/B39;
-- CTO directive ZS-FIN-CTO-002 R2: "Build TR-04 on as_of + 24h, persist due time/source/policy version, use durable
-- outbox and version-fenced timers ... timers notify, never authorize").
--
-- A PUBLISHED snapshot gets one timer, due when its oldest composed bank balance reaches the staleness threshold. A
-- sweep fires due timers: in one tenant-scoped transaction it marks the timer FIRED and enqueues
-- cash-position.became-stale to the outbox. Superseding the snapshot cancels its timer. A timer scheduled under an
-- older policy version is recomputed (its version goes up) before it fires. Nothing reads a timer to authorize cash:
-- commands keep judging age themselves.
CREATE TABLE cash_position_stale_timers (
    timer_id                UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id               VARCHAR(255) NOT NULL,
    legal_entity_id         UUID NOT NULL,
    snapshot_id             UUID NOT NULL REFERENCES cash_position_snapshots (snapshot_id),
    reporting_currency      VARCHAR(3) NOT NULL,
    -- The balance that ages first, and the rule it ages under.
    source_bank_account_id  TEXT NOT NULL,
    source_as_of            TIMESTAMPTZ NOT NULL,
    policy_version          TEXT NOT NULL,
    threshold_seconds       BIGINT NOT NULL,
    due_at                  TIMESTAMPTZ NOT NULL,
    -- The fence: a re-arm bumps it, and the sweep fires only the version it read.
    timer_version           INT NOT NULL DEFAULT 1,
    status                  VARCHAR(16) NOT NULL DEFAULT 'SCHEDULED',
    fired_at                TIMESTAMPTZ NULL,
    cancelled_at            TIMESTAMPTZ NULL,
    cancel_reason           TEXT NOT NULL DEFAULT '',
    created_at              TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at              TIMESTAMPTZ NOT NULL DEFAULT now(),
    CONSTRAINT stale_timer_one_per_snapshot UNIQUE (snapshot_id),
    CONSTRAINT stale_timer_status_known CHECK (status IN ('SCHEDULED', 'FIRED', 'CANCELLED')),
    CONSTRAINT stale_timer_has_policy CHECK (btrim(policy_version) <> '' AND threshold_seconds > 0 AND timer_version >= 1),
    CONSTRAINT stale_timer_due_from_source CHECK (due_at = source_as_of + make_interval(secs => threshold_seconds)),
    CONSTRAINT stale_timer_shape CHECK (
        (status = 'SCHEDULED' AND fired_at IS NULL AND cancelled_at IS NULL AND cancel_reason = '')
        OR (status = 'FIRED' AND fired_at IS NOT NULL AND cancelled_at IS NULL AND cancel_reason = '')
        OR (status = 'CANCELLED' AND cancelled_at IS NOT NULL AND fired_at IS NULL AND btrim(cancel_reason) <> ''))
);

CREATE INDEX idx_stale_timers_due ON cash_position_stale_timers (due_at) WHERE status = 'SCHEDULED';
CREATE INDEX idx_stale_timers_policy ON cash_position_stale_timers (policy_version) WHERE status = 'SCHEDULED';

-- Positions published before this migration get their timer now (before RLS is enabled, so the backfill sees every
-- tenant). One whose balance has already aged fires at the first sweep: it did go stale, unannounced.
INSERT INTO cash_position_stale_timers (tenant_id, legal_entity_id, snapshot_id, reporting_currency,
    source_bank_account_id, source_as_of, policy_version, threshold_seconds, due_at)
SELECT s.tenant_id, s.legal_entity_id, s.snapshot_id, s.reporting_currency,
       o.account_id, o.as_of, 'ZS-TR-CTO-001-interim-24h-v1', 86400, o.as_of + make_interval(secs => 86400)
  FROM cash_position_snapshots s
  CROSS JOIN LATERAL (
      SELECT l->>'bank_account_id' AS account_id, (l->>'as_of_timestamp')::timestamptz AS as_of
        FROM jsonb_array_elements(s.account_breakdown) l
       ORDER BY (l->>'as_of_timestamp')::timestamptz, l->>'bank_account_id'
       LIMIT 1) o
 WHERE s.status = 'PUBLISHED';

-- The rules hold for any writer.
CREATE FUNCTION guard_cash_position_stale_timer() RETURNS TRIGGER AS $$
DECLARE
    snap RECORD;
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'cash_position_stale_timers rows are never deleted';
    END IF;
    SELECT tenant_id, legal_entity_id, reporting_currency, status INTO snap
      FROM cash_position_snapshots WHERE snapshot_id = NEW.snapshot_id;
    IF TG_OP = 'INSERT' THEN
        IF snap.tenant_id IS DISTINCT FROM NEW.tenant_id OR snap.legal_entity_id IS DISTINCT FROM NEW.legal_entity_id
            OR snap.reporting_currency IS DISTINCT FROM NEW.reporting_currency THEN
            RAISE EXCEPTION 'a stale timer belongs to its snapshot''s tenant, entity and currency';
        END IF;
        IF NEW.status <> 'SCHEDULED' OR NEW.timer_version <> 1 THEN
            RAISE EXCEPTION 'a stale timer starts SCHEDULED at version 1';
        END IF;
        RETURN NEW;
    END IF;
    IF OLD.status <> 'SCHEDULED' THEN
        RAISE EXCEPTION 'stale timer % is % and can no longer change', OLD.timer_id, OLD.status;
    END IF;
    IF (NEW.timer_id, NEW.tenant_id, NEW.legal_entity_id, NEW.snapshot_id, NEW.reporting_currency,
        NEW.source_bank_account_id, NEW.source_as_of, NEW.created_at)
       IS DISTINCT FROM
       (OLD.timer_id, OLD.tenant_id, OLD.legal_entity_id, OLD.snapshot_id, OLD.reporting_currency,
        OLD.source_bank_account_id, OLD.source_as_of, OLD.created_at) THEN
        RAISE EXCEPTION 'a stale timer''s snapshot and source never change';
    END IF;
    IF (NEW.policy_version, NEW.threshold_seconds, NEW.due_at) IS DISTINCT FROM
       (OLD.policy_version, OLD.threshold_seconds, OLD.due_at) THEN
        IF NEW.status <> 'SCHEDULED' OR NEW.timer_version <> OLD.timer_version + 1 THEN
            RAISE EXCEPTION 'a stale timer is rescheduled only while SCHEDULED, by raising its version by one';
        END IF;
    ELSIF NEW.timer_version <> OLD.timer_version THEN
        RAISE EXCEPTION 'a stale timer''s version changes only when it is rescheduled';
    END IF;
    IF NEW.status = 'FIRED' THEN
        IF NEW.due_at > now() THEN
            RAISE EXCEPTION 'stale timer % is due at % and cannot fire before then', OLD.timer_id, NEW.due_at
                USING ERRCODE = 'check_violation', CONSTRAINT = 'stale_timer_fires_when_due';
        END IF;
        IF snap.status IS DISTINCT FROM 'PUBLISHED' THEN
            RAISE EXCEPTION 'stale timer % cannot fire: its snapshot is %', OLD.timer_id, snap.status
                USING ERRCODE = 'check_violation', CONSTRAINT = 'stale_timer_fires_for_published';
        END IF;
    END IF;
    NEW.updated_at := now();
    RETURN NEW;
END $$ LANGUAGE plpgsql;

CREATE TRIGGER trg_guard_cash_position_stale_timer
    BEFORE INSERT OR UPDATE OR DELETE ON cash_position_stale_timers
    FOR EACH ROW EXECUTE FUNCTION guard_cash_position_stale_timer();

ALTER TABLE cash_position_stale_timers ENABLE ROW LEVEL SECURITY;
ALTER TABLE cash_position_stale_timers FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation_policy ON cash_position_stale_timers
    FOR ALL
    USING (tenant_id = NULLIF(current_setting('app.tenant_id', true), ''))
    WITH CHECK (tenant_id = NULLIF(current_setting('app.tenant_id', true), ''));
-- The sweep crosses tenants only to FIND due timers; it fires each one in a transaction scoped to that timer's tenant
-- (so its event passes the outbox's tenant policy like any request's). It names itself through
-- app.cash_position_stale_scan and is admitted for SELECT only.
CREATE POLICY stale_timer_sweep_scan ON cash_position_stale_timers FOR SELECT
    USING (COALESCE(NULLIF(current_setting('app.cash_position_stale_scan', true), ''), 'false') = 'true');
