# Treasury: decisions requested from the CTO (round 2)

Date: 2026-12-18. From: treasury-svc engineering. For: Global CTO.
Follows ZS-TR-CTO-001 (16 Dec 2026), which answered T1 to T7 as recommendations.
Detail for every item, with options and examples: `docs/architecture/treasury-open-decisions.md`.
Engineering progress: `docs/architecture/phase3-financial-engine-tracker.md` (section P3).
Two items from other domains (P1 payments, C1 period close) are added at the end so all open asks travel in one document.

## Summary

| # | Ask | Engineering recommendation | Blocks |
|---|---|---|---|
| R1 | Get T1 to T7 ratified by the named owners, or name who signs | (ratification only) | policy engine, TR-04 policy, BNK-03 work for T2 and T7 |
| R2 | May the TR-04 stale-event mechanism be built now on the interim 24h guard? | Yes | TR-04 |
| R3 | Who builds the BNK-03 side of T2 and T7? | banking-connector-svc owner | T7 quarantine, T2 normalisation |
| T8 | When a cross-entity transfer's journal and intercompany pairing are posted | On settlement | TR-16b, TR-05 accounting |
| T9 | Correction when a transfer with a posted journal is returned | Reversal through GL and intercompany | TR-05 accounting |
| T10 | A settled transfer the bank later reports returned | A separate linked return record | TR-05 accounting |
| T11 | How a cash position counts accounts in other currencies | REF-03 SPOT at as-of; partial when a rate is missing | TR-08 |
| T12 | Where restricted cash comes from, and who may see it | Restriction records on BNK-01, maker-checker, own read permission | TR-09 |
| T13 | Transfer types, cross-currency, cut-off, fees | Fixed type list; keep refusing cross-currency until a quote source exists | TR-15b |
| T14 | May one person both approve and authorize a cross-entity transfer? | No: three different people | TR-16c |
| P1 | Must a manual resolution of an ambiguous payment be confirmed by a second person? | Yes, above a policy threshold | PY-03 (second approver) |
| C1 | Who else counts as a "preparer" the close certifier must differ from? | (a) yes; (b) later, with the reliance contracts | PC-02b |

Nothing below is built on an assumed answer. Until each is decided, treasury keeps the safe behaviour described in
`treasury-open-decisions.md`.

## R1. Ratification of T1 to T7

ZS-TR-CTO-001 gives recommendations "for named owner ratification; not production approval", and "No new source,
relaxed threshold or payment route is authorized by this document alone". All seven "Decision" lines are still blank.

**Built meanwhile (2026-12-18).** The fail-closed interim guard: a balance is current only while
`as_of ≤ now < as_of + 24h`, and a balance dated after now is never current. Transfers refuse on it (B19). Every read
view (cash position, effective cash, forecasts, per-account list, FX exposure) labels such a balance stale or
uncertain and will not publish it (B32 to B34).

**Ask.** Have Treasury, CFO, SRE, Accounting, Operations, Security and Compliance (as named per item) record their
decisions, or tell us who signs for each.

## R2. May TR-04 be built before T1/T2 are ratified?

ZS-TR-CTO-001 (T6) says "TR-04 proceeds after T1/T2 are ratified". It also specifies TR-04: persist a due time per
source and policy version, emit idempotent stale/recovered transitions through the outbox, recompute when source,
policy, calendar or account status changes, ignore obsolete jobs by version fencing, and survive restart and replay.

That mechanism does not depend on the ratified numbers. Only the due time does, and it would come from one function
that today returns `as_of + 24h` (the guard already enforced) and later reads the ratified policy.

**Example.** A balance observed Monday 09:00 is due to go stale Tuesday 09:00. Built now, `CashPositionBecameStale`
fires on Tuesday at 09:00. After ratification, if the account's cap is 36h, the policy version changes, the due time
is recomputed to Tuesday 21:00, and the Tuesday 09:00 job is ignored as obsolete.

