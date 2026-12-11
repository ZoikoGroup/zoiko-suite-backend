# Bank reconciliation (BNK-05): decisions the specifications leave open

Status: draft for decision, 2026-12-09. Prepared from the BNK-05 build (`services/bank-reconciliation-svc`).
Nothing below has been built. Each item says what the original specifications do and do not settle, the options,
the engineering proposal (a proposal, not a decision), and what stays blocked until it is answered.

**Update 2026-12-09:** the CTO directive ZS-BNK05-CTO-001 (`original_doc/ZoikoSuite_BNK05_CTO_Decision_Directive.docx`)
answers D1 to D7 as proposed dispositions. Each is "adopt, subject to named-owner approval"; the decision records are
still unsigned, so the Decision lines below stay blank until the owners sign. Build status: D1 built behind a default-off
flag (B50), and the authority/SoD evidence the directive asks it to record is built (B55); D2, D3, D4 and D6 are built as recorded below, and D5 (inbound receipts) is built except the GL posting and the triage commands (B16); nothing is enabled without sign-off.

Reply format: for each item, record the decision, the decider and the date next to the "Decision" line. Do not edit
the original specifications; if an answer changes them, raise that through their owners.

| # | Decision | Decider | Blocks |
|---|---|---|---|
| D1 | Certification protected-field fingerprint (six questions) | Architecture engineer, Finance Controls | BR-13 remainder |
| D2 | Clearing rule for outstanding items across days | Accounting, Finance Controls | BR-17f |
| D3 | Governed supersede of a certified run | Finance Controls, Accounting, financial-close owner | BR-17h |
| D4 | How a bank line is tied to a ledger posting | Architecture engineer, Accounting, Treasury | BR-04b, BR-04c |
| D5 | Inbound payment (receipt) workflow | Banking/Treasury and AR owners | inbound payment confirmation |
| D6 | Console cutover and retirement of the legacy complete-statement flow | Console owner | BR-17i, BR-06 |
| D7 | Idempotency retention and archival | Retention owner | cleanup of `command_idempotency` |

---

## D1. Certification protected-field fingerprint

**What the specifications say.** ZS-SVC-E-001 §4 (Banking): "Approval/finality/certification commands bind a
protected-field fingerprint." ZS-STATE-001 §6.1 says the owning service defines which fields are protected; it does not
list them for certification. ZS-CONTROL-001 §25 requires expected-version/ETag semantics for exceptions, remediation and
certification. The ETag (built, migration `000032`) proves the run row has not changed since it was read. It does not
prove the certifier reviewed the evidence the certificate will state.

**What is not specified.** The field set, how the certifier receives the fingerprint, what a mismatch does, where it is
stored, and how it relates to the ETag.

| Q | Question | Options | Engineering proposal |
|---|---|---|---|
| D1.1 | Which fields are protected? | (a) the run's population hashes (bank and book) and the balance-proof result only; (b) (a) plus the approved reconciling items and their amounts; (c) (b) plus the matched-group set and the policy/rule pins | (c): these are exactly what the stored certificate states, so a certifier signs what they saw |
| D1.2 | Are open items and exceptions included, and at what state? | include with status and amount at read time; or count only | include, with status and amount, so an item approved between read and certify is a mismatch |
| D1.3 | How does the certifier receive it? | returned by the run GET as a `protected_fingerprint` field; or a separate preview endpoint | on the run GET, next to the ETag; sent back in a header or body field on certify |
| D1.4 | Mismatch: refuse, or version the run? | 412-style refusal (certifier re-reads); or silently re-version | refuse with a distinct error code; never certify a state the certifier did not see |
| D1.5 | Where is it stored? | on the certificate row; in the manifest (migration `000031`); both | on the certificate and echoed in the manifest, append-only like the rest of the certified evidence |
| D1.6 | Relationship to the ETag | replaces it; supplements it | supplements: the ETag stops concurrent writes, the fingerprint binds content |

