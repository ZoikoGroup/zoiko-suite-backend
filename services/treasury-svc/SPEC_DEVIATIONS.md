# Spec deviations — treasury-svc (BNK-01, BNK-08, BNK-09, BNK-10)

Governing document: `ZoikoSuite_Banking_Cash_Treasury_Detailed_Service_Specifications_v1_0.docx`
(ZS-SVC-E-001 v1.0), §7 profiles "BNK-01 — Bank Account", "BNK-08 — Cash
Position", "BNK-09 — Treasury Transfer" and "BNK-10 — FX Exposure"; the §2
invariants 1, 2, 18, 20–25; the §4 shared contract (context, concurrency,
idempotency, errors, external state, sensitive data, evidence); the §8 payment
execution state matrix; the §9 rows "Treasury transfer | BNK-09 → BNK-06/07 →
ACC", "Cash position | BNK-08 projection only" and "FX exposure | BNK-10
analytical view"; §12 negative paths 1–4 and 30–40; and the §17 anti-patterns
"Cash position treated as ledger/bank source of truth", "Cross-entity transfer
treated as internal same-entity movement" and "FX exposure triggers autonomous
hedge/payment". The copy in `docs/architecture/original_doc/` is byte-identical
to the one in `docs/architecture/`.
First survey of this service against the spec (2026-10-22).

**Citation check.** Every BNK-01/08/09/10 line cited in the review request was
compared with the docx text: commands, queries, state models, SoD lines,
failure/degradation semantics and minimum negative-path certification all match
the document word for word. Nothing was missing or misquoted. Two lines the
request did not quote are used below: BNK-09's permissions
("treasury.transfer.read/create; treasury.transfer.approve;
treasury.transfer.authorize; treasury.transfer.cancel") and BNK-10's state
model and negative paths ("Forecast assumption changed without versioning;
Stale FX rate used without warning; Cross-entity exposure netted without
policy; Exposure scenario automatically triggers payment/trade").

**File mapping.** The `bnkNN_handler.go` / `bnkNN_store.go` names were checked
against the routes, not assumed. They are accurate, with three exceptions:
- BNK-01's `CreateBankAccount` and `ListBankAccounts` (`RegisterBankAccount`,
  `ListBankAccounts`) live in `handler.go`, not `bnk01_handler.go`.
- The pre-BNK-08 cash views (`/positions`, `/effective-cash`, `/forecasts`,
  `/thresholds`) also live in `handler.go`. They are not BNK-08 commands, but
  they compose the same bank balances and are covered in the BNK-08 section.
- `bnk09_handler.go` also serves `/transfers/{id}/fingerprint`, a
  service-to-service read that payment-initiation-adapter-svc (BNK-06) uses
  to verify a treasury payment.

**Overall.** The service has a real append-only spine:
- BNK-01: account history and ownership evidence are supersede-only, and
  triggers make legal entity and identifiers immutable outside a rotation.
- BNK-09: transfers have maker-checker controls backed by DB triggers, and
  the saga resumes by status, with every external call idempotent.
- BNK-08 and BNK-10: snapshots are immutable once calculated, and every
  write enqueues its event in the same transaction.

The most important finding is that **the cross-entity treasury transfer — the
one path that drives intercompany accounting — could never complete** (A18).
The transfer was approved and authorized, and Execute sent the payment
attempt to BNK-06. The store then refused to record the submission, so the
ledger and intercompany steps never ran, and the payment had already left.
A same-entity draft could also be amended into a cross-entity movement and
executed as same-entity (A19).

Both are closed in this pass, together with:
- BNK-09: authorization against the wrong scope (A20), a reject with no
  permission check (A21), and unauthenticated transfer reads (A22).
- BNK-01: an unscoped account list (A1) and an amend that always failed or
  blanked fields (A4).
- BNK-08: staleness that was frozen at calculation, so a published position
  was served as current forever (A10); silently dropped accounts (A11); and a
  refresh that could retire another entity's snapshot (A13).
- BNK-10: RecordFXRate failing on every call (A29) and a scenario silently
  using parity (A30).
- Cross-cutting: `float64` money and rates end to end (A34), replaced with
  exact decimals while keeping the JSON wire shape and pre-existing hashes
  verifiable.

The largest open items are structural:
- Nothing feeds real bank balances into the service (A9).
- Transfers now complete on BNK-07 settlement (B20), and a resubmitted
  transfer sends a new payment (B21). The accounting half of A23 (journal
  and intercompany at submission, no reversal on return) stays open.
- Treasury and BNK-06 hold money in narrower columns than the canonical
  data model's NUMERIC(38,12), and not the same ones: 16 integer digits
  here, 14 in BNK-06 (A36, tracker XC-17).

Rough coverage after this pass: BNK-01 ~70%, BNK-08 ~45%, BNK-09 ~55%, BNK-10
~50%.

## Command-by-command

Status key: **Done** = implemented as named; **Partial** = exists with a gap
listed below; **Missing** = no route.

### BNK-01 — Bank Account

| Spec command / query | Route | Status |
|---|---|---|
| CreateBankAccount | `POST /accounts` (`RegisterBankAccount`) | Partial — creates `PENDING_VERIFICATION`, ACTIVE once ownership is verified (A2, B23); masked form enforced (A3, B25) |
| VerifyBankAccountOwnership | `POST /accounts/{id}/verify-ownership` | Done — creator cannot verify, re-verification included; no recorded creator: refused (B24); evidence append-only; activates a DRAFT or PENDING_VERIFICATION account (B23) |
| AmendBankAccountMetadata | `POST /accounts/{id}/amend-metadata` | Done after A4 |
| ChangeOperationalUse | `POST /accounts/{id}/change-operational-use` | Done |
| SuspendBankAccount | `POST /accounts/{id}/suspend` | Done — reason not in history/event (A6) |
| ReactivateBankAccount | `POST /accounts/{id}/reactivate` | Done |
| CloseBankAccount | `POST /accounts/{id}/close` | Done — reason not in history/event (A6) |
| RotateAccountIdentifierToken | `POST /accounts/{id}/rotate-token` | Done — trigger enforces `token_version + 1`; masked form enforced (B25) |
| GetBankAccount | `GET /accounts/{id}` | Done |
| GetBankAccountMasked | `GET /accounts/{id}/masked` | Done (separate, lower permission) |
| (sensitive read) | `GET /accounts/{id}/account-number` | Done — `BANK_ACCOUNT_SENSITIVE_READ` with purpose, step-up/JIT, recorded (A5, B26) |
| GetBankAccountAsOf | `GET /accounts/{id}/as-of` | Done — append-only history |
| GetOwnershipEvidence | `GET /accounts/{id}/ownership-evidence` | Done |
| ListConnectionOptions | `GET /accounts/{id}/connection-options` | Done — live from banking-connector-svc, fails closed |
| GetAvailableActions | `GET /accounts/{id}/available-actions` | Done |
| (list) | `GET /accounts` | Done after A1 |

### BNK-08 — Cash Position

| Spec command / query | Route | Status |
|---|---|---|
| CalculateCashPosition | `POST /cash-position/calculate` | Partial — no real bank-balance source (A9); translation done after A15/B41 |
| RefreshCashPosition | `POST /cash-position/refresh` | Done after A13 |
| PublishCashPositionSnapshot | `POST /cash-position/{id}/publish` | Done after A10 |
| SupersedeCashPositionSnapshot | `POST /cash-position/{id}/supersede` | Done after A13 |
| GetCashPosition | `GET /cash-position` | Partial — returns latest regardless of status (B6) |
| GetCashPositionAsOf | `GET /cash-position/as-of` | Done |
| GetSourceFreshness | `GET /cash-position/{id}/freshness` | Done after A10/A12 |
| GetAccountDrilldown | `GET /cash-position/{id}/drilldown` | Done after A12 |
| GetCurrencyBreakdown | `GET /cash-position/currency-breakdown` | Partial — latest snapshot per reporting currency; each translated since B41 |

### BNK-09 — Treasury Transfer

| Spec command / query | Route | Status |
|---|---|---|
| CreateTreasuryTransfer | `POST /transfers` | Done — after A25 also requires ACTIVE accounts; liquidity decided in the create transaction (B17); value date and purpose required and bound into approval, same-currency only (B27); no transfer type, FX, cut-off or fees (A26) |
| AmendTreasuryTransfer | `POST /transfers/{id}/amend` | Done after A19 |
| SubmitTransfer | `POST /transfers/{id}/submit-for-approval` | Done (DRAFT → PENDING_APPROVAL) |
| ApproveTreasuryTransfer | `POST /transfers/{id}/approve` | Done after A20 |
| RejectTreasuryTransfer | `POST /transfers/{id}/reject` | Done after A21 |
| AuthorizeTreasuryTransfer | `POST /transfers/{id}/authorize` | Done after A18/A20 — cross-entity only (B9) |
| InitiateTreasuryTransfer | `POST /transfers/{id}/initiate` (alias of `/execute`) | Partial — completes only on BNK-07 settlement (B20); cross-entity journal and pairing only after settlement (B36); returns not yet corrected (A23) |
| CancelBeforeSubmission | `POST /transfers/{id}/cancel` | Done after A18 (now covers AUTHORIZED) |
| ResolveTreasuryTransfer | `POST /transfers/{id}/resolve` | Done after A24 — RESUBMIT is a new payment generation, sent once BNK-07 has resolved the previous payment (B21) |
| GetTreasuryTransfer | `GET /transfers/{id}` | Done after A22 |
| GetTransferApproval | `GET /transfers/{id}/approval` | Done after A22 |
| GetTransferExecution | `GET /transfers/{id}/execution` | Done after A22 |
| GetAvailableActions | `GET /transfers/{id}/available-actions` | Done after A22 |
| ListTransfers | `GET /transfers` | Done after A22 |
| (operator) | `POST /transfers/{id}/mark-returned` | Manual, and from BNK-07 reports (B20) |
| (returns) | `GET /transfers/{id}/returns`, `POST /transfers/{id}/returns/{returnId}/evidence\|verify\|dispute` | Done (B42): a completed transfer's linked returns |

### BNK-10 — FX Exposure

| Spec command / query | Route | Status |
|---|---|---|
| CalculateFXExposure | `POST /fx/exposure-snapshot/calculate` | Partial — source population incomplete (A31); functional currency from REF-01, coverage and rate basis (B56) |
| RefreshFXExposure | `POST /fx/exposure-snapshot/refresh` | Done after A32 |
| PublishFXExposureSnapshot | `POST /fx/exposure-snapshot/{id}/publish` | Done after A32 |
| RunFXScenario | `POST /fx/scenario` | Done after A30 — permission is the view permission (A33) |
| SupersedeFXExposureSnapshot | `POST /fx/exposure-snapshot/{id}/supersede` | Done after A32 |
| GetFXExposure | `GET /fx/exposure-snapshot` (snapshot) and `GET /fx/exposure` (live) | Done |
| GetFXExposureAsOf | `GET /fx/exposure-snapshot/as-of` | Done |
| GetCurrencyBreakdown | `GET /fx/exposure-snapshot/currency-breakdown` | Done |
| GetMaturityProfile | `GET /fx/exposure-snapshot/maturity-profile` | Done — fixed buckets |
| GetScenario | none | Missing — deliberate (B12) |
| GetSourceLineage | `GET /fx/exposure-snapshot/{id}/lineage` | Done after A32 — names the functional currency, coverage and rate basis (B56); sources still thin (A31) |
| (rates) | `POST /fx/rates` | Done after A29 |

## A. Not implemented / weaker than the spec

### BNK-01 — Bank Account

- **A1. The account list skipped authorization when no legal entity was given
  — closed in this pass (8c90c0be).** §2 invariant 2 says raw values never
  appear in list APIs, and the §7 failure line says "sensitive values are
  never exposed in ordinary list/log/search APIs". `GET /v1/treasury/accounts`
  called `CheckAllowed` only `if legalEntityID != ""`. Without the parameter it
  made no permission check and returned every account in the tenant: masked
  number, bank identifier, creator principal, status. Any principal with a
  tenant header could enumerate the tenant's accounts across all legal
  entities. Masked numbers are the only identifier stored (A3), so no raw
  number was exposed. It is still a real authorization bypass, not a spec
  nicety. `legal_entity_id` is now required (400 otherwise) and always
  authorized. The only caller, financial-close-svc's `ListBankAccounts`,
  already sends it.
- **A2. `DRAFT → PENDING_VERIFICATION → ACTIVE` is not reachable.** The state
  model is "Draft → PendingVerification → Active → Suspended → Closed".
  `RegisterBankAccount` hard-codes `AccountStatus: "ACTIVE"`, and the request
  has no status field. No command moves an account from DRAFT or
  PENDING_VERIFICATION to ACTIVE. Migration 000003 records this as deliberate
  backward compatibility: a PENDING account would drop out of every cash
  aggregation until verified. The domain comment says callers "may explicitly
  use" DRAFT/PENDING_VERIFICATION, but no API path lets them. Ownership
  verification is the real gate: BNK-09 refuses unverified accounts. That
  makes the orthogonal "verified" fact load-bearing in place of the status
  leg. *Why not fixed:* changing the create default, or adding an activate
  command tied to verification, changes every caller's flow and cash
  aggregation. It is a product decision.
  *Closed (TR-11, 2026-12-17, B23):* the spec's state model and its failure
  line ("Unverified or suspended account blocks protected outbound use")
  decide it: a new account is PENDING_VERIFICATION, and verifying its
  ownership makes it ACTIVE. The database refuses ACTIVE without current
  ownership evidence (migration 000019).
- **A3. Masking is trusted, not enforced.** `masked_account_number` (create)
  and `new_masked_account_number` (rotate) are stored exactly as sent. The
  service never sees a raw number, so nothing it stores is raw by its own
  doing. But if a caller sends an unmasked number, it is stored and returned
  by every read, the list included. That is the "Sensitive account number
  returned in list API" negative path, defended only by caller discipline.
  *Why not fixed:* rejecting "unmasked" input needs a defined mask/token
  format. A digit-count rule would also reject legitimate opaque tokens. This
  needs a ZS-SEC-001 tokenization decision, not a heuristic.
  *Closed (TR-13, 2026-12-17, B25):* the tokenized path (TOKENIZATION_ENFORCED)
  already derived the mask from the real number. The platform's own
  `MaskAccountNumber`, shared with banking-connector-svc and
  payee-banking-identity-svc, defines the masked form ("*" then at most 4
  characters), so the untokenized path now accepts only that form, and every
  read masks a value stored before.
- **A4. Amend failed or blanked fields unless every field was resent — closed
  in this pass (8c90c0be).** The store wrote all five fields as sent, but
  migration 000003's trigger lets `bank_identifier` change only with
  `token_version + 1`.
  - An amend that left out `bank_identifier` (the handler test sends only
    `account_name`) wrote `''`, tripped the trigger and returned 503.
  - An amend that resent the identifier but not `branch_ref`, `country` or
    `account_type` blanked them.
  - The store tests always resent every field, and the handler test runs
    against a mock, so neither caught it.

  Amend is now partial: an empty field keeps its value, in one SQL
  statement. It never touches `bank_identifier`, and a request that tries to
  change the identifier gets 400 `identifier_change_requires_rotation`.
- **A5. No sensitive-read path, `bank.account.sensitive.read`, or
  purpose/step-up/JIT.** Nothing raw is stored (A3), so there is nothing to
  gate. If tokenized raw identifiers are ever stored, the SoD line
  "sensitive identifier access requires purpose + step-up/JIT policy" applies
  and is unimplemented.
  *Closed (TR-14, 2026-12-17, B26):* tokenization (TOKENIZATION_ENFORCED) and
  `GET /accounts/{id}/account-number` were added since this was written, gated
  by TOKEN_DETOKENIZE only. That read now needs BNK-01's own permission, a
  purpose, a step-up or just-in-time decision from authorization-svc, and is
  recorded before the number is returned.
- **A6. Thin evidence for status changes. — Closed (migration 000013), one
  sub-item intentional.**
  - The §7 evidence line asks for "prior/new values, source, verifier,
    effective dates, … actor/approver and reason". `suspend_reason` and
    `close_reason` were stored on the row but not in `bank_account_history`
    or the event payloads — migration 000006's own doc comment promised a
    snapshot of "every field on bank_accounts that a BNK-01 command can
    change," which these always were. Both columns now exist on
    `bank_account_history` (migration 000013), are populated by
    `recordAccountHistory`, are readable back through `GetBankAccount`/
    `GetBankAccountAsOf`, and appear in the `suspended`/`closed` event
    payloads. The history trigger (`reject_account_history_mutation`) was
    extended to cover both new columns, so they are append-only like every
    other field on that row.
  - Every event after `created` carried an empty correlation ID —
    `VerifyOwnershipParams`, `AmendBankAccountMetadataParams`,
    `ChangeOperationalUseParams`, `SuspendAccountParams`,
    `ReactivateAccountParams`, `CloseAccountParams` and
    `RotateAccountTokenParams` all gained a `CorrelationID` field, threaded
    from each handler's `X-Correlation-ID` header through to
    `enqueueBankAccountEvent`.
  - `BankAccountChanged` is emitted as three finer events
    (`metadata-amended`, `operational-use-changed`, `token-rotated`) — left
    as is: this is finer-grained evidence, not thinner, and the spec names
    no single combined event type to conform to instead.
- **A7. Maker-checker on ownership verification has a legacy hole.** The
  creator-cannot-verify check is `CreatedByPrincipalID != "" && == principal`.
  Accounts created before migration 000003 have an empty creator, so anyone
  can verify them. Re-verification (superseding evidence) is single-actor:
  any non-creator with `BANK_ACCOUNT_VERIFY` can replace the standing
  evidence, with no second approval.
  *Closed (TR-12, 2026-12-17, B24):* an account with no recorded creator
  cannot be verified (409 `account_creator_unknown`), the creator cannot
  verify or re-verify it, and the database refuses both (migration 000020).
  Re-verification by another independent principal stays a single step: see
  B24.
- **A8. Other contract gaps.**
  - No expected-version/ETag on account mutations. CAS is on status only
    (§4 concurrency).
  - The §4 problem types (`BANK_ACCOUNT_UNVERIFIED`, etc.) are not used; the
    service returns its own snake_case codes.
  - Account creation writes a 0.00 "balance trace" with `_ =`, ignoring the
    error.
  - Legal-entity ownership is immutable by trigger (close and recreate), so
    the SoD line "entity ownership change requires independent evidence" is
    met by making the change impossible in place.

  *Partly closed (TR-18, 2026-12-18, B30):* every account command now
  requires the account's version (If-Match or `expected_version`), checked
  atomically in the store; the unversioned `UpdateBankAccountStatus` bypass
  is removed. The 0.00 balance trace was already removed by TR-01 (A9, B15).
  Entity ownership stays met by immutability. Still open (TR-18b): the §4
  stable problem types; done for treasury in B52 (TR-18b1).

### BNK-08 — Cash Position

- **A9. There is no real bank-balance source.** BNK-08's dependencies are
  "BNK-01/02/03/07", and its inputs start with "bank balances". The only
  writer of `cash_balances` in the whole repository is `RegisterBankAccount`.
  It writes a 0.00 placeholder dated at registration, so:
  - Every cash position sums zeros.
  - Every balance is older than 24 hours one day after the account is
    registered, so the position is stale and cannot be published.
  - BNK-09's liquidity-threshold check also reads this placeholder (A27;
    closed by B17).

  Nothing ingests BNK-03 statement balances or BNK-07 settlement movements.
  *Why not fixed:* this is an integration (consume BNK-03 balance events into
  `cash_balances`), not a local patch.
  *Closed (a50505df; reconfirmed and completed 2026-12-16, tracker TR-01; see
  B15).* The integration exists: `BankStatementConsumer` writes each accepted
  statement's closing balance, and registration no longer writes the 0.00
  placeholder. TR-01 added the checks it lacked.
- **A10. Staleness was frozen at calculation, so a published position was
  served as current forever — closed in this pass (29baaaaf).** The spec
  says "stale is derived from source freshness, not operator choice" and
  "never silently carry forward old bank balance as current".
  `has_stale_component` was computed once, at calculation, and
  `EffectiveStatus` turned a PUBLISHED snapshot into `STALE` only if that
  stored flag was set. Publish refuses a snapshot whose flag is set, so
  `STALE` was unreachable. A snapshot published from fresh balances stayed
  PUBLISHED and current however old it got, and a snapshot calculated three
  days ago could still be published. This is the "Stale bank balance
  displayed as current" negative path.

  Staleness is now derived on every read (`domain.CashPositionStale`): the
  stored flag, or the oldest composed balance aged past
  `BankBalanceStalenessThreshold`. Publish uses the same rule.
  `GetSourceFreshness` reported the bank-balance component's as-of time as
  the calculation time. It now reports the oldest composed balance's own
  timestamp.
