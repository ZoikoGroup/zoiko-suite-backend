-- Migration: 000045_identity_snapshots.up.sql
--
-- BR-04e, CTO directive ZS-BNK05-CTO-001 D4.1/D4.2: stable financial identity. A run may freeze ONE identity snapshot: the
-- ledger origin of every journal in its frozen book population (read-only, from general-ledger-svc) and the verified
-- settlement aliases of its bank-line references (read-only, from payment-status-svc), COPIED here so the STABLE_IDENTITY
-- pass reads stored evidence and what a match relied on can be shown later. BNK-05 never writes either source and never
-- manufactures payment evidence.
--
--   * reconciliation_identity_snapshots: one row per run (UNIQUE run_id): counts, content hashes, the sources' queries.
--   * reconciliation_identity_origins:   journal -> ledger origin (system, object type, object id).
--   * reconciliation_identity_aliases:   statement line -> a SETTLED payment that carries the line's bank reference.
--   * bank_match_group_identity_links:   per match group made by the STABLE_IDENTITY pass, the exact link it relied on.
--
-- All append-only, tenant-isolated (FORCE RLS), written only while the run is not CERTIFIED, SUPERSEDED, FAILED or
-- REPERFORMED. The confidence check gains VERIFIED_IDENTITY. New tables only: nothing existing is rewritten. Re-runnable.

BEGIN;

SET LOCAL lock_timeout = '10s';

CREATE TABLE IF NOT EXISTS reconciliation_identity_snapshots (
    snapshot_id     UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id       UUID NOT NULL,
    run_id          UUID NOT NULL REFERENCES reconciliation_runs(run_id),
    population_id   UUID NOT NULL REFERENCES reconciliation_populations(population_id),
    origin_count    INTEGER NOT NULL,
    alias_count     INTEGER NOT NULL,
    references_checked INTEGER NOT NULL,
    origins_hash    VARCHAR(64) NOT NULL,
    aliases_hash    VARCHAR(64) NOT NULL,
    origin_source   TEXT NOT NULL,
    alias_source    TEXT NOT NULL,
    frozen_by       VARCHAR(255) NOT NULL,
    frozen_at       TIMESTAMPTZ NOT NULL DEFAULT now(),
    CONSTRAINT identity_snapshots_one_per_run UNIQUE (run_id),
    CONSTRAINT identity_snapshots_counts CHECK (origin_count >= 0 AND alias_count >= 0 AND references_checked >= 0)
);

CREATE TABLE IF NOT EXISTS reconciliation_identity_origins (
    id             BIGSERIAL PRIMARY KEY,
    snapshot_id    UUID NOT NULL REFERENCES reconciliation_identity_snapshots(snapshot_id),
    tenant_id      UUID NOT NULL,
    journal_id     VARCHAR(255) NOT NULL,
    origin_system  VARCHAR(128) NOT NULL,
    origin_type    VARCHAR(128) NOT NULL,
    origin_id      VARCHAR(255) NOT NULL,
    CONSTRAINT identity_origins_unique UNIQUE (snapshot_id, journal_id),
    CONSTRAINT identity_origins_not_blank CHECK (length(btrim(origin_id)) > 0 AND length(btrim(journal_id)) > 0)
);

CREATE TABLE IF NOT EXISTS reconciliation_identity_aliases (
    id                 BIGSERIAL PRIMARY KEY,
    snapshot_id        UUID NOT NULL REFERENCES reconciliation_identity_snapshots(snapshot_id),
    tenant_id          UUID NOT NULL,
    statement_line_id  UUID NOT NULL,
    reference          VARCHAR(255) NOT NULL,
    payment_id         VARCHAR(255) NOT NULL,
    source_reference   VARCHAR(255) NOT NULL,
    evidence_id        VARCHAR(255) NOT NULL,
    evidence_hash      VARCHAR(128) NOT NULL DEFAULT '',
    mapping_version    VARCHAR(128) NOT NULL DEFAULT '',
    CONSTRAINT identity_aliases_unique UNIQUE (snapshot_id, statement_line_id, evidence_id),
    CONSTRAINT identity_aliases_not_blank CHECK (length(btrim(reference)) > 0 AND length(btrim(payment_id)) > 0)
);

