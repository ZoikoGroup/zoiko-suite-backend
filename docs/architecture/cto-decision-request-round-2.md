# Decisions requested from the CTO (round 2)

Date: 2026-12-18; D1 to D4 added and every item expanded 2026-12-19; S1 and S2 added 2026-12-19.

**Answered (2026-12-19):** R1 to D4 by the CTO directive ZS-FIN-CTO-002 v1.2
(`ZoikoSuite Financial Engineering Round 2 CTO Decision Directive.docx`, this folder), as
technical recommendations for the named owners to ratify; non-production engineering may
proceed. S1 and S2 were added after it and are still open; they are asked again as Q13 and Q14 in
`cto-decision-request-round-3.md` (2026-12-21). Work started: T8 containment
(tracker TR-05a).
From: Phase 3 financial engineering (treasury, payments, financial close). For: Global CTO.

Follows ZS-TR-CTO-001 (16 Dec 2026), which answered treasury items T1 to T7 as recommendations. Engineering progress is
in `docs/architecture/phase3-financial-engine-tracker.md` (sections P3 treasury, P4 close, P9 payments). Further treasury
background is in `docs/architecture/treasury-open-decisions.md`, but each item below is meant to be decidable from this
document alone.

## How to answer

Each item ends with a line `Decision / Decided by / Date`. A one-line answer is enough: "accept the recommendation", or
the option chosen (for example "D2: option b"), or "ask <owner>". Where an item names other deciders (Treasury, CFO,
Accounting, Controller, Security), the CTO may decide, or name who signs.

Nothing below is built on an assumed answer. Until an item is decided, the behaviour described under "Until decided"
stays in force; in every case it is the safe (refusing or restricting) behaviour.

## Summary

| # | Question | Recommendation | Deciders | Blocks |
|---|---|---|---|---|
| R1 | Ratify the T1 to T7 recommendations of ZS-TR-CTO-001, or name who signs each | Ratify as recommended | Treasury, CFO, SRE, Accounting, Operations, Security, Compliance | Policy engine for balance age; BNK-03 work for T2 and T7 |
| R2 | May the TR-04 stale-balance mechanism be built before T1/T2 are ratified? | Yes, on the interim 24 h guard | CTO | TR-04 |
| R3 | Who builds the BNK-03 (banking-connector-svc) side of T2 and T7? | banking-connector-svc owner | CTO | T7 quarantine, T2 normalisation |
| T8 | When a cross-entity transfer's journal and intercompany pairing are posted | On settlement | Accounting, Treasury | TR-16b, TR-05 accounting |
| T9 | Correction when a transfer with a posted journal is returned | Reversal through GL and intercompany | Accounting, Treasury, Intercompany | TR-05 accounting |
| T10 | A settled transfer the bank later reports returned | Separate linked return record | Treasury, Accounting, Banking | TR-05 accounting |
| T11 | How a cash position counts accounts in other currencies | REF-03 SPOT at as-of; partial when a rate is missing | Treasury, Controller | TR-08 |
| T12 | Where restricted cash comes from, and who may see it | Restriction records on BNK-01, maker-checker, own read permission | Treasury, Controller, Security | TR-09 |
| T13 | Transfer types, cross-currency, cut-off, fees | Fixed type list; keep refusing cross-currency until a quote source exists; refuse after cut-off | Treasury, CFO, Banking, Operations | TR-15b |
| T14 | May one person both approve and authorize a cross-entity transfer? | No: maker, approver and authorizer all different | Treasury, Controller | TR-16c |
| P1 | Must a manual resolution of an ambiguous payment be confirmed by a second person? | Yes, above a policy threshold | Treasury Operations, Controller | PY-03 second approver |
| C1 | Who else counts as a "preparer" the close certifier must differ from? | (a) yes; (b) later | Controller, Finance Controls | PC-02b |
| D1 | Where is the AP/AR population of an ACC-06 control run frozen? | In the ZS-CONTROL engine; ACC-06 keeps references | CTO | PC-05 |
| D2 | When ACC-06 uses the engine, which lifecycle is the record? | The engine's; ACC-06 mirrors and links | CTO, Controller | PC-05 |
| D3 | Assets, inventory value and project revenue have no population to freeze: who builds one, and what may close accept meanwhile? | Owners build them; close proceeds meanwhile with "population not asserted" shown | CTO, Controller | PC-05 for those subledgers |
| D4 | Enforce the ZS-CONTROL close gate in production? | Yes, per entity, once its prerequisites are met | CTO, Controller | Nothing (configuration) |
| S1 | How an accrual or prepayment schedule is re-spread after some periods are recognized | Remaining balance over the remaining periods, residual to the last | Accounting, Controller | PC-06a |
| S2 | Which schedule amendments are material enough to need a second approver | Every one, until Finance Controls sets entity thresholds | Finance Controls, Controller | Nothing (fail-closed meanwhile) |