- **A11. A failed or missing balance was silently left out of the total —
  closed in this pass (29baaaaf).** The composition did `if err != nil ||
  bal == nil { continue }`. A store error, or an ACTIVE account with no
  balance, dropped that account from the sum with nothing to say the figure
  was partial. That is exactly what the failure line forbids ("must show
  stale/partial confidence"). The same silent skip was in `GetEffectiveCash`,
  `GetForecasts` and `GetCashPositions`. A store error now fails closed (503)
  in all four views. An ACTIVE account with no balance marks the snapshot and
  effective cash stale, which blocks publish.
  *Forecasts closed in TR-19b (2026-12-18, B32):* `GetForecasts` still left
  a missing balance out silently and used a balance of any age as current.
  It now uses the same composition and flags both. `/positions` (per
  account) was closed in TR-19c (2026-12-18, B33).
- **A12. Freshness and drill-down reads had no permission check — closed in
  this pass (29baaaaf).** They required a principal but no
  `CheckAllowed`. Any principal in the tenant could read any legal entity's
  per-account balances by snapshot ID. Both now check `TREASURY_POSITIONS_VIEW`
  in the snapshot's legal entity, like every other cash-position read.
- **A13. Refresh was two transactions and could retire another entity's
  snapshot — closed in this pass (29baaaaf).** Refresh created the new
  snapshot (one transaction), then superseded `prior_snapshot_id` in a
  second. Authorization covered only the request's legal entity, and
  supersede accepted any snapshot ID. As a result:
  - A principal authorized for entity B could retire entity A's published
    position by passing its ID.
  - A failed supersede returned an error while the new snapshot stayed, and
    a retry created another.

  `domain.RefreshCashPositionParams` already described the intended atomic
  version but was unused. Refresh is now one transaction. Both refresh and
  the standalone supersede lock the old snapshot and require a different,
  live replacement for the same legal entity and currency (409
  `snapshot_scope_mismatch`).
- **A14. Restricted cash is caller-supplied; `restricted.cash.read` is
  absent.** `restricted_amount` is a number in the calculate request. The
  migration says the classification source is undecided. Omitting it counts
  restricted cash as freely available: the "Restricted cash counted as
  freely available" negative path, defended only by the caller. Restricted
  figures are visible to anyone with the view permission. *Why not fixed:*
  the classification source and the permission are open product decisions.

  *Closed (TR-09, 2026-12-19, B37):* CTO directive ZS-FIN-CTO-002 T12
  decided it. Restricted cash is now the account's governed restriction
  register, each change approved by a second person; an account without an
  approved attestation has UNKNOWN restrictions, funds no transfer and makes
  a cash position partial. The caller's `restricted_amount` is kept only as
  `declared_restricted_amount`. `TREASURY_RESTRICTED_CASH_READ` is
  registered (access-control migration `000074`).
- **A15. Only accounts in the reporting currency are counted; no
  translation.**
  - The composition filters `acct.CurrencyCode == currency`. Accounts in
    other currencies are silently excluded, not translated, and
    `fx_rate_version` is always `''`. That is the "FX rate version missing"
    negative path, met by never converting rather than by versioning the
    conversion.
  - Pending flows are AP plus payroll plus tax only. Pending receipts and
    in-flight treasury transfers, both listed as inputs, are absent.
  - Pending-flow weighting is absent.

  *Why not fixed:* reporting-currency translation needs the FX source/version
  decision BNK-10 also lacks (A31).
  *Translation closed 2026-12-21 (tracker TR-08, B41, CTO directive T11):* every
  active account counts, other currencies at REF-03's direct SPOT rate, rounded
  once; what cannot be translated is listed and the position is partial. Pending
  receipts, in-flight transfers and weighting remain open.
- **A16. `CashPositionBecameStale` fires only at calculation.** A snapshot
  that ages into STALE (A10) emits no event, because nothing runs when it
  crosses the threshold. That needs a scheduler or a read-side emitter.
  *Closed 2026-12-19 (tracker TR-04, B39):* publishing schedules a durable
  timer and a sweep sends the event when the position ages.
- **A17. Stale positions do not block treasury decisions.** The failure line
  says a stale view "may block treasury decisions by policy". BNK-09 does not
  consult BNK-08. Policy-dependent, so recorded and not built.
  *Closed for BNK-09 (2026-12-16, tracker TR-03; see B18).* A transfer is
  refused with `cash_source_stale` when the source account's latest balance
  is older than BNK-08's own threshold. The threshold's value, how age is
  measured, calendars, other decisions and any override are owner decisions:
  `docs/architecture/treasury-open-decisions.md` T1 to T7.

The negative path "Cash position used to overwrite ledger balance" is met:
nothing in BNK-08 writes `cash_balances`, the ledger, or any other service's
data. Snapshots are only ever inserted, and their figures are immutable by
trigger.

### BNK-09 — Treasury Transfer

- **A18. A cross-entity transfer sent its payment and then could never be
  recorded — closed in this pass (e9cce85b).** This was the most serious
  finding. `ExecuteTreasuryTransfer` submits a cross-entity transfer only
  from AUTHORIZED, because it refuses APPROVED cross-entity transfers. It
  called `SubmitTreasuryPayment`, which really creates and submits the BNK-06
  attempt, and then `MarkTransferSubmitted`. That CAS accepted only
  `status='APPROVED'`, so it failed (409), and the transfer stayed AUTHORIZED
  with the payment already sent. A retry got the same attempt back from
  BNK-06's idempotency and failed the same way.
  - The ledger posting and intercompany pairing, the whole cross-entity
    consequence the brief asked about, were wired but unreachable.
  - The store saga test passed because it submitted a cross-entity transfer
    straight from APPROVED, skipping the step the handler requires.
  - The handler tests passed because the mock's `MarkTransferSubmitted`
    accepts any status.

  The CAS is now `(APPROVED AND NOT is_cross_entity) OR (AUTHORIZED AND
  is_cross_entity)`, so the store also refuses an unauthorized cross-entity
  submission. `CancelBeforeSubmission` now also covers AUTHORIZED, which
  `domain.CanCancelBeforeSubmission` and `GetAvailableActions` already
  advertised. The new tests failed at HEAD (reproduced first) and pass now.
- **A19. A same-entity draft could be amended into a cross-entity movement
  and executed as same-entity — closed in this pass (e9cce85b).** The spec
  says "cross-entity movement cannot be disguised as same-entity transfer to
  bypass intercompany accounting". Amend replaced the source and target
  accounts but kept the original `is_cross_entity`. It also never checked
  permission in the new accounts' legal entities, or their status or
  verification. A maker could create a same-entity draft and point its
  target at another entity's account. The result:
  - It went through approval as same-entity, with no AUTHORIZED step.
  - It submitted from APPROVED and was marked COMPLETED straight after
    BNK-06 acceptance.
  - It never touched general-ledger-svc or intercompany-accounting-svc.

  This is the "Cross-entity transfer omits intercompany accounting" negative
  path. Amend now runs the new accounts through Create's checks and
  re-derives the flag from their legal entities. Execute also refuses (409
  `cross_entity_classification_mismatch`) any transfer whose stored flag
  disagrees with its accounts, before anything is sent.
- **A20. Every command after create authorized against the tenant ID —
  closed in this pass (e9cce85b).** Approve, authorize, execute, amend,
  submit-for-approval, cancel, mark-returned and resolve all called
  `CheckAllowed(principal, transfer.TenantID, action)`. That put the tenant ID
  in authorization-svc's `legal_entity_id` slot, so the approver's grant was
  evaluated against an entity that doesn't exist, not the one owning the
  money. Create already checked the source entity, and the target entity too
  when cross-entity. Every command now does the same, from the accounts'
  current legal entities. For cross-entity transfers, approve and authorize
  therefore need the permission in both entities, which is the spec's
  "dual-entity" reading (B9).
- **A21. Reject had no permission check — closed in this pass (e9cce85b).**
  Any principal with a tenant header (other than the maker) could reject any
  pending transfer. It now needs `TREASURY_TRANSFER_APPROVE` in the
  transfer's entities, since rejecting is the checker's other answer.
- **A22. Transfer reads needed only a tenant header — closed in this pass
  (e9cce85b).** `GetTreasuryTransfer`, `GetTransferApproval`,
  `GetTransferExecution`, `GetTransferAvailableActions` and `ListTransfers`
  required no principal and made no permission check. `ListTransfers`
  returned every transfer in the tenant. All now require a principal with
  `TREASURY_POSITIONS_VIEW` in the transfer's entities (B10), and the list
  requires `legal_entity_id`. Nothing outside the service called these
  routes. The fingerprint read stays principal-free (B11).
- **A23. "Completed" means BNK-06 accepted the attempt, not that money
  settled.**
  - The state model goes "… Submitted/Pending → Settled / Rejected / Returned
    / Cancelled".
  - §2 invariant 18 says initiation is not settlement, and §9 routes
    treasury transfers "BNK-09 → BNK-06/07 → ACC".
  - A same-entity transfer goes SUBMITTED → COMPLETED inside the same
    Execute request, as soon as BNK-06 reports SUBMITTED, and emits
    `treasury-transfer.settled`.
  - A cross-entity transfer posts the GL journal and pairs intercompany at
    SUBMITTED, also before settlement. §8 allows in-transit recognition at
    Submitted only "where approved accounting policy and evidence support
    it".
  - Nothing consumes BNK-07 status. Returns are recorded only by the manual
    `mark-returned`.
  - A transfer returned after LEDGER_POSTED/INTERCOMPANY_PAIRED keeps its
    journal and intercompany entry, and no reversal is raised (§8:
    "Returned … create return/reversal business event and accounting
    correction").

  *Why not fixed:* this needs a BNK-07 status consumer, a real Settled state,
  and a reversal path through general-ledger-svc and
  intercompany-accounting-svc. It is a design change across services.

  *Partly closed (TR-05, 2026-12-17, B20):* the BNK-07 consumer and the
  settled state are built. A transfer completes, and
  `treasury-transfer.settled` is emitted, only on BNK-07 SETTLED; BNK-07
  REJECTED, RETURNED and CANCELLED return it. Still open, as accounting
  policy questions (`docs/architecture/treasury-open-decisions.md` T8 to
  T10): the cross-entity journal and intercompany pairing at SUBMITTED, no
  accounting correction when a posted transfer is returned, and a
  COMPLETED transfer that BNK-07 later reports returned (quarantined, not
  applied).

  *Contained (TR-05a, 2026-12-19, B36):* the CTO directive ZS-FIN-CTO-002 (T8)
  decided settlement-triggered accounting by default and asked that
  submission posting stop now. A cross-entity transfer's journal and
  intercompany pairing are recorded only once BNK-07 has reported its payment
  settled; journals already posted at submission are reported as such and
  kept. Still open: automatic posting after settlement (TR-05b), evidence and
  dates per leg and the receiving entity's side (TR-05c), the correction of a
  posted transfer that is returned (T9, TR-05d) and the return record after
  completion (T10, TR-05e).

  *Return after completion built (TR-05e, 2026-12-21, B42):* BNK-07's return of
  a completed transfer's settling payment is a linked return record (reported,
  evidenced, verified by a second person or disputed); the transfer stays
  COMPLETED. The accounting correction is TR-05d.
- **A24. A returned transfer that is resubmitted reuses its original payment
  attempt.**
  - `SubmitTreasuryPayment` always uses `IdempotencyKey = transferID`.
    payment-initiation-adapter-svc answers a reused key with the existing
    attempt (200).
  - After RETURNED → RESUBMIT → re-approval → Execute, BNK-06 hands back the
    original attempt with its own last status. That is SUBMITTED unless BNK-06
    learned of the return, and nothing tells it.
  - The transfer is then marked SUBMITTED against the old attempt, and a
    same-entity one is marked COMPLETED. No new payment is ever sent, yet the
    transfer completes.

  The timeout case is safe. A retry after a lost response reuses the key,
  gets the same attempt back, and a PENDING_UNKNOWN attempt surfaces as 503.
  No duplicate is created, which is the right half of the "Provider timeout
  causes duplicate transfer" negative path. *Why not fixed:* a resubmission
  needs a new attempt identity (for example `transferID:generation`), and §2
  invariant 16 forbids a new attempt while the original is unresolved. Wiring
  that safely depends on A23's BNK-07 resolution, so it is not a key-format
  tweak.

  *Closed (TR-06, 2026-12-17, B21):* each resubmission is a new payment
  generation with its own BNK-06 keys, and it is not sent until BNK-07 has
  resolved the previous payment.
- **A25. Inactive accounts were not blocked — closed in this pass
  (e9cce85b).** Create checked ownership verification but not account
  status, so a SUSPENDED or CLOSED account could be a transfer's source or
  target. Execute re-checked neither fact before sending the payment. The
  §7 failure lines say "inactive account … blocks completion" and
  "unverified or suspended account blocks protected outbound use". Create
  and Amend now require both accounts ACTIVE and verified. Execute re-checks
  both immediately before the payment attempt, but not after submission,
  when the ledger steps must still record money that already moved.
  Legal-entity ownership cannot change in place (BNK-01 trigger), so
  "account ownership changed after approval" reduces to these status and
  verification re-checks.
- **A26. The transfer subject is incomplete.**
  - The spec's required inputs include value date, purpose, requested FX/rate
    basis and transfer type. None exist. `ExecutionDate` sent to BNK-06 is
    `time.Now()`.
  - The transfer currency is not checked against either account's currency,
    so cross-currency movement is neither supported nor refused.
  - No cut-off, provider capability or fee quote.
  - The protected-field hash and the BNK-06 fingerprint cover amount,
    currency and accounts only. That is all there is to cover, but §2
    invariant 21 names value date and purpose too.

  *Partly closed (TR-15, 2026-12-17, B27):* value date and purpose are
  required, stored, bound into the protected-field hash and the BNK-06
  fingerprint, and the value date is the execution date BNK-06 binds. A
  transfer's currency must be the currency of both accounts (cross-currency
  is refused, not sent). Still open, and waiting on decisions
  (`docs/architecture/treasury-open-decisions.md` T13): transfer type,
  requested FX/rate basis and FX quote, cut-off and value-date capability,
  provider capability, fee quote.
- **A27. Liquidity is checked against a placeholder balance.** Create checks
  only `balance − amount < threshold`, and only when a threshold is
  configured. It never checks `balance ≥ amount`, and the balance is A9's
  0.00 placeholder. With a threshold set, every transfer is refused; without
  one, there is no liquidity check at all. "Insufficient/uncertain liquidity
  … blocks completion" is not really met.
  *Closed (2026-12-16, tracker TR-02; see B17).* Liquidity is decided in the
  store, in the transaction that puts a transfer in flight, against the
  latest statement balance, the account's other transfers in flight and the
  entity's minimum, and again before the payment leaves.
- **A28. Thin events and evidence.** Recorded here rather than numbered
  separately:
  - Transfer events carry an empty `legal_entity_id`.
  - Approved, authorized, rejected, cancelled and returned carry no
    correlation ID.
  - `submitted` passes the payment-attempt ID as the correlation ID.
  - No event for ledger-posted or intercompany-paired.
  - The `returned` payload labels `authorizer_principal_id` as the actor.
  - Fiscal period is the calendar month (no fiscal-calendar dependency).
  - The same principal may both approve and authorize a cross-entity transfer
    (B9).

  *Partly closed (TR-16, 2026-12-18, B28):* every transfer event now names
  the paying legal entity and the transfer's correlation id, the saga steps
  name their actor, ledger-posted and intercompany-paired are events, and
  cancellation payloads name the principal who cancelled. Still open: the
  fiscal period (TR-16b) and approver-versus-authorizer (B9, decision T14).
  *Approver-versus-authorizer closed (TR-16c, 2026-12-19, B38).*
  *Fiscal period closed (TR-16b, 2026-12-20, B40): the journal's period is REF-05's for the settlement date.*

### BNK-10 — FX Exposure

- **A29. Every RecordFXRate failed — closed in this pass (aaaab68c).**
  `RecordFXRate` authorized with `legal_entity_id: ""`. authorization-svc
  refuses an empty legal entity with 400. The treasury authz client treats
  any non-200 as the authorization plane being down, so every call returned
  503 `authz_unavailable` and no rate could be recorded through the API.
  The handler tests use a mock authz and never saw it. It now asks for the
  `PLATFORM` scope: authorization-svc's `PlatformScopeSentinel`, which
  financial-control-svc and governance-decision-log-svc already send.
- **A30. A scenario with no recorded rate silently used parity — closed in
  this pass (aaaab68c).** `RunFXScenario` ignored "no rate recorded" and
  built the "current" side at a rate of 1.0, with a zero as-of time and no
  stale flag. It then reported the swing against parity as the change from
  current. This is the "Stale FX rate used without warning" negative path in
  its starkest form: no rate at all. It now refuses with 422
  `fx_rate_not_recorded`, as `GetFXExposure` does.
- **A31. Exposure population and lineage are thin.**
  - The required inputs are "foreign-currency bank balances; AR/AP/open
    financial items; intercompany/loan positions; approved forecast cash
    flows". Only AR/AP/obligations flows are composed (via
    `GetLiquidityForecastData`). Foreign-currency bank balances,
    intercompany and loan positions, and FIN forecasts are absent.
  - Functional currency is caller-supplied, not server-resolved per entity.
  - No monetary/non-monetary classification, no forward rates.
  - Buckets are hard-coded.
  - Rates are manually recorded with no source/type field: only pair, rate
    and effective time. The rate's ID stands in as `rate_version`.
    *Addressed by A37 with `FX_RATE_SOURCE_MODE=registry`.*
  - The snapshot keeps no source-population hash ("Source population
    hashes").
  - Bucket order follows Go map iteration, so the stored JSON is not
    byte-reproducible.

  *Why not fixed:* each source is a new integration. The REF FX source is
  now built (A37); the others remain.

  *Partly closed (TR-17, 2026-12-18, B29):* foreign-currency bank balances
  are now counted, every snapshot records its source population hash, count
  and the balances it counted, and buckets are returned and stored in a
  fixed order. Still open (TR-17b): intercompany and loan positions, FIN
  forecasts, server-resolved functional currency, monetary/non-monetary
  classification, forward rates and configurable buckets.
  *Decisions requested (2026-12-29):* `docs/architecture/treasury-open-decisions.md`
  T15a–h. The specifications settle two of the gaps above without a decision
  (T15a, T15e): the caller-supplied `functional_currency` is what BNK-10 calls
  the reporting currency, the functional currency is the entity's registry
  default, and the classification is general-ledger-svc's ACC-10 rule. Also
  found then: an overdue item lands in the 0-30D bucket, and obligations are
  counted at 0 because obligations-svc has no amount field.
  *Partly closed (TR-17b1, 2026-12-29, B56):* the functional currency is now the entity's, from REF-01, and the
  caller's currency is the reporting currency; every exposure lists its coverage with each counted class's ACC-10
  classification basis, and says what it was translated at ("not a forward valuation"); obligations are no longer
  counted. Still open (TR-17b): intercompany and loan positions (T15c), FIN forecasts (T15d), which classes a
  publishable snapshot needs (T15b), forward rates (T15f) and the buckets (T15g).
- **A37. Exchange rates from REF-03 (`FX_RATE_SOURCE_MODE=registry`).**
  BNK-10 resolves "approved spot/forward/reference rates" as server-resolved
  context and depends on "REF FX"; REF-03 (tenant-entity-registry-svc) owns
  exchange rates. In registry mode exposure is translated at REF-03's approved
  **SPOT** rate (`internal/ref03`), read with
  `GET /v1/fx/rates:latest?rate_type=SPOT&market_date=<today>&max_age_days=N`:
  the direct pair, else the opposite pair inverted (as general-ledger-svc
  does). `FX_RATE_MAX_AGE_DAYS` (default 31, 0-366) bounds how old a rate may
  be used at all; a rate older than a day is still shown and flagged stale
  (`FXRateStalenessThreshold`, now measured from REF-03's market date), as
  BNK-10 requires ("stale FX rate used without warning" is the failure, not a
  disclosed one).
  - `rate_version` records `ref03:<observation_id>[:inverse]`. An observation
    never changes, so this names the exact rate used. (The set is not in the
    version: the column is VARCHAR(64).)
  - `rate_used` is REF-03's rate rounded half away from zero to 8 decimals,
    the column's precision (NUMERIC(20,8)); the unrounded rate is recoverable
    from the observation. A rate that rounds to zero is not used.
  - No rate in the window: 422 `fx_rate_not_recorded`, as before. REF-03 not
    answering: 503 `fx_rate_source_unavailable`; never a fallback to
    treasury's own `fx_rates`.
  - `POST /v1/treasury/fx/rates` answers 409 `fx_rates_owned_by_ref03`: a rate
    recorded here would never be used. Existing rows stay for the snapshots
    that name them.
  - Treasury has no rate types; SPOT is the type for a position's current
    value. Forward rates are still not supported (A31).
  - The REF-03 call carries the tenant and `X-Workload-Id: treasury-svc`, and
    goes over treasury's mTLS identity when `TENANT_REGISTRY_MTLS_URL` is set
    (B56); outside local the registry's identity
    gate refuses unverified callers. No caching: a corrected REF-03 rate set
    applies from approval.
- **A38. An unavailable AR, AP or obligations source read as an empty one —
  closed 2026-11-28.** `GetLiquidityForecastData`, which FX exposure (view,
  scenario, calculate, refresh) and the liquidity forecast are composed from,
  skipped a source that was unreachable, answered anything but 200, or sent a
  body that did not decode, and returned no error. So an AR outage read as
  "no receivables": exposure was computed, and could be calculated into a
  snapshot and published, with a falsely low figure. The failure lines forbid
  exactly that — BNK-08 "if a critical source is stale/unavailable, view must
  show stale/partial confidence and may block treasury decisions", BNK-10
  "missing/stale material source ... reduces confidence/blocks publication" —
  and the engineering contract's §24 allows a fallback "only if semantically
  safe". It is the same rule A11 applied to bank balances, left unapplied on
  this path. The callers already answered 503 (`upstream_dependency_unavailable`,
  `forecast_failed`) on an error; they never received one.
  - Each source now fails closed: unreachable, non-200 (including a misrouted
    404) or an undecodable body is `ErrARServiceUnavailable` /
    `ErrAPServiceUnavailable` / `ErrObligationsUnavailable`, and no partial
    population is returned. A 200 with an empty list is a real empty
    population and is kept.
  - The response body is now always closed; it was left open on every
    non-200, holding a connection per failed call.
  - *Blocking, not labelled partial confidence.* Showing a partial result
    with a confidence marker would need new snapshot fields and a policy for
    what may be published; refusing satisfies "may block treasury decisions"
    without either. Partial-confidence snapshots remain open.
  - `GetOutstandingObligations` (effective cash, cash position) had the same
    shape; closed in A39.
  - *Tests:* `internal/clients/liquidity_test.go` (each source down, 404,
    undecodable, unreachable; empty lists valid; all fail against the old
    client); `internal/handler/liquidity_outage_test.go` (exposure, scenario
    and snapshot calculation refused with nothing stored; forecast refused).
- **A39. A 404 from obligations-svc read as "no obligations" — closed
  2026-11-28.** `GetOutstandingObligations`, read by effective cash and the
  cash-position calculation (BNK-08), answered a 404 with 0/0 and returned an
  undecodable body as an untyped error. It returns 0/0 in any case today
  (obligations-svc has no amount field: the V1 gap noted in the code), so no
  figure changed. But a misrouted or missing obligations-svc let both views
  proceed as if obligations had been checked, which BNK-08's failure line
  forbids. It now uses the same fail-closed fetch as A38: unreachable, any
  non-200 (404 included) or an undecodable body is
  `ErrObligationsUnavailable`, and both callers already answer 503
  `upstream_dependency_unavailable` on it, storing no snapshot. A 200 with an
  empty list is a real "none".
  - *Tests:* `internal/clients/liquidity_test.go`
    (`TestOutstandingObligations_FailsClosed`: 404 and undecodable fail against
    the old client); `internal/handler/liquidity_outage_test.go` (effective
    cash and cash position refused, no snapshot stored).
- **A32. Staleness frozen at calculation; refresh not atomic or scoped;
  lineage read unauthenticated — closed in this pass (aaaab68c).** These are
  the same defects as A10/A13. Staleness is now derived on every read from
  the recorded rate's age (`domain.FXExposureStale`; a same-currency identity
  rate never ages). Refresh is one transaction, and refresh and supersede
  require a different, live snapshot for the same legal entity and currency
  pair. `GetSourceLineage` needed only a tenant header; it now needs view
  permission in the snapshot's legal entity.
- **A33. `RunFXScenario` uses the view permission, not
  `fx.scenario.run`.** It checks `TREASURY_POSITIONS_VIEW`. A distinct action
  needs authorization-svc configuration, so it is recorded here, not
  invented.

  *Closed (TR-10, 2026-12-17):* `RunFXScenario` checks
  `TREASURY_FX_SCENARIO_RUN`, registered by access-control-svc migration
  000072 (STANDARD, as the other `TREASURY_FX_*` actions). Rollout: a
  principal who could run scenarios through the positions view needs the
  new action granted; no role template is changed here (a role-design
  decision, as for other registrations). Test:
  `internal/handler/tr10_fx_scenario_permission_test.go`, with the view
  permission alone refused; reverting the check fails it.

These BNK-10 rules are met and verified in the code:
- **"Assumptions/rates cannot be altered retroactively in a published
  snapshot."** Migration 000009's trigger rejects any change to rate,
  rate as-of, rate version, netting scope, buckets, totals,
  `has_stale_component` or calculator on every snapshot. Only status,
  publish fields and a one-time `superseded_by` may change. `fx_rates` is
  fully append-only.
- **"Analyst cannot convert scenario into payment/trade execution."** The
  scenario path imports no payment, ledger or intercompany client, and
  scenario output is never persisted.
- **"No silent netting across entities/currencies."** Every snapshot is one
  legal entity and one currency pair, with `netting_scope` recorded as
  `SINGLE_ENTITY:<id>`. The net figure nets receivables against payables
  within that scope only.

### Cross-cutting

- **A34. Money is `float64` end to end — closed in this pass.** Transfer
  amounts, balances, thresholds, snapshot figures and FX rates were
  `float64` in Go, over `NUMERIC(20,4)` and `NUMERIC(20,8)` columns. This is
  the same ZS-DATA-001 D06 class closed in payment-initiation-adapter-svc
  (A6 there). The fix follows that service's `Decimal` design:
  - `internal/domain/decimal.go` is a string-backed `Decimal` parsed into
    `big.Rat`; it never routes money or rates through `float64`. It has
    separate `NUMERIC(20,4)` money and `NUMERIC(20,8)` rate validators, so an
    input the column would round or overflow is refused, never changed.
  - Every treasury money field and every FX rate/amount uses it: cash
    balances, thresholds, effective cash, forecasts, BNK-08 snapshot figures,
    BNK-09 transfer amounts and BNK-10 rates, buckets and scenario output.
    Stores select the numeric columns with `::text`; no pgx numeric-to-float
    conversion remains.
  - JSON stays backward compatible: `Decimal` marshals as a bare JSON
    number and accepts either a number or a quoted string on input. BNK-06
    receives the exact digits as a JSON number.
  - Arithmetic is exact `big.Rat` (`Add`, `Sub`, `Mul`, `Cmp`, `SumDecimals`,
    `NetDecimals`). The only deliberate rounding is BNK-10's FX conversion:
    each bucket and its functional-currency conversion are rounded to four
    decimal places, halves away from zero, and the totals are the sums of the
    rounded buckets so the persisted snapshot's total equals its buckets.
  - AP/AR amounts are validated at the client boundary before they enter a
    sum, so an upstream value the snapshot column would round fails closed.
  - Hash compatibility was checked against real legacy values, not assumed.
    New rows hash the exact four-place decimal text and store
    `v2:<base64url sha256>` (46 characters, inside the existing
    `VARCHAR(64)` column, so no schema migration). The old
    `fmt.Sprintf("%.4f", float64)` is **not** byte-identical to that text for
    every `NUMERIC(20,4)` value: for example the stored decimal
    `596267352650.6170` formats through float64 as `596267352650.6169`.
    Approval accepts the v2 exact hash for v2 rows; for an unversioned
    64-hex row it accepts either the exact hash or the legacy float-formatted
    hash, so a row written before this pass verifies exactly as it did under
    the old read-back comparison. The marker matters: at large magnitudes one
    float64 can represent two adjacent four-decimal amounts, so a legacy
    rendering of a different amount can equal a new row's exact text. A v2
    row is never checked against the legacy rendering. (A create-time input
    with more than four decimals was already at risk of failing the old
    comparison because the column rounded it; the fallback neither makes
    that case worse nor silently accepts a changed amount.) The float64
    parse is confined to the old-row verification fallback; it is never used
    for a new hash, a fingerprint or money. Because the marker changes the
    stored string, a pre-A34 instance cannot approve a v2 row: deploy this
    service as one version. It fails closed, never silently accepts.
  - The fingerprint is live and not stored by treasury-svc.
    payment-initiation-adapter-svc re-fetches `/transfers/{id}/fingerprint`
    and compares the current string, so both sides use the same algorithm;
    BNK-06 does not hardcode the old rendering. An already-prepared BNK-06
    attempt executes without re-verification; a repeated PrepareAttempt
    carrying an old fingerprint fails closed rather than accepting a changed
    value.
  - Verification: `go build ./...`, `go vet ./...`, `go test ./...` and
    `go test -tags integration ./internal/store -count=1` all pass against a
    fresh disposable Postgres instance (the suite starts an embedded one when
    `TEST_DATABASE_URL` is unset; the final run used a fresh Postgres 16
    container), never the shared dev database. The decimal,
    hash-compatibility and exact threshold tests are the
    reproductions/proofs. No new N+1 queries:
    validation and arithmetic are local, and the existing batched balance
    reads are unchanged.
- **A35. Efficiency and transactionality, as asked.**
  - N+1: the cash views read balances one query and one transaction per
    account. Fixed: one `DISTINCT ON` query (`GetLatestCashBalances`).
  - BNK-09 commands now make a fixed number of reads per request: one
    transfer, two accounts, up to two authz calls and up to two verification
    reads. No per-row loops remain in the aggregation paths.
  - Calculation is one transaction (insert plus outbox events). Publish is
    one CAS update plus event. Refresh is now one transaction (A13/A32). A
    partially published snapshot is not possible.
  - Publish's stale check reads in a separate transaction from the CAS
    update. That is benign, because a snapshot can only become more stale,
    never less.
  - Every store method opens its own transaction, reads included.
  - AP/AR/obligations are read live from other services outside any
    transaction, so a snapshot's components are not a single consistent
    read. That is acceptable for an analytical view; the freshness record
    says so per component.

  *Reconfirmed and closed (TR-19, 2026-12-18, B31):* the items above still
  hold in today's code (every cash, FX and forecast view reads balances in
  one batched query). The one real gap was the event-driven cash recompute,
  which read, refreshed and published in three transactions; it is now one,
  and it no longer zeroes the restricted amount. The "latest" reads could
  serve a superseded snapshot under concurrency; fixed.
- **A36. BNK-09 accepts four decimal places; BNK-06 accepts two.** Treasury's
  transfer amount is `NUMERIC(20,4)` and A34 now preserves all four digits
  exactly. payment-initiation-adapter-svc's attempt amount is
  `NUMERIC(18,2)`, and its A6 validator refuses a third or fourth decimal
  rather than rounding it. A transfer with 3–4 decimals can therefore be
  created and approved but will be refused when Execute calls BNK-06. It is
  not silently rounded, but it also cannot execute. Resolving this needs a
  cross-service scale decision — widen BNK-06's column or reject more than
  two decimals at BNK-09 create/amend — so it is recorded rather than
  invented here.

  *Closed (TR-07, 2026-12-17, B22):* the scale disagreement was already
  gone when TR-07 was picked up. BNK-06 widened to NUMERIC(18,4) (its
  migration 000009) and both services check the amount against the
  currency's ISO 4217 minor units from currency-registry-svc (here at
  create and amend since 318e8f6e). TR-07 closes what was left: Execute
  rechecks the amount before the payment leaves, and BNK-06's refusal is
  reported as a refusal. Still open as a platform decision (XC-17): the
  integer-digit capacity differs (10^16 here, 10^14 in BNK-06), and both
  are below the canonical NUMERIC(38,12).

## B. Interpretations and additions (decisions a reviewer may want to reverse)

- **B1. Accounts stay ACTIVE at creation (A2).** Kept as the migration chose
  it; ownership verification, not status, is what BNK-09 gates on.
  *Superseded by B23 (TR-11, 2026-12-17).*
- **B2. The account list and transfer list require `legal_entity_id`.**
  Permission is granted per legal entity, so an unscoped list has nothing to
  be authorized against. A tenant-wide list would need its own permission.
