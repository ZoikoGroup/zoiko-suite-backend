-- CTO directive Q15: IP encumbrance review cadence is configurable under an approved policy.
--
-- A review cadence is INTERNAL housekeeping. It is not a statutory period and never replaces, shifts or hides an actual
-- renewal, licensing or office deadline: those stay in ip_asset_deadlines / ip_assets.expires_on / the renewal and
-- date sweeps, and none of the tables below is read by them. A review reminder is its own event kind (ip.review_due,
-- internal_only, statutory=false).
--
--   ip_review_policies          versioned tenant DATA: scope (tenant + optional legal entity / IP type / risk tier) and a
--                               cadence in MONTHS or DAYS. DRAFT -> APPROVED (approver != author) -> RETIRED. Content is
--                               immutable; a change is a new policy_version of the same policy_key. This migration seeds
--                               NO policy row: with none in force the stated internal default (12 months) applies and
--                               every response says so.
--   ip_review_policy_history    append-only record of every policy action: who, when, why, and the content at the time.
--   ip_review_risk_tiers        append-only tenant statement of an asset's risk tier (latest wins).
--   ip_review_schedules         the current next-review date of an asset, with the policy_id/policy_version it came from.
--   ip_review_schedule_changes  append-only record of every change of a schedule (previous, computed, applied dates).
BEGIN;

CREATE TABLE IF NOT EXISTS ip_review_policies (
    policy_id         TEXT        NOT NULL,
    tenant_id         TEXT        NOT NULL,
    policy_key        TEXT        NOT NULL,
    policy_version    INT         NOT NULL,
    legal_entity_id   TEXT,
    ip_type           TEXT,
    risk_tier         TEXT,
    cadence_unit      TEXT        NOT NULL,
    cadence_value     INT         NOT NULL,
    effective_from    DATE        NOT NULL,
    reason            TEXT        NOT NULL,
    status            TEXT        NOT NULL DEFAULT 'DRAFT',
    authored_by       TEXT        NOT NULL,
    authored_at       TIMESTAMPTZ NOT NULL DEFAULT now(),
    approved_by       TEXT,
    approved_at       TIMESTAMPTZ,
    approval_note     TEXT,
    retired_by        TEXT,
    retired_at        TIMESTAMPTZ,
    retirement_reason TEXT,
    row_version       BIGINT      NOT NULL DEFAULT 1,
    updated_at        TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (policy_id, tenant_id),
    CONSTRAINT uq_ip_review_policy_version UNIQUE (tenant_id, policy_key, policy_version),
    CONSTRAINT ck_irp_unit CHECK (cadence_unit IN ('MONTHS','DAYS')),
    CONSTRAINT ck_irp_value CHECK ((cadence_unit = 'MONTHS' AND cadence_value BETWEEN 1 AND 120)
                                OR (cadence_unit = 'DAYS' AND cadence_value BETWEEN 1 AND 3660)),
    CONSTRAINT ck_irp_ip_type CHECK (ip_type IS NULL OR ip_type IN ('PATENT','TRADEMARK','COPYRIGHT','DESIGN','DOMAIN','TRADE_SECRET','OTHER')),
    CONSTRAINT ck_irp_risk CHECK (risk_tier IS NULL OR risk_tier IN ('LOW','MEDIUM','HIGH','CRITICAL')),
    CONSTRAINT ck_irp_status CHECK (status IN ('DRAFT','APPROVED','RETIRED')),
    CONSTRAINT ck_irp_reason CHECK (btrim(reason) <> ''),
    CONSTRAINT ck_irp_maker_checker CHECK (approved_by IS NULL OR lower(btrim(approved_by)) <> lower(btrim(authored_by))),
    CONSTRAINT ck_irp_approved CHECK (status <> 'APPROVED' OR (approved_by IS NOT NULL AND approved_at IS NOT NULL)),
    CONSTRAINT ck_irp_retired CHECK (status <> 'RETIRED' OR (retired_by IS NOT NULL AND retired_at IS NOT NULL AND COALESCE(btrim(retirement_reason),'') <> ''))
);
-- One APPROVED policy per scope and effective date. Several may be APPROVED for a scope: the one with the latest
-- effective_from that has begun is the one in force, so a future-dated version never cuts off the current one.
CREATE UNIQUE INDEX IF NOT EXISTS uq_ip_review_policies_scope_effective
    ON ip_review_policies (tenant_id, COALESCE(legal_entity_id,''), COALESCE(ip_type,''), COALESCE(risk_tier,''), effective_from)
    WHERE status = 'APPROVED';
CREATE INDEX IF NOT EXISTS idx_ip_review_policies_tenant ON ip_review_policies (tenant_id, status);