**Recommendation.** Yes: build it now on the interim guard. Today the event fires only when a position is
recalculated, so a position can sit stale with no event (treasury A16).

**If no:** TR-04 waits; nothing else is affected.

## R3. Owner for the BNK-03 side of T2 and T7

T7 (a P0 in the directive): BNK-03 quarantines a balance observed more than 120 seconds in the future, alerts, and
existing records are audited without deletion. T2: BNK-03 normalises each balance to an observation time in UTC from
a certified bank profile. Treasury has done its side (it never treats a future-dated balance as current). The rest is
in banking-connector-svc, which treasury does not own.

**Ask.** Name the owner, or confirm it falls to treasury engineering.

## T8 to T14

Each is written up with options, an example and an engineering proposal in `treasury-open-decisions.md`:

- **T8 to T10** (accounting around settlement): section "T8 to T10". Decider: Accounting with Treasury.
- **T11 and T12** (cash position inputs): section "T11 and T12". Decider: Treasury and Controller; Security for T12.
- **T13** (transfer types, cross-currency, cut-off, fees): section "T13". Decider: Treasury, CFO, Banking, Operations.
- **T14** (approver versus authorizer): section "T14". Decider: Treasury and Controller.

For each, a one-line answer is enough: "accept the engineering proposal", or the option chosen, with the decider and
date. We will record it on the item's "Decision" line and build from it.

## P1. Second approver for resolving an ambiguous payment (BNK-06, tracker PY-03)

**Situation.** When the provider does not answer a payment submission, the attempt is left PENDING_UNKNOWN. An operator then
says what happened: "it was submitted" or "it was rejected before submission". Since PY-03 (2026-12-18) that assertion
needs an evidence reference and, for "submitted", the provider's payment id. The person who created the payment may not make
it, and the outcome is published to payment-status-svc. One person can still make it alone.

**Spec.** BNK-07 segregation of duties: "manual finality override requires exceptional controlled workflow and evidence; same
actor should not create payment and manually assert final settlement." The spec does not say whether "exceptional controlled
workflow" means a second person.

**Example.** A EUR 2,000,000 supplier payment times out. An operator marks it "submitted" from a provider ticket. If the
provider in fact never received it, the supplier is not paid and nothing retries it. If the operator marks it "rejected"
and it had been received, a retry pays the supplier twice.

**Options.**
1. One resolver with evidence (what is built now).
2. Two people for every resolution: one proposes, a second confirms, and only then is the outcome published.
3. Two people above an amount threshold set by policy (runtime configuration per tenant, not a hardcoded figure); one below it.

**Engineering recommendation.** Option 3. **Decider:** Treasury Operations with the Controller.
Until decided, option 1 stays in force.

## C1. Who counts as a preparer of a period close (ACC-14, tracker PC-02b)

**Situation.** ACC-14 §17: "close certifier independent from preparers where required". Since PC-02 (2026-12-18) the
person who hard-closes a period must differ from who soft-closed it and who moved it into close review; the person who
recloses it must differ from who requested and who approved the reopen. Two other kinds of people shape a close and are
not checked.

**Example.** A controller excludes a bank account from the close's reconciliation requirement ("dormant, immaterial"),
which needs only their own approval. The same controller then hard-closes the month. The close passed partly because of
their own waiver.

**Questions.**
- (a) Must the person who approved a bank-account exclusion, or removed a checklist control, that a close relies on be
  someone other than the close certifier?
- (b) Must the certifiers of the bank reconciliations and subledger controls a close relies on be someone other than the
  close certifier? This needs those services to return the certifying principal.

**Engineering recommendation.** (a) Yes, for every close (simple, and it closes a self-waiver path). (b) Not now; it is a
cross-service contract change, best done with the reliance contracts. **Decider:** Controller with Finance Controls.
Until decided, neither is enforced.
