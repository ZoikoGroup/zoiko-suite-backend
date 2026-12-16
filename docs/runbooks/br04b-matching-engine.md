# Runbook: BR-04b matching engine (exact passes)

**Service:** bank-reconciliation-svc (BNK-05)
**When:** before turning `BANKREC_MATCHING_ENGINE` on in an environment, and when investigating an engine run.
**Changes data:** no migration. The engine writes match groups, statement-line status and outbox events through the
BR-04a path (`RecordEngineMatch`) and the existing exception path.

## What it does

`POST /v1/reconciliation-runs/{run_id}/run-matching` (needs `Idempotency-Key`; grant `BANKREC_MATCH` on the run's
entity) runs the passes of the run's **pinned** rule version, in order, over the run's frozen populations, in **one
transaction**:

| Pass | Behaviour |
|---|---|
| `DUPLICATES` | Bank lines sharing reference, amount, currency and date are set aside as exceptions (`DUPLICATE_BANK_LINES`) and take no further part. Lines with no reference are not judged duplicates. Journals that share all four are reported in `book_duplicate_journals`. |
| `EXACT_KEY` | Key fields from the rule (always reference, amount, currency; optionally date). A match needs exactly one bank line and exactly one journal with that key. The rule's action applies (CONFIRM or PROPOSE). |
| `EXACT_AMOUNT_DATE` | Exact amount, currency and date. Always a **proposal** for an independent checker (D4.3: amount and date alone are not an authoritative key). |
| `DATE_TOLERANCE` | Runs after all exact passes, over the frozen candidate window; proposes only. Dormant (and listed in `skipped_passes`) without a window. See `docs/runbooks/br04c-candidate-window.md`. |

Rules the engine never bends:

- **Never a pick.** More than one line or journal on a key = ambiguous: the lines become `EXCEPTION`
  (`AMBIGUOUS_MATCH`) and everything involved on both sides is withdrawn for the rest of the run, so a weaker later pass
  cannot propose a match against evidence an earlier pass found conflicting.
- **Exact money.** Decimal strings and rationals; `100.00` equals `100`, `100.01` does not. Direction is the sign.
  A different currency, a zero amount or a missing reference/date never matches.
- **One line to one journal only.** Groups of several lines or journals stay manual until their cardinalities are
  tested and approved (D4.3).
- **Only UNMATCHED lines** are candidates. A line already matched, proposed, or flagged `EXCEPTION` (by a person or an
  earlier run) is left alone. A journal held by a live group (any run) is never offered again.
- **Identity.** `prepared_by` = the caller, `executed_by` = the service's engine identity
  (`MATCHING_ENGINE_PRINCIPAL_ID`), `confirmed_by` empty only when a key rule confirmed it. The engine identity cannot
  call the route, certify, or confirm a proposal.
- **Idempotent.** A second run records nothing and returns empty `matches` and `exceptions`; the same
  `Idempotency-Key` replays the first answer.

## Configure

| Setting | Default | Effect |
|---|---|---|
| `BANKREC_MATCHING_ENGINE` | `false` | `true` enables the route (otherwise 404 `matching_engine_not_enabled`). |
| `MATCHING_ENGINE_PRINCIPAL_ID` | `service:bank-reconciliation-svc:matching-engine` | The executing identity. Empty fails closed (503). |

**Do not enable until** Finance Controls has approved the rule sets (D4.4) and Treasury/GL have settled what the journal
`reference` is (D4.1/D4.2). Until then the bank reference and the journal reference are only *literally equal strings*,
not a verified alias, so an approved rule set should keep `EXACT_KEY` at `PROPOSE`.

## Refusals

| Status / code | Meaning |
|---|---|
| 404 `matching_engine_not_enabled` | flag off |
| 404 `matching_rules_not_pinned` | bind a rule set to the run first (BR-04a); the legacy `/auto-match` route is the only path for unpinned runs |
| 409 `population_not_frozen` | freeze the run first |
| 409 `run_not_matchable` | the run is certified, superseded, failed or reperformed |
| 403 `engine_identity_cannot_prepare` | the caller is the engine's own identity |
| 503 `engine_identity_not_configured` | set `MATCHING_ENGINE_PRINCIPAL_ID` |
| 409 / 5xx on a conflict | a person matched one of the same lines or journals at the same moment: nothing was recorded; retry |

## Reading a result

`matches[]` (group id, pass, confidence class, `CONFIRMED` or `PROPOSED`), `exceptions[]` (line, pass, code, detail),
`book_duplicate_journals`, `skipped_passes`, and the eligible counts. A line left with no entry is simply outstanding
(a timing difference or a missing posting) and is handled by reconciling items, as before.

## Rollback

Set `BANKREC_MATCHING_ENGINE=false`. Groups already recorded are ordinary match groups: reverse or reject them through
the existing routes (the reason and history are kept). There is nothing to migrate back.

## Not yet in place

Business-day tolerance; many-to-one and one-to-many groups; fuzzy or AI-assisted matching (never, by design);
a verified reference alias from Treasury (D4.1/D4.2); `book_duplicate_journals` does not raise an exception anywhere
(the books are not this service's to change).
