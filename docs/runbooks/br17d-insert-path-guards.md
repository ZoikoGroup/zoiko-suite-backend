# Runbook: BR-17d, INSERT-path guards on populations and certificates

**Service:** bank-reconciliation-svc (BNK-05)
**When:** once, when migration `000030_insert_path_guards` and the BR-17d build are deployed. Needs BR-17c (`000029`).
**Changes data:** none. The migration adds triggers and functions only.

## What changed

`reconciliation_populations`, `reconciliation_population_lines`, `reconciliation_book_population_lines` and
`reconciliation_certificates` already refused UPDATE and DELETE. They now also refuse an INSERT unless the
inserting transaction holds the **exclusive account and account-day advisory locks** for the row's tenant, bank
account and date (BR-17c), and the run is in the right state:

| Table | Run state required |
|---|---|
| `reconciliation_populations`, `..._population_lines`, `..._book_population_lines` | DRAFT |
| `reconciliation_certificates` | RUNNING, EXCEPTIONS_OPEN, READY_FOR_CERTIFICATION or REPERFORMED (what `CertifyRun` accepts) |

A refusal is SQLSTATE 23514 with constraint `evidence_insert_guard`. The service never triggers it (`FreezePopulation`
and `CertifyRun` take the locks first and run in those states); it means a raw writer or a bug. It surfaces as
`domain.ErrEvidenceInsertGuard` and, in the HTTP layer, as an unexpected store error (503 `store_unavailable`, logged
at error level): retrying cannot help, so investigate rather than retry.

A **legacy certificate** (`run_id` NULL, written by `CertifyStatement`, which has no population and takes no locks)
is exempt, as it is from every run-based check. BR-06 retires that path.

## Before deploying

Nothing to check on data (no existing row is validated). Check **who writes these tables**: anything other than
bank-reconciliation-svc that inserts populations, population lines or certificates (a data-fix script, a migration
tool) will now be refused unless it takes the locks and respects the run state. To do a legitimate manual repair,
take the locks in the same transaction first:

```sql
BEGIN;
SELECT pg_advisory_xact_lock(bankrec_account_key('<tenant>', '<account>')),
       pg_advisory_xact_lock(bankrec_account_day_key('<tenant>', '<account>', '<date>'));
-- ... the INSERT, against a run in the required state ...
COMMIT;
```

## After deploying

Watch for `evidence_insert_guard` in the store error logs. Any occurrence is a bug or an unapproved writer.

## Rollback

`000030_insert_path_guards.down.sql` drops the triggers and functions and touches no data; INSERTs are accepted from
any path again. It must run before `000029`'s down (it uses `bankrec_holds_lock`).

## Deviations and limits

| Item | Note |
|---|---|
| Tracker says "run RUNNING for certificate insert" | `CertifyRun` certifies from four states; a RUNNING-only rule would refuse real certifications, so all four are allowed |
| "A certificate insert requires its manifest (deferred check)" | Added by BR-17e's migration (`000031`), which creates the manifest table; done |
| Cost | A 5,000-line population insert measured 184 ms with the guard against 160 ms without (one membership query per statement, not per row) |
| The guard proves the session holds the locks, not that the holder is the service | by design; the lock is what serialises |