**Needs from the decider.** The field set (D1.1, D1.2) is an accounting/control judgement: which facts must a certifier
have seen for the certificate to be a valid attestation. D1.3 to D1.6 are architecture.

**Build status (2026-12-11).** The directive adopts option (c), strengthened, and it is built behind `BANKREC_REQUIRE_CERT_FINGERPRINT` (default off; B50, runbook `br13-certification-fingerprint.md`): the preview endpoint, the fingerprint recomputed under the locks and compared, 412 and 428 refusals with no side effect, the digest stored on the append-only manifest, and (B65) an append-only attestation record of who certified, when, on what basis and which manifest. Open: Finance Controls confirming the exact field schema, the fingerprint on the run GET itself (kept on the preview endpoint), the fenced close authorization (D3), and the decision to make the fingerprint mandatory.

Decision: ____________  Decided by: ____________  Date: ______

---

## D2. Clearing rule for outstanding items

**What is known.** A reconciling item declared on one day's run can be cleared by a later run. Scratch tests showed that
an item cleared by an earlier-dated run makes a day's stored certificate disagree with its own history (stored
unexplained 0, history unexplained 200). The carried-forward items that a certificate counts include items of runs that
are not yet certified (a RUNNING run's items count), so a day's certificate can depend on an item whose declaring run is
later superseded.

**What is not specified.** Nothing in the specifications states which run may clear an item, or whether an item of an
uncertified run may be carried forward.

| Q | Question | Options | Engineering proposal |
|---|---|---|---|
| D2.1 | Which run may clear an outstanding item? | any run; a run dated on or after the declaring run; a run dated strictly after | strictly later, enforced by the item transition trigger |
| D2.2 | May a day's certificate count carried-forward items of an uncertified run? | yes (today); only items of CERTIFIED runs | only CERTIFIED runs, so a later supersede cannot change an earlier certificate's inputs |
| D2.3 | May a PENDING item on a certified run still be approved? | yes; no | no: an item decided after certification is late data and goes through D3 |
| D2.4 | May an item be declared for a journal that is already matched? | yes; no | no |

**Build status (2026-12-10).** The directive adopts D2.1 to D2.4 and they are built (BR-17f, B52, runbook `docs/runbooks/br17f-item-clearing-rules.md`): strictly-later clearing enforced in the service and by a database trigger, now also scoped to the same currency (B63); carry-forward only from CERTIFIED origins with the origin certificate and digest recorded in the manifest; no decision on a pending item after its run closes, and certification refuses any pending item; no double counting, whole-item exact-amount clearance only. The predecessor-chain completeness check is built behind `BANKREC_REQUIRE_PREDECESSOR_CHAIN` (default off, B63): it refuses a carry across a day that has a statement or run but no certified run. **Still needs owners:** the reconciliation cadence (a day with no statement and no run is invisible without it), partial clearance, split allocations and reversals (need an allocation policy), and Accounting and Finance Controls signing the decision.

Decision: ____________  Decided by: ____________  Date: ______

---

## D3. Governed supersede of a certified run

**What is known.** `SupersedeRun` exists for late data after certification. Today it has no period-reopen check, no
independent approval and no audit record; `ReperformRun` has no period check either. It accepts any non-superseded
status, not only CERTIFIED.

**What is not specified.** The approval roles, whether the period must be reopened by financial-close, and the audit
record. ZS-QA-001 §18 only rules out rollbacks that delete evidence.

| Q | Question | Engineering proposal |
|---|---|---|
| D3.1 | Is a second person required, and who? | request and approve as two actions; the approver differs from the requester and from the original certifier |
| D3.2 | Must the accounting period be open (or reopened) at supersede time? | yes; a short-lived, single-use authorisation from financial-close, re-checked when the successor is certified |
| D3.3 | Which statuses may be superseded? | CERTIFIED only (today: any live status) |
| D3.4 | What is recorded? | an append-only supersession table (who requested, who approved, reason, old and new run) plus an event and a catalogue entry |
| D3.5 | Does reperform need the same period check? | yes |

**Blocked until answered.** BR-17h. Depends on whether financial-close exposes a reopen authorisation.

**Build status (2026-12-10).** The directive adopts D3.1 to D3.5, and every part except the items below is built, default off:
the two-step request and approval, CERTIFIED-only, the append-only record and events in bank-reconciliation-svc (B53, runbook
`br17h-governed-supersession.md`), and the single-use, scope-bound, period-revision-bound grant in financial-close-svc (B19, runbook
`acc14-reperform-grants.md`), consumed on execute and fail-closed. The four actions are registered in access-control-svc. Also built: the effective-certificate pointer with AMENDMENT_PENDING and atomic promotion (B59, migration `000043`), the downstream
review requirements (migration `000041`), the old-certificate record with the expected fingerprint and evidence on a request, and the
open-period check on reperform (B66, migration `000048`). Not built: the directive's literal "prior certificate stays effective during
the amendment" (the pointer says AMENDMENT_PENDING and the day is unproven instead, stricter; B59), and a mandatory expected
fingerprint. Needs: Finance Controls, Accounting and the financial-close owner to sign; the period authority's role (who issues
grants, never the requester or approver); and Finance Controls on whether the original certifier is also barred from certifying
the successor (built: only the requester, approver and executor are).

