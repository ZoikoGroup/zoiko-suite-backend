# Runbook: BR-17g, stale automatic proposals, frozen run policy, preparer set

**Service:** bank-reconciliation-svc (BNK-05)
**When:** once, when migration `000028_stale_proposals_and_policy_freeze` and the BR-17g build are deployed.
**Changes data:** none. The migration adds two triggers and rewrites no row.

## What changed

1. **A stale automatic proposal can't be confirmed.** The matching engine proposes an AUTOMATIC match group for one
   run. If that run is later superseded (or fails, or is certified), its proposals stay PROPOSED. Confirming one
   now answers **409 `stale_proposal`** from both `POST /v1/match-groups/{id}/confirm` and
   `POST /v1/statement-lines/{id}/confirm-match`, and nothing is written (the line is not half-matched).
   **Rejecting stays allowed**, which is the way to clear it; the current run proposes again.
   A proposal can be confirmed only while its run is RUNNING, EXCEPTIONS_OPEN, READY_FOR_CERTIFICATION or
   REPERFORMED (the same rule that already limits where an automatic match can be recorded). Manual and legacy
   groups have no run and are untouched.
2. **A run's policy is frozen once it leaves DRAFT.** The policy id and version and the thresholds copied onto the
   run (`max_unmatched_count`, `max_unmatched_pct`, `max_unresolved_amount`, `policy_currency`) can no longer be
   changed by any writer after the run has started. `POST .../bind-policy` on such a run answers 409
   `run_invalid_transition`, as before. Writing the same values, or other columns, is not a change.
3. **Certification's preparer set follows an automatic match to the runs that hold its lines.** Before, the people
   and engine identity behind an automatic match counted as preparers only of the run that proposed it. After a
   supersede, the successor's population holds the same lines, but a rejected or reversed proposal of the old run
   (and the engine identity recorded on it, if rotated since) was outside the successor's set. Reproduced: with
   the old query the preparer of such a proposal could certify the successor. Now every proposer, executor and
   checker of an automatic group that proposed on this run **or touches a line of this run's population**, in any
   state, is excluded from certifying it.

## Before deploying

Stale proposals that already exist can no longer be confirmed. List them (read-only) and reject them, so reviewers
aren't surprised by a 409:

```sql
SELECT g.match_group_id, g.run_id, r.status AS run_status, g.proposed_at
FROM bank_match_groups g
JOIN reconciliation_runs r ON r.run_id = g.run_id AND r.tenant_id = g.tenant_id
WHERE g.method = 'AUTOMATIC' AND g.status = 'PROPOSED'
  AND (r.status IN ('DRAFT', 'CERTIFIED', 'SUPERSEDED', 'FAILED') OR r.superseded_by_run_id IS NOT NULL)
ORDER BY g.proposed_at;
```

Reject each through the API (`POST /v1/match-groups/{id}/reject` with a reason); never edit the table.

## After deploying

- `stale_proposal` 409s are expected for a short while and then should stop. A steady stream means a client keeps
  showing proposals of a retired run: it should refresh from the current run.
- A certifier newly refused with 409 `self_certification_forbidden` on a successor run is one who prepared an
  automatic match of the superseded run's lines. That is the rule, not a fault; another certifier certifies.

## How the race is closed

The confirm locks the run row `FOR SHARE` before judging it. A supersede holds it `FOR UPDATE`, so a confirm racing
a supersede either commits first or waits and finds the run retired. Confirms take a shared lock, so they never
delay each other. The database trigger `guard_stale_automatic_confirm` is the backstop for any other writer (it
reads committed state, so it does not by itself serialise against a supersede in flight; that is BR-17c).
**Known cost:** a certification (`FOR UPDATE` on the run) waits for confirms in flight, and a continuous stream of
overlapping confirms could keep it waiting. A confirm is one checker's action and holds the lock for milliseconds,
so this isn't expected; if it is ever seen, BR-17c's account-day lock replaces this one.

## Rollback

`000028_stale_proposals_and_policy_freeze.down.sql` drops the two triggers and functions and touches no data.
The service keeps refusing stale confirms by itself (the Go guard does not depend on the trigger); only the raw-SQL
backstop and the policy freeze go away. The preparer-set change is in the service, not the migration.

## What this does not do

| Gap | Tracked |
|---|---|
| The trigger reads committed state, so a raw-SQL confirm racing a supersede is not serialised | BR-17c |
| A proposal made under a run that is still live but whose rules were since superseded by a newer approved version is not stale; the run's pin is sealed for the run's life | by design (ZS-CONTROL-001 invariant 4) |