- **B3. Amend is partial.** An empty field keeps its value, which also means
  amend cannot clear `branch_ref`, `country` or `account_type` to empty. A
  clear would need an explicit field.
- **B4. Account history excludes suspend/close reasons.** Left as built
  (A6).
- **B5. A missing balance marks a position stale, not 503.** A store error
  is an outage and fails closed. An ACTIVE account with no balance is
  missing data, so the position is still shown, flagged partial, and cannot
  be published. That matches "must show stale/partial confidence".
- **B6. `GetCashPosition` returns the latest snapshot whatever its status.**
  It may return CALCULATED, unpublished figures. A caller that wants only
  published positions has to filter. Left as built, since that is the store
  comment's stated intent, but it is a reasonable thing to tighten.
- **B7. Read-time staleness uses the thresholds that already existed.**
  Bank balances use 24h `BankBalanceStalenessThreshold`, and FX rates use 24h
  `FXRateStalenessThreshold`. Both are still constants; §16 makes them a
  certified configuration decision. AP/AR/obligations are treated as live at
  calculation, as the code already did. A snapshot's figures still age, but
  only the bank balance and the rate are judged stale.
- **B8. `has_stale_component` in a response is the derived value.** The
  stored column keeps the calculation's own verdict (immutable by trigger).
  Responses report the stored flag or the aged sources.
- **B9. A cross-entity transfer needs permission in both legal entities, and
  the same principal may approve and authorize it.** The SoD line says
  "cross-entity transfers may require dual-entity/controller approval". This
  pass checks every command's permission in both entities, which Create
  already did. It does not require the authorizer to differ from the
  checker; only the maker is excluded from both. Whether those must be
  different people is policy.
  *Superseded (TR-16c, 2026-12-19, B38):* the authorizer must now differ from
  the approver as well as the maker (CTO directive T14).
- **B10. Transfer reads use `TREASURY_POSITIONS_VIEW`.** The spec names
  `treasury.transfer.read`. There is no such action in this service, and
  every other treasury read uses the positions-view action, so reads follow
  that convention. A dedicated read action is an authorization-svc follow-up.
- **B11. `/transfers/{id}/fingerprint` stays principal-free.** It is the
  service-to-service read payment-initiation-adapter-svc calls to verify a
  treasury payment. It is tenant-isolated by RLS and returns the status and
  an opaque hash of a transfer whose ID the caller already holds. Since
  tracker PY-01 it also returns the transfer's subject (source and target
  bank account ids, amount as exact decimal text, currency) so the adapter
  can bind its attempt to what was approved, not only to the hash. These are
  internal account ids, not bank details. A reviewer may prefer a principal
  on this read now that it carries amounts.
- **B12. There is no `GetScenario`.** Scenario output is never persisted:
  "scenario outputs remain analytical and separate from approved treasury
  actions". `RunFXScenario` returns the full result synchronously. A
  persisted scenario would be a new entity, so the query is absent by design.
- **B13. `RecordFXRate` is a platform-scope decision.** An FX rate is a
  market observation shared by every entity reporting in that pair, so it is
  authorized at `PLATFORM`, not per entity. Rates are still stored per
  tenant.
- **B14. Verification in this pass.** Everything was run on a fresh,
  disposable `postgres:16-alpine` container on port 55443 (not the shared dev
  database), using `TEST_DATABASE_URL=… go test -tags=integration ./... -count=1
  -p 1 -v`. The container held the tests' rows afterwards, which confirms the
  suite used it rather than embedded Postgres.
  - Baseline at HEAD: 113 passed, 0 failed, 0 skipped.
  - After all four fix commits: 141 passed, 0 failed, 0 skipped.
  - The 28 new tests are the reproductions and the proofs of each closed
    item.
  - The three BNK-09 store tests for A18 were written first and failed at
    HEAD.

  Commits:
  - e9cce85b (BNK-09: A18–A22, A25)
  - 8c90c0be (BNK-01: A1, A4)
  - 29baaaaf (BNK-08: A10–A13, A35)
  - aaaab68c (BNK-10: A29, A30, A32)
- **B15. An accepted bank statement is an account's balance only if it is
  that account's (tracker TR-01, 2026-12-16).** BNK-08 takes its bank
  balances from BNK-03. Reconfirmed that this source is real:
  - banking-connector-svc emits `bank-statement.accepted` on its events
    topic, which is treasury's default topic;
  - `BankStatementConsumer` records the closing balance through the shared
    inbox, once per event, as of the statement date;
  - account registration no longer writes the 0.00 placeholder;
  - the connection's `bank_account_id` is checked against BNK-01 when it is
    linked, so the ids are treasury's.

  Fixed (red first):
  - **Wrong currency or entity.** A statement in another currency than the
    account, or under another legal entity, was recorded as the account's
    balance and summed into that entity's position as the account's own
    money. The consumer now reads the account in the inbox transaction. It
    quarantines for repair (fail closed, evidence kept) a statement whose
    account is unknown to the tenant, is in another currency, belongs to
    another entity, or whose payload tenant is not the event's. Currency
    codes are compared case-insensitively.
  - **Unlinked connections.** A statement of a connection with no BNK-01
    account (BNK-02 allows this) was quarantined as a poison event. It is
    bank evidence, not a treasury balance: it is now processed, with nothing
    recorded and no recalculation.
  - **Ties on the same date.** Two statements of one date gave an arbitrary
    "latest" balance. The latest is now decided by statement date, then
    arrival (`created_at`), then id, in both the single and the batch read.
    An older statement arriving late still does not replace a newer one.

  Tests:
  - `internal/events/bank_statement_consumer_test.go`;
  - `internal/store/tr01_bank_balance_test.go`: the real consumer, inbox
    and store on Postgres, covering one balance per event however often it
    is delivered, quarantine and no write for each mismatch, and the
    same-date and late-arrival ordering.

  Mutation checks: 8 of 8 caught.

  Not covered:
  - BNK-03 carries one closing balance, so ledger and available balance are
    the same figure;
  - BNK-07 settlement movements between statements are not applied.
- **B16. The statement's closing balance is read and recorded exactly
  (tracker XC-06, 2026-12-16).** banking-connector-svc sends balances as
  exact decimals (its XC-04). This consumer decoded them as `float64` and
  wrote `fmt "%.4f"` of the float, so `98765432109876.53` was recorded as
  `98765432109876.5312`. ZS-DATA-001 D06 forbids binary floating point for
  money. Three more defects were found the same way, all red first:
  - **A fifth decimal was rounded.** The NUMERIC(20,4) column rounded it on
    insert.
  - **A missing balance became zero.** A statement without a closing
    balance was recorded as a 0.0000 balance.
  - **A bad payload left no trace.** A payload whose amount was not a
    decimal was dropped before the inbox, with nothing recorded.

  Now:
  - the payload's balances are `domain.Decimal`: a JSON number or a numeric
    string, read exactly;
  - a closing balance that NUMERIC(20,4) cannot hold exactly (a fifth
    decimal, 10^16 or more), a missing or null one, or an undecodable payload
    is quarantined through the inbox for repair;
  - the recorded amount is the statement's own digits.

  Tests:
  - `internal/events/bank_statement_consumer_test.go`
    (`TheClosingBalanceIsRecordedExactlyOrNotAtAll`, red against the float
    consumer);
  - `internal/store/tr01_bank_balance_test.go`
    (`TestXC06_AClosingBalanceIsRecordedExactly`, through the real column).

  Mutation checks: 3 of 3 caught.

  Existing rows: a balance recorded before this change went through the
  float. It differs only when the statement had more than about 15
  significant digits or a fifth decimal, and the account's next statement
  supersedes it.

- **B17. A transfer is refused unless the source account can cover it
  (tracker TR-02, 2026-12-16).** BNK-09: "Insufficient/uncertain liquidity …
  blocks completion." Before, the handler read the latest balance and
  checked only `balance − amount ≥ minimum`, and only when a minimum was
  configured. Five defects, each red first:
  - **No balance on file meant no check.** The transfer went through.
  - **No minimum meant no check.** `balance ≥ amount` was never tested.
  - **Transfers in flight were not counted.** Ten approved transfers of 60
    each all passed against a balance of 100.
  - **Two creates could spend the same cash.** The check and the insert
    were in different transactions.
  - **Nothing was checked after create.** Not on submitting a draft, not on
    resubmitting a returned transfer, not before the payment left.

  Now, in `internal/store/tr02_liquidity.go`:
  - The decision is made inside the transaction that puts the amount in
    flight: create (not a draft), submit for approval, and resubmit. It
    runs under a per-account advisory lock, so two transfers from one
    account are decided one after the other.
  - In flight means PENDING_APPROVAL, APPROVED, AUTHORIZED, SUBMITTED,
    LEDGER_POSTED and INTERCOMPANY_PAIRED. It also means COMPLETED after the
    as-of time of the latest balance, which cannot show it yet. DRAFT,
    REJECTED, CANCELLED and RETURNED reserve nothing.
  - It requires `available − in flight − amount ≥ 0` (412
    `insufficient_liquidity`), and then `≥` the entity's minimum for the
    currency, if one is set (412 `minimum_balance_breach`).
  - It refuses as uncertain (412 `liquidity_uncertain`) when no balance is on
    file or when the transfer is not in the source account's currency. There
    is no FX leg (A26), so nothing could pay it.
  - Execute checks again before sending to BNK-06, counting the transfer
    itself once. Once submitted, the money has moved and nothing is
    rechecked.
  - A retried create returns the original transfer before the check. The
    original already holds its reservation.
  - Migration 000016 indexes the two reads the check makes under the lock:
    latest balance, and transfers by source account and status.

  Deliberately conservative: a balance's as-of time is its statement's
  `statement_date` as BNK-03 accepted it, and a date-only statement may be
  dated at the start of its day (treasury-open-decisions T2). A transfer
  completed that day is then counted until a later-dated statement arrives,
  even when the statement already shows it. This can refuse a transfer for up
  to a day; it cannot overdraw. How fresh the balance must be is TR-03 (B18).

  Tests:
  - `internal/store/tr02_liquidity_test.go` (Postgres): no balance, wrong
    currency, cent boundaries, every status that reserves and every one that
    does not, the minimum, a retried create, resubmit, the execute recheck;
  - a deterministic race: two creates held at their INSERT by a SHARE table
    lock, exactly one accepted;
  - `internal/handler/tr02_liquidity_test.go`: execute refuses with no
    payment sent, and does not recheck after submission.

  Existing store tests now fund their source accounts.

  Mutation checks: 15 of 15 caught, including removing the lock.

  Existing data: transfers already in flight are counted from now on. One
  that was approved beyond the balance is refused at execute rather than
  sent.

- **B18. A transfer is refused on a stale balance (tracker TR-03,
  2026-12-16).** ZS-SVC-E-001 BNK-08: a stale source "may block treasury
  decisions by policy; never silently carry forward old bank balance as
  current". BNK-09: "uncertain liquidity … blocks completion". ZS-SVC-SPEC-001
  SVC-NEG-14: a "critical command never relies on stale projection as
  authority". Before, a transfer was decided on the latest balance however
  old it was; a statement from last month counted as today's cash.

  Now the liquidity check (B17) also refuses, with 412 `cash_source_stale`
  (§4's `CASH_SOURCE_STALE`), when the latest balance is older than
  `domain.BankBalanceStalenessThreshold`.
  - This is the threshold BNK-08 already uses for positions and effective
    cash, so there is one definition of stale.
  - Age is the database clock at the start of the transaction minus the
    statement's `statement_date`, never its arrival time.
  - The check runs on create (not a draft), submit, resubmit, and the
    recheck before BNK-06. Not after submission.
  - No override, no switch.

  Open, for Treasury/CFO/SRE (§16 "Cash position freshness/confidence
  thresholds"): `docs/architecture/treasury-open-decisions.md`.
  - The 24-hour value is an engineering default (T1). With daily
    statements it refuses transfers overnight and at weekends (T3).
  - What `statement_date` means for date-only formats (T2).
  - Other decisions to block (T4), an override (T5), intraday sources (T6),
    and future-dated statements (T7).

  Tests:
  - `internal/store/tr03_cash_source_stale_test.go` (Postgres): a minute
    either side of the threshold; only the latest balance counts; every step
    that commits cash refuses, a draft does not, and statuses are unchanged;
  - `internal/handler/tr03_cash_source_stale_test.go`: 412
    `cash_source_stale` on create and execute, no payment sent.

  The TR-02 fixtures now fund an hour ago instead of a day ago.

  Mutation checks: 5 of 5 caught, including measuring age from arrival
  rather than the statement date.

- **B19. Freshness follows the CTO's recommendation ZS-TR-CTO-001
  (TR-03 follow-up, 2026-12-17).** The directive answers
  `docs/architecture/treasury-open-decisions.md` T1 to T7 as
  recommendations; owner ratification is pending, so the interim 24-hour
  guard stays. Three gaps in B18 it names, each red first:
  - **Equality at expiry.** "Eligible only while as_of ≤ now < as_of + cap;
    equality at expiry blocks." B18 allowed a balance exactly 24 hours old;
    it is now stale. BNK-08's position staleness (`CashPositionStale`)
    still uses "older than"; a commitment is the stricter decision.
  - **A frozen clock.** "Use fresh database/authoritative time at final
    enforcement rather than an indefinitely frozen transaction-start
    timestamp." B18 used `now()`, the transaction start, although the check
    can wait on the account's lock. It now uses `clock_timestamp()`.
  - **A future-dated balance (T7, a P0 in the directive).** It counted as
    fresh, and stayed the latest balance. Now any balance dated after the
    clock refuses with `liquidity_uncertain` ("never authorize on a future
    observation"), and no older balance is used in its place ("block
    rather than silently falling back"). The BNK-03 quarantine (beyond 120
    seconds) and the audit of existing rows are BNK-03 work, not built.

  The rule is `domain.BalanceEligibleForCommitment(asOf, now)`.

  Tests:
  - `internal/domain/tr03_balance_eligibility_test.go`: one nanosecond
    either side of expiry and of now, and time zones;
  - `internal/store/tr03_cash_source_stale_test.go`: a balance 5 seconds, 1
    hour and 400 days ahead with a fresh older one on file; a create that
    waits on the lock while its balance expires.

  Mutation checks: 4 of 4 caught.

- **B20. A transfer completes on BNK-07 settlement, not on BNK-06
  submission (TR-05, 2026-12-17).** ZS-SVC-E-001 §2 invariant 18:
  "Payment initiation does not equal payment settlement". §8: Submitted is
  "execution is not final"; Settled is "authoritative rail/provider/bank
  evidence satisfies configured finality definition". Before, Execute
  marked a same-entity transfer COMPLETED, and emitted
  `treasury-transfer.settled`, as soon as BNK-06 reported SUBMITTED, and
  nothing read BNK-07.
  - **Consumer.** `internal/events/payment_status_consumer.go` reads
    payment-status-svc's `zoiko.payment-status.events`
    (`PAYMENT_STATUS_EVENTS_TOPIC`, group
    `PAYMENT_STATUS_CONSUMER_GROUP_ID`, default
    `treasury-svc-transfer-settlement`), canonical and legacy event types,
    through the inbox (exactly once per event). A payment is treasury's
    when its `SourceReference` is `treasury-transfer:<id>`, as
    `SubmitTreasuryPayment` sets it; any other payment (AP, AR, payroll) is
    ignored without a receipt. It acts on the payment's whole state, not
    the event type, so a repeated or late event cannot move a transfer
    backwards.
  - **Settled.** The evidence is recorded once on the transfer
    (`settled_at` = BNK-07's time, `settlement_payment_id`,
    `settlement_finality_source`; migration 000017). The transfer completes
    when its own steps are done: at once for same-entity, after
    INTERCOMPANY_PAIRED for cross-entity. Execute completes it if the
    settlement arrived first (`CompleteSettledTransfer`), including a
    settlement reported before Execute recorded SUBMITTED. Execute now
    answers SUBMITTED until then. A CHECK constraint refuses COMPLETED
    without `settled_at` (NOT VALID: transfers completed before TR-05 keep
    their history).
  - **Rejected, returned, cancelled.** A transfer the bank has (SUBMITTED,
    LEDGER_POSTED, INTERCOMPANY_PAIRED) becomes RETURNED with the bank's
    reason, so resolve applies; `treasury-transfer.returned` carries any
    settlement already recorded. A settled report after that is the earlier
    report arriving late and is ignored. RESUBMIT clears the returned
    payment's settlement, so it cannot complete the new one.
  - **Not acted on.** An open BNK-07 conflict decides nothing. Quarantined
    for repair and replay, with the transfer untouched:
    a payload tenant other than the event's, no payment id or transfer
    reference, settled with no time, an unknown transfer, a settlement on a
    DRAFT or PENDING_APPROVAL transfer, a refusal on one not recorded as
    sent, and a COMPLETED transfer reported returned
    (`ErrSettledTransferReversed`: no governed reversal exists, T10).
  - **Not changed here.** TR-02 still reserves a COMPLETED transfer until a
    balance dated after its `updated_at`. For cross-entity transfers that
    can be later than settlement, which reserves for longer than needed
    (the safe direction). Accounting at SUBMITTED and on return: A23, T8,
    T9. A24's reused attempt: TR-06.

  Tests:
  - `internal/store/tr05_settlement_test.go`, Postgres through the real
    consumer and inbox: completion on settlement only, once, with BNK-07's
    time; settlement mid-saga and before SUBMITTED; each refusal; a late
    settled after a return; an open conflict; each quarantine; another
    domain's payment; resubmission after a settled return; a pre-TR-05
    COMPLETED row; the constraint.
  - `internal/events/payment_status_consumer_test.go`: dispatch, duplicate
    delivery, and every guard.

  Mutation checks: 15 of 15 caught.

- **B21. A resubmitted transfer sends a new payment (TR-06, 2026-12-17).**
  Before, every attempt used the transfer id as BNK-06's idempotency key,
  authorization id and source reference, so a resubmission got the old
  attempt back and no payment was sent (A24). BNK-06 never moves an attempt
  out of SUBMITTED, so its unresolved-source-reference and live-subject
  indexes would also refuse a second attempt under the same identifiers.
  ZS-SVC-E-001 §2 invariant 16 forbids a new attempt while the original is
  unresolved; §8 Rejected: "owning domain may reauthorize/retry through new
  governed instruction".
  - **Generations.** RESUBMIT moves the transfer to the next
    `payment_generation` (migration 000018). Generation 1 keeps the
    transfer id as its key, so attempts made before TR-06 stay addressable;
    generation n > 1 is `<transfer_id>:<n>`, used as BNK-06's idempotency
    key and authorization id and as the source reference
    `treasury-transfer:<transfer_id>:<n>` that BNK-07 reports back. A retry
    of the same submission still gets the same attempt.
  - **Fingerprint.** BNK-06 checks `/transfers/{authorization id}/fingerprint`.
    The id is read as a payment key; a generation the transfer has moved
    past, or one not issued, answers 409 `payment_generation_superseded`
    and a malformed one 404.
  - **Waiting for the bank.** A return BNK-07 reported resolves the
    payment. One an operator recorded (`mark-returned`, `return_source`
    OPERATOR) does not: the resubmission is held (`prior_payment_open`)
    and Execute answers 409 `prior_payment_unresolved` until BNK-07 reports
    that payment rejected, returned or cancelled. A BNK-07 refusal that
    arrives before the resubmission confirms the operator's return instead.
    Returns recorded before TR-06 count as an operator's.
  - **Reports about other generations.** A refusal of a replaced payment
    is recorded as above or ignored. A settlement of a replaced payment, or
    of a payment returned by an operator, rejected or cancelled, means money
    may have moved twice: quarantined (`ErrReturnedPaymentSettled`), the
    transfer unchanged. A report about a generation not issued yet is
    quarantined.
  - The manual return's event now names its actor (it named the cross-entity
    authorizer) and both return events carry `return_source`.

  Tests: `internal/store/tr06_payment_generation_test.go` (Postgres, real
  consumer: both return sources, each kind of report, both down migrations
  refusing while their data exists), `internal/handler/tr06_payment_generation_test.go`,
  `internal/clients/tr06_payment_key_test.go`,
  `internal/domain/tr06_payment_key_test.go`, and the consumer's generation
  parsing. Mutation checks: 19 of 19 caught.

  Found and not fixed here (tracker XC-16): BNK-06 accepts the fingerprint
  only while the transfer is APPROVED, but a cross-entity transfer executes
  from AUTHORIZED, so BNK-06 refuses every cross-entity payment.

- **B22. The amount is checked against its currency when the payment
  leaves, and BNK-06's refusal is a refusal (TR-07, 2026-12-17).**
  - **Execute recheck.** Create and amend refuse an amount with more
    decimals than its currency's minor units (318e8f6e). A transfer created
    before that, or one whose currency's minor units changed since, reached
    BNK-06, which refuses it. Execute now checks first: 412
    `amount_exceeds_currency_precision` (the fix is to cancel and create a
    new transfer), and 503 `currency_registry_unavailable` when the registry
    cannot answer or is not configured. Nothing is sent in either case.
  - **Refusal mapping.** Any non-2xx from BNK-06 was reported as 503
    `dependency_unavailable`, so a caller kept retrying a payment BNK-06
    would never take. A 4xx from the prepare call, other than 408 and 429,
    is now 422 `payment_refused` with BNK-06's error code. 5xx, 408, 429,
    network failures and any failure of the submit call stay 503: a 4xx
    there can be a concurrent retry's race, and a retry of Execute gets that
    attempt back.
  - **Not changed (XC-17).** An amount of 10^14 or more fits here and not in
    BNK-06; it is now refused as `payment_refused` instead of looking like an
    outage. Aligning the columns, ideally on the canonical NUMERIC(38,12),
    is a platform data-model decision.

  Tests: `internal/handler/tr07_currency_precision_test.go` (USD, JPY, BHD,
  trailing zeros, registry down or absent, refusal versus outage) and
  `internal/clients/tr07_adapter_refusal_test.go` (each status class, the
  prepare and submit calls). Mutation checks: 7 of 7 caught.

- **B23. An account becomes ACTIVE when its ownership is verified (TR-11,
  2026-12-17).**
  - **Create.** `RegisterBankAccount` creates the account
    PENDING_VERIFICATION. The request still has no status field, so DRAFT is
    not reachable through the API: the spec names no command that moves an
    account out of DRAFT, and verification treats DRAFT like
    PENDING_VERIFICATION if one is ever written.
  - **Verify.** `VerifyBankAccountOwnership` (another principal than the
    creator, as before) moves a DRAFT or PENDING_VERIFICATION account to
    ACTIVE in the same transaction as the evidence, writes a history row
    (so `as-of` shows when it became usable) and adds
    `previous_account_status` to `bank_account.ownership_verified`.
    Re-verifying an ACTIVE or SUSPENDED account records new evidence and
    leaves the status alone: verification never undoes a suspension. A
    CLOSED account cannot be verified (409).
  - **Database.** Migration 000019 refuses an INSERT as ACTIVE, and an
    UPDATE from DRAFT or PENDING_VERIFICATION to ACTIVE, unless the account
    has current (not superseded) ownership evidence. SUSPENDED to ACTIVE
    (`ReactivateBankAccount`) is not gated: the account was verified when it
    first became ACTIVE.
  - **Existing accounts.** ACTIVE accounts created before TR-11 without
    evidence stay ACTIVE. BNK-09 and the payment adapters still refuse them
    until they are verified, as before; the BNK-01 control population still
    reports them as unverified.
  - **Effect on readers.** Cash positions and the liquidity forecast's
    starting balance count ACTIVE accounts only, so a new account appears
    in them once verified: the spec's "no inferred account ownership".
    payment-initiation-adapter and payroll already required ACTIVE and
    verified.
    financial-close-svc's bank-reconciliation requirement leaves out DRAFT
    and PENDING_VERIFICATION accounts as not operational, so a new account
    must be reconciled for close once it is verified. An account that holds
    money before anyone verifies it is out of that check: verify it, or the
    close owner decides otherwise.
  - **Rollout.** A caller that created an account and used it at once must
    now verify it first (a different principal). The verify call itself is
    unchanged. The tenant-isolation and handler end-to-end tests list
    migration 000019.
  - The evidence supersede UPDATE now also filters on `tenant_id`.

  Tests: `internal/store/tr11_account_activation_test.go` (Postgres:
  activation, event, history as-of, re-verification, SUSPENDED and CLOSED,
  the database refusing a direct ACTIVE insert, an unverified update and an
  account holding only superseded evidence) and the handler create test.
  Store fixtures that need an ACTIVE account now verify it. Mutation
  checks: 9 of 9 caught.

- **B24. The verifier of an account's ownership is independent of its
  creator, every time (TR-12, 2026-12-17).** BNK-01 SoD: "Creator cannot
  approve own high-risk ownership change where maker-checker applies".
  - **No recorded creator.** An account registered before migration 000003
    has an empty creator, so no verifier can be shown to be independent of
    it. Verifying it is refused: 409 `account_creator_unknown`. Its evidence
    from before TR-12 stays; FIN-CTRL-044's `bank-account-ownership`
    population now reports such a verified account as `CREATOR_UNKNOWN`, so
    a reviewer sees it. The remedy is the one BNK-01 already uses for entity
    ownership: close the account and register it again.
  - **Creator.** The creator cannot verify, first time or later; the
    comparison ignores surrounding whitespace on both sides, as the
    population's `SELF_VERIFIED` test already did. The store repeats the
    checks on the locked account row, so a direct store caller is held to
    them too.
  - **Database.** Migration 000020 refuses an evidence row whose verifier is
    the creator, is blank, or whose account has no creator or is in another
    tenant. It also makes `created_by_principal_id` immutable: migration
    000006's comment said 000003 did, but 000003's trigger never checked it,
    so a raw UPDATE could have blanked the creator to pass the rule above.
  - **Re-verification stays one step.** Replacing the standing evidence is
    the same independent check as the first verification: the account, its
    entity and its identifier do not change (entity ownership is immutable,
    the identifier changes only by rotation), and the evidence is versioned
    with its verifier. A second approval for evidence replacement would be a
    new two-step command the spec does not list; if policy wants it, it is a
    product decision, not a gap in this rule.

  Tests: `internal/store/tr12_verifier_independence_test.go` (Postgres: the
  creator with and without whitespace, refusal leaving no evidence and the
  status unchanged, re-verification, a pending and an active account with no
  creator, the database refusing each dependent verifier and a creator
  change), the control-population test (`CREATOR_UNKNOWN`, first match
  ordering) and `internal/handler/tr12_verifier_independence_test.go`.
  Store fixtures now name a creator. Mutation checks: 15 of 15 caught.

- **B25. The masked account number is masked, with or without tokenization
  (TR-13, 2026-12-17).** BNK-01: "sensitive values are never exposed in
  ordinary list/log/search APIs"; negative path "Sensitive account number
  returned in list API".
  - **The form.** One or more `*` followed by at most 4 characters, the
    shape `MaskAccountNumber` produces (`domain.IsMaskedAccountNumber`).
    Other mask characters (`XXXX1234`), separators (`****-1234`) or a fifth
    visible character are refused: any of them could carry a real number,
    and one form keeps every reader's display the same. Surrounding spaces
    are trimmed. Empty stays allowed (the field was always optional and
    exposes nothing).
  - **Untokenized create and rotate.** `masked_account_number` /
    `new_masked_account_number` in another form is 400
    `account_number_not_masked`. A caller may send the real number
    (`account_number` / `new_account_number`) instead: it is masked here
    and dropped, never stored, as tokenization would. The tokenized path is
    unchanged.
  - **Database.** Migration 000021 refuses a masked number in another form
    on insert or when the value changes. A row written before is not
    checked, so its other commands (suspend, amend, close) keep working.
  - **Stored before TR-13.** Every read masks a value not in the masked
    form: account reads, the list, `masked`, `as-of`, cash-position lines
    (they use the list). History rows written from now on, which snapshot the
    account as read, hold the masked value. Values already in the database
    (the account row, earlier history rows) are not rewritten: history is
    append-only evidence. Whether to purge any real numbers found there is a
    records decision for the data owner; this service no longer returns them.
    No event payload carries the masked number.

  Tests: `internal/domain/tr13_masked_account_number_test.go` (the form,
  characters not bytes, display of stored values),
  `internal/handler/tr13_masked_account_number_test.go` (create and rotate:
  masked, trimmed, empty, real number in either field, other mask forms),
  `internal/store/tr13_masked_account_number_test.go` (Postgres: the
  database refusing each form on create and rotation; a legacy real number
  masked by get, list, as-of and suspend, its unrelated commands and
  unchanged rewrites allowed, the new history row masked). The not-enforced
  tokenization end-to-end test now expects the masked form. Mutation checks:
  17 of 17 caught.

- **B26. Reading a real account number needs a purpose, step-up or JIT, and
  is recorded (TR-14, 2026-12-17).** BNK-01: permission
  "bank.account.sensitive.read"; SoD "sensitive identifier access requires
  purpose + step-up/JIT policy"; NFR "sensitive-data retrieval low volume and
  separately monitored".
  - **Permission.** `GET /accounts/{id}/account-number` asks for
    `BANK_ACCOUNT_SENSITIVE_READ` (access-control migration 000073, HIGH)
    instead of TOKEN_DETOKENIZE. key-management-svc still requires
    TOKEN_DETOKENIZE of the same principal to detokenize, so a reader holds
    both: one says who may read BNK-01 account numbers, the other who may use
    the vault.
  - **Purpose.** `X-Purpose-Context` is required (400 `purpose_required`,
    at most 500 characters, trimmed). The platform envelope already calls it
    "required for governed sensitive access"; it went unchecked on reads.
  - **Step-up and JIT.** The decision goes to authorization-svc's
    `/v1/authorize`, never from the 5-second decision cache, with
    `step_up_required`, the purpose, the account as the resource, the
    gateway's `X-Authn-Age-Seconds` and `X-Assurance-Level`, and an approved
    just-in-time session from `X-Privileged-Session-Id`. authorization-svc
    applies its step-up policy (default: a login older than 300 seconds, or
    of unknown age, steps up). `STEP_UP` is 403 `step_up_required` with the
    reason codes and decision id; any other non-grant is 403; an
    unreachable authorization-svc, or an authorization client that cannot
    make this decision, is 503. `X-Privileged-Session-Id` is a header this
    service defines; no platform convention for forwarding a JIT session
    existed.
  - **Evidence.** After the vault answers and before the response, a
    `bank_account.sensitive_read` event records the reader, purpose,
    decision id, session and correlation id, never the number (schema
    `contracts/events/treasury.bank-account.sensitive-read.schema.json`).
    If it cannot be written, nothing is returned (503). Refusals are
    recorded by authorization-svc's decision log, not here.
  - **Rollout.** Grant `BANK_ACCOUNT_SENSITIVE_READ` to whoever reads
    treasury account numbers (they already hold TOKEN_DETOKENIZE); callers
    send `X-Purpose-Context`; the gateway's authentication-age headers must
    reach this service for step-up to pass. The demo RBAC seed's
    BANK_DETAIL_READER role does not have the new action.

  Tests: `internal/handler/tr14_sensitive_read_test.go` (the decision's
  context, the evidence, each refusal revealing nothing and recording
  nothing, an authorization client without the sensitive-read decision),
  `internal/authz/tr14_sensitive_read_test.go` (request body and headers,
  no caching, step-up, failing closed), the tokenization end-to-end test
  (real store: one evidence event with the purpose and without the number),
  and access-control's registered-actions test. Mutation checks: 16 of 16
  caught.
- **B27. A transfer's value date and purpose are bound into its approval, and
  it moves money in one currency (TR-15, 2026-12-17).** BNK-09 required
  inputs: "source account; destination account; amount; currency; value
  date; purpose; requested FX/rate basis; transfer type". §2 invariant 21:
  "Treasury transfer authorization binds exact
  source/destination/amount/currency/value-date/purpose and is invalidated
  by protected-field change". BNK-06 "cannot mutate
  payer/payee/amount/currency/date/purpose".
  - **Inputs.** Create (drafts included) and amend require `value_date`
    (YYYY-MM-DD, today or later in UTC) and `purpose` (trimmed, 1 to 500
    characters). Refusals are 400: `invalid_value_date`,
    `value_date_passed`, `purpose_required`. There is no upper bound on the
    date: cut-off and holiday calendars are launch configuration (T13), and
    the bank or provider refuses a date it cannot execute.
  - **Storage.** Migration 000022: `value_date DATE` and `purpose TEXT`
    (at most 500 characters, a database check). Transfers created before
    keep NULL and '' and execute on submission, as before. The down
    migration refuses while any transfer has either.
  - **Binding.** New transfers carry a v3 protected-field hash over amount,
    currency, accounts, value date and purpose (purpose last: it is the only
    field that can contain the separator). A hash written before TR-15
    verifies only while the row still has no value date and no purpose. The
    BNK-06 fingerprint adds both; a transfer without them keeps its earlier
    fingerprint, so a payment prepared just before the deploy still
    verifies just after it. The created event carries both (schema updated).
  - **Approve and execute.** Approve refuses a passed value date (409
    `value_date_passed`). Execute re-checks the protected-field hash (409
    `protected_fields_changed`; amend is DRAFT-only, so only a write that
    bypassed the service can trip it), refuses a passed value date, and asks
    BNK-06 to execute on the value date (today for an older transfer). A
    passed date is never moved forward: the approval was for that date. The
    maker cancels and raises a new transfer; this includes a RETURNED
    transfer resubmitted after its date.
  - **BNK-06.** The fingerprint read returns `value_date` and `purpose`, and
    payment-initiation-adapter-svc binds the attempt's execution date to the
    value date (its B14), so a payment on another date is refused. Either
    service can be deployed first: without the other's change the date is
    simply not bound.
  - **One currency.** Create, amend and execute require the transfer's
    currency to equal both accounts' currency, exactly (422
    `cross_currency_not_supported`). Before, B17's liquidity check refused a
    transfer not in the source account's currency (as uncertain liquidity),
    but not a target in another currency or a draft. Cross-currency needs a
    requested rate basis and an FX quote (T13).
  - **A future value date.** Execute submits to BNK-06 at once, with the
    future execution date; the amount stays reserved (B17) until then.
    Whether a provider accepts a forward-dated payment is BNK-06's provider
    capability (T13).
  - **Rollout.** Callers (no frontend or other service creates treasury
    transfers today) send `value_date` and `purpose`.

  Tests: `internal/domain/tr15_transfer_subject_test.go` (dates, UTC day,
  purpose limits in characters, the fingerprint),
  `internal/store/tr15_subject_hash_test.go` (v3 hash; older hashes verify
  only without a date or purpose), `internal/store/tr15_transfer_subject_test.go`
  (integration: storage, the event, amend, tampering, a passed date at
  approve, an older transfer, the database length check),
  `internal/handler/tr15_transfer_subject_test.go` (each refusal, normalised
  values, currency on create, amend and execute, the execution date, the
  fingerprint response), `internal/clients/tr15_execution_date_test.go`, and
  payment-initiation-adapter-svc's `clients/subject_clients_test.go`.
  Mutation checks: 34 of 34 caught.
