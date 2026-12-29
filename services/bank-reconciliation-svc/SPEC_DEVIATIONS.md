# Spec deviations — bank-reconciliation-svc (BNK-05)

Governing document: `ZoikoSuite_Banking_Cash_Treasury_Detailed_Service_Specifications_v1_0.docx`,
§7 "BNK-05 — Bank Reconciliation", its statement of purpose ("Reconcile bank
statement activity and balances to authoritative ledger/subledger/payment/
receipt populations with reproducible matching, exceptions and close-gate
certification"), the §4 shared command/error/state contract, the §2 invariants
5, 6, 9, 10, 11, 12 and 19, the §3 authority row ("BNK-05 | Bank-to-book
match/exception/certificate state | Ledger edits, payment finality, tolerance
self-waiver"), the §5 entity table (`BankReconciliationRun`, `BankMatchGroup`,
`BankReconciliationCertificate`), the §7 events line, and the §12 negative-path
tests for BNK-05. First survey of this service against the spec (2026-10-22).

Citation check: every BNK-05 line cited in the review request was compared with
the docx text. The purpose, commands, queries, state model, permissions,
segregation-of-duties rule, events, failure/degradation semantics, evidence
line and the four minimum negative paths match the document exactly. The only
differences are presentational: the docx tables are flattened into
pipe-delimited text in the extracted copy, and the BNK-05 page itself does not
print the section number (§7 is the section that contains it). One nuance: the
BNK-05 page says "Result status (balanced/material exception) remains
orthogonal". It does not literally name a third, separate "certification"
dimension. The three-dimension check below is a design comparison with
`financial-control-svc`, not a quoted BNK-05 requirement.

Overall: the core of a reconciliation run is present — run/policy/certificate
tables, a frozen bank-side population with a hash, count and total, versioned
policies, a maker-checker manual-match path, line-level exact journal/canonical
verification, an append-only certificate, a financial-close period check and
an outbox event set. Roughly 55% of the named surface is present in a
defensible form. The material gaps are that reconciliation is **one-sided**
(no book/ledger/payment population and no balance reconciliation, A1), there is
no `BankMatchGroup` (A2), automatic matching is caller-sourced and has no
matching rules or matching tolerance (A3), half the named queries and four of
the eight lifecycle states are missing/unreachable (A4/A5), the legacy
`CompleteStatement` path is a weaker second certification path (A7), and late
data is not detected after freeze/certification (A8). The service is not yet a
complete BNK-05 control.

## What this pass changed

These are closed in this change and covered by the tests named below.

- **Complete certifier independence.** `CertifyRun` now gathers the run
  creator, the population freezer, every `matched_by_principal_id` in the
  frozen population and every retained `proposed_by_principal_id`, and applies
  `domain.CheckCertifierIndependence` (the `reconciliation-engine-svc`
  pattern) to the complete preparer set. Before, only matchers were checked, so
  a run creator, population freezer or manual-match proposer could certify.
  Tests: `TestCertifyRun_RunCreatorCannotCertify`,
  `TestCertifyRun_MatchProposerCannotCertify`, and the pre-existing
  `TestCertifyRun_RejectsSelfCertification`.
- **Every non-`MATCHED` included line is unresolved.** Certification now
  counts `status <> 'MATCHED'`, so `EXCEPTION` and `PENDING_CONFIRMATION`
  block when the threshold fails; previously only `UNMATCHED` was counted, and
  a run could certify with an exception or an unapproved proposal outstanding.
  Test: `TestCertifyRun_CountsExceptionAndPendingAsUnresolved`.
- **The unresolved-amount tolerance is pinned and enforced.** Migration
  `000014_run_unresolved_amount` adds `max_unresolved_amount` and
  `policy_currency` to `reconciliation_runs` and backfills them from each
  run's bound policy. `BindPolicy` pins them; `SupersedeRun` copies them;
  `CertifyRun` enforces the absolute unresolved exposure in the pinned
  currency. A run with unresolved lines in another currency is refused with
  `ErrUnresolvedExposureUnassessable` / HTTP 422
  `unresolved_exposure_unassessable` rather than assumed within tolerance.
  Before, the policy carried `max_unresolved_amount` but the run had nowhere
  to pin it and certification never applied it, so one enormous exception
  could pass a count/per-cent check. Tests:
  `TestCertifyRun_EnforcesMaxUnresolvedAmount` (blocked, within, other
  currency) and `TestCertifyRun_UnresolvedExposureUnassessable_Returns422`.
- **Policy widening is checked against every active bound run.** `CreatePolicy`
  now loops all active runs for the legal entity and refuses a new policy that
  widens count, per-cent **or amount** against any of them, and refuses a
  currency change while a run is bound. Before, it compared only the newest
  bound policy, and ignored the amount entirely. Tests:
  `TestCreatePolicy_WideningCheckedAgainstEveryActiveRun`,
  `TestCreatePolicy_WideningChecksUnresolvedAmount`, and the pre-existing
  `TestCreatePolicy_WideningBlockedWhenRunActive`.
- **Freeze and bind-policy are authorized.** `FreezePopulation` and
  `BindPolicy` now require `BANKREC_RUN` against the run's own legal entity.
  Before, any authenticated principal could freeze the population that would
  be certified or pin the thresholds. Tests:
  `TestFreezePopulation_AuthorizationDenied_Returns403`,
  `TestBindPolicy_AuthorizationDenied_Returns403`.
- **Concurrent certification is serialized.** `CertifyRun` takes `FOR UPDATE`
  on the run row before reading its status, so racing certifiers replay one
  certificate instead of one losing on the certificate unique index. Test:
  `TestCertifyRun_ConcurrentCallsProduceOneCertificate`.

Migration 000014 is additive; its down migration drops only the two new
columns. No existing row is rewritten except the backfill from its already-bound
policy.

## Cross-service fix: canonical reads now carry the principal (2026-10-24)

This closes banking-connector-svc's `SPEC_DEVIATIONS.md` C2. The defect was
in this service's client.

- **The defect.** `banking.HTTPClient.GetCanonicalTransaction` sent only
  `X-Tenant-Id` to banking-connector-svc's
  `GET /v1/banking/canonical-transactions/{id}`. That handler requires
  `X-Principal-Id` and answers 401 without it, and this client maps every
  non-200 to `ErrUnavailable`.
- **The impact.** Every canonical-transaction verification failed closed as
  503 `banking_connector_unavailable`, or as an auto-match skip reason
  "banking-connector-svc unavailable". It failed in any deployment where no
  gateway injected the header on an internal call. Four entry points were
  affected: `MatchStatementLine`, `ProposeMatch`, `ConfirmMatch` and
  `RunAutomaticMatching`. Each had already resolved the principal before
  calling `verifyCanonicalMatch`; it was simply never passed on.
- **Why tests missed it.** No handler test reached the canonical path: every
  test router passed `nil` for the banking client. The `stubBanking` double
  didn't satisfy `banking.Client` and was never wired in. The client test
  asserted only the tenant header.

**What changed.**

- `banking.Client.GetCanonicalTransaction(ctx, tenantID, principalID,
  transactionID)`: the principal is a required argument. An empty tenant or
  principal fails closed before any request is sent.
- `verifyCanonicalMatch` takes the principal, and all four call sites pass
  the one they resolved. `ConfirmMatch` passes the checker's own principal.
- The client sets headers with the vendored `envelope` constants, matching
  `envelope.Resolver`'s outbound call rather than introducing string
  literals:
  - `HeaderTenantID` and `HeaderActorSubjectID`;
  - `HeaderCorrelationID` and `HeaderRequestID`, propagated from the inbound
    envelope on the context;
  - `HeaderSourceChannel = system`.
- **Why the full envelope.** The connector in
  `ZS_ENVELOPE_ENFORCEMENT=strict` refuses a read without correlation and
  request ids, which a run against the real binary confirmed. This service's
  own write-strict envelope policy already requires both on every match POST,
  so they are always present to propagate in production.
- The dead `stubBanking` double was removed from `handler_test.go`.

**Tests.**

- `internal/handler/canonical_principal_test.go` covers all four entry
  points. It uses the real `banking.HTTPClient` against a server that refuses
  a principal-less read the way the connector does. It asserts the forwarded
  principal is the caller's own, and that correlation id propagates.
  - Negative control: with the principal header line removed, all four
    entry points and the correlation test fail (503, or the auto-match skip).
- `internal/banking/client_test.go` asserts the principal and channel
  headers, and `TestGetCanonicalTransaction_NoPrincipal_FailsClosedWithoutCalling`
  covers the empty-principal case.
- `internal/handler/connector_e2e_test.go` (integration tag; it runs only with
  `BANKING_CONNECTOR_E2E_URL` and `BANKING_CONNECTOR_E2E_DATABASE_URL` set) is
  the cross-process test. It seeds a canonical transaction into a real
  banking-connector-svc database and drives this service's real handler and
  client against the running connector binary. Results:
  - Pre-fix client: fails with 401, and the match returns 503.
  - Fixed client: passes against the connector in both `write-strict` and
    `strict` mode.

No migration. A1 (the one-sided book population) and the other A-items are
unchanged by this fix.

## A. Not implemented / weaker than the spec

- **A1. Reconciliation is one-sided: there is no book/ledger population and no
  balance reconciliation. — Closed: BOOK population 2026-12-01 (BR-02a),
  reconciling items 2026-12-01 (BR-02c), balance reconciliation 2026-12-02
  (BR-02b).** Balance, now: a run frozen from BNK-03 also freezes the
  statement's opening and closing balances (opening + frozen lines = closing
  is checked first, exactly) and the GL cash account's balance at the
  statement date (general-ledger-svc `account-balances`, as the freezer), on
  the append-only population (migration 000023). Certification requires
  "statement closing balance = book cash balance +/- approved reconciling
  items" exactly (ZS-CONTROL-001 §14), checked last so earlier refusals keep
  their reasons; the certificate and `run.certified` record the result
  (`PASS` / `PASS_WITH_APPROVED_EXCEPTIONS`), both balances, the open items
  and the zero difference. `GET /v1/reconciliation-runs/{run_id}/balance-proof`
  shows the same computation before certifying. Tests:
  `internal/store/balance_proof_pg_test.go` (the duplicate posting outside the
  day's window that only the balance catches, exactness to 0.001, pending vs
  approved items, carried-forward items, superseded runs' items, certifying an
  older day after a newer one, legacy, other currencies, freeze without
  evidence, refusing down migration), `internal/bankpop/client_test.go`
  (statement identity), `internal/bookpop/balance_test.go`,
  `internal/handler/balance_proof_handler_test.go`; mutation checks on the
  gate, the approved-only rule, the superseded-run filter, the
  cleared-by-this-run exclusion and the statement identity. BOOK population,
  as of BR-02a:
  `FreezePopulation` also freezes the BOOK side, every general-ledger posting on
  the run's GL cash account dated the statement date, read through
  general-ledger-svc's `account-postings` control population (new
  `date_from`/`date_to` window) with the contract's caller rules enforced
  (`internal/bookpop`): watermark and declared totals required and stable,
  totals tied to the records, every record in the requested account and date,
  fail closed otherwise. It is stored with count, exact total, hash, the GL
  watermark and the source query (migration 000019, `population_sides` = 2,
  `reconciliation_book_population_lines` append-only). Certification counts a
  book item whose journal is not the counterpart of a MATCHED bank line as
  unresolved, in the count and in the exposure, so an entry that exists only in
  the books (a duplicate posting, an uncleared cheque) blocks like an unmatched
  bank line. A bank-only population (frozen before this) can't be certified
  (`book_population_required`, reperform the run). Tests:
  `internal/store/book_population_pg_test.go`, `internal/bookpop/client_test.go`,
  `internal/handler/book_population_test.go`; a mutation check (removing the
  book rule) made the scenario tests fail. Still open: opening/closing balances
  and the balance proof (BR-02b); declaring an outstanding item (deposit/cheque
  in transit) with an expected clearing date instead of absorbing it in the
  tolerance (BR-02c); payment/receipt populations (AR/AP cash facts) as further
  sides. **Reconciling items: closed 2026-12-01 (BR-02c).** An unmatched book
  item can be declared a timing difference (`DEPOSIT_IN_TRANSIT` /
  `OUTSTANDING_PAYMENT`, sign-checked) with an expected clearing date, reason
  and evidence; another principal approves or rejects it; an approved item
  explains its book item at certification, which records the count and exact
  total relied on; a later run's certified match of the journal clears it
  (migration 000020, `internal/store/reconciling_item_pg_test.go`; mutation
  check done). Also fixed in BR-02c: BR-02a had added matched book items to
  the certificate's `matched_line_count`, over-reporting it
  (`TestBookSide_CertificateCountsMatchedBankLinesOnly`). Original finding, as
  surveyed: `FreezePopulation` reads only `statement_lines`
  for the run's bank account and date. `verifyJournalMatches` verifies one
  caller-supplied journal at a time and only when a match is attempted; there
  is no ledger cash population, no payment/receipt population, no opening or
  closing balance, no book-side hash/count/total, and no balance
  reconciliation. The spec's purpose says "activity **and balances** to
  authoritative ledger/subledger/payment/receipt **populations**"; invariant 9
  says "Bank reconciliation certifies populations, not merely matching totals";
  the required inputs name ledger cash entries, payment/receipt facts and
  opening/closing balances. A bank-only population can certify while the book
  side is missing an equal and opposite item, because the book side was never
  enumerated. This is the largest gap and the reason the service cannot yet
  satisfy the "populations differ" half of negative path #1. *Why it was not
  fixed here:* it needs a population client/contract for ledger and payment
  facts, a two-sided snapshot schema and a balance-reconciliation rule. It is
  not a local patch. The proven shapes are `financial-control-svc`'s
  `control-population-contract.md` and `reconciliation-engine-svc`'s
  `population_snapshots` / sealed certification manifest.

