-- Migration: 000026_certified_evidence_guard.up.sql
-- BR-17a: certified evidence is protected by the database, not only by the service.
--
-- The defect (reproduced against the real CertifyRun): UnmatchWithReason on a line of a
-- CERTIFIED day returned no error and the live matched count fell from 2 to 1 while the
-- certificate still said 2. Nothing below the Go code stopped group confirm/reverse, allocation
-- rows, item writes or line UPDATEs on a day whose run is certified.
--
-- The rule (ZS-CONTROL-001 / BNK-05: late data never silently mutates a certified population):
--   * a statement line that belongs to the (included) population of a CERTIFIED run cannot be
--     updated or deleted, and cannot be placed in a new match group or allocation;
--   * a NEW line for the same day stays insertable (late data), and a line that is not in the
--     population, or was excluded from it, stays mutable;
--   * the original lines become mutable again once the run is SUPERSEDED (the successor run
--     owns the day), because membership only counts for runs whose status is CERTIFIED;
--   * a CERTIFIED run only ever moves to SUPERSEDED, a SUPERSEDED run is terminal, and runs are
--     never deleted, so the guard cannot be switched off by rewriting the run's status.
--
-- Shape. The triggers are STATEMENT-level AFTER triggers over transition tables, so a bulk UPDATE
-- of N lines costs one set-based membership query rather than N row-level lookups (a row-level
-- variant measured +55% on a 5,000-row UPDATE). An exception aborts the statement and with it the
-- transaction, so "after" is as safe as "before". Violations raise check_violation (23514) with
-- the stable marker `certified_evidence_immutable`, which the service maps to HTTP 409.
--
-- What this does NOT do (tracked separately): it reads committed state, so it does not by itself
-- serialise a writer against a certification in flight (BR-17c), it does not guard INSERTs into
-- the population and certificate tables (BR-17d), and a legacy certificate with no run
-- (CertifyStatement) has no population to protect (BR-11d / BR-06).
--
-- Re-runnable: each trigger is dropped first, because a later migration's down/up test re-applies
-- every migration that mentions a table it drops and recreates (see TestMigration000015DownGuard).
--
-- No existing row is validated: the triggers only judge new writes, so applying this migration
-- cannot fail on historical data.

BEGIN;

-- CREATE/DROP TRIGGER take a SHARE ROW EXCLUSIVE lock; fail fast rather than queue behind a long transaction.
SET LOCAL lock_timeout = '10s';

CREATE OR REPLACE FUNCTION bankrec_certified_evidence_violation(p_what text) RETURNS void
LANGUAGE plpgsql AS $$
BEGIN
    RAISE EXCEPTION 'certified_evidence_immutable: % belongs to a CERTIFIED reconciliation run; supersede the run to change it', p_what
        USING ERRCODE = '23514', CONSTRAINT = 'certified_evidence_immutable';
END $$;

-- ── statement_lines: UPDATE and DELETE ─────────────────────────────────────────────────────────
CREATE OR REPLACE FUNCTION guard_certified_statement_lines() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF EXISTS (
        SELECT 1
        FROM old_rows o
        JOIN reconciliation_population_lines pl
          ON pl.statement_line_id = o.statement_line_id AND pl.tenant_id = o.tenant_id AND pl.included
        JOIN reconciliation_populations p
          ON p.population_id = pl.population_id AND p.tenant_id = pl.tenant_id
        JOIN reconciliation_runs r
          ON r.run_id = p.run_id AND r.tenant_id = p.tenant_id AND r.status = 'CERTIFIED'
    ) THEN
        PERFORM bankrec_certified_evidence_violation('a statement line');
    END IF;
    RETURN NULL;
END $$;

DROP TRIGGER IF EXISTS trg_guard_certified_statement_lines_update ON statement_lines;
CREATE TRIGGER trg_guard_certified_statement_lines_update AFTER UPDATE ON statement_lines
    REFERENCING OLD TABLE AS old_rows FOR EACH STATEMENT EXECUTE FUNCTION guard_certified_statement_lines();