CREATE INDEX IF NOT EXISTS idx_identity_origins_object ON reconciliation_identity_origins (snapshot_id, origin_id);
CREATE INDEX IF NOT EXISTS idx_identity_aliases_line ON reconciliation_identity_aliases (snapshot_id, statement_line_id);

CREATE TABLE IF NOT EXISTS bank_match_group_identity_links (
    match_group_id     UUID PRIMARY KEY REFERENCES bank_match_groups(match_group_id),
    tenant_id          UUID NOT NULL,
    run_id             UUID NOT NULL REFERENCES reconciliation_runs(run_id),
    snapshot_id        UUID NOT NULL REFERENCES reconciliation_identity_snapshots(snapshot_id),
    statement_line_id  UUID NOT NULL,
    journal_id         VARCHAR(255) NOT NULL,
    payment_id         VARCHAR(255) NOT NULL,
    source_reference   VARCHAR(255) NOT NULL,
    alias_evidence_id  VARCHAR(255) NOT NULL,
    alias_evidence_hash VARCHAR(128) NOT NULL DEFAULT '',
    origin_system      VARCHAR(128) NOT NULL,
    origin_type        VARCHAR(128) NOT NULL,
    origin_id          VARCHAR(255) NOT NULL,
    created_at         TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE OR REPLACE FUNCTION reject_identity_mutation() RETURNS TRIGGER AS $$
BEGIN
    RAISE EXCEPTION '% rows are append-only evidence', TG_TABLE_NAME;
END;
$$ LANGUAGE plpgsql;

DO $$
DECLARE t text;
BEGIN
    FOREACH t IN ARRAY ARRAY['reconciliation_identity_snapshots', 'reconciliation_identity_origins',
                             'reconciliation_identity_aliases', 'bank_match_group_identity_links'] LOOP
        EXECUTE format('ALTER TABLE %I ENABLE ROW LEVEL SECURITY', t);
        EXECUTE format('ALTER TABLE %I FORCE ROW LEVEL SECURITY', t);
        EXECUTE format('DROP POLICY IF EXISTS tenant_isolation_policy ON %I', t);
        EXECUTE format('CREATE POLICY tenant_isolation_policy ON %I FOR ALL USING (tenant_id = current_setting(''app.tenant_id'', true)::UUID) WITH CHECK (tenant_id = current_setting(''app.tenant_id'', true)::UUID)', t);
        EXECUTE format('DROP TRIGGER IF EXISTS trg_reject_identity_mutation ON %I', t);
        EXECUTE format('CREATE TRIGGER trg_reject_identity_mutation BEFORE UPDATE OR DELETE ON %I FOR EACH ROW EXECUTE FUNCTION reject_identity_mutation()', t);
    END LOOP;
END $$;


-- A snapshot is written only for a run that is still open, beside that run's own population.
CREATE OR REPLACE FUNCTION guard_identity_snapshot_insert() RETURNS TRIGGER AS $$
DECLARE
    r_status text;
    p_run    uuid;
BEGIN
    SELECT status INTO r_status FROM reconciliation_runs WHERE run_id = NEW.run_id AND tenant_id = NEW.tenant_id;
    IF NOT FOUND THEN
        PERFORM bankrec_insert_guard_failed('an identity snapshot', 'must belong to an existing run');
    END IF;
    IF r_status IN ('CERTIFIED', 'SUPERSEDED', 'FAILED', 'REPERFORMED') THEN
        PERFORM bankrec_insert_guard_failed('an identity snapshot', format('cannot be frozen into a %s run', r_status));
    END IF;
    SELECT run_id INTO p_run FROM reconciliation_populations WHERE population_id = NEW.population_id AND tenant_id = NEW.tenant_id;
    IF p_run IS DISTINCT FROM NEW.run_id THEN
        PERFORM bankrec_insert_guard_failed('an identity snapshot', 'must sit beside its own run''s frozen population');
    END IF;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;

DROP TRIGGER IF EXISTS trg_guard_identity_snapshot_insert ON reconciliation_identity_snapshots;
CREATE TRIGGER trg_guard_identity_snapshot_insert BEFORE INSERT ON reconciliation_identity_snapshots
    FOR EACH ROW EXECUTE FUNCTION guard_identity_snapshot_insert();

-- Origins and aliases join an existing snapshot of the same tenant, of a run that is still open.
CREATE OR REPLACE FUNCTION guard_identity_child_insert() RETURNS TRIGGER AS $$
DECLARE
    s_run    uuid;
    r_status text;
BEGIN
    SELECT run_id INTO s_run FROM reconciliation_identity_snapshots WHERE snapshot_id = NEW.snapshot_id AND tenant_id = NEW.tenant_id;
    IF NOT FOUND THEN
        PERFORM bankrec_insert_guard_failed('identity evidence', 'must belong to an existing snapshot of the same tenant');
    END IF;
    SELECT status INTO r_status FROM reconciliation_runs WHERE run_id = s_run;
    IF r_status IN ('CERTIFIED', 'SUPERSEDED', 'FAILED', 'REPERFORMED') THEN
        PERFORM bankrec_insert_guard_failed('identity evidence', format('cannot be added to a %s run', r_status));
    END IF;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;

DROP TRIGGER IF EXISTS trg_guard_identity_origin_insert ON reconciliation_identity_origins;
CREATE TRIGGER trg_guard_identity_origin_insert BEFORE INSERT ON reconciliation_identity_origins
    FOR EACH ROW EXECUTE FUNCTION guard_identity_child_insert();
DROP TRIGGER IF EXISTS trg_guard_identity_alias_insert ON reconciliation_identity_aliases;
CREATE TRIGGER trg_guard_identity_alias_insert BEFORE INSERT ON reconciliation_identity_aliases
    FOR EACH ROW EXECUTE FUNCTION guard_identity_child_insert();

-- A match group's identity link must name a snapshot of the group's own run, and only a group that is AUTOMATIC with
-- the VERIFIED_IDENTITY class can carry one.
CREATE OR REPLACE FUNCTION guard_identity_link_insert() RETURNS TRIGGER AS $$
DECLARE
    s_run uuid;
    g_conf text;
    g_run uuid;
BEGIN
    SELECT run_id INTO s_run FROM reconciliation_identity_snapshots WHERE snapshot_id = NEW.snapshot_id AND tenant_id = NEW.tenant_id;
    SELECT confidence, run_id INTO g_conf, g_run FROM bank_match_groups WHERE match_group_id = NEW.match_group_id AND tenant_id = NEW.tenant_id;
    IF s_run IS NULL OR g_run IS NULL OR s_run <> NEW.run_id OR g_run <> NEW.run_id OR g_conf IS DISTINCT FROM 'VERIFIED_IDENTITY' THEN
        PERFORM bankrec_insert_guard_failed('an identity link', 'must tie a VERIFIED_IDENTITY group to its own run''s snapshot');
    END IF;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;

DROP TRIGGER IF EXISTS trg_guard_identity_link_insert ON bank_match_group_identity_links;
CREATE TRIGGER trg_guard_identity_link_insert BEFORE INSERT ON bank_match_group_identity_links
    FOR EACH ROW EXECUTE FUNCTION guard_identity_link_insert();

-- The confidence classes a match may carry.
ALTER TABLE bank_match_groups DROP CONSTRAINT IF EXISTS bank_match_groups_confidence;
ALTER TABLE bank_match_groups ADD CONSTRAINT bank_match_groups_confidence CHECK (
    confidence IS NULL OR confidence IN ('EXACT_KEY', 'EXACT_AMOUNT_DATE', 'WITHIN_TOLERANCE', 'VERIFIED_IDENTITY'));

COMMIT;
