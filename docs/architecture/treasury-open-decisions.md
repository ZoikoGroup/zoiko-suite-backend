# Treasury (BNK-08/BNK-09): decisions the specifications leave open

Status: draft for decision, 2026-12-16. Prepared from the treasury-svc build (`services/treasury-svc`), tracker rows
TR-02 and TR-03 (`docs/architecture/phase3-financial-engine-tracker.md`).

Each item says what the original specifications settle and what they leave open. It then gives the options and the
engineering proposal (a proposal, not a decision), what is built today while the item is open, and what stays blocked.
Nothing here edits the original specifications; if an answer changes them, raise it through their owners.

Reply format: for each item, record the decision, the decider and the date on its "Decision" line.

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
- Age is the database clock at the start of the transaction minus the balance's as-of time, which is the statement's
  `statement_date` as BNK-03 accepted it.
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

Decision: ____________  Decided by: ____________  Date: ______

---

## T6. Balances during the day, and pending flows

**What is not specified.** The architecture asks for "Intra-day Liquidity Forecasting" and "Effective Available Cash"
net of pending AP, payroll, tax and unsettled approvals (Microservices Specification 10.4). Today only end-of-day
statements feed balances. Intraday reports (camt.052) and BNK-07 settlements could refresh the balance between
statements. They would also change what "fresh" means.

**Engineering proposal.** Out of scope for TR-03. Decide whether intraday reports are a balance source (Treasury) and
the freshness SLO for them (SRE). TR-04 (the stale event when a position ages) waits on T1 and T2 for its threshold.

Decision: ____________  Decided by: ____________  Date: ______

---

## T7. A statement dated in the future

**What is built.** None of this is validated today. A balance whose `statement_date` is later than now counts as fresh.
It also stays the account's latest balance, because balances are ordered by statement date, until a statement dated
even later arrives.

**Engineering proposal.** BNK-03 refuses a statement dated more than a small clock tolerance into the future (a BNK-03
change). Treasury would also refuse to decide on one (`liquidity_uncertain`). Accounting to confirm there is no
legitimate forward-dated statement.

Decision: ____________  Decided by: ____________  Date: ______
