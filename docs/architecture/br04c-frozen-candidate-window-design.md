# BR-04c design: the governed date-tolerance pass and the frozen candidate window (built)

**Status:** built 2026-12-10, off by default (`BANKREC_MATCHING_ENGINE`), migration `000044`, SPEC_DEVIATIONS B61.
**Source:** CTO directive ZS-BNK05-CTO-001 D4.3 and D4.4; ZS-CONTROL-001 invariants 4 and 5 ("a tolerance never converts
missing or unauthorized records into valid records"; tolerances are versioned and pinned to the run).

## The problem and the idea

A bank line often lands a day or two after its ledger posting. The exact passes only see postings dated on the statement
date (the as-of book population). A tolerance pass needs postings on other days, but the as-of population must stay
exactly "the books on the statement date". So a **second, separate population** is frozen beside it: the *candidate
window*. The tolerance pass reads only the window and only *proposes*, for a human.

## What is frozen

`reconciliation_candidate_windows` (one per run) and `reconciliation_candidate_window_lines`, append-only, RLS FORCE,
written only while the run is open and beside that run's own population.

| Field | Meaning |
|---|---|
| bounds | statement date minus N calendar days, to the statement date (N = the pinned governed tolerance, 1 to 10) |
| `tolerance_policy_*` | which governed tolerance sized the window (id, version, digest) |
| `line_count`, `total_amount`, `window_hash` | count, exact total, content digest (recomputed from stored lines on every use) |
| `source_watermark`, `source` | the ledger's watermark and the query used |
| per line | record, journal, reference, amount, currency, date, `posted_at`, journal status, journal it reverses, `in_as_of` |

Frozen means copied, so the hash is reproducible from stored evidence, not by re-reading the ledger.

## What the pass does

Runs after every exact pass, over the bank lines they left, `DATE_TOLERANCE`, PROPOSE only, class `WITHIN_TOLERANCE`.

- **Candidates:** window journals (cash postings netted) that are not also in the as-of population, are `FINALIZED`,
  are neither a reversal nor reversed, have one currency and one date, a non-zero net, and are not held by a live match
  group or a live reconciling item.
- **Dates:** a candidate is dated 1 to N calendar days **before** the bank line. Same-day postings belong to the exact
  passes. Later-dated postings are never candidates (D4.4: future evidence needs a later run or a governed supersession).
- **Unique or nothing:** exactly one candidate for the line AND exactly one line for the candidate on the same exact
  amount and currency; otherwise every line involved becomes an `AMBIGUOUS_MATCH` exception. Nothing is picked.
- **Recording** goes through `RecordEngineMatch` with `FromWindow`: a separate, strict path that re-checks the journal is
  in THIS run's window, not in the as-of population, finalized, not reversed, one currency, the exact amount, 1..N days
  before the line (N from the run's pin), and not held. A tolerance pass without the window, or the window with another
  pass, is refused.
- **Dormant by default:** no tolerance pass, a zero-day tolerance, or no frozen window = the pass does nothing and is
  listed in `skipped_passes`.

It never changes the as-of population, the balance proof or a certificate.

## Decisions taken (they were open; there is no one else to ask)

| # | Decision | Taken |
|---|---|---|
| T1 | tolerance size | whatever the governed financial-control policy resolves; 0 means off; hard cap 10 days |
| T2 | future-dated postings | never candidates |
| T3 | earlier outstanding items | excluded from automatic matching; an item is cleared by its own governed act (BR-17f), not by a match |
| T4 | balance proof | unaffected: only earlier-dated postings are offered, and the as-of population is never touched |
| T5 | business-day basis | refused; CALENDAR only |

Revisit T3 and T4 if Accounting wants earlier outstanding items cleared automatically: that needs the clearing rule
(BR-17f, strictly-later run) wired into confirmation.

## Not done

No fuzzy or AI matching; no groups of several lines or journals; no confirmation without a human; no business-day
calendar; no automatic clearing of reconciling items.