DROP TRIGGER IF EXISTS trg_guard_certified_statement_lines_delete ON statement_lines;
CREATE TRIGGER trg_guard_certified_statement_lines_delete AFTER DELETE ON statement_lines
    REFERENCING OLD TABLE AS old_rows FOR EACH STATEMENT EXECUTE FUNCTION guard_certified_statement_lines();

-- ── bank_match_groups: confirm and reverse ─────────────────────────────────────────────────────
-- Only a transition into or out of CONFIRMED changes what a certificate counts; rejecting a
-- proposal that was still PROPOSED when the day was certified changes nothing and stays allowed.
CREATE OR REPLACE FUNCTION guard_certified_match_group() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF EXISTS (
        SELECT 1
        FROM bank_match_group_bank_items bi
        JOIN reconciliation_population_lines pl
          ON pl.statement_line_id = bi.statement_line_id AND pl.tenant_id = bi.tenant_id AND pl.included
        JOIN reconciliation_populations p
          ON p.population_id = pl.population_id AND p.tenant_id = pl.tenant_id
        JOIN reconciliation_runs r
          ON r.run_id = p.run_id AND r.tenant_id = p.tenant_id AND r.status = 'CERTIFIED'
        WHERE bi.match_group_id = NEW.match_group_id AND bi.tenant_id = NEW.tenant_id
    ) THEN
        PERFORM bankrec_certified_evidence_violation('a line of this match group');
    END IF;
    RETURN NEW;
END $$;

DROP TRIGGER IF EXISTS trg_guard_certified_match_group ON bank_match_groups;
CREATE TRIGGER trg_guard_certified_match_group BEFORE UPDATE OF status ON bank_match_groups
    FOR EACH ROW WHEN (OLD.status IS DISTINCT FROM NEW.status AND (NEW.status = 'CONFIRMED' OR OLD.status = 'CONFIRMED'))
    EXECUTE FUNCTION guard_certified_match_group();

-- ── bank_match_group_bank_items: a certified line cannot join a new group ──────────────────────
CREATE OR REPLACE FUNCTION guard_certified_match_group_items() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF EXISTS (
        SELECT 1
        FROM new_rows n
        JOIN reconciliation_population_lines pl
          ON pl.statement_line_id = n.statement_line_id AND pl.tenant_id = n.tenant_id AND pl.included
        JOIN reconciliation_populations p
          ON p.population_id = pl.population_id AND p.tenant_id = pl.tenant_id
        JOIN reconciliation_runs r
          ON r.run_id = p.run_id AND r.tenant_id = p.tenant_id AND r.status = 'CERTIFIED'
        WHERE n.active
    ) THEN
        PERFORM bankrec_certified_evidence_violation('a statement line');
    END IF;
    RETURN NULL;
END $$;

DROP TRIGGER IF EXISTS trg_guard_certified_match_group_items ON bank_match_group_bank_items;
CREATE TRIGGER trg_guard_certified_match_group_items AFTER INSERT ON bank_match_group_bank_items
    REFERENCING NEW TABLE AS new_rows FOR EACH STATEMENT EXECUTE FUNCTION guard_certified_match_group_items();

-- ── statement_line_matched_journals: the many-to-one allocation projection ─────────────────────
CREATE OR REPLACE FUNCTION guard_certified_allocations_insert() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF EXISTS (
        SELECT 1
        FROM new_rows n
        JOIN reconciliation_population_lines pl
          ON pl.statement_line_id = n.statement_line_id AND pl.tenant_id = n.tenant_id AND pl.included
        JOIN reconciliation_populations p
          ON p.population_id = pl.population_id AND p.tenant_id = pl.tenant_id
        JOIN reconciliation_runs r
          ON r.run_id = p.run_id AND r.tenant_id = p.tenant_id AND r.status = 'CERTIFIED'
    ) THEN
        PERFORM bankrec_certified_evidence_violation('a matched-journal allocation');
    END IF;
    RETURN NULL;
END $$;

