# Decisions requested from the CTO (round 3)

Date: 2026-12-21 (Q13–Q19, earlier open decisions, added the same day). From: Phase 3 financial engineering
(treasury, payments, financial close, general ledger, bank reconciliation). For: Global CTO.

Follows ZS-FIN-CTO-002 v1.2 (round 2, `ZoikoSuite Financial Engineering Round 2 CTO Decision Directive.docx`, this
folder). That directive set the rules for transfer types, cut-off and fees (T13a–d) and for correcting a returned
transfer (T9). Building them showed choices the directive does not make: Q1–Q12. Q13–Q19 are earlier decisions that are
still open: two round-2 items the directive did not answer (S1, S2), three tracker rows blocked on owners since before
round 2, interim choices recent rows made that need ratifying, and owner sign-offs on built bank-reconciliation work. Each item can be
decided from this document alone; background is in `docs/architecture/phase3-financial-engine-tracker.md` (rows TR-15b,
TR-05d) and `docs/architecture/treasury-open-decisions.md` (T9, T13).

**Answered (2026-12-21):** CTO directive ZS-FIN-CTO-003 v1.0
(`ZoikoSuite_Financial_Engineering_Round_3_CTO_Decision_Directive.docx`, this folder), as technical decisions; each
still needs its named owners' scoped sign-off in the decision register before anything is enabled, and none of Q1–Q19
counts as signed from the directive alone. Outcomes:

| # | Outcome | What changes from the recommendation |
|---|---|---|
| Q1 | Amended to B | All five types OFF by default; SWEEP first, INTERCOMPANY_FUNDING only with authority, route, limits, mappings and legal/tax evidence; untyped drafts re-classified and re-approved |
| Q2 | Accepted with safeguards | Ownership from the account master; checks at creation and release |
| Q3 | Amended to A | APPROVED_AWAITING_RELEASE; manual release by a distinct executor; no scheduler; disable the early-send path now |
| Q4 | Recommendation rejected | No real dispatch at all until a certified calendar exists (banking-connector-svc owns it) |
| Q5 | Accepted A, amended | Caps by route/bank/rail/entity/currency/amount band/bearer/window, approved by CFO or an independent checker |
| Q6 | Accepted B | Same bank is not evidence of zero fees; certified zero-fee routes only |
| Q7 | Amended | OUR/SHA/BEN mapped to rail codes; QUOTED/CAPPED/CERTIFIED_ZERO; reserve principal plus max payer debit once |
| Q8 | Amended | GL posting event gains corrects_journal_id and original line allocations; residual locked per line and currency |
| Q9 | Amended | Reverse the original journal lines, never re-resolve mappings; fee and FX on their own mappings; net-only evidence infers no gross |
| Q10 | Amended | Correction entry linked to the original pair; ≤ uncorrected principal; partial success stays incomplete |
| Q11 | Amended | A closed period goes to the Controller; never moved automatically to the open period |
| Q12 | Accepted with safeguards | Short-lived treasury workload credentials, narrow audience and scope |
| Q13 | Accepted A, qualified | Straight-line estimate changes only; otherwise the Controller decides |
| Q14 | Accepted A | Every amendment needs an independent approver |
| Q15 | Accepted B | Reperformance required before certifying an EXCEPTION run, from a cut-over |
| Q16 | Accepted B with containment | Stop new raw codes now; inventory; reject at cut-over |
| Q17 | Pilot approved, provider not named | Treasury/Banking submit a provider matrix and contract; sandbox first |
| Q18 | Not ratified en bloc | TR-08 conditional/accepted; **TR-16b date rejected** (hold PENDING_ACCOUNTING until bank value date, TR-05c); TR-05e dispute amended (governed successor), evidence versions accepted |
| Q19 | Conditional ratification proposed | Owners must record sign-off; cadence EXPECTED_NO_STATEMENT/MISSING_STATEMENT; named period roles |

## How to answer

Each item ends with `Decision / Decided by / Date`. "Accept the recommendation", an option letter, or "ask <owner>" is
enough. Nothing below is built on an assumed answer. Until an item is decided, the behaviour under "Until decided"
stays; it is always the refusing or restricting one.

