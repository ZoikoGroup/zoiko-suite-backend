# Runbook: BR-13 (part), expected-version / ETag on the certification commands

**Service:** bank-reconciliation-svc (BNK-05)
**When:** once, when migration `000032_aggregate_versions` and this build are deployed.
**Breaking change for callers:** yes, deliberately (see "Before deploying").

## Why

The original specifications require it: ZS-API-001 A-08 ("Mutation of existing aggregates requires an expected version /
conditional request unless explicitly append-only") and §10 ("ETag/If-Match is the normative wire representation of the
aggregate version"); ZS-SVC-E-001 §4 ("Approval/finality/certification commands bind a protected-field fingerprint";
"Mutable aggregates use expected-version/ETag semantics"); ZS-CONTROL-001 §25 ("Use expected_version / ETag semantics
for exceptions, remediation and certification"). Without it a certifier can certify, or a reviewer approve, a state
that changed after they looked.

## What changed

- `reconciliation_runs` and `bank_match_groups` gain `version`; `reconciling_items` already had one. The database
  advances it (any real change adds one; a caller can never set it, raw SQL included).
- Every GET of a run, match group or reconciling item returns `ETag: "<version>"`. Every command below returns the new
  one.
- These commands now require `If-Match: "<version>"`:

| Aggregate | Commands |
|---|---|
| Run | `POST /v1/reconciliation-runs/{id}/freeze`, `/certify`, `/reperform`, `/bind-policy` |
| Match group | `POST /v1/match-groups/{id}/confirm`, `/reject`, `/reverse` |
| Reconciling item | `POST /v1/reconciling-items/{id}/approve`, `/reject` |

- Missing `If-Match`: **428** `precondition_required`. Malformed, weak (`W/`), a list, `*`, or not the current version:
  **412** `stale_version`. The version is compared by the store under the row lock, so two racing commands cannot both
  pass.
- A **replay** of a command that already succeeded still returns the original result (certify returns the existing
  certificate, supersede the same successor, freeze the same population, an item decision by the same approver the same
  item), even though the version has moved. The version check comes after that path.
- Appending a child is exempt (append-only): starting a run, declaring a reconciling item, proposing a group.

## Before deploying

Any caller of the commands above must read the ETag and send it back. The callers I found in this repository are none:
`financial-close-svc` only reads `GET /v1/reconciliation-runs/period-status`, and the console uses the legacy
`CompleteStatement` flow (BR-17i). Check any caller outside this repository before deploying.

## After deploying

Watch 428 and 412 on these routes. A burst of 428 is a client that does not send `If-Match`. A steady trickle of 412 is
normal: it is the guard doing its job when two people act on the same object.

## Rollback

`000032_aggregate_versions.down.sql` drops the version columns and triggers. Version counters are not evidence; no
other data is touched. The service build requires the columns, so roll the service back first.

## Not done (tracked under BR-13)

| Gap | Note |
|---|---|
| A protected-field fingerprint on certification (population hash the certifier reviewed) | ZS-SVC-E-001 §4. Needs a decision on which fields are protected |
| `Idempotency-Key` header with a durable store | Done in `000033` (see `docs/runbooks/br13-idempotency-key.md`) |
| Expected version on single-line commands (match, unmatch, propose, confirm-match, reject-match, flag) | Done in `000034`: `statement_lines.version`, advanced by a row-comparison trigger (a no-op UPDATE does not advance it; the caller cannot set it), checked under `FOR UPDATE` after the idempotency claim. Every line response, GET and command carries the ETag |
| `ErrStaleVersion` for a group confirmed through the single-line `confirm-match` | That path does not carry the group's version |