CREATE OR REPLACE FUNCTION ip_review_policy_guard() RETURNS trigger AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'ip_review_policies rows are never deleted';
    END IF;
    IF NEW.policy_id IS DISTINCT FROM OLD.policy_id OR NEW.tenant_id IS DISTINCT FROM OLD.tenant_id
       OR NEW.policy_key IS DISTINCT FROM OLD.policy_key OR NEW.policy_version IS DISTINCT FROM OLD.policy_version
       OR NEW.legal_entity_id IS DISTINCT FROM OLD.legal_entity_id OR NEW.ip_type IS DISTINCT FROM OLD.ip_type
       OR NEW.risk_tier IS DISTINCT FROM OLD.risk_tier OR NEW.cadence_unit IS DISTINCT FROM OLD.cadence_unit
       OR NEW.cadence_value IS DISTINCT FROM OLD.cadence_value OR NEW.effective_from IS DISTINCT FROM OLD.effective_from
       OR NEW.reason IS DISTINCT FROM OLD.reason OR NEW.authored_by IS DISTINCT FROM OLD.authored_by
       OR NEW.authored_at IS DISTINCT FROM OLD.authored_at THEN
        RAISE EXCEPTION 'ip_review_policies: policy content is immutable; publish a new policy_version';
    END IF;
    IF NOT ((OLD.status = 'DRAFT' AND NEW.status IN ('APPROVED','RETIRED')) OR (OLD.status = 'APPROVED' AND NEW.status = 'RETIRED')) THEN
        RAISE EXCEPTION 'ip_review_policies: illegal status change % -> %', OLD.status, NEW.status;
    END IF;
    NEW.row_version := OLD.row_version + 1;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;
DROP TRIGGER IF EXISTS trg_ip_review_policies_guard ON ip_review_policies;
CREATE TRIGGER trg_ip_review_policies_guard BEFORE UPDATE OR DELETE ON ip_review_policies
    FOR EACH ROW EXECUTE FUNCTION ip_review_policy_guard();

CREATE TABLE IF NOT EXISTS ip_review_policy_history (
    history_id     TEXT        NOT NULL,
    tenant_id      TEXT        NOT NULL,
    policy_id      TEXT        NOT NULL,
    policy_key     TEXT        NOT NULL,
    policy_version INT         NOT NULL,
    action         TEXT        NOT NULL,
    actor_id       TEXT        NOT NULL,
    reason         TEXT        NOT NULL,
    snapshot       JSONB       NOT NULL,
    occurred_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (history_id, tenant_id),
    CONSTRAINT ck_irph_action CHECK (action IN ('DRAFTED','APPROVED','RETIRED')),
    CONSTRAINT ck_irph_reason CHECK (btrim(reason) <> '')
);
CREATE INDEX IF NOT EXISTS idx_irph_policy ON ip_review_policy_history (tenant_id, policy_id, occurred_at);

CREATE TABLE IF NOT EXISTS ip_review_risk_tiers (
    tier_id     TEXT        NOT NULL,
    tenant_id   TEXT        NOT NULL,
    asset_id    TEXT        NOT NULL,
    seq         INT         NOT NULL,
    risk_tier   TEXT        NOT NULL,
    reason      TEXT        NOT NULL,
    set_by      TEXT        NOT NULL,
    set_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (tier_id, tenant_id),
    CONSTRAINT uq_irrt_seq UNIQUE (tenant_id, asset_id, seq),
    CONSTRAINT ck_irrt_tier CHECK (risk_tier IN ('LOW','MEDIUM','HIGH','CRITICAL')),
    CONSTRAINT ck_irrt_reason CHECK (btrim(reason) <> '')
);

CREATE TABLE IF NOT EXISTS ip_review_schedules (
    tenant_id          TEXT        NOT NULL,
    asset_id           TEXT        NOT NULL,
    -- POLICY: from an approved tenant policy. INTERNAL_DEFAULT: no policy was in force; the platform's stated default,
    -- which is not statutory.
    cadence_basis      TEXT        NOT NULL,
    policy_id          TEXT,
    policy_key         TEXT,
    policy_version     INT,
    cadence_unit       TEXT        NOT NULL,
    cadence_value      INT         NOT NULL,
    -- The date the cadence is counted from, and what that date is.
    anchor_on          DATE        NOT NULL,
    anchor_kind        TEXT        NOT NULL,
    next_review_on     DATE        NOT NULL,
    -- One reminder is written per review cycle; recording a review starts the next cycle.
    review_cycle       INT         NOT NULL DEFAULT 1,
    last_reviewed_on   DATE,
    last_reviewed_by   TEXT,
    row_version        BIGINT      NOT NULL DEFAULT 1,
    updated_at         TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (tenant_id, asset_id),
    CONSTRAINT ck_irs_basis CHECK ((cadence_basis = 'POLICY' AND policy_id IS NOT NULL AND policy_version IS NOT NULL)
                                OR (cadence_basis = 'INTERNAL_DEFAULT' AND policy_id IS NULL AND policy_version IS NULL)),
    CONSTRAINT ck_irs_unit CHECK (cadence_unit IN ('MONTHS','DAYS') AND cadence_value >= 1),
    CONSTRAINT ck_irs_anchor CHECK (anchor_kind IN ('LAST_REVIEW','POLICY_EFFECTIVE','ASSET_CREATED'))
);
CREATE INDEX IF NOT EXISTS idx_irs_due ON ip_review_schedules (next_review_on);
CREATE INDEX IF NOT EXISTS idx_irs_policy ON ip_review_schedules (tenant_id, policy_id);