## Summary

| # | Question | Recommendation | Deciders | Blocks |
|---|---|---|---|---|
| Q1 | Which transfer types are enabled at launch, and who configures them | Sweep and intercompany funding on; pooling, deposit, debt off until configured by Treasury | Treasury, CFO, Legal | TR-15b |
| Q2 | Does a type restrict which accounts may be used | Yes: sweep same-entity only, intercompany funding cross-entity only | Treasury, Accounting | TR-15b |
| Q3 | What "save as draft" means for a forward-dated transfer | Approve now; Execute refuses until the value date and re-checks everything then | Treasury, Operations | TR-15b |
| Q4 | Cut-off before a calendar registry exists | Refuse a past value date (built); allow today and later; record "cut-off not verified" | Treasury, Operations, Banking | TR-15b |
| Q5 | Who approves the "conservative fee cap", and its form | A Treasury-approved fee-cap policy per route; the transfer binds the cap it used | Treasury, CFO | TR-15b |
| Q6 | With no fee source and no cap policy, is every transfer blocked | Yes for external routes; a same-bank own-account sweep may be certified zero-fee | Treasury, CFO, Banking | TR-15b, all transfers |
| Q7 | Charge bearer values and fee method | OUR / SHA / BEN; method QUOTED or CAPPED | Treasury, Banking | TR-15b |
| Q8 | How general-ledger-svc accepts a partial, linked correction of a treasury journal | New posting-event fields; GL owner builds | Accounting, GL owner | TR-05d |
| Q9 | Which accounts a return and a returned-transfer fee post to | Accounting maps two new keys per entity/book | Accounting | TR-05d |
| Q10 | How intercompany-accounting-svc corrects a paired entry | A correction entry linked to the original; intercompany owner builds | Intercompany, Accounting | TR-05d |
| Q11 | Which period a correction posts to when the original period is closed | The return's value-date period if open, else the current open period, referencing the original | Controller, Accounting | TR-05d |
| Q12 | The service identity treasury posts corrections (and settlement journals) with | A workload identity granted GL posting and intercompany entry only for treasury sources | Security, Accounting | TR-05d, TR-05b |
| Q13 | (round 2 S1, unanswered) How a schedule is re-spread after some periods are recognized | Remaining balance over the remaining periods; residual to the last | Accounting, Controller | PC-06a |
| Q14 | (round 2 S2, unanswered) Which schedule amendments need a second approver | Every one, until Finance Controls publishes entity thresholds | Finance Controls, Controller | PC-06a |
| Q15 | Must an EXCEPTION control run be reperformed before it is certified | Yes, from a cut-over date; explained timing items move into the reperformance | Accounting, Finance Controls | PC-04a |
| Q16 | May a journal post to an account code the chart of accounts has never registered | No: block, after measuring real usage and registering the close configuration's codes | Accounting, GL owner, Controller | PC-13 |
| Q17 | Which bank or PSP is connected first, and under what contract | One provider in sandbox end to end before any production claim | Treasury, Banking, Security | PY-05, PY-04, PY-02 |
| Q18 | Ratify interim choices made in TR-08, TR-16b and TR-05e | Ratify as built | Controller, Treasury, Accounting | Production enablement of those rows |
| Q19 | Owner sign-off of built bank-reconciliation controls (BR-17f, h, j) and two open points | Sign as built; set a reconciliation cadence; refuse partial clearance for now | Accounting, Finance Controls, financial-close owner | BR-17f, BR-17h, BR-17j |

---

## Q1. Transfer types enabled at launch, and who configures them (T13a)

**Directive.** "Governed fixed reference types: sweep, intercompany funding, pooling, deposit placement, debt repayment
… Enable only explicitly configured types with accounting, legal authority, bank compatibility and limits; unqualified
pooling/debt/deposit routes disabled. No generic type to bypass controls." Also: "secure core same-currency flow …
first; add FX, pooling … only after evidence and policy gates."

**Not decided.** Where the configuration lives, who maintains it, and what is on before anyone configures anything.
No type configuration exists today; every transfer is created without a type.

