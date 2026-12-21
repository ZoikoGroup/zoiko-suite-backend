# Decisions requested from the CTO (round 3)

Date: 2026-12-21. From: Phase 3 financial engineering (treasury). For: Global CTO.

Follows ZS-FIN-CTO-002 v1.2 (round 2, `ZoikoSuite Financial Engineering Round 2 CTO Decision Directive.docx`, this
folder). That directive set the rules for transfer types, cut-off and fees (T13a–d) and for correcting a returned
transfer (T9). Building them showed choices the directive does not make. This document asks only those. Each item can be
decided from this document alone; background is in `docs/architecture/phase3-financial-engine-tracker.md` (rows TR-15b,
TR-05d) and `docs/architecture/treasury-open-decisions.md` (T9, T13).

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
