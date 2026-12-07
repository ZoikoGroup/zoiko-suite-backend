-- Migration: 000027_one_live_run_per_account_day.up.sql
--
-- BR-17b: at most one LIVE reconciliation run per account and statement date, enforced by the database.
--
-- The defect: StartRun looked for an existing run that was not CERTIFIED, FAILED or SUPERSEDED, so it
-- ignored a CERTIFIED run and started a second one for a day that already had a certificate; SupersedeRun
-- inserted the successor before retiring the old run, so for a moment (and, if a connection died between
-- the two statements, for good) a day had two live runs. Two concurrent StartRun calls could both pass the
-- application's check and both insert.
--
-- A run is live unless it is SUPERSEDED or FAILED. A partial unique index makes a second live run for the
-- same account-day impossible, whoever writes it. It is the serialisation point for concurrent StartRun
-- calls (the loser gets a unique violation, which the service maps to 409 run_already_exists) and for
-- StartRun racing SupersedeRun.
--
-- Pre-flight. CREATE UNIQUE INDEX fails if the data already holds a duplicate, and a bare "could not
-- create unique index" tells an operator nothing. This migration counts the duplicates first, names some,
-- and stops with instructions. It changes no data: resolving a duplicate (superseding or failing the extra
-- run) is a decision about which run is right, so it is made by a person (runbook br17b-one-live-run.md).
--
-- The build takes a SHARE lock on reconciliation_runs (writes wait, reads don't) for as long as it scans
-- the table; the runs table is small. CONCURRENTLY is not used because golang-migrate runs each file in a
-- transaction and CONCURRENTLY can't. lock_timeout makes the migration fail fast instead of queueing
-- behind a long transaction.

BEGIN;

SET LOCAL lock_timeout = '10s';

DO $$
DECLARE
    dup_count  bigint;
    dup_sample text;
BEGIN
    SELECT count(*) INTO dup_count FROM (
        SELECT 1 FROM reconciliation_runs
        WHERE status NOT IN ('SUPERSEDED', 'FAILED')
        GROUP BY tenant_id, bank_account_id, statement_date
        HAVING count(*) > 1
    ) d;
    IF dup_count > 0 THEN
        SELECT string_agg(format('tenant %s account %s date %s (%s live runs)', tenant_id, bank_account_id, statement_date, n), '; ')
          INTO dup_sample
          FROM (
              SELECT tenant_id, bank_account_id, statement_date, count(*) AS n
              FROM reconciliation_runs
              WHERE status NOT IN ('SUPERSEDED', 'FAILED')
              GROUP BY tenant_id, bank_account_id, statement_date
              HAVING count(*) > 1
              ORDER BY statement_date DESC
              LIMIT 10
          ) s;
        RAISE EXCEPTION 'cannot enforce one live reconciliation run per account-day: % account-day(s) already have more than one (first 10: %). Resolve them first: docs/runbooks/br17b-one-live-run.md', dup_count, dup_sample;
    END IF;
END $$;

CREATE UNIQUE INDEX IF NOT EXISTS uq_reconciliation_runs_live
    ON reconciliation_runs (tenant_id, bank_account_id, statement_date)
    WHERE status NOT IN ('SUPERSEDED', 'FAILED');

COMMIT;