---

# Treasury

## R1. Ratification of T1 to T7

**Situation.** ZS-TR-CTO-001 gives its answers to T1 to T7 "for named owner ratification; not production approval", and
says "No new source, relaxed threshold or payment route is authorized by this document alone". All seven decision lines
are still blank, so none of the recommendations can be built as policy.

**What is being ratified.**

| # | Question | ZS-TR-CTO-001 recommendation | Named owners |
|---|---|---|---|
| T1 | How old a bank balance may be before a treasury decision refuses it | Per-account, per-source-class policy with a hard age cap; 24 h only as an interim restrictive guard | Treasury, CFO, SRE |
| T2 | What a balance's age is measured from | BNK-03 normalises each balance to an observation time in UTC from a certified bank profile; unknown cut-off or time zone is not authoritative | Treasury, Accounting |
| T3 | Weekends, bank holidays, statement cadence | Versioned bank-reporting and payment-rail calendars; age does not pause for weekends or holidays | Treasury, Operations, SRE |
| T4 | Which decisions a stale balance blocks | One shared liquidity control for every outbound commitment, staged from BNK-09 | Treasury, CFO, AP, Payroll, Tax, Banking |
| T5 | May anyone proceed on a stale balance? | No override of any kind | Treasury, CFO, Security, Compliance |
| T6 | Intraday balances and pending flows | camt.052 and bank balance APIs as future sources; conservative effective available cash; held → dispatching → submitted → settled | Treasury, SRE, Banking, Accounting |
| T7 | A statement dated in the future | Quarantine in BNK-03 beyond 120 s; treasury never authorises on a future observation, no fallback | Treasury, Accounting, SRE |

**Built meanwhile.** The fail-closed interim guard: a balance is current only while `as_of ≤ now < as_of + 24h`, and a
balance dated after now is never current. Transfers refuse on it (treasury B19); every read view (cash position,
effective cash, forecasts, per-account list, FX exposure) labels such a balance stale or uncertain and will not publish
it (B32 to B34).

**Complications.**
- T1's per-account cap needs a policy store and an approval flow that do not exist yet; the 24 h guard is stricter than
  most realistic caps, so it blocks more than it should (for example a Monday transfer when Friday's statement is the
  latest).
- T4 reaches beyond treasury (AP payment runs, payroll, tax): ratification needs those owners, not Treasury alone.
- T2 and T7 need work in banking-connector-svc (see R3).

**Options.** (a) Ratify all seven as recommended. (b) Ratify some now (for example T5 and T7, which only confirm what is
built) and the rest later. (c) Name a different signatory per item.

**Recommendation.** (a), or (b) with T5 and T7 first.

**Until decided.** The 24 h guard stays; no override exists; nothing is relaxed.

Decision: ____________  Decided by: ____________  Date: ______

## R2. May TR-04 be built before T1/T2 are ratified?

**Situation.** ZS-TR-CTO-001 (T6) says "TR-04 proceeds after T1/T2 are ratified". It also specifies TR-04: persist a
due time per source and policy version, emit idempotent stale/recovered transitions through the outbox, recompute when
source, policy, calendar or account status changes, ignore obsolete jobs by version fencing, and survive restart and
replay. Today a "became stale" event fires only when a position happens to be recalculated, so a position can sit stale
with no event (treasury A16).

**Example.** A balance observed Monday 09:00 is due to go stale Tuesday 09:00. Built now, `CashPositionBecameStale`
fires on Tuesday at 09:00. After ratification, if the account's cap is 36 h, the policy version changes, the due time is
recomputed to Tuesday 21:00, and the Tuesday 09:00 job is ignored as obsolete.

**Options.**

| Option | Consequence |
|---|---|
| a. Build now on the interim guard | The mechanism is ready; only the function returning the due time changes after ratification (it reads the ratified policy instead of `as_of + 24h`). Risk: none beyond the guard already enforced. |
| b. Wait for ratification | No stale event until then; dashboards and consumers learn about staleness only on recalculation. |

**Recommendation.** (a).

**Until decided.** TR-04 waits; nothing else is affected.

Decision: answered by CTO directive ZS-FIN-CTO-002 R2 (2026-12-19): option (a). Build TR-04 on `as_of + 24h`; persist
the due time, source and policy version; durable outbox and version-fenced timers; recompute on source, policy, calendar
or account changes; age is still checked on every command; timers notify, never authorize. Built 2026-12-19 (tracker
TR-04, treasury B39).