**Options.**
- (a) SWEEP and INTERCOMPANY_FUNDING enabled for every tenant; POOLING, DEPOSIT_PLACEMENT, DEBT_REPAYMENT refused until
  Treasury enables them per tenant (and legal entity) in a versioned type register with its accounting, legal-authority,
  bank and limit evidence.
- (b) All five refused until configured. No transfer can be created until each tenant is configured.
- (c) Configuration in the platform configuration service (ZS-SVC-AA-001) instead of a treasury register.

**Recommendation.** (a), with the register in treasury-svc (maker-checker, versioned, like the restriction register of
TR-09). The register version is bound into approval with the type, as T13a requires ("applicable rule version").

**Until decided.** Transfers have no type; nothing changes.

Decision: ____________  Decided by: ____________  Date: ______

## Q2. Does a type restrict the accounts

**Not decided.** T13a binds the type to approval but does not say whether a type limits which accounts may be used.

**Recommendation.** Yes, checked at create and again at execute: SWEEP only between two accounts of the same legal
entity; INTERCOMPANY_FUNDING only between different legal entities of the group; the others as their configuration
says. Same-entity versus cross-entity stays derived from the accounts, never chosen.

Decision: ____________  Decided by: ____________  Date: ______

## Q3. What "saved as drafts" means for a forward-dated transfer (T13c)

**Directive.** "Forward-dated instructions may be saved as drafts unless an approved scheduling contract governs release
and revalidation."

**Built today.** A transfer with a future value date is approved and, at Execute, sent to the payment provider at once.

**Options.**
- (a) The transfer may be approved now (approval binds the value date); Execute refuses with `value_date_not_reached`
  until the value date, then re-checks accounts, liquidity, restrictions, balance age and approval as it does today.
- (b) The transfer stays DRAFT until the value date and is approved only then.
- (c) Keep sending at once until a scheduling contract exists.

**Recommendation.** (a). Nothing reaches the bank early, and the release re-validates everything, which is what a
scheduling contract would require.

**Until decided.** Sent at once (as built), recorded as an open deviation.

Decision: ____________  Decided by: ____________  Date: ______

## Q4. Cut-off before calendars exist (T13c)

**Directive.** "Resolve versioned rail/bank cutoff and eligibility at creation and dispatch, including timezone,
holiday and provider capability. Reject unsupported or expired dates; never silently roll."

**Not decided.** The calendar registry (T3) is not built; its owner is banking-connector-svc or Operations (round-2 R3).
Treasury can refuse a past value date (built, TR-15) but cannot know today's cut-off or holidays.

**Recommendation.** Until the registry exists: refuse a value date before today (as built), accept today and later,
and record on the transfer that cut-off was not verified, so a later reconciliation can find them. Once the registry
exists, check at create and at Execute and refuse after cut-off.

Decision: ____________  Decided by: ____________  Date: ______

## Q5. The "separately approved conservative fee cap" (T13d)

**Directive.** "Bind fee method, charge bearer and maximum debit to approval. Reserve known fees once; where final fee
uncertain require separately approved conservative fee cap, otherwise block."

**Not decided.** Who approves the cap and in what form: the transfer's own approver, or a standing policy.

**Options.**
- (a) A fee-cap policy per route (bank, rail, currency, charge bearer), approved by Treasury with maker-checker and
  versioned; a transfer takes the cap from it and binds the cap and policy version into its approval.
- (b) The maker types a cap on each transfer and the approver approves it with the transfer.

**Recommendation.** (a): "separately approved" reads as approval apart from the transfer, and a per-transfer cap
invites a cap of zero.

Decision: ____________  Decided by: ____________  Date: ______

## Q6. With no fee source and no cap policy, is every transfer blocked (T13d)

**Directive.** "… otherwise block. No assumed zero fees, except certified zero-fee route."

**Consequence.** No fee-quote source and no cap policy exist. Applied as written, every new transfer is refused until
Q5's policy is configured.

**Options.**
- (a) Block, as written.
- (b) Block, except routes certified zero-fee (for example a book transfer between two accounts at the same bank),
  certified by Treasury and Banking in the same register.
- (c) Do not block until the policy exists; record the gap.

**Recommendation.** (b).

