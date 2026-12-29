# Treasury (BNK-08/BNK-09): decisions the specifications leave open

Status: CTO recommendations received 2026-12-17 (ZS-TR-CTO-001); owner ratification pending. Round 2 request (T1 to T7
ratification, TR-04 sequencing, BNK-03 owner, T8 to T14): `cto-decision-request-round-2.md`, 2026-12-18. Drafted 2026-12-16. Prepared from the treasury-svc build (`services/treasury-svc`), tracker rows
TR-02 and TR-03 (`docs/architecture/phase3-financial-engine-tracker.md`).

Each item says what the original specifications settle and what they leave open. It then gives the options and the
engineering proposal (a proposal, not a decision), what is built today while the item is open, and what stays blocked.
Nothing here edits the original specifications; if an answer changes them, raise it through their owners.

Reply format: for each item, record the decision, the decider and the date on its "Decision" line.

**Update 2026-12-17:** the CTO directive ZS-TR-CTO-001 (`docs/architecture/ZoikoSuite_Treasury_CTO_Decision_Directive.docx`,
16 Dec 2026) answers T1 to T7 as recommendations "for named owner ratification; not production approval". Each section
below now carries the recommendation and its build status. The "Decision" lines stay blank until the named owners
sign, and no relaxed threshold, new source or payment route is authorised before then. The directive also says to keep
the current fail-closed guard and that "submission to BNK-06" is not execution or settlement (TR-05).

**Update 2026-12-29:** T15 (FX exposure policy, TR-17b: functional currency, coverage, intercompany and loans,
forecasts, classification, forward rates, buckets, netting) added at the end; deciders Treasury and the Controller,
with the owners each item names.

| # | CTO recommendation (summary) | Ratification pending | Built now |
|---|---|---|---|
| T1 | Per-account, per-source-class policy with a hard age cap; 24 h stays only as an interim restrictive guard | Treasury, CFO, SRE | 24 h guard; equality at expiry blocks; age measured when the check runs |
| T2 | BNK-03 normalises each balance to an observation time in UTC using a certified bank profile; unknown cutoff or time zone is not authoritative | Treasury, Accounting | nothing (BNK-03 change) |
| T3 | Versioned bank-reporting and payment-rail calendars; age does not pause for weekends or holidays | Treasury, Operations, SRE | nothing; the 24 h guard does not pause |
| T4 | Target: one shared liquidity control for every outbound commitment, staged from BNK-09 | Treasury, CFO, AP, Payroll, Tax, Banking | BNK-09 only |
| T5 | No override of any kind | Treasury, CFO, Security, Compliance | no override |
| T6 | camt.052 and bank balance APIs as future sources; conservative effective available cash; held → dispatching → submitted → settled | Treasury, SRE, Banking, Accounting | nothing beyond TR-02's reservation |
| T7 | Quarantine in BNK-03 (beyond 120 s); treasury never authorises on a future observation, no fallback | Treasury, Accounting, SRE | treasury refusal built (B19); BNK-03 quarantine not built |

| # | Decision | Decider (ZS-SVC-E-001 §16) | Blocks |
|---|---|---|---|
| T1 | How old a bank balance may be before a treasury decision refuses it | Treasury, CFO, SRE | the 24-hour default built in TR-03 |
| T2 | What a balance's age is measured from | Treasury, Accounting (statement formats and cadence) | T1, TR-04 |
| T3 | Weekends, bank holidays and statement cadence | Treasury, Operations | T1 in production |
| T4 | Which treasury decisions a stale balance blocks | Treasury, CFO; AP and Payroll owners for their flows | AP payment-run liquidity |
| T5 | Whether anyone may proceed on a stale balance, and how | Treasury, CFO, Security, Compliance | nothing; built as "no one" |
| T6 | Balances during the day, and pending flows | Treasury, SRE | TR-04, intraday forecasting |
| T7 | A statement dated in the future | Treasury, Accounting | nothing; recorded as is today |

---

## What is already settled, and built (TR-03, treasury B18)

The specifications settle the behaviour. They leave the numbers to the owners.

- ZS-SVC-E-001 BNK-08, failure semantics: "If a critical source is stale/unavailable, view must show stale/partial
  confidence and may block treasury decisions by policy; never silently carry forward old bank balance as current."
- ZS-SVC-E-001 BNK-08, state model: "stale is derived from source freshness, not operator choice."
- ZS-SVC-E-001 BNK-09, failure semantics: "Insufficient/uncertain liquidity, inactive account or unknown execution
  blocks completion."
- ZS-SVC-E-001 §4: `CASH_SOURCE_STALE` is one of the stable problem types.
- ZS-SVC-SPEC-001 SVC-NEG-14: "Projection stale beyond SLO — Freshness surfaced; critical command never relies on stale
  projection as authority." §2 item 20: "correctness may require blocking instead of serving stale/unsafe results."
- ZS-ARCH-SVC-001 (read models): "never authoritative for write validation where stale state can cause financial/legal
  harm."
- ZS-NFR-001 NFR-NEG-02: "HTTP 200 returns stale financial balance outside freshness target" fails the freshness SLI.

So a treasury transfer must not be decided on a stale balance. TR-03 builds that:

- A transfer's liquidity is decided from the source account's latest accepted bank-statement balance (TR-01, TR-02).
- If that balance is older than `BankBalanceStalenessThreshold`, the transfer is refused with 412
  `cash_source_stale`. This is the same threshold BNK-08 already applies to cash positions and effective cash (24
  hours, in `internal/domain/types.go`), so the service has one definition of stale.
- The refusal applies at every step that commits cash: create (except a draft), submit for approval, resubmit after a
  return, and the recheck just before the payment is sent to BNK-06. Once sent, nothing is rechecked; the money has
  moved.