## R3. Owner for the BNK-03 side of T2 and T7

**Situation.** T7 (a P0 in the directive): BNK-03 must quarantine a balance observed more than 120 seconds in the
future, alert, and audit existing records without deleting them. T2: BNK-03 must normalise each balance to an
observation time in UTC from a certified bank profile. Treasury has done its side (it never treats a future-dated
balance as current). The rest is in banking-connector-svc, which treasury engineering does not own.

**Complications.** The certified bank profile (time zone, statement cut-off per bank) is configuration nobody maintains
yet; T2 cannot be finished without an owner for it as well. Records already ingested with a future date must be audited,
not deleted (no hard delete is a platform rule).

**Options.** (a) The banking-connector-svc owner builds both. (b) Treasury engineering builds them in
banking-connector-svc, with that owner reviewing.

**Recommendation.** (a); (b) is acceptable if the owner has no capacity, with their review.

**Until decided.** Future-dated balances are stored as received; treasury refuses to act on them.

Decision: ____________  Decided by: ____________  Date: ______

## T8. When a cross-entity transfer's journal and intercompany pairing are posted

**Deciders:** Accounting, Treasury.

**Situation.** Execute posts the source journal and pairs intercompany right after BNK-06 reports SUBMITTED, before
settlement. The transfer completes only when BNK-07 reports SETTLED. ZS-SVC-E-001 §8: submitted "May recognize
in-transit/clearing only where approved accounting policy and evidence support it"; settled "Apply settlement
consequence".

**Example.** Entity A sends 10,000 to entity B on Monday. The journal and the intercompany receivable/payable are posted
on Monday; the bank settles on Wednesday. If Monday's posting credits cash, the books show settlement two days early.

**Options.**

| Option | Consequence |
|---|---|
| a. Keep posting at submission, as an approved in-transit policy naming the clearing account | Needs Accounting to approve an in-transit account per entity; a return (T9) must reverse it |
| b. Post only on settlement | Simplest reading of "initiation does not equal settlement"; books lag the bank instruction until settlement |
| c. Post in-transit at submission, reclassify on settlement | Most accurate; two postings per transfer and a reclassification step to build |

**Recommendation.** (b), unless Accounting approves an in-transit account, in which case (c).

**Until decided.** Posting at submission continues as built.

Decision: ____________  Decided by: ____________  Date: ______

## T9. The correction when a posted transfer is returned

**Deciders:** Accounting, Treasury, Intercompany.

**Situation.** A BNK-07 RETURNED or CANCELLED moves a posted transfer to RETURNED. Its journal and intercompany entry
stay as posted; no reversal is raised. A resubmission then posts new ones. Spec: "Create return/reversal business event
and accounting correction; do not rewrite prior history".

**Example.** Monday's journal and intercompany entry are posted; the bank returns the payment on Tuesday. The books still
show the movement unless someone reverses it by hand, and a resubmission doubles it.

**Options.**

| Option | Consequence |
|---|---|
| a. Treasury requests a reversal journal (general-ledger-svc) and an intercompany reversal (intercompany-accounting-svc), referencing the originals | Automatic and auditable; needs both services' reversal commands wired and idempotent |
| b. A manual correction queue for Accounting | Less build; relies on people, and the books are wrong until someone acts |

**Recommendation.** (a).

**Until decided.** Returns leave the original postings in place; Accounting must correct by hand.

Decision: ____________  Decided by: ____________  Date: ______

## T10. A settled transfer later reported returned

**Deciders:** Treasury, Accounting, Banking.

**Situation.** COMPLETED is terminal. A BNK-07 RETURNED for a COMPLETED transfer is quarantined and the transfer is not
changed; Operations see it in the inbox quarantine.

**Example.** A transfer settles on Monday and completes. On Thursday the receiving bank returns the funds.

**Options.**

| Option | Consequence |
|---|---|
| a. A new state after COMPLETED (for example REVERSED) | Rewrites the meaning of a completed transfer; every consumer of "completed" must handle it |
| b. A separate return record linked to the completed transfer, which stays COMPLETED | History is not rewritten; the return has its own evidence and correction |
| c. Manual handling only | No build; relies on the quarantine being watched |

**Recommendation.** (b).

**Until decided.** Such reports are quarantined for manual handling.

Decision: ____________  Decided by: ____________  Date: ______

## T11. Accounts in other currencies in a cash position

**Deciders:** Treasury, Controller.