CREATE OR REPLACE FUNCTION guard_certified_allocations_delete() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF EXISTS (
        SELECT 1
        FROM old_rows o
        JOIN reconciliation_population_lines pl
          ON pl.statement_line_id = o.statement_line_id AND pl.tenant_id = o.tenant_id AND pl.included
        JOIN reconciliation_populations p
          ON p.population_id = pl.population_id AND p.tenant_id = pl.tenant_id
        JOIN reconciliation_runs r
          ON r.run_id = p.run_id AND r.tenant_id = p.tenant_id AND r.status = 'CERTIFIED'
    ) THEN
        PERFORM bankrec_certified_evidence_violation('a matched-journal allocation');
    END IF;
    RETURN NULL;
END $$;

DROP TRIGGER IF EXISTS trg_guard_certified_allocations_insert ON statement_line_matched_journals;
CREATE TRIGGER trg_guard_certified_allocations_insert AFTER INSERT ON statement_line_matched_journals
    REFERENCING NEW TABLE AS new_rows FOR EACH STATEMENT EXECUTE FUNCTION guard_certified_allocations_insert();
DROP TRIGGER IF EXISTS trg_guard_certified_allocations_delete ON statement_line_matched_journals;
CREATE TRIGGER trg_guard_certified_allocations_delete AFTER DELETE ON statement_line_matched_journals
    REFERENCING OLD TABLE AS old_rows FOR EACH STATEMENT EXECUTE FUNCTION guard_certified_allocations_delete();

-- ── reconciling_items: no new item on a certified run ──────────────────────────────────────────
-- Declaring a timing item adds a fact the certificate never saw. (Deciding an item that was
-- already PENDING when the run was certified is a policy question, BR-17f, and is not changed here.)
CREATE OR REPLACE FUNCTION guard_certified_reconciling_item_insert() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF EXISTS (
        SELECT 1 FROM new_rows n
        JOIN reconciliation_runs r ON r.run_id = n.run_id AND r.tenant_id = n.tenant_id AND r.status = 'CERTIFIED'
    ) THEN
        PERFORM bankrec_certified_evidence_violation('a reconciling item');
    END IF;
    RETURN NULL;
END $$;

DROP TRIGGER IF EXISTS trg_guard_certified_reconciling_item_insert ON reconciling_items;
CREATE TRIGGER trg_guard_certified_reconciling_item_insert AFTER INSERT ON reconciling_items
    REFERENCING NEW TABLE AS new_rows FOR EACH STATEMENT EXECUTE FUNCTION guard_certified_reconciling_item_insert();

-- ── reconciliation_runs: the membership test hangs on status, so status is guarded ─────────────
CREATE OR REPLACE FUNCTION guard_reconciliation_run_lifecycle() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'reconciliation_runs are never deleted; supersede or fail the run';
    END IF;
    IF OLD.status = 'CERTIFIED' THEN
        IF NEW.status NOT IN ('CERTIFIED', 'SUPERSEDED') THEN
            PERFORM bankrec_certified_evidence_violation('a certified run (status ' || OLD.status || ' -> ' || NEW.status || ')');
        END IF;
        IF NEW.status = 'CERTIFIED' AND (NEW.certified_by_principal_id, NEW.certified_at, NEW.population_id, NEW.population_version)
               IS DISTINCT FROM (OLD.certified_by_principal_id, OLD.certified_at, OLD.population_id, OLD.population_version) THEN
            PERFORM bankrec_certified_evidence_violation('a certified run''s certification and population reference');
        END IF;
    ELSIF OLD.status = 'SUPERSEDED' AND NEW.status <> 'SUPERSEDED' THEN
        RAISE EXCEPTION 'a SUPERSEDED reconciliation run is terminal' USING ERRCODE = '23514', CONSTRAINT = 'certified_evidence_immutable';
    END IF;
    RETURN NEW;
END $$;

DROP TRIGGER IF EXISTS trg_guard_reconciliation_run_lifecycle ON reconciliation_runs;
CREATE TRIGGER trg_guard_reconciliation_run_lifecycle BEFORE UPDATE OR DELETE ON reconciliation_runs
    FOR EACH ROW EXECUTE FUNCTION guard_reconciliation_run_lifecycle();

COMMIT;
