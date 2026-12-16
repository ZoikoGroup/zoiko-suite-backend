# Runbook: BR-04e stable financial identity (the STABLE_IDENTITY pass)

**Service:** bank-reconciliation-svc (BNK-05). It reads general-ledger-svc (ledger origins) and payment-status-svc
(settlement aliases) and writes neither.
**When:** before relying on identity matching, and when an identity match or exception looks wrong.
**Changes data:** migration `000045` adds four append-only tables and the `VERIFIED_IDENTITY` confidence class.

## What identity means

A bank line matches a journal by identity only through a verified chain:

1. the line's `bank_reference` is carried by the settlement evidence (`CONFIRM_SETTLEMENT`) of exactly one SETTLED payment
   with no open conflict (payment-status-svc, `POST /bnk07/settlement-aliases/lookup`);
2. that payment's instruction reference (`source_reference`) equals the recorded ledger origin object id of a journal
   (general-ledger-svc `account-postings`, attributes `origin_system`, `origin_object_type`, `origin_object_id`);
3. the line and the journal's cash-account postings agree on exact signed amount, currency, and the journal is dated no
   later than the line.

Text equality of references plays no part. A payment's producer must therefore write the instruction reference as the
ledger origin of the journal it posts; if it does not, the journal has no origin and the pass leaves it alone.

## Use

1. Pin the run to a rule set with a `STABLE_IDENTITY` pass (`CONFIRM` or `PROPOSE`) and freeze the population.
2. `POST /v1/reconciliation-runs/{run_id}/freeze-identity-snapshot` (Idempotency-Key; `BANKREC_RUN`). It reads the cash
   account's postings with their origins as the caller, looks up each distinct bank reference of the run's unmatched
   lines as the caller, and stores what agrees with the frozen population. 201 when frozen now, 200 with the stored
   snapshot on a repeat. `GET .../identity-snapshot` shows the summary (counts, hashes, sources).
3. `POST .../run-matching` runs the passes in rule order; the identity pass uses only the stored snapshot.

All of it is off unless `BANKREC_MATCHING_ENGINE=true`. `PAYMENT_STATUS_SERVICE_URL` (default
`http://payment-status-svc:8163`) is the alias source. Without a snapshot the pass does nothing and says so in
`skipped_passes`.

## Outcomes per line

| Situation | Result |
|---|---|
| unique chain, amount/currency/date agree | match (`CONFIRMED` or `PROPOSED` per the pass), class `VERIFIED_IDENTITY`, link stored in `bank_match_group_identity_links` |
| reference resolves to several payments; several lines for one payment; several journals for one origin | `AMBIGUOUS_IDENTITY` exception; journals withdrawn for the run |
| unique chain but amount, currency or date disagrees (partial payment, wrong amount) | `IDENTITY_MISMATCH` exception for a human |
| verified payment, no journal with that origin yet | stays unmatched (outstanding item) |
| no alias for the reference | untouched; later passes may still PROPOSE |

## Refusals

| Status / code | Meaning |
|---|---|
| 404 `matching_engine_not_enabled` | flag off |
| 409 `identity_not_needed` | the pinned rules have no identity pass |
| 409 `population_not_frozen` | freeze the run first |
| 403 `identity_source_forbidden` | the caller lacks `PAYMENT_STATUS_READ` on the entity (or `GL_CONTROL_POPULATION_READ`) |
| 422 `identity_too_large` | more than 5000 distinct references; split the work |
| 502 `identity_source_inconsistent` / `book_source_inconsistent` | a source answered something that cannot be trusted; nothing stored |
| 503 `identity_source_unavailable` / `book_source_unavailable` | a source is unreachable; retry (nothing was stored) |
| 500 `identity_integrity` | a stored snapshot no longer matches its hashes; do not use the run, investigate |

## Rollback

Set `BANKREC_MATCHING_ENGINE=false`. Matches already made are ordinary match groups: reverse them through the normal
path. The `000045` down migration refuses to run while any group carries `VERIFIED_IDENTITY`.