**Situation.** A cash position is calculated for one entity in one reporting currency. Accounts in any other currency are
left out without a trace: no translated amount, no list of what was left out, and the rate version is always empty.
BNK-08 lists "approved FX rates/source/version" as server-resolved and "FX rate version missing" as a negative path.

**Example.** Entity A reports in USD and holds 1,000,000 USD and 500,000 EUR. Today its cash position is 1,000,000; with
EUR translated at 1.10 it would be 1,550,000, and nothing says EUR was left out.

**Questions and recommendation.**

| Question | Options | Recommendation |
|---|---|---|
| Rate source | REF-03 approved rates (as FX exposure already uses); general-ledger-svc FX resolution; other | REF-03, so treasury has one rate source |
| Rate type | SPOT at the position's as-of; latest closing rate | SPOT at as-of |
| Rounding | Reporting currency's minor units (half away from zero); four decimals, round for display only | Minor units, from currency-registry-svc |
| Missing rate | Leave the account out and mark the position partial; refuse to calculate | Partial, listing what was left out |
| Stale rate (older than a day) | Use and mark stale; leave out | Use and mark stale |
| Evidence | One rate version per snapshot; rate and version per account line | Per line |

**Complication.** Refusing on a missing rate would stop every cash position for an entity with one exotic account;
partial keeps the figure usable but must never be shown as complete.

**Until decided.** Other-currency accounts stay out; the safe step available now is to list them on every snapshot.

Decision: ____________  Decided by: ____________  Date: ______

## T12. Restricted cash

**Deciders:** Treasury, Controller, Security.

**Situation.** `restricted_amount` is typed by the caller. If omitted, restricted cash counts as freely available, and
the restricted figure is visible to anyone who can view positions. BNK-08 lists "Restricted cash counted as freely
available" as a negative path and has a `restricted.cash.read` permission that is not registered.

**Example.** Entity A holds 2,000,000 USD, of which 300,000 is pledged to a lender. A caller who omits the figure gets
2,000,000 available, and anyone who can see positions sees the pledge.

**Questions and recommendation.**

| Question | Options | Recommendation |
|---|---|---|
| Source of truth | Flag and amount on the bank account (BNK-01); restriction records with dates and evidence; ledger accounts classified restricted | Restriction records on BNK-01: amount, currency, effective dates, reason, evidence |
| Who records and approves | One person; maker-checker | Maker-checker |
| Who may see the amount | Anyone with positions view; a separate permission per entity | `TREASURY_RESTRICTED_CASH_READ`; others see available cash only |
| Until records exist | Caller may still supply the figure; mark positions with unknown restrictions partial | Caller-supplied figure, removed once records exist |

**Complication.** Restrictions change over time (a pledge released mid-month), so records need effective dates; a flag
on the account cannot show what was restricted on a past date.

**Until decided.** The caller-supplied figure stays.

Decision: ____________  Decided by: ____________  Date: ______

## T13. What a treasury transfer is, beyond its subject

**Deciders:** Treasury, CFO, Banking, Operations.

**Situation.** BNK-09 requires a transfer type, a requested FX/rate basis, and server-resolved cut-off, provider
capability and FX/fee quote. Built: value date and purpose, both bound into approval. A transfer whose currency differs
from either account is refused. There is no type, rate, cut-off check or fee.

**Example.** On 17 December at 16:30 a treasurer moves 2,000,000 USD to the payroll account for value today. If the
bank's same-day cut-off is 15:00, the bank rejects it or pays tomorrow, and payroll is funded a day late; nothing warns.

| Part | Questions | Recommendation | Complication |
|---|---|---|---|
| T13a Types | Which types (sweep, intercompany funding, pooling, deposit placement, debt repayment)? Does a type change limits, accounts, posting, pairing? Who maintains the list? | A small fixed list as reference data, recorded and bound into approval; changes nothing else until a rule per type is decided | A type that changes posting or limits needs those rules decided too |
| T13b Cross-currency | Needed at launch? Dealt or indicative rate? Quote fixed before approval, and for how long? Approved amount is debit or credit? FX gain/loss at execution? | Keep refusing until a quote source exists; then approval binds quote id, rate, both amounts and expiry | Needs a dealing or FX provider integration that does not exist |
| T13c Cut-off | Source: versioned calendars (T3) or BNK-06 provider answers? After cut-off: refuse, or roll to next day with new approval? Forward-dated: send now or hold? | Resolve at create and execute; never move a date silently; after cut-off refuse | Calendars need an owner (see T3) |
| T13d Fees | Quote shown and approved? Who bears it? Part of the liquidity check? | Record the charge bearer and bind it into approval; count quoted fees once a quote source exists | No fee quote source yet |