- **B28. Transfer events name their legal entity, correlation and actor, and
  cover the accounting steps (TR-16, 2026-12-18).** BNK-09 evidence:
  "approvals, ... payment attempt/status refs, accounting/intercompany
  events". The platform event envelope requires the legal entity for
  entity-bound facts and an end-to-end correlation id, and Doc 03 §19 an
  "actor ID or system principal".
  - **Legal entity.** Each transfer event's envelope carries the legal
    entity of the source account, the entity that pays. BNK-01 never changes
    an account's entity in place, so it is read in the event's transaction.
    If it cannot be read, the step fails and nothing is recorded. The target
    entity of a cross-entity transfer is in the intercompany pairing, not in
    the envelope.
  - **Correlation.** Every event carries the transfer's own correlation id
    (the one it was created with), so one transfer can be followed from
    creation to settlement. A transfer stored without one is traced by its
    id. Before, only `created` had one, and `submitted` used the payment
    attempt id; that id stays in `submitted`'s data.
  - **Actor.** Submitted, ledger-posted and intercompany-paired are recorded
    with the principal who executed the transfer (before, `submitted` had
    no actor). Cancellation payloads name the principal who cancelled; a
    resolution cancel named the maker.
  - **New events.** `treasury-transfer.ledger-posted` (journal id, amount,
    currency) and `treasury-transfer.intercompany-paired` (entry id,
    journal id), each in the transaction that records the step. Schemas
    published for both, and for `rejected`, which was emitted without one.
  - **Not done.** The journal's fiscal period is still the calendar month
    (TR-16b: resolve it from accounting-period-svc). Approver and authorizer
    may still be the same person (B9; decision T14).

  Tests: `internal/store/tr16_transfer_events_test.go` (integration: the
  cross-entity lifecycle's six events with entity, correlation and actor;
  reject, cancel, return and resolution-cancel actors; a transfer without a
  correlation id), `internal/handler/tr16_transfer_events_test.go` (each
  step recorded with the executor). Mutation checks: 12 of 12 caught.
- **B29. FX exposure counts bank balances and records its source population
  (TR-17, 2026-12-18).** BNK-10 required inputs: "foreign-currency bank
  balances; AR/AP/open financial items; ..."; evidence: "Source population
  hashes"; failure: "Missing/stale material source or rate reduces
  confidence/blocks publication".
  - **Bank balances.** The latest balance of every ACTIVE account of the
    entity held in the exposure currency is added to a `CURRENT` /
    `BANK_BALANCE` bucket (cash held now, not a flow). Suspended, closed and
    other-currency accounts are not counted. The balances counted are
    returned as `bank_balances` (account, balance record, amount, as-of).
  - **Stale or missing balance.** An ACTIVE account with no balance, or a
    balance older than the bank-balance staleness threshold (24h, as for a
    cash position), sets `source_is_stale`; a snapshot calculated from it
    has `has_stale_component` and cannot be published as current. If the
    accounts or balances cannot be read, the exposure is 503, never
    composed without them.
  - **Source population hash.** `"v1:"` + sha256 over one canonical line per
    item (each flow: direction, category, UTC due time, exact amount; each
    balance: account, balance record, UTC as-of, exact amount; each account
    with no balance), lines sorted. The same sources give the same hash
    whatever order they were returned in, and `10` and `10.0000` hash the
    same. The hash, item count and balances are stored on the snapshot
    (migration 000023), are immutable (trigger), appear in the lineage and
    in `fx-exposure.calculated`. Snapshots from before keep `''` / `0` /
    `[]`; the down migration refuses while any snapshot has a hash.
  - **Fixed order.** Buckets are sorted `CURRENT, 0-30D, 31-90D, 91-180D,
    181-365D, 365D+`, then by category, so the same figures store the same
    JSON. Balances are listed by account id.
  - **No cross-entity netting (BNK-10 negative path "Cross-entity exposure
    netted without policy").** No netting policy is approved, so a snapshot
    covers one legal entity. A caller cannot widen it (an extra
    `netting_scope` or entity list in the request is ignored), and only that
    entity's flows and balances are read. Migration 000024 adds a CHECK that
    a snapshot's `netting_scope` is `SINGLE_ENTITY:<its legal_entity_id>`
    (the id compared as a UUID, so an upper-case id matches), so no write
    path can store a wider scope. The scope was already immutable
    (migration 000009). Approving cross-entity netting means replacing this
    constraint along with the policy.
  - **Not done (TR-17b).** Intercompany and loan positions, FIN forecasts,
    functional currency resolved per entity, monetary/non-monetary
    classification, forward rates, configurable buckets.

  Tests: `internal/domain/tr17_fx_population_test.go` (hash independent of
  order, amount rendering and time zone; every field, a removed, duplicate
  or missing item changes it; bucket order), `internal/handler/tr17_fx_population_test.go`
  (only ACTIVE accounts in the currency, totals, order, 20 reads the same,
  missing and stale balances, 503 on unreadable balances, snapshot and
  lineage), `internal/store/tr17_fx_population_test.go` (integration:
  round-trip, immutability trigger, calculated event, defaults, netting
  scope refused unless the snapshot's own entity, upper-case id accepted);
  `TestTR17_CrossEntityExposureIsNeverNetted` (handler). Mutation checks:
  29 of 29 caught.
- **B30. Bank-account commands name the version they were decided on (TR-18,
  2026-12-18).** ZS-SVC-E-001 §4: "Mutable aggregates use
  expected-version/ETag semantics." Before, two operators could both act on
  the account as they last saw it (one suspends, the other amends or closes)
  and the second silently applied on top of the first; the only guard was
  the status condition in each UPDATE.
  - **Version.** `bank_accounts.row_version` (migration 000025) is 1 for
    every account and one more on every UPDATE. A trigger sets it, so no
    write can choose or keep it. Reads return it as `row_version`, and
    `GET /accounts/{id}` as the ETag `"v<N>"` (the platform format).
  - **Commands.** verify-ownership, amend-metadata, change-operational-use,
    suspend, reactivate, close and rotate-token require the version as
    `If-Match` or the body's `expected_version` (the platform rule in
    `docs/architecture/03-microservices.md`):
    - neither: 428 `precondition_required`;
    - malformed, a wildcard, a list or below 1: 400 `invalid_if_match`;
    - both, disagreeing: 400 `if_match_mismatch`;
    - not current: 412 `stale_version`, with the current version as the
      ETag; nothing is written (no status change, history row, evidence or
      event).

    A stale version is reported before a status the command cannot apply to
    (412 before 409). Success returns the new version as the ETag; verify,
    which returns evidence, also returns it as `account_row_version`.
  - **Atomic.** The handler checks what it read, and the store checks again
    in the UPDATE that applies the command (`row_version = $expected`), so a
    change between the read and the write is refused too. Of concurrent
    commands on one version, exactly one applies.
  - **Re-verification** of an already ACTIVE account is a new version of the
    account (its ownership state changed), so a command decided before it is
    stale.
  - **Internal calls.** In the store params, `ExpectedVersion` 0 means an
    unconditional call. Nothing in the service makes one today, and the API
    never passes 0.
  - **Bypass removed.** `UpdateBankAccountStatus` wrote any status to any
    account with no lifecycle check, history, event or version. It had no
    caller. Removed from the store and its interface (Definition of Done: "no
    generic API bypasses protected account ... commands").
  - **Malformed bodies.** suspend and close ignored a body they could not
    parse; with the version in the body that would have read as "no
    version", so a malformed body is now 400 `invalid_json`. An empty body is
    still allowed (send If-Match).
  - **Event schema.** `bank-account.operational-use-changed` was emitted
    with no published schema; added.
  - **Callers.** No service or frontend calls these commands today (other
    services only read accounts), so requiring the version breaks no caller.
    A future caller reads the account, then sends its ETag.
  - **Not done (TR-18b).** The §4 stable problem types
    (`BANK_ACCOUNT_UNVERIFIED`, `CASH_SOURCE_STALE`,
    `TREASURY_AUTH_INVALIDATED`, ...): the service still returns its own
    snake_case `error` codes in `{"error","message"}`. Done in B52 (TR-18b1).

  Tests: `internal/store/tr18_account_version_test.go` (integration: every
  command bumps the version; a stale version changes nothing; stale before
  invalid; 8 concurrent commands on one version, exactly 1 applies; the
  trigger sets the version; version 0 unconditional; reactivate),
  `internal/handler/tr18_account_version_test.go` (428, the accepted forms,
  412 with the ETag, each 400, the lost update, stale before 409, the
  store's refusal, the version handed to the store, verify's version).
  Mutation checks: 24 of 24 caught.
- **B31. The event-driven cash recompute is one transaction and keeps the
  restricted amount (TR-19, 2026-12-18).** On every accepted bank statement,
  `RecalculateAndPublishCashPosition` recomputes the entity's cash position.
  - **Before:** it read the latest snapshot, refreshed (inserting the new one
    and superseding the prior) and published, in three transactions. A
    failed publish left the published position superseded by an unpublished
    one. Two statements for one entity could both act on the same prior.
  - **Restricted cash.** It also wrote `restricted_amount` 0, so an
    operator's published position restricting 500 was replaced, on the next
    statement, by one counting those 500 as available: the BNK-08 negative
    path "Restricted cash counted as freely available". The recompute now
    carries forward the restricted amount of the snapshot it supersedes
    (the operator's last figure; 0 only when there is none, as A14) and
    recomputes available cash from it. Carrying it forward can only
    understate available cash, never overstate it; where the figure comes
    from is still A14's open decision. *Superseded (TR-09, B37):* nothing is
    carried forward any more; every snapshot deducts the governed
    restrictions in force.
  - **Now:** `Store.RecalculateCashPosition` does it all in one transaction,
    under an advisory lock per tenant, entity and currency: lock the current
    snapshot, carry its restricted amount, insert, supersede it, and publish
    unless a component is stale or missing. A failure at any step records
    nothing. Concurrent recomputes for one entity run in turn, each
    superseding the one before.
  - **Current, not newest.** `created_at` is the transaction's start time,
    so a recompute that waited for the lock can be older than the one it
    follows. The prior is therefore the newest snapshot *not superseded*,
    and `GetLatestCashPosition` / `GetLatestFXExposure` (GET
    `/cash-position`, `/fx/exposure-snapshot`) now put snapshots not yet
    superseded first: they could return a superseded snapshot. Found by the
    concurrency test. The as-of reads are unchanged.
  - The handler comment said a stale recompute left the prior PUBLISHED
    snapshot served; it was superseded, and the stale one (flagged) is what
    is served. The comment now says so.

  Tests: `internal/store/tr19_cash_recalculation_test.go` (integration:
  restricted carried and available recomputed, first recompute, stale not
  published, an injected publish failure records nothing, 6 concurrent
  recomputes leave one current snapshot, scope, the latest read, the prior
  is the current snapshot), `internal/handler/tr19_cash_recalculation_test.go`.
  Mutation checks: 12 of 12 caught.
- **B32. The liquidity forecast says when its starting cash is stale or
  partial (TR-19b, 2026-12-18).** Every horizon of GET `/forecasts` starts
  from the current bank balance.
  - **Before:** `GetForecasts` summed whatever balances it found. An ACTIVE
    account with no balance was left out with nothing to say so, and a
    balance of any age was used as current. That is the BNK-08 negative
    path "Cash position displays stale balance as current", and the rule
    that the view "cannot hide stale/partial sources". A11 fixed this for
    the cash position and effective cash, not for forecasts.
  - **Now:** it uses the same bank-balance composition as those views
    (`composeBankBalances`): ACTIVE accounts of the entity in the currency,
    one batched read that fails closed (503), a missing balance marks the
    figure partial, and a balance older than
    `BankBalanceStalenessThreshold` (24h) marks it stale. The response adds
    `components` (`current_bank_balance`, as of the oldest balance used,
    with its threshold and verdict; `expected_cash_flows`, a live read, as
    of now and never stale) and `has_stale_component`, as effective cash
    does.
  - **Flagged, not refused.** A stale balance is real data that is old; the
    figure is shown and labelled, as on effective cash. A forecast has no
    publish step to block. Whether a stale forecast should block a treasury
    decision is policy ("may block treasury decisions by policy"), not
    decided here.
  - **Edge cases.** An entity with no ACTIVE account in the currency has a
    true zero, not flagged; its bank-balance as-of is the zero time, as on
    effective cash. Suspended, pending, other-currency and other-entity
    accounts count neither in the sum nor as missing. A stored amount that
    is not a decimal is refused (500). The response only adds fields.
  - **Closed by TR-19c (B33).** GET `/positions` left out an account with
    no balance and gave no stale verdict.

  Tests: `internal/handler/tr19b_forecast_freshness_test.go` (fresh, the
  oldest as-of, a missing balance, no balance at all, both sides of 24h, one
  stale among fresh, only ACTIVE accounts of the entity and currency, the
  horizons start from the balances present, the live cash-flow component,
  no accounts, read and list failures, a corrupt amount).
  Mutation checks: 13 of 13 caught.
- **B33. The per-account cash list names stale and missing balances
  (TR-19c, 2026-12-18).** GET `/positions` lists each account's latest
  balance for a legal entity (all currencies).
  - **Before:** an ACTIVE account with no balance was simply absent, so the
    list (and any total a caller made from it) looked complete when it was
    not. A balance of any age showed only its own as-of time, with no
    verdict. BNK-08: the view "cannot hide stale/partial sources", and a
    dashboard shows "stale/partial accounts". An entity with no rows got
    `null`, not `[]`.
  - **Now:** every row has `balance_status` (`CURRENT`, `STALE` or
    `MISSING`), `is_stale` (true for STALE and MISSING, the meaning
    `components[].is_stale` has elsewhere) and
    `staleness_threshold_seconds`. An ACTIVE account with no balance is
    listed as `MISSING`, with `ledger_balance`, `available_balance` and
    `as_of_timestamp` null, never 0. A balance older than
    `BankBalanceStalenessThreshold` (24h) is `STALE` and still shown. No
    rows is `[]`.
  - **One rule.** `domain.BankBalanceStale` is the age rule for one
    balance; `CashPositionStale` (cash position, effective cash, forecasts)
    now uses it too, so the views cannot drift apart. *Corrected in B34:*
    as first committed it called a balance exactly at 24h, or dated in the
    future, current. That contradicted the CTO directive and B19; it is now
    the directive's rule, and a future-dated row is `UNCERTAIN`.
  - **Which accounts.** Only an ACTIVE account is expected to report a
    balance, so only it can be `MISSING`. A draft, pending, suspended or
    closed account without a balance is not listed, as before; one with a
    balance is listed with its verdict (a closed account's last balance is
    usually `STALE`).
  - **Compatibility.** Fields are only added, and the list stays a bare
    array. `as_of_timestamp` is null on a MISSING row only. The one known
    consumer, the frontend's `listCashPositions`
    (`zoiko-suite-frontend-platform/lib/api/finance.ts`), sums
    `available_balance` across rows; a null adds as 0 there, so its total
    is unchanged, but it should now say the total is partial when a row is
    MISSING or STALE. Its comment ("accounts with no recorded balance are
    omitted") is out of date.

  Tests: `internal/domain/tr19c_position_freshness_test.go` (the age rule
  at, and a nanosecond past, the threshold; zero and future as-of; the
  verdict for every account status), `internal/handler/tr19c_positions_freshness_test.go`
  (fresh, both sides of 24h, a missing ACTIVE account with null amounts,
  non-ACTIVE accounts, another entity, `[]`, both store failures).
  Mutation checks: 13 of 13 caught. Verified end to end in Docker: the real
  image against freshly migrated Postgres as `zoiko_app` (RLS), with fresh,
  stale, missing, suspended, closed and other-tenant accounts.
- **B34. Every treasury view uses the CTO directive's freshness rule
  (TR-19d, 2026-12-18).** ZS-TR-CTO-001 (owner ratification pending) says a
  balance is eligible "only while as_of ≤ now < as_of + cap; equality at
  expiry blocks" (T1), and "never authorize on a future observation"; a
  balance dated in the future is "pending validation, not fresh/eligible"
  (T7). B19 built that rule for transfers
  (`domain.BalanceEligibleForCommitment`), but the read views kept their
  own: `CashPositionStale`, TR-17's `fxBalancesStale` and TR-19c's
  `BankBalanceStale` called a balance current at exactly 24h, and current
  when dated in the future. `CashPositionStale` also judged only the
  oldest balance, and a future-dated balance is never the oldest.
  - **Effect before:** a cash position, effective cash, forecast or FX
    exposure that included a future-dated balance was shown as current,
    and a cash position or FX exposure built from it could be published as
    authoritative. Transfers were refused on the same balance (B19), so
    the views and the commitment disagreed.
  - **Now:** `BankBalanceStale` is `BalanceEligibleForCommitment(...) !=
    nil`, the single rule. `CashPositionStale` judges every balance, and
    `fxBalancesStale` uses the same rule. The per-account list labels a
    future-dated balance `UNCERTAIN` (still shown, `is_stale` true).
  - **Not done here (BNK-03).** The 120-second ingestion quarantine, the
    alert, and the audit of existing future-dated records are BNK-03 work
    (T7), still open.

  Tests: `internal/domain/tr19c_position_freshness_test.go` (a nanosecond
  either side of the cap, exactly at it, a nanosecond and an hour in the
  future, every balance judged), the future-dated cases in
  `tr19c_positions_freshness_test.go`, `tr19b_forecast_freshness_test.go`
  and `tr17_fx_population_test.go` (an FX snapshot from a future-dated
  balance is stale, so it cannot be published). Mutation checks: 5 of 5
  caught.
- **B35. The transfer fingerprint answer says whether the transfer is
  cross-entity (tracker XC-16, 2026-12-18).** payment-initiation-adapter-svc
  (BNK-06) verifies a treasury payment by calling GET
  `/v1/treasury/transfers/{id}/fingerprint` while it is being submitted. It
  accepted APPROVED only, but a cross-entity transfer is sent from
  AUTHORIZED, and the fingerprint covers the status: every cross-entity
  payment was refused there. The answer now carries `is_cross_entity`
  (always present, false included), the transfer's own classification read
  in the same request, and BNK-06 accepts AUTHORIZED for a cross-entity
  transfer and APPROVED for a same-entity one (its B15). Deploy treasury
  first: BNK-06 refuses an answer without the flag (503).
  Treasury's tests stub BNK-06 (`mockTransferClients` accepts anything),
  which is how this went unseen. `internal/handler/xc16_bnk06_callback_test.go`
  replaces the stub with the real round trip: during execute, it calls
  this service's own fingerprint endpoint and applies BNK-06's rule, for a
  cross-entity transfer after authorization and a same-entity one.
- **B36. A cross-entity transfer's accounting waits for settlement (T8
  containment, tracker TR-05a, migration `000026`, 2026-12-19).** CTO
  directive ZS-FIN-CTO-002 T8: "Adopt settlement-triggered accounting by
  default, not submission-triggered cash recognition. Treat provider
  SUBMITTED/ACCEPTED as instruction evidence, not execution", and P0:
  "disable unsafe automatic posting/retry paths until corrected ... Do not
  mass-reverse or replay historical money." Before, Execute posted the GL
  journal and paired intercompany as soon as BNK-06 reported SUBMITTED.
  1. **Execute.** After submission a cross-entity transfer is answered as it
     is (200, SUBMITTED) until payment-status-svc (BNK-07) has reported the
     payment settled, like a same-entity transfer. The Execute after the
     settlement posts the journal, pairs intercompany and completes. A
     transfer posted at submission before this change (LEDGER_POSTED, not
     settled) is not paired until its settlement either.
     `GET /transfers/{id}/available-actions` and `/execution` say
     `awaiting_settlement`; `/execution` also gives `settled_at` and
     `accounting_basis`.
  2. **Store and database.** `MarkTransferLedgerPosted` and
     `MarkTransferIntercompanyPaired` refuse without settlement evidence (409
     `transfer_awaiting_settlement`), and posting is cross-entity only. A
     NOT VALID CHECK refuses LEDGER_POSTED or INTERCOMPANY_PAIRED without
     `settled_at` on every write from now on; rows written before keep their
     history, and their next write must record the settlement or return them.
  3. **Accounting basis (the inventory).** `accounting_basis` is SETTLEMENT
     for a journal recorded from now on. Rows posted before are not
     rewritten (COMPLETED rows cannot change): a journal with no recorded
     basis was posted at submission and is reported as SUBMISSION. Listing
     them for the reconciliation the directive asks for:
     `SELECT tenant_id, transfer_id, status, source_journal_id,
     intercompany_entry_id, settled_at FROM treasury_transfers WHERE
     source_journal_id <> '' AND accounting_basis IS NULL` (indexed). Nothing
     is reversed or reposted automatically.
  4. **Resubmission keeps the journal.** RESUBMIT cleared the journal and
     intercompany ids. They are now kept: they are what a return correction
     (T9) must reverse, and general-ledger-svc (deduped on the transfer id)
     and intercompany-accounting-svc (on the journal) answer the same ones
     when the resubmission settles, so the journal keeps the basis it was
     first posted on. A transfer resubmitted before this change lost its ids;
     its next posting gets the earlier journal back from general-ledger-svc
     and is labelled SETTLEMENT, so the inventory also needs the outbox's
     earlier `ledger-posted` events for such transfers (payment generation
     above 1).
  5. **Event.** `treasury-transfer.ledger-posted` schema 1.1.0 adds
     `accounting_basis`, `settled_at`, `settlement_payment_id` and
     `settlement_finality_source`.
  6. **Period.** The journal's `fiscal_period` is the calendar month of the
     settlement, not of the Execute request: a transfer settled on 30
     November and posted on 2 December belongs to November. Still a calendar
     month, not the entity's accounting period (TR-16b).
  Decisions a reviewer may reverse:
  - BNK-07's SETTLED is taken as the settlement of the paying leg: it rests
    on the payer account's statement line or a manual confirmation. The
    journal treasury posts is the paying entity's (cash out against the
    intercompany receivable), which that leg evidences. The receiving leg is
    not evidenced here and its journal is not posted by treasury (TR-05c).
  - Posting after settlement needs an Execute call (any principal with
    execute permission). Settled transfers awaiting accounting are visible
    through `awaiting_settlement` = false with status SUBMITTED or
    LEDGER_POSTED; an automatic resumer needs a service identity accepted by
    general-ledger-svc and intercompany-accounting-svc (TR-05b).
  Frontend impact: after executing a cross-entity transfer, the UI shows
  "awaiting bank settlement" instead of posting progress, and offers Execute
  again once the settlement is in.

  Tests: `internal/store/tr05a_accounting_on_settlement_test.go` (real
  Postgres: both ledger steps refused before settlement and run once after it
  through the real BNK-07 consumer, with the event's settlement and basis;
  same-entity and other-tenant postings refused; raw-SQL writes refused by
  the CHECKs; a journal posted at submission is reported SUBMISSION, waits
  for settlement to be paired, then completes keeping its basis; resubmission
  keeps the journal and basis for a legacy and a settled posting; six
  concurrent postings record one journal and one event; down refused with a
  basis recorded, down/up otherwise) and
  `internal/handler/tr05a_accounting_on_settlement_test.go` (no GL or
  intercompany call however often Execute runs before settlement, one
  payment only, the settlement's month as the period, legacy pairing waits,
  the views). `TestTR16_ExecuteRecordsEachStepWithTheExecutor` encoded the
  old one-call saga and now executes again after settlement. Mutation
  checks: 14 of 14 caught (both handler gates, both store guards, the
  database CHECK, the basis rule and its CHECK, the kept journal, the
  settlement period, the awaiting-settlement error, the cross-entity filter,
  the down refusal, the domain helper, the event fields).

- **B37. Restricted cash is a governed register on the bank account (T12,
  tracker TR-09, migration `000027`, access-control `000074`, 2026-12-19).**
  CTO directive ZS-FIN-CTO-002 T12: "BNK-01 owns versioned restriction
  records ... Maker-checker for additions, amendments and release ...
  Explicit certified no-restriction attestation is required; missing data is
  UNKNOWN, not zero. Do not keep accepting caller-supplied restricted_amount
  as authorization evidence ... If restrictions are unknown, the affected
  account is ineligible for commitments and aggregate is partial ...
  distinguish funds already excluded by bank available balance to avoid
  double deduction. Register one canonical permission."
  1. **The register.** `bank_account_restriction_requests`, one append-only
     row per request, each `PENDING_APPROVAL` until a principal other than
     the proposer approves or rejects it (the proposer may reject, i.e.
     withdraw, their own):
     - `RESTRICT`: an amount in the account's currency, a type (PLEDGE,
       ESCROW, LEGAL_HOLD, REGULATORY, COLLATERAL, MINIMUM_BALANCE_COVENANT,
       OTHER), `effective_from`/`effective_to` (UTC dates), whether the bank
       already excludes it from available balance, an evidence reference and
       a reason. With `target_request_id` it supersedes (amends) an approved
       RESTRICT from its `effective_from`.
     - `RELEASE`: ends the approved RESTRICT or ATTEST it names from its
       `effective_from` (revocation; not before the target began).
     - `ATTEST`: certifies the account's restrictions are completely
       recorded as of `effective_from`, whether there are any or not.
     Only a pending row's decision can be written; nothing is deleted
     (trigger). One pending and one approved change per target, no second
     identical restriction (same evidence, date and amount), the
     approver-independence and shape rules are database constraints too.
     Proposals need an `Idempotency-Key`; a retry answers the first request
     (200), another request under the key is 422.
  2. **What is restricted on a date.** Approved RESTRICTs in force on the
     date and not ended by an approved release or supersession dated on or
     before it, plus new RESTRICTs still awaiting approval (counted until
     rejected, so cash is not committed while the approver looks; a pending
     supersession is not counted, the restriction it would replace still
     is), minus nothing for those `excluded_by_bank` (already out of the
     bank's available balance). An account is KNOWN on a date when an
     approved attestation is in force then; otherwise UNKNOWN.
  3. **Liquidity (BNK-09).** Inside the account's liquidity lock: an UNKNOWN
     source account refuses the transfer (412 `restrictions_unknown`), and
     the restricted amount is deducted with the in-flight transfers. An
     approval takes the same lock, so a transfer decision sees the register
     before or after it, never half. Approved transfers are re-decided at
     Execute (TR-02), so a later restriction is honoured before the payment
     leaves ("revalidate reservations when restriction changes").
  4. **Cash position (BNK-08).** Every snapshot (calculate, refresh, the
     event-driven recompute) deducts the governed restrictions in force at
     its as-of date over the entity's ACTIVE accounts in the currency, read
     in the insert's transaction; the caller's available-cash figure is
     recomputed. `restrictions_unknown` marks a snapshot over an UNKNOWN
     account: it is recorded but never published (409
     `restrictions_unknown`; the recompute leaves it CALCULATED; a CHECK
     refuses PUBLISHED with it). The caller's `restricted_amount` is
     recorded as `declared_restricted_amount` and in no figure.
     `cash-position.calculated` schema 1.1.0 adds `restrictions_unknown`.
  5. **Effective cash.** `GET /effective-cash` deducts the same restrictions
     and lists `unknown_restriction_accounts`; an unreadable register is 503,
     never zero.
  6. **API and permissions.** `POST /accounts/{id}/restriction-requests`
     (`TREASURY_RESTRICTION_MANAGE`), `.../{requestID}/approve` and
     `/reject` (`TREASURY_RESTRICTION_APPROVE`; reject needs a reason),
     `GET /accounts/{id}/restrictions` (`TREASURY_RESTRICTED_CASH_READ`, the
     one canonical read: the register with pledges, evidence and reasons).
     The views behind the positions permission show only the restricted
     total and which accounts are unknown. A RESTRICT's amount is checked
     against the currency's minor units (REF-02).
  7. **Event.** `bank-account-restriction.approved` (schema 1.0.0) on each
     approval, without the evidence reference or reason.
  Decisions a reviewer may reverse:
  - Pending new restrictions count against liquidity (conservative); a
    rejected one stops counting.
  - Effective dates are UTC calendar dates, compared with the UTC date of
    the check or of the position's as-of time.
  - The attestation is per account and open-ended until released; no
    re-attestation cadence is enforced (Treasury/Controller to set one).
  - No "restricted fund allocation"/priority between overlapping
    restrictions: each RESTRICT is a separate amount, and an amendment is a
    supersession. Overlap is prevented only for identical records.
  Deployment: after migration `000027` every account is UNKNOWN until its
  attestation is proposed and approved, so transfers from it are refused and
  positions are not published. Record attestations (and existing
  restrictions) before enabling, and grant the three permissions.
  Frontend impact: a restrictions panel on the account (propose, approve or
  reject, history); "restrictions unknown" on positions and effective cash;
  the calculate form's restricted amount is informational only.

  Tests: `internal/store/tr09_restrictions_test.go` (real Postgres: maker-
  checker and self-approval, repeat and late decisions, withdrawal; unknown
  until an approved attestation in force, pending/future/released
  attestations; liquidity deduction of approved, pending, rejected, bank-
  excluded, expired, future, ending-today, superseded and released
  restrictions; target rules; duplicates, currency and unknown account;
  idempotency incl. 6 concurrent retries; 6 concurrent decisions record one;
  the event without evidence; positions partial and unpublished, then
  complete and published, accounts not composed ignored; raw-SQL guards with
  valid controls; other tenant; down refused twice, down/up) and
  `internal/handler/tr09_restrictions_test.go` (normalisation, hash,
  permissions per route, 14 refused proposals, error mapping, effective cash
  deduction and fail-closed, partial position not publishable). TR-19 and
  BNK-08 tests now seed governed restrictions instead of a caller figure.
  Mutation checks: 44 of 45 caught. Two first survived and were fixed:
  deciding a request under another account's URL (the lock query's account
  filter; a store test now decides a pending request under the other account
  and expects not found), and the handler's precision check, whose first
  mutation did not compile. The one survivor is equivalent: the store's
  self-approval check, behind which the `sod_` constraint returns the same
  403; that constraint is tested on its own.
- **B38. A cross-entity transfer's maker, approver and authorizer are three
  different people (T14, tracker TR-16c; migration `000028`).** CTO directive
  ZS-FIN-CTO-002 T14: "Three distinct immutable human subjects for maker,
  approver, authorizer; permissions in both entities ... Enforce by service
  plus database invariant ... Small teams require alternate authorized staff,
  not weakened control."
  1. `AuthorizeTreasuryTransfer` refuses the approver (403
     `authorizer_is_approver`), after the maker (403
     `self_authorization_forbidden`) and the state check. Nothing is written or
     published.
  2. Migration 000028 redefines `reject_terminal_transfer_mutation()`: a write
     that sets or changes the authorizer or the approver so that they are the
     same principal is refused (SQLSTATE 23514, constraint name
     `sod_transfer_authorizer_not_approver`, which the store maps to the same
     403). The rule binds that write only, so a transfer authorized before
     000028 by its own approver can still move through settlement and the
     ledger steps once sent.
  3. Such a legacy transfer that has not been sent is not sent:
     `ExecuteTreasuryTransfer` answers 409 `authorization_not_independent` and
     `available-actions` shows `can_execute: false`. The maker cancels it and
     raises a new one; there is no re-authorization path.
  Already in place: permission in both legal entities for every command (B9);
  the authorization check runs live against authorization-svc on each call (the
  current authorization revision). Principal ids come from the authenticated
  caller; aliases, delegation, scoped limits and step-up are IAM's (not
  enforced here, recorded). Not done: the receiving-entity or Group Controller
  requirement, which the directive defers to an approved role model.
  Frontend impact: a third person must authorize; show 403
  `authorizer_is_approver` and, for a legacy transfer, 409
  `authorization_not_independent` with a cancel action.
  Tests: `internal/store/tr16c_three_people_test.go` (real Postgres: approver
  refused with nothing written or published, a third person succeeds; a
  six-way race where the approver never wins and the third person wins once;
  raw-SQL refusal of the approver as authorizer and of moving the approver onto
  the authorizer, with a valid control; a legacy row still moves on; down/up)
  and `internal/handler/tr16c_three_people_test.go` (403 mapping, legacy 409
  with no payment sent and `can_execute` false, valid control executes; sent
  transfers are not held back). Mutation checks: 12 of 14 caught. The two survivors are each other's second
  layer: without the store's approver check the database refusal, mapped by
  constraint name, returns the same error (which is what shows the mapping
  works), and the mapping is unreachable while the service check stands;
  removing both together is caught.