Decision: ____________  Decided by: ____________  Date: ______

## Q7. Charge bearer and fee method values (T13d)

**Recommendation.** Charge bearer OUR, SHA or BEN (as in SWIFT field 71A); fee method QUOTED (a provider quote, once a
source exists) or CAPPED (Q5). Both bound into approval; a change needs a new approval. Liquidity reserves amount plus
the cap once (T13d "Reserve known fees once").

Decision: ____________  Decided by: ____________  Date: ______

## Q8. A partial, linked correction in general-ledger-svc (T9)

**Directive.** "If posted, investigate actual movement and reverse/reclassify affected journal and intercompany legs
under policy. Do not blindly reverse a cash debit without evidence funds returned. Handle partial returns, fees and FX
differences separately; no negative residual or duplicate correction. Reference original journal/line, amounts, return
ID, settlement evidence and policy." The Accounting Kernel (§11) allows an exact reversal
(`reversal_of_journal_id` + reason + authorization) or an adjusting journal.

**Built.** TR-05e records a verified return with its amount, value date and evidence. Treasury posted the paying
entity's journal through `POST /v1/postings/events` (mapping keys `TREASURY_TRANSFER_SOURCE` credit,
`TREASURY_TRANSFER_TARGET` debit). general-ledger-svc's `POST /journals/{id}/reverse` reverses a whole journal only;
the posting event has no field linking a new journal to the one it corrects.

**Recommendation.** general-ledger-svc's owner adds to the posting event: `corrects_journal_id`, `correction_type`
(`EXACT_REVERSAL` for a full return, `ADJUSTMENT` for a partial one), `correction_reason` and `evidence_ref` (the
return id); GL checks the referenced journal exists, is posted, is the same entity, and that corrections never exceed
it. Treasury posts one correction per verified return, idempotent on `source_event_id = treasury-return:<return_id>`.

**Until decided.** Verified returns stay VERIFIED; nothing is posted.

Decision: ____________  Decided by: ____________  Date: ______

## Q9. Accounts for a return and its fee (T9)

**Not decided.** A full return reverses the original lines. A partial return where the bank kept a fee needs a fee line.

**Recommendation.** Accounting maps, per entity and book: the returned amount to the reverse of the original keys, and
the fee to a new key `TREASURY_TRANSFER_RETURN_FEE` (bank charges). No mapping → GL refuses and the return stays
CORRECTION_PENDING with an alert (T9 "alert overdue correction and block close").

Decision: ____________  Decided by: ____________  Date: ______

## Q10. Correcting the intercompany pair (T9)

**Built.** Treasury pairs the paying entity's journal in intercompany-accounting-svc (`POST /v1/intercompany/entries`,
deduplicated on `source_journal_id`). Entries can be matched, disputed, resolved or closed; there is no correction or
reversal of an entry.