**Until decided.** No type, no cross-currency, no cut-off check, no fee.

Decision: ____________  Decided by: ____________  Date: ______

## T14. May one person both approve and authorize a cross-entity transfer?

**Deciders:** Treasury, Controller.

**Situation.** A cross-entity transfer needs an approval and then an authorization, each by someone with permission in
both entities. The maker can do neither (enforced in the database). The approver and the authorizer may be the same
person. BNK-09: "cross-entity transfers may require dual-entity/controller approval".

**Example.** Priya creates a 5,000,000 USD transfer from entity A to entity B. Arjun approves it and, a minute later,
authorizes it. Two people touched it, but one made both control decisions.

**Options.**

| Option | Consequence |
|---|---|
| a. Authorizer must differ from approver and maker | Three people per transfer; small teams may need more permission holders |
| b. As (a), and the authorizer must belong to the receiving entity or be a group controller | Strongest; needs roles per entity, which do not exist yet |
| c. As today | One person besides the maker can move money between entities |
| d. (a) only above an amount threshold set by policy | Fewer people for small transfers; needs a threshold per tenant |

**Recommendation.** (a) now, enforced in the service and by a database trigger; (b) once roles per entity exist.

**Until decided.** Approver and authorizer may be the same person.

Decision: ____________  Decided by: ____________  Date: ______

---

# Payments

## P1. Second approver for resolving an ambiguous payment (BNK-06, tracker PY-03)

**Deciders:** Treasury Operations, Controller.

**Situation.** When the provider does not answer a payment submission, the attempt is left PENDING_UNKNOWN. An operator
then says what happened: "it was submitted" or "it was rejected before submission". Since PY-03 (2026-12-18) that
assertion needs an evidence
reference and, for "submitted", the provider's payment id. The person who created the payment may not make it, and the
outcome is published to payment-status-svc. One person can still make it alone.

**Spec.** BNK-07: "manual finality override requires exceptional controlled workflow and evidence; same actor should not
create payment and manually assert final settlement." It does not say whether "exceptional controlled workflow" means a
second person.

**Example.** A EUR 2,000,000 supplier payment times out. An operator marks it "submitted" from a provider ticket. If the
provider never received it, the supplier is not paid and nothing retries it. If the operator marks it "rejected" and it
had been received, a retry pays the supplier twice.

**Options.**

| Option | Consequence |
|---|---|
| 1. One resolver with evidence (built) | Fast; one mistaken or dishonest person can cause a missed or double payment |
| 2. Two people for every resolution: one proposes, a second confirms before the outcome is published | Safest; every timeout waits for a second person, including small ones |
| 3. Two people above an amount threshold set by policy (runtime configuration per tenant, never hardcoded), one below | Proportionate; needs a threshold per tenant and a currency rule for comparing amounts |

**Recommendation.** Option 3.

**Until decided.** Option 1 stays in force.

Decision: answered by CTO directive ZS-FIN-CTO-002 P1 (2026-12-19): option 2, two people for every PENDING_UNKNOWN
resolution whatever the amount. An independent resolver proposes with evidence; a second authorized reviewer, neither the
maker nor the proposer, confirms; an inconclusive case stays unknown; the outcome is published once, only after
confirmation, with a payload digest. Built as PY-03 (payment-initiation-adapter B17, migration 000012); evidence checked
against the provider and the escalation queue remain (PY-04/PY-05).

---

# Period close

## C1. Who counts as a preparer of a period close (ACC-14, tracker PC-02b)

**Deciders:** Controller, Finance Controls.

**Situation.** ACC-14 §17: "close certifier independent from preparers where required". Since PC-02 (2026-12-18) the
person who hard-closes a period must differ from who soft-closed it and who moved it into close review; the person who recloses it must
differ from who requested and who approved the reopen. Two other kinds of people shape a close and are not checked.

**Example.** A controller excludes a bank account from the close's reconciliation requirement ("dormant, immaterial"),
which needs only their own approval. The same controller then hard-closes the month. The close passed partly because of
their own waiver.

**Questions.**
- (a) Must whoever approved a bank-account exclusion, or removed a checklist control, that the close relies on differ
  from the close certifier?
- (b) Must the certifiers of the bank reconciliations and subledger controls the close relies on differ from the close
  certifier?

| Option | Consequence |
|---|---|
| (a) yes | Closes the self-waiver path; all data is inside financial-close, so it is simple to build |
| (b) yes | Stronger; needs bank-reconciliation-svc and financial-control-svc to return the certifying principal (a cross-service contract change) |
| Neither | The self-waiver path stays open |

**Recommendation.** (a) yes, for every close; (b) later, together with the reliance contracts.