Decision: ____________  Decided by: ____________  Date: ______

---

## D4. Tying a bank line to a ledger posting (matching)

**What is known.** The bank side (statement lines or BNK-03 canonical transactions) and the book side (general-ledger
journals) carry no shared identifier. Matching today is by an operator or an automatic caller naming a journal; the
service verifies direction, entity and exact amount against the ledger. The exact-pass engine (BR-04b) has nothing
deterministic to key on beyond amount and date, and a date tolerance (BR-04c) reaches postings on other days while the
frozen book population holds only statement-date postings.

**What is not specified.** What identifies a payment across the bank and the ledger.

| Q | Question | Options | Engineering proposal |
|---|---|---|---|
| D4.1 | Which reference is the stable key? | payment id carried on the journal; bank reference carried on the journal; a mapping table owned by treasury; amount + date only | an explicit reference written onto the journal by the payment chain and echoed by the bank evidence; amount + date alone stays a *proposal for a checker*, never an automatic match |
| D4.2 | Who owns that mapping? | general-ledger-svc; treasury/payments; this service | the producer of the payment (payments), not this service |
| D4.3 | What does "ambiguous" do? | pick the best; leave unmatched | leave unmatched and raise an exception; never pick |
| D4.4 | Date tolerance: how wide, and is the book window extended at freeze? | fixed; per-policy; unbounded | per-policy value governed by financial-control; the freeze must include the tolerance window or the pass cannot see its candidates |

**BR-04b is built (2026-12-10, default off, B60) but must not be enabled until the rule approval is answered. D4.1/D4.2 are now built (BR-04e, B62):** a verified chain (bank reference -> settled payment alias -> ledger origin) is available through the `STABLE_IDENTITY` pass; a plain key match is still only literal string equality. **BR-04c is built (2026-12-10, default off, B61):** the date-tolerance pass proposes only, from a frozen candidate window; D4.4 decisions were taken as recorded in its design doc.

Decision: ____________  Decided by: ____________  Date: ______

---

## D5. Inbound payment (receipt) workflow

**What is known.** The specifications describe outbound payment initiation, status and finality (BNK-06, BNK-07) and the
AR receipt chain at the data level (AR-RECEIPT in the data model; AR-08). They do not describe the end-to-end inbound
flow: how a received payment is recognised from bank evidence, which service creates the receipt, and how it reaches
reconciliation.