- **B39. A published cash position is told it went stale when it ages: durable, version-fenced timers (tracker
  TR-04, A16; migration `000029`).** CTO directive ZS-FIN-CTO-002 R2 (answering `cto-decision-request-round-2.md`
  R2, option a): "Build TR-04 on as_of + 24h, persist due time/source/policy version, use durable outbox and
  version-fenced timers, recompute on source/policy/calendar/account changes. Check age synchronously on every
  command; timers notify, never authorize."
  1. **Schedule.** Publishing a position (any path: `PublishCashPositionSnapshot`, the TR-19 recalculation) inserts,
     in the same transaction, one `cash_position_stale_timers` row: the balance that ages first (account and as-of),
     the policy version (`ZS-TR-CTO-001-interim-24h-v1`), its threshold (86,400 s) and the due time, as-of + 24 h,
     the first instant `BalanceEligibleForCommitment` calls the balance stale (equality blocks). A position that
     composed no balance gets none. Positions already published when the migration runs get theirs from the same rule
     (backfill); one already aged fires at the first sweep, since it did go stale unannounced.
  2. **Fire.** `internal/stalewatch` sweeps every 30 s. It finds due timers across tenants through a SELECT-only
     policy it names (`app.cash_position_stale_scan`), then fires each in a transaction scoped to its tenant: it
     locks the timer, checks it is still the SCHEDULED version it read (the fence), checks the position is still
     PUBLISHED and stale at the database's clock, marks the timer FIRED and enqueues
     `cash-position.became-stale` (schema 1.1.0, `trigger` `AGED`, with `timer_id`, `source_bank_account_id`,
     `source_as_of`, `due_at`, `policy_version`; actor `system:cash-position-stale-timer`). The calculation-time
     event now says `trigger` `CALCULATION`. A crash before commit leaves the timer SCHEDULED for the next pass;
     after commit it never fires again; concurrent sweeps (several replicas) fire it once.
  3. **Cancel and recompute.** Superseding a position cancels its timer (`SUPERSEDED`); a due timer whose position is
     no longer published is cancelled by the sweep (`NOT_PUBLISHED`), never announced. A timer under an older policy
     version is recomputed under the current one (version + 1) before anything fires. A new balance, a changed
     account or restriction reaches a position through recalculation (TR-19), which supersedes it and schedules the
     new one's timer: that is the "recompute on source/account change". Calendars change nothing: the directive (T3)
     says age does not pause on holidays. "Recovered" is the next published position, already announced by
     `cash-position.published`.
  4. **Database.** For any writer: one timer per snapshot, the due time equal to the source as-of plus the threshold,
     no delete, the snapshot and source never change, rescheduling only while SCHEDULED and only with the version
     raised by one, FIRED and CANCELLED terminal, no firing before due (`stale_timer_fires_when_due`) or for a
     position not published (`stale_timer_fires_for_published`), a timer only for its own snapshot's tenant, entity
     and currency. The 000029 down is refused once a timer has fired.
  5. **Never authorizes.** No command reads a timer. Transfers keep `BalanceEligibleForCommitment` and reads keep
     `CashPositionStale` at their own clock; a missed or late timer delays a notice, never a refusal.
  **Operations:** counters `cash_position_stale_timers_{fired,cancelled,rearmed}_total` and
  `cash_position_stale_sweep_failures_total`; gauge `cash_position_stale_timers_oldest_overdue_seconds`, which grows
  when the sweep has stopped or the clocks disagree (alert on it). After T1/T2 ratification only the policy version
  and the threshold change; every scheduled timer is then recomputed by the sweep. **Frontend impact:** none
  required; a consumer may show "stale since" from `due_at`.
  Tests: `internal/store/tr04_stale_timer_test.go` (real Postgres: schedule from the oldest of three balances; none
  for a calculated position or one with no balance; fires once when due and not before, with every event field and
  the position still PUBLISHED/STALE; calculation-time event marked CALCULATION; supersede cancels; a raw supersede
  is cancelled by the sweep; policy recompute then fire, and with a recompute batch too short for every timer
  nothing fires under the old policy; the fence, deterministically: a read of a timer since fired, or since
  rescheduled, does nothing, and a timer not yet due by its own schedule is not fired although its position is
  stale; a timer that says stale while its position's balances say fresh is not announced; every database rule
  by raw SQL, each checked by its own message, with valid controls; six concurrent sweeps fire five timers once each; as a non-superuser application role under FORCE RLS the sweep fires
  across two tenants, the overdue gauge reads before and after, a tenant cannot read another's timer and an
  unscoped read sees none; a failed outbox write leaves the timer SCHEDULED and the next sweep fires it once; up
  backfills from the oldest balance and down is refused after a firing), `internal/stalewatch/sweeper_test.go`
  (full batches drained, totals and counters, a failing pass counted and retried next tick) and
  `internal/domain/tr04_stale_timer_test.go` (due equals the command rule to the nanosecond). Mutation checks:
  34/34 caught (the first pass caught 23; the fence, due, agreement, old-policy, correlation and trigger-insert
  survivors each got the test above).
