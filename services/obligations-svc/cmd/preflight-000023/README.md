# preflight-000023 (read-only)

Directive ZS-LEG-DEC-083 item H1. Run this, and have a person sign the result, before migration
`000023_licence_deadline_pack_required` is deployed to any database. It does **not** change data: one
`READ ONLY` transaction (the tool aborts if the server does not report `transaction_read_only = on`), no
quarantine action, no deletion, no invented pack.

## Run

    PREFLIGHT_DATABASE_URL='postgres://auditor@host/obligations' go run ./cmd/preflight-000023 -json-out preflight.json

The DSN comes from the environment only. Use the table owner or a role with `BYPASSRLS` granted for the audit:
a role subject to row-level security sees only its own tenant, and the tool then reports `INCOMPLETE`, never
`ZERO`. Exit codes: 0 zero, 3 non-zero, 4 incomplete (table absent or RLS-limited), 1 error. JSON goes to stdout
(or `-json-out`), the human summary with the "PREFLIGHT RESULT" block to stderr. `-max-rows N` limits the listed
rows only; counts are always complete.

## What it checks (CERTIFIED rows of `licence_deadline_evaluations` only)

| Code | Meaning |
|---|---|
| `PACK_REF_MISSING`, `PACK_VERSION_MISSING` | null/blank pack reference or version: exactly what 000023 refuses on |
| `PACK_RESOLUTION_MISMATCH` | `pack_ref` column differs from `resolution.pack_ref` |
| `ENTITY_SCOPE_MISSING` | null or all-zero legal entity / tenant |
| `SOURCE_MISSING` | blank `source_citation`, `anchor_source` or `approver` |
| `APPLICABILITY_DECISION_MISSING` / `_ORPHAN` | no governed decision, or one that does not exist in `applicability_decisions` |
| `PREDECESSOR_CHAIN_BROKEN` | sequence > 1 without a same-tenant, same-permit, previous-sequence predecessor |

For each offending row it also lists `obligation_clocks` that cite it in `evidence_evaluation_id` (reliance a
quarantine must cover). A check that cannot run (missing table/column) is listed as `NOT_CHECKED`.

## Schema state, and which side of 000023 a database is on

`schema_state_seen.state` is `STRICT_PACK_CONSTRAINT_IN_FORCE` (000021's constraint, or 000023's, is present: this
is the state of every database built from this repository, because 000022 is now a no-op and 000023 is applied by
the default migration sequence), `PACK_CONSTRAINT_RELAXED` (a database that applied the withdrawn 000022 text:
000023 would act and would stop on any pack offender), `STRICT_PACK_CONSTRAINT_NOT_VALIDATED`, or `TABLE_ABSENT`.
On a strict schema pack violations cannot exist unless a constraint was added `NOT VALID`; the tool still checks.
`migration_000023_would_refuse` mirrors the migration's own test.

## Signing

The summary ends with the "PREFLIGHT RESULT" block: tool version, time, schema state, result, zero/non-zero and
a SHA-256 over the JSON findings. A person signs it **even when the result is zero**, and attaches the JSON.
A second person signs as independent reviewer. `INCOMPLETE` is not signable as zero: fix access and re-run.

## Quarantine procedure (PROPOSAL ONLY: not implemented, not approved)

If the result is non-zero, do not deploy 000023 and do not edit or delete anything by hand (the table is
append-only; the triggers refuse UPDATE/DELETE).

1. Freeze: the Obligations owner and DBA keep the preflight JSON as evidence; history is preserved as it is.
2. Legal and the rules owner decide, per row, whether a released pack truly existed. Nobody supplies a pack
   identifier that is not in the released pack record. No pack is ever auto-filled.
3. Quarantine is an additive, reviewed migration (a new numbered migration, with a tested down) that records
   the affected evaluation ids in a quarantine table and makes readers treat them as not relied upon (for example
   reported as `QUARANTINED`, never as a certified due date). It never alters or removes the original rows.
   It is approved through the normal migration path (maker-checker) before it is run anywhere.
4. Reliance is withdrawn: the clocks listed under `downstream_clock_references` are re-evaluated from a freshly
   certified evaluation, which is a new successor row with a real pack.
5. A reconciliation report compares the preflight JSON with the post-quarantine state (same ids, none deleted).
6. Re-certification is independent: a person other than the original approver certifies each replacement.
7. Rollback is tested (up/down/up) on a copy before production; then re-run this tool: the result must be zero.
8. Only then deploy 000023, and sign the second preflight.
