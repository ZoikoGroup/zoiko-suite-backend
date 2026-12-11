# Runbook: BR-13 (part), the durable Idempotency-Key

**Service:** bank-reconciliation-svc (BNK-05)
**When:** once, when migration `000033_command_idempotency` and this build are deployed.
**Behaviour change for callers:** a missing `Idempotency-Key` on the commands below is now a 400.

## Why

ZS-API-001 §9 and §9.1: "Same key + same semantic request replays original result/operation; changed request returns
409"; storage key "tenant_id + principal/client_id + normalized_route_template + idempotency_key -> request_hash +
result_reference + status + timestamps"; "A network timeout after commit is safe to retry using the same key".
ZS-SVC-E-001 §4: "Duplicate calls return the original stable attempt/result rather than create a second effect".
ZS-CONTROL-001 §25: mandatory for run creation, execution, reperformance and certification. Before this the service
required the header (the envelope does, in the default `write-strict` mode) and then ignored it.

## The key is not the correlation id

`X-Correlation-ID` names a business flow and is shared by many commands. `Idempotency-Key` identifies one command
attempt and is chosen by the client: an opaque token (a UUID or ULID), never built from invoice numbers, tax ids or
other business data. 1 to 255 characters of letters, digits and `. _ : ~ = + / @ -`.

## What it does

Commands covered: start run; declare reconciling item; propose match group; run freeze, certify, reperform,
bind-policy; group confirm, reject, reverse; item approve, reject.

| Situation | Answer |
|---|---|
| No `Idempotency-Key` | 400 `idempotency_key_required` |
| Malformed key | 400 `invalid_idempotency_key` |
| New key | runs once; the claim and the result are committed in the command's own transaction |
| Same key, same request, again (a retry, even after a timeout or crash) | the original status and body, with `Idempotent-Replayed: true`; the command does not run again |
| Same key, different request | 409 `idempotency_key_reuse_conflict` |
| Same key, other principal, other route, other tenant | a different command (the scope is tenant + principal + route template + key) |
| The command was refused or rolled back (412, 428, 503 busy, a business refusal) | nothing is stored; the key is unconsumed and the retry runs |
| Two concurrent first attempts | the database serialises them on the key: one runs, the other waits and replays its result |
| The first attempt crashed before committing | nothing was stored, so the retry runs; there is no "in flight" state to expire |

The request fingerprint is the SHA-256 of the method, route template, path ids and the canonical JSON of the body
(sorted keys, no whitespace, numbers normalised so `5000` and `5000.00` are one request). It leaves out the
correlation id, timestamps and `If-Match`.

## Commands covered

Start run, declare item, propose group, freeze, certify, reperform, bind-policy, group confirm/reject/reverse, item approve/reject (000033); statement-line ingest, match, exception, unmatch, propose-match, confirm-match, reject-match (the stored result is the line as committed, re-read in the same transaction), reconciliation policy, evidence-conflict raise and resolve, matching-rule-set create, version create and approve (this pass).

## Auto-match batches

`POST .../auto-match` requires an `Idempotency-Key` and treats the batch as one logical operation made of many
transactions (each candidate calls the ledger or banking connector before it writes, so one database transaction cannot
hold the batch):

- Each candidate is its own idempotent command under a key derived from the batch key, the line and the candidate's
  content, so it is atomic with its own stored result. A retried or resumed batch replays what it applied
  (`replayed: true`) and decides only what is left; nothing is allocated twice.
- A candidate that could not be decided because a dependency was down is `retryable`, and the response is `incomplete`;
  it is NOT stored as the key's result, so the same key finishes it. A business refusal (the ledger says no, the line is
  not UNMATCHED in the population) is final and is part of the stored summary.
- When nothing is left undecided, the summary is stored once under the batch key (the claim and its result in one
  transaction); a later identical request gets it back with `Idempotent-Replayed: true`, a different request under the
  key gets 409. `operation_id` (SHA-256 of tenant, principal, route and key) is the same on every attempt.
- Two different batches naming the same line are not serialised by a lock: the database's exclusivity (the line's
  status and the counterpart's active-claim index) lets exactly one win; the other's candidate is a business refusal.

## Authorization on replay (CTO directive D7, migration `000040`)

Each keyed command stores the authorization checks it passed (`command_idempotency.authz_checks`, legal entity and action). A
replay repeats them before returning the stored result: 403 `authorization_denied` if the principal no longer holds the permission,
503 `authorization_service_unavailable` if authorization-svc cannot answer; the stored body is never sent in either case. Claims
written before the migration have no checks (NULL) and replay as before. Expect 403s on retries from principals whose roles were
removed: that is the control working.

## Archive and legal hold (CTO directive D7, migration `000042`)

Policy is "no purge now": the service never deletes a claim. The archive exists so a purge can later be approved safely.
- `ArchiveCompletedCommands(tenant, olderThan, limit)` copies completed claims (at least 30 days old, no active hold, not in
  flight) to `command_idempotency_archive` with a result digest. It copies; the hot row stays.
- Before any hot deletion is ever approved: `VerifyCommandArchive` must return no differences, and a restore must have been
  rehearsed (not done yet).
