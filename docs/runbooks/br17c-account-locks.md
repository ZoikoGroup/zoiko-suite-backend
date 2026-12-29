# Runbook: BR-17c, writers are serialised with certification

**Service:** bank-reconciliation-svc (BNK-05)
**When:** once, when migration `000029_account_locks` and the BR-17c build are deployed.
**Changes data:** none. The migration adds functions and triggers only.

## What changed

Two transaction-scoped advisory locks per bank account, always taken account first, then account-day:

| Operation | Lock |
|---|---|
| `StartRun`, `FreezePopulation`, `CertifyRun`, `SupersedeRun` | both, **exclusive**, waits up to 5 s |
| Reconciling item declare, approve, reject | both, **shared**, waits up to 5 s |
| Any write to `statement_lines` (match, unmatch, confirm, reverse, ingest, anything) | account-day, shared, **try only** (database trigger) |
| Any write to `reconciling_items` | account, shared, **try only** (database trigger) |

A certification therefore reads one consistent view: every writer has either committed (and is read) or is refused.

- A writer that arrives while a certification, freeze, start or supersede holds the locks is refused **at once**
  with **503 `reconciliation_busy`** and `Retry-After: 1`. Nothing is written. Retrying shortly succeeds.
- A certification that arrives while a writer is mid-transaction **waits** for it (up to 5 s), then reads its
  committed result. If the wait runs out it answers the same 503.
- Different accounts never wait for each other. Different days of one account don't either, except that a
  certification (which reads items carried from earlier days) blocks item writers of the whole account for its
  duration, which is milliseconds.
- The lock triggers are named `trg_acct_lock_*` **on purpose**: PostgreSQL fires triggers in name order, and they
  must fire before BR-17a's `trg_guard_*`, or a writer can pass the certified-state check just before a
  certification commits and win the lock just after (found by the soak test, 1 trial in 40). Do not rename them.

## Before deploying

Nothing to check on data. Check the **clients**: anything that writes matches, items or lines must treat 503 with
`Retry-After` as retryable (the console and the matching engine's callers). A client that treats 503 as fatal
would surface errors during a certification, which lasts milliseconds.

## After deploying

- `reconciliation_busy` 503s should be rare and short-lived. A steady stream means something holds the locks
  for long. Find the holder:

```sql
SELECT a.pid, a.state, now() - a.xact_start AS open_for, l.mode, left(a.query, 80) AS query
FROM pg_locks l JOIN pg_stat_activity a ON a.pid = l.pid
WHERE l.locktype = 'advisory' AND l.granted
ORDER BY a.xact_start;
```

- A long-open transaction holding `ExclusiveLock` is a stuck freeze or certification. Locks are transaction-scoped:
  they vanish when the transaction ends, so ending the session (not the service) releases them. There is no
  lock table to clean up.
- Connection poolers are fine: the locks are released at commit or rollback, so transaction pooling works.

## Rollback

`000029_account_locks.down.sql` drops the triggers and functions and touches no data. The service still takes
its own locks (it calls only built-in advisory-lock functions, not the SQL key functions), so run-level
operations stay serialised with each other; only the writers that rely on the triggers stop being refused
during a certification, which is the old behaviour.

## Limits (tracked, not hidden)

| Limit | Tracked |
|---|---|
| READ COMMITTED is required: the service refuses to take the locks in another isolation level. The check has no integration test (the service always opens READ COMMITTED), only the code | this row |
| `FreezePopulation` of a very large day holds the exclusive locks for its whole transaction; writers of that day get 503 until it commits. If freezes grow past the 5 s wait, raise it (`WithAccountLockWait`) or chunk the freeze | BR-17d review |
| The lock-held assertion on population and certificate inserts, and the manifest | BR-17d, BR-17e |
| `BindPolicy`, `AdvanceRunStatus` and automatic matching take no advisory lock themselves; automatic matching and confirms are covered by the line trigger | by design |