**Until decided.** Neither is enforced.

Decision: answered by CTO directive ZS-FIN-CTO-002 C1 (2026-12-19): both (a) and (b); build (a) now, extend the reliance
contracts for (b) before protected close; fail closed when identities are unavailable; no self-waiver. (a) is built as
PC-02b (financial-close B43); (b) is tracker PC-02c.

---

# ACC-06 subledger controls (tracker PC-05)

Register entry: financial-close `SPEC_DEVIATIONS.md` A2. D1 and D2 are one design question in two parts; D3 and D4 can
be answered independently.

### The problem

ACC-06 (Subledger Control, R2R spec §9) compares a subledger with its GL control account. Today, for AP and AR, it sums
a live list of invoices (no date cut-off) and compares the sum with the trial balance of the period.

**Example.** On 15 November an accountant runs the October AP control. The AP side includes every invoice entered up to
15 November; the GL side stops at 31 October. The run reports a break that is not a break, or a match that hides one.
Even with the dates aligned, one missing invoice and one duplicated invoice of the same amount cancel out, and the totals
still match.

What the documents require:

- R2R §9 ACC-06: inputs are "subledger totals/populations … cutoff watermark"; "Matching totals alone insufficient if
  population assertion fails"; evidence must "Freeze population/watermark"; negative paths "Totals match but
  missing/duplicate items" and "Late item after cutoff".
- R2R §9 ACC-06 also says ACC-06 owns "AccountingControlRun, **population snapshot references**, variance, exception and
  certification state", and lists the "**ZS-CONTROL engine**" among its dependencies.
- Reconciliation Control Framework §9: "Every reconciliation must identify the exact records tested. Headline totals
  without a defined population are insufficient." It needs a source watermark, the population definition, the record
  identity set, control totals, a hash, a late-data rule and documented exclusions.

### What already exists

- **Population contract** (`docs/architecture/control-population-contract.md`). AP, AR and GL serve
  `GET /v1/control-populations/{population}` with a period cut-off, a watermark, declared totals and decimal amounts:
  `open-invoices` (AP, AR) and `account-postings` (GL).
- **ZS-CONTROL engine** (financial-control-svc). It runs **FIN-CTRL-001 "AR subledger to GL"** and **FIN-CTRL-002 "AP
  subledger to GL"** on those populations. It freezes every record with its watermark and hash, matches item by item,
  raises exceptions, reperforms, certifies, and re-checks the watermark for late data after certification. Its close
  gate is already wired into period close (`FINCTRL_CLOSE_GATE_MODE`, off by default).
- **ACC-06** (financial-close-svc) runs its own, weaker AP/AR comparison. Since PC-04 (2026-12-19) it also has its own
  exception, resolution, reperformance and certification lifecycle.

So the platform has two AR/AP-to-GL controls, and the weaker one is the one ACC-06 records.

## D1. Where the AP/AR population is frozen

**Deciders:** CTO.

| Option | What it means | Consequences and complications |
|---|---|---|
| **a. The engine freezes it** (recommended) | An ACC-06 AP/AR run asks the engine to run FIN-CTRL-001/002 for the entity and period, then stores the engine run id, the population references (side, source watermark, row count, totals, hash) and the result | One matching engine; matches how the spec reads. ACC-06 AP/AR runs then depend on financial-control-svc being up (they fail closed when it is not). The engine's definitions must exist and be approved for each entity first, and the person running the control needs the engine's execute permission and the source read permissions (see D4). Needs D2 answered. |
| b. ACC-06 freezes its own copy | ACC-06 reads the population contract itself and stores every record, watermark and hash | Self-contained in financial-close, but a second copy of the engine's freeze, matching and late-data logic (about a week of work), and a standing risk that ACC-06 and FIN-CTRL-001/002 give different answers for the same period |
| c. Cut-off only | ACC-06 asks the same endpoints for totals at the period cut-off | Small; fixes the wrong-period comparison. Freezes no records, so it does not meet the framework's §9, and missing or duplicated invoices still cancel out |

**Recommendation.** (a): ACC-06 owns *references* to population snapshots and depends on the engine, which is the
component the framework gives the snapshot to; and it leaves one matching engine. (c) is a possible stop-gap if (a) must
wait, but it should not be presented as meeting the spec.

**Until decided.** ACC-06 AP/AR runs keep comparing live totals.

Decision: ____________  Decided by: ____________  Date: ______

## D2. Which lifecycle is the record

**Deciders:** CTO, Controller.

**Situation.** Both ACC-06 and the engine have exceptions, resolution, reperformance and certification. If an ACC-06 run
uses an engine run (D1 a), one break would otherwise be raised, resolved and certified twice.