- `PlaceLegalHold` / `ReleaseLegalHold` stop archival (and, by policy, purge) for a tenant or a route. Holds are evidence, never deleted.
- `BANKREC_IDEMPOTENCY_ARCHIVE_LOOKUP=true` makes an old-key retry consult the archive when the hot row is missing (replay, 409
  conflict, or 409 `idempotency_result_expired`). Leave it off until a purge exists.
- `IdempotencyStats` gives claim counts, archive lag (`OldestUnarchived`), unfinished claims (must be zero) and storage; not yet exported
  as metrics.
Nobody calls these on a schedule yet; the Retention owner sets the hot interval, hold authority and jurisdiction schedules.

### Scheduled archiving, holds over HTTP, verification and figures (2026-12-11, B67, access-control `000070`)

All default off; none deletes anything.

- **Scheduled archiver.** `BANKREC_IDEMPOTENCY_ARCHIVE_TENANTS=<uuid>,<uuid>` starts it for exactly those tenants (the table is
  row-level secured, so the service cannot discover tenants, and archiving a tenant nobody named would be a guess; a value that is
  not a UUID stops startup). `BANKREC_IDEMPOTENCY_ARCHIVE_INTERVAL` (default `24h`), `BANKREC_IDEMPOTENCY_ARCHIVE_AGE` (default
  `720h`; clamped UP to the 30-day minimum, never below) and `BANKREC_IDEMPOTENCY_ARCHIVE_BATCH` (default `1000`). Each pass per
  tenant: archive in batches until a short one, verify the archive against the hot claims, read the figures, log one line
  (`archived`, `hot`, `archived_total`, `unfinished`, `holds`, `hot_bytes`, `archive_bytes`, `oldest_unarchived`). A failure for one tenant never stops
  another's. **Alert on the log lines "idempotency archive DIFFERS from the hot claims" (no purge may ever be approved while that
  stands) and "pass failed", and on `unfinished` above zero.**
- **Administration routes** (`BANKREC_IDEMPOTENCY_ADMIN=true`, permission `BANKREC_IDEMPOTENCY_ADMIN` on the named legal entity,
  registered by access-control `000070`, no role created): `POST /v1/idempotency-admin/legal-holds {legal_entity_id, route_template?, reason}`
  (201 `hold_id`; reason required), `POST .../legal-holds/{hold_id}/release {legal_entity_id}` (404 for an unknown, other tenant's or already
  released hold), `GET .../stats?legal_entity_id=` (counts, archive lag, unfinished claims, holds, bytes), `GET .../archive-verification?legal_entity_id=&limit=`
  (`clean`, and the keys that differ). With the flag off they answer 404.
- Still not built: a purge (none is approved), a restore rehearsal beyond the digest verification, payload minimisation or encryption,
  jurisdiction schedules and the hot interval (the Retention owner's and Legal/Privacy's), metrics export (the figures are logged and
  served by the stats route; the service has no metrics infrastructure).

## With expected-version (If-Match)

Idempotency is evaluated first (ZS-API-001 §5): a retry of a completed command returns the original result even if its
`If-Match` is now stale. A first attempt that fails with 412 rolls back, so the same key can be retried with the new
ETag.

## Before deploying

- Callers of the covered commands must send a key. Compliant callers already did (the envelope required it); check any
  that run with `ZS_ENVELOPE_ENFORCEMENT=observe`.
- The runtime role needs INSERT and UPDATE on `command_idempotency` (the default privileges of `create-app-roles.sh`
  cover tables the owner creates).

## After deploying

- Watch 400 `idempotency_key_required` (a caller without a key) and 409 `idempotency_key_reuse_conflict` (a client
  reusing a key for a different request: a client bug).
- `Idempotent-Replayed: true` responses are normal after timeouts.
- Records are never deleted (append-only; at least the 30 days the standard requires for material commands). A
  retention and archival policy is for the retention owner; do not purge by hand.

## Rollback

`000033_command_idempotency.down.sql` keeps the records: the table is renamed `command_idempotency_retained` and stays
append-only; the up migration brings it back. While rolled back the service no longer claims keys; the older domain
level replay paths (same correlation id) remain.

## Not done (tracked under BR-13)

| Gap | Note |
|---|---|
| `RunAutomaticMatching` | Done (CTO directive D7, SPEC_DEVIATIONS B51): see "Auto-match batches" below |
| `CompleteStatement` (legacy `CertifyStatement`) | Not keyed. Idempotent on the statement (a repeat returns the original certificate); retained for the pre-run flow |
| `bind-matching-rules` | Not keyed. Two-phase (reads the tolerance service between reads and write); idempotent by construction (an existing pin is returned) |
| The engine match record (`RecordEngineMatch`) | No HTTP route; internal |
| The correlation-id replay in start run, supersede, declare item and engine match | Kept as a legacy safety net for callers without a key; a decision on removing it is open |
| A second certify with a different key returns the existing certificate rather than 409 | Kept; the spec is silent |
| Protected-field certification fingerprint | Waits for the owner decisions (see the BR-13 row) |
