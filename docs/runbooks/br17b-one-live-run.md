# Runbook: BR-17b, one live run per account-day

**Service:** bank-reconciliation-svc (BNK-05)
**When:** once, when migration `000027_one_live_run_per_account_day` and the BR-17b build are deployed to an
environment. **Run the read-only pre-flight below first.**
**Changes data:** the migration changes none. It stops, naming the offenders, if the data already breaks the rule.

## What it does

A run is **live** unless it is `SUPERSEDED` or `FAILED`. The database now allows at most one live run per tenant, bank
account and statement date (a partial unique index, `uq_reconciliation_runs_live`).

- `POST /v1/reconciliation-runs` on a day that already has a live run, **including a CERTIFIED one**, answers 409
  `run_already_exists`. The detail names the run and its status. Before, a CERTIFIED run was ignored and a second run
  was started beside it. A retry with the same correlation id still returns the original run (200).
- Two concurrent starts for one day make exactly one run. The loser is retried once inside the service, so an
  idempotent retry gets the winner's run back and a genuine duplicate gets the 409.
- `POST /v1/reconciliation-runs/{id}/reperform` (supersede) now locks the old run, **retires it first**, then creates
  the successor, then links them, all in one transaction. Two concurrent supersedes of one run make one successor; the
  other caller gets 409 `run_superseded`. Retrying with the same `X-Correlation-ID` returns the same successor and
  writes no second event. A `FAILED` run answers 409 `run_invalid_transition` (nothing to supersede; start a new run).
- A day is corrected by superseding its run. Correcting a certified day by starting another run no longer works.

## Before deploying: the read-only pre-flight

Index creation fails if any account-day already has two live runs, so the migration checks first and stops with a
message. Run this yourself beforehand (read-only; as the migration role, which sees every tenant):

```sql
SELECT tenant_id, bank_account_id, statement_date, count(*) AS live_runs,
       array_agg(run_id || ' ' || status ORDER BY created_at) AS runs
FROM reconciliation_runs
WHERE status NOT IN ('SUPERSEDED', 'FAILED')
GROUP BY tenant_id, bank_account_id, statement_date
HAVING count(*) > 1
ORDER BY statement_date DESC;
```

No rows: deploy. Rows: each is a day that has, for example, a CERTIFIED run and a later run started beside it. A person
decides which run is authoritative, then retires the rest. Never delete a run.

| Extra run | Retire it by |
|---|---|
| Never certified (DRAFT, RUNNING, EXCEPTIONS_OPEN, REPERFORMED, READY_FOR_CERTIFICATION) | `UPDATE reconciliation_runs SET status = 'FAILED' WHERE run_id = '<id>'` |
| CERTIFIED | Only after Finance Controls review: `UPDATE reconciliation_runs SET status = 'SUPERSEDED', superseded_by_run_id = '<authoritative run>' WHERE run_id = '<id>'` (BR-17a allows CERTIFIED to SUPERSEDED only) |

Re-run the query until it returns no rows, then deploy.

## The migration

Transactional, with a 10 s `lock_timeout`. Building the unique index takes a SHARE lock on `reconciliation_runs`
(writes wait, reads don't) while it scans the table, which is small. It can't use `CONCURRENTLY` because golang-migrate
runs each file in a transaction. If it times out, retry in a quiet window. It is re-runnable.

## After deploying

- Watch 409 `run_already_exists`. A steady stream means a caller is starting runs on days that already have one.
- A `run_already_exists` whose detail says CERTIFIED is a caller trying to redo a certified day: it should supersede.

## Rollback

`000027_one_live_run_per_account_day.down.sql` drops the index and touches no data. A second live run for an
account-day is possible again. The service code stays correct without the index (it checks first), but concurrent
starts are no longer serialised by the database.

## What this does not do

| Gap | Tracked |
|---|---|
| Supersede is allowed from any live status, not only CERTIFIED, to keep the in-flight "restart this run" path working. Restricting it, and the approval, period check and audit record it needs | BR-17h |
| Supersede and certification are not yet serialised against writers in flight | BR-17c |