- **B40. A cross-entity transfer's journal goes into the accounting period REF-05 assigns to its settlement date
  (tracker TR-16b, A28).** ZS-SVC-U-001 REF-05: accounting-period-svc owns period identity and state; "Posting
  services must consult period state server-side"; period boundaries come from the entity's fiscal-calendar
  version. Until now the journal's `fiscal_period` was the settlement's calendar month (`2006-01`), which names no
  period when the fiscal year is not the calendar year.
  1. **Period.** Execute asks accounting-period-svc (`GET /v1/accounting-periods:resolve`, `purpose=post`, no book or
     module scope: the question general-ledger-svc's own gate asks, so both name the same period) which period of the
     paying entity covers the settlement's UTC date, and posts with that period's key as `fiscal_period`.
  2. **Refusal.** No period, periods that disagree, or a period that does not accept postings (soft closed, hard
     closed, under review) refuse with 409 `accounting_period_not_open`: nothing is posted, the transfer stays
     SUBMITTED, and Execute posts it once the Controller reopens the period (directive T8: "No mutation of
     closed-period journals"). The journal is never moved into another period. general-ledger-svc's own refusals of
     the period (`period_locked`, `soft_close_override_required`, `period_not_registered`, `period_ambiguous`) are the
     same 409 instead of a 503 "retry". No answer from accounting-period-svc, or `ACCOUNTING_PERIOD_URL` unset, is
     503 `accounting_period_unavailable`; it never defaults to open.
  3. **Recovery.** A journal general-ledger-svc committed for the transfer but not recorded here before its period
     closed (a crash or a lost response) is found by `GET /v1/postings/by-source` and recorded, then paired: neither
     refused nor posted twice. Only a COMMITTED execution with a journal counts.
  4. **Also fixed.** general-ledger-svc's `PostAccountingEvent` requires `transaction_currency` and `document_date`
     (400 `missing_field` without them); treasury never sent them, so every cross-entity journal was refused and
     reported as "general-ledger-svc unavailable". The request now carries the transfer's currency and the posting
     date as document and posting date (checked against the real general-ledger-svc handler: the old body 400, the
     new one 201, a replay 200 with the same journal).
  **Interim, recorded:** the posting date is the date BNK-07 reported the settlement, in UTC; the bank's booking or
  value date replaces it with TR-05c. The receiving entity's journal is TR-05c's too. The period is not stored on
  the transfer or in `ledger-posted`; the journal in general-ledger-svc carries it. A FAILED execution in
  general-ledger-svc (journal never written) still answers "unavailable" until general-ledger-svc reprocesses it.
  **Deploy:** `ACCOUNTING_PERIOD_URL` (default `http://accounting-period-svc:8174`); the executing principal needs
  general-ledger-svc's posting view permission for the recovery lookup (it already needs posting execute).
  **Frontend:** Execute on a settled cross-entity transfer can answer 409 `accounting_period_not_open` (show the
  period and that the Controller must reopen it) or 503 `accounting_period_unavailable` (retry).
  Tests: `internal/clients/tr16b_posting_period_test.go` (the resolve request and every answer: open, closed,
  404, 409, 5xx, 401, missing fields, unreadable, unreachable, unconfigured; the journal body; each ledger refusal
  against an outage; the by-source lookup: committed, none, failed, submitted, outage, forbidden, escaping),
  `internal/handler/tr16b_posting_period_test.go` (the settlement day's period of the paying entity, refused
  without posting then posted after reopen for each refusal, a journal committed before the period closed is
  recorded and paired, no answer posts nothing, nothing resolved before settlement), `internal/domain` (posting
  date at the UTC day boundary). Mutation checks: 33/33 caught.
- **B41. A cash position counts every active account, other currencies translated at REF-03's direct SPOT rate
  (tracker TR-08, A15; CTO directive ZS-FIN-CTO-002 T11).** T11: "Use REF-03 approved SPOT rate at position as-of,
  per-line source, rate ID/version, quote time, base/quote orientation, freshness policy; preserve native totals, exact
  decimals, currency-registry minor units, half away from zero (Controller ratifies); avoid double rounding; explicit
  rounding residual; missing/invalid rates excluded and listed; stale only as labeled indicative; never use a rate
  after as-of, never silently invert/triangulate without approved rule, never present partial as complete; payment
  authorization uses native currency."
  1. **Rate.** For each other currency, the REF-03 SPOT rate quoted directly as currency/reporting
     (`/v1/fx/rates:latest`, `market_date` = the position's UTC day, `max_age_days` = `FX_RATE_MAX_AGE_DAYS`, the
     freshness policy BNK-10 already uses). The rate is kept exactly as REF-03 published it. Never inverted, never
     triangulated: only the opposite pair published is a missing rate (no approved inversion rule exists).
  2. **Lines.** Every account line now carries its `currency` and native `balance`; a translated line also carries
     `translation` (rate id `ref03:<observation>`, source, rate type, base, quote, exact rate, market date, and the
     translated balance rounded for display).
  3. **Figures.** Bank balance, pending AP, payroll and tax are each the exact sum of the native amounts times their
     rates, rounded once to the reporting currency's minor units (currency-registry-svc), half away from zero. The
     lines are rounded separately for display; `translation_rounding_residual` is the total minus the displayed
     lines, so the difference is shown, not hidden. A position in the reporting currency only is exact and unrounded
     as before. Restrictions (TR-09) are read in every counted currency and translated the same way.
  4. **Exclusions.** A currency whose rate is missing (`RATE_MISSING`), not a decimal (`RATE_INVALID`), unreadable
     because REF-03 is down (`RATE_UNAVAILABLE`), or with no approved source configured (`RATE_SOURCE_DISABLED`,
     `FX_RATE_SOURCE_MODE` not `registry`) is excluded from every figure, with its pending flows and restrictions, and
     each of its accounts is listed in `translation_exclusions` (account, currency, native balance, as-of, reason,
     detail). `native_bank_totals` still shows every currency's balance, excluded or not.
  5. **Partial.** A position with an exclusion is `translation_partial`: it is recorded and shown, never published
     (409 `translation_partial`; a recalculation supersedes the prior position but leaves the partial one
     CALCULATED), and the database refuses a PUBLISHED partial row.
  6. **Evidence.** The snapshot records `translation_policy_version` (`ZS-TR-T11-interim-v1`, also in
     `fx_rate_version` when a rate was used or something excluded), native totals, exclusions, partial flag and
     residual (migration `000030`), all immutable once written; CHECKs keep partial equal to "something is listed"
     and require the policy whenever there is an exclusion or a residual. `cash-position.calculated` 1.2.0 adds
     `translation_partial` and `translation_policy_version`.
  7. **Unchanged.** Payment authorization and effective cash (TR-02, TR-03) still use native-currency balances only.
  **Interim, recorded (reversible):** half away from zero awaits the Controller's ratification. A stale rate (older
  than the freshness window) is excluded, not shown as labeled indicative (T11 permits, does not require, an
  indicative figure). A REF-03 outage excludes the currency rather than refusing the calculation, so the position
  is shown partial instead of 503. The reporting currency's minor units are fail-closed: unreadable is 503
  `currency_registry_unavailable`; more than four is 422 `reporting_currency_too_precise` (the figure columns are
  NUMERIC(20,4)). Pending flows in a currency with no active account are still not read (A15's earlier gap).
  **Deploy:** `FX_RATE_SOURCE_MODE=registry` for entities with accounts in several currencies; with it off their
  positions become partial and cannot be published. Migration `000030` (down refused once a translation is recorded).
  **Frontend:** show each line's native and translated balance with its rate; list `translation_exclusions` with
  their reason; a `translation_partial` banner ("not complete: N accounts could not be translated"), and no publish
  button for it; show `native_bank_totals` and the rounding residual.
  Tests: `internal/domain/tr08_translation_test.go` (one rounding of the exact sum, negatives, zero-decimal,
  reporting-only exact, no invented rate), `internal/ref03/tr08_spot_test.go` (direct pair only, exact and named,
  never inverted, invalid, missing and unavailable distinct), `internal/handler/tr08_translation_test.go` (USD, EUR
  and JPY translated with flows; residual; each exclusion reason with no flows read for it; no source; reporting
  only unchanged; registry down 503, six minor units 422; JPY reporting; partial shown and refused publication),
  `internal/store/tr08_translation_test.go` (restrictions translated and unknown in any counted currency, recorded
  translation and event, partial never published by route or recalculation, every CHECK and immutable column by raw
  SQL with valid controls, down refused then down/up/down; the publish UPDATE alone matches no partial row, through
  `internal/store/tr08_export_test.go`). Mutation checks: 48/48 caught (the first pass caught 47; the publish
  UPDATE's `NOT translation_partial` survived until the hook test above; a translation sentinel that no transaction
  could return was removed from `cashPositionStoreErr` instead of kept as dead code).
- **B42. A completed transfer whose payment the bank returns keeps COMPLETED and gains a linked return record
  (tracker TR-05e, A23; CTO directive ZS-FIN-CTO-002 T10).** T10: "Preserve COMPLETED as immutable original
  lifecycle; create linked return aggregate with proposed states REPORTED, VERIFIED, CORRECTION_PENDING, RECONCILED
  or DISPUTED. Model child amount/currency, event IDs, reason, evidenced dates and residual. Distinguish payment
  finality from accounting/reconciliation status. Maintain original completion and net economic position as separate
  fields. Quarantine contradictory events; retry correction commands, not bank payment." Until now such a report was
  quarantined and nothing was recorded.
  1. **Reported.** BNK-07 RETURNED for the payment that settled a COMPLETED transfer (same payment id and generation)
     records a return REPORTED, linked to the transfer, the payment, the BNK-07 event id and payload hash, and BNK-07's
     time; `transfer-return.reported` is emitted. One return per payment: a second report finds it. The transfer is not
     touched. BNK-07 carries no amount, value date or reason, so none is invented.
  2. **Contradictions stay quarantined,** refused at once (poison, not retried): REJECTED or CANCELLED after
     settlement, another payment's return, a return with no time or event id, and a legacy completion with no recorded
     settling payment. An open BNK-07 conflict decides nothing, as before.
  3. **Evidence and verification.** `POST /transfers/{id}/returns/{returnId}/evidence` records the returned amount (in
     the transfer's currency, within its minor units; an FX difference is T9's), the bank's value date (from the
     settlement's UTC day to today), a reference and a reason; re-recording before verification raises
     `evidence_version`. `.../verify` names the version reviewed and must be someone other than its recorder; it
     records the residual (the transfer amount less every verified return), refused if negative. `.../dispute` (with a
     reason) takes a REPORTED or VERIFIED return out of the count. All three need `TREASURY_TRANSFER_RESOLVE`.
  4. **Positions kept apart.** `GET /transfers/{id}/returns` (positions view permission) shows the original completion
     (status, amount, settlement payment, settled time) unchanged, and separately the verified returned amount, the net
     economic amount and the count of unverified returns. Unverified evidence is listed, never deducted.
  5. **Database rules** (migration `000031`): rows never deleted; the BNK-07 report never changes; a return is created
     only REPORTED, for a COMPLETED transfer's settling payment, in its tenant and paying entity; transitions REPORTED →
     VERIFIED/DISPUTED, VERIFIED → CORRECTION_PENDING/RECONCILED/DISPUTED, CORRECTION_PENDING → RECONCILED; evidence
     whole, in the transfer's currency, changed only while REPORTED by raising its version; verification once, by
     someone else, with the residual derived under a lock on the transfer and never negative; DISPUTED and RECONCILED
     final; RLS forced. Down is refused once a return is recorded.
  **Not in this row:** the accounting correction (CORRECTION_PENDING, RECONCILED) is TR-05d (T9). A transfer has one
  settling payment, so at most one return today; the sum over verified returns already allows several. A disputed
  return cannot be reopened (a new BNK-07 report of the same payment finds it). Returns of transfers still in progress
  keep the existing path (RETURNED status, A23).
  **Frontend:** on a completed transfer, a returns panel: each return's state, BNK-07 report, evidence form (amount,
  currency, value date, reference, reason), verify (shows the evidence version, refused for its recorder) and dispute;
  show original completion and net economic amount side by side, unverified returns flagged.
  Tests: `internal/domain/tr05e_transfer_return_test.go` (states, net position, evidence checks at the UTC day
  boundaries), `internal/handler/tr05e_transfer_return_test.go` (routes, permissions, body checks, currency
  precision, every refusal mapped), `internal/store/tr05e_transfer_return_test.go` (the consumer path, redelivery,
  late settlement, contradictions poisoned at once, two people and evidence versions, residual limits, dispute,
  concurrent verifiers, tenant isolation as the application role, every database rule by raw SQL with valid
  controls, down refused then down/up). Mutation checks: 47 of 49 caught; the first pass left eight
  survivors (another payment's return, a return without a time, the evidence-state message, the settlement's UTC day,
  a row inserted in another entity or already verified), each closed by the tests above. Two are equivalent and
  recorded: the sum over other verified returns (one return per transfer today) and the list query's explicit tenant
  filter (the transfer is read tenant-filtered first; the filter stays as doctrine).

- **B43. P0 containment: nothing is dispatched before its value date, untyped, or without a certified calendar, and no
  cross-entity journal is posted on BNK-07's status date (CTO directive ZS-FIN-CTO-003 P0, Q1, Q3, Q4, Q18).** The
  directive: "Disable early future-dated dispatch, unverified cut-off execution ... untyped/unapproved routes"; Q18:
  "UTC BNK-07 status receipt date is not the accounting or bank value date ... Hold PENDING_ACCOUNTING; do not fabricate
  date."
  1. **Dispatch.** Before anything leaves for BNK-06, Execute refuses, with no outbound call: a value date after today's
     UTC date (409 `value_date_not_reached`; a transfer is sent on its date, never earlier, and never rolled; since B55
     the date is the paying rail's local day, and this refusal is for a date not yet today in any time zone); then,
     with no dispatch policy, every transfer (409 `transfer_type_required`, naming the missing certified calendar too).
     The policy is the seam for the governed type register (TR-15b, Q1) and banking-connector-svc's certified calendar
     (Q4); production wires none, so **no treasury payment is dispatched until both exist and their owners enable them**.
     A policy may refuse with 409 `cutoff_unverified`. A transfer with no value date (before TR-15) is not future-dated.
  2. **Journal hold (TR-16b).** A settled cross-entity transfer's journal is posted only on an evidenced bank value date
     (the seam for TR-05c; since B49 both legs' evidence, on the same date). Without one, Execute answers 409
     `bank_value_date_required`, posts nothing, resolves no period, pairs nothing, and the transfer stays SUBMITTED
     (the PENDING_ACCOUNTING hold); a journal general-ledger-svc had already committed for it is still found and
     recorded. B40's period logic is unchanged, applied to the value date.
  **Deploy:** nothing to configure; dispatch and cross-entity posting stop on release. In-flight transfers already
  SUBMITTED keep receiving BNK-07 settlement and returns. **Frontend:** Execute can answer `value_date_not_reached`
  (show the date), `transfer_type_required` / `cutoff_unverified` (not executable: no governed type or certified
  calendar yet) and `bank_value_date_required` (accounting held until the bank's value date is evidenced).
  Tests: `internal/handler/r3_containment_test.go` (production wiring dispatches nothing and asks nothing; future date
  refused under any policy and sent on the day; UTC day boundary; a policy refusal; journal held, recovery recorded,
  lookup outage 503; posted on the bank value date; a source with no date holds). Handler tests about what follows
  dispatch use a permissive stand-in policy (`r3_test_seams_test.go`). Mutation checks: 11 of 11 caught (with the
  payment-adapter guard, B18 there).

- **B44. Governed transfer types and the treasury type register (tracker TR-15b, part Q1/Q2; CTO directive
  ZS-FIN-CTO-003 Q1, Q2; migration `000032`; access-control `000076`).** Q1: "All five types default OFF for every
  tenant/entity/route. Treasury owns a versioned treasury-svc type register ... Enable SWEEP first and
  INTERCOMPANY_FUNDING only with evidence ... Pooling, deposit and debt remain disabled." Acceptance: "Missing or inactive
  configuration rejects approval/execute; policy revoked after approval blocks execution. No generic type or
  tenant-global fallback." Q2: "SWEEP requires distinct accounts of the same legal entity. INTERCOMPANY_FUNDING requires
  distinct authorized entities ... and both entities' books."
  1. **Type.** A transfer carries `transfer_type` (SWEEP, INTERCOMPANY_FUNDING, POOLING, DEPOSIT_PLACEMENT,
     DEBT_REPAYMENT). Optional while drafting; a type given at create or amend must be known (400
     `invalid_transfer_type`), enableable (422 `transfer_type_disabled` for the other three) and fit the accounts (422
     `transfer_type_account_mismatch`: SWEEP within one legal entity, INTERCOMPANY_FUNDING across two). The type is in
     the protected hash (v4), so it binds the approval; it changes only in DRAFT.
  2. **Register.** Per tenant, legal entity and type, versioned: proposed with an evidence reference and reason
     (`POST /transfer-types/enablements`, Idempotency-Key, `TREASURY_TRANSFER_TYPE_MANAGE`), approved or rejected by
     someone else (`.../approve|reject`, `TREASURY_TRANSFER_TYPE_APPROVE`), revoked with a reason (`.../revoke`, same
     permission); one pending change and one active version at a time, a newly approved version replacing the old;
     rows never deleted. Only SWEEP and INTERCOMPANY_FUNDING can be enabled. `GET /transfer-types/enablements` lists an
     entity's versions.
  3. **Approval.** An untyped transfer is refused (409 `transfer_type_required`); a typed one needs its type ACTIVE for
     the paying entity, and for INTERCOMPANY_FUNDING the receiving entity too (409 `transfer_type_not_enabled`). The
     enablements are locked against a concurrent revocation and recorded on the transfer.
  4. **Release.** Execute's dispatch policy (B43) is now the register: untyped is refused, an enablement revoked or
     replaced since approval is 409 `transfer_type_revoked` (a new approval is needed), and a transfer whose type is in
     order is still refused 409 `cutoff_unverified` until a certified calendar exists (Q4).
  5. **Database** (migration `000032`): the five types only; only SWEEP/INTERCOMPANY_FUNDING enableable; enablements
     start pending, are decided once by someone other than the proposer, change only PENDING→ACTIVE/REJECTED and
     ACTIVE→REVOKED (with a reason), and their proposal never changes; RLS forced. The move into APPROVED needs the type,
     fitting the accounts, and the recorded enablements ACTIVE for the right tenant, entities and type; enablements are
     recorded only at approval. Down is refused once a type or enablement is recorded.
  **Legacy:** untyped transfers already past approval are not re-checked (they cannot be dispatched anyway, B43);
  untyped ones not yet approved are cancelled and re-raised with a type (Q1 "reclassified and reapproved"). A pre-TR-15
  hash still verifies.
  **Not in this row:** Q3 (release state, distinct executor, approval expiry), Q5–Q7 (fees), Q4 (calendar).
  **Interpretation a reviewer may reverse:** the database's account rule reads the transfer's stored `is_cross_entity`,
  which the service derives from the accounts at create and amend.
  **Frontend:** transfer form gains a type select (SWEEP, INTERCOMPANY_FUNDING; the others shown disabled); a type
  register screen per entity (propose with evidence, approve/reject, revoke, version history); new errors above.
  Tests: `internal/handler/r3q1_transfer_types_test.go`, `internal/store/r3q1_transfer_types_test.go` (register
  lifecycle, approval binding and revocation, v4 hash and a v3 hash on a typed row refused, every database rule by raw
  SQL with a valid control, tenant isolation as the application role, down refused then down/up). Existing store tests
  create typed transfers and approve through `approveTyped`, which seeds the needed enablements. Mutation checks: 26 of
  26 caught (the first pass left a typed row with a v3 hash; closed by the test above).

- **B45. A transfer is released by an independent executor, recorded on the transfer (tracker TR-15b, part Q3; CTO
  directive ZS-FIN-CTO-003 Q3; migration `000033`).** Q3: "Forward-dated instructions may be drafted and conditionally
  approved but must never dispatch early ... Establish APPROVED_AWAITING_RELEASE (or equivalent existing state), bind
  requested date, expiration, route and fingerprint. No background scheduling at launch. Manual distinct executor
  releases only within certified dispatch window; changed date or material facts require new approval; expired
  instructions do not roll."
  1. **Awaiting release.** APPROVED (same entity) and AUTHORIZED (cross entity) are the equivalent existing state; the
     value date, type and subject are bound by the protected hash (v4, B44); nothing schedules a release (Execute is
     the manual release); before the value date it is refused (B43); after it, `value_date_passed`, never rolled.
  2. **Executor.** Execute (the release) by the transfer's maker, approver or authorizer is refused 403
     `executor_not_independent` before anything is sent; the store rechecks under the row lock; the executor is
     recorded as `submitted_by_principal_id`. The database (migration `000033`) refuses the move into SUBMITTED without
     a named executor or with one of the three; rows submitted before keep their history.
  3. **Rechecks at release** already in place: account status and ownership (mandate), three distinct people (TR-16c),
     restrictions and liquidity (TR-09, TR-02), balance freshness (TR-03), type enablement (B44), subject hash;
     concurrent releases send one instruction (status compare-and-set and the BNK-06 idempotency key).
  **Interpretation a reviewer may reverse:** the approval's expiry is the end of its value date (UTC; since B55 the end
  of the value date in the paying rail's time zone, as the rail calendar says). **Not built:**
  the "certified dispatch window" (needs the Q4 calendar), route binding (no routes are modelled yet), limits, and fee
  reservation (Q5–Q7).
  **Frontend:** Execute by the maker, approver or authorizer is 403 `executor_not_independent` (show who may release);
  transfers show `submitted_by_principal_id`.
  Tests: `internal/handler/r3q1_transfer_types_test.go` (TestR3Q3), `internal/store/r3q1_transfer_types_test.go`
  (TestR3Q3: store refusal, database refusals for an approver and for no executor, recorded executor). Handler tests
  now release as a distinct executor. Mutation checks: 5 of 5 caught.

- **B46. Transfer fees are bounded before approval, and the payer-borne part is reserved with the principal (tracker
  TR-15b, part Q5–Q7; CTO directive ZS-FIN-CTO-003 Q5, Q6, Q7; migration `000034`; access-control `000077`).** Q5: "caps
  must be evidenced, finite ... store source and expiry ... Resolve active policy at approval and release; bind id,
  version, cap and maximum source-account debit. Missing/expired policy or fee currency conversion without approved
  basis blocks." Q6: "External and internal routes block unless a binding valid quote, approved bounded fee policy or
  explicitly certified zero-fee route exists. Same-bank is not itself evidence of zero fees." Q7: "OUR/SHA/BEN ... map
  to actual rail code (DEBT/SHAR/CRED) ... QUOTED, CAPPED and CERTIFIED_ZERO ... reserve principal plus max additional
  payer debit once, atomically under liquidity lock. For deducted charges do not double-reserve."
  1. **Register.** A fee policy is proposed (`POST /fee-policies`, Idempotency-Key, `TREASURY_FEE_POLICY_MANAGE`) for a
     legal entity, the bank of the paying account (`bank_identifier`), a currency, an amount band, a charge bearer and a
     finite window (`effective_to` required), CAPPED (`max_fee` > 0) or CERTIFIED_ZERO (`max_fee` 0, naming the fee types
     it covers), with evidence, the bank's contract reference and a reason; fee currency must be the transfer's (no
     conversion). Approved or rejected by someone else, revoked with a reason (`TREASURY_FEE_POLICY_APPROVE`); terms
     never change (propose a new one); rows never deleted. Approving is refused while another ACTIVE policy overlaps its
     scope, band and window (409 `fee_policy_overlap`). QUOTED is refused: it needs a provider's authenticated quote
     (Q17).
  2. **Charge bearer.** The maker chooses OUR, SHA or BEN (optional while drafting, required to approve: 409
     `charge_bearer_required`); it changes only in DRAFT and is in the protected hash (v5). `RailChargeCode` maps
     OUR/SHA/BEN to DEBT/SHAR/CRED; nothing is inferred.
  3. **Approval.** The one ACTIVE policy covering the transfer today (paying entity and bank, currency, bearer, band,
     window) is resolved and locked; none is 409 `fee_policy_missing` (blocked: Q6), several 409
     `fee_policy_ambiguous`. The approval records the policy, method, cap, the additional payer debit and the maximum
     payer debit: OUR and SHA add the cap to the payer's debit, BEN deducts it from the principal (nothing more is
     reserved; a cap that leaves the beneficiary no credit is 422 `fee_exceeds_principal`), a certified zero-fee route has
     none. These are fixed from then on.
  4. **Liquidity.** At approval, under the account's liquidity lock, the principal plus the additional payer debit is
     checked and thereafter reserved once (other transfers reserve `amount + additional_payer_debit`; the release-time
     check counts a transfer's own, once).
  5. **Release.** The dispatch policy resolves the policy again: revoked or expired is 409 `fee_policy_not_active` (a new
     approval is needed), before the calendar check (Q4).
  6. **Database** (migration `000034`): the register's rules (finite window, cap rule, independent decision, terms
     immutable, forced RLS); a transfer moves into APPROVED only with a bearer and an ACTIVE policy covering it today
     and with the cap and debits the policy implies; the basis is recorded only then and never changes; the bearer
     changes only in DRAFT. Down is refused once recorded.
  **Not built / interpretations a reviewer may reverse:** QUOTED and fee quotes (Q17); the route and rail are not
  modelled, so a policy is scoped by entity, bank, currency, band and bearer; the BNK-06 fingerprint does not yet
  carry the fee basis (payment-initiation-adapter-svc change); the first-notice actual bank charge, over-cap audit and
  suspending a zero-fee certification on a charged fee (Q6 acceptance) need the bank's charge evidence (TR-05c/PY).
  **Legacy:** transfers approved before this have no fee basis and cannot be released (B43/B44).
  **Frontend:** transfer form gains a charge bearer select; a fee policy screen per entity (propose with evidence and
  contract reference, approve/reject, revoke); the transfer shows policy, cap and maximum payer debit; new errors
  `charge_bearer_required`, `fee_policy_missing`, `fee_policy_ambiguous`, `fee_exceeds_principal`,
  `fee_policy_not_active`, `fee_policy_overlap`, `invalid_charge_bearer`, `invalid_fee_policy`.
  Tests: `internal/domain/r3q5_fees_test.go`, `internal/handler/r3q5_fees_test.go`, `internal/store/r3q5_fees_test.go`
  (register lifecycle and overlap, the fee basis of each bearer and of a zero-fee route, every way a fee goes
  unbounded, reservation once and the release-time recheck, every database rule by raw SQL with a valid control, tenant
  isolation as the application role, down refused then down/up). Existing store tests create transfers with a bearer
  and approve through `approveTyped`, which seeds the fee policy. Mutation checks: 33 of 36 caught; the first pass left
  three survivors, two closed (a v4 hash verifying a row with a bearer; a policy decided by its proposer, written
  directly); the third (the release check's empty-policy guard) is equivalent, since the policy lookup refuses an empty
  id anyway, and a fourth that blanks the expiry check is refused by the window check that follows.

- **B47. A verified return is turned into its general-ledger and intercompany correction (tracker TR-05d3; CTO
  directive ZS-FIN-CTO-003 Q8-Q11).** Q9: "Use original journal lines for reversal ... separate fee mapping
  TREASURY_TRANSFER_RETURN_FEE per entity/book and actual fee bearer ... no assumption that credited net amount is gross
  return. If a mapping is missing, retain evidence and CORRECTION_PENDING; alert and block affected close." Example: a
  verified gross return of 400 with 10 withheld and borne by the payer posts Dr cash 390, Dr fee 10, Cr intercompany
  receivable 400. Until now a VERIFIED return (B42) stopped there.
  1. **Fee breakdown as evidence.** `returned_amount` is the gross. The evidence now also records the net amount
     credited, the fee withheld (0 stated explicitly; unknown is not 0) and, for a fee, its bearer (`PAYER`, the paying
     entity, or `RECEIVER`). The database holds net + fee = gross, net > 0, a bearer exactly when there is a fee.
     Given with the evidence (`POST .../evidence` gains `net_credited_amount`, `fee_withheld_amount`, `fee_bearer`,
     all or none), it is verified with it by the evidence's verifier. A return verified without one (before this, or
     recorded without it) is supplemented: `POST .../returns/{id}/breakdown` (net, fee, bearer, evidence_ref) by one
     person, `.../breakdown/verify` naming the `breakdown_version` read, by another (`TREASURY_TRANSFER_RESOLVE`). A
     verified breakdown never changes. The gross is never re-derived: if the verified gross was wrong, the return is
     disputed (B42), not edited.
  2. **The correction.** `POST /v1/treasury/transfers/{id}/returns/{returnId}/correct` (new action
     `TREASURY_RETURN_CORRECT`, HIGH, on the paying entity; access-control `000080`) on a VERIFIED or
     CORRECTION_PENDING return: reads the transfer's journal from general-ledger-svc and recognises it only as the
     transfer's own pair (FINALIZED, paying entity, transfer currency, exactly one cash credit and one receivable debit
     of the transfer amount); resolves the period of the bank's value date for the paying entity (REF-05); posts one
     linked correction (TR-05d1, `source_event_id` and body `correlation_id` `treasury-return:<return_id>`): the cash
     line reversed by the net, the cash line by the fee to `TREASURY_TRANSFER_RETURN_FEE`, the receivable by the gross,
     EXACT_REVERSAL only for the whole amount with no fee, otherwise ADJUSTMENT; opens the paired intercompany
     correction of the gross (TR-05d2, `correction_ref` `treasury-return:<return_id>`) and records the journal as its
     source leg; then RECONCILED. Historical accounts are never re-resolved from mappings: the cash and receivable
     lines are corrected on their own accounts. A same-entity transfer posted no journal: with no fee it reconciles
     with nothing posted. The receiving entity's leg is its own (Q10: no recipient-bank entry from payer evidence).
  3. **Refuse and queue.** Whatever stops it leaves the return CORRECTION_PENDING with a reason (`BREAKDOWN_MISSING`,
     `FEE_BEARER_NOT_SUPPORTED`, `FEE_WITHOUT_JOURNAL`, `NO_ORIGINAL_JOURNAL`, `ORIGINAL_UNRECOGNISED`,
     `PERIOD_CLOSED`, `PERIOD_UNAVAILABLE`, `MAPPING_MISSING`, `GL_REFUSED`, `GL_UNAVAILABLE`, `IC_REFUSED`,
     `IC_UNAVAILABLE`) and the downstream answer, and emits `transfer-return.correction-blocked` (the alert). Running
     it again resumes: a journal or intercompany correction already recorded is not requested again, and every
     downstream call is idempotent under the return's identity. A closed period is never swapped for another (Q11):
     only a correction general-ledger-svc already posted under the identity is taken. Nothing is compensated.
     `GET /v1/treasury/return-corrections?legal_entity_id=` (positions view) is the recovery queue: verified returns not
     yet corrected and pending ones with why, oldest attempt first, at most 1000 (`truncated`).
  4. **Database rules** (migration `000035`): breakdown whole and consistent; recorded with the evidence (both
     versions raised) or, once verified, until the breakdown is verified (version raised); verified once, by someone
     else, as recorded; a breakdown recorded with the evidence is verified with it. Every attempt raises a count and
     names who and when; the correction journal and intercompany correction are recorded once; a same-entity return has
     no journal; CORRECTION_PENDING has a known reason; RECONCILED needs a verified breakdown, an attempt by the person
     recorded as reconciling, a fee only if the payer bears it, and for a cross-entity transfer both ids; RECONCILED is
     final; RLS forced. A row RECONCILED by hand before this refuses the migration; one CORRECTION_PENDING by hand is
     given `BREAKDOWN_MISSING`. Down is refused once a breakdown or attempt is recorded, and restores the 000031 guard.
  **Interim, reversible:** the person running the correction is the principal general-ledger-svc and
  intercompany-accounting-svc authorize (forwarded, as transfer execution does; they need `POSTING_EXECUTE` and
  `INTERCOMPANY_ENTRY_CORRECT` there) until treasury's workload identity (Q12, TR-05d4; replaced by B48 for every
  tenant not still listed to forward); nothing runs it in the background. Only a fee of 0 or one the payer bears is posted; a receiver-borne fee stays pending for Accounting
  (its treatment is not defined). The posting date is the bank's value date (Q11's recognition-date policy is
  Accounting's; a closed period waits for the Controller's decision, a separate row).
  **Close:** a pending return is blocked from the close by what it leaves unreconciled: the bank credit has no GL cash
  entry (FIN-CTRL-003, bank statement to cash GL) and, once the intercompany correction is open, its missing leg
  (FIN-CTRL-014). A dedicated close control over the return queue is a Finance Controls decision (owner follow-up).
  **Not built:** FX differences (T9: a return is in the transfer's currency); the receiver's own correction; automatic
  retry; partial returns of one transfer beyond one (one return per payment, B42).
  **Frontend:** the return panel shows gross/net/fee/bearer, the breakdown form and its verify (refused for its
  recorder), a Correct button (shows RECONCILED or the pending reason and detail, with the journal and intercompany
  correction ids), and an entity's recovery queue. New errors `invalid_return_breakdown`, `breakdown_mismatch`,
  `breakdown_changed`, `correction_conflict`, `return_corrections_unavailable`.
  Tests: `internal/domain/tr05d3_return_correction_test.go` (breakdown rules, blockers, the directive example and
  every unrecognised original, reason mapping), `internal/clients/tr05d3_return_correction_test.go` (request shapes,
  each refusal told from an outage), `internal/handler/tr05d3_return_correction_test.go` (the full flow, every
  pending reason, resume, same entity, permissions on the paying entity only, body checks, queue),
  `internal/store/tr05d3_return_correction_test.go` (breakdown with evidence and as a supplement, two people and
  versions, attempts, ids kept and conflicts, reconciled final, concurrency, queue, tenant isolation as the
  application role, every database rule by raw SQL with valid controls, forced RLS, down refused then down/up and the
  legacy rows). Mutation checks: 90 of 91 caught; the one left (an empty fee) is equivalent, because the money check
  already refuses it with the same error.
- **B48. A return's correction reaches general-ledger-svc and intercompany-accounting-svc as treasury's own workload
  (tracker TR-05d4c; CTO directive ZS-FIN-CTO-003 Q12; migration 000036).** Q12: "Use dedicated treasury-svc
  short-lived workload credentials, audience and scope restricted to treasury-specific posting and intercompany
  commands; no human token forwarding ... Persist verifier/accountable actor separately from service principal."
  identity-context issues the envelope (TR-05d4a) and general-ledger-svc / intercompany-accounting-svc admit it on
  their workload ports (TR-05d4b, GL B35, IC B18); until now treasury still forwarded the person's principal (B47).
  1. **How a call goes.** With `TREASURY_WORKLOAD_IDENTITY=on`, the five calls of a correction (read the original
     journal, find the correction by its source event, post it, open the intercompany correction, record its leg) go
     over mutual TLS with treasury's certificate (mtls-management-svc, renewed in place: `identity-envelope/mtlsclient`)
     to `LEDGER_WORKLOAD_URL` / `INTERCOMPANY_WORKLOAD_URL` (default the services' port 8449), with
     `Authorization: Bearer` an envelope identity-context issued to `WORKLOAD_CLIENT_ID` (treasury-svc) for that tenant
     and that service's audience (`client_credentials` with `tenant_id`, at `IDENTITY_TOKEN_URL`, over the same mTLS
     identity, so the envelope is bound to the certificate). `X-Principal-Id` is not sent; the person who ran the
     correction is named as `accountable_actor_id` (GL: `correction.accountable_actor_id`; IC: on the open and the leg).
     The person is still authorized here first (`TREASURY_RETURN_CORRECT` on the paying entity, B47).
  2. **Envelopes** (`internal/workloadid`): one per tenant and audience, reused until a fifth of its lifetime is left
     (identity-context issues 300 s: renewed after 240 s); one request per tenant and audience in flight, a waiting
     call gives up with its own context; bounded cache. A tenant's envelope is never presented for another.
     A 401 from a workload port (the envelope expired early, or the certificate was renewed since it was issued, so the
     binding no longer matches) drops that envelope and the pooled connections and is tried once more; a second 401 is
     the service's refusal (`GL_REFUSED` / `IC_REFUSED`). Every call is idempotent under `treasury-return:<return_id>`,
     so sending it again is safe.
  3. **No fallback** (Security Standard §1.2, "fail-open behavior is prohibited for material financial ... actions";
     Authorization Standard: an unavailable identity source is DENY). When the envelope cannot be had the correction is
     not forwarded instead: the return stays CORRECTION_PENDING with `WORKLOAD_IDENTITY_REFUSED` (identity-context
     refused: the tenant has not enrolled the workload, the enrolment is disabled, the client or audience is not
     registered; an operator fixes it, identity-context RUNBOOK §13, then runs it again) or
     `WORKLOAD_IDENTITY_UNAVAILABLE` (identity-context did not answer, or the certificate is not issued yet; run it
     again). Revoking the workload in a tenant therefore stops treasury there, as identity-context's revocation intends.
     Migration `000036` adds the two reasons to the pending-reason rule; its down is refused while a return waits on
     either (row security lifted around the check, as in 000035, so the table owner sees every row).
  4. **Switch-over, per tenant** (`internal/config/workload.go`): `TREASURY_WORKLOAD_IDENTITY` `off` (default: every
     tenant forwards, as B47) or `on`, parsed strictly (a typo refuses startup). While on,
     `TREASURY_WORKLOAD_FORWARD_TENANTS` lists the tenants still forwarding until they are enrolled: transitional, the
     startup log names them and every forwarded call is logged with its tenant; `*` is refused (that is `off`). A
     tenant not listed is reached as the workload only. A forwarded request is byte-for-byte the B47 request (no
     accountable actor named). On: the three URLs must be https, and outside local `MTLS_BOOTSTRAP_TOKEN_PATH` is
     required. **Exit:** once the list is empty in every environment, the forwarding path is removed (follow-up).
  5. **Audit.** Each attempt's event (`transfer-return.correction-blocked`, `transfer-return.reconciled`) carries
     `correction_identity` (`WORKLOAD` or `FORWARDED`; absent when the attempt reached neither service), with
     `correction_attempted_by` the person. general-ledger-svc and intercompany-accounting-svc record the workload and
     the accountable person on the correction itself (B35 / B18).
  6. **A correction already held.** A request now names its accountable actor, and general-ledger-svc compares a
     repeated correction in full, so a retry by another person, or a retry after the switch from forwarding, differs
     from a posting that landed while its answer was lost: general-ledger-svc answers 409 `source_event_conflict`.
     Treasury then looks the correction up under `treasury-return:<return_id>` and takes it when COMMITTED (it is this
     return's own; never posted twice); otherwise the refusal stands (`GL_REFUSED`). intercompany-accounting-svc does
     not compare the actor, so its replays are unchanged.
  **Interim, reversible:** the forwarding list (above). **Not here:** a transfer's own posting and intercompany pair
  (`PostTreasuryTransferJournal`, `PairTreasuryTransferIntercompany`; moved to the workload by B50, TR-05b2, under the
  same switch) and the payment adapter still forward the person's principal; automatic retry (TR-05b; done, B51).
  **Operator steps** (per tenant, before removing it from the list): identity-context RUNBOOK §13 (enrol
  `workload:treasury-svc`; treasury-svc in its `MTLS_ALLOWED_CLIENTS`); the authorization-svc workload binding with
  audience `*` and the actions `GL_TREASURY_RETURN_CORRECT` and `INTERCOMPANY_TREASURY_RETURN_CORRECT` granted on the
  paying entities (GL B35); `WORKLOAD_MTLS_ENABLED=true` on general-ledger-svc and intercompany-accounting-svc.
  **Deploy:** migration 000036 before the code; general-ledger-svc and intercompany-accounting-svc with B35/B18 before
  treasury is switched on; the identity-envelope module is a build dependency (Dockerfile copies it; pgx 5.10.0, as
  it requires).
  **Frontend:** the recovery queue shows the two new reasons (enrolment / retry) and an attempt's identity.
  Tests: `internal/workloadid/workloadid_test.go` (what is asked, reuse and renewal, one request at a time, a waiting
  caller's context, invalidation, every answer classified, bounded cache), `internal/clients/tr05d4c_workload_test.go`
  (real mutual TLS against stand-ins that check the certificate binding: the whole correction as the workload, a
  listed tenant forwarding unchanged, no envelope means nothing sent and nothing forwarded, certificate renewal with
  and without a pooled connection, a second 401, the source-event conflict, the lookup),
  `internal/handler/tr05d4c_workload_test.go` (identity recorded per attempt, the two reasons, the conflict taken or
  standing), `internal/store/tr05d4c_workload_test.go` (events against their schemas, the database's reasons, 000036
  down refused also as the table owner, down/up), `internal/config/workload_test.go`, `cmd/server/workload_test.go`.
  Mutation checks: 62 mutants over the token source, the client routing, the handler, the store event, the config and the wiring; 62 caught, 0 survived.
  Also: the handler package's integration harness (`bnk01_tokenization_e2e_test.go`) now removes its embedded
  Postgres runtime (~145 MB per run was left in the temp directory).

- **B49. Each leg of a transfer carries its own bank evidence; the journal is posted on the bank value date both legs
  share (tracker TR-05c3; CTO directives ZS-FIN-CTO-002 T8, ZS-FIN-CTO-003 Q18; migration 000037).** T8: "For each
  transfer leg authenticate actual debit/credit settlement evidence and value/effective dates ... no assumption both
  legs settle together ... Without approved in-transit policy, hold accounting exception and block affected close";
  Q18: "do not fabricate date". Until now the journal was held for want of any bank value date (B43, item 2).
  1. **Debit leg.** payment-status-svc's statement-proven settlement (its B15, TR-05c2): a SETTLED state (`settled`,
     `conflict-resolved` or `settlement-evidenced`) carrying `SettlementBookingDate`, `SettlementEvidenceReference`
     and, when the bank gave one, `SettlementValueDate`. It is recorded, in the payment-status consumer's inbox
     transaction, only for the payment that settled the transfer (`settlement_payment_id`), on the paying account and
     its entity. The same evidence again is a no-op; other evidence for the leg, or a malformed date, quarantines the
     delivery (`ErrLegEvidenceConflict`), never overwrites. A provider's or a person's settlement with no statement line
     records no leg: the journal stays held until a line confirms it (`settlement-evidenced`).
  2. **Credit leg.** banking-connector-svc's confirmed inbound settlement (D5, `inbound-settlement.confirmed`, its B17
     `bank_value_date`) classified `TRANSFER`, into an account treasury holds, is kept as delivered by a new consumer
     (`treasury-svc.inbound-transfer-credit`, on Banking's events topic; other classifications and accounts are not
     treasury's). The amount is kept exactly (no float, never rounded); a tenant, direction, amount, currency or date
     that breaks Banking's contract, an entity that is not the account's, or the same settlement id with other facts is
     quarantined. Nothing matches a credit to a transfer automatically (D5): a person links it,
     `POST /v1/treasury/transfers/{id}/legs/credit {settlement_id}` (`TREASURY_TRANSFER_RESOLVE` on the transfer's entities;
     201, 200 when that credit is already the leg's). Refused: the transfer not yet sent (409 `transfer_not_sent`); the
     linker is the transfer's maker (403 `linker_not_independent`); no such credit (404 `inbound_credit_not_found`); not
     exactly the transfer's amount and currency into its receiving account (422 `inbound_credit_mismatch`); reversed
     (409 `inbound_credit_reversed`); evidence of another transfer (409 `inbound_credit_linked`); another live credit
     already the leg's (409 `leg_evidence_conflict`).
  3. **Reversals.** Banking's `inbound-settlement.reversed` (TRANSFER) is kept even when it arrives before the credit.
     A reversed credit evidences nothing: it stays on the transfer as history (`reversed_credits`), and a new credit may
     then be linked. The reversal locks the credit first, so a link deciding on it waits and then sees it.
  4. **The journal** (`BankValueDates`, now wired in production): posted on the bank value date only when both legs
     carry the same one. A missing leg or an unknown value date holds it, as before (409 `bank_value_date_required`);
     legs on different dates hold it as the accounting exception (409 `leg_value_dates_differ`). A value date the bank
     did not give is unknown, never the booking date. On every held path a journal general-ledger-svc had already
     committed for the transfer is still found and recorded (B43).
  5. **Derived, not stored.** `GET /v1/treasury/transfers/{id}/legs` shows the legs, `value_date` (only when both
     agree) and `accounting_exception` (`LEG_VALUE_DATES_DIFFER`, with both dates). Neither is stored: a reversal or a
     later link is reflected at once, nothing can go stale.
  6. **Close blockers.** `GET /v1/treasury/close-blockers?legal_entity_id=&through=YYYY-MM-DD`
     (`TREASURY_POSITIONS_VIEW` on that entity) lists the settled cross-entity transfers of either of whose entities it
     is one that keep its books from closing through that day: `JOURNAL_HELD` (still SUBMITTED, with why),
     `LEG_VALUE_DATES_DIFFER`, and `CREDIT_EVIDENCE_REVERSED` (the journal was posted on a credit Banking has since
     reversed, nothing in its place). Each names the first day it affects (the earlier leg value date when they
     differ; else the debit's value date, its booking date, or BNK-07's settlement day). An empty list is the only
     "nothing blocks". financial-close-svc reads it as its TREASURY_TRANSFER close gate (its B48, TR-05c4).
  7. **Database rules** (any writer): a leg is the transfer's tenant's; a debit is the paying account's, from the
     payment that settled it, one per transfer; a credit is a kept credit of exactly the transfer's amount and currency
     into its receiving account, with that credit's dates and entity, not reversed, and at most one live per transfer;
     each statement line or credit evidences one transfer; every row (legs, credits, reversals) is written once
     (ZK002); row security forced on all three tables.
  **Interim, reversible:** both legs are required before posting (no approved in-transit policy exists, so the
  exception has no resolution path yet: Accounting's policy, or a supersede of the evidence by Banking); the linker
  must not be the maker (SoD as for resolving a transfer); the journal stays the paying entity's only (the receiving
  entity's journal waits for Accounting's per entity/book mapping).
  **Legacy:** transfers settled before this carry no leg evidence (payment-status does not backfill, its B15): their
  journals stay held (JOURNAL_HELD) until a statement line confirms the payment and a credit is linked.
  **Rollback:** `000037` down is refused once any credit, reversal or leg is recorded.
  **Deploy:** migration 000037 before the code; payment-status-svc with B15 and banking-connector-svc with B17 first
  (done); new `INBOUND_TRANSFER_CREDIT_CONSUMER_GROUP_ID` (default `treasury-svc-transfer-credits`) on
  `BANK_STATEMENT_EVENTS_TOPIC`. From release, held journals of transfers whose legs agree are posted on the next
  Execute (automatic resume is TR-05b; done, B51).
  **Frontend:** the transfer shows its legs and the exception; a "link the receipt" action listing Banking's
  confirmed TRANSFER credits for the receiving account; Execute can answer `leg_value_dates_differ`; the close
  screens can show treasury's blockers.
  Tests: `internal/domain/tr05c3_leg_evidence_test.go` (value date per leg, every blocker kind and its first day,
  dates, evidence presence), `internal/events/inbound_transfer_credit_consumer_test.go` (exact amount kept, other
  classifications and events ignored, reversals, every malformed field quarantined, store refusals quarantined and
  outages retried), `internal/handler/tr05c3_leg_evidence_test.go` (no store 503, permissions, every refusal mapped,
  replay 200, close-blocker query checks, the exception holds Execute with a committed journal still recorded),
  `internal/store/tr05c3_leg_evidence_test.go` (debit from the settling payment only, a later confirmation, linking
  and SoD, exact match, different dates, reversal before and after the credit and relinking, a reversal in flight
  stopping a link, the consumer's contract refusals, tenant isolation as the application role and forced for the
  owner, every database rule by raw SQL with valid controls, down refused also as the tables' owner without an RLS
  bypass, then down/up). Mutation checks: 69 mutants over the domain rules, the inbound credit consumer, the payment-status
  consumer, the handlers, the store, the migration's guards and its down; 69 caught. The first pass left 20 survivors
  (a legacy reversal type, a contradiction retried instead of quarantined, another payment's report, redelivered
  evidence, each contradicting fact alone, a foreign account's outcome, the reversal lock, a posted transfer whose
  legs later disagree, five raw-SQL guards, forced row security, both down checks), each closed by the tests above.

- **B50. A settled transfer's journal and intercompany pair reach general-ledger-svc and intercompany-accounting-svc as
  treasury's own workload, with the transfer's lineage (tracker TR-05b2; CTO directive ZS-FIN-CTO-003 Q12).** Q12:
  "no human token forwarding ... system-generated settlement records provider evidence and authorization lineage."
  general-ledger-svc admits exactly this journal on its workload port since its B36 (migration 000046), and
  intercompany-accounting-svc this pair since its B19 (000014), under `GL_TREASURY_TRANSFER_POST` and
  `INTERCOMPANY_TREASURY_TRANSFER_PAIR` (access-control 000083, 000084).
  1. **Which calls.** For a tenant on treasury's workload, the three accounting calls of a settled cross-entity
     transfer go as B48 sends a return's correction (mutual TLS, an envelope for the tenant and the receiving service's
     audience, no `X-Principal-Id`, a refused envelope dropped and tried once more): looking up a journal already
     committed under the transfer's id (`GET /v1/postings/by-source`), posting it (`POST /v1/postings/events`), and
     pairing it (`POST /v1/intercompany/entries`). The request is the one TR-16b sends (the transfer's id as the source
     event, the two mapping keys, the period REF-05 names on the legs' bank value date), plus the lineage. The payment
     to payment-initiation-adapter-svc still forwards (not a general-ledger or intercompany call; separate change).
  2. **One switch.** The same per-tenant switch as B48 (`TREASURY_WORKLOAD_IDENTITY`, `TREASURY_WORKLOAD_FORWARD_TENANTS`):
     a tenant moves to the workload once, for its return corrections and its transfers together (decision, user,
     2026-12-26). A tenant still listed, or every tenant while the switch is off, sends the B47 / TR-16b request
     unchanged: the person's principal, no lineage (general-ledger-svc refuses lineage from a person).
  3. **Lineage, no accountable person** (decision, user, 2026-12-26). The posting carries out what the transfer's
     people already authorized; it names them and the evidence it rests on instead of naming whoever pressed Execute
     (the resumer, TR-05b3, will press nothing). Authorizations: `MAKER`, `CHECKER`, `AUTHORIZER`, `EXECUTOR` (who
     released the payment, B45), each only when the transfer has it. Evidence: `PAYMENT_ATTEMPT` (BNK-06's attempt),
     `SETTLED_PAYMENT` (the payment BNK-07 reported settled), `DEBIT_LEG` and `CREDIT_LEG` (each leg's live bank
     evidence, B49), read when the journal is posted. general-ledger-svc records it with the posting execution, written
     once (its B36). A value general-ledger-svc would refuse (blank-padded, over 255 characters) is never shortened:
     nothing is posted and Execute answers 422 `transfer_lineage_invalid`; leg evidence that cannot be read answers 500
     and nothing is posted. The lineage does not take part in a replay: general-ledger-svc returns an earlier posting
     of the same transfer journal whoever sent it (B36), so a retry by another person, after the switch, or by the
     resumer is the same journal, never a second one.
  4. **No fallback** (as B48 3). An envelope that cannot be had answers 409 `workload_identity_refused` (enrolment or
     registration; identity-context RUNBOOK §13) or 503 `workload_identity_unavailable`; a definitive refusal by the
     receiving service on its workload port (a 4xx other than a timeout or rate limit, for example 403 `workload_scope`
     or `forbidden` when the grant is missing, 400 `invalid_lineage`, 409 `source_event_conflict` /
     `source_journal_conflict`) answers 422 `ledger_refused` / `intercompany_refused` naming the receiving service's
     status and code; a period refusal is still 409 `accounting_period_not_open` (TR-16b). In each case nothing is
     forwarded, the transfer stays where it was (SUBMITTED with its journal held, or LEDGER_POSTED not yet paired), its
     close blocker stays (B49, financial-close TR-05c4), and Execute run again after the cause is fixed resumes it. A
     forwarded call keeps TR-16b's reading (a refusal other than the period's is reported as the service unavailable;
     transitional, removed with the forwarding path).
  5. **Contract.** treasury's exact requests are pinned in `internal/clients/tr05b2_workload_transfer_test.go`, and
     general-ledger-svc and intercompany-accounting-svc replay the same bytes in their handler tests
     (`TestTR05b2_TreasurysOwnRequestIsAccepted`), so the two sides cannot drift apart unnoticed.
  **Operator steps** (per tenant, before it leaves `TREASURY_WORKLOAD_FORWARD_TENANTS`, in addition to B48's): grant
  the workload binding `GL_TREASURY_TRANSFER_POST` on the paying entities and `INTERCOMPANY_TREASURY_TRANSFER_PAIR` on
  both entities of each cross-entity pair (identity-context RUNBOOK §13.2); without them that tenant's transfers are
  held with `ledger_refused` / `intercompany_refused` (403). **Deploy order:** general-ledger-svc (000046),
  intercompany-accounting-svc (000014) and access-control-svc (000083, 000084) before this treasury-svc; a treasury-svc
  with the switch on against an older general-ledger-svc has its transfer journals refused (403 `workload_scope`) and
  held, never forwarded. **Not here:** treasury's own events do not say which identity posted the journal
  (general-ledger-svc and intercompany-accounting-svc record the workload on the execution and the pair); the resumer,
  the overdue alert and automatic retry (TR-05b3, now B51).
  Tests: the lineage rules (`internal/domain/tr05b2_transfer_lineage_test.go`); the three calls over real mutual TLS to
  stand-ins of the workload ports (the B48 rig): the requests, a listed tenant's unchanged request, no envelope (nothing
  sent, nothing forwarded), no lineage, every answer of each service (`internal/clients/tr05b2_workload_transfer_test.go`);
  Execute's lineage, a forwarding tenant, missing leg evidence, a lineage that cannot be had, and each failure holding
  the transfer (`internal/handler/tr05b2_workload_transfer_test.go`). Mutation checks: 41 mutants over the lineage rules, the three calls (identity, audience, lineage, each refusal reading), Execute's lineage and the answers; 41 caught on the first run.

- **B51. treasury posts a settled cross-entity transfer and retries a return correction pending on an outage by itself,
  and alerts a transfer left unposted (tracker TR-05b3; CTO directives ZS-FIN-CTO-003 Q12, ZS-FIN-CTO-002 T8 "alert
  overdue correction and block close"; migration 000038).** Before, a settled transfer's journal and pair (B43, B49, B50)
  and a return correction stopped by an outage (B47, B48) waited for a person to press Execute or correct again; nothing
  said when one stayed undone.
  1. **The queue** (`treasury_posting_work`, migration 000038), kept by database triggers so every writer (a request, the
     payment-status and credit consumers, the resumer) keeps it right: a transfer is queued while it is settled,
     cross-entity and not COMPLETED (`TRANSFER_POSTING`, `treasury_transfer_posting_outstanding`); a return while it is
     CORRECTION_PENDING (`RETURN_CORRECTION`), PENDING on a retryable reason (`GL_UNAVAILABLE`, `IC_UNAVAILABLE`,
     `PERIOD_UNAVAILABLE`, `WORKLOAD_IDENTITY_UNAVAILABLE`; `treasury_return_reason_retryable`) and WAITING for a person on
     any other (a closed period, a missing mapping, a refusal: the resumer never retries those). Completion, a return to
     the payer or reconciliation marks the row DONE; it is never deleted. Go and SQL keep one rule each, compared by a test
     (`domain.PostingOutstanding`, `domain.ReturnPendingRetryable`). The row is operational, not material: nothing reads it
     to authorize, and the facts stay on the transfer and the return and in their events.
  2. **Triggers.** Recording a settlement, a leg's bank evidence (B49) or a person's correction attempt makes the work
     due at once; the resumer's pass (every `TREASURY_POSTING_RESUMER_INTERVAL`, default 30 s) takes it. A periodic pass
     also takes everything due by its backoff.
  3. **One instance per item.** Due work is found across tenants through a SELECT-only scan policy
     (`app.treasury_posting_scan`) and claimed in its tenant's transaction under a 2-minute lease (`lease_owner`: host,
     process and a random part per claim); an attempt is cut off at 90 s, inside the lease; the finish is fenced on the
     claim, so an instance whose lease lapsed records nothing. A nudge that arrives during an attempt is kept (the work is
     due again at once instead of after its delay). The downstream steps are idempotent anyway (general-ledger-svc on the
     transfer id, intercompany-accounting-svc on the journal, the return's `treasury-return:<id>`), and a person's Execute
     running at the same moment is fenced by the transfer's status.
  4. **What it runs.** A transfer: exactly Execute's steps after settlement (now one function both call), journal, pair,
     COMPLETED, as treasury's workload with the transfer's lineage and no accountable person (B50 3); the
     `ledger-posted` / `intercompany-paired` events name `system:treasury-svc:posting-resumer`. It never submits a
     payment. A return: the correction its last person ran (`correction_accountable_by`), repeated in their name once
     authorization-svc confirms they still hold `TREASURY_RETURN_CORRECT` on the paying entity; general-ledger-svc and
     intercompany-accounting-svc are told that person as the accountable actor (B48); the attempt is recorded as made by
     the resumer (`correction_attempted_by`) and accountable to the person (new `correction_accountable_by`, also on every
     person's attempt and in the `correction-blocked` / `reconciled` events). Q12: "persist verifier/accountable actor
     separately from service principal". A person whose grant was withdrawn, or a return with no person, waits.
  5. **Only as the workload.** For a tenant still forwarding a person's principal (`TREASURY_WORKLOAD_FORWARD_TENANTS`, or
     `TREASURY_WORKLOAD_IDENTITY=off`) the resumer does nothing (`forwarding_tenant`): there is no person to forward. Those
     transfers still wait for Execute, and are still alerted.
  6. **Backoff.** An outage (no envelope, a service or the period service not answering, authorization-svc down, a store
     error, a timeout, anything unknown) is retried after `TREASURY_POSTING_RETRY_BASE` (1 min) doubling to
     `TREASURY_POSTING_RETRY_MAX` (1 h), spread over the upper half of each delay; work held on something a person or
     another service must fix (`bank_value_date_required`, `leg_value_dates_differ`, `accounting_period_not_open`,
     `ledger_refused`, `intercompany_refused`, `workload_identity_refused`, `transfer_lineage_invalid`,
     `cross_entity_classification_mismatch`, `forwarding_tenant`) is looked at again every hour, so a fix is picked up
     without anyone pressing anything. A person's attempt starts a return's retries afresh. Each attempt's outcome, detail
     and time are on the row (`last_outcome`, `last_detail`, `last_attempt_at`, `attempts`).
  7. **Overdue alert.** A transfer still outstanding `TREASURY_POSTING_OVERDUE_AFTER` (default 24 h; interim, decision
     user 2026-12-26) after treasury recorded its settlement is alerted once (per settlement): a Warn log, the counter
     `treasury_posting_overdue_alerts_total`, and `treasury-transfer.became-posting-overdue` (schema 1.0.0, catalogued; a past-tense fact as ZS-EVENT-001 §5.1 requires; status, last outcome,
     attempts) from the outbox in the same transaction as the row's `overdue_alerted_at`, written once. The gauge
     `treasury_posting_overdue_transfers` counts them, alerted or not, until they complete. The clock starts when treasury
     recorded the settlement, not at the bank's settlement time: a settlement reported days late is not overdue before
     treasury could act; transfers already outstanding at migration count from their settlement. The alert notifies; the
     close is held by the transfer's close blocker (B49, financial-close TR-05c4). It runs even with the resumer off.
  8. **Switch.** `TREASURY_POSTING_RESUMER` `on` (default) or `off`, parsed strictly; off stops the attempts only. Every
     duration setting is at least 1 s and the retry maximum not below its base, or the service does not start.
  **Interim, reversible:** the 24-hour threshold; the retryable reasons; the backoff; the resumer on by default (it acts
  only for tenants on treasury's workload, which is off by default). **Not here:** an overdue alert for return
  corrections (they are listed in the recovery queue, `GET /v1/treasury/return-corrections`, with why); an operator
  endpoint to list the queue (read `treasury_posting_work`); LISTEN/NOTIFY for sub-interval latency.
  **Deploy:** migration 000038 backfills outstanding transfers and pending returns (a pending return's last person is its
  accountable person); its down is refused once the resumer has made a return correction attempt
  (`correction_accountable_by` is then the only record of the person it acted for). **Metrics:**
  `treasury_posting_resumer_attempts_total{kind,outcome}`, `treasury_posting_resumer_failures_total` (store errors and
  lost leases), plus the two above.
  Tests: the rules (`internal/domain/tr05b3_posting_resumer_test.go`); settings (`internal/config/tr05b3_posting_resumer_test.go`);
  the resumer's decisions, scheduling, waiting, failures, shutdown (`internal/postingresumer/resumer_test.go`); the steps
  it runs, a forwarding tenant, nothing left, each thing that stops it, a return retried in its person's name and every
  refusal before an attempt (`internal/handler/tr05b3_posting_resumer_test.go`); real Postgres: settlement and completion,
  leg evidence and a nudge during an attempt, the lease and fenced finish, overdue once with its event, return queueing
  and accountability, Go/SQL parity, every database guard, the application role under FORCE RLS, the backfill and the
  down (also as the owner) (`internal/store/tr05b3_posting_work_test.go`). Mutation checks: 98 mutants, 95 caught,
  3 equivalent (the return's status check, duplicated by the reason invariant; each overdue time filter alone, killed
  together); 6 first-run survivors closed.

- **B52. Every treasury refusal is an RFC 9457 problem document, and a Banking §4 condition carries its stable problem
  type (tracker TR-18b1; ZS-SVC-E-001 §4 "Errors", ZS-API-001 §12 and §33).** Before, errors were
  `{"error","message"}` with treasury's own codes as `application/json`, and none of §4's stable problem types appeared.
  1. **The document.** `application/problem+json` (`internal/problem`, written through the shared
     `identity-envelope/apicontract`) with §12's members: `type`, `title`, `status`, `detail` (the old `message`),
     `instance` (`urn:zoikosuite:problem:<request id>`), `code`, `request_id`, `correlation_id`, `retryable` (true for
     503, 429 and 504 only), plus `Cache-Control: no-store` and the `Zoiko-Request-Id`/`X-Request-Id` headers.
     `request_id` is the id treasury's own logs carry (chi's, which honours an incoming `X-Request-Id`). Every one of the
     300-odd refusals goes through it (`writeError` finds the request on the writer: `problem.Capture` is the innermost
     router middleware), and so do the envelope refusal (`envelope_incomplete`, its `violations` and `service` kept), the
     step-up refusal (`reason_codes`, `access_decision_id` kept), unknown routes (`route_not_found`) and wrong methods
     (`method_not_allowed`).
  2. **The codes are unchanged.** `code` is the same lower_snake_case code as before (§12: clients branch on it), and the
     pre-9457 `error` member still carries it, for the console's `readErrorDetail` and any caller not yet reading `code`.
     `message` is gone: its text is `detail`, which `readErrorDetail` already reads, and keeping both would print it twice.
     No service parses treasury's error bodies (financial-close-svc, banking-connector-svc and the payment adapter branch
     on the status only), so none changes.
  3. **§4 types.** The eleven types are one shared list for the Banking domain (`zoiko.io/contract/banking`,
     `ProblemType`: URI and fixed title per type), so every Banking service will publish the same type for the same
     condition. Following §12's own example (type `domain-validation`, code `invoice_tax_point_invalid`), the §4 type is
     the problem's `type` URI (`https://api.zoikosuite.com/problems/cash-source-stale`) and `code` stays the finer code.
     A refusal that is no §4 condition keeps its code's own type URI. Treasury's mapping, listed only where the code is
     that condition and nothing broader (interim, reversible: a later mapping changes only `type`):

     | `code` | §4 type |
     |---|---|
     | `source_account_unverified`, `target_account_unverified` | `BANK_ACCOUNT_UNVERIFIED` |
     | `cash_source_stale` | `CASH_SOURCE_STALE` |
     | `protected_fields_changed`, `transfer_type_revoked`, `fee_policy_not_active` | `TREASURY_AUTH_INVALIDATED` |
     | `prior_payment_unresolved` | `PAYMENT_OUTCOME_UNKNOWN` |
     | `leg_evidence_conflict` | `FINAL_STATE_CONFLICT` |

     Not mapped on purpose: `*_account_not_active` (a SUSPENDED or CLOSED account is not "unverified"),
     `inbound_credit_reversed` (a reversed credit evidences nothing; it is no conflicting final state),
     `payment_generation_superseded` (a resubmission, not a changed subject). The other six types are conditions of other
     Banking services (connections, statements, normalization, reconciliation, payment subject and callbacks).
  - **Not here (TR-18b2).** banking-connector-svc, bank-reconciliation-svc and the payment services still answer their
    own bodies; each moves onto the same document and the shared list, with its own mapping.
  - **Found and fixed.** `Dockerfile.dockerignore` left out `identity-envelope`, which the Dockerfile copies since
    TR-05d4c, so the image could not build; it now keeps `identity-envelope` and `_contract`.
  - **Not changed.** A few 503 refusals still put a store error's text in `detail` (`store_error`, as before in
    `message`); a separate change, since the text is also what operators read today.
  Tests: the shared list against §4's own list and order, URIs and titles (`_contract/banking/problems_test.go`); every
  §12 member, the request ids through wrapping writers, retryable, extra members never replacing the contract, unknown
  routes and methods, the mapping exactly as above, every mapped code written by a handler and every written code
  lower_snake_case (`internal/problem/problem_test.go`); the envelope refusal (`internal/envelope/tr18b_problem_test.go`);
  refusals through the real routes, a §4 type replacing the code's own, an outage retryable, the step-up members
  (`internal/handler/tr18b_problem_test.go`). Mutation checks: 28 mutants, 28 caught (2 first-run survivors closed: a
  §4 type equal to the code's own URI, the step-up members).
- **B53. Treasury reads a downstream refusal's code and sentence from a problem document too (tracker TR-18b2c,
  payment-initiation-adapter B19).** `readAnswer` (the BNK-06, ledger, intercompany and return-correction calls) decoded
  only `error` and `message`. BNK-06 now refuses with an RFC 9457 document (`code`, `detail`, with `error` equal to `code`),
  and before that put the sentence in `error` with the code beside it. The code is now `code`, then `error`; the sentence
  `detail`, then `message`; members are read one by one, so one of another type (a numeric `code`) loses only itself.
  general-ledger-svc's `{"error","detail"}` now also yields its detail in the logged and wrapped refusal; the codes it
  matches on (`posting_rule_ambiguous`, `source_event_conflict`) are read as before. Behaviour still depends on the status
  only. Tests: `internal/clients/tr18b2c_problem_answer_test.go` (problem document, the pre-B19 adapter body,
  error/message, error/detail, a numeric code, detail over message, an empty code, not JSON).
- **B54. A transfer is approved and released only against banking-connector-svc's certified bank and rail calendar, and
  records the profile each relied on (tracker TR-15b4b; CTO directive ZS-FIN-CTO-003 Q4; banking-connector B19;
  migration 000039).** Q4: "Before a certified versioned bank/rail calendar exists, allow drafts only, never real
  dispatch. Banking-connector-svc owns timezone, holidays, cut-offs, value-date eligibility ... Check at approval and
  dispatch. Distinguish requested value date from execution date; some rails cannot guarantee value date." Acceptance:
  "Unknown calendar, stale profile, unsupported date, holiday or missed deadline refuses; no silent roll forward." Before,
  B43/B44 refused every release with `cutoff_unverified` and approval checked no calendar.
  1. **The question.** treasury asks `GET /v1/banking/rail-calendars/eligibility` (banking B19) about the paying bank
     (the source account's `bank_identifier`, trimmed), the transfer's currency and its value date, as itself
     (`X-Source-Channel: system`, no principal: the approver is not the reader of Banking's calendar), with the request's
     correlation id; 3 s, retried on a network error or 5xx, circuit breaker (`clients.RailCalendarHTTPClient`,
     `BANKING_CONNECTOR_SERVICE_URL`). treasury decides nothing about dates itself: the value date is the execution
     date, and a refused date is never moved.
  2. **Approval** of a PENDING_APPROVAL transfer: the store's own refusals that need no call come first
     (`self_approval_forbidden`, `value_date_passed`); then the date must be eligible and its value date guaranteed (a
     future date is fine). The profile id and content digest that answered are written with the approval
     (`approval_rail_profile_id/_digest`) and are on `treasury-transfer.approved` (schema 1.1.0, with `value_date`).
     Any other status asks nothing (the store refuses it as `invalid_transition`).
  3. **Release** (Execute, after the type register and the fee policy, B44/B46): the approval must have bound a calendar
     (else 409 `rail_calendar_not_bound`: approved before this row or around the service; cancel and raise it again);
     then the calendar is asked again and the date must be eligible, **due today in the rail's time zone** (before its
     cut-off; banking's clock) and guaranteed. The profile in force now is written with the submission
     (`dispatch_rail_profile_id/_digest`, atomically with the status) and is on `treasury-transfer.submitted` (1.1.0).
  4. **Answers** (RFC 9457, B52): a calendar refusal is 409 `rail_<reason>` (`rail_calendar_unknown`,
     `rail_calendar_ambiguous`, `rail_date_not_covered` (the stale-profile case), `rail_date_in_past`,
     `rail_non_business_day` (weekend, closure or holiday, named), `rail_cutoff_passed`, `rail_cutoff_unresolvable`);
     409 `execution_date_not_today` (eligible, not today rail-local: released on that date); 409
     `value_date_not_guaranteed`; 409 `rail_calendar_not_bound`; 503 `rail_calendar_unavailable` (no answer, a non-200, an
     answer not about the question asked, an eligible answer naming no profile, or a reason treasury does not know:
     nothing is approved or released). With no calendar wired, or no value date or bank identifier to ask about, 409
     `cutoff_unverified` as before. Read models: `GET .../approval` and `.../execution` show `rail_calendar` (null when
     none).
  5. **Database** (migration 000039, trigger `trg_guard_treasury_transfer_rail`): the move into APPROVED needs a non-blank
     approval pair (23514 `transfer_approved_rail_calendar`) and the move into SUBMITTED a non-blank release pair (23514
     `transfer_submitted_rail_calendar`); otherwise neither pair changes, and an insert carries none. A resubmission
     (RETURNED -> PENDING_APPROVAL) is a fresh maker-checker cycle: like the checker, authorizer and attempt id, both
     pairs are cleared, and the database requires it (23514 `transfer_pending_rail_calendar_cleared`); each cycle's pairs
     stay on its events. Rows approved or released before 000039 keep NULL; only the moves are checked. Down is refused
     once a transfer records a calendar.
  **Interpretations a reviewer may reverse (interim, not business policy):** (a) the release is decided by the profile
  in force now, which may have superseded the approval's (a republished holiday list); both are recorded. Requiring the
  same profile would block every release after any republication. (b) A rail that cannot guarantee the value date is
  refused at approval and release (fail closed) until Treasury decides how such a payment may go (Q4 names the case and
  gives no rule). (c) The calendar is keyed by the paying bank and the transfer currency; a route or rail choice per
  transfer is not modelled.
  **Known limitation (resolved by B55, TR-15b4c):** treasury's own UTC bounds (B43: not before the value date's UTC day;
  `value_date_passed` after it) stayed an outer guard, stricter than the rail's local day. A rail east of UTC is released only from UTC midnight
  of the value date (Asia/Tokyo: not before 09:00 local); after UTC midnight a same-day value date counts as passed for a
  rail west of UTC (America/New_York: from 19:00 local), which matters only for a cut-off later than that. Fail closed,
  never early; replacing the UTC bounds with the rail-local day is tracker TR-15b4c.
  **Not covered:** payments other services send through BNK-06 (payment-run-svc, payroll-run-svc,
  accounts-receivable-svc) do not pass treasury's Execute and do not ask the calendar yet: tracker TR-15b4d, for their
  owners.
  **Deploy:** treasury needs `BANKING_CONNECTOR_SERVICE_URL` (default `http://banking-connector-svc:8145`, the compose
  address) and banking-connector-svc with B19 and its certified profiles; until Banking certifies a profile for a bank
  and currency, its transfers stay drafts or pending (`rail_calendar_unknown`: Q4 "allow drafts only"). Approved
  transfers from before this release need cancelling and raising again (`rail_calendar_not_bound`). **Rollback:** the application and migration 000039 go back together (the
  older build approves without a calendar, which the trigger refuses); down is refused once any transfer records a
  calendar, after which fix forward. **Frontend:** approval
  and Execute can answer the codes in 4 (show the calendar's reason and detail; `execution_date_not_today`: show when it
  can go; `rail_calendar_unavailable`: retry later); the approval and execution views can show the calendar profile.
  Runbook: `docs/runbooks/tr15b4-rail-calendars.md` (treasury section).
  Tests: `internal/domain/tr15b4_rail_calendar_test.go` (every decision and its order, each refusal reason and code, a
  blank profile, message composition), `internal/clients/rail_calendar_test.go` (path, query, system channel with no
  principal, correlation id, decode, non-200 / not JSON / empty / oversized / unreachable / cancelled, 5xx retried),
  `internal/handler/tr15b4_rail_calendar_test.go` (approval asks the trimmed bank and binds; each refusal and its code;
  nothing to check asks nothing; self-approval, passed date and a non-pending transfer ask nothing; release asks again,
  records the profile beside the approval's; not due, cut-off, holiday, stale, not guaranteed, unavailable, unbound or
  half-bound approval, type checked first, no calendar; read models), `internal/store/tr15b4_rail_calendar_store_test.go`
  (unbound or half-bound approval and release refused and nothing changes; both bind; events carry the calendar and
  value date; a resubmission clears and rebinds, events keep both cycles; raw SQL: every trigger rule alone, with
  controls; 000039 down refused, then down/up/up with FORCE RLS kept). Existing tests approve and release through stand-in
  calendars (`storeTestRail`, `eligibleRail`, `allowDispatch`). Mutation checks: 63 mutants, 62 caught; the first pass
  left a non-200 answer that decodes as a decision and a release with half a calendar untested (both added). The one
  survivor is equivalent (checking the due date only for a guaranteed rail: a non-guaranteed one is already refused).
- **B55. A value date is a day in the paying rail's own time zone: the rail calendar's today decides approval and
  release, and treasury refuses without asking only a date no time zone is on (tracker TR-15b4c; CTO directive
  ZS-FIN-CTO-003 Q3, Q4).** Q4: "Banking-connector-svc owns timezone ... Check at approval and dispatch"; Q3: "Manual
  distinct executor releases only within certified dispatch window." Before, treasury judged "today" by the UTC day
  (B43, TR-15) in front of the calendar (B54), so a rail east of UTC could not release before UTC midnight of its value
  date (Asia/Tokyo: 09:00 local), and a same-day date counted as passed from UTC midnight for a rail west of UTC
  (America/New_York: from 19:00 local in winter, 20:00 in summer).
  1. **The zone bounds** (`domain.ValueDatePassedEverywhere`, `ValueDateNotReachedAnywhere`, `IsTodaySomewhere`). Civil
     time in use runs from UTC-12 to UTC+14, so a date is today somewhere from 10:00 UTC the day before until 12:00 UTC
     the day after (50 hours). Outside that window no rail can be on the date, and treasury refuses without asking:
     409 `value_date_passed` (past everywhere: create and amend 400, approval, execute) and 409 `value_date_not_reached`
     (not yet today anywhere: execute). They replace the UTC-day checks (`ValueDatePassed`, `ValueDateNotReached`, removed).
  2. **Inside the window the calendar decides**, in the rail's zone (banking B19): at approval, eligible (a date past
     rail-local is 409 `rail_date_in_past`); at release, due today rail-local (else 409 `execution_date_not_today`, or
     `rail_date_in_past`). So a Tokyo payment for the 15th is released from 00:00 Tokyo time (15:00 UTC on the 14th), and
     a New York one until 24:00 New York time (04:00 UTC on the 16th in summer).
  3. **The calendar's today is checked**, now that it decides: an eligible answer's `local_date` must be a real date that
     is today somewhere by treasury's clock (else the two clocks disagree), not after the date asked about, and
     `due_today` exactly when it is that date; otherwise the answer is no answer (503 `rail_calendar_unavailable`) and
     nothing is approved or released.
  4. **One instant.** The handler reads its clock once per request (`Handler.WithClock`, default `time.Now`): the zone
     bounds, the calendar's answer check, the store's backstop (new `ApproveTreasuryTransferParams.At`; zero means now)
     and the execution date use the same instant.
  5. **Drafts.** Create and amend ask no calendar (Q4 "allow drafts only"), so they keep a date that is still today
     somewhere (before: refused from UTC midnight); the approval asks the rail's calendar.
  **What did not change:** the codes; the execution date sent to BNK-06 (the value date, compared as a date by the
  adapter, which has no clock check); a transfer with no value date (before TR-15) still asks nothing and is refused
  `cutoff_unverified`.
  **Interpretation a reviewer may reverse:** the window is the zones in use (UTC-12 to UTC+14), not the rail's own zone
  (treasury does not keep the rail's zone: Banking owns it); inside it, a transfer without a calendar answer is never
  approved or released, so the window only decides which dates are worth asking about.
  **Deploy:** nothing to configure. **Frontend:** the same codes, at new times: `value_date_passed` and
  `value_date_not_reached` mean no time zone is on the date; `rail_date_in_past` and `execution_date_not_today` mean the
  paying rail's zone is not. Show the rail's time zone and cut-off beside the value date (ZS-FIN-CTO-003, front end:
  "value date, time zone/cutoff").
  Tests: `internal/domain/tr15b4c_value_date_zones_test.go` (each bound to the second at UTC+14 and UTC-12, a clock read
  in another zone, empty, unreadable and malformed dates), `internal/domain/tr15b4_rail_calendar_test.go` (no, unreadable
  or implausible local date; eligible though past rail-local; due today on another day; not due on its own day),
  `internal/domain/tr15_transfer_subject_test.go` (create keeps the date until 12:00 UTC the day after),
  `internal/handler/tr15b4c_day_boundaries_test.go` (real zones through the production policy at fixed instants: Tokyo
  released before UTC midnight, not before its own; New York released and approved after UTC midnight, refused after
  its own; nothing asked outside the window; London on the UTC day; the store given the calendar's instant; create and
  amend; every inconsistent today 503),
  `internal/store/tr15b4_rail_calendar_store_test.go` (the store's bound at the approval's instant, to the second).
  Existing tests whose "passed" date was the UTC day before now use two days before; the approval stand-in calendar
  answers with a real today. Mutation checks: 46 of 46 caught (the first pass left the handler not passing its instant
  to the store and amend reading the wall clock; closed by the approval and amend cases above).
- **B56. An FX exposure is measured against the legal entity's functional currency from REF-01, names the currency it
  is reported in, lists what it covers and says what it was translated at (tracker TR-17b1; ZS-SVC-E-001 BNK-10;
  decision request T15a, T15b facts only, T15e, T15f label only).** BNK-10 takes "reporting currency" as a business
  input and resolves "functional currency; monetary/non-monetary classification where relevant; approved
  spot/forward/reference rates" itself; the Service Requirements catalogue's provenance class S: "Client may request
  context but cannot override result". Before, the caller's `functional_currency` stood in for the functional currency,
  so nothing refused an exposure in the entity's own currency, and a snapshot did not say what it covered or what rate
  basis it used.
  1. **Functional currency from REF-01** (`internal/ref01`): tenant-entity-registry-svc `GET /v1/entities/{id}`, the
     entity's `default_currency_code` (the Canonical Data Model's "Default functional currency") and its
     `record_version`. Asked after authorization on every exposure route (live view, scenario, calculate, refresh), and
     never cached. An exposure in that currency: 422 `not_a_foreign_currency`, with nothing read or stored. No such
     entity in the tenant (404 `NOT_FOUND`, or a record of another tenant or entity): 422 `legal_entity_not_found`.
     Registry down, refusing, or answering something unusable (no version, a currency that is not three capitals): 503
     `functional_currency_unavailable`, never the caller's currency in its place. Five failures in a row open a breaker
     for 10 s; a not-found is an answer, not a failure.
  2. **Reporting currency.** `reporting_currency` (query or body) is the currency the figures are translated into.
     `functional_currency`, its former name, is still accepted with the same meaning, so no caller breaks. Both sent and
     different: 400 `conflicting_fields`; neither: 400 `missing_fields`; a calculation's currencies must be three capital
     letters: 400 `invalid_currency`. Snapshot reads (latest, as-of, maturity profile) accept either name without the
     format check, so a snapshot stored before stays readable. The column `functional_currency` and the event field keep
     their meaning (the reporting currency); responses and events add `reporting_currency` with the same value, and
     `entity_functional_currency`, `entity_functional_currency_source` (`REF-01`) and `entity_functional_currency_version`.
  3. **Coverage** (`domain.FXCoverage`): every source class BNK-10 names, in a fixed order. BANK_BALANCE, RECEIVABLE and
     PAYABLE are `COUNTED`, classified `MONETARY` by ACC-10 control type (`CONTROL_TYPE_BANK`, `_AR`, `_AP`: the rule
     general-ledger-svc migration 000021 applies); OBLIGATION, INTERCOMPANY, LOAN and FORECAST are `NOT_INTEGRATED`, each
     with its reason. Facts only: which classes are material, and so whether a snapshot missing one may be published, is
     decision T15b; publication is unchanged.
  4. **Obligations leave the FX population.** obligations-svc records carry no amount and no currency, so they were
     counted at 0, and an obligations-svc outage made every FX exposure 503. FX exposure now reads AR and AP only
     (`Clients.GetFXExposureFlows`); the liquidity forecast still reads obligations and still fails closed on them. A flow
     of a class the coverage does not count is refused (503), never counted unlisted.
  5. **Rate basis**, with its sentence: `REF03_SPOT` (registry mode), `TREASURY_RECORDED` (treasury's own `fx_rates`,
     which have no rate type), `IDENTITY` (exposure currency = reporting currency: nothing translated, no rate asked
     for) and, on a scenario's hypothetical side, `HYPOTHETICAL` (never stored). Every bucket is translated at today's
     rate, and the sentence says "this is not a forward valuation" (T15f: forward rates wait for that decision).
  6. **Stored and shown.** Migration 000040 adds the five basis columns to `fx_exposure_snapshots`. A CHECK makes them
     all present or all NULL, and when present: a REF-01 currency of three capitals that is not the exposure currency, a
     non-empty coverage array, a known rate basis, `IDENTITY` exactly when nothing was translated. A BEFORE INSERT
     trigger requires them on every new snapshot; a BEFORE UPDATE trigger makes them immutable. Rows written before keep
     NULL, because nothing is backfilled (a guessed functional currency would be lineage nobody recorded); they read,
     publish and are superseded as before. Down refuses while any snapshot records a basis. Lineage and the maturity
     profile show the basis; `fx-exposure.calculated` carries all of it; `became-stale` and `published` carry
     `reporting_currency` and `entity_functional_currency` (empty on a snapshot from before).
  7. **Startup.** treasury's mTLS identity is provisioned whenever `TENANT_REGISTRY_MTLS_URL` is set (or
     `AUTHZ_MTLS_ENABLED`), no longer only when `FX_RATE_SOURCE_MODE` is not `off`: every FX exposure reads the registry
     (`cmd/server/registry.go`). REF-01 and REF-03 share one registry client, each read bounded by
     `FX_RATE_REGISTRY_TIMEOUT`.
  **Interpretations a reviewer may reverse:** the treasury view follows the entity default even where a parallel book's
  functional currency differs (the Canonical Data Model; the Controller is asked to confirm, T15a); an entity's status
  does not block an exposure; `functional_currency` is kept as an alias rather than renamed (no consumer found: no
  frontend screen calls the FX routes and no service reads the events); obligations are removed rather than counted at
  0; a stored `IDENTITY` snapshot whose entity currency is its exposure currency can no longer be refreshed (it is not a
  foreign exposure).
  **Deploy:** migration 000040 (additive). Outside local the registry's identity gate needs `TENANT_REGISTRY_MTLS_URL`
  (compose sets it); without it every FX exposure answers 503 `functional_currency_unavailable`. With that URL set the
  service now provisions its mTLS identity at startup even with rates `off`, so mtls-management-svc must be reachable
  (compose: treasury waits for authorization-svc, which waits for it). **Frontend:** no screen calls the FX routes yet.
  When one does: send `reporting_currency`; show the entity's functional currency, the coverage (each `NOT_INTEGRATED`
  class with its reason) and the rate basis sentence beside the figures; handle 422 `not_a_foreign_currency` and
  `legal_entity_not_found`, 503 `functional_currency_unavailable`, 400 `conflicting_fields` and `invalid_currency`.
  Tests: `internal/ref01/entities_test.go` (headers, path escaping, UUIDs compared case-blind, every not-found and
  unusable answer, oversized body, unreachable, the breaker and its cooldown, a not-found not tripping it),
  `internal/domain/tr17b1_fx_basis_test.go` (coverage order, content and a fresh copy each call; counted categories;
  currency form; basis sentences), `internal/clients/tr17b1_fx_flows_test.go` (AR and AP only, obligations never asked,
  the liquidity forecast still failing closed on them), `internal/handler/tr17b1_fx_basis_test.go` (the basis in each
  response, REF03_SPOT, IDENTITY with no rate asked, `not_a_foreign_currency` on all four routes with nothing read or
  stored, every registry answer on all four routes, 403 on all four with the registry not asked, the parameter matrix,
  the snapshot stored with its basis and shown in refresh, lineage and maturity profile, snapshots from before readable
  by either name, the scenario's two bases, uncounted flow classes refused), `internal/store/tr17b1_fx_basis_test.go`
  (round trip; the calculated, became-stale and published events, one from before naming no functional currency; eleven missing or inconsistent bases refused, the CHECK from raw SQL, each
  column immutable while publishing still works, a row from before readable, publishable and superseded, down refused
  then down and up), `cmd/server/registry_test.go` (identity provisioned for either peer, whatever the rate mode; the
  registry client's URL, timeout and copied identity). Existing tests give their stand-in the REF-01 answer and their
  sample calculations a basis; the events stay schema 1.0.0 (fields added, none changed, as TR-17 did). Mutation checks:
  46 of 46 caught (the first pass left three uncaught: the calculation and scenario asking the registry before
  authorization, closed by the 403 case on all four routes; the startup condition, closed by moving it into
  `cmd/server/registry.go` with its test; `entity_functional_currency` on the became-stale and published events, closed
  by the event cases above).

## mTLS to tenant-entity-registry-svc (2026-11-28)

REF-01 and REF-03 reads can go to the registry's mTLS listener with this service's own
client identity. The identity is provisioned from mtls-management-svc with the
service's bootstrap token (`MTLS_BOOTSTRAP_TOKEN_PATH`, header
`X-Mtls-Bootstrap-Token`, register M-01): the earlier client sent no token and
would have been refused. It is provisioned when `AUTHZ_MTLS_ENABLED` is on, or
when `TENANT_REGISTRY_MTLS_URL` is set (since TR-17b1, B56, whatever
`FX_RATE_SOURCE_MODE` is: every FX exposure reads the entity's functional
currency there); failing to provision then stops the service. docker-compose sets the mTLS URL,
the token volume (`mtls-bootstrap-keygen` issues the token) and adds the
service to the registry's `MTLS_ALLOWED_CLIENTS`. Tests:
`internal/mtls/bootstrap_test.go`, `cmd/server/registry_test.go`.
