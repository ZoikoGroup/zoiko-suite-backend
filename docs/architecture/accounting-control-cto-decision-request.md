# ACC-06 subledger controls: decisions requested from the CTO

Date: 2026-12-19. From: financial-close-svc engineering. For: Global CTO.
Tracker row: PC-05 (`docs/architecture/phase3-financial-engine-tracker.md`, section P4); register entry: financial-close
`SPEC_DEVIATIONS.md` A2.

## Summary

| # | Ask | Engineering recommendation | Blocks |
|---|---|---|---|
| D1 | Where is the AP/AR population of an ACC-06 control run frozen? | In the ZS-CONTROL engine (financial-control-svc); ACC-06 keeps references | PC-05 |
| D2 | When ACC-06 uses the engine, which lifecycle is the record: ACC-06's or the engine's? | The engine's run is the execution and evidence record; ACC-06 mirrors its result and links to it | PC-05 |
| D3 | Assets, inventory value and project revenue have no population to freeze. Who builds one, and what does the close accept meanwhile? | Owners build them; until then the run is marked "population not asserted" and readiness shows it | PC-05 for those subledgers |
| D4 | Should the existing ZS-CONTROL close gate be enforced in production? | Yes | Nothing (configuration) |

Nothing is built on an assumed answer. Until D1 and D2 are decided, ACC-06 keeps today's behaviour, recorded as A2.

## The problem

ACC-06 (Subledger Control, R2R spec §9) compares a subledger with its GL control account. Today, for AP and AR, it sums
a live list of invoices (no date cut-off) and compares the sum with the trial balance of the period.

**Example.** On 15 November an accountant runs the October AP control. The AP side includes every invoice entered up to
15 November; the GL side stops at 31 October. The run reports a break that is not a break, or a match that hides one.
Even with the dates aligned, one missing invoice and one duplicated invoice of the same amount cancel out, and the
totals still match.

What the documents require:

- R2R §9 ACC-06: inputs are "subledger totals/populations … cutoff watermark"; "Matching totals alone insufficient if
  population assertion fails"; evidence must "Freeze population/watermark"; negative paths "Totals match but
  missing/duplicate items" and "Late item after cutoff".
- R2R §9 ACC-06 also says ACC-06 owns "AccountingControlRun, **population snapshot references**, variance, exception and
  certification state", and lists the "**ZS-CONTROL engine**" among its dependencies.
- Reconciliation Control Framework §9: "Every reconciliation must identify the exact records tested. Headline totals
  without a defined population are insufficient." It needs a source watermark, the population definition, the record
  identity set, control totals, a hash, a late-data rule and documented exclusions.

## What already exists

- **Population contract** (`docs/architecture/control-population-contract.md`). AP, AR and GL serve
  `GET /v1/control-populations/{population}` with a period cut-off, a watermark, declared totals and decimal amounts:
  `open-invoices` (AP, AR) and `account-postings` (GL).
- **ZS-CONTROL engine** (financial-control-svc). It runs **FIN-CTRL-001 "AR subledger to GL"** and **FIN-CTRL-002 "AP
  subledger to GL"** on those populations. It freezes every record with its watermark and hash, matches item by item,
  raises exceptions, reperforms, certifies, and re-checks the watermark for late data after certification. Its close
  gate is already wired into period close (`FINCTRL_CLOSE_GATE_MODE`, off by default).
- **ACC-06** (financial-close-svc) runs its own, weaker AP/AR comparison. Since PC-04 it also has its own exception,
  resolution, reperformance and certification lifecycle.

So the platform has two AR/AP-to-GL controls, and the weaker one is the one ACC-06 records.

## D1. Where the population is frozen

| Option | What it means |
|---|---|
| **a. The engine freezes it** (recommended) | An ACC-06 AP/AR run asks the engine to run FIN-CTRL-001/002 for the entity and period, then stores the engine run id and the population references (side, source watermark, row count, totals, hash) and the result. |
| b. ACC-06 freezes its own copy | ACC-06 reads the population contract itself and stores the records. This is a second copy of the engine's freeze, matching and late-data logic, and the two can disagree. |
| c. Cut-off only | ACC-06 asks the same endpoints for totals at the period cut-off. This fixes the wrong-period comparison but freezes no records, so it does not meet the framework's §9. |

**Why (a).** It is how the documents read: ACC-06 owns *references* to population snapshots and depends on the engine,
which is the component the framework gives the snapshot to. It also leaves one matching engine.

**If (b):** about a week of work in financial-close (snapshot tables, record storage, matching), and a standing risk
that ACC-06 and FIN-CTRL-001/002 report different results for the same period.

## D2. Which lifecycle is the record

Both ACC-06 and the engine have exceptions, resolution, reperformance and certification. If an ACC-06 run uses an
engine run, one break would be raised, resolved and certified twice, possibly by different people with different
outcomes.

**Recommendation.** The engine's run is the execution and evidence record for AP and AR: its exceptions are worked and
its run is certified there. The ACC-06 run mirrors the engine's result (MATCH becomes MATCHED; VARIANCE, PARTIAL or
INDETERMINATE becomes EXCEPTION) and links to the engine run. ACC-06 certification of an AP/AR run then requires the
linked engine run to be certified. ACC-06 keeps its own lifecycle for subledgers the engine does not cover.

**Ask.** Confirm this split, or say which lifecycle governs.

## D3. Subledgers with no population

The population contract has no balance population for asset net book value, inventory value or project revenue (only
`depreciation-run-postings` and `stock-count-lines`), and the engine has no control for them.

**Recommendation.** asset-management-svc, inventory-management-svc and project-accounting-svc each publish a cut-off
balance population, and the engine gains the matching controls. Until then ACC-06 keeps measuring them as today, and the
run records "population not asserted", so close readiness shows that the result rests on totals only.

**Ask.** Confirm the owners, and whether close may proceed meanwhile on those runs.

## D4. Enforcing the engine's close gate

`FINCTRL_CLOSE_GATE_MODE` defaults to off, so the period can close while FIN-CTRL-001/002 are failing.

**Recommendation.** Set it to `enforce` in production once the engine's control definitions are approved for each
entity.

## Meanwhile

ACC-06 AP/AR runs keep comparing live totals; register entry A2 and tracker row PC-05 stay open. PC-04 (no re-running a
broken control) is unaffected.