**Example.** The October AR control finds a 4,500 difference. The engine raises an exception and ACC-06 raises one too.
An AR accountant resolves the engine's exception as a timing difference; a different accountant resolves ACC-06's as a
missing invoice. The controller certifies the engine run; someone else certifies the ACC-06 run. The auditor now sees
two explanations and two certifications for one break.

| Option | What it means | Consequences and complications |
|---|---|---|
| **a. The engine's lifecycle is the record** (recommended) | Exceptions are worked and the run is certified in the engine. The ACC-06 run mirrors the engine's result (MATCH becomes MATCHED; VARIANCE, PARTIAL or INDETERMINATE becomes EXCEPTION) and links to the engine run. ACC-06 certification of an AP/AR run requires the linked engine run to be certified; an ACC-06 reperformance asks the engine to reperform (the engine supports naming a prior run) | One explanation, one certification. ACC-06's own exception workflow is not used for AP/AR, so the close screens must send users to the engine's exceptions. ACC-06 keeps its own lifecycle for subledgers the engine does not cover (D3) |
| b. ACC-06's lifecycle is the record | The engine only freezes and matches; its exceptions and certification are not used for FIN-CTRL-001/002 | The engine's close gate would show FIN-CTRL-001/002 as uncertified, so enforcing it (D4) would block every close unless the engine learns that these runs are certified elsewhere (an engine change). Late-data re-checks after certification are engine features and would need re-implementing or bridging |
| c. Both, independently | Each side runs its own workflow | The example above: duplicate work and possibly conflicting outcomes on the same break |

**Recommendation.** (a).

**Until decided.** No change; ACC-06 keeps its own lifecycle for every subledger.

Decision: ____________  Decided by: ____________  Date: ______

## D3. Subledgers with no population

**Deciders:** CTO (owners), Controller (what close may accept).

**Situation.** The population contract has no balance population for asset net book value, inventory value or project
revenue (only `depreciation-run-postings` and `stock-count-lines`), and the engine has no control for them. ACC-06 runs
for these subledgers compare live totals, as AP and AR do today.

**Complications.** A balance "as of the period end" needs history: asset net book value at 31 October needs the
depreciation recorded up to that date, and inventory value at a past date needs valuation history. Whether each service
keeps enough history to answer for a past date has not been checked; if not, the work is larger than an endpoint.

| Option | Consequences |
|---|---|
| **a. Owners build populations; close proceeds meanwhile** (recommended) | asset-management-svc, inventory-management-svc and project-accounting-svc each publish a cut-off balance population, and the engine gains the matching controls. Until then ACC-06 keeps measuring as today, each run records "population not asserted", and close readiness shows that the result rests on totals only |
| b. As (a), but close is blocked for these subledgers until populations exist | Meets the framework strictly; every entity with fixed assets, inventory or projects cannot close until three services are extended |
| c. Accept totals-only permanently | No build; does not meet the framework's §9 |

**Ask.** Confirm (a), (b) or (c), and name the owner of each of the three populations.

**Until decided.** ACC-06 keeps measuring these subledgers on live totals, with no marker.

Decision: answered by CTO directive ZS-FIN-CTO-002 D3 (2026-12-19): option B for mandatory subledger controls; the owning
services build cut-off populations (asset-management-svc, inventory-management-svc, project-accounting-svc). Meanwhile
the existing total comparison is only a diagnostic marked POPULATION_NOT_ASSERTED, never certified and never satisfying a
required control; no hard close for a missing required population; soft close unaffected. The marker and the refusals are
built as PC-05 D3 (financial-close B42); the populations are their owners' work.

## D4. Enforcing the engine's close gate

**Deciders:** CTO, Controller.

**Situation.** financial-close already asks the engine's close gate before closing a period, but only when
`FINCTRL_CLOSE_GATE_MODE=enforce`; the default is off. With it off, a period can close while FIN-CTRL-001/002 are failing
or were never run.

**Prerequisites per entity before enforcing** (otherwise every close for that entity is blocked):
1. The engine's catalogue is seeded for the entity (FIN-CTRL-001/002 and the other close-gating controls), with its AR,
   AP and cash control accounts.
2. Each control's rule version, tolerance and materiality are approved by an independent approver (the engine refuses
   to run on an unapproved rule).
3. The people who run the controls hold the engine's execute permission and the source read permissions
   (`AR_CONTROL_POPULATION_READ`, `AP_CONTROL_POPULATION_READ`, `GL_CONTROL_POPULATION_READ`) in authorization-svc;
   the population contract records that these were not seeded.
