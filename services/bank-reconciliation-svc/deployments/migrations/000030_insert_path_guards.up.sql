-- Migration: 000030_insert_path_guards.up.sql
-- BR-17d: the tables that freeze and certify a reconciliation accept an INSERT only from a transaction that holds
-- the exclusive account and account-day locks (BR-17c) and only while the run is in the right state.
--
-- The gap. reconciliation_populations, reconciliation_population_lines, reconciliation_book_population_lines and
-- reconciliation_certificates already reject UPDATE and DELETE, but accepted an INSERT from any path: a raw writer,
-- or a future service bug, could add a population or a certificate to a run that was not being frozen or certified
-- (or while other writers were free to change what it reads), and nothing below the Go code would notice.
--
-- The rule, per table:
--   reconciliation_populations                run is DRAFT, locks held
--   reconciliation_population_lines           run of the population is DRAFT, locks held
--   reconciliation_book_population_lines      run of the population is DRAFT, locks held
--   reconciliation_certificates               run is RUNNING, EXCEPTIONS_OPEN, READY_FOR_CERTIFICATION or REPERFORMED
--                                             (the states CertifyRun accepts), locks held
-- "Locks held" means this session holds BOTH advisory locks EXCLUSIVE (bankrec_holds_lock, migration 000029, which
-- reads pg_locks for this backend only), for the row's own tenant, bank account and statement date.
--
-- Deviation from the tracker row: it says "run RUNNING for certificate insert"; CertifyRun certifies from any of
-- the four states above, so a RUNNING-only rule would refuse real certifications.
--
-- A legacy certificate (run_id NULL, written by CertifyStatement, which has no population and takes no locks) is
-- exempt, as it is from every other run-based check; BR-06 retires that path.
--
-- A certificate must also have its manifest (a deferred check): that part of BR-17d is added by BR-17e's
-- migration, which creates the manifest table.
--
-- The population-line guards are STATEMENT-level AFTER triggers over transition tables: a 50,000-line freeze pays
-- one membership query, not 50,000. All raise check_violation (23514) with the stable marker
-- `evidence_insert_guard`.
--
-- Trigger names do not matter here (nothing else fires on these inserts that reads what the lock protects).
-- Re-runnable: each trigger is dropped first. No existing row is validated.

BEGIN;

SET LOCAL lock_timeout = '10s';

CREATE OR REPLACE FUNCTION bankrec_insert_guard_failed(p_what text, p_why text) RETURNS void
LANGUAGE plpgsql AS $$
BEGIN
    RAISE EXCEPTION 'evidence_insert_guard: % %', p_what, p_why
        USING ERRCODE = '23514', CONSTRAINT = 'evidence_insert_guard';
END $$;

CREATE OR REPLACE FUNCTION bankrec_holds_account_day_exclusive(p_tenant uuid, p_acct uuid, p_date date) RETURNS boolean
LANGUAGE sql STABLE AS $$
    SELECT bankrec_holds_lock(bankrec_account_key(p_tenant, p_acct), true)
       AND bankrec_holds_lock(bankrec_account_day_key(p_tenant, p_acct, p_date), true)
$$;

-- ── reconciliation_populations ──────────────────────────────────────────────────────────────────────
CREATE OR REPLACE FUNCTION guard_population_insert() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE
    run_status VARCHAR(32);
BEGIN
    SELECT status INTO run_status FROM reconciliation_runs WHERE run_id = NEW.run_id AND tenant_id = NEW.tenant_id;
    IF run_status IS DISTINCT FROM 'DRAFT' THEN
        PERFORM bankrec_insert_guard_failed('a population', format('can only be frozen into a DRAFT run (the run is %s)', COALESCE(run_status, 'missing')));
    END IF;
    IF NOT bankrec_holds_account_day_exclusive(NEW.tenant_id, NEW.bank_account_id, NEW.statement_date) THEN
        PERFORM bankrec_insert_guard_failed('a population', 'can only be frozen while holding the exclusive account and account-day locks');
    END IF;
    RETURN NEW;