**Recommendation.** intercompany-accounting-svc's owner adds a correction entry linked to the original
(`corrects_entry_id`, amount up to the original's open amount, the correction journal as its source). The pair is
reconciled again with the correction.

Decision: ____________  Decided by: ____________  Date: ______

## Q11. The period a correction posts to (T9, T8)

**Directive.** "No mutation of closed-period journals: Controller decides authorized reopen or correction/restatement."

**Recommendation.** Post in the period of the return's value date if it is open; if it is closed, post in the current
open period with the original referenced (prospective correction), and flag it for the Controller. Never reopen
automatically.

Decision: ____________  Decided by: ____________  Date: ______

## Q12. The identity corrections are posted with (T9 "automate"; also TR-05b)

**Not decided.** T9 says to automate correction requests. Today every GL and intercompany call carries the human
principal who pressed Execute. An automatic correction (and the automatic settlement posting of TR-05b) has no human.

**Recommendation.** A workload identity for treasury-svc, granted by access-control only GL posting and intercompany
entry creation for treasury sources, with every request carrying the return id and the verifier as the accountable
person.

Decision: ____________  Decided by: ____________  Date: ______

---

# Earlier decisions still open

## Q13. How a schedule is re-spread after some periods are recognized (round 2 S1; tracker PC-06a)

**Deciders:** Accounting, Controller. Asked in round 2 as S1; ZS-FIN-CTO-002 does not answer it.

**Situation.** An accrual or prepayment schedule amended after some months were recognized used to be recomputed from
the new totals, ignoring what was already recognized, so it never reached its new total. PC-06 now refuses any
amendment once a month is recognized (409 `schedule_has_recognized_periods`): safe, but a real change of estimate
halfway through cannot be entered; the user must cancel and re-create the schedule, losing the link.

**Example.** 1,200 over 12 months, 3 months recognized at 100 (300). The estimate rises to 2,400 over the same months.

| Option | The remaining 9 months | Consequence |
|---|---|---|
| **a. Remaining balance, prospective** (recommended) | (2,400 − 300) / 9 = 233.33; the last month takes the rounding residual (233.36) | Past months untouched; the change of estimate is spread forward (IAS 8 change in estimate) |
| b. Catch-up in the month of change | Month 4: 200 + 300 catch-up = 500; months 5–12: 200 | One large month; needs a catch-up line and its explanation |
| c. Keep refusing | None | Users cancel and re-create schedules |

**Until decided.** Amending a schedule with a recognized month is refused.

Decision: ____________  Decided by: ____________  Date: ______

## Q14. Which schedule amendments need a second approver (round 2 S2; tracker PC-06a)

**Deciders:** Finance Controls, Controller. Asked in round 2 as S2; not answered.

**Situation.** The spec asks for independent approval of *material* manual schedule changes; no materiality threshold
exists, so every amendment needs a second approver.

| Option | Consequence |
|---|---|
| **a. Every amendment** (recommended until a threshold exists) | Today's behaviour; a 15.00 correction needs a second person like a 10,000 change |
| b. A per-entity threshold (amount and/or percentage), as approved versioned policy data read by the server | Less work; needs Finance Controls to publish thresholds |
| c. A risk matrix by schedule type and amount | Needs the R2R §29 matrix first |

**Until decided.** Every amendment needs an approver other than the requester.

Decision: ____________  Decided by: ____________  Date: ______

## Q15. Must an EXCEPTION control run be reperformed before certification (tracker PC-04a)

**Deciders:** Accounting, Finance Controls.

**Situation.** ACC-06's state model routes Exception → Reperformed → Certified. Since 2026-11-05 a run that ended in
EXCEPTION, once its differences are explained and the exception RESOLVED (for example timing items), can be certified
without being reperformed. PC-04 built reperformance (a broken control is reperformed from its frozen evidence, not
re-run).

**Example.** A bank-to-GL control finds a 4,000 difference: a payment booked on the 31st and cleared by the bank on the
1st. The preparer explains it as timing; today the run is certified with that explanation.

| Option | Consequence |
|---|---|
| a. Keep allowing certification of a resolved EXCEPTION run | Faster close; the explanation is the evidence; deviates from the spec's state model |
| **b. Require reperformance** (recommended, from a cut-over date) | `CertifyControlRun` refuses an EXCEPTION run; the explanation becomes the reperformance's evidence; runs certified before the cut-over stay as they are |

**Until decided.** Allowed (a), recorded as financial-close A1.

Decision: ____________  Decided by: ____________  Date: ______

## Q16. Posting to an account code the chart has never registered (tracker PC-13; general-ledger A9)

**Deciders:** Accounting, general-ledger owner, Controller.

**Situation.** The failure rules say an inactive or non-posting account blocks posting, but ACC-04 lets a code the chart
of accounts has never seen post (a bootstrap allowance). Posting events (`/v1/postings/events`, used by nine services)
are safe: they resolve accounts through mappings, which already refuse unregistered accounts. The exposure is the raw
`account_code` path of `CreateJournal`, whose one real caller is financial-close-svc (accrual, prepayment,
FX-revaluation and allocation entries configured with literal account codes). Since 2026-11-07 such postings are
observable (`registered=false` in eligibility answers), not blocked.

| Option | Consequence |
|---|---|
| a. Keep allowing; observe | No change; a mistyped code creates a balance on an account no report knows |
| **b. Block, after a cut-over** (recommended) | Measure usage from the observable signal, register every code financial-close configurations use in each tenant's chart, then refuse unregistered codes (`account_not_registered`) |
| c. Block now | Any close configuration with an unregistered code stops posting immediately |

**Until decided.** Allowed and observable.

Decision: ____________  Decided by: ____________  Date: ______

## Q17. The first bank or payment provider, and its contract (tracker PY-05; blocks PY-04 and PY-02)

**Deciders:** Treasury, Banking, Security.

**Situation.** There is no real bank or PSP integration. The payment adapter's default is a stub that never calls
anything external, and no deployment enables provider adapters. The chain from AP payment runs and treasury transfers
through BNK-06 (initiation) and BNK-07 (status) has only run against the stub. Consequences: status polling is
caller-attested, not a provider query (PY-04); a retry from an unknown outcome resends without asking the provider
(PY-02); manual finality accepts an assertion rather than provider evidence.

**Questions.** 1. Which provider (bank API, SWIFT gateway or PSP) and which rail first? 2. Who signs its contract and
certifies its sandbox? 3. Which security model (mTLS, signed callbacks, key custody)?

**Recommendation.** Choose one provider and rail; connect it in sandbox end to end (prepare, submit, ambiguous timeout,
callback, poll, settle, return) before any production claim; then build PY-04 (authenticated provider poll with durable
state) and close PY-02's resend-without-query.

**Until decided.** Stub only; nothing is claimed as production payment execution.

Decision: ____________  Decided by: ____________  Date: ______

## Q18. Ratify interim choices made in recent rows

**Deciders:** Controller, Treasury, Accounting. Each was built to the directive's words where they were clear, and the
safer reading where they were not; each is recorded in treasury SPEC_DEVIATIONS and reversible.

| Row | Interim choice | Alternative |
|---|---|---|
| TR-08 (B41) | Rounding half away from zero (T11: "Controller ratifies") | Half-even |
| TR-08 | A rate older than the freshness window (`FX_RATE_MAX_AGE_DAYS`) is excluded and listed, not shown as "indicative" (T11 permits indicative) | Show an indicative figure, labelled, never publishable |
| TR-08 | A REF-03 outage makes the position partial (shown, not publishable) rather than refusing the calculation | Refuse with 503 |
| TR-08 | With `FX_RATE_SOURCE_MODE` off, a multi-currency entity's position is partial and cannot be published | Allow publishing the reporting-currency part |
| TR-16b (B40) | A cross-entity journal's posting date is the UTC date BNK-07 reported settlement, until TR-05c brings the bank's value date | Wait for TR-05c |
| TR-05e (B42) | A disputed return is final; a new BNK-07 report of the same payment finds it rather than reopening it | A reopen command with its own approval |
| TR-05e | Evidence may be re-recorded before verification (each recording versioned); the verifier names the version | Evidence fixed at first recording |

**Recommendation.** Ratify as built.

Decision: ____________  Decided by: ____________  Date: ______

## Q19. Sign-off of built bank-reconciliation controls, and two open points (tracker BR-17f, BR-17h, BR-17j)

**Deciders:** Accounting, Finance Controls, financial-close owner.

**Situation.** Built to the earlier bank-reconciliation CTO directive, each behind a default-off flag, waiting for the
owners to record the decision before production enablement:
- **BR-17f** item clearing rules (D2): strictly-later clearing, certified origins only, no post-certification approval,
  no double counting; predecessor-chain completeness check (`BANKREC_REQUIRE_PREDECESSOR_CHAIN`).
- **BR-17h** governed supersession of a certified reconciliation (D3): request, independent approval, execution,
  successor certification under a fresh period grant; roles for the period authority still to be named.
- **BR-17j** certification authority evidence: the authorization decision recorded with each certificate.

**Open points.** 1. The reconciliation cadence: without it, a day with no statement and no run is invisible to the
predecessor-chain check. Recommendation: daily per active account, with "no statement received" recorded as its own
state. 2. Partial clearance of a reconciling item. Recommendation: refuse until Accounting defines it.

**Recommendation.** Sign as built; adopt the cadence; refuse partial clearance for now; name the period-authority roles.

Decision: ____________  Decided by: ____________  Date: ______