4. The controls are actually run and certified for the period being closed.

| Option | Consequences |
|---|---|
| a. Enforce everywhere now | Blocks every close until the prerequisites are met for every entity |
| **b. Enforce per entity once its prerequisites are met** (recommended) | Gradual and safe; needs a rollout list per entity. The flag is per deployment today, so per-entity enforcement means either one deployment-wide switch after all entities are ready, or a small change to read the mode per entity |
| c. Leave off | FIN-CTRL failures never block close; ACC-06's totals-only check is the only subledger gate |

**Recommendation.** (b), with an owner for the rollout list.

**Until decided.** The gate stays off.

Decision: ____________  Decided by: ____________  Date: ______

### Meanwhile (D1 to D4)

ACC-06 AP/AR runs keep comparing live totals; register entry A2 and tracker row PC-05 stay open. PC-04 (a broken
control cannot be cleared by running it again) is unaffected by any answer here.

---

# Accrual and prepayment schedules (tracker PC-06a)

Register entry: financial-close `SPEC_DEVIATIONS.md` A3 and B41.

### The problem

An accrual (ACC-07) or prepayment (ACC-08) is spread over a fixed number of periods: 1,200 over 12 months is 100 a
month. Since PC-06 (2026-12-19) a change to the total or the number of periods is only a request; a second person
approves it, and the approval gives the schedule a new version. Each recognized month records which version its amount
came from. R2R §11 requires: "Schedule version change cannot rewrite recognized history; rounding residual handled by
explicit policy", and "Material manual schedule changes require independent approval". Two things the spec leaves to
the business are not decided.

## S1. How a schedule is re-spread after some periods are recognized

**Deciders:** Accounting, Controller.

**Situation.** Before PC-06 an amendment recomputed every month from the new totals and ignored what was already
recognized, so the schedule never reached its new total (A3). PC-06 closed that by refusing any amendment once a month
is recognized (409 `schedule_has_recognized_periods`). That is safe but strict: a real change of estimate halfway
through a schedule cannot be entered at all; the user must cancel the schedule and create a new one by hand.

**Example.** 1,200 over 12 months, 3 months recognized at 100 (300). The estimate rises to 2,400 over the same 12 months.

| Option | The remaining 9 months | Consequence |
|---|---|---|
| **a. Remaining balance, prospective** (recommended) | (2,400 − 300) / 9 = 233.33; the last month takes the rounding residual (233.36) | Past months untouched; the change of estimate is spread forward (the usual treatment of a change in accounting estimate, IAS 8). Simple to build |
| b. Catch-up in the month of change | Month 4: 200 + 300 catch-up = 500; months 5 to 12: 200 | The schedule looks as if it had always been 2,400; one large month. Needs a catch-up line and its own explanation |
| c. Keep refusing | None: the amendment is refused | No build. Users cancel and re-create schedules, which loses the link between the old and new terms |

Also to confirm: the rounding residual goes to the last period (today's rule, applied to every schedule).

**Recommendation.** (a), residual to the last period.

**Until decided.** An amendment of a schedule with any recognized month is refused. If a month was recognized from the
old terms at the same moment an amendment was approved (a narrow race the database records honestly), further
recognition of that schedule is refused with 409 `schedule_spread_undecided` until this is decided.

Decision: ____________  Decided by: ____________  Date: ______

## S2. Which amendments are "material" and need a second approver

**Deciders:** Finance Controls, Controller (R2R §29 lists "Journal classes requiring maker-checker/dual approval" as a
controlled open decision for Finance Control and Product, "risk/materiality matrix"; the control framework assigns
"Materiality methodology and thresholds" to Finance Controls/Controller/Audit).

**Situation.** §11 asks for independent approval of *material* manual schedule changes. No materiality threshold is
defined anywhere, so PC-06 requires a second approver for every amendment.

**Example.** A 15.00 correction to a 12,000 prepayment needs a second person, the same as a 10,000 change.

| Option | Consequence |
|---|---|
| **a. Every amendment approved by a second person** (recommended until a threshold exists) | Safest; a little more work for small corrections. This is today's behaviour |
| b. A per-entity threshold (an amount, a percentage of the schedule total, or both) below which the requester's change applies alone | Less approval work; needs the threshold as versioned, approved per-entity policy data, read by the server at request time, never typed in by the requester |
| c. A risk matrix by schedule type and amount | Most precise; needs the §29 matrix first |

**Recommendation.** (a) now; (b) once Finance Controls publishes the entity thresholds.

**Until decided.** Every amendment needs an approver other than the requester.

Decision: ____________  Decided by: ____________  Date: ______