- **A2. There is no `BankMatchGroup`; exact/partial/manual match state is
  collapsed into one line's columns.** The §5 entity table gives BNK-05
  authority over `BankMatchGroup` — "exact/partial/manual match and evidence".
  This service has no match-group table. A `statement_lines` row carries at
  most one `matched_journal_id` or `matched_transaction_id` (plus the
  proposal columns). Consequences:
  - ~~no many-to-one, one-to-many or split matches~~ — **partially closed
    2026-10-31** on the journal path only (migration 000015,
    reconciliation-intelligence-svc's A2b part 2: "one payment booked as two
    journals"). `ProposeMatch`/`propose-match` now also accepts
    `journal_ids` (2–`MaxMatchJournals`, currently 10): every named journal
    is independently verified against general-ledger-svc (FINALIZED, correct
    legal entity, touches the line's cash account) and their combined net
    movement, not any one alone, must equal the line's signed amount
    exactly. The allocation — each journal's own verified net — is recorded
    in the new `statement_line_matched_journals` table ("explicit
    allocation" per ZS-CONTROL-001 §10), append-only once the parent line
    reaches MATCHED. `ConfirmMatch` re-verifies the whole set, not just that
    it was once true. The scalar `matched_journal_id`/`proposed_journal_id`
    columns stay NULL for a multi-journal match; a reader must check the new
    `matched_journal_ids`/`proposed_journal_ids` JSON fields too. This is
    still not a `BankMatchGroup`: it has no partial-match amount/residual,
    no retrieval route of its own (folded into `GetStatementLine`), and the
    canonical-transaction path (banking-connector-svc) is untouched — still
    exactly one transaction per line. The journal path was chosen over the
    canonical-transaction path because it matches A2b part 2's own framing
    and reconciliation-intelligence-svc's existing journal-first search
    order, even though `journal_id`/`journal_ids` is this handler's
    deprecated path (`transaction_id` is preferred for a new single match);
    a reviewer may want this on the canonical-transaction path instead, or
    on both.
    - *Tests:* `internal/handler/multi_journal_match_test.go` (propose,
      confirm with re-verification, self-confirmation, amount-mismatch,
      wrong-entity, duplicate-id, too-few/too-many, reject-clears-proposal)
      against a stub ledger; `internal/store/multi_journal_match_pg_smoke_test.go`
      on real Postgres (round trip, the append-only trigger refusing
      UPDATE/DELETE once MATCHED, and the down migration refusing while a
      CONFIRMED allocation exists and succeeding once none does).
  - *Lookup-by-journal-id — added 2026-11-01*, for
    reconciliation-intelligence-svc's A2b part 3 ("already-matched journals
    still counted as candidates"): `GET /v1/statement-lines` now also takes
    `journal_ids` (comma-separated, up to `MaxJournalLookupIDs`, 200). It
    ANDs with the existing `bank_account_id`/`statement_date`/`status`
    filters exactly like they AND with each other; the expected caller sends
    it alone. A line matches when one of the given ids is its scalar
    `matched_journal_id`/`proposed_journal_id`, or is recorded against it in
    `statement_line_matched_journals` (the many-to-one path above) — and when
    matched that way, the response also carries `matched_journal_ids`/
    `proposed_journal_ids` (via `attachMatchedJournalIDs`, otherwise only
    populated by `GetStatementLine`) so the caller can see every journal the
    line claims, not just the one it asked about. This service is the only
    one that knows a journal has already been claimed, because the claim is
    recorded here, not on the journal itself; bank-reconciliation-svc's own
    propose/confirm verification remains the authoritative check regardless
    of what this lookup reports. *Tests:* `internal/handler/handler_test.go`
    (`TestListStatementLines_JournalIDsFilter_*`: distinct valid ids wired
    through, malformed/duplicate/empty ids refused 400, no param leaves the
    filter nil); `internal/store/journal_lookup_pg_smoke_test.go` on real
    Postgres (scalar matched, scalar proposed, a multi-journal allocation
    found by either of its two journal ids with both returned, no match is
    `[]` not an error, the filter combines with an existing status filter
    rather than overriding it, and more than `MaxJournalLookupIDs` ids is
    refused with `ErrTooManyJournalIDs`).
  - no partial-match amount or residual;
  - no match identity to retrieve (`GetMatch` is absent, A4);
  - no group-level evidence or approval;
  - a rematch overwrites `matched_by_principal_id`/`matched_at`; the prior
    match survives only as an outbox event, not as queryable history.

  `UnmatchWithReason` deliberately leaves the old match columns in place, so a
  line can show a historical and a current match at the same time. The spec's
  "exact/partial/unmatched/exception states" are therefore not represented:
  the service has `UNMATCHED`, `PENDING_CONFIRMATION`, `MATCHED` and
  `EXCEPTION`, but no exact/partial distinction.

  **Partially closed 2026-12-02 (BR-03a): the match group exists.** Every
  match is now a `BankMatchGroup` (migration 000024): its bank side
  (statement lines) and book side (journals or BNK-04 transactions) each with
  an explicit amount (exact: the sides must agree), how it was made (DIRECT,
  MAKER_CHECKER, LEGACY), who proposed and decided it, and its lifecycle
  PROPOSED -> CONFIRMED | REJECTED, CONFIRMED -> REVERSED (an unmatch). Groups
  are never edited or deleted (triggers), so a rematch no longer overwrites the
  first match: both groups stay, the first REVERSED with who and why. Every
  match path writes groups in the same transaction as the line (direct,
  canonical, propose, many-to-one propose, confirm, reject, unmatch, automatic
  matching through the direct path); the line columns stay as a projection for
  existing readers. A journal or transaction is in at most one live group
  (database index plus a service check that also covers back-filled double
  claims), so one book entry can no longer explain two bank lines: the second
  claim is 409 `counterpart_already_matched`, a skipped candidate in
  automatic matching. Certification, the balance proof and reconciling-item
  clearing read matched journals from confirmed groups. `GET
  /v1/match-groups/{id}` (GetMatch, A4 in part) and `GET
  /v1/match-groups?statement_line_id|journal_id|transaction_id=` (a line's or
  counterpart's whole history). Events `match-group.created / confirmed /
  rejected / reversed` (schemas in contracts/events). Existing matches are
  back-filled, report only for what the old data got wrong (B30). Tests:
  `internal/store/match_group_pg_test.go` (direct match, double claims on every
  path incl. upper-case ids and canonical transactions, a proposal reserving
  its journal until rejected, concurrent claims, the database refusing a
  second live claim, unmatch history and release, maker-checker incl. the
  database check, many-to-one, immutability, tenant isolation, a missing group
  refused, back-fill of every old shape with idempotence and the legacy
  double-claim rules, the report, a proposed match not counted at
  certification, refusing down migration),
  `internal/handler/match_group_handler_test.go`; 7 mutation checks. Still
  open: partial matches with an approved tolerance (BR-03c, after BR-10),
  partial use of a journal across days (BR-03b2), match rule/version and
  confidence from a matching engine (BR-04).

  **Multi-line groups: closed 2026-12-02 (BR-03b1).** One bank deposit
  journal for two bank credits, or a settlement's gross and fee lines against
  several journals, are now one group: `POST /v1/match-groups` with
  `statement_line_ids` (2-50) and `journal_ids` or `transaction_ids` (1-10,
  not both), every line and counterpart used in full, totals exactly equal.
  Every counterpart is verified with its owner as a single-line match would be
  (and re-verified, with the amounts the group recorded, when it is
  confirmed); `POST /v1/match-groups/{id}/confirm` (another principal),
  `/reject` and `/reverse` (a reason of 1-500 characters) act on the whole
  group. No schema change: migration 000024's tables already hold several
  lines. Tests: `internal/store/match_group_multiline_pg_test.go` and
  `match_group_multiline_edge_pg_test.go` (see B34-B36 for the rules and what
  is deliberately not covered), `internal/handler/match_group_command_handler_test.go`;
  19 mutation checks (18 caught; the in-loop line-status guard is redundant
  with the `UPDATE` predicate and the unique index on live lines, so removing
  the first two changes nothing observable).

- **A3. `RunAutomaticMatching` is caller-sourced, and there is no matching
  tolerance.** The command requires the caller to supply each
  `(statement_line, journal|transaction)` candidate. The service verifies the
  candidate exactly — journal `FINALIZED`, same legal entity, posts to the
  line's `gl_cash_account_code`, exact amount — and then matches it. It does
  not generate candidates from the populations, score them, apply a
  date/reference/amount tolerance, apply FX/fees, or use a bank cut-off. The
  policy's count/per-cent/amount thresholds are certification materiality, not
  matching tolerance. §7's "matching rules/tolerances" and invariant 10's
  distinction between matching tolerance and materiality are therefore not
  met. *Why it was not fixed here:* candidate generation needs both
  populations (A1) and a rule/version model; the current exact per-candidate
  verification is a deliberate "never guess" posture, not the named command.
  **Partly addressed by BR-04a (2026-12-03):** the rule model now exists (B37), a run is pinned to the rule
  version and governed tolerance in force (B38), and an automatic match has an identity (B39). Still missing, by
  design of the BR-04 split: candidate generation and every matching pass (BR-04b exact, BR-04c date tolerance,
  BR-04d grouping). This command is unchanged and remains caller-sourced.

- **A4. Half the named query surface is missing.** `GetReconciliation` exists
  as `GET /v1/reconciliation-runs/{run_id}`. `GetPopulationSnapshot` exists
  only as metadata: `GET /v1/reconciliation-runs/{run_id}/population` returns
  the `reconciliation_populations` row and never the
  `reconciliation_population_lines`. There is no `GetMatch`,
  `ListUnmatchedItems`, `GetExceptions`, `GetCertificate` or
  `GetAvailableActions` route, and no store method for `GetMatch`,
  `GetExceptions`, `GetCertificate` or `GetAvailableActions`. `GetPolicy`
  exists in the store but has no route. A caller cannot retrieve a certificate
  after certification, inspect the population's line items, list the
  unmatched/exception queue, or ask which action is legal next.

- **A5. Four lifecycle states are unreachable, and result/certification are
  not separate dimensions.** `EXCEPTIONS_OPEN`, `REPERFORMED`,
  `READY_FOR_CERTIFICATION` and `FAILED` are defined in
  `domain/run_types.go`, but no handler or store path sets them;
  `AdvanceRunStatus` has no route and no production caller. The normal path is
  `DRAFT -> RUNNING -> CERTIFIED`, or `SUPERSEDED`. There is no orthogonal
  result status (`BALANCED` / `MATERIAL_EXCEPTION` / `INDETERMINATE`), and
  certification is only `status = CERTIFIED` plus a certificate row, not a
  separate certification dimension. The BNK-05 state line says "Result status
  (balanced/material exception) remains orthogonal"; the comparison with
  `financial-control-svc` shows the missing result and certification axes. A
  run that fails tolerance is simply refused and stays in its prior lifecycle
  state; it never records a material-exception result. `SupersedeRun` also
  accepts a `DRAFT`/`RUNNING` run, not only a `CERTIFIED` one, so
  `SUPERSEDED` is not tied to the certified state the spec's lifecycle
  implies.

- **A6. Manual-match evidence and approval are incomplete, and the
  single-actor path bypasses maker-checker.** `ProposeMatch` records the
  proposer, time and target; `ConfirmMatch` records the confirmer and time;
  `RejectProposedMatch` requires a reason. An **approved** manual match records
  no reason, no evidence reference and no approval beyond the confirmer's
  principal id. There is no `bank.recon.manual.approve` action: propose,
  confirm and reject all authorize `BANKREC_MATCH`, so one permission covers
  maker and checker (the principal-identity check blocks self-confirmation,
  but not a role that should not approve). The legacy
  `POST /v1/statement-lines/{id}/match` remains a single-actor match with the
  same `BANKREC_MATCH` action; a principal can bypass propose/confirm
  entirely. All manual paths are line-scoped, not run-scoped: they work on any
  line, including a line outside a frozen population or one in a certified
  run. Invariant 11 requires actor, reason, evidence and approval where
  required; this service retains actor and (on reject) reason only. *Why it
  was not fixed here:* it changes the request contract, the permission map and
  the match/evidence schema; it is a design item, not a local patch.

- **A7. `CompleteStatement` is a second, weaker certification path.**
  `POST /v1/bank-accounts/{bank_account_id}/statements/{statement_date}/complete`
  counts only `UNMATCHED` lines and then writes a legacy
  `reconciliation_certificates` row with `run_id IS NULL`. It has:
  - no certifier independence;
  - no frozen population, hash, count or total;
  - no policy/tolerance/amount check;
  - no `EXCEPTION` or `PENDING_CONFIRMATION` check;
  - no open-conflict check;
  - no financial-close period check;
  - a different authorization action, `BANKREC_COMPLETE_STATEMENT`, not
    `BANKREC_CERTIFY`.

  A statement whose lines are all `EXCEPTION` has `UNMATCHED = 0` and
  certifies with `matched_line_count = 0`. It can also write a legacy
  certificate for a statement already certified by a run, because the legacy
  unique index (`tenant_id, bank_account_id, statement_date WHERE run_id IS
  NULL`) and the run unique index are separate. This path alone fails
  negative paths #1 and #3. *Why it was not fixed here:* removing or
  forwarding a public compatibility route is a deployment/contract decision;
  the safe next step is to make it delegate to the run certification, or
  refuse when a run certificate exists.

- **A8. Late data after freeze/certification is not detected.** The frozen
  population is append-only, and `CertifyRun` evaluates membership in it
  rather than live `statement_lines`;
  `TestCertifyRun_EvaluatesFrozenPopulationNotLateData` proves a line added
  after freeze is ignored. That protects the certificate from silent mutation,
  which is good. But there is no late-data sweep, no re-read of a source
  watermark, no `LATE_DATA` exception, and no close-gate flag. Late lines
  simply sit outside the population. Separately, `UnmatchWithReason` can
  change a live line that belongs to a certified run's population; the
  certificate is not reopened and no late-data exception is raised. The
  unmatch emits `reconciliation.exception.raised`, but the run stays
  `CERTIFIED`. The spec's failure semantics say late data cannot mutate a
  certified population silently; the population row does not mutate, but the
  live population diverges silently. *Why it was not fixed here:* it needs a
  real source watermark to compare against; this service's
  `source_watermark` is only `max(created_at)` of its own rows, not BNK-03's
  import watermark (A12). `financial-control-svc` A7/B9 is the proven sweep
  shape.

- **A9. Open `evidence_conflicts` do not block certification.** The consumer
  for payment-status-svc's `PAYMENT_STATUS_CONFLICT_RAISED` creates
  `evidence_conflicts`, and raise/list/get/resolve exist. `CertifyRun` never
  reads the table. A run can certify with an open bank-vs-provider conflict on
  one of its lines. Invariant 19 requires a conflict path, and the BNK-05 SoD
  line says control exceptions need authorized remediation; the record exists,
  but it is not a gate.

- **A10. Read endpoints do not check `BANKREC_READ`.** Only
  `GET /v1/reconciliation-runs/period-status` authorizes `BANKREC_READ`.
  `GetStatementLine`, `ListStatementLines`, `GetRun`, `GetRunPopulation`,
  `GetCurrentPolicy`, `ListConflicts` and `GetConflict` are tenant-scoped
  only. Within a tenant, a principal with no banking read grant can read any
  entity's statement lines, runs, populations, policies and conflicts if it
  can reach the service. The demo seed documents this as a deliberate
  platform posture ("the same posture as general-ledger-svc"), but BNK-05's
  permission line names `bank.recon.read`, so it is a deviation.
  `payment-status-svc` closed the same gap with `payment.status.read`; that is
  the precedent.

- **A11. Policy governance is self-service, and policy inputs are not
  validated.** `CreatePolicy` and `BindPolicy` both authorize `BANKREC_RUN`;
  the same principal can create a permissive policy (when no active run is
  bound) and bind it to their own run. There is no independent approval, no
  `approved_by`, and no policy-approval endpoint. `effective_from` /
  `effective_to` are stored but never enforced: `GetCurrentPolicy` returns the
  highest version, and `BindPolicy` accepts any policy id for the tenant,
  including one not yet effective or expired. `BindPolicy` does not check that
  the policy's `legal_entity_id` matches the run's, so a run for entity A can
  pin entity B's thresholds. `CreatePolicy` does not validate that
  `max_unmatched_pct` is a 0..1 fraction: the code compares it to
  `unresolved/total` (0..1), but the column accepts up to 999.9999, and the
  existing tests use `5.0` as a "loose" value (500%). Negative values are also
  accepted; a negative `max_unmatched_count` makes `CertifyRun` skip the
  count/per-cent branch (`>= 0` guard), although the amount check still
  applies when a policy is bound. Invariant 10 and the authority row's
  "tolerance self-waiver" prohibition are not met. *Why it was not fixed
  here:* policy approval is a contract/RBAC change, and tightening validation
  would invalidate existing test fixtures; it needs a deliberate migration of
  policy values.

- **A12. Entity and source scope are not enforced consistently. — Entity
  scope closed 2026-12-01 (BR-11a); source scope closed 2026-12-01 (BR-11b),
  behind `BANK_SIDE_SOURCE=bnk03` (default `legacy` until cutover, see
  `docs/runbooks/br11b-bank-side-cutover.md`).** Source scope, now: in bnk03
  mode `FreezePopulation` reads the BANK side from BNK-03 (banking-connector-svc
  `bank-statements` + `bank-statement-lines` populations, as the freezer,
  `internal/bankpop` on the shared `internal/popclient` contract reader), uses
  the one ACCEPTED statement for the run's account and date, and projects its
  lines into `statement_lines` keyed by the BNK-03 line id (migration 000022,
  `source_system` / `source_statement_id`) only to carry match state. The
  population records `bank_source = 'BNK-03'`, the statement id, both
  watermarks, the exact reads and any QUARANTINED/REJECTED statements
  excluded with their line counts. The register route `POST
  /v1/statement-lines` is 410 in that mode, so a line cannot enter twice
  under a new correlation id. Tests: `internal/bankpop/client_test.go`,
  `internal/store/bank_source_pg_test.go`,
  `internal/handler/bank_side_handler_test.go`, `internal/config/config_test.go`
  and banking-connector `statement_lines_population_test.go` +
  `TestControlPopulation_StatementLinesAndDateWindow`; mutation checks on the
  410 guard, the bnk03 cash-account requirement and the source filter that
  keeps register and projected lines apart. Entity scope, now:
  a bank account belongs to one legal entity per tenant, enforced by migration
  000021 (`bank_account_scopes` + a trigger on every statement-line and run
  insert/update, refusing another entity's row or an account in conflict),
  and confirmed against BNK-01 (treasury-svc) before an account's first use
  (`internal/accountregistry`, `ensureAccountScope` on `CreateStatementLine`
  and `StartRun`); `StartRun`'s idempotent retry refuses a different entity;
  `BindPolicy` refuses another entity's policy; `FreezePopulation` refuses if
  a mis-scoped line from before the constraint exists for the account/date.
  Existing rows were backfilled; an account they tie to two entities is a
  conflict, refused until resolved (B21). Tests:
  `internal/store/entity_scope_pg_test.go` (red first: every leak was
  reproduced, including entity B receiving entity A's run),
  `internal/handler/entity_scope_handler_test.go`,
  `internal/accountregistry/client_test.go`; mutation checks on the retry check
  and the BNK-01 owner comparison. `TestPeriodReconciliationStatus` no longer
  seeds another entity's run on the same account (now impossible by design).
  Original finding, as surveyed: The
  statement `source_watermark` is this service's `max(created_at)`, not
  BNK-03's import watermark, and `statement_lines` is this service's own
  register: it stores no BNK-03 statement id, raw source hash/version,
  parser/mapping version or declared totals. Invariants 5 and 6 put raw
  statement evidence, source ids and the import watermark in BNK-03; BNK-05
  should consume that evidence, not re-own it. The only ingest uniqueness is
  `(tenant_id, correlation_id)`, so the same bank line with a new correlation
  id is accepted as a new line (negative path #1's duplicate-items case).
  Within the service, `FreezePopulation` selects lines by tenant, bank account
  and date but not `legal_entity_id`, so a population can include another
  entity's lines and is then labelled with the run's entity. `StartRun`'s
  idempotent retry returns an existing active run with the same
  account/date/correlation without checking its `legal_entity_id`, so a caller
  authorized for entity B can receive entity A's run. `BindPolicy` can bind
  another entity's policy (A11). The §4 context contract says legal entity is
  resolved server-side; these paths let the caller's entity and the resource's
  entity diverge. *Why it was not fixed here:* the account-to-entity invariant
  is documented but not constrained in the schema, so a filter would silently
  drop mis-scoped lines; the better fix is a fail-closed check plus a data
  constraint.

- **A13. The certificate and its events are thin.** `reconciliation_certificates`
  records `matched_line_count`, certifier/time, `run_id`, `population_id` and
  `population_version`. It does not record the population hash, line count,
  total, policy/tolerance version, unresolved count/exposure, manual-match
  reasons/approvals, or an authorization/authority snapshot. It references the
  population, so a join could recover some of it, but the certificate response
  and event do not carry it, and there is no `GetCertificate` (A4). The §7
  evidence line names "Population IDs/hashes/counts/totals, rules/tolerance
  version, matches, manual reasons/approvals, unresolved exposure,
  reperformance and certificate"; the §4 Evidence row names the request
  subject, approval/authorization fingerprint, evidence and versions. The
  `run.certified` event carries only `run_id`, `certificate_id`, tenant,
  account, date and matched count. `PeriodReconciliationStatus` likewise
  returns only latest-certified/latest-run digests, with no unresolved count,
  exposure or reason, so financial-close-svc cannot apply BNK-05 materiality
  from it. The `run.superseded` event also uses the old run's creator and
  correlation as its actor/correlation, not the principal who performed the
  supersede. This is materially thinner than `reconciliation-engine-svc`'s
  sealed `certificationManifest` (both populations by hash, declared
  counts/totals, tolerance, rules hash, manual matches, certifier authority).

- **A14. Concurrency and idempotency gaps remain outside certification.**
  `CertifyRun` now locks the run, but:
  - `StartRun` still does check-then-insert with no partial unique index on
    active runs, so two concurrent starts can create two active runs;
  - `SupersedeRun` does not lock the existing run or check for another active
    run, so two concurrent reperforms can create two DRAFTs and leave one
    unlinked; it can also supersede a certified run while a newer active run
    exists;
  - `FreezePopulation` does not lock the run; two concurrent freezes both read
    `population_id IS NULL`, one wins the `reconciliation_populations(run_id)`
    unique index, the other gets a raw unique violation (mapped to 503, not an
    idempotent replay);
  - there is no `If-Match`/ETag on mutable commands and no `Idempotency-Key`;
    repeated propose/confirm returns 409 rather than the original result.

  The §4 contract asks for expected-version semantics and durable idempotency
  for material commands. *Why it was not fixed here:* active-run uniqueness
  needs a partial index and a migration; Supersede/Freeze need locking and a
  retry design.

- **A15. N+1 / query shape.** `FreezePopulation` does one `SELECT` for all
  lines and then one `INSERT` per line inside the transaction.
  `CertifyRun` runs a run load, a preparer `UNION`, an unresolved count, a
  matched count and an exposure aggregate over the same population join; the
  counts can be one `COUNT(*) FILTER` query and the exposure can be folded in.
  `RunAutomaticMatching` loads the unmatched population once (good), but then
  does one external verification and one match transaction per candidate; that
  is inherent to per-candidate verification, not a hidden per-row read, but it
  is O(N) round trips and the NFR asks for close-window capacity.
  `PeriodReconciliationStatus` is two queries, which is fine. The freeze
  insert loop is the clearest candidate for `CopyFrom`/batch insert; the
  certification aggregates are the clearest candidate for one query.

- **A16. Amounts were `float64`, not exact. — Closed 2026-12-01 (BR-01,
  `docs/architecture/phase3-financial-engine-tracker.md`).** Was: the domain,
  the GL and banking clients and the policy thresholds were `float64`;
  matching compared `math.Round(x*100)` cents; `statement_lines.amount` was
  `NUMERIC(18,2)`, which ROUNDED a 3-decimal amount on write; the frozen
  population total and row hashes were built from float cents; certification
  compared `ROUND(amount*100)` with `MaxUnresolvedAmount*100`. Proven defects
  (tests named below failed on the old code): 1.234 vs 1.231 BHD reconciled;
  98,765,432,109,876.53 vs .54 reconciled; 1.234 BHD stored as 1.23; a frozen
  total one cent off the rows it froze; a run certified one cent over its
  limit. Now:
  - `internal/exact.Decimal` (exact, signed, <= 12 dp, < 1e26, JSON number in
    and out, never through float64) everywhere money or a policy ratio is held
    (B9).
  - Matching (journal, multi-journal, canonical) compares exact values; the
    unmatched ratio is an exact fraction; the exposure is an exact `NUMERIC`
    sum compared with the run's pinned exact limit.
  - Migration 000016: `statement_lines.amount` is `NUMERIC` bounded by a CHECK
    (<= 12 dp, < 1e26), keeping each value's own scale (B10).
  - Migrations 000017/000018: exact evidence columns beside the legacy cents,
    plus `hash_version` (B11).
  Tests: `internal/handler/exact_money_test.go`,
  `internal/store/exact_money_pg_test.go` (integration),
  `internal/domain/population_hash_test.go`, `internal/exact/decimal_test.go`,
  `internal/ledger/cash_movement_test.go`. Still open and tracked separately:
  a statement line's decimals aren't checked against its currency's minor
  units (BR-01b). Closed 2026-12-02 where the lines now come from: BNK-03
  (banking-connector-svc B15) validates every line and balance against the
  account currency's minor units before a statement can be accepted, so the
  bank side frozen in `bnk03` mode always fits. The legacy register route
  (`POST /v1/statement-lines`, retired in `bnk03` mode, its runs no longer
  certifiable since BR-02b) is deliberately not given a registry dependency.

## B. Interpretations and decisions a reviewer may want to reverse

- **B1. `SupersedeReconciliation` is folded into `ReperformReconciliation`.**
  `POST /v1/reconciliation-runs/{run_id}/reperform` marks the existing run
  `SUPERSEDED`, creates a new `DRAFT` for the same account/date, copies the
  pinned policy values, and emits `run.reperformed` + `run.superseded`. There
  is no separate `SupersedeReconciliation` route and no mandatory reason or
  evidence. The new run is not automatically refrozen or re-matched; the
  caller must call freeze and auto-match. The old certificate remains
  immutable and is not marked superseded; only the run's status and
  `superseded_by_run_id` show the replacement. A reviewer may want a distinct
  command, a reason field, and a certificate-supersession marker.

- **B2. A policy is optional, and the three thresholds are not a single
  conjunction.** A run with no bound policy uses the `reconciliation_runs`
  defaults (`max_unmatched_count = 0`, `max_unmatched_pct = 0`) and skips the
  amount check entirely. When a policy is bound, certification passes the
  count/per-cent test if **either** the count is within `max_unmatched_count`
  or the percentage is within `max_unmatched_pct`; the amount test is then
  applied separately and always, when the policy is bound. The three values
  are therefore not "all must pass". The amount test refuses any unresolved
  line in a currency other than the pinned policy currency (HTTP 422) rather
  than applying FX. These are deliberate fail-closed choices from this pass;
  a reviewer may prefer a required policy, a conjunction, or an FX basis.

- **B3. The permission map has no distinct manual-approve action, and the
  demo seed has not caught up with the run actions.** The spec names
  `bank.recon.read`, `bank.recon.run`, `bank.recon.match`,
  `bank.recon.manual.approve` and `bank.recon.certify`. The service uses
  `BANKREC_READ`, `BANKREC_RUN`, `BANKREC_MATCH` and `BANKREC_CERTIFY`;
  propose, confirm and reject all use `BANKREC_MATCH`; the legacy completion
  path uses `BANKREC_COMPLETE_STATEMENT`. The access-control taxonomy
  (`services/access-control-svc/deployments/migrations/000008_permission_taxonomy.up.sql`)
  registers `BANKREC_RUN`, `BANKREC_CERTIFY`, `BANKREC_READ` and
  `BANKREC_CONFLICT_RESOLVE`, but the demo seed
  (`deployments/scripts/seed-demo-rbac.ps1`, `BANKREC_FULL`) grants only
  `BANKREC_STATEMENT_INGEST`, `BANKREC_MATCH`, `BANKREC_FLAG_EXCEPTION` and
  `BANKREC_COMPLETE_STATEMENT`. In a demo tenant, the run, certify, read and
  conflict-resolve actions are not grantable through the seeded bundle; a
  tenant must define a custom role or the seed must be updated. This is a
  deployment prerequisite, not a service-code defect, but it makes the new
  run endpoints fail closed in the demo environment.

- **B4. Events use the platform envelope, not the spec's PascalCase names.**
  Every fact is emitted at least once: `run.started`, `matched`,
  `exception.raised`, `run.reperformed`, `run.certified`, `run.superseded`,
  plus `completed` and the evidence-conflict facts. The canonical type is
  `com.zoikosuite.banking.reconciliation.<fact>` with a legacy
  `reconciliation.*` type; the spec's `BankReconciliationStarted`,
  `BankMatchCreated`, `BankMatchExceptionRaised`,
  `BankReconciliationReperformed`, `BankReconciliationCertified` and
  `BankReconciliationSuperseded` are conceptual names. The legacy
  `CompleteStatement` path emits `reconciliation.completed`, not
  `reconciliation.run.certified`, so a consumer that watches only the run
  certification event will not see a legacy completion. A platform-wide event
  naming decision would settle the rest.

- **B5. Error codes are service-local, not the shared problem types.** The
  §4 contract lists `RECONCILIATION_UNRESOLVED` among the stable problem types.
  This service returns `material_residual_blocked`,
  `unresolved_exposure_unassessable`, `run_invalid_transition`,
  `population_not_frozen`, `self_certification_forbidden`, etc. A gateway or
  client mapping is needed if the shared taxonomy is mandatory. *Closed by B68
  (TR-18b2a):* the §4 type is now the problem document's `type`.

- **B6. The close period is derived as `YYYY-MM` from the statement date, and
  an unregistered period is treated as open.** `CertifyRun` calls
  financial-close-svc with `period_name = statementDate.Format("2006-01")`
  and fails closed on a transport error or an unrecognized status. A 404
  ("period never registered") is treated as open, matching the existing
  general-ledger-svc and financial-control-svc clients. A reviewer may prefer
  to fail closed on 404 or to use a fiscal-calendar service; neither exists in
  this repository.

- **B7. `source_watermark` is a local placeholder.** Until BNK-03 integration
  (A12), the population's `source_watermark` is `max(created_at)` of the
  included statement lines. It records when this service ingested the rows,
  not when the source last changed. Any late-data sweep built on it would
  compare the wrong clock. This is documented as a decision so a future
  integration does not mistake it for a source watermark. Since BR-11b, a
  population frozen in bnk03 mode also records BNK-03's own watermarks
  (`bank_source_watermark`, `statements=<wm>;lines=<wm>`), the clock a
  late-data sweep (A8, still open) should compare against.

- **B8. Certificate immutability and supersession.** A certificate is
  append-only and never updated or deleted (trigger
  `reject_certificate_mutation`). Superseding a run does not mark its
  certificate; `PeriodReconciliationStatus` ignores superseded runs when
  choosing `LatestCertified`, so the close query is safe, but a direct
  certificate read (A4/A13) would show an apparently current certificate for a
  superseded run. A reviewer may want an explicit `SUPERSEDED` certificate
  state or a `superseded_by_certificate_id` reference.

- **B9. A service-local exact decimal type, not `_contract`'s
  `MoneyDecimal`.** `internal/exact.Decimal` is general-ledger-svc's
  `domain.Amount` (the platform's proven exact money type) made signed, since
  a statement line is negative for money out. `_contract/types.MoneyDecimal`
  was rejected: its `Value()` writes `FloatString(12)`, so 100.50 would be
  stored as `100.500000000000` (breaking 000016's byte-identical read-back);
  its JSON form is a string, which would change the API and the `ingested`
  event from a number to a string; and its parser accepts fractions such as
  "1/3". A reviewer may prefer fixing `MoneyDecimal` and adopting it platform
  wide.

- **B10. `NUMERIC` bounded by a CHECK, not `NUMERIC(38,12)`.** Same choice as
  general-ledger-svc 000037: a typmod pads every value to 12 places on output,
  changing the text of every existing amount the API, events and evidence are
  built from. A trigger keeps the old two-decimal minimum (80 -> 80.00).

- **B11. Legacy cents kept beside exact evidence, never backfilled.** Frozen
  evidence is append-only, so 000017/000018 add `total_amount`, `amount` and
  `net_amount` rather than rewriting the `*_cents` columns. Rows recorded
  before BR-01 keep only their cents (backfilling cents/100 would present a
  float-derived figure as exact). New rows still get cents, but only when
  exact; a 3-decimal amount gets NULL, and the API's `*_cents` field is then
  null. `hash_version` records which recipe produced each population and row
  hash: 1 = cents (`HashPopulationLinesV1`, kept so old evidence can still
  be verified), 2 = exact canonical text. Nothing re-verifies a stored hash
  yet (A8/A13).

- **B12. The BOOK side is owned here; FIN-CTRL-003 stays independent.**
  financial-control-svc's FIN-CTRL-003 "Bank statement to cash GL" tests the
  same two populations (banking-connector `bank-transactions` against GL
  `account-postings`). BNK-05 still owns the operational reconciliation, its
  match state and the certificate financial-close-svc's gate reads, so the
  book side is built here and FIN-CTRL-003 remains the second-line control over
  the same data. Both read the same contract, so they can't silently read
  different ledgers. Decided by the user 2026-12-01.

- **B13. The BOOK window is the statement date, one day.** The run is per bank
  account and statement date, so the book side is that date's postings
  (`date_from` = `date_to`). A posting booked a day before its bank line
  appears unmatched on its own day's run; until BR-02c adds declared
  outstanding items with an expected clearing date, it is absorbed by the
  policy tolerance or blocks. A period (month) window belongs with BR-02b's
  balance proof.

- **B14. A canonical-transaction match doesn't account for the books.**
  Matching a line by `transaction_id` verifies it against the bank's own
  normalised record (BNK-04), not against a ledger journal, so it says nothing
  about the BOOK side. A book item behind such a line stays unmatched and is
  unresolved at certification. This is deliberate: certifying it would be the
  one-sided check BR-02a removes. A reviewer may want the canonical path to
  name its journal too.

- **B15. The cash account comes from the run or the lines, never guessed.**
  `gl_cash_account_code` is optional on `StartRun`; without it the freeze
  derives it from the statement lines, which must all agree (409
  `cash_account_conflict`), and a run with neither can't freeze (422
  `cash_account_unknown`). The freeze re-checks the lines inside its
  transaction against the account the book side was read for. Reperform
  carries the account to the new run. The freezing principal needs
  `GL_CONTROL_POPULATION_READ` on the entity (403 `book_source_forbidden`
  otherwise); that action is not yet seeded in authorization-svc.

- **B16. Reconciling items are BOOK-side only.** A timing difference is
  something already in the ledger the bank hasn't processed: a deposit in
  transit or an outstanding cheque/transfer. A bank-only item (a fee or
  interest not yet booked) is not a timing item; it needs a correcting
  posting (ZS-CONTROL-001 §20: "Clearance requires authoritative correction
  ... not manual status-only closure"), so it stays an exception.

- **B17. Clearing is authoritative, never a command.** There is no "clear"
  endpoint. An APPROVED item becomes CLEARED only when a later run for the
  same bank account certifies a match of its journal to a bank line (§20).
  A match alone doesn't clear it; certification does, so an unmatched line
  can't leave a cleared item behind.

- **B18. Amounts come from evidence; the category must agree with the
  sign.** The declaration has no amount field (an extra field is refused):
  amount, currency, journal and date are copied from the frozen book item
  (§10: a manual action "cannot hide amount difference"). A deposit in
  transit must be positive, an outstanding payment negative, enforced in Go
  and by a CHECK. The declared facts are immutable (trigger), the lifecycle
  only moves PENDING_APPROVAL -> APPROVED | REJECTED -> (APPROVED) CLEARED,
  nothing is deleted, and every transition is in the append-only
  `reconciling_item_transitions`.

- **B19. Maker-checker, aging derived, overdue doesn't un-approve.** The
  declarer can't approve or reject (also a CHECK) and counts as a preparer,
  so can't certify the run. `days_outstanding` and `overdue` are computed on
  read, never stored over the status (§7: derived signals "never overwrite
  authoritative states"). An approved item past its expected clearing date
  still explains its own run's book item; acting on overdue items
  (escalation, carry-forward "under authority" with a next review date, §20)
  and using open items in the balance proof are BR-02b. New actions
  `BANKREC_RECONCILING_ITEM_DECLARE` / `BANKREC_RECONCILING_ITEM_APPROVE` are
  not yet seeded in authorization-svc (like XC-03).

- **B20. The database keeps accounts to one entity; BNK-01 says which.**
  A12 asked for "a fail-closed check plus a data constraint". The trigger
  guarantees consistency on every insert path (a first insert that reaches the
  database unchecked binds the account as `first-use`); the service guarantees
  correctness by asking BNK-01, the owner of "Bank-account identity, ownership
  evidence" (Banking spec authority table), before first use, as the caller,
  and recording `BNK-01` as the source. A `first-use` or `legacy-backfill`
  binding is re-confirmed with BNK-01 on its next use and upgraded if it
  agrees. Every failure stops the request: unknown account 422, another
  entity 403, BNK-01 refusing the caller 403, BNK-01 down 503, no registry
  configured 503. Callers need `TREASURY_POSITIONS_VIEW` on the account's
  entity for that first-use read. Account status (ACTIVE/CLOSED) is not
  checked: a closed account still needs its final reconciliations.

- **B21. Disagreements and conflicts are refused, never resolved silently.**
  If BNK-01 and an unverified binding disagree, or existing rows tie an
  account to two entities (`conflict = true`), the account is refused until a
  person resolves it: the registry is never re-pointed automatically ("No
  Silent State Change"). Find them with
  `SELECT * FROM bank_account_scopes WHERE conflict OR scope_source <> 'BNK-01'`
  (migration role). There is no governed resolve command yet (tracker
  BR-11c); until then, resolution is an operations change with evidence.

- **B22. BNK-03 owns the bank side; bank-rec keeps a projection (BR-11b).**
  Banking spec authority table: BNK-03 owns "Statement/source evidence,
  balances, source IDs and import watermark", and BNK-05 consumes it;
  Microservices §18: no service claims an object owned elsewhere. So bank-rec
  never stores its own copy as authority: a projected line has the BNK-03
  line id as its `statement_line_id`, `source_system =
  'banking-connector-svc'` and the statement id, and exists only so the
  existing MATCH / exception / reconciling-item machinery has a row to act
  on. Re-freezing reprojects idempotently (`ON CONFLICT DO NOTHING`, then a
  verification that every projected row still equals BNK-03's line); a
  difference is `bank_projection_conflict` (409), never an overwrite, so
  match state is kept and a changed bank fact is surfaced. The bank side is
  read from lines, not canonical transactions, so a line whose code mapping
  failed still counts (completeness, ZS-CONTROL-001 §9).

- **B23. One statement per run, chosen by status, never guessed.** A run
  reconciles the statement for its account and date: none is
  `statement_missing` (422); one still RECEIVED/VALIDATING is
  `statement_not_accepted` (409, try again once BNK-03 decides); two ACCEPTED
  is `statement_ambiguous` (409); QUARANTINED/REJECTED statements are not
  used and are recorded on the population as exclusions with their line
  counts (§9: exclusions carry count impact). An ACCEPTED statement with no
  lines is a valid, empty bank side. A record of another entity or account,
  a line of a statement the statements read did not return, a status that
  differs between the two reads, or a non-ISO-4217 currency means the source
  is inconsistent (502). BNK-03 refusing the freezer is 403, BNK-03 down
  503. The freezer needs `BANKING_CONTROL_POPULATION_READ` (not yet seeded,
  like the other population actions). BNK-03 is asked for the run's own
  `legal_entity_id` / `bank_account_id` (UUIDs here, free-form ids there); a
  connection registered under other identifiers yields `statement_missing`,
  never a guessed mapping. The cutover runbook makes matching ids a
  precondition.

- **B24. The two sources never mix, and cutover is a flag.**
  `BANK_SIDE_SOURCE` is `legacy` (default) or `bnk03`; any other value stops
  startup. A population is built from one source only: legacy mode ignores
  projected lines, bnk03 mode ignores register lines (`lineSourceFilter`),
  and the population says which (`bank_source`, a CHECK requires the
  statement id, watermark and query for BNK-03). A run already frozen keeps
  its population whichever mode is active (the freeze is idempotent), so
  cutover does not rewrite evidence. In bnk03 mode a run must carry
  `gl_cash_account_code` (422 otherwise): with no register lines there is
  nothing to derive it from. Rolling the flag back is safe (projected lines
  are ignored by legacy freezes); rolling migration 000022 back is refused
  while BNK-03-sourced data exists.

- **B25. The register route is retired, not deleted (BR-11b).** In bnk03 mode
  `POST /v1/statement-lines` answers 410 `statement_lines_owned_by_bnk03`
  before reading or writing anything; reads and match actions on lines stay.
  The route remains for legacy mode until every tenant has cut over; removing
  it is a later, separate change. BNK-03's ingest route refuses a statement
  with no lines (banking-connector B12), so an empty ACCEPTED statement can
  only come from its legacy header-only route (tracker XC-05); bnk03 mode
  treats one as an empty bank side, not as missing.

- **B26. The balance proof is an identity, not a tolerance (BR-02b).**
  ZS-CONTROL-001 §14: "Statement closing balance = book cash balance +/-
  approved reconciling items"; invariant 5: "A tolerance never converts
  missing or unauthorized records into valid records". So the unexplained
  difference (closing - book + open approved items) must be exactly zero; the
  run policy's count/per cent/amount tolerances stay line-matching
  tolerances and never apply to it. A books-only item within the exposure
  limit therefore no longer certifies on its own: it must be matched or
  declared and approved as a reconciling item (BR-02c). Unmatched bank lines
  explain nothing either: §14 routes unidentified bank transactions to
  suspense/clearing through accounting, after which they are in the book
  balance (a booked-but-unmatched line passes the proof; matching tolerance
  still governs it). Result values follow §7 (`NOT_EVALUATED`, `PASS`,
  `PASS_WITH_APPROVED_EXCEPTIONS`, `FAIL`, `INDETERMINATE`), kept separate
  from the run's lifecycle status; only the two passes certify.

- **B27. A proof that can't be evaluated is INDETERMINATE and blocks (BR-02b,
  2026-12-02).** §1: a control is green "only when its defined assertion has
  been tested"; negative path 09: "Indeterminate/Failed, never Pass".
  INDETERMINATE when the population has no statement balances (every legacy
  register population, and BNK-03 populations frozen before BR-02b), when the
  GL cash account holds a non-zero balance in another currency, or when an
  open reconciling item is in another currency (no FX basis, as with the
  exposure check). Consequence: in `BANK_SIDE_SOURCE=legacy` no new run can be
  certified (`balance_not_proven`, 422), and financial-close-svc's bank
  reconciliation gate then blocks close in that environment. Switch to
  `bnk03` before deploying (runbook `docs/runbooks/br11b-bank-side-cutover.md`).
  Existing certificates are untouched (their balance fields are NULL).

- **B28. Which reconciling items are open on a statement date (BR-02b).**
  Every item on the run's bank account with a book date on or before the
  statement date that is APPROVED, or CLEARED by a run for a later statement
  date (it was open on this date; this lets an older day be certified after a
  newer one), declared on a run that is not SUPERSEDED or FAILED (a
  reperformed run re-declares its items; counting both would explain one
  difference twice), excluding items whose journal this run's own matches
  reach (they are in this closing balance, and certifying clears them).
  PENDING and REJECTED items explain nothing. Items are read at
  certification, not frozen: approving them is what explains a frozen
  difference.

- **B29. Balance evidence is frozen, never re-read (BR-02b).** Both balances
  are written in the population's INSERT (the row is append-only), each with
  its source's watermark and exact query; a BNK-03 freeze without them fails
  (`ErrBalanceEvidenceRequired`), as does a book balance for another date or
  another account. A back-dated GL posting after the freeze moves
  general-ledger-svc's `account-balances` watermark, but the frozen run keeps
  its evidence; detecting that late data and reperforming is A8 (still open).
  `CompleteStatement` (A7) still writes certificates with no run and no
  balance proof; it remains the weaker legacy path to retire.

- **B30. Existing matches: back-filled, report only (BR-03a, user decision
  2026-12-02).** `backfill_bank_match_groups()` (run by migration 000024,
  idempotent, `row_security = off` so a role subject to RLS fails loudly
  instead of back-filling nothing) turns MATCHED lines into CONFIRMED groups,
  PENDING_CONFIRMATION lines into PROPOSED groups and lines unmatched earlier
  (EXCEPTION with the old match columns, or a many-to-one allocation, still
  set) into REVERSED groups, keeping that history. Book side: the many-to-one
  allocation rows, else the scalar journal, else the canonical transaction.
  A counterpart two live matches use keeps its first holder (confirmed, then
  earliest); the others are flagged `legacy_issue = 'double_claim'` and stay
  live (never re-opened here: "No Silent State Change"), their book item
  excluded from the uniqueness index; while any of them is live, no new match
  can claim the counterpart. A matched line with no counterpart recorded is
  flagged `no_counterpart_recorded`. Both are listed by
  `deployments/reports/br03a_match_group_legacy_issues.sql`, reviewed per
  `docs/runbooks/br03a-match-group-review.md`, and corrected through the
  service's own commands (unmatch with a reason, then rematch).

- **B31. A pending proposal reserves its counterpart (BR-03a).** A PROPOSED
  group is live: its journals can't be proposed or matched for another line
  until it is confirmed, rejected or (after confirmation) reversed. Otherwise
  two checkers could each confirm one line against the same journal.

- **B32. Unmatch releases the many-to-one projection rows (BR-03a).**
  `statement_line_matched_journals` is now only the projection of a line's
  live many-to-one match (the group holds the history), so `UnmatchWithReason`
  deletes them as `RejectProposedMatch` already did. Before, they stayed and
  re-proposing the same journals for that line failed on their unique index;
  `GetStatementLine` no longer shows a reversed many-to-one match's journals
  (`GET /v1/match-groups?statement_line_id=` does).

- **B33. Store-level exactness of allocations (BR-03a).** A group's book
  amounts must equal its bank amount exactly (a CHECK on the group's totals;
  the store sums the items and refuses before inserting); the handlers already verified this against
  general-ledger-svc, so this only stops a caller that bypasses them. The
  `reconciliation.matched` event schema no longer requires
  `matched_journal_id`: a canonical-transaction match carries
  `matched_transaction_id` instead (the inferred schema had only ever seen the
  journal path).

- **B34. A multi-line group is decided as a whole (BR-03b1).** All of a
  group's lines move together: PENDING_CONFIRMATION on proposal, MATCHED on
  confirm, EXCEPTION on reject or reverse; there is no state in which part of
  a group is matched. The existing per-line commands follow that on a member
  line: `confirm-match` is refused (409 `use_group_endpoint`, nothing
  changes); `reject-match` rejects the whole group; `unmatch` reverses the
  whole group with the one reason (user decision 2026-12-02: one action, one
  reason, the history kept). Single-line groups behave exactly as before.

- **B35. What may be grouped (BR-03b1).** Lines must be UNMATCHED or
  EXCEPTION and share legal entity, bank account, currency, statement date,
  GL cash account, source (this service's register, or one BNK-03 statement)
  and the same frozen population(s); a line that arrived after a freeze can't
  join one that is frozen. Matching is on the exact total, not on every line
  having one sign: an all-outflow group, and a netting group whose lines and
  counterparts both total zero, are valid. A proposal locks its lines in id
  order, so two proposals sharing a line can't deadlock: the loser sees the
  line already pending (422). A decision locks the group row first, so a
  decision queued behind another sees the final state and answers a clean
  invalid transition.

- **B36. Compatibility and what a group does not project (BR-03b1).** A
  member line reports the journals its group claims in `matched_journal_ids`
  / `proposed_journal_ids`, and `GET /v1/statement-lines?journal_ids=` finds
  every member line (reconciliation-intelligence-svc's "already claimed"
  lookup); a single-line group adds nothing, so existing responses are
  unchanged. Per-line `reconciliation.matched` / `exception.raised` events
  are still emitted for each member line, beside the group's own event, which
  lists `statement_line_ids` (the single `statement_line_id` only when the
  group has one line; the transition schemas were updated, nothing consumed
  them yet). A group of canonical transactions leaves the lines'
  `matched_transaction_id` unset (the column holds one): the group is the
  record, readable at `/v1/match-groups`. Not covered, deliberately: a journal
  used only in part, or across days (BR-03b2, which also changes
  reconciling items and the balance proof); partial matches with a difference
  (BR-03c); a group spanning more than one day's statement; per-pair
  allocation between lines and counterparts (a group is all lines against all
  counterparts).

- **B37. Matching rule sets and versions (BR-04a).** Per legal entity (user decision 2026-12-03). A rule set is a
  name; its rules live in versions, appended and never edited. A version is born DRAFT, approved once by a principal
  other than its author, then immutable (code, CHECK and trigger). The version in effect is the latest approved one
  whose `effective_from` has arrived, by effective date then version number, and approval cannot back-date behind an
  approved version. The rules are a closed vocabulary (DUPLICATES, EXACT_KEY, EXACT_AMOUNT_DATE, DATE_TOLERANCE; CONFIRM
  or PROPOSE per pass; ambiguity always LEAVE_UNMATCHED; a tolerance pass can only PROPOSE, ZS-CONTROL-001 invariant
  5) with a SHA-256 of their canonical form, re-verified on every load: a document that no longer hashes to its seal
  is refused (`matching_rules_integrity`), never used. The pattern is DATA-07's governance; its algorithm is not
  inherited. A tolerance is referenced by metric and context and holds no value. **An EXACT_AMOUNT_DATE pass can
  only PROPOSE** (2026-12-04, ADR-BR04-03: amount and date are not an authoritative key). Validation refuses CONFIRM
  on it, a draft that has it cannot be approved, and execution bounds the pass to PROPOSE
  (`MatchingPass.EffectiveAction`) whatever an already-approved version says: approved versions are immutable and
  digest-sealed, so such a version still loads and verifies (`ParseStoredMatchingRules`) but cannot confirm a match.
- **B38. A run is pinned once, before it is frozen, to what was in force (BR-04a).** `POST
  /v1/reconciliation-runs/{id}/bind-matching-rules`: the pin records the exact version and digest, the pin date, and
  (only when a pass references one) the governed tolerance copied with its provenance: policy id and version, metric,
  context, values, basis, effective date, approver and the resolution digest. The tolerance comes from
  financial-control-svc's resolve endpoint (its B11), which refuses unapproved, future-dated and not-permitted-for-the-
  context policies; the digest is recomputed here and every echoed field checked, twice (client and store). The
  resolution date is the pin date, not the statement date (user decision). Enforced by the database: one pin per run,
  append-only, only on a DRAFT and not-superseded run, run/rule set/pin agree on tenant and legal entity, only an
  approved version in effect, and a tolerance exactly when the rules reference one. Repeating a bind returns the sealed
  pin; concurrent binds yield one. A reperformed run is a new run and is pinned afresh. An exact-only rule set needs no
  financial-control call. `BUSINESS` basis is refused (no business-day calendar exists).
- **B39. Three identities on an automatic match, and certification (BR-04a).** `method = AUTOMATIC` groups carry
  `proposed_by` (the human the matching ran for), `executed_by` (the engine's own configured service identity, never
  a request field) and `decided_by` (the human checker; NULL only for a match the rules confirmed themselves, i.e. a
  CONFIRM pass). The run, rule version, digest, pass and confidence class are recorded and must agree with the run's
  pin (foreign key). A human checker is never the preparer and never the engine (CHECK, and `confirm` refuses the
  recorded and the configured engine identity). Manual routes cannot produce any of this: their bodies refuse unknown
  fields, no route records an engine match, and the CHECK keeps the columns null for every other method. Certification
  now also refuses every identity of every automatic match of the run in any state (including a rejected proposal,
  whose group is the only record) and the configured engine identity on every run. A rule-confirmed line is projected
  as matched by the engine and proposed by the human preparer.
- **B40. What BR-04a deliberately does not do.** No candidate generation and no matching pass: `RecordEngineMatch` records
  an already-determined match (it checks the pin, rule digest, pass and confidence class, that the lines are in the
  run's frozen bank population and the journals in its frozen book population for exactly the frozen amount, then
  writes group, lines and events atomically; a retry returns the existing group and writes nothing). A tolerance-pass
  match is refused until BR-04c adds the date check. A pinned tolerance implies no tolerance matching. The engine does
  not remember rejected proposals: BR-04b must not re-propose a rejected pair. Frozen-window expansion (the frozen
  book population holds only statement-date postings; a date tolerance reaches other days) is to be decided before
  BR-04c. Partial journal allocation (BR-03b2), differences (BR-03c) and certification thresholds are untouched. The
  legacy `/auto-match` (caller-chosen candidates, recorded as the caller's own direct matches) is unchanged for an
  unpinned run, and is refused on a run pinned to matching rules (409 `run_pinned_to_matching_rules`, fails closed if
  the pin cannot be read), so it cannot bypass the pinned workflow. The engine identity is also refused at the
  certify endpoint (403 `engine_identity_cannot_certify`) before the store is reached. The new actions `BANKREC_MATCHING_RULES_MANAGE` and
  `BANKREC_MATCHING_RULES_APPROVE` must be seeded in authorization-svc. Runbook:
  `docs/runbooks/br04a-matching-rules-rollout.md`. Verification: red-first; migration `000025`; 26 database-layer tests
  (constraints and triggers by raw SQL), 43 store tests including concurrency (concurrent binds, publishes, approvals,
  identical and competing engine matches) and tamper tests, 9 handler tests, 4 tolerance-client tests (23 cases), 7 rule-model
  tests; 39 mutation checks: 38 caught, 1 survived by design (the store's self-approval guard is redundant with the CHECK constraint, same refusal).

- **B41. Certified evidence is protected by the database (BR-17a, migration `000026`).** A statement line that belongs to
  the included population of a CERTIFIED run cannot be updated (any column) or deleted, cannot join a new match group or
  allocation, and a CERTIFIED run cannot take a new reconciling item. Confirming or reversing a group whose lines are
  certified is refused; rejecting a proposal that was still PROPOSED at certification is allowed (it changes nothing a
  certificate counts). A new line for a certified day stays insertable (late data), and a line the population excluded
  stays mutable. A CERTIFIED run only moves to SUPERSEDED (its certifier and population reference are fixed), a
  SUPERSEDED run is terminal, and runs are never deleted: the membership test hangs on `status`, so `status` is guarded
  too. Superseding is the one way to correct a certified day, and it releases the original lines to the successor.
  Raised as check_violation with the stable constraint `certified_evidence_immutable`; the service maps it to
  `ErrCertifiedEvidenceImmutable` and HTTP 409 `certified_evidence_immutable` (never 503: retrying can't succeed).
  Why statement-level AFTER triggers over transition tables: one set-based membership query per statement instead of one
  per row. Measured on embedded Postgres 16 as the runtime role, bulk UPDATE of N lines with nothing certified:
  1,000 rows 26.4 to 33.4 ms, 5,000 rows 111.1 to 125.7 ms, 20,000 rows 634.2 to 713.9 ms (median of 5, about +12 to
  +13%); the row-level variant measured +55% on 5,000 rows in an earlier scratch test. An exception aborts the statement
  and the transaction, so "after" is as safe as "before". **Not closed by this change:** the guard reads committed
  state, so it doesn't serialise a writer against a certification in flight (BR-17c); INSERTs into the population and
  certificate tables are unguarded (BR-17d); a legacy certificate with no run (`CertifyStatement`) has no population to
  protect (BR-11d, BR-06); deciding an item that was PENDING when the run was certified is a policy question (BR-17f);
  and the runtime role still holds DELETE on every table (the new triggers cover lines, runs and the rows above; the
  rest rely on their existing never-delete triggers). Migration: transactional, `lock_timeout` 10 s, re-runnable
  (each trigger dropped first, because `TestMigration000015DownGuard` re-applies every later migration that mentions a
  table it recreates), validates no existing row so it can't fail on history; the down migration drops the triggers and
  functions and touches no data. Runbook: `docs/runbooks/br17a-certified-evidence-guard.md`. Verification: as the runtime role, 14 refused and 4 allowed
  statements by raw SQL, supersede release, tenant scope, the real `CertifyRun` reproducing the original defect, a
  mutation check that drops each of the 8 triggers in turn and shows the statements it refuses then succeed (13 cases),
  rollback and re-apply, bulk cost; 1 handler test; one existing BR-04a test reordered because it flipped a run CERTIFIED to SUPERSEDED to FAILED.

- **B42. One live run per account-day (BR-17b, migration `000027`).** A run is live unless SUPERSEDED or FAILED. A
  partial unique index on (tenant, bank account, statement date) allows at most one. `StartRun` now treats a CERTIFIED
  run as live: a certified day answers 409 `run_already_exists` (detail: the run and its status, and that superseding
  is the way) instead of starting a second run beside the certificate. Concurrent starts serialise on the index; the
  loser is retried once so an idempotent retry (same correlation id) gets the winner's run back and a genuine duplicate
  gets the 409. `SupersedeRun` locks the old run (`FOR UPDATE`), retires it first, inserts the successor, then links
  `superseded_by_run_id` (the index forbids the successor while the old run is live); a retry with the same correlation
  id returns the same successor and writes no second event; a FAILED run answers 409 `run_invalid_transition`.
  **Deliberate deviation from the tracker row:** supersede still accepts any live status, not only CERTIFIED. The
  tests and the in-flight "restart this run" path use it that way, and restricting it removes an operator path with no
  replacement; the restriction belongs with the governed supersede (BR-17h: approval, period check, audit record).
  Migration: pre-flight counts account-days that already hold more than one live run, names the first 10 and stops
  with a pointer to the runbook, changing no data (a person decides which run is authoritative); transactional,
  `lock_timeout` 10 s, `CREATE UNIQUE INDEX IF NOT EXISTS` (not `CONCURRENTLY`: golang-migrate runs files in a
  transaction), down drops the index only. Runbook with the read-only pre-flight query and the retire-the-extra-run
  steps: `docs/runbooks/br17b-one-live-run.md`. Verification: raw SQL as the runtime role (6 refused, 4 allowed
  cases), a mutation check that drops the index, 20 concurrent starts (different correlations: 1 run and 19
  conflicts; one correlation: every caller gets the same run), 12 concurrent supersedes (1 successor), a mixed
  start/supersede storm (one live run, no other error), idempotent supersede replay, the migration pre-flight, rollback
  and re-apply; 1 handler test.

- **B43. Stale automatic proposals, frozen run policy, preparer set (BR-17g, migration `000028`).**
  (1) An AUTOMATIC proposal can be confirmed only while its run can still change (not DRAFT, CERTIFIED, SUPERSEDED or
  FAILED, and not superseded_by anyone): the predicate that already limits where an automatic match is recorded
  (`guard_automatic_match_run`). Both confirm paths (`decideGroup`, and `transitionLineGroup` behind the single-line
  confirm) call `requireLiveRunForAutomaticConfirm`, which locks the run row `FOR SHARE` and answers
  `ErrStaleProposal` (HTTP 409 `stale_proposal`); a supersede holds the row `FOR UPDATE`, so a racing confirm waits
  and then finds the run retired. Confirms share the lock and never block each other. Reject stays allowed.
  `guard_stale_automatic_confirm` (BEFORE UPDATE OF status, PROPOSED to CONFIRMED, AUTOMATIC) is the backstop for any
  other writer (23514, `stale_automatic_proposal`). The pin cannot disagree with the group: its foreign key already
  names the run's own (rule version, digest) and a pin is sealed once, so no pin check was added. The tracker's
  "policy-binding" rule is `guard_run_policy_frozen`: the policy id and version and the four threshold columns are
  immutable once OLD.status is not DRAFT (23514, `run_policy_frozen`, mapped to the existing 409
  `run_invalid_transition` of bind-policy). Known cost of the share lock: a certification waits for confirms in
  flight; a confirm holds it for one checker action, and BR-17c's account-day lock would replace it.
  (2) The candidate defect in the tracker ("`CertifyRun`'s preparer set keys automatic groups by `run_id`") is
  **verified and fixed**: with the old query, the preparer of a rejected automatic proposal of a superseded run, its
  checker, and the engine identity recorded on it (rotated since) could certify the successor, whose population holds
  the same lines. The set now takes every proposer, executor and checker of an automatic group that proposed on this
  run or touches an included line of its population, in any state. That can refuse a certifier who prepared a match
  of a superseded run's line; it is deliberate and consistent with how a manual match's preparer is already excluded.
  Verification: confirm after supersede on both endpoints (nothing half-applied, reject still works), every run
  status, manual groups untouched, a confirm that waits for an uncommitted supersede (and fails without the lock),
  confirms not blocking each other, raw SQL as the runtime role with a mutation check, every policy column on every
  non-DRAFT status plus the DRAFT cases, the certify defect reproduced against the old query, an unrelated group not
  widening the set, migration rollback and re-apply; 3 handler tests. Runbook (with a read-only query for existing
  stale proposals): `docs/runbooks/br17g-stale-proposals-and-policy-freeze.md`.

- **B44. Writers are serialised with certification (BR-17c, migration `000029`).** Two advisory locks per bank
  account, `bankrec_account_key` and `bankrec_account_day_key` (first 8 bytes of SHA-256 over
  `bankrec:acct:v1|tenant|acct` and `bankrec:acctday:v1|tenant|acct|date`, signed 64-bit), computed identically in
  Go and SQL (2,000-input key-equality test, plus the service waiting on a lock the SQL functions took). Start,
  freeze, certify and supersede take both exclusive, account then day, **before** any row lock; item declare,
  approve and reject take both shared; a wait over 5 s (`WithAccountLockWait`) or a refused try is SQLSTATE 55P03,
  mapped to `ErrReconciliationBusy` and HTTP 503 `reconciliation_busy` with `Retry-After`. READ COMMITTED is
  required; the helper refuses another isolation level. **Deviation from the tracker text:** the database
  triggers do not try both locks. Statement-level AFTER triggers on `statement_lines` (insert, update, delete) try
  the shared **day** lock; on `reconciling_items` (insert, update) the shared **account** lock. A line has a date
  and every matching flow updates a line, so that one trigger covers groups and allocations; an item is read by
  every later day's balance proof, so only the account lock excludes a certification of another day. A
  transaction never gets refused its own locks. **Bug found by the soak and fixed before commit:** triggers fire
  in name order, and BR-17a's `trg_guard_*` read the run's status, so with the lock triggers sorting after them a
  writer could pass that check just before a certification committed and win the lock just after (1 trial in 40);
  the lock triggers are named `trg_acct_lock_*` to fire first, and a test pins the order. Verification: raw SQL as
  the runtime role (refused on every statement type while the locks are held, allowed for another day, another
  account and shared holders), a mutation check per trigger, certification waiting for a writer in flight and
  seeing its result, a writer refused at once while certification holds the locks, every run operation waiting
  then giving up, items sharing the lock, mixed operations without 40P01, a seeded 40-trial soak where
  certification and a write to its own line race in both orders (never both succeed, the certificate always agrees
  with the live matched count), migration rollback and re-apply, one handler test. Cost: a 5,000-row UPDATE is
  within noise with the trigger (325 ms against 329 ms). Not tested: the isolation-level refusal (the service
  always opens READ COMMITTED). Runbook: `docs/runbooks/br17c-account-locks.md`.

- **B45. INSERT-path guards on populations and certificates (BR-17d, migration `000030`).** The four tables that
  freeze and certify a run refused UPDATE and DELETE but accepted an INSERT from any path. Now an INSERT needs this
  session to hold BOTH advisory locks exclusive (`bankrec_holds_account_day_exclusive`, reading `pg_locks` for this
  backend; migration 000029) for the row's tenant, account and date, and a run in the right state: DRAFT for a
  population and its bank and book lines (row-level BEFORE INSERT on populations; statement-level AFTER INSERT with a
  transition table on the line tables, one membership query per statement), and RUNNING, EXCEPTIONS_OPEN,
  READY_FOR_CERTIFICATION or REPERFORMED for a certificate. 23514, constraint `evidence_insert_guard`, mapped to
  `ErrEvidenceInsertGuard` (never a caller mistake, so not retryable). **Deviations from the tracker row:** the
  certificate rule is the four states `CertifyRun` accepts, not RUNNING only (RUNNING only would refuse real
  certifications); a legacy certificate (`run_id` NULL, `CertifyStatement`) is exempt; the "certificate requires its
  manifest (deferred check)" half was added by BR-17e's migration (000031, B46), which creates the manifest table.
  `bankrec_holds_lock` was **unverified for a non-superuser** until this change; it is now proven as the runtime role
  (it sees its own advisory locks in the right mode and nobody else's). The BR-17a test builder had to change: it
  wrote a population into a RUNNING run with no locks, exactly what the guard now refuses; it builds the day in one
  locked transaction into a DRAFT run, as `FreezePopulation` does. Verification: raw SQL as the runtime role for
  every table against seven lock variants (both exclusive passes; none, account only, day only, both shared, another
  day's locks and another account's locks are refused) and every run state, a legacy certificate, a mutation check
  per trigger, migration rollback and re-apply, a missing run. Cost: a 5,000-line population insert 184 ms against
  160 ms. Runbook: `docs/runbooks/br17d-insert-path-guards.md`.

- **B46. Certificate manifests, the evidence sequence and the database clock (BR-17e, migration `000031`).**
  `reconciliation_certificate_manifests`: one append-only row per run-based certificate, written by `CertifyRun`
  after the certificate and the clearing, in the same transaction, under the exclusive locks. `manifest_text` is
  canonical JSON per RFC 8785 (own encoder: keys sorted by UTF-16 code unit, minimal escaping, integers only, floats
  refused, money as decimal strings), `manifest_sha256` its SHA-256, and a CHECK re-verifies the digest over the
  stored text so a mismatched row cannot be stored; the text must be an object whose `schema_version` equals the
  column. It is built from the values the certification computed (the matched lines, the book lines with their
  state and the explaining item, the carried-forward items the balance proof counted, the proof's figures, the
  population hashes, the policy, the matching pin, the preparers), not re-derived, and holds no live join. A
  run-based certificate must have its manifest by COMMIT (deferred constraint trigger, `certificate_manifest_required`),
  which completes BR-17d; the manifest insert needs the exclusive locks and must describe its own certificate.
  `bankrec_evidence_seq` is stamped by triggers: `decided_seq` (groups confirmed or rejected, items approved or
  rejected), `reversed_seq` (groups), `cleared_seq` (items; **an addition to the tracker's list**: without it a later
  clearing cannot be ordered against an earlier certificate) and `evidence_cutoff_seq` on the certificate. The same
  triggers overwrite `decided_at`, `reversed_at`, `cleared_at` and, for a run-based certificate, `certified_at` with
  `clock_timestamp()`, so a caller can neither supply a sequence nor a time (tested by forging both). Rows from before
  the migration have NULL stamps and no manifest. **The tracker's "reproducible after the fact" is by storing, not
  re-deriving:** the scratch prototype rebuilt the manifest from history as of `certified_at`; the production
  manifest is written when the certification decides, so nothing has to be reconstructed. New read endpoint
  `GET /v1/reconciliation-runs/{run_id}/certificate-manifest` (404 for a run with no manifest). `computeBalanceProof`
  now also returns per-item evidence (`BalanceProof.OpenItems`, not in the API response). Verification: the real
  `CertifyRun`'s manifest verifies (digest, canonical re-serialisation, no whitespace), reproduces every stored
  certificate field from the manifest alone, stays byte-identical after a later run clears the item it counted, its
  run is superseded and a line is unmatched; the manifest is immutable and tamper-evident as the runtime role
  (update, delete, duplicate, wrong digest, wrong shape, non-object, schema mismatch, other run); a certificate
  cannot commit without it (with a mutation check, and the manifest guard's lock rule shown on the bare certificate
  that check leaves); the sequence orders a group birth, a confirm, a reversal, an approval, a certification and a
  clearing strictly; the RFC 8785 encoder has its own unit tests; migration rollback and re-apply; one handler test.
  Not done: the manifest content, hash and retention still need Evidence, Finance Controls and Platform Architecture;
  the legacy certificate (`run_id` NULL) is exempt; there is no purge. Runbook: `docs/runbooks/br17e-certificate-manifests.md`. (The down migration was made non-destructive afterwards: B47.)

- **B47. Expected-version / ETag on the certification commands (BR-13, part; migration `000032`) and a
  non-destructive rollback of `000031`.** Required by ZS-API-001 A-08/§10, ZS-SVC-E-001 §4 and ZS-CONTROL-001 §25, not an
  engineering choice. `version` on `reconciliation_runs` and `bank_match_groups` (items already had one), advanced by
  a BEFORE UPDATE trigger on any real change so no caller or raw writer can set it. `ETag` is `"<version>"` on every
  GET and command response; `If-Match` is required on run freeze/certify/reperform/bind-policy, group
  confirm/reject/reverse and item approve/reject (428 missing; 412 malformed, weak, list, `*` or stale). The store
  compares under the row lock, after the idempotent-replay path (a retry whose version has since moved still gets the
  original result). The expected version travels in the context (`domain.WithExpectedVersion`) so internal flows and
  the many existing callers are unchanged. A weak or wildcard validator is refused (RFC 9110 strong comparison; `*`
  would defeat the guard). **Also:** `000031`'s down migration no longer drops the manifests (ZS-QA-001 §18:
  "No rollback plan may depend on deleting posted/regulated records"; CONTROL inv 13): it renames them
  `reconciliation_certificate_manifests_retained`, keeps them append-only with a trigger, keeps the sequence columns
  and the sequence, removes only behaviour; the up migration renames the table back. Not done (tracked): the
  protected-field fingerprint, the durable `Idempotency-Key` header, and expected version on single-line commands.
  Verification: the version advances only by real changes and cannot be forged (as the runtime role); stale and
  future versions refused on certify, supersede, freeze, bind-policy, group decision and item decision, each leaving
  nothing written; replays succeed; 8 racing certifiers with one version make one certificate; a second reviewer who
  read the old version is told 412, not "invalid transition"; every protected route is behind If-Match and the
  append-only creates are not; migration rollback and re-apply for both migrations, including a manifest issued before
  the rollback being readable and still immutable while retained. Runbook: `docs/runbooks/br13-expected-version.md`.

- **B48. Durable Idempotency-Key (BR-13, part; migration `000033`).** Required by ZS-API-001 §9/§9.1, ZS-SVC-E-001 §4
  and ZS-CONTROL-001 §25. Reuse was investigated first: there is no shared library (each service is its own module; about
  25 table shapes across about 60 services). Two families exist: an HTTP response cache with a claim in its own
  transaction (banking-connector-svc and three others), which has a crash window (a command that commits and dies before
  storing its answer is re-run after the lease), and the platform's transactional claim (financial-close-svc
  `command_idempotency`). Chosen: the transactional claim, extended to the §9.1 key (tenant + principal + route
  template + key) and a stored result (the original status and body, not the resource's current state).
  `withRLSResult` claims the key with `INSERT ... ON CONFLICT DO NOTHING` inside the command's transaction, runs the
  command, and records the result before COMMIT; a deferred constraint trigger refuses a claim committed without a
  result, so no key is ever in flight. A concurrent identical attempt waits on the key and replays; a different request
  under the key is `ErrIdempotencyKeyConflict` (409 `idempotency_key_reuse_conflict`). The HTTP middleware (`idempotent`)
  validates the key, computes the semantic fingerprint (canonical JSON via the new `canonjson` package, with numbers
  normalised), and does the replay pre-check before any other work, ahead of `If-Match` (§5). Defaults chosen for the
  five open questions, all reversible: transactional claim with a stored snapshot; correlation-id replay paths kept as a
  legacy safety net; a second certify with another key still returns the existing certificate; claims are never
  deleted; `If-Match` is outside the fingerprint. Defects reproduced first (throwaway test, removed): a retried group
  confirm answered "invalid transition", a retried unmatch the same, declaring an item twice with the same correlation id
  but a different body silently returned the first item, and a supersede retried by another principal returned the
  original successor. Verification: replay of the original result and status, a changed request, scope, refusal and
  rollback leaving the key unconsumed, replay before the version check, ten concurrent first attempts running once,
  concurrent different requests, an uncommitted first attempt neither running beside nor poisoning the retry (both
  outcomes), each wrapped command claiming once, the table as the runtime role (append-only, completed-at-commit,
  success results only, tenant isolation), migration rollback that keeps the records and re-apply that restores them,
  and handler tests for the key rules, replay, conflict, the fingerprint, fail-closed and the writers. Runbook:
  `docs/runbooks/br13-idempotency-key.md`.

## C. Duplication vs. genuine difference

### C1. Where this service duplicates a pattern another service solved better

- **Run/policy/certification lifecycle.** `financial-control-svc` models
  lifecycle, result and certification as three dimensions, with a separate
  `ControlCertification` record, late-data exceptions, revocation and a close
  gate. `reconciliation-engine-svc` seals a `certificationManifest` with both
  populations by content hash, declared counts/totals, tolerance, rules hash,
  manual matches and the certifier's authority snapshot. BNK-05 is a third,
  thinner variant: one lifecycle, no result dimension, a certificate with only
  a matched count, and no late-data sweep. The right move is to reuse one of
  those models (or the shared control-population contract), not to grow a
  fourth.
- **Population snapshots.** `reconciliation-engine-svc`'s
  `population_snapshots` are two-sided, generation-aware, and carry
  `declared_row_count`, `declared_totals`, `source_watermark`, `spec_ref` and a
  content hash. BNK-05's `reconciliation_populations` /
  `reconciliation_population_lines` freeze one side from its own table and
  compute a local hash. The local hash/count/total are a useful start, but they
  are not an independent completeness proof; the `reconciliation-engine-svc`
  shape is stronger and already tested.
- **Certification segregation of duties.** BNK-05 now copies
  `reconciliation-engine-svc`'s `CheckCertifierIndependence` and the
  complete-preparer set. This is a **good** duplication: the rule is identical
  (a preparer cannot self-certify), and the shared shape makes it auditable.
  It should stay aligned with the engine's implementation.
- **Legacy completion vs. run certification.** `CompleteStatement` duplicates
  the certification idea with weaker rules (A7). Unlike the SoD function, this
  duplication is not an improvement; it should delegate to run certification
  or be retired.
- **Read authorization.** `payment-status-svc` added a `payment.status.read`
  check to its read endpoints; BNK-05 kept tenant-only reads (A10). The
  tenant-scoping pattern is correctly duplicated from general-ledger-svc, but
  the read-authz pattern was not.
- **Event envelope/outbox.** The shared `envelope` + `eventing_outbox` +
  `inbox` pattern is correctly reused; this is not a deviation. The only
  BNK-05-specific issue is the event naming/payload thinness (B4/A13).

### C2. Where the service genuinely differs for good reason

- **Bank-specific exact verification.** `verifyJournalMatches` checks that the
  journal is `FINALIZED`, belongs to the same legal entity, posts to the
  line's `gl_cash_account_code`, and moves the exact amount in the right
  direction. `verifyCanonicalMatch` checks the BNK-03 canonical transaction's
  status, tenant, currency and exact amount. A generic control run cannot
  express the cash-account/direction check; this is a genuine BNK-05 control
  and should be preserved when the book-side population is added.
- **Line-level maker-checker manual matches.** `financial-control-svc` has no
  manual match at all (its A5). BNK-05's propose/confirm/reject path is a real
  bank-reconciliation capability; the gap is evidence/approval (A6), not the
  existence of the path.
- **Payment-status conflict join.** The consumer that turns
  `PAYMENT_STATUS_CONFLICT_RAISED` into `evidence_conflicts` is a genuine
  BNK-05/BNK-07 boundary join, not something `financial-control-svc` models.
  It should be extended to block certification (A9), not removed.
- **Financial-close period check.** Checking the period is open before
  certification is a genuine close-window integration and is stronger than a
  pure in-service control. Keep it; add the legacy path to it (A7).
- **Per-account, per-statement-date granularity.** A bank reconciliation is
  naturally scoped to one account and one statement date, not to a control's
  period/entity scope. The lighter run model is appropriate for that
  granularity. This does not justify the missing book side (A1): the same
  account/date can and should have a two-sided population.
- **Reperformance as supersede + new DRAFT.** Reusing the existing run row and
  preserving the old certificate is a reasonable BNK-05 correction model. The
  gap is that reperform does not refreeze/rematch and does not mark the old
  certificate (B1), not that it differs from a generic control run.

## D. Verification

**C2 cross-service fix (2026-10-24).**

- Environment: a fresh disposable `postgres:16-alpine` container
  (`c2-contract-pg`, `127.0.0.1:55433`, database `recon_test`), with
  `TEST_DATABASE_URL` set.
- `go build ./...`, `go vet ./...` and `go vet -tags=integration ./...` pass.
- `go test -count=1 -p 1 ./...` and `go test -tags=integration -count=1 -p 1
  ./...` pass: 119 passes and 1 skip.
- The skip is `TestCanonicalMatch_AgainstRealBankingConnector`, which needs a
  running connector. It was run separately against the real
  banking-connector-svc binary on database `connector_e2e`, in both
  enforcement modes; see banking-connector-svc's register, section D.

**Original survey (2026-10-22).**


- Before changes: `go test -count=1 ./...` passed.
- After changes: `gofmt` applied; `go build ./...` passed;
  `go test -count=1 ./...` passed.
- Integration suite: a fresh disposable `postgres:16-alpine` container
  (`bankrec-it-20261022`) on `127.0.0.1:55444`, database `bankrec_it`,
  `TEST_DATABASE_URL=host=127.0.0.1 port=55444 dbname=bankrec_it user=postgres
  password=postgres sslmode=disable`,
  `go test -tags=integration -count=1 -timeout=400s ./...` passed every
  package (`internal/store` 6.998s). The container was removed afterwards.
- The new governance tests were re-run against a second fresh database
  (`bankrec_it2`) to confirm they actually execute: all seven passed —
  `TestCertifyRun_RunCreatorCannotCertify`,
  `TestCertifyRun_MatchProposerCannotCertify`,
  `TestCertifyRun_CountsExceptionAndPendingAsUnresolved` (exception and
  pending subcases), `TestCertifyRun_EnforcesMaxUnresolvedAmount` (blocked,
  within, other-currency subcases),
  `TestCreatePolicy_WideningCheckedAgainstEveryActiveRun`,
  `TestCreatePolicy_WideningChecksUnresolvedAmount`, and
  `TestCertifyRun_ConcurrentCallsProduceOneCertificate`.
- The store integration harness applies every `*.up.sql` by glob and drops
  only a subset of tables; a second run against the same database fails on
  `evidence_conflicts` already existing. A fresh database per integration run
  is required. This is a test-harness limitation, not a service defect.
- Existing coverage for the pre-existing behavior remains: the frozen-
  population/late-data test (`TestCertifyRun_EvaluatesFrozenPopulationNotLateData`),
  the policy-widening test (`TestCreatePolicy_WideningBlockedWhenRunActive`),
  the run-level SoD test (`TestCertifyRun_RejectsSelfCertification`), the
  conflict store tests, and the tenant-isolation suite.
- **B49. Expected version and Idempotency-Key on the single-line, policy, conflict and rule commands (BR-13, part; migration `000034`).**
  Same requirements as B47/B48 (ZS-API-001 A-07/A-08, §9, §10; ZS-SVC-E-001 §4; ZS-CONTROL-001 §25). `statement_lines`
  gains `version`, advanced by a BEFORE UPDATE trigger that compares the whole row (`NEW IS DISTINCT FROM OLD`) rather
  than the jsonb round trip used for runs and groups, because this is the high-volume table. `withRLSLine` runs, in one
  transaction: claim (replay returns here) -> row lock and expected-version check -> the command -> re-read of the line as the
  stored result, so a replay returns exactly what the first call committed; the handlers answer from the same re-read and
  set the ETag. Also keyed: ingest, policy create, evidence-conflict raise/resolve, rule-set create, rule version create
  and approve (rule versions are append-only and addressed by number, so they take a key but no `If-Match`). Not keyed, with
  reasons in the runbook: auto-match (batch of inner commands; a claim in the context would be consumed by the first),
  the legacy complete-statement, bind-matching-rules (two-phase, idempotent by construction). Verification: version
  advances only on a real change and cannot be set by the caller; stale `If-Match` refused with no side effect; the
  same read cannot be used by two reviewers; replay, key conflict and refusal leaving the key free; handler suite.
  Runbooks: `docs/runbooks/br13-expected-version.md`, `docs/runbooks/br13-idempotency-key.md`.
- **B50. Certification protected-field fingerprint (BR-13 remainder; migration `000035`).** Requirement: ZS-SVC-E-001 §4;
  the field set and behaviour are the CTO directive ZS-BNK05-CTO-001 D1 (proposed 2026-12-09, owner sign-off pending: this
  is built behind `BANKREC_REQUIRE_CERT_FINGERPRINT`, default off, as the directive's gates require). `evaluateCertification`
  was extracted from `CertifyRun` unchanged so the preview and the certification run the same checks; the manifest's
  evidence builder was split into `reviewEvidence` (shared) and the certificate-specific part, so the fingerprint binds exactly
  what the manifest states. Deviations from the letter of D1.3: the digest is returned by a dedicated
  `certification-preview` endpoint, not on the run GET, to keep ordinary reads cheap; D1.6's close authorization and
  attestation record are not built (D3 and the owners). Manifest schema is now 2 (adds `protected_fingerprint`); schema-1
  manifests are read as written. Verification: golden vector checked in Go and independently in Python, sensitivity to
  child amount, status, policy, balance, sequence and membership, key-order stability, floats refused; preview stable,
  read-only and lock-free; mismatch refused with no side effect; required mode; retry returns the original; migration
  rollback and re-apply; handler codes 412/428. Runbook: `docs/runbooks/br13-certification-fingerprint.md`.
- **B51. Auto-match batch idempotency (BR-13; CTO directive D7).** The batch is one logical operation over many transactions
  because every candidate calls the ledger or banking connector before writing. A claim in the request context
  (what the other commands use) would be taken by the first inner match and refused by the second, so the batch uses
  `idempotentBatch`: the claim goes to the handler, each candidate claims a derived key in its own transaction (replayable
  result), and the summary is stored last by `RecordCommandResult` (claim and result together, so no key is ever in
  flight). Incomplete batches (a dependency down) are returned but not stored. Overlapping batches are fenced by the
  existing exclusivity constraints, not a new lock. A candidate refused before its store call (verification failed) stores
  nothing, so on a resumed batch it is re-evaluated; that can only complete the operation, never double-allocate. Tests:
  stored summary and replay without re-applying, resumed batch, final vs retryable refusals, same-key-different-body 409,
  summary twin race, two batches racing for one line (exactly one allocation). Runbook: `docs/runbooks/br13-idempotency-key.md`.
- **B52. Outstanding-item clearing rules (BR-17f; CTO directive D2; migration `000036`).** Built per the directive's disposition,
  pending Accounting and Finance Controls sign-off; every rule is a refusal, so none loosens an existing control. D2.1 strictly-later
  clearing in the clearing statement and a database trigger; D2.2 carry-forward only from a CERTIFIED run for an earlier date (the
  proof's old "not superseded or failed" test also let a running origin and a later-dated declaration into an earlier day's proof)
  with the origin certificate id and manifest digest recorded per carried item in the manifest; D2.3 certification refuses
  any pending item (the previous tolerance-based refusal remains for the rest) and decisions on a closed run are refused by the
  database; D2.4 no declaration for a matched or already-explained journal (declare path and an advisory-locked trigger) and whole-item
  exact-amount clearance. Deviation: the clearing run's date is compared with the declaring run's, not with a cadence (the
  directive's predecessor-chain completeness needs an approved cadence that does not exist). Existing certificates and
  manifests are not rewritten; manifest items gain two fields inside schema 2 (not yet pushed). Verification: earlier-dated run does
  not clear; raw SQL cannot clear with a same-day, earlier, other-account or failed run; uncertified origin excluded and carried
  once certified, with lineage; pending refused at certify and decision refused on a closed run; double counting refused;
  mutations of the clearing and carry predicates fail the tests; migration rollback and re-apply. Runbook:
  `docs/runbooks/br17f-item-clearing-rules.md`.
- **B53. Governed supersession of a certified run (BR-17h; CTO directive D3; migration `000037`).** Built per the directive's
  disposition, pending Finance Controls, Accounting and financial-close sign-off; default off (`BANKREC_RUN_SUPERSEDE_GOVERNED`).
  Request, independent decision (approver differs from requester and original certifier), execution and cancel, each an append-only
  event row plus an outbox fact; the schema enforces the lifecycle, separation of duties, one open request per run, CERTIFIED-only
  and the 24-hour approval window (my choice, not in the directive) against raw SQL. The successor's certifier must differ from the
  requester, approver and executor (the directive's "independent"; whether the original certifier is also excluded is open).
  Deviations: (1) the period grant is built in financial-close-svc (ACC-14, its B19, migration `000027`) and consumed over HTTP
  by `close.GrantClient`; execute takes `period_grant_id`, fails closed on a refusal or an outage, and stores the grant reference.
  Neither service has the feature switched on. The successor's certification consumes a FRESH grant scoped to the successor run
  (D3.2; `period_grant_id` in the certify body, consumer request id `<request id>:certify`, fail closed, recorded in
  `certificate_authority_evidence.period_authorization_ref`, migration `000039`, store backstop); `CertifyRun`'s existing
  period-open check still runs. Not covered: the grant is not re-issued if the certification retry happens after the period
  revision moves (the close service then refuses, correctly). (2) The prior certificate is not kept
  effective until a successor certifies: execution supersedes the run at once, so close is blocked by the absence of a CERTIFIED
  run; no amendment-pending flag, effective-pointer promotion or downstream-impact marking. (3) "Book" and "certificate" are not
  separate grant scope fields (the run id names its certificate). (4) The plain reperform route keeps accepting runs that are not CERTIFIED (the directive's CERTIFIED-only
  applies to the governed path). (5) Event schemas are added under `contracts/events/`; there is no separate catalogue entry.
  Verification: integration tests for the happy path, every refusal, expiry and a raw-SQL backstop; handler tests for the fail-closed
  execute path. Runbook: `docs/runbooks/br17h-governed-supersession.md`.
- **B54. Legacy statement completion: modes and deprecation metadata (BR-17i / BR-06; CTO directive D6.2; no migration).** The
  legacy `.../statements/{date}/complete` route certifies from a matched-line count with no population, proof, policy or run, and
  can leave a day with both a legacy and a run certificate. Added, all defaulting to today's behaviour pending console-owner,
  BNK-05 API owner and Finance Controls sign-off: `BANKREC_LEGACY_COMPLETE_MODE` (`allow`, `guarded` refuses a day with a live run
  under the account-day lock, `block` refuses everything with 409 `legacy_completion_disabled` and a successor-version link) and
  `BANKREC_LEGACY_DEPRECATION_AT` (an RFC 3339 time that adds `Deprecation: @<unix>` per RFC 9745). Deviations: no `Sunset` header
  and never a 410 (the directive requires an agreed date, client inventory, a full close cycle of zero calls and a rollback
  rehearsal); no deprecation date is invented, so the header is off until configured; starting a run on a day that already has a
  legacy certificate is still allowed (the directive does not say to prevent it); the console changes (`PENDING_CONFIRMATION`,
  fail-closed unknown statuses, run panel) are not in this repository. Verification: handler, config and embedded-Postgres tests
  including a retry of an earlier completion after a run starts, a FAILED run not owning the day, flag-off unchanged, and mutations
  of the guard predicate. Runbook: `docs/runbooks/br17i-legacy-completion.md`.

- **B55. Certification authority and SoD evidence (BR-17j; CTO directive D1 attestation; migration `000038`).** The Authorization
  standard (ZS-IAM-001 §8.2/§20) requires a material decision's evidence (decision id, policy set version, obligations, reason
  codes, expiry) to be persisted, and the Reconciliation Control Framework's `ControlCertification` requires the certifier's
  authority snapshot and the segregation-of-duties outcome. Built: `authz.HTTPClient.Decide` returns the full PDP decision for
  `BANKREC_CERTIFY` (never cached, a grant without a decision id fails closed); the handler refuses obligations this service does
  not understand (`unmet_authorization_obligation`, a PEP never downgrades an obligation); `CertifyRun` revalidates, in the
  certificate's own transaction, that the decision is still live (`authority_decision_expired`) and writes the append-only
  `certificate_authority_evidence` row (certifier, run version, decision, SoD result `PASSED`, the sorted preparer set tested,
  certified_at); `GET /v1/reconciliation-runs/{run_id}/certificate-authority` reads it. Database backstop: update/delete refused,
  SoD result must be `PASSED`, the certifier can never be in the recorded preparer set. **Deviations:** (1) a certifier call through a
  client that cannot return a decision (test doubles only; the production client always can) records `decision_captured = false`
  rather than refusing; (2) certificates issued before this migration have no row and are never back-filled; (3) the authority
  snapshot is the PDP decision (grants matched are not in `/v1/authorize`'s response today, so `matched_grants` and
  `negative_controls` are not stored; the canonical `/internal/authorization/decisions` carries them and is the follow-up);
  (4) the known-obligation list is this service's own choice and needs Finance Controls/IAM to confirm; (5) supersession request,
  approve/reject, cancel and execute record the same PDP decision (id, basis, policy set version, obligations, expiry) under an
  `authority_decision` key in the append-only `run_supersession_events.detail`, revalidated in the same transaction (a lapsed
  decision aborts the change; unknown obligations are refused first), with no new migration; the outbox events are unchanged.
  Verification: domain, client, handler and embedded-Postgres tests, with
  mutations of the expiry and obligation checks both caught. Runbook: `docs/runbooks/br17j-certification-authority-evidence.md`.
- **B56. Authorization is rechecked when an idempotent command is replayed (BR-13; CTO directive D7; migration `000040`).** The
  directive's command-processing contract says "recheck authorization on replay; never expose another principal's data". A keyed
  command now records, with its claim, the distinct authorization checks (legal entity and action) it passed (the authorization
  client is wrapped once, in `handler.New`, so every check is collected without touching the individual handlers); a replay asks
  authorization-svc again for each before returning the stored result: refused is 403 `authorization_denied`, unavailable is 503
  (fail closed), and in both cases the stored body is not sent. **Deviations:** claims written before this migration have no
  recorded checks (NULL) and replay as before, since nothing is known to recheck; only checks that PASSED are recorded; the
  recheck uses the client's 5-second decision cache like any other check; the archive/tombstone, legal hold, claim-age and
  archive-lag monitoring parts of D7 are not built (no purge exists, and the retention policy is the owner's). Verification: handler
  tests (recorded with the claim, rechecked on replay, withdrawn permission, outage, legacy claim) with a mutation of the loop
  caught, and an embedded-Postgres test of storing and reading the checks. Runbook: `docs/runbooks/br13-idempotency-key.md`.
- **B57. Downstream impact and the close blockers of a governed supersession (BR-17h; CTO directive D3.3/D3.4; migration `000041`).**
  Built: executing a supersession finds the later runs of the account that relied on the superseded run's items (a run that cleared
  one, or a CERTIFIED run on or after the item's transaction date that carried an APPROVED one forward) and records an OPEN
  `run_review_requirements` row for each, in the same transaction, listed in the `supersession.executed` event
  (`review_required_run_ids`). `GET /v1/reconciliation-runs/period-status` now reports per account `amendment_pending` (an executed
  supersession whose successor is not yet certified) and `review_required_run_ids` (OPEN requirements) so period close can block;
  `GET .../{run_id}/review-requirements` lists them; `POST .../review-requirements/{id}/resolve {"note"}` (action `BANKREC_CERTIFY`)
  closes one, and the resolver must differ from the request's requester and executor (service and database trigger). Append-only.
  **Superseded by B59 for the pointer part:** the effective-certificate pointer is now built. The paragraph below explains why the
  prior RUN is still marked SUPERSEDED at execution.
  **Not built, and why:** D3.3 asks that the prior certificate stay effective ("amendment pending") until the successor certifies and
  then be promoted atomically. That cannot be done by a flag. Every exclusivity guarantee of BR-03a, BR-17b and D2.4 (one live run per
  account-day, one active claim per journal and per bank line, one live item per journal) is enforced against the CERTIFIED run's
  rows and is released only when the run is SUPERSEDED, so a successor that coexists with a still-effective original could neither
  re-match nor re-declare anything the original holds. Doing it means re-scoping those unique indexes and triggers to an "effective
  set" across five migrations, and a financial-close contract for the interim state; it was not attempted without owner sign-off.
  Today the effect for close is the directive's own ("prevent close sign-off until resolved"): the account has no CERTIFIED run
  until the successor certifies, and `amendment_pending` says why. The prior certificate is kept exactly as issued (never altered
  or deleted). financial-close-svc reads both fields and blocks close (financial-close B20). Verification: embedded-Postgres
  tests (cleared-by-later-run, carried-forward, nothing-relied, retry, period status, resolver independence, raw SQL) with mutations of
  both impact branches caught; handler tests. Runbook: `docs/runbooks/br17h-governed-supersession.md`.
- **B58. Idempotency archive, legal hold and monitoring figures (BR-13; CTO directive D7 "Archival and deletion design"; migration `000042`).**
  The directive's decision is NO PURGE NOW; it also requires the archive to exist and be tested before any purge can be approved.
  Built: `command_idempotency_archive` (append-only tombstone of a COMPLETED claim: tenant scope, command identity, request hash,
  status, SHA-256 of the result, the stored result, the authorization checks, timestamps; the only permitted change is a lawful
  expiry of the payload) and `command_idempotency_legal_holds` (tenant-wide or per route; release is recorded, never deleted).
  Store functions: `ArchiveCompletedCommands` (COPIES only claims that completed at least 30 days ago, are not in flight, are not
  covered by an active hold and are not yet archived; a shorter age is refused), `VerifyCommandArchive` (recomputes digests against
  the hot rows), `Place/ReleaseLegalHold`, `IdempotencyStats` (hot and archived counts, archive lag, unfinished claims, holds, bytes).
  With `BANKREC_IDEMPOTENCY_ARCHIVE_LOOKUP=true` an old-key retry whose hot row is missing is answered from the archive: the same
  request replays the archived result (header `Idempotency-Archived: true`, authorization rechecked as in B56), a different one is 409
  `idempotency_key_reuse_conflict`, an expired payload is 409 `idempotency_result_expired`; the command is never executed again.
  **Deviations / not built:** the service never deletes a hot claim (its DELETE guard is untouched) and ships NO purge; nothing
  calls `ArchiveCompletedCommands` on a schedule (no job runner here: it is an operator or future-job entry point); there is no HTTP
  route for holds; payload minimisation/encryption, jurisdiction schedules and the hot interval are the Retention owner's and
  Legal/Privacy's to set; metrics export of `IdempotencyStats` and alerting are not wired (the service has no metrics
  infrastructure). "Restore" is not rehearsed beyond the digest verification. Verification: embedded-Postgres tests for the 29/31-day
  boundary, the minimum age, hold and release, idempotent re-run, tenant isolation, digest tamper detection, append-only, answered-from-archive
  (replay, conflict, expired, lookup off) with mutations of the hold and age checks caught; handler and config tests.
  Runbook: `docs/runbooks/br13-idempotency-key.md`.
- **B59. Effective-certificate pointer: amendment pending and atomic promotion (BR-17h; CTO directive D3.3; migration `000043`).**
  Built: `effective_run_certificates`, one row per (tenant, bank account, statement date), is the "effective pointer" and its primary
  key is "at most one effective certificate per scope". EFFECTIVE names the certificate that proves the day. Executing a supersession
  (governed or the plain route) marks the pointer AMENDMENT_PENDING: it keeps naming the prior certificate AS ISSUED (never altered
  or deleted), the successor run and, for a governed amendment, the request. The successor's certification promotes the pointer to the
  new certificate in the SAME transaction as the certificate (after the run is CERTIFIED), appends the facts to
  `effective_run_certificate_history` (CERTIFIED, AMENDMENT_STARTED, PROMOTED) and adds `promoted_from_certificate_id` /
  `amendment_request_id` to the `run.certified` event. A database trigger holds the lifecycle against any writer (no delete, scope
  immutable, a pending amendment keeps the prior certificate, a promotion must name the CERTIFIED run's own certificate and change it).
  `period-status` returns the pointers (`effective_certificates`) and `amendment_pending` from them. A request or an approval alone
  changes nothing: the prior certificate stays effective until execution. Existing CERTIFIED non-superseded runs are backfilled as
  EFFECTIVE; amendments already in flight before the migration get a pointer at their next event.
  **Deviation from the directive's letter:** the directive says the prior certificate stays effective during the amendment and the old
  evidence is not marked superseded when a successor is requested. Here the prior certificate is NOT effective during the amendment
  (the pointer says AMENDMENT_PENDING, the account-day is unproven and close is blocked) and the prior RUN is marked SUPERSEDED at
  execution. Reason: statement-line state and the BR-03a/BR-17b/D2.4 exclusivity guards belong to one run at a time (a line of a
  CERTIFIED run cannot be updated, and one journal or bank line has one active claim), so a successor cannot re-match anything while
  the original is still CERTIFIED; making them coexist means per-run line state, which is a rewrite of the matching model. Under the
  pointer the control outcome is the one the directive states ("prevent close sign-off until resolved", one effective certificate,
  atomic promotion, nothing deleted), with the interim state stricter rather than looser. A successor that never certifies leaves
  the pointer AMENDMENT_PENDING until a later run of the day certifies (a FAILED successor frees the day for StartRun). financial-close-svc
  does not read the pointer itself, but blocks close on its two signals (`amendment_pending`, `review_required_run_ids`; financial-close B20). Verification: embedded-Postgres tests (governed amendment end to end, the plain route, an uncertified
  supersede, raw-SQL backstop, one pointer per account-day) with a mutation of the pending marking caught. Runbook:
  `docs/runbooks/br17h-governed-supersession.md`.
- **B60. The matching engine's exact passes (BR-04b; CTO directive D4; no migration).** Built from the tracker row and D4.1 to D4.4: `domain.PlanExactMatches` is a pure, deterministic planner (candidate order never changes the plan) and `RunMatchingEngine` executes it through `recordEngineMatchTx` in one transaction. Interpretations a reviewer may reverse: (1) *ambiguity* is a key held by more than one line or journal on EITHER side; all of them are withdrawn for the rest of the run and the bank lines become `EXCEPTION` (a line with no candidate stays plainly UNMATCHED: that is an outstanding item, not an exception); (2) *duplicates* are judged only among bank lines that carry a reference (identical blank-reference lines are not evidently the same item) and duplicate journals are reported, never flagged (the books are not this service's); (3) an EXACT_KEY match is on LITERAL reference equality after trimming, case-sensitive, because no verified alias exists yet (D4.1/D4.2): the safe use is a rule set that keeps EXACT_KEY at PROPOSE until Treasury/GL settle the reference; (4) a journal is one matching unit (its cash-account postings netted, its reference/date only when its lines agree); (5) only 1:1 matches are made (D4.3 "enable only tested cardinalities"); (6) EXCEPTION and PENDING lines are never re-matched by the engine, so a person's flag stands. A tolerance pass is skipped and reported (BR-04c). Off by default (`BANKREC_MATCHING_ENGINE`). Route `POST /v1/reconciliation-runs/{run_id}/run-matching` reuses the `BANKREC_MATCH` grant; the legacy `/auto-match` route still refuses pinned runs. Verification: pure-planner tests (shuffle determinism, no double use over random inputs), embedded-Postgres tests (end to end, rerun, atomic rollback under an injected fault, concurrent runs, claimed journal, refusals, exact money, human-flagged exceptions) with mutations of the UNMATCHED-only and live-claim predicates caught; handler and config tests. Runbook: `docs/runbooks/br04b-matching-engine.md`.
- **B61. The frozen candidate window and the date-tolerance pass (BR-04c; CTO directive D4.4; migration `000044`).** Built as in `docs/architecture/br04c-frozen-candidate-window-design.md`. Interpretations a reviewer may reverse: (1) a window is COPIED into append-only tables, so no ledger "as of" cut is needed (an `entry_seq` cut would be unsound anyway: it is a BIGSERIAL assigned at insert, not commit order); (2) postings dated after the statement date are never candidates and same-day ones are left to the exact passes, so only postings 1..N calendar days earlier are offered; (3) a journal held by a live reconciling item is never offered (an outstanding item is cleared by its own governed act); (4) the tolerance is whatever the pinned governed policy says, capped at 10 days, zero = dormant; (5) CALENDAR basis only (BUSINESS is refused by the BR-04a pin); (6) the tolerance pass runs after all exact passes whatever its position in the rule set; (7) the pass only proposes. `RecordEngineMatch` gained a `FromWindow` path, the one deliberate loosening, refused unless it agrees with the pass kind in both directions and re-checked against the window, the pin and the line. general-ledger-svc's `account-postings` gained additive attributes `journal_status`, `reversal_of_journal_id`, `posted_at` (not in the watermark). Routes: `POST /v1/reconciliation-runs/{id}/freeze-candidate-window`, `GET .../candidate-window`; off with the engine flag. Verification: pure planner tests (boundaries, direction, ambiguity, shuffle determinism, exclusions, hash), embedded-Postgres tests (freeze once, refusals, append-only, proposal then human confirmation, dormant without a window, reversed/same-day not offered, ambiguity, held journal, strict recording path) with mutations of the date-range and as-of predicates caught; handler, bookpop and GL tests. Runbook: `docs/runbooks/br04c-candidate-window.md`.
- **B62. Stable financial identity: the `STABLE_IDENTITY` pass (BR-04e; CTO directive D4.1/D4.2; migration `000045`).** Interpretations a reviewer may reverse: (1) identity is a verified chain, not a shared string: bank line `bank_reference` -> a SETTLED, conflict-free payment whose `CONFIRM_SETTLEMENT` evidence carries that reference as its bank or provider reference (payment-status-svc, read-only) -> that payment's instruction reference (`source_reference`) -> the journal whose recorded ledger origin object id equals it (general-ledger-svc, read-only, from the `accounting_events` row linked to the journal) -> the journal's cash-account leg (the engine already nets the run's frozen book population per journal). (2) D4.2 owner: the producer of the payment records the origin and the settlement evidence; BNK-05 reads both and writes neither, and never manufactures payment evidence. (3) Both inputs are COPIED into an append-only snapshot (`reconciliation_identity_snapshots/origins/aliases`, one per run, content-hashed, re-derived on every load) so what a match relied on is stored, and the exact link of every identity match is stored with its group (`bank_match_group_identity_links`). (4) Only a unique chain auto-matches: one line, one payment, one journal, same exact signed amount (so direction), same currency, a known journal date not after the bank line's; any ambiguity (a reference resolving to several payments, several lines for one payment, several journals for one origin) or disagreement (amount, currency, date) sets the line aside as an `AMBIGUOUS_IDENTITY` / `IDENTITY_MISMATCH` exception and withdraws the journal for the run; a verified payment with no ledger posting yet stays unmatched. (5) A rule set may let the pass CONFIRM (no checker, like an exact key) or PROPOSE; confidence class `VERIFIED_IDENTITY`. (6) `RecordEngineMatch` re-proves the chain from the stored snapshot on the strict path (one line, one journal, `ResolveIdentityLink`) and refuses anything else; the identity pass never takes its counterpart from the candidate window. (7) A journal whose frozen postings are not all offered by the ledger with the same record, amount, currency and origin gets no origin (never matchable by identity); the freeze keeps only evidence that agrees with the run's frozen population. (8) A source failure (ledger or payment-status unavailable, inconsistent, forbidden) refuses the whole freeze: no partial snapshot. At most 5000 distinct bank references per freeze. general-ledger-svc `account-postings` gained additive attributes `origin_system`, `origin_object_type`, `origin_object_id` (not in the watermark digest); payment-status-svc gained the read-only `POST /bnk07/settlement-aliases/lookup` (`PAYMENT_STATUS_READ`). Routes: `POST /v1/reconciliation-runs/{id}/freeze-identity-snapshot`, `GET .../identity-snapshot`; off with the engine flag; dormant (reported in `skipped_passes`) without a snapshot. Verification: pure planner tests with mutation checks (date, currency, amount, multi-payment, uniqueness, link resolution, origin equality), hash sensitivity, embedded-Postgres tests (freeze keeps only agreeing evidence, once; end-to-end match with stored link; dormant without a snapshot; PROPOSE; strict recording path; append-only; tamper detection; link guard) with mutations of the strict check, the freeze amount/reference/partial-journal predicates caught; client, handler, config, bookpop, GL and payment-status tests. Runbook: `docs/runbooks/br04e-stable-identity.md`.
- **B63. D2 completion: predecessor-chain completeness and the clearing currency scope (BR-17f; CTO directive D2.1/D2.2; migration `000046`).** B52 built D2's four rules; two parts of the directive text were left. Interpretations a reviewer may reverse: (1) "require completeness of the required predecessor chain under the approved reconciliation cadence; do not silently skip missing runs": the cadence is not defined anywhere, so the check does not guess one; it refuses only what is visible. A run that carries an item forward is refused certification (422 `predecessor_chain_incomplete`) when, strictly between the oldest origin run of a carried item and the run, the same legal entity and bank account has a statement line (the legacy `statement_lines`) or a reconciliation run of any status on a day with no CERTIFIED run. A day with neither is not judged (that needs the cadence). A run carrying nothing is never judged. Off by default (`BANKREC_REQUIRE_PREDECESSOR_CHAIN`), because turning it on can refuse certifications that succeed today; a preflight query is in the runbook. It runs inside the certification transaction under the account locks, after the balance proof and before the proof is accepted. (2) "same tenant/entity/account/book/currency": currency is now enforced in the clearing statement and, as the database backstop, in the item transition trigger (a clearing run whose population records a different statement currency is refused; a population with no recorded currency, a legacy register, is not judged). "Book" is not enforced because a run carries no book id (one GL cash account per bank account); that is a recorded gap, not an invented rule. Verification: embedded-Postgres tests (an uncertified day in the gap refuses, with the option off the same run certifies; a certified gap day completes the chain; a statement line with no run is a gap; days before the origin, after the run and on another account are ignored; a run that carries nothing is not judged; raw-SQL clearing from a USD run is refused and a same-currency later run is allowed) with mutations of the flag, the date bounds, the certified-only test, the account scope and both gap sources caught (two mutants survive and are equivalent: including the origin day itself, which is CERTIFIED by definition, and counting a run's own items as carried, which leaves an empty date range); a handler test for the 422 code. Runbook: `docs/runbooks/br17f-item-clearing-rules.md`.
- **B64. D6.3 P0: status semantics in the console and legacy completion (BR-17i; CTO directive D6.3).** Interpretations a reviewer may reverse: (1) a line proposed for a match and awaiting a checker (`PENDING_CONFIRMATION`) is undecided, so the legacy `CompleteStatement` now refuses it like `UNMATCHED` (a refusal only, 422 `statement_incomplete`); `EXCEPTION` still does not block the legacy declaration (documented legacy behaviour; changing it would be a policy call for Finance Controls), but the console no longer calls it resolved; (2) the console (zoiko-suite-frontend-platform) models all four statuses in a pure module with contract tests against the backend list, shows a proposal as pending a different person, renders any status it does not know read-only and counts it as undecided (never as matched), offers no action on it, and words completion as "no line left untouched or awaiting confirmation; exceptions remain open; not a certification"; (3) the run panel and any 410 are not built (the directive sequences the panel after D1 to D5 are API-ready, and a 410 needs the console owner and a 30-day zero-call window). Verification: embedded-Postgres test that a proposed line counts until the checker confirms it; node contract tests for the console status model; typecheck and lint clean. The frontend's vitest suite fails at setup for all 31 files (`reading 'config'`), in files this change does not touch. Runbook: `docs/runbooks/br17i-legacy-completion.md`.
- **B65. Certification attestation (BR-13 remainder; CTO directive D1.6; migration `000047`).** D1.6 asks to "record attestation actor/time and review evidence"; the certificate already named the certifier and time, but nothing said what the certifier had reviewed. Interpretations a reviewer may reverse: (1) an attestation is one append-only row per certificate, written in the certification transaction under the exclusive account locks, holding the certifier, the database time, the review basis (`FINGERPRINT_VERIFIED` when the certifier sent the preview's fingerprint and the locked recomputation matched, `NO_FINGERPRINT` otherwise), the fingerprint and version, the run version the certifier saw, and the manifest digest; (2) a certification without a fingerprint is not refused here (that stays the `BANKREC_REQUIRE_CERT_FINGERPRINT` decision) but is recorded as `NO_FINGERPRINT`, so unbound certifications are countable; (3) a mismatch refuses the certification, so it leaves no attestation; (4) the database refuses an attestor other than the certificate's certifier, a manifest digest or fingerprint other than the manifest's own, and any write without the account locks; (5) nothing is backfilled for earlier certificates, and the hash is not described as a signature or proof of human review (D1.5). `GET /v1/reconciliation-runs/{run_id}/certification-attestation` reads it. Still open from D1: the fingerprint on the run GET itself (kept on the dedicated preview endpoint), the fenced close authorization (D3), and Finance Controls confirming the exact field schema. Verification: embedded-Postgres tests (verified and no-fingerprint bases, the manifest it matched, the run version, a refused certification leaves none, append-only, tenant scope, the database refusing a forged attestor, a forged manifest digest and an unlocked write) with mutations of the basis, the run version and the supplied flag caught; a handler test. Runbook: `docs/runbooks/br13-certification-fingerprint.md`.
- **B66. D3 completion: the old certificate on a supersession request, and the reperform period check (BR-17h; CTO directive D3.1/D3.5; migration `000048`).** B53 and B59 built the rest of D3. Interpretations a reviewer may reverse: (1) D3.1 says to record "reason, evidence and expected old certificate fingerprint": a request now stores the certificate id, the manifest's protected fingerprint and digest as the SERVICE read them, whether the requester's optional `expected_certificate_fingerprint` (what they reviewed) matched (a mismatch is 412 and creates nothing), and an optional evidence reference; the database checks they are the run's own certificate and manifest and makes them immutable; (2) the expected fingerprint stays optional (recorded as unverified when omitted) because mandating it is a policy decision and the governed routes are default off; (3) D3.5 "all state-changing reperformance requires authoritative open-period validation": with the governed supersession on, reperform of a run that is not CERTIFIED validates the period with financial-close-svc as certification does and fails closed (409, 503); a CERTIFIED run still must use the governed request, and with the flag off behaviour is unchanged; (4) nothing is backfilled for earlier requests. Still not done: the literal "prior certificate stays effective during the amendment" (B59). Verification: embedded-Postgres tests (the old certificate recorded as read, a wrong fingerprint refused with no request, the right one in any case and padding recorded as verified with its evidence, the recorded facts immutable, raw SQL refused for another run's certificate and for a made-up fingerprint) and handler tests (period locked, close service down, open period, flag off; the 412 code), with mutations of the period check, the governed gate, the mismatch check, the verified flag and the normalisation caught. Runbook: `docs/runbooks/br17h-governed-supersession.md`.
- **B67. D7 completion: the scheduled archiver, legal-hold routes, verification and retention figures (BR-13; CTO directive D7; no migration here, access-control `000070`).** B58 built the archive, the holds (store only), the digest verification, the statistics and archive-lookup, and listed what was not built. The directive's decision is still NO PURGE; this adds the operating surface a purge approval would need. Interpretations a reviewer may reverse: (1) the scheduled archiver (`internal/idemarchive`) only COPIES, runs only for the tenants named in `BANKREC_IDEMPOTENCY_ARCHIVE_TENANTS` (the table is FORCE row-level secured so tenants cannot be discovered, and archiving an unnamed tenant would be a guess), clamps the configured age UP to the 30-day minimum, and after each pass verifies the archive against the hot claims and logs the figures; a difference is logged at error level and is the signal that no purge may be approved; (2) holds, verification and statistics are exposed over HTTP under `/v1/idempotency-admin` behind `BANKREC_IDEMPOTENCY_ADMIN` (default off) and a new HIGH permission `BANKREC_IDEMPOTENCY_ADMIN` checked on a named legal entity (registered in access-control `000070`, no role created); the permission is tenant-wide in effect, which is a decision for the Retention owner and Legal/Privacy to confirm; (3) releasing an unknown, another tenant's or an already-released hold is 404; (4) metrics export is not built (the service has no metrics infrastructure): the figures are logged and served by the stats route. Not built: any purge, a restore rehearsal beyond the digest check, payload minimisation or encryption, jurisdiction schedules, the hot interval. Verification: unit tests of the archiver (age clamp, batch loop, errors, differences, no-op without tenants), embedded-Postgres tests of a pass (copies past the minimum, never deletes, another tenant untouched, idempotent, a hold blocks and its release admits, a tampered hot claim is reported), handler tests (off by default, entity and permission, hold lifecycle and reads, limit bounds) and config tests, with mutations of the age clamp, the batch loop, the difference reporting, the permission, the limit bounds and the feature gate caught. Runbook: `docs/runbooks/br13-idempotency-key.md`.
- **B68. Every refusal is an RFC 9457 problem document, and an unresolved certification carries the Banking §4 type `RECONCILIATION_UNRESOLVED` (tracker TR-18b2a; ZS-SVC-E-001 §4 "Errors", ZS-API-001 §12; treasury B52 is the same change in treasury-svc).** Closes B5. Before, errors were `{"error","detail"}` as `application/json`. Interpretations a reviewer may reverse: (1) every refusal (the 300-odd `writeError` calls, the vendored envelope middleware's refusal through `apicontract.EnvelopeRefusals`, unknown routes `route_not_found` and wrong methods `method_not_allowed`) is `application/problem+json` with §12's members (`type`, `title`, `status`, `detail`, `instance`, `code`, `request_id`, `correlation_id`, `retryable`, true for 503/429/504 only), written by the shared `identity-envelope/apicontract`; the request is carried to `writeError` by `apicontract.CaptureRequest` (innermost middleware), and `apicontract.RequestID` runs before chi's RequestID so logs and problem documents name one request id; (2) `code` and the legacy `error` member keep the same codes and `detail` the same text, so the console's `readErrorDetail` and its `.includes(code)` checks see no change, and financial-close-svc, the only service calling this one, branches on the status only; (3) the §4 type is the problem's `type` URI (`https://api.zoikosuite.com/problems/reconciliation-unresolved`, from the shared `zoiko.io/contract/banking` list) and `code` stays the finer code, for a certification refused because something is still unresolved: `reconciling_items_pending`, `material_residual_blocked`, `balance_unexplained_difference`; not `balance_not_proven` (the proof cannot be evaluated) nor `unresolved_exposure_unassessable` (a policy gap), and no other §4 type is this service's; (4) taking `identity-envelope` raises pgx from 5.9.2 to 5.10.0 (the module's own requirement; treasury-svc already runs it). Idempotent replays are unaffected: only successful results are stored. Verification: the shared list (`_contract/banking`), `apicontract.CaptureRequest`, the problem package (every member, retryable, unknown routes and methods, the mapping exactly as above, every mapped code written by a handler, every written code lower_snake_case) and handler tests through the real routes (the three codes, another refusal, a missing identity), with the full integration suite; mutations of the mapping, the legacy member, the type and title, the request capture and the route answers caught.