- Age is the database clock at the moment of the check (`clock_timestamp()`, not the transaction start; the check can
  wait on the account's lock) minus the balance's as-of time, which is the statement's `statement_date` as BNK-03
  accepted it. A balance exactly the threshold old is stale (B19).
- A balance dated after now is never eligible: `liquidity_uncertain`, with no fallback to an older balance (B19).
- There is no override and no switch to turn the check off.

What is not settled is listed below. ZS-SVC-E-001 §16 (Controlled Pre-Production Decisions) names it: "Cash position
freshness/confidence thresholds — Treasury/CFO/SRE approval; stale/partial behavior explicitly defined."

---

## T1. How old a balance may be

**What the specifications say.** Block on stale, by policy; the threshold is a "server-resolved" input (BNK-08:
"freshness thresholds"), approved by Treasury, CFO and SRE (§16). No number is given anywhere in the original documents.

**What is built.** 24 hours, one value for every tenant, entity, account and currency. It is an engineering default
already used by BNK-08, not an approved figure.

**Why it matters now.** With daily end-of-day statements, 24 hours is very tight. Example: a statement dated 23:59 on
Monday is accepted on Tuesday morning. From 23:59 on Tuesday until Wednesday's statement is accepted, every transfer
from that account is refused. If statements are dated 00:00 of the statement day (T2), the account is stale on the day
the statement arrives.

| Option | Effect |
|---|---|
| (a) Keep 24 hours, everywhere | Safe; refuses transfers every night and every weekend for daily-statement accounts |
| (b) One configured value per tenant (e.g. 36 or 48 hours) | Simple; still blind to weekends and holidays (T3) |
| (c) Value per account, from the account's statement cadence (daily, intraday, weekly) | Fits how banks deliver statements; needs cadence recorded on the account (BNK-01/02) |
| (d) (c) measured in business days of the account's bank calendar (T3) | Most accurate; needs a bank calendar source |

**Engineering proposal.** (c) now, (d) when a calendar source exists. The value should be stored per tenant with an
optional per-account override and evidence of who approved it, read at decision time, never supplied by the caller.

**Needs from the decider.** The value or values, the scope (tenant, entity, account, currency) and who may change them
(maker-checker?).

**CTO recommendation (ZS-TR-CTO-001, 16 Dec 2026).** Option (c) strengthened by (d): a per-account, per-source-class
cadence and delivery deadline, bounded by an independent hard age cap. Proposed pilot caps: live/on-demand balance 5
minutes; scheduled intraday 75 minutes; daily closing statement 36 hours with no weekend extension; weekly, monthly or
unclassified feeds are not eligible to authorise a payment. Policy lookup tenant → entity → account → source
class/currency; missing or ambiguous policy denies; no caller-supplied thresholds; maker-checker on policy changes.
Eligible only while `as_of ≤ now < min(as_of + cap, next expected delivery + grace)`; equality at expiry blocks. Keep
the 24-hour value only as an interim restrictive guard.

**Build status (2026-12-17).** The interim 24-hour guard is kept. Equality at expiry now blocks, and age is measured
with the database clock at the moment of the check (B19). The policy store, source classes and delivery deadlines are
not built; they wait on ratification. *2026-12-18 (treasury B34):* the read views (cash position, effective cash,
forecasts, the per-account list, FX exposure) now use the same rule as transfers, so a balance exactly at the cap is no
longer shown as current there either.

Decision: ____________  Decided by: ____________  Date: ______

---

## T2. What a balance's age is measured from

**What the specifications say.** Freshness is "source freshness". The BNK-03 event carries `statement_date` (when the
balance is from) and `accepted_at` (when BNK-03 accepted it). treasury-svc records `statement_date` as the balance's
as-of time, never its arrival time. Using arrival time would make a week-old statement look fresh.

**What is not specified.** What `statement_date` holds. BNK-03 stores whatever the ingest caller sends (a timestamp),
and formats differ:

- MT940 closing balances carry a date only.
- BAI2 carries an as-of date and an optional time.
- camt.053 carries a balance date or date-time, and the message carries a creation time.

The same end-of-day balance can therefore be dated 00:00 or 23:59, and that moves T1 by a whole day. The time zone of a
date-only statement (the bank's or the account's) is also unstated.

| Option | Meaning |
|---|---|
| (a) As today: whatever `statement_date` BNK-03 accepted | No change; depends on each connector |
| (b) BNK-03 normalises: a date-only closing balance is end of that day in the bank's time zone | One rule for every format; a BNK-03 change |
| (c) Measure from `accepted_at` | Wrong: a late, old statement looks fresh. Not recommended |

**Engineering proposal.** (b). It belongs to "Accepted statement formats and statement cadence — Treasury/Accounting
approval" (§16), and it changes BNK-03, not treasury.

**CTO recommendation.** Option (b), by bank profile rather than a universal 00:00 or 23:59. BNK-03 keeps the raw
values and adds a versioned canonical `balance_as_of_utc`, its precision, the bank business date and the cutoff profile.
MT940 date-only balances use the bank-confirmed closing cutoff in the account's reporting time zone; camt uses the
balance observation time, not the message creation time. An unknown cutoff or time zone is non-authoritative. Age is
measured from the observation, never receipt or acceptance. Existing `statement_date` values are not reinterpreted
silently; backfill only from original evidence.

**Build status.** Not built; a BNK-03 change. treasury-svc already measures from `statement_date`, never arrival.

Decision: ____________  Decided by: ____________  Date: ______

---

## T3. Weekends, bank holidays and statement cadence

**What is not specified.** Banks do not send statements for non-business days. With an age in hours, every account is
stale from Saturday until Monday's statement is accepted. The same happens on every bank holiday. Some accounts get
weekly statements and are never fresh under a daily threshold.

**Options.** Accept the refusals (treasury does not move cash at weekends). Measure age in business days of the
bank's calendar. Or give each account its own threshold by cadence (T1 (c)).

**Engineering proposal.** Business days, if a bank-calendar source is approved. ZS-SVC-E-001 §16 already lists
"Payment cut-offs/calendars" for Treasury/Operations/SRE approval, so it may be the same source. Until then, per-account
thresholds (T1 (c)).

**Needs from the decider.** Is moving cash outside business days in scope? Which calendar source is authoritative?

**CTO recommendation.** Versioned bank-reporting calendars for expected deliveries, separate payment-rail calendars
for execution, kept by Operations. Elapsed age does not pause over weekends or holidays: a Friday 18:00 balance with a
36-hour cap stops payments on Sunday 06:00. Weekend payments only on explicitly enabled 24/7 rails with fresh evidence.
Missing, expired or conflicting calendars block the affected execution path.

**Build status.** No calendars. The 24-hour guard does not pause, which matches the recommendation.

Decision: ____________  Decided by: ____________  Date: ______

---

## T4. Which treasury decisions a stale balance blocks

**What is built.** BNK-09 transfers (TR-03). Publishing a cash position is already refused when a component is stale.
Effective cash (`/effective-cash`) already returns 503 on a stale balance.

**What is not specified.** "Treasury decisions" is not listed. Candidates outside treasury-svc:

- AP-09 payment proposals. ZS-ARCH-SVC-001 lists "liquidity constraints" as one of their inputs.
- Payroll funding.
- Tax remittances.
- BNK-10 FX scenarios. These are analytical, and BNK-10's negative paths forbid a scenario from automatically
  triggering a payment, so they are probably out of scope.

| Option | Effect |
|---|---|
| (a) BNK-09 only | As built |
| (b) Every outbound payment checks the payer account's freshness and liquidity through a treasury query | One rule for all money out; a new cross-service dependency, fail-closed |
| (c) Warn only, outside BNK-09 | Weaker than "never relies on stale projection as authority" |

**Engineering proposal.** (a) now. Decide on (b) with the AP and Payroll owners; it is a contract between services.

**CTO recommendation.** Option (b) as the target, staged from (a). Every outbound commitment uses a common
authoritative liquidity control; no warn-only path. BNK-09: drafts allowed, commitment points and dispatch gated.
AP-09, payroll and tax: drafts, calculations and statutory reports stay available; funding commitment and payment
release are blocked when uncertain, with batch reservations per payer account and currency. BNK-08 keeps its
publication refusal and 503. BNK-10 stays read-only analysis.

**Build status.** BNK-09 only (TR-02, TR-03). The shared reserve/revalidate/release contract for AP, payroll and tax
is not built.

Decision: ____________  Decided by: ____________  Date: ______

---

## T5. Proceeding on a stale balance

**What is built.** Nothing; a stale balance always refuses. The only way forward is a newer statement.

**Why ask.** An urgent payment, for example a margin call or payroll, can arrive while the feed is down. The
specifications give no override. The authorization standard (ZS-IAM-001) has JIT elevation, step-up, explicit reason
and break-glass patterns that could support one, but adding an override is a control decision, not engineering's.

| Option | Effect |
|---|---|
| (a) No override (as built) | Safest; the business waits for the feed or the bank |
| (b) A named role approves a single transfer on a stale balance, with step-up, a reason and evidence; a second person checks | Controlled exception; must be audited and reported |
| (c) A treasurer records a manual balance (bank portal screenshot, evidence attached) as a new, labelled source | Keeps the rule "decide on a fresh balance"; the manual source needs maker-checker |

**Engineering proposal.** (a) until owners approve (b) or (c). If either is approved, the exception is recorded on the
transfer and is visible in BNK-08 freshness.

**CTO recommendation.** Option (a). No role, break-glass entitlement, feature flag or manual override may authorise
a payment on stale or uncertain balance evidence. Recovery is a bank balance refresh or re-ingestion, through the
Treasury/Operations incident process. A manual balance source (c) may come later only as a separately approved source
with bank-authenticated evidence and maker-checker; a screenshot alone is not enough.

**Build status.** As recommended: no override exists.

Decision: ____________  Decided by: ____________  Date: ______

---

## T6. Balances during the day, and pending flows

**What is not specified.** The architecture asks for "Intra-day Liquidity Forecasting" and "Effective Available Cash"
net of pending AP, payroll, tax and unsettled approvals (Microservices Specification 10.4). Today only end-of-day
statements feed balances. Intraday reports (camt.052) and BNK-07 settlements could refresh the balance between
statements. They would also change what "fresh" means.

**Engineering proposal.** Out of scope for TR-03. Decide whether intraday reports are a balance source (Treasury) and
the freshness SLO for them (SRE). TR-04 (the stale event when a position ages) waits on T1 and T2 for its threshold.

**CTO recommendation.** Accept bank-qualified camt.052 and authenticated balance APIs as future source classes;
BNK-07 settlement events update exposure, not freshness. Store booked, available, restricted and projected cash
separately. Authorisation capacity = qualified available balance − active reservations − dispatched debits not yet in
that balance − required buffers; anything uncertain denies. Reserve atomically under one account-level lock. Model
held → dispatching → submitted/accepted → settled; submission is not settlement. TR-04 proceeds after T1 and T2 are
ratified.

**Build status.** TR-02 reserves atomically under an account lock and counts transfers in flight. Source classes,
balance types, buffers and the dispatch states are not built. TR-04 was moved ahead of T1/T2 by CTO directive
ZS-FIN-CTO-002 R2 and built 2026-12-19 on the interim `as_of + 24h` (treasury B39); ratifying T1/T2 changes only its
policy version and threshold.

Decision: ____________  Decided by: ____________  Date: ______

---

## T7. A statement dated in the future

**What was built when this was asked.** Nothing validated it. A balance whose `statement_date` is later than now
counted as fresh. It also stayed the account's latest balance, because balances are ordered by statement date, until a
statement dated even later arrived.

**Engineering proposal.** BNK-03 refuses a statement dated more than a small clock tolerance into the future (a BNK-03
change). Treasury would also refuse to decide on one (`liquidity_uncertain`). Accounting to confirm there is no
legitimate forward-dated statement.

**CTO recommendation.** A P0 defect. BNK-03 quarantines a balance observed more than 120 seconds in the future and
alerts. Treasury independently never authorises on a future observation: `liquidity_uncertain`, and no silent fallback
to an older balance. Existing records are audited and quarantined without deletion, positions rebuilt, and unsent
grants that depended on them invalidated.

**Build status (2026-12-17).** The treasury refusal is built (B19): any balance dated after the database clock refuses
the transfer, with no fallback. The BNK-03 quarantine and the audit of existing records are not built.
*2026-12-18 (treasury B34):* the read views no longer show a future-dated balance as current either: it marks the cash
position, effective cash, forecast and FX exposure stale (so none can be published), and the per-account list labels it
`UNCERTAIN`.

Decision: ____________  Decided by: ____________  Date: ______

---

## T8 to T10: accounting around settlement (TR-05, added 2026-12-17)

TR-05 (treasury B20) made a transfer COMPLETED only on BNK-07 settlement and RETURNED on BNK-07's rejection, return or
cancellation. Three accounting questions stay open. ZS-SVC-E-001 §8 sets the frame but leaves the policy to Accounting:

- Submitted: "May recognize in-transit/clearing only where approved accounting policy and evidence support it".
- Settled: "Apply settlement consequence; reconcile bank/provider/clearing and emit accounting event as configured".
- Returned: "Create return/reversal business event and accounting correction; do not rewrite prior history".
- Cancelled: "No settlement consequence except reversal of any prior in-transit representation according to policy".

| # | Decision | Decider (proposed) | Blocks |
|---|---|---|---|
| T8 | When a cross-entity transfer's journal and intercompany pairing are posted | Accounting, Treasury | moving the posting to settlement |
| T9 | The accounting correction when a transfer with a posted journal is returned | Accounting, Treasury, Intercompany | reversal through general-ledger-svc and intercompany-accounting-svc |
| T10 | A COMPLETED (settled) transfer that the bank later reports returned | Treasury, Accounting, Banking | applying such a report; today it is quarantined |

### T8. When the cross-entity journal and intercompany pairing are posted

**Built today.** Execute posts the source journal (LEDGER_POSTED) and pairs intercompany (INTERCOMPANY_PAIRED) right
after BNK-06 reports SUBMITTED, before settlement. The transfer completes only when BNK-07 reports SETTLED.

**Example.** Entity A sends 10,000 to entity B on Monday. The journal and the intercompany receivable/payable are posted
on Monday. The bank settles on Wednesday. If Monday's posting is "cash in transit", that is an in-transit
representation; if it credits cash, it is settlement accounting before settlement.

**Options.** (a) Keep posting at submission, as an approved in-transit policy that names the clearing account. (b) Post
only on settlement: Execute stops at SUBMITTED and the consumer drives the journal and pairing. (c) Post in-transit at
submission and reclassify on settlement.

**Engineering proposal.** (b), unless Accounting approves an in-transit account for (a) or (c). (b) is the simplest
reading of "initiation does not equal settlement".

Decision: ____________  Decided by: ____________  Date: ______

### T9. The correction when a posted transfer is returned

**Built today.** BNK-07 RETURNED or CANCELLED moves a LEDGER_POSTED or INTERCOMPANY_PAIRED transfer to RETURNED. Its
journal and intercompany entry stay as posted; no reversal is raised. RESUBMIT then posts new ones.

**Example.** Monday's journal and intercompany entry from T8 are posted; the bank returns the payment on Tuesday. The
books still show the movement unless someone reverses it by hand.

**Options.** (a) Treasury requests a reversal journal (general-ledger-svc) and an intercompany reversal
(intercompany-accounting-svc) on return, referencing the originals. (b) A manual correction queue for Accounting.

**Engineering proposal.** (a), through each service's own command, with "do not rewrite prior history".

Decision: ____________  Decided by: ____________  Date: ______

### T10. A settled transfer later reported returned

**Built today.** COMPLETED is terminal. A BNK-07 RETURNED for a COMPLETED transfer is quarantined
(`ErrSettledTransferReversed`) and the transfer is not changed. Operations see it in the inbox quarantine.

**Example.** A transfer settles on Monday and completes. On Thursday the receiving bank returns the funds (§8: "Previously
accepted/settled movement is reversed/returned").

**Options.** (a) A new state after COMPLETED (for example REVERSED) with a return business event and accounting
correction. (b) A separate return record linked to the completed transfer, leaving it COMPLETED. (c) Manual handling only.

**Engineering proposal.** (b): history is not rewritten, and the return gets its own evidence and correction.

Decision: answered by CTO directive ZS-FIN-CTO-002 T10 (2026-12-19, option B for Treasury, Accounting and Banking to
ratify): COMPLETED stays; a linked return aggregate (REPORTED, VERIFIED, CORRECTION_PENDING, RECONCILED, DISPUTED) with
its own amount, currency, event ids, reason, evidenced dates and residual; original completion and net economic position
kept apart; contradictory events quarantined. Built as TR-05e (treasury B42, 2026-12-21); the correction states are
TR-05d's (T9).

---

## T11 and T12: cash position inputs (TR-08, TR-09, added 2026-12-17)

BNK-08's contract lists these as "server-resolved/derived context": "approved FX rates/source/version; ...
restricted-cash classification; pending-flow weighting policy". Its permissions include `restricted.cash.read`, and two
of its negative paths are "Restricted cash counted as freely available" and "FX rate version missing". ZS-SVC-E-001 §16
puts "FX rate sources/maturity buckets/netting policy" under "Treasury/Controller approval; REF/ACC/FIN source contracts
and reproducibility tests".

| # | Decision | Decider (proposed) | Blocks |
|---|---|---|---|
| T11 | How a cash position counts accounts in other currencies: rate source, rate type, rounding, and what happens when a rate is missing or stale | Treasury, Controller | TR-08 (treasury A15) |
| T12 | Where restricted cash comes from, and who may see it | Treasury, Controller, Security | TR-09 (treasury A14) |

### T11. Accounts in other currencies in a cash position

**Built today.** A cash position is calculated for one legal entity in one reporting currency. Accounts in any other
currency are left out without a trace: no translated amount, no list of what was left out, and `fx_rate_version` is
always empty. BNK-10 (FX exposure) already reads approved SPOT rates from REF-03 (tenant-entity-registry-svc) when
`FX_RATE_SOURCE_MODE=registry` (treasury A37).

**Example.** Entity A reports in USD. It holds 1,000,000 USD and 500,000 EUR. Today its USD cash position is 1,000,000. With
EUR translated at 1.10 it would be 1,550,000. Nothing on the snapshot says the EUR account was left out.

**Questions.**
1. Source: REF-03 approved rates (as BNK-10 in registry mode), general-ledger-svc's FX resolution
   (`/v1/fx-rate-resolutions`), or another?
2. Rate type: SPOT at the position's as-of time, or the latest closing rate?
3. Rounding: translated amounts at the reporting currency's minor units (half away from zero), or kept at four decimals
   and rounded only for display?
4. Missing rate: leave the account out and mark the position partial, or refuse to calculate?
5. Stale rate (older than a day, as BNK-10): use it and mark the position stale, or leave the account out?
6. Evidence: each translated account line keeps its rate, rate version and original amount. The snapshot's single
   `fx_rate_version` cannot hold several rates; record versions per line and leave the snapshot field for a single-pair
   position?

**Engineering proposal.** (1) REF-03 SPOT, the same source as BNK-10, so treasury has one rate source. (2) SPOT at as-of.
(3) Reporting-currency minor units, half away from zero, from currency-registry-svc. (4) Partial: leave the account out,
list it, mark the position partial. (5) Use and mark stale, as BNK-10 does. (6) Per line. Until decided, the safe step is
to list the accounts left out on every snapshot, so the figure is not presented as complete.

Decision: answered by CTO directive ZS-FIN-CTO-002 T11 (2026-12-19, technical recommendation; half away from zero for the
Controller to ratify): REF-03 SPOT at the position's as-of, per-line rate evidence, exact decimals rounded once at the
reporting currency's minor units, explicit rounding residual, missing or invalid rates excluded and listed, never inverted
or triangulated without an approved rule, partial never presented as complete, payment authorization in native currency.
Built as TR-08 (treasury B41, 2026-12-21). Stale rates are excluded rather than shown as indicative, and a REF-03 outage
makes the position partial rather than refusing it; both are recorded as interim in B41.

### T12. Restricted cash

**Built today.** `restricted_amount` is a number the caller types into the calculate request. If they leave it out,
restricted cash counts as freely available. The restricted figure is visible to anyone with the positions view
permission. `restricted.cash.read` is not registered.

**Example.** Entity A holds 2,000,000 USD, of which 300,000 is a cash deposit pledged to a lender. A caller who omits
`restricted_amount` gets 2,000,000 available, and anyone who can see positions sees the pledge.

**Questions.**
1. Source of truth: a restriction flag and amount on the bank account (BNK-01), restriction records with
   effective dates and evidence (for example a pledge agreement), or ledger accounts classified as restricted?
2. Who records and approves a restriction (maker-checker)?
3. Who may see restricted amounts: a separate `restricted.cash.read`, scoped by legal entity? What do others see: the
   available figure only, with the restricted line hidden?
4. Until the source exists, may a caller still supply the figure, or must a position with unknown restrictions be marked
   partial?

**Engineering proposal.** Restriction records on BNK-01 with amount, currency, effective dates, reason and evidence,
recorded and approved by different people; `TREASURY_RESTRICTED_CASH_READ` registered in access-control-svc (as TR-10 did
for `fx.scenario.run`); without it the restricted line is withheld and only available cash is shown. Remove the caller-
supplied figure once the records exist.

Decision: answered by CTO directive ZS-FIN-CTO-002 T12 (2026-12-19, technical recommendation for Treasury, Controller
and Security to ratify): BNK-01 restriction records with maker-checker, a required no-restriction attestation (missing is
UNKNOWN), one canonical read permission, the caller's figure only as non-authoritative metadata. Built as TR-09 (treasury
B37).

## T13: what a treasury transfer is, beyond its subject (TR-15b, added 2026-12-17)

BNK-09's required inputs are "source account; destination account; amount; currency; value date; purpose; requested
FX/rate basis; transfer type", and its server-resolved context includes "cut-off; provider capability; FX/fee quote".
The BNK spec's integration rules say "Scheme/provider cut-off, holiday and value-date capability are server-resolved and
evidence-versioned", and its header says cut-off calendars "remain subject to certified launch configuration". TR-15
built value date and purpose (treasury B27). The rest needs the answers below.

| # | Decision | Decider (proposed) | Blocks |
|---|---|---|---|
| T13a | Transfer types: the list, and what each changes | Treasury, Banking | TR-15b |
| T13b | Cross-currency transfers: allowed or not; if allowed, the rate basis and quote | Treasury, CFO | TR-15b |
| T13c | Cut-off and value-date capability: where it comes from, and what happens after cut-off | Treasury, Banking, Operations | TR-15b |
| T13d | Fees: quoted before approval, and who bears them | Treasury, CFO, Banking | TR-15b |

**Built today (after TR-15).** A transfer has a value date (today or later) and a purpose, both bound into its approval.
BNK-06 is asked to execute on the value date. A transfer whose currency differs from either account's currency is refused
(422 `cross_currency_not_supported`). There is no transfer type, no rate, no cut-off check and no fee.

**Example.** On 17 December at 16:30, a treasurer moves 2,000,000 USD from the operating account to the payroll account,
value date 17 December. If the bank's same-day cut-off is 15:00, the bank either rejects it or pays on 18 December, and
payroll is funded a day late. Today the system cannot warn. A second treasurer wants to fund a EUR account from a USD
account: today that is refused outright.

### T13a. Transfer types

**Questions.** 1. Which types: for example own-account sweep, intercompany funding, cash pooling, investment or deposit
placement, debt repayment? 2. Does a type change anything: approval limits, which accounts may be used, the ledger
posting, whether intercompany pairing runs? 3. Who maintains the list?

**Engineering proposal.** A small fixed list maintained as reference data, recorded on the transfer and bound into its
approval like the purpose. Same-entity versus cross-entity stays derived from the accounts, never chosen. A type changes
nothing else until a rule for it is decided.

Decision: ____________  Decided by: ____________  Date: ______

### T13b. Cross-currency transfers

**Questions.** 1. Are they needed at launch? 2. If yes, which rate basis may be requested: a dealt rate from a bank or
FX provider, or an indicative REF-03 rate? 3. Must the quote be fixed before approval, and how long is it valid? 4. Is
the approved amount the debit or the credit amount? 5. Does the FX gain or loss post through the ledger at execution?

**Engineering proposal.** Keep refusing until a quote source exists. When one does: the approval binds the quote id,
rate, both amounts and the quote's expiry; an expired quote needs a new approval.

Decision: ____________  Decided by: ____________  Date: ______

### T13c. Cut-off and value-date capability

**Questions.** 1. Source: a versioned bank and payment-rail calendar (as T3 proposes), or BNK-06 provider capability
answers? 2. After cut-off, is the transfer refused, or moved to the next business day with a new approval? 3. Is a
forward-dated payment sent to the provider at once (as built), or held in treasury until the value date?

**Engineering proposal.** Resolve cut-off from the T3 calendars through BNK-06 at create and again at execute. Never move
a date silently: after cut-off, refuse, and let the maker raise a new transfer. Hold a forward-dated payment in BNK-06
only where the provider supports it; otherwise treasury keeps it until the value date.

Decision: ____________  Decided by: ____________  Date: ______

### T13d. Fees

**Questions.** 1. Must a fee quote be shown and approved with the transfer? 2. Who bears it (charge bearer: ours, theirs,
shared)? 3. Is the fee part of the liquidity check?

**Engineering proposal.** Record the charge bearer on the transfer and bind it into approval; count a quoted fee in the
liquidity check once a quote source exists.

Decision: ____________  Decided by: ____________  Date: ______

## T14: may one person both approve and authorize a cross-entity transfer? (TR-16c, added 2026-12-18)

BNK-09 SoD: "Maker cannot authorize own transfer where policy applies; ... cross-entity transfers may require
dual-entity/controller approval". ZS-SVC-E-001 §16 leaves approval and SoD policy to the named owners.

**Built today.** A cross-entity transfer needs an approval and then an authorization, each by someone with permission in
both legal entities. The maker can do neither (enforced in the database). The approver and the authorizer may be the same
person (treasury B9), so one person besides the maker can move money between entities.

**Example.** Entity A sends 5,000,000 USD to Entity B. Priya creates it. Arjun approves it and, a minute later, authorizes
it. Two people touched it, but one of them made both control decisions.

**Questions.** 1. Must the authorizer differ from the approver? 2. Must the authorizer belong to the receiving entity, or
be a group controller? 3. Does an amount threshold change the answer?

**Engineering proposal.** Require the authorizer to differ from the approver and from the maker, enforced in the service
and by a database trigger, as the maker rule already is. Leave the receiving-entity or controller rule to policy until
roles per entity exist.

Decision: answered by CTO directive ZS-FIN-CTO-002 T14 (2026-12-19): three distinct human subjects for maker, approver
and authorizer, with permissions in both entities, enforced by the service and a database invariant; no threshold
exception; the receiving-entity or Group Controller requirement comes later under an approved role model. Built as
TR-16c (treasury B38, migration 000028).

## T15: FX exposure policy (TR-17b, added 2026-12-29)

BNK-10's required inputs are "foreign-currency bank balances; AR/AP/open financial items; intercompany/loan positions
where integrated; approved forecast cash flows; reporting currency; horizon". Its server-resolved context is "functional
currency; monetary/non-monetary classification where relevant; approved spot/forward/reference rates; entity/group
scope; maturity buckets; forecast confidence; netting policy". Its failure line: "Missing/stale material source or rate
reduces confidence/blocks publication per policy; no silent netting across entities/currencies without approved basis".
ZS-SVC-E-001 §16 puts "FX rate sources/maturity buckets/netting policy" under "Treasury/Controller approval; REF/ACC/FIN
source contracts and reproducibility tests". ZS-FIN-CTO-002 T13b: "FX exposure and posting rules need separate
approval". ZS-FIN-CTO-003: "functional currency and FX treatment require separate policy", and "FX positions show
source/age and explicit nonpublishable partial state". None of this changes what BNK-10 is: an analytical view that
"cannot autonomously create a payment, trade or hedge", with FX execution disabled (ZS-FIN-CTO-003).

**Built today (TR-17, treasury B29 and A37).** A snapshot covers one legal entity and one exposure currency. It counts
the latest balance of each ACTIVE account of the entity in that currency (bucket `CURRENT`), open AR invoices (ISSUED,
SENT, OVERDUE) and open AP invoices (VALIDATED, APPROVED, PAYMENT_REQUESTED) in that currency, bucketed by due date.
Open obligations are listed with amount 0, because obligations-svc has no amount field. Everything is translated at
REF-03's approved SPOT rate. Each snapshot records a source population hash, the item count and the balances it counted.
A stale balance or a stale rate stops publication. Intercompany positions, loans and forecasts are not counted, and the
snapshot does not say they are missing. The functional currency is whatever the caller sends. There is no
monetary/non-monetary classification and no forward rate, and the buckets are fixed in code.

**Example.** Entity A reports in USD. It holds 400,000 EUR, is owed 250,000 EUR by customers in 45 days, owes its German
sister company 1,000,000 EUR under an intercompany loan due in nine months, and has an approved forecast of 300,000 EUR
of customer receipts next quarter. Today its EUR exposure snapshot says long 650,000 EUR (balance plus receivables).
Counting the loan, A is short 350,000 EUR; with the forecast, short 50,000 EUR. The snapshot does not say what it left
out, and it can be published. A caller who sends `functional_currency=GBP` gets the figures translated into GBP as if A
reported in GBP. A receivable 200 days overdue is shown as due within 30 days.

| # | Decision | Decider (proposed) | Blocks |
|---|---|---|---|
| T15a | Where an entity's functional currency comes from | Controller, Accounting, Treasury | server-resolved functional currency |
| T15b | What a snapshot must cover to be published, and how it shows what it left out | Treasury, Controller | publishing an exposure as complete |
| T15c | Intercompany and loan positions: in scope or not, source, maturity | Treasury, Controller, intercompany-accounting-svc owner; a loan owner to be named | intercompany and loan component |
| T15d | Approved forecast cash flows: source contract, and how they combine with recognized items | Treasury, CFO, forecasting-svc owner | forecast component |
| T15e | Monetary/non-monetary classification: needed or not, and who classifies | Controller, Accounting | classification |
| T15f | Rates for future buckets: spot for all, or forward | Treasury, Controller, REF-03 owner (tenant-entity-registry-svc) | forward rates |
| T15g | Maturity buckets: the set, overdue items, who changes them | Treasury, Controller | configurable buckets |
| T15h | Cross-entity netting and group scope (ratify the interim) | Treasury, Controller | group exposure |

Two things state facts rather than policy and can be built before any answer: the coverage list in T15b (which source
classes a snapshot counted) and the "translated at spot" label in T15f. Everything else waits for its decision.

### T15a. Functional currency

**Found.** Treasury takes `functional_currency` from the request (live exposure, calculate, scenario) and translates
into it. tenant-entity-registry-svc already holds a functional currency, but per accounting book, not per entity: each
book basis version (`book_basis_versions`: valid from and to, evidence, recorder) carries `functional_currency` and
`presentation_currency`, and an entity can have STATUTORY, TAX, MANAGEMENT and REGULATORY books. ZS-ACC-KERNEL-001 §4.1
names functional currency as a typical difference of the primary statutory book ("Recognition, measurement, local chart
mappings, functional currency"), and presentation currency as one of the group book.

**Options.**
- (a) The functional currency of the entity's ACTIVE STATUTORY book, from the basis version valid on the snapshot's
  as-of date. No such book, or two active statutory books that disagree: refused (422), nothing calculated. A
  caller-sent value is accepted only if it matches. The snapshot records the book and basis version it used.
- (b) The caller names a book, and treasury uses that book's functional currency. One exposure per book.
- (c) Keep the caller's value, marked "unverified" on the snapshot and in its events.

**Recommendation.** (a). Two people asking about the same entity on the same day get the same currency, and the recorded
basis version keeps an old snapshot reproducible after the book changes. (b) only matters if a non-statutory book of
the entity can have a different functional currency; the Controller can say whether that happens.

**Until decided.** Caller-supplied, as built (treasury A31).

Decision: ____________  Decided by: ____________  Date: ______

### T15b. Coverage, and what may be published

**Not decided.** BNK-10: a missing material source "reduces confidence/blocks publication per policy". No policy says
which sources are material. Today only staleness blocks publication; a source that is not integrated is simply
absent.

**Options.**
- (a) Every snapshot lists each source class (BANK_BALANCE, RECEIVABLE, PAYABLE, OBLIGATION, INTERCOMPANY, LOAN,
  FORECAST) as COUNTED or NOT_INTEGRATED. An integrated source that cannot be read still refuses the calculation (503),
  as today. A snapshot with a required class NOT_INTEGRATED may be published only labelled partial, never as the
  entity's complete exposure, in the API, events, exports and UI. This is the rule ZS-FIN-CTO-003 set for a partial
  cash position (TR-08).
- (b) Refuse publication until every class is integrated.
- (c) As built: publish whatever was counted, without saying what was not.

**Recommendation.** (a). The view stays usable for the classes that exist, and a partial figure cannot pass as the whole.
Treasury and the Controller name the classes required for an unlabelled publication.

**Until decided.** As built. The coverage list can be added now; the publication rule waits for this answer.

Decision: ____________  Decided by: ____________  Date: ______

### T15c. Intercompany and loan positions

**Found.** intercompany-accounting-svc exposes reciprocal balances per entity pair, period and currency
(`GET /v1/intercompany/reciprocal-balances?entity_a=&entity_b=&period=`): period totals for a named pair, with no due
date. No service holds loans or debt, and DEBT_REPAYMENT transfers stay disabled (ZS-FIN-CTO-003 Q1).

**Questions.**
1. Are intercompany positions in scope at launch (BNK-10: "where integrated")?
2. If yes, the source: open (unsettled) intercompany positions of the entity in the exposure currency, through a new
   per-entity query that intercompany-accounting-svc's owner builds? Treasury never reads another service's database.
3. A position with no due date: in `CURRENT` (which today means cash held now), or in a separate UNDATED bucket?
4. Loans: who will own a loan register: treasury-svc, or a future debt service?

**Recommendation.** Intercompany in scope through a per-entity open-positions query owned by intercompany-accounting-svc,
each position with counterparty, currency, exact amount and the agreement's due date where it has one. Undated positions
go in UNDATED, never `CURRENT`. Loans are NOT_INTEGRATED (T15b) until an owner is named.

**Until decided.** Not counted. Shown as NOT_INTEGRATED once the T15b coverage list exists.

Decision: ____________  Decided by: ____________  Date: ______

### T15d. Approved forecast cash flows

**Found.** forecasting-svc has CASH_FLOW forecasts with an approval lifecycle (CALCULATED → REVIEWED → APPROVED →
PUBLISHED, frozen once approved). Each projection is one statistical amount per period (linear trend, smoothing and
similar), held as a floating-point number, with no currency, no direction (receipt or payment) and no link to the items
behind it. Treasury cannot use it as exposure: it cannot tell which currency, or which way the money moves.

**Questions.**
1. Are forecasts in scope at launch?
2. If yes, what forecasting-svc must provide: currency, direction, exact decimal amount, period, category, forecast id
   and version, approval state and confidence.
3. Counting twice: a forecast of receipts may include invoices already counted as receivables. Does a forecast cover
   only flows not yet recognized, or does treasury subtract recognized items, and by what rule?
4. Which version: the entity's latest PUBLISHED forecast, pinned by id and version in the snapshot?

**Recommendation.** Not in scope at launch (FORECAST is NOT_INTEGRATED). Once forecasting-svc's owner provides the
contract in question 2, treasury shows forecasts as a separate component (BNK-10: "recognized/forecast components"),
never added into the recognized figure, and pinned by version. The forecast owner and Treasury decide the double-count
rule (question 3) before anything is built.

**Until decided.** Not counted.

Decision: ____________  Decided by: ____________  Date: ______

### T15e. Monetary and non-monetary items

**Found.** No service classifies items as monetary or non-monetary. What treasury counts today (cash, receivable and
payable invoices) is monetary by nature; obligations count as 0. ZS-ACC-KERNEL-001 §24 uses the classification for
period-end revaluation in the ledger: "Open monetary items are identified from subledger/ledger state using
deterministic classification".

**Questions.**
1. Does the treasury exposure view need the classification (BNK-10: "where relevant"), or is it a ledger revaluation
   concern only?
2. If it is needed: classify by source category (and, once obligations carry amounts, by obligation type), with each
   version approved by the Controller and recorded on every bucket? Is an unclassified category excluded and listed?

**Recommendation.** If needed: by source category, Controller-approved and versioned. BANK_BALANCE, RECEIVABLE and
PAYABLE are monetary, an advance or prepayment category would not be, and anything unclassified is excluded and
listed. If the Controller says the view does not need it, the snapshot records "classification not applied".

**Until decided.** No classification, as built.

Decision: ____________  Decided by: ____________  Date: ______

### T15f. Rates for future buckets

**Found.** Every bucket, from `CURRENT` to 365D+, is translated at today's REF-03 SPOT rate. REF-03's rate types are
SPOT, AVERAGE, CLOSING, TAX, CONTRACTUAL and OTHER_GOVERNED; FORWARD is refused (tenant-entity-registry-svc migration
000022). ZS-ACC-KERNEL-001's rate contract allows an "approved extension".

**Options.**
- (a) SPOT for every bucket, labelled on the snapshot "translated at spot; not a forward valuation".
- (b) Forward rates per bucket: REF-03 adds a FORWARD type with tenor and source, and a rule for maturities between
  quoted tenors (nearest tenor, or linear interpolation).
- (c) Forward points from a market-data provider, loaded into REF-03.

**Recommendation.** (a) at launch. (b) or (c) only once REF-03's owner adds forward rates from a named source, and
Treasury and the Controller approve the tenor rule.

**Until decided.** SPOT, as built. The label can be added now.

Decision: ____________  Decided by: ____________  Date: ______

### T15g. Maturity buckets

**Found.** Fixed in code: `CURRENT` (bank balances only), 0-30D, 31-90D, 91-180D, 181-365D, 365D+. Days are counted
from the moment of the request in whole 24-hour periods, so an item moves bucket at an arbitrary hour of the day, and an
overdue item (negative days) lands in 0-30D.

**Questions.**
1. Which set, and who may change it?
2. Do overdue items get their own OVERDUE bucket?
3. Are days counted as calendar dates between the snapshot's as-of date and the due date, and in UTC or the entity's
   local date?

**Recommendation.** A versioned bucket policy in treasury-svc, proposed and approved by different people (as the
transfer-type register is), bound into each snapshot and shown in its lineage. Default: the current set plus OVERDUE.
Days counted as calendar dates in UTC between the as-of date and the due date, unless Treasury wants the entity's local
date.

**Until decided.** The fixed set, as built; overdue items stay in 0-30D.

Decision: ____________  Decided by: ____________  Date: ______

### T15h. Cross-entity netting and group scope

**Found.** A snapshot covers one legal entity. A database CHECK keeps `netting_scope` at `SINGLE_ENTITY:<entity>`
(treasury B29, migration 000024), because no netting policy is approved. There is no group view.

**Questions.**
1. Is a group exposure needed at launch?
2. If yes: entity snapshots side by side (gross), or a netted group figure? A currency foreign to one entity can be
   another's functional currency (EUR is no exposure for a German entity reporting in EUR), so a netted figure needs
   each entity's T15a answer and a group currency.
3. Intercompany positions cancel out in a group view, so this answer and T15c depend on each other.

**Recommendation.** Ratify single-entity snapshots. A group view shows the entity snapshots side by side with no netted
total, until Treasury and the Controller approve a netting basis.

**Until decided.** Single entity, as built.

Decision: ____________  Decided by: ____________  Date: ______
