# Runbook: BR-17a, certified evidence is protected by the database

**Service:** bank-reconciliation-svc (BNK-05)
**When:** once, when migration `000026_certified_evidence_guard` and the BR-17a build are deployed to an environment.
**Changes data:** nothing. The migration adds functions and triggers only; no row is read or rewritten.

## What it does

A statement line that belongs to the **included population of a CERTIFIED run** can no longer be changed by anyone,
the service or a raw-SQL writer:

| Refused | Allowed |
|---|---|
| UPDATE (any column) or DELETE of such a line | INSERT of a **new** line for the same day (late data) |
| Confirming or reversing a match group that holds such a line | A line the population **excluded** |
| A new group item or allocation row for such a line | Rejecting a proposal that was still PROPOSED at certification |
| A new reconciling item on a CERTIFIED run | Superseding the CERTIFIED run |
| CERTIFIED run to any status but SUPERSEDED; rewriting its certifier or population reference; deleting any run | |
| Reviving a SUPERSEDED run (it is terminal) | |

Once the run is **SUPERSEDED**, the original lines are mutable again: they belong to the successor run.

The error is SQLSTATE `23514` with constraint `certified_evidence_immutable`. The API answers **409
`certified_evidence_immutable`**. It is not an outage and a retry can't succeed.

## Before deploying

1. Nothing to pre-check: the migration validates no existing row, so it can't fail on historical data.
2. It takes a short lock on `statement_lines`, `bank_match_groups`, `bank_match_group_bank_items`,
   `statement_line_matched_journals`, `reconciling_items` and `reconciliation_runs` while the triggers are created, and
   gives up after 10 s (`lock_timeout`) rather than queueing behind a long transaction. If it times out, retry in a
   quiet window.
3. Any process that writes to a certified day or flips run statuses by hand will start failing. Search runbooks and
   scripts for direct `UPDATE statement_lines` or `UPDATE reconciliation_runs` first.

## After deploying

- Watch the 409 rate on `certified_evidence_immutable` for a day. A steady stream means a caller is still trying to
  change a certified day; each one is either a legitimate correction (use supersede) or a bug.
- Expected cost: a bulk UPDATE of N lines does one membership query. Measured on embedded Postgres 16, +12 to +13% for
  1,000 to 20,000 rows. A statement that touches no certified line pays only that query.

## Correcting a certified day

Do not edit a certified line. Supersede the run (`POST /v1/reconciliation-runs/{id}/supersede`, which today has no
period-reopen check or independent approval: BR-17h), then match and certify the successor.

## Rollback

`000026_certified_evidence_guard.down.sql` drops the triggers and functions and touches no data. Run it only if the guard
blocks a legitimate flow you can't wait to fix; the previous behaviour (a certified day can be changed silently) returns
with it. The up migration is re-runnable.

## What this does not close

| Gap | Tracked |
|---|---|
| The guard reads committed state, so a writer already in flight can still commit around a certification | BR-17c |
| INSERTs into the population and certificate tables are not guarded | BR-17d |
| A legacy certificate with no run (`CertifyStatement`) has no population to protect | BR-11d, BR-06 |
| Deciding an item that was PENDING when the run was certified | BR-17f (Accounting) |
| The runtime role holds DELETE on every table | `deployments/scripts/create-app-roles.sh` |
