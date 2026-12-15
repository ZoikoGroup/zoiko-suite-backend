# Runbook: BR-04c candidate window and the date-tolerance pass

**Service:** bank-reconciliation-svc (BNK-05); general-ledger-svc supplies the postings.
**When:** before relying on tolerance matching, and when a tolerance proposal looks wrong.
**Changes data:** migration `000044` adds two append-only tables. Nothing existing is rewritten.

## Use

1. The run is pinned to a rule set with a `DATE_TOLERANCE` pass (BR-04a) and frozen (population).
2. `POST /v1/reconciliation-runs/{run_id}/freeze-candidate-window` (Idempotency-Key; `BANKREC_RUN`) reads the cash
   account's postings from the day N days before the statement date to the statement date and stores them. 201 when
   frozen now, 200 with the stored window on a repeat. `GET .../candidate-window` shows the summary.
3. `POST .../run-matching` then runs the exact passes and, after them, the tolerance pass over what is left. Each
   proposal is `PENDING_CONFIRMATION` for an independent checker.

All of it is off unless `BANKREC_MATCHING_ENGINE=true`. The pass does nothing, and says so in `skipped_passes`, when the
rules have no tolerance pass, the pinned tolerance is zero days, or no window is frozen.

## What the pass will and will not propose

Only a journal dated 1 to N calendar days **before** the bank line, with exactly its amount and currency, that is not in
the as-of population, is finalized, is not reversed or a reversal, and is not held by a live match group or reconciling
item; and only when it is the single candidate for the line and the line is the single line for it. Otherwise the line
becomes an `AMBIGUOUS_MATCH` exception. Same-day and later-dated postings are never offered.

## Refusals

| Status / code | Meaning |
|---|---|
| 404 `matching_engine_not_enabled` | flag off |
| 404 `matching_rules_not_pinned` | pin the run first |
| 409 `population_not_frozen` | freeze the run first |
| 409 `candidate_window_not_needed` | no tolerance pass, or zero days: nothing to freeze |
| 502 `book_source_inconsistent` | the ledger answered something other than the window asked for (wrong account, bounds, a posting outside them, a record twice); nothing stored |
| 503 `window_source_unavailable` / `book_source_unavailable` | the ledger source cannot be read; retry |
| 500 `candidate_window_integrity` | a stored window no longer matches its hash; do not use the run's window, investigate |

## Rollback

Set `BANKREC_MATCHING_ENGINE=false`. Proposals already made are ordinary match groups: reject or reverse them through the
existing routes. Migration `000044.down` drops the window tables; safe only while no run depends on a window.

## Not in place

Business-day tolerance; matching groups of several lines or journals; clearing a reconciling item by matching its
journal (that stays its own governed act); a verified payment reference (D4.1/D4.2).