| Q | Question |
|---|---|
| D5.1 | Which service creates the receipt from a credit on a bank statement or canonical transaction? |
| D5.2 | Does reconciliation consume the receipt, or does the receipt consume the reconciliation match? |
| D5.3 | How are unidentified receipts (no customer reference) handled and by whom? |
| D5.4 | Which event announces a received payment, and who owns its contract? |

**Build status (2026-12-10).** The directive adopts D5.1 to D5.4 and the flow is built, default off (B16, runbook `docs/runbooks/d5-inbound-settlement.md`): Banking confirms and classifies a final credit (`bank_inbound_settlements`, event `Banking.InboundSettlementConfirmed.v1`, linked compensating reversal), and AR-08 creates or links the receipt from that event only (inbox dedupe by event id, unique settlement key, dead-letter and replay). Unidentified cash gets a receipt with no customer plus a triage record; AR never assigns a customer. D5.2: reconciliation and the receipt stay independent. **Not built, needs owners:** the GL posting and accounting treatment of unapplied cash (Accounting sign-off; no posting is invented), the Treasury triage / AR investigation commands, and which roles hold the three new Banking actions.

Decision: ____________  Decided by: ____________  Date: ______

---

## D6. Console cutover

The console uses only the legacy `CompleteStatement` flow plus the read-only period-status call. Its status type lacks
`PENDING_CONFIRMATION`, and its copy says an exception counts as resolved while run certification treats every
non-MATCHED line as unresolved. Since the BR-13 work, callers of the run and line commands must send `If-Match` and an
`Idempotency-Key`.

| Q | Question |
|---|---|
| D6.1 | Who owns the console change and when? |
| D6.2 | Is a `Deprecation` header on `CompleteStatement` acceptable now, and is a 410 acceptable later (needs telemetry showing no external callers)? |
| D6.3 | Which console fix goes first: the status type and copy (small), or the run panel (create, bind, freeze, certify, items, groups)? |

Blocked: BR-17i and BR-06. No 410 without the console owner's approval.

Decision: ____________  Decided by: ____________  Date: ______

**Build status (2026-12-10).** The directive's D6.2 is built as default-off settings (B54, runbook
`br17i-legacy-completion.md`): `BANKREC_LEGACY_COMPLETE_MODE` (`allow`, `guarded`, `block`) and `BANKREC_LEGACY_DEPRECATION_AT`
(the `Deprecation` header; no Sunset, no 410). D6.3 P0 is built in zoiko-suite-frontend-platform (B64): `PENDING_CONFIRMATION` and an unknown-status fail-closed rule, exception copy corrected, contract tests; and legacy completion now refuses `PENDING_CONFIRMATION` lines. Not built: the run panel (the directive sequences it after D1 to D5 are signed and API-ready), the D6.1 named lead, and any 410. The console work for the run panel lives outside this
repository (zoiko-suite-frontend-platform) and is not started. Needs from the console owner: a named lead, and the usage evidence for the legacy route.

---

## D7. Idempotency retention

ZS-API-001 requires at least 30 days of retention for Class A commands. The service never deletes claims. Is that
acceptable for storage, or is there an archival or purge policy? Until the retention owner answers, nothing is purged. Built meanwhile (B58, B67): an append-only archive, legal holds and digest verification, with no purge; a scheduled archiver for named tenants (copies only, 30-day minimum), legal-hold, verification and statistics routes, and archive-lookup on an old-key retry, all default off. Still the Retention owner's and Legal/Privacy's: the hot interval, hold authority, jurisdiction schedules, payload minimisation and any purge.

Decision: ____________  Decided by: ____________  Date: ______

---

## Also noted (for visibility, no decision requested)

- Auto-match has no batch-level Idempotency-Key yet; engineering will add it (a handler-level claim with a stored
  summary). Retrying it is safe today because only still-unmatched lines are acted on.
- The pre-flight query for duplicate live runs (BR-17b) has not been run against real data; the runbook has the query.
- `go test -race` has not been run for these changes locally; CI will run it.