CREATE OR REPLACE FUNCTION ip_review_schedule_bump() RETURNS trigger AS $$
BEGIN
    IF NEW.tenant_id IS DISTINCT FROM OLD.tenant_id OR NEW.asset_id IS DISTINCT FROM OLD.asset_id THEN
        RAISE EXCEPTION 'ip_review_schedules: tenant and asset cannot change';
    END IF;
    NEW.row_version := OLD.row_version + 1;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;
DROP TRIGGER IF EXISTS trg_ip_review_schedules_bump ON ip_review_schedules;
CREATE TRIGGER trg_ip_review_schedules_bump BEFORE UPDATE ON ip_review_schedules
    FOR EACH ROW EXECUTE FUNCTION ip_review_schedule_bump();

CREATE TABLE IF NOT EXISTS ip_review_schedule_changes (
    change_id             TEXT        NOT NULL,
    tenant_id             TEXT        NOT NULL,
    asset_id              TEXT        NOT NULL,
    change_kind           TEXT        NOT NULL,
    outcome               TEXT        NOT NULL,
    previous_next_review  DATE,
    computed_next_review  DATE        NOT NULL,
    applied_next_review   DATE        NOT NULL,
    was_overdue           BOOLEAN     NOT NULL DEFAULT FALSE,
    previous_policy_id    TEXT,
    previous_policy_version INT,
    previous_basis        TEXT,
    new_policy_id         TEXT,
    new_policy_version    INT,
    new_basis             TEXT        NOT NULL,
    cadence_unit          TEXT        NOT NULL,
    cadence_value         INT         NOT NULL,
    reason                TEXT        NOT NULL,
    actor_id              TEXT        NOT NULL,
    occurred_at           TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (change_id, tenant_id),
    CONSTRAINT ck_irsc_kind CHECK (change_kind IN ('INITIAL','BACKFILL','REVIEW_COMPLETED')),
    CONSTRAINT ck_irsc_outcome CHECK (outcome IN ('SET','MOVED_EARLIER','MOVED_LATER','UNCHANGED','PRESERVED_OVERDUE','REVIEW_COMPLETED')),
    CONSTRAINT ck_irsc_reason CHECK (btrim(reason) <> '')
);
CREATE INDEX IF NOT EXISTS idx_irsc_asset ON ip_review_schedule_changes (tenant_id, asset_id, occurred_at);

-- Append-only tables.
CREATE OR REPLACE FUNCTION ip_review_append_only() RETURNS trigger AS $$
BEGIN
    RAISE EXCEPTION '% is append-only', TG_TABLE_NAME;
END;
$$ LANGUAGE plpgsql;
DO $$
DECLARE t TEXT;
BEGIN
    FOREACH t IN ARRAY ARRAY['ip_review_policy_history','ip_review_risk_tiers','ip_review_schedule_changes'] LOOP
        EXECUTE format('DROP TRIGGER IF EXISTS trg_%I_append_only ON %I', t, t);
        EXECUTE format('CREATE TRIGGER trg_%I_append_only BEFORE UPDATE OR DELETE ON %I FOR EACH ROW EXECUTE FUNCTION ip_review_append_only()', t, t);
    END LOOP;
END $$;

-- FORCE row level security on every table, scoped by app.tenant_id.
DO $$
DECLARE t TEXT;
BEGIN
    FOREACH t IN ARRAY ARRAY['ip_review_policies','ip_review_policy_history','ip_review_risk_tiers','ip_review_schedules','ip_review_schedule_changes'] LOOP
        EXECUTE format('ALTER TABLE %I ENABLE ROW LEVEL SECURITY', t);
        EXECUTE format('ALTER TABLE %I FORCE ROW LEVEL SECURITY', t);
        EXECUTE format('DROP POLICY IF EXISTS %I ON %I', t || '_tenant_isolation', t);
        EXECUTE format('CREATE POLICY %I ON %I FOR ALL USING (tenant_id = current_setting(''app.tenant_id'', true)) WITH CHECK (tenant_id = current_setting(''app.tenant_id'', true))', t || '_tenant_isolation', t);
    END LOOP;
END $$;

-- The review sweep finds due reviews across tenants (SELECT only, the same switch as the other IP sweeps); each
-- reminder is then written in a transaction scoped to its asset's tenant.
DROP POLICY IF EXISTS ip_review_schedules_sweep_scan ON ip_review_schedules;
CREATE POLICY ip_review_schedules_sweep_scan ON ip_review_schedules FOR SELECT
    USING (COALESCE(NULLIF(current_setting('app.ip_sweep', true), ''), 'false') = 'true');

COMMIT;