END $$;

DROP TRIGGER IF EXISTS trg_guard_population_insert ON reconciliation_populations;
CREATE TRIGGER trg_guard_population_insert BEFORE INSERT ON reconciliation_populations
    FOR EACH ROW EXECUTE FUNCTION guard_population_insert();

-- ── reconciliation_population_lines and reconciliation_book_population_lines ────────────────────────
-- One body for both: the transition table is always called new_rows and always has population_id, tenant_id.
CREATE OR REPLACE FUNCTION guard_population_lines_insert() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE
    r RECORD;
BEGIN
    FOR r IN
        SELECT DISTINCT p.tenant_id, p.bank_account_id, p.statement_date, ru.status AS run_status
        FROM new_rows n
        JOIN reconciliation_populations p ON p.population_id = n.population_id AND p.tenant_id = n.tenant_id
        JOIN reconciliation_runs ru ON ru.run_id = p.run_id AND ru.tenant_id = p.tenant_id
    LOOP
        IF r.run_status <> 'DRAFT' THEN
            PERFORM bankrec_insert_guard_failed(TG_TABLE_NAME, format('rows can only be written while the run is DRAFT (the run is %s)', r.run_status));
        END IF;
        IF NOT bankrec_holds_account_day_exclusive(r.tenant_id, r.bank_account_id, r.statement_date) THEN
            PERFORM bankrec_insert_guard_failed(TG_TABLE_NAME, 'rows can only be written while holding the exclusive account and account-day locks');
        END IF;
    END LOOP;
    RETURN NULL;
END $$;

DROP TRIGGER IF EXISTS trg_guard_population_lines_insert ON reconciliation_population_lines;
CREATE TRIGGER trg_guard_population_lines_insert AFTER INSERT ON reconciliation_population_lines
    REFERENCING NEW TABLE AS new_rows FOR EACH STATEMENT EXECUTE FUNCTION guard_population_lines_insert();
DROP TRIGGER IF EXISTS trg_guard_book_population_lines_insert ON reconciliation_book_population_lines;
CREATE TRIGGER trg_guard_book_population_lines_insert AFTER INSERT ON reconciliation_book_population_lines
    REFERENCING NEW TABLE AS new_rows FOR EACH STATEMENT EXECUTE FUNCTION guard_population_lines_insert();

-- ── reconciliation_certificates ─────────────────────────────────────────────────────────────────────
CREATE OR REPLACE FUNCTION guard_certificate_insert() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE
    run_status VARCHAR(32);
BEGIN
    IF NEW.run_id IS NULL THEN
        RETURN NEW; -- a legacy certificate (CertifyStatement): no run, no population, no locks
    END IF;
    SELECT status INTO run_status FROM reconciliation_runs WHERE run_id = NEW.run_id AND tenant_id = NEW.tenant_id;
    IF run_status IS NULL OR run_status NOT IN ('RUNNING', 'EXCEPTIONS_OPEN', 'READY_FOR_CERTIFICATION', 'REPERFORMED') THEN
        PERFORM bankrec_insert_guard_failed('a certificate', format('can only be written for a run that is being certified (the run is %s)', COALESCE(run_status, 'missing')));
    END IF;
    IF NOT bankrec_holds_account_day_exclusive(NEW.tenant_id, NEW.bank_account_id, NEW.statement_date) THEN
        PERFORM bankrec_insert_guard_failed('a certificate', 'can only be written while holding the exclusive account and account-day locks');
    END IF;
    RETURN NEW;
END $$;

DROP TRIGGER IF EXISTS trg_guard_certificate_insert ON reconciliation_certificates;
CREATE TRIGGER trg_guard_certificate_insert BEFORE INSERT ON reconciliation_certificates
    FOR EACH ROW EXECUTE FUNCTION guard_certificate_insert();

COMMIT;
