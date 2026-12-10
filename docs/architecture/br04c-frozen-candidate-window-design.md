# BR-04c design note: the governed date-tolerance pass and the frozen candidate window

**Status:** a proposal for review. Nothing is built, no migration written. BR-04b (exact passes, B60) is built and off.
**Source:** CTO directive ZS-BNK05-CTO-001 D4.3, D4.4; tracker rows BR-04b/BR-04c; ZS-CONTROL-001 invariants 4 and 5
("a tolerance never converts missing or unauthorized records into valid records"; rules and tolerances versioned and
pinned to the run).
**Readers:** engineers building it; Finance Controls and Accounting (decisions in section 6); general-ledger-svc owners
(`br04c-gl-window-contract-request.md`).

## 1. The problem

A bank line often lands a day or two away from its ledger posting. The exact passes only look at postings dated on the
statement date, because that is all the frozen book population holds. A date-tolerance pass needs postings on other
days, but the as-of book population must stay exactly "the books on the statement date": a future-dated posting must
not enter the balance, and an earlier certificate must not change.

## 2. The idea in one paragraph

Freeze a **second, separate** population, the *candidate window*, beside the as-of book population. The tolerance pass
reads only the window. It may *propose* a match between a bank line and a window posting for a human; it never
confirms. The as-of population, its hash and the balance proof are untouched.

## 3. What gets frozen

New append-only evidence, same pattern as the book population (migration `000019`): a summary row and line rows, with
RLS, tenant id on every query, and the append-only trigger.

| Field | Meaning |
|---|---|
| `window_id`, `population_id`, `run_id` | which run and which as-of population it sits beside |
| `date_from`, `date_to` | statement date minus and plus N calendar days, N from the pinned tolerance (`DateToleranceDays`) |
| `cash_account_code` | the same account as the as-of book side |
| `source_watermark`, `source_entry_seq` | GL's watermark and the `max entry_seq` at read time (the source version) |
| `window_hash`, `line_count`, `total_amount` | content digest, same recipe as the book population |
| `tolerance_policy_id`, `policy_version`, `policy_digest` | which governed tolerance sized the window |
| per line | record id, journal id, reference, signed amount, currency, transaction date, **posted_at**, whether it is **also** in the as-of population |

Freeze order inside the run's existing freeze transaction: as-of populations first (unchanged), then the window. A run
with no tolerance pass, or a zero tolerance, gets no window and behaves exactly as today.

Reproducibility depends on the GL `as_of_entry_seq` cut (contract request, item 1). Without it the hash cannot be
re-derived and BR-04c should not ship.

## 4. What the pass may and may not do

The pass (`DATE_TOLERANCE`, already a legal rule kind, PROPOSE only) runs after the exact passes over what is left.

- **Candidates:** window postings **not** in the as-of population (those belong to the exact passes), not already held
  by a live group, whose journal nets to a non-zero amount on the cash account, with exactly the bank line's amount
  and currency, and a date within the tolerance of the bank line's date.
- **Unique or nothing:** exactly one bank line and one candidate on the same exact amount, as in B60. Ambiguity sets
  the lines aside as exceptions, never a pick.
- **Proposal only:** `EffectiveAction()` already forces PROPOSE; the group is `PENDING_CONFIRMATION` for an
  independent checker. The confidence class is `WITHIN_TOLERANCE`.
- **Never changes the as-of population or a certificate.** The proposal is a match group, not a population edit.
- **Zero by default.** A tolerance of zero days means no window and no pass. Nothing runs until Finance Controls
  approves a bounded, account- and rail-specific value (D4.4).
- **Calendar basis only.** The BR-04a pin refuses BUSINESS basis; keep it that way until a calendar source exists.

What must change in existing code: `RecordEngineMatch` requires a counterpart journal to be in the run's frozen **book**
population (`ErrEngineMatchNotInPopulation`). For this pass it must accept a journal in the run's frozen **window**
instead, and record which population it came from on the group. That is the one deliberate loosening, so it must be a
separate, named path with its own tests, not a flag on the existing check.

## 5. Interactions that need care

1. **Future-dated postings.** A bank line matched to a posting dated after the statement date is a timing difference.
   The as-of balance must not include the posting. How that match should show in the balance proof and in
   reconciling items must be checked against `computeBalanceProof` (BR-02b) before building; I have not verified it
   and this note does not assume it.
2. **Earlier outstanding items.** D4.4 says candidates include "eligible earlier outstanding postings". Matching one
   clears an item an earlier certificate counted as outstanding. D4.4 forbids retrospectively clearing that
   certificate; the clearing rule (BR-17f, strictly later run) already governs. The window must therefore carry the
   item's origin run, and the proposal's confirmation must go through the BR-17f check.
3. **Supersession.** A superseded run's window and proposals are history; a successor run freezes its own window.
4. **Reversed journals.** Net per journal (contract request, item 3) so a posted-then-reversed journal is not offered.
5. **Concurrency.** Freeze and the pass use the same locks as BR-04b (run share lock, candidate lines `FOR UPDATE`).
6. **Cost.** One extra GL read and one extra frozen table per run that has a tolerance pass; none otherwise.

## 6. Decisions needed (owners, not engineering)

| # | Decision | Owner |
|---|---|---|
| T1 | The tolerance: how many calendar days, per account and rail; date basis (posting vs value date). Default stays zero. | Finance Controls |
| T2 | May a window posting dated *after* the statement date be proposed at all, or only earlier ones? | Accounting, Finance Controls |
| T3 | Earlier outstanding items as candidates: the clearing rule across days (BR-17f, D2). | Accounting |
| T4 | How a confirmed future-dated match is shown in the balance proof and reconciling items (section 5.1). | Accounting |
| T5 | A business-calendar source for a BUSINESS basis, or confirm CALENDAR only. | Finance Controls, platform |

## 7. Build plan, once unblocked

1. GL ships `as_of_entry_seq`, `posted_at`, reversal linkage (contract request).
2. Migration: window summary and lines tables, append-only guards, RLS, a database check that a window sits beside a
   frozen as-of population of the same run and account.
3. Window read and freeze inside the freeze transaction; hash recipe unit-tested against GL's.
4. `PlanToleranceMatches` (pure, deterministic, shuffle-tested) and the engine step that records proposals through a
   new window-aware recording path.
5. Embedded-Postgres tests: hash reproduces after later GL postings; a future-dated candidate never enters the as-of
   population or the balance proof; ambiguity; rerun records nothing; the loosened recording path refuses a journal
   in neither population; mutation checks on each predicate.
6. Flags: `BANKREC_MATCHING_ENGINE` stays the switch; a pinned tolerance of zero keeps the pass dormant.
7. Docs-as-code: SPEC_DEVIATIONS entry, runbook, tracker row, event schemas if a new event is added.

## 8. What this does not do

No fuzzy or AI matching; no groups of several lines or journals; no confirmation without a human; no change to a
certified run; no business-day calendar.
