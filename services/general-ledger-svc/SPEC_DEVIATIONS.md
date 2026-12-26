# Spec deviations — general-ledger-svc (ACC-01 Chart of Accounts)

Governing document: `docs/architecture/original_doc/ACC_spec.txt`, §4 "ACC-01 —
Chart of Accounts" (contract fields ~L257–324, wireframe L326–363, negative
paths L365–397), the §23 event table (ACC-01: AccountCreated;
AccountActivated; AccountDeactivated; AccountHierarchyChanged) and the §24
canonical data model (AccountMaster / AccountVersion: entity, book, code,
class, parent, effective interval, posting/control restrictions).

Scope note: this is the first deviations file for this service and covers the
ACC-01 surface completed in the command-per-commit pass — `AmendAccountVersion`,
`ActivateAccount`, `ReparentAccount`, `ResolvePostingEligibility`,
`GetAccountAsOf` (on top of the existing `CreateAccount`, `GetAccount`,
`ListAccounts`, `DeactivateAccount`). Later ACC-0x surfaces will extend it.
The 2026-10-26 ACC-14 close-review extension is recorded in A14 and B13.
The 2026-10-26 ACC-05 `QueryLedger` date-window extension (for
reconciliation-intelligence-svc's A2a candidate search) is recorded in A15 and
B14.

Overall: all nine named commands/queries now exist with real guards (cycles,
optimistic version checks, append-only version history, half-open effective
intervals) and tests. Lifecycle events (A5), maker-checker (A4), mandatory
reason for material control-account/hierarchy changes, an optional
source_policy_ref (A8), and the legal-entity/book dimension (A1, closed via
B13's scope-versions design rather than re-keying the chart) are closed; what
remains missing is structural: no Draft→Approved state (A3) outside the gated
path, and evidence_refs is still optional everywhere.
Those and the rest are A1–A15, recorded rather than guessed. The deliberate design
decisions a reviewer may want to reverse are B1–B19.

## A. Not implemented / weaker than the spec

- **A1. The account has no legal-entity/book dimension. — Closed (B13,
  migration `000026_account_scope_versions`, commit `7728f0c6`,
  2026-10-26).** The spec's purpose ("Maintain the versioned posting-account
  master and hierarchy **for each legal entity and accounting book**"), its
  required inputs (`entity_id; book_id`) and §24's AccountMaster/AccountVersion
  ("entity, book, code…") all make the entity/book pair part of an account's
  identity. Answered without re-keying the chart: `account_scope_versions`
  gives each account append-only, entity- and book-scoped versions of what can
  legitimately differ by scope (name, hierarchy parent, ACTIVE/INACTIVE
  status), most-specific-wins (book, then entity, then tenant) — see B13 for
  the full shape, the `.../as-of` and `.../posting-eligibility` read surface,
  and where scoped status is enforced (kernel posting engine, legacy journal
  path). `ResolvePostingEligibility` already threads a caller's
  `legal_entity_id` through to account resolution (`scopedAccountStatus`
  overlay before eligibility is evaluated), so there is no second, unaddressed
  gap on the ACC-02/ACC-04 side. What stays tenant-level, deliberately, per
  B13: account type, control type, direct-posting restriction and book
  applicability — a code still means the same *kind* of account everywhere in
  a tenant, because every journal line, ledger entry and mapping in this
  service, and every other service's unFK'd `account_code` column (see below),
  keeps pointing at that one row. So A1's literal consequence ("two entities
  cannot hold different versions of the same account code") no longer holds
  for name/hierarchy/status; it still holds, by design, for the account's
  type/classification.
  A superseded migration plan had sketched a different, more literal answer
  (nullable `entity_id`/`book_id` columns and a relaxed uniqueness constraint
  letting two entities hold fully independent account rows, including
  different account types) — see
  `docs/ACC01_A1_entity_book_migration_plan.md`, now marked superseded in
  favor of the scope-versions design actually shipped. That plan's one
  reusable finding stands regardless of which design closed A1: at least 8
  other services' own schemas carry `account_code` (financial-close-svc,
  consolidation-svc, inventory-management-svc, asset-management-svc,
  financial-statements-svc, financial-control-svc, project-accounting-svc,
  bank-reconciliation-svc) as a plain column, not a cross-service foreign key,
  so each of them independently decides whether and how to thread its own
  `legal_entity_id` through to this service's scope-aware reads.
- **A2. `normal_balance` is not implemented. — Closed (B11).** Every
  account response now carries a read-only `normal_balance`, derived from
  `account_type` by `AccountType.NormalBalance()`: ASSET and EXPENSE are
  `DEBIT`; LIABILITY, EQUITY and REVENUE are `CREDIT`. Nothing is stored.
  There is no column and no migration, so it can never contradict the type.
- **A3. No Draft → Approved state and no approver on the record.** The spec's
  state model is "Draft → Approved → Active → Inactive/Superseded", and
  "approver … retained with every material change". Accounts here are created
  ACTIVE immediately; every version row records the acting principal, reason
  (optional) and evidence (optional), but no approver, because there is no
  approval step. The journal lifecycle (ACC-03) has a real prepare/approve
  flow; account-config approval would need the same treatment across
  Create/Amend/Activate/Reparent, which is a control-design decision.
- **A4. No maker-checker / segregation of duties on high-risk changes. —
  Closed 2026-11-07 for the two changes the spec's own SoD line names.**
  §"Segregation of duties": "Creator cannot approve material control-account or
  hierarchy change where maker-checker is configured". `ReparentAccount` and
  `AmendAccountVersion` no longer apply a change in one call when a control
  account is on either side of it (the account itself, or — for a reparent —
  its new parent): they record a pending `AccountChangeApproval` instead (the
  account is left untouched) and a new command, `ApproveAccountChange`, is the
  only way to apply it — refusing an approver who is the same principal who
  proposed it, enforced both in the application layer and by a database CHECK
  constraint (`sod_account_change_approver_independent`, migration 000031),
  same pattern as financial-close-svc's own `sod_*` constraints. An ordinary,
  non-control account's reparent or amendment is completely unaffected: still
  one call, applied immediately, exactly as before. See B16.
  Still open: the broader "Authorization" line
  (`accounting.config.manage` / `accounting.config.approve for
  activation/high-risk changes`) remains a single platform action per command
  with no distinct approve-vs-manage permission split, and `CreateAccount`/
  `ActivateAccount`/`DeactivateAccount` have no maker-checker at all — the spec
  names only "material control-account or hierarchy change" as requiring it,
  which these three are not (creating an account is not yet a change to one;
  activate/deactivate are status flips the spec's own SoD line does not name).
- **A5. No events are produced. — Closed 2026-11-07.** §23 expects
  AccountCreated, AccountActivated, AccountDeactivated and
  AccountHierarchyChanged. `CreateAccount`, `ActivateAccount`,
  `DeactivateAccount` and `ReparentAccount` now each enqueue their named
  event (`com.zoikosuite.accounting.account.created` /`.activated` /
  `.deactivated` / `.hierarchy-changed`) to the transactional outbox in the
  same transaction as the write, the same `envelope`/`outbox` mechanism
  ACC-02's `enqueueMappingEvent` already uses — no new cross-service
  contract was invented, this reuses the existing one. Accounts are
  tenant-scoped, not legal-entity-scoped (A1), so `legal_entity_id` is
  always "" on these events, the same posture ACC-02's mapping events take.
  `AmendAccountVersion` names no event in the spec's list and emits none —
  it is not a hierarchy change or a status change, and inventing an event
  the spec doesn't name was judged worse than leaving a non-hierarchy
  amendment silent.
  - *Manual check:* `internal/store/acc01_account_versioning_integration_test.go`
    — `TestPgStore_AccountLifecycle_EmitsNamedEvents` (real Postgres: one
    outbox row per command, keyed by the account's own `aggregate_id`;
    explicitly asserts `AmendAccountVersion` emits none).
- **A6. No `Idempotency-Key` handling on ACC-01 commands. — Closed for
  `AmendAccountVersion` and `ReparentAccount` (B12); the other three commands
  remain naturally idempotent as described here.** The wireframe lists it as a
  mandatory control on all five commands. `CreateAccount` relies on the unique
  account code (a retry answers 409, not a replay);
  `ActivateAccount`/`DeactivateAccount` retries are naturally idempotent by
  status; `AmendAccountVersion` and `ReparentAccount` retries with the key
  omitted can append a second identical version — the gap B12 closes.
  `expected_version` narrows the window but is not an idempotency key. See also
  B4.
- **A7. The backdated-hierarchy guard is an approximation with no period
  linkage.** Negative path 3 requires blocking a hierarchy change backdated
  "across closed period". This service has no period or close client (accounts
  carry no entity/book to ask a close service about, see A1), so `ReparentAccount`
  refuses **any** effective date before today's UTC date (`hierarchy_backdated`).
  That is stricter than the spec in one direction (a same-day-but-earlier
  instant or an open-period backdate is also refused) and weaker in another
  (it never consults a close state, and a reparent dated today while the
  period was already hard-closed would pass). Revisit when entity/book and a
  period service exist.
- **A8. Reason and evidence are optional, and no source policy is retained. —
  `reason` closed for material changes (B17); `source_policy_ref` now
  captured, optional, everywhere (B18); `evidence_refs` optionality remains
  open (2026-11-07).** §"Evidence / lineage": "Exact account version,
  approver, reason, effective dates and source policy retained with every
  material change." Every version row retains version number, effective
  interval, actor and timestamp. `reason` is now **required**, refused with
  `ErrAccountChangeReasonRequired`, on exactly the same gate A4/B16 already
  defines as "material" — a control account on either side of a reparent or
  amendment — the one place this codebase has a formal definition of
  "material change"; it stays optional everywhere else (an ordinary account's
  change, or Create/Activate/Deactivate, none of which the spec's SoD/evidence
  lines name as material). `source_policy_ref` is a new optional, free-text
  column on `account_versions`/`account_change_approvals` (migration 000032):
  the spec names "source policy" but gives it no shape, so this is a
  reference string a caller supplies, the same posture `evidence_refs`
  already takes, not a foreign key into a policy table this service has no
  model for; approver is covered for the gated path by A4's
  `account_change_approvals.approved_by_principal_id`. `evidence_refs`
  remains optional everywhere, including the gated path — making it
  mandatory too would need the same gated-path treatment `reason` just got,
  not a platform-wide requirement; recorded as still open rather than
  bundled in without its own review.
- **A9. Unregistered account codes remain postable. — Investigated and made
  observable 2026-11-07 (B19); enforcement remains an open, cross-service
  decision.** Failure semantics say "Inactive/non-posting/control-restricted
  account blocks posting", but ACC-04 deliberately lets codes the chart has
  never seen post (the bootstrap gap). `ResolvePostingEligibility` therefore
  answers HTTP 200 with `registered=false, eligible=true` for an unknown
  code, rather than 404 or a block. This is preserved behavior, not an
  endorsement.
  Investigation found the real exposure is narrower than "every historic
  caller": `/v1/postings/events` (ACC-04, used by payroll-run-svc,
  inventory-management-svc, treasury-svc, accounts-receivable-svc,
  accounts-payable-svc, expense-claim-svc, asset-management-svc,
  project-accounting-svc, goods-service-receipt-svc) resolves accounts only
  via `mapping_key`, and ACC-02's `CreateMapping`/`SetAccountMapping` already
  refuse to map onto an account that is not registered and ACTIVE
  (`ErrMappingTargetAccountInvalid`) — those 9 services cannot hit this gap.
  The exposure is `CreateJournal`'s raw `account_code` path; the one
  confirmed real caller is financial-close-svc (`createGLJournal`, posting
  accrual/prepayment/FX-revaluation/allocation entries configured with a
  literal `debit_account_code`/`credit_account_code`). Whether every
  configured code financial-close-svc actually uses is already registered in
  every tenant's chart of accounts is deployment data this service cannot
  see — closing the gap is still a decision for whoever owns that data, not
  something to default here. See B19 for what *is* now built: the fact is
  observable, so real usage can be measured before anyone enforces.
- **A10. Negative path 4 ("Activate duplicate account code") has no literal
  counterpart.** Account codes are uniquely constrained per tenant at
  creation, so two accounts cannot share a code and "activating a duplicate"
  cannot occur. The nearest behaviors: creating a duplicate → 409
  `account_already_exists`; activating an already-active account → idempotent
  200 that appends no version (B3). Recorded so the mapping is explicit.
- **A11. Negative path 2 ("Delete account referenced by posted journal") is
  vacuous: there is no delete.** No command or route deletes an account or a
  version; the append-only history makes version deletion unreachable by
  design. Posted history therefore cannot be orphaned by a delete. If a
  lifecycle end-state is wanted it should be Deactivate/Superseded, not a
  DELETE.
- **A12. Parent-level balance aggregation is not defined.** The spec's figure
  (L399–402) shows a chart hierarchy, and ReparentAccount maintains the tree,
  but no contract in this service defines what a parent's balance is. ACC-05
  balances are keyed by `account_code`; reparenting moves no balances and
  changes no ledger entry (asserted by an integration test). Any roll-up
  (include descendants? which sign?) is a reporting decision for a consumer,
  not implemented here.
- **A13. Routes follow the service's house style, not the spec's illustrative
  surface.** The wireframe's `/internal/v1/acc01/...` paths are labeled
  illustrative; the implemented routes are
  `POST /v1/chart-of-accounts/{account_code}/amend|activate|deactivate|reparent`,
  `GET|POST /v1/chart-of-accounts/{account_code}/posting-eligibility`,
  `GET|POST /v1/chart-of-accounts/{account_code}/as-of` and static
  `/resolve-posting-eligibility` and `/as-of` variants that read the code from
  body/query. An internal alias surface was not added; if a gateway contract
  needs one it should be a routing change, not a second implementation.
- **A14. The period-state guard is still API-layer only; no database guard.**
  This service decides HardClosed / CLOSE_REVIEW / SOFT_CLOSE by calling
  financial-close-svc before create, validate-commit, post, approved-post,
  adopt and reprocess. There is no database constraint or trigger that refuses
  a direct INSERT/UPDATE of a journal row into a closed period; a future
  DB-level guard is financial-close-svc's A5 and is deliberately not fixed
  here. The new `journal_headers.close_journal_designation` column is part of
  the row such a guard must consult: a guard that knows only the period state
  would either refuse a legitimate designated close journal or be too
  permissive. Migration 000027's down migration refuses while any row still
  carries a designation, so the evidence cannot be erased while a journal
  depends on it.
  *Race closed (tracker PC-01, 2026-12-16; see B29).* The posting-vs-close
  race this entry is about is fenced by the kernel period seal (2026-11-28):
  every ledger writer reads the seal under the period's advisory lock inside
  its own transaction. What stays open is the narrower point in the title: a
  raw SQL write that bypasses the store has no trigger to stop it.
- **A15. `QueryLedger` had no cursor and returned float amounts — both closed
  (2026-10-30, 2026-11-01).** ACC-05's read contract is a bounded list.
  - *No cursor — closed 2026-10-30.* `GET /v1/ledger/entries` now takes
    `after_entry_seq` and its response is `{"entries": [...],
    "next_cursor": <entry_seq>}` (was a bare array): `next_cursor` is the
    last returned entry's own `entry_seq`, present exactly when more rows
    exist past the page, same keyset-pagination shape used elsewhere in
    this codebase (e.g. banking-connector-svc's `ListTransactions`). The
    store always fetches `limit+1` rows and trims the extra one, so
    truncation is never inferred from `len(entries) == limit` alone.
    `GET /v1/ledger/as-of` (`QueryLedgerAsOf`) is unchanged — still a bare
    array capped at `limit` — because a point-in-time snapshot read has no
    pending continuation to cursor through; it shares `QueryLedgerFilter`
    and `PgStore.QueryLedger` but ignores the new `hasMore` return.
    `limit > MaxListLimit` (1000) is still silently replaced by the
    default (200) rather than clamped or refused — unrelated to this
    close, left as found.
    - *Only known caller.* `reconciliation-intelligence-svc/internal/ledger`
      was the sole consumer of the old bare-array shape (checked by
      grepping every service for `v1/ledger/entries`); it is updated in the
      same pass (A2b part 4) to decode the new envelope and actually follow
      `next_cursor` instead of refusing a full page.
    - *Tests:* `internal/handler/acc05_ledger_test.go`
      (`TestQueryLedger_CursorSignalsTruncationAndPagesForward`,
      `TestQueryLedger_MalformedCursor_Returns400`, and the pre-existing
      scope test updated for the new envelope);
      `internal/store/ledger_window_pg_smoke_test.go`
      (`TestPgStore_QueryLedger_CursorPagesThroughEveryEntryExactlyOnce`,
      real Postgres: every entry returned exactly once, in increasing
      `entry_seq` order, across a page boundary that falls inside one
      journal's own two lines).
  - *Float amounts — closed 2026-11-01.* `LedgerEntry.DebitAmount`/
    `CreditAmount` are now exact decimal strings on the wire (`type string`,
    same `json:"debit_amount"`/`"credit_amount"` tags), the same change
    `LedgerBalance` already had. `ledger_entries.debit_amount`/
    `credit_amount` are NUMERIC(18,2); pgx already scans NUMERIC into a Go
    `string` exactly (proven in production by `QueryAccountBalance`'s
    `LedgerBalance.DebitTotal` et al.), so `QueryLedger` and
    `QuerySourceEntries` needed no SQL change — only the struct field type,
    in `internal/domain/types.go`. NUMERIC(18,2)'s own range reaches above
    2^53 minor units (e.g. $90,071,992,547,409.93 is 9,007,199,254,740,993
    cents, one more than 2^53), the exact magnitude at which a float64
    wire value stops round-tripping exactly — this closes that gap for any
    amount the column can hold, not just the sub-2^53 range the old
    json-number-text workaround covered.
    - *Consumer.* reconciliation-intelligence-svc's `internal/ledger`
      client already decodes these fields as `json.Number` and parses them
      exactly via `exactAmount`/`big.Rat`. `encoding/json` accepts a quoted
      numeric string into a `json.Number` field exactly as it accepts a
      bare number (verified: `TestListCashAccountEntries_OutOfScopeRowFailsClosed`'s
      pre-existing `"unparseable money"` case already fed a quoted JSON
      string through this same field), so the client needed no code
      change — only a locked-down regression test pinning that behavior
      down.
    - *Scope.* `JournalLine.DebitAmount`/`CreditAmount` (the create-journal
      request/response shape) and `appendLedgerEntries`'s own internal
      float64 hop from `journal_lines` into `ledger_entries` are unchanged
      and out of scope here — A15 names `LedgerEntry`'s wire shape
      specifically, and `journal_lines.debit_amount`/`credit_amount` are
      NUMERIC(18,2) same as `ledger_entries`, but every write path into
      them still carries a float64 in Go first. Fixing that would be a
      second, separate, larger change (every `CreateJournalRequest`
      caller), not attempted here.
    - *Tests:* `internal/handler/acc05_ledger_test.go`
      (`TestQueryLedger_AmountsAreExactDecimalStringsOnTheWire` — decodes
      the response as raw JSON and asserts `debit_amount` is the quoted
      string token, not a bare number); `internal/store/
      ledger_entry_exact_amount_pg_smoke_test.go` (real Postgres: a row
      inserted directly at $90,071,992,547,409.93 — one cent past 2^53 —
      round-trips through `QueryLedger` as the exact same string);
      reconciliation-intelligence-svc's `internal/ledger/client_test.go`
      (`TestListCashAccountEntries_AcceptsQuotedDecimalStringAmount`).
- **A16. Journal amounts went through float64 — closed 2026-11-28.**
  ZS-DATA-001 D06: "authoritative money and rates use exact decimal types;
  binary floating point is prohibited." A15 left `JournalLine`,
  `CreateJournalLineInput`, `PostingEventLineInput`, recurring-template lines
  and `appendLedgerEntries`' copy into `ledger_entries` on float64. Now:
  - `domain.Amount` (`internal/domain/amount.go`) holds the canonical exact
    decimal. JSON in: a number or a numeric string, parsed exactly (never
    through float64). JSON out: a JSON number, so the create-journal wire
    format is unchanged for every caller. Zero has one representation.
  - Every journal_lines/ledger_entries read is `::text` scanned into Amount
    (its `sql.Scanner` canonicalises "100.00" to 100); every write sends the
    exact text with `::numeric`. `appendLedgerEntries` no longer hops through
    float64, so the ledger holds exactly what the journal line held.
  - `SumLines` returns exact totals; it used `SUM(...) * 100 ::bigint`, which
    truncates past two decimals. The recurring-template balance check and the
    manual-journal evidence threshold (`MANUAL_JOURNAL_EVIDENCE_THRESHOLD`) are
    compared exactly; both rounded each line to cents, wrong for every
    currency without two decimals.
  - The approval fingerprint renders amounts with `Amount.Fixed(2)`: byte-
    identical to the old `%.2f` for every 2-decimal amount, so stored
    fingerprints still match; it used to round a third decimal into a
    collision.
  - An amount the ledger cannot hold exactly is refused (400), never rounded:
    more than `domain.AmountScale` (2) decimals, more than
    `domain.AmountIntegerDigits` (16) integer digits, negative, NaN/Inf, a
    fraction, text over 64 characters, or an exponent beyond +/-40 (big.Rat
    expands exponents exactly, so "1e100000000" was a cheap allocation bomb).
  - *Money columns widened — closed 2026-11-28 (migration 000037).* They were
    NUMERIC(18,2) (or (24,2)/(20,2)), where ZS-DATA-001 §18 recommends
    NUMERIC(38,12). Postgres does not refuse a third decimal there, it rounds
    it on insert, so a three-decimal currency (KWD, BHD) entered through the
    journal API was silently changed. (The accounting kernel was not rounded:
    its own 2-decimal guards refused such postings with `LEDGER_PRECISION`,
    which is equally wrong for a KWD book; see *Kernel* below.) 000037 gives journal_lines, ledger_entries, ledger_balances,
    trial_balance_lines, balance_snapshots, consolidation_groups.ic_tolerance,
    allocation_runs.pool_amount, migration_batches and migration_batch_lines
    the canonical capacity (12 decimals, 26 integer digits); `domain.AmountScale`
    is 12 and `AmountIntegerDigits` 26 to match. Columns already at six or more
    decimals are unchanged.
    - *Deviation: unconstrained NUMERIC + CHECK, not the typmod NUMERIC(38,12).*
      A typmod pads every value on output (100.00 reads back as
      "100.000000000000"). Signed balance snapshots, content hashes,
      reconciliations and the API are computed over that text, so every
      existing signature would stop verifying and every consumer would see a
      different value (the store suite failed 29 tests that way). The columns
      are plain NUMERIC with a CHECK `scale(x) <= 12 AND abs(x) < 1e26`
      (identical capacity), and a BEFORE INSERT/UPDATE trigger per table pads a
      value with fewer than two decimals to two (`gl_money_min_scale`), which
      is what NUMERIC(18,2) did for every writer. So a two-decimal amount keeps
      exactly the text it had, and a KWD 1234.125 reads back as 1234.125.
    - *Operations.* Relaxing NUMERIC(p,s) to NUMERIC is catalog-only: no table
      rewrite (verified: the relation file node is unchanged). The CHECKs are
      added NOT VALID and validated afterwards under SHARE UPDATE EXCLUSIVE,
      which does not block reads or writes; `lock_timeout = 10s` keeps the
      brief catalog lock from queueing behind a long transaction. The down
      migration refuses while any amount has more than two decimals
      (narrowing would round it), then restores the original types.
    - *Per-currency precision.* With 12 decimals of storage, the column no
      longer stops a USD 100.005. Every journal entry point (create/copy,
      draft amendment, correction, accounting event, recurring template) now
      refuses an amount with more decimals than its currency's REF-02 minor
      units as of the posting date (400 `amount_precision_exceeded`); REF-02
      not answering refuses the journal (503 `currency_registry_unavailable`),
      as the kernel does. Reversals copy existing amounts and need no check.
    - *Kernel — closed 2026-11-28.* The accounting kernel (`internal/kernel`)
      kept the old 2-decimal bound in five places: `checkLedgerPrecision` on
      every posting, the allocation, revaluation and consolidation runs
      (refusing any currency with more than two minor units), and the
      opening-balance migration (`amount2`, which refused a third decimal
      outright). A KWD book could not post, allocate, revalue, consolidate or
      migrate. Now `kernel.LedgerScale` (12, held equal to
      `domain.AmountScale` by a test) is the storage bound; the currency's
      REF-02 minor units are the business rule, as the engine already applied
      them when it rounds. The migration refuses figures with more decimals
      than the book's functional currency (`MIGRATION_INVALID` /
      `AMOUNT_PRECISION`, REF-02 down → `CURRENCY_UNAVAILABLE`), and a
      consolidation adjustment refuses an amount past the presentation
      currency's minor units; it used to round it to two decimals *after* the
      zero-sum check, so the stored lines could stop summing to zero. Kernel
      amounts are rendered by `money()`: two decimals or fewer exactly as
      before ("100.00", so signed snapshot totals, migration line hashes and
      stored totals do not move), more decimals in full, never rounded into a
      match (the migration reconciliation compared the rounded strings). The
      kernel's parsers also refuse exponents and fractions, which `big.Rat`
      accepts ("1e100000000", "1/3"). Tests: `internal/kernel/money_test.go`,
      `posting_test.go`, `migration_test.go`.
    - *Migration tie-out.* The control-population tie-out casts sums to text
      for comparison and digest. A two-decimal sum still renders exactly as
      before ("100.00"); a wider one is shown in full instead of being rounded
      into agreement.
  - *Tests:* `internal/domain/amount_test.go`;
    `internal/handler/journal_amounts_test.go` (JSON numbers and strings,
    2^53+1 kept exactly, over-precision refused);
    `internal/handler/journal_controls_test.go` (exact threshold);
    `internal/handler/journal_amounts_test.go` (GBP 100.005 and JPY 1500.5
    refused, KWD 100.125 accepted, registry down fails closed);
    `internal/store/money_scale_pg_smoke_test.go` (real Postgres: KWD 1234.125
    exact through journal line, SumLines, posting and the ledger; fails
    without 000037). The full store suite passes on real Postgres.
- **A17. Journal balance was held only by application code — closed 2026-11-28 (migration 000038).**
  ZS-DATA-001 §11 "Ledger integrity constraint": a posted journal has at least
  two non-zero lines and balances on the ledger currency basis; "the database
  may enforce local structural constraints". Only the journal API's balance
  check and the kernel's `checkBalanced` held it, so any other writer (a
  future path, a direct SQL feed, a bug in either path) could leave an
  unbalanced journal in the ledger. Both posting paths end in
  `ledger_entries` (`appendLedgerEntries`, in the posting transaction), so
  000038 holds it there:
  - `ledger_entries_line_shape` CHECK: amounts non-negative, at most one side.
  - `ledger_journal_balanced` constraint trigger, DEFERRABLE INITIALLY
    DEFERRED: at commit, every journal the transaction wrote has at least two
    lines with an amount and balances exactly per currency. A transaction-local
    marker of the highest `entry_seq` checked makes an n-line journal one
    check, not n; a line written after an immediate check re-checks.
  - A violation rolls the posting back and surfaces as a store error (fail
    closed); it is a backstop that application checks should always pre-empt,
    so it is not mapped to a 4xx.
  - *Existing rows* are not rescanned (CHECK NOT VALID; the trigger fires on
    insert only). The migration counts pre-existing malformed lines and
    unbalanced or one-line journals and reports them as a WARNING instead of
    failing the deploy. To list them:
    `SELECT tenant_id, journal_id, currency_code, sum(debit_amount), sum(credit_amount) FROM ledger_entries GROUP BY 1,2,3 HAVING sum(debit_amount) <> sum(credit_amount);`
    Each is corrected with a new balancing journal, never by editing the
    append-only ledger; then `ALTER TABLE ledger_entries VALIDATE CONSTRAINT
    ledger_entries_line_shape;`.
  - Store fixtures that wrote ledger rows one autocommit statement at a time
    now write each journal in one transaction (`execInTx`), as the service
    does; the three tests that model a pre-000038 legacy feed write it with
    `execLegacyLedger` (superuser, `session_replication_role = replica`).
  - *Tests:* `internal/store/ledger_balance_constraint_pg_test.go` (balanced
    and per-currency journals accepted; unbalanced, one-line, cross-currency,
    two-sided, negative and post-check additions refused; nothing of a refused
    journal persists). Up → down → up verified on a database holding a legacy
    one-line journal (warning, deploy succeeds).
- **A18. The trial balance had no lifecycle — closed 2026-11-28 (migration 000039).**
  ACC-15: "Generated → Validated → Superseded/Expired when newer watermark
  selected; immutable generation metadata"; "dataset must reconcile to ledger
  watermark; projection mismatch blocks snapshot certification"; commands
  Generate/Validate, queries Get/Export/GetGenerationMetadata. GL had only
  compile and get. Now:
  - *Generation metadata* on each new dataset: book scope (`book_id`, optional
    on compile; null is every book), `ledger_entry_watermark` (MAX ledger
    `entry_seq` of the scope, read in the same REPEATABLE READ snapshot as the
    lines), totals, line count, and per-line debit/credit totals.
    `trial_balance_snapshots` stays append-only.
  - *Lifecycle* in the append-only `trial_balance_events` (VALIDATED,
    MISMATCH_DETECTED, SUPERSEDED; at most one VALIDATED and one SUPERSEDED per
    dataset); `status` is derived. `POST /v1/trial-balance/{id}/validate`
    (`GL_TRIAL_BALANCE_VALIDATE`) recomputes each account's net balance from
    `ledger_entries` up to the watermark and compares exactly. Match: VALIDATED,
    and every older validated dataset of the scope is SUPERSEDED by it (a scope
    advisory lock serializes this). Mismatch: recorded with the differences,
    `trial-balance.mismatch-detected` raised, 422 `trial_balance_mismatch`; the
    dataset stays GENERATED. 409 for a superseded dataset, an older one when a
    newer of the scope is validated, or one compiled before 000039.
  - `GET /v1/trial-balance/{id}/metadata` (GetGenerationMetadata) and
    `GET /v1/trial-balance/{id}/export` (CSV, identity/status/watermarks in
    headers; `GL_TRIAL_BALANCE_EXPORT`, not implied by view). Events
    `trial-balance.generated/validated/mismatch-detected` (asyncapi,
    contracts/events). access-control-svc 000060 registers the two actions;
    the demo seed grants them.
  - financial-close-svc certifies only a validated dataset: the hard close and
    the ACC-16 snapshot-from-trial-balance validate after compiling and refuse
    on a mismatch (422 `trial_balance_mismatch`). Working calculations
    (allocation, subledger control, revaluation) do not validate.
  - *Not done / deviations.* No `Expired` state: datasets are superseded, not
    timed out. `RebuildTrialBalanceProjection` and `DrillAccountBalance` are
    not added (the dataset is compiled from source, not kept as a projection;
    drill-down is `GET /v1/ledger`). The canonical model defines no
    sensitive-account classification, so "unauthorized sensitive account
    export" is held by the export permission on the whole dataset, not per
    account. A posting into the period while a dataset is compiled can, rarely,
    commit with an `entry_seq` below the captured watermark and make validation
    report a mismatch: it fails safe (nothing is certified) and a recompile
    clears it. These routes are on the journal router, which openapi.yaml
    (kernel routes only) does not document.
  - *Tests:* `internal/store/trial_balance_lifecycle_pg_test.go` (real
    Postgres, `-tags integration`), `internal/handler/handler_test.go`
    (`TestTrialBalanceLifecycleRoutes`); financial-close-svc
    `internal/clients/trial_balance_validate_test.go` and the
    `TrialBalanceMismatch` handler tests.
- **A19. Balance snapshots were signed with an HMAC secret from the environment — closed 2026-11-28.**
  ACC-16 signed snapshots are evidence; a symmetric key held in configuration
  lets anyone with the configuration forge one, nobody outside the service can
  verify one, and `HMACSigner.Verify` knew a single key id, so rotating the
  key would have orphaned every earlier snapshot. Now (`internal/signing`):
  - ECDSA P-256 over SHA-256 of the content hash, signature as hex DER. Keys
    are PEM files from the secret store or Cloud KMS key versions
    (`gcpkms://`, EC_SIGN_P256_SHA256, HSM in production) whose private half
    never leaves KMS; the service holds only the public half and asks KMS to
    sign (the client identity-context-svc already uses: workload identity via
    the metadata server). A signature that does not verify under the key's
    public half is never stored.
  - A key ring: `SNAPSHOT_SIGNING_KEYS` (kid=source), `SNAPSHOT_SIGNING_ACTIVE_KID`,
    `SNAPSHOT_VERIFY_KEYS` (retired public keys). Every key id ever used keeps
    verifying.
  - `kernel.Signer.Sign` takes a context and can fail: an unreachable KMS
    refuses the snapshot (`AK-EXT/SIGNING_UNAVAILABLE`), it is never stored
    unsigned.
  - Legacy `SNAPSHOT_SIGNING_KEY` (HMAC) verifies the snapshots it signed; it
    signs only with `ENV=local` and no asymmetric key. Without a signing key the
    service starts, verifies existing snapshots and refuses new ones.
  - *Not done.* The public keys are not yet published on an endpoint for
    external verifiers (`Ring.PublicKeyPEM` exists). No environment has keys
    configured yet; a rollout provisions the KMS key and sets
    `SNAPSHOT_SIGNING_KEYS`. financial-close-svc signs its evidence with the
    same key ring design (its B18), which also records why
    `/v1/balance-snapshots` here is the kernel's ledger attestation and not a
    second ACC-16.
  - *Tests:* `internal/signing/signing_test.go` (file and KMS keys, rotation,
    verify-only keys, legacy HMAC, local-only HMAC signing, KMS outage).
- **A20. Five spec negative paths had no test — closed 2026-11-28 (audit #13).**
  - ACC-04 "posting rule ambiguity": two active rule sets for one event and
    date are refused with AK-RULE/AMBIGUOUS_RULE naming both
    (`internal/kernel/ambiguity_test.go`).
  - ACC-05 "cross-book query leakage": a ledger query scoped to one book of an
    entity returns no entry of its other books or of another entity
    (`internal/store/ledger_cross_book_pg_test.go`, real Postgres).
  - ACC-16 "signing key invalid/revoked": a revocation list was added to the
    key ring (`SNAPSHOT_REVOKED_KEYS`): a revoked key never signs (startup
    refuses it as the active key; the default signer skips it) and its
    signatures no longer verify; snapshot verify reports `key_revoked`
    (`internal/signing/signing_test.go` TestRevokedKey).
  - ACC-15 "unauthorized sensitive account export" and "snapshot built from
    unvalidated TB": see A18 (`TestTrialBalanceLifecycleRoutes` export grant;
    financial-close-svc mismatch tests).
- **A21. Two posting paths (audit #11) — guarantees converged, legacy path deprecated, 2026-11-28.**
  The legacy `/v1/postings` (events, journals, reversals) and the accounting
  kernel (`/v1/accounting-events`, `/v1/accounting-postings`) both post. 14
  services still call the legacy path, so it is not removed here; moving them
  is the per-domain switch of `tools/gak-rollout`. What made two paths
  dangerous was two places holding the accounting rules, and those now meet
  in one place: every ledger write goes through `appendLedgerEntries` inside a
  transaction that takes the period fence (`assertPeriodOpen`, sealed by the
  close: REF05 deviations), the ledger refuses an unbalanced or one-line
  journal at commit (A17), and amounts are checked against the currency's
  minor units on both (A16). The legacy write routes now answer
  `Deprecation: true` with a `Link: </v1/accounting-events>;
  rel="successor-version"`, and `gl_legacy_posting_requests_total{route,
  source_channel}` counts them per caller, which is the list of callers left
  to move. No sunset date is set: that is the owning teams' commitment.
  Test: `internal/handler/legacy_posting_test.go`.
- **A22. Shadow Ledger and Equivalence Reports did not exist — built 2026-11-30 (audit #4, migration 000040).**
  Blueprint Phase 3: pilot customers run their existing finance system in
  parallel, compare outputs and get Equivalence Reports; exit criterion
  "shadow-mode finance equivalence reporting operational", gate "Shadow
  Equivalence: parity against legacy-system outputs", metric
  "shadow-equivalence success rate". No detailed service specification
  exists; the design follows the blueprint, ZS-SVC-V-001 PDC-I-23 (shadow
  evaluation never mutates production data) and the migration-batch
  conventions (frozen extract, its hash, per-line account mapping).
  - `POST /v1/shadow-ledger/equivalence-reports` (`GL_SHADOW_LEDGER_COMPARE`):
    the legacy trial balance as a frozen extract (`source_system`,
    `source_extract_ref`, `source_extract_hash`; lines of legacy account ->
    ZoikoSuite account -> signed net balance) against a **VALIDATED** ACC-15
    dataset (A18), so the ZoikoSuite side is already reconciled to the
    ledger. An extract that is empty, malformed, maps a legacy account twice
    or does not balance is refused (422 `invalid_legacy_extract`); a dataset
    not validated is refused (422 `trial_balance_not_validated`).
  - The report (`internal/shadowledger`): per ZoikoSuite account MATCHED,
    DIFFERENT, ONLY_LEGACY or ONLY_ZOIKO, exact decimals, an explicit absolute
    tolerance (zero unless stated); verdict EQUIVALENT only when every account
    matches; debit/credit totals of both sides; a `report_hash` over inputs
    and every row. Append-only; the same dataset, extract, lines and
    tolerance return the report already made (200). Event
    `shadow-equivalence.reported`.
  - `GET .../equivalence-reports?legal_entity_id=` (`GL_SHADOW_LEDGER_READ`)
    lists newest first with the success rate over the latest report of each
    period and book; `GET .../{id}` returns one with its rows.
  - Never writes to the ledger: the store test asserts the ledger row count
    is unchanged. access-control-svc 000061 registers the actions; the demo
    seed grants them.
  - *Not done.* Comparison is at trial-balance level (account net balances);
    journal-level or document-level equivalence, and a legacy-to-ZoikoSuite
    chart mapping kept as reference data (rather than stated per extract),
    are later steps. Shadow Payroll exists separately in payroll-run-svc (and
    still uses float64 money).
  - *Tests:* `internal/shadowledger/shadowledger_test.go`,
    `internal/handler/shadow_ledger_test.go`,
    `internal/store/shadow_ledger_pg_test.go` (real Postgres, `-tags integration`).
  - *Verified 2026-12-16 (tracker SL-01; see B30).* Four defects fixed:
    - the success rate covered only the listed page;
    - the legacy extract was not kept, so the report could not be re-derived;
    - a replay of the same figures under another source label returned the
      other report;
    - identifiers could make the hashes ambiguous, and an over-long account
      code gave a 503.

## B. Interpretations and additions (decisions a reviewer may want to reverse)

- **B1. The design is "head row + append-only history".** The existing
  `chart_of_accounts` row remains the current head (so every existing reader
  and FK that references the account keeps working unchanged), and migration
  `000016_add_account_versioning` adds `account_versions`, the append-only
  history. Existing rows are backfilled as version 1 with `effective_from =
  created_at`. Every command writes history + head in one transaction under a
  `SELECT … FOR UPDATE` row lock.
- **B2. Version intervals are half-open `[effective_from, effective_to)` and
  `GetAccountAsOf` requires an explicit `as_of`.** A version that starts
  exactly at the queried instant is the one in force; the queried instant never
  belongs to two versions. `as_of` is refused when missing rather than
  defaulted to "now", because a historical read with an accidental current
  default returns a plausible wrong answer. A read before the first version is
  a 404. `EffectiveDate` wire values: a date-only string means the end of that
  UTC day (the inclusive convention callers mean by "effective from 1 July"),
  RFC3339 is honored exactly. The spec names effective dates as inputs but does
  not prescribe the wire form or interval closure; both are recorded here.
- **B3. Activate/Deactivate/Reparent append versions too.** The spec lists only
  `AmendAccountVersion` as a versioned command, but its state model says
  "historical versions queryable" and "Superseded", so every material change
  (name/type/parent/control flags/status) closes the prior interval and
  appends a version. Re-issuing the status the account is already in is an
  idempotent no-op that writes no version; the head advances in lockstep.
- **B4. `expected_version` is optional when omitted but real when supplied.**
  Existing `DeactivateAccount` callers send no version, so requiring it would
  be a flag day; when a caller supplies `expected_version` it is enforced under
  the row lock and a mismatch answers 409 `account_version_conflict` with no
  version appended. The spec's "expected_version where stateful" is read as
  this opt-in form; A6's idempotency key is the missing half.
- **B5. Reparent refuses self/descendant cycles and unnamed parents.**
  A recursive ancestor walk (recursive CTE in the store; mirrored in the test
  stub) refuses a cycle with 422 `hierarchy_cycle`; an unknown parent is 400.
  A request that omits `parent_account_id` entirely is refused, while an
  explicit `null` makes the account a root — the two cases must not be
  conflated. Re-parenting to the parent it already has is an idempotent no-op.
- **B6. Posting eligibility is served as a stable read shape preserving
  ACC-04's exact rules.** `ResolvePostingEligibility` returns
  `registered/eligible/status/version/requires_override/override_applied/
  reason`; unregistered → eligible (A9), INACTIVE → not eligible, control +
  restricted → eligible only with both `override_control_account_restriction`
  and the separate `COA_CONTROL_ACCOUNT_POSTING_OVERRIDE` authorization.
  ACC-04's inline `checkAccountRestrictions` in `PostAccountingEvent` is
  deliberately left untouched — the read surface formalizes it without
  regressing the engine. Wiring the engine onto the resolver is a follow-up
  that should change both together.
- **B7. Activate and Deactivate share one transition path with an optional
  body.** `decodeOptionalJSON` keeps body-less `DeactivateAccount` requests
  working while allowing `expected_version`, `effective_from`, `reason` and
  `evidence_refs` on either command; `ActivateAccount` is the exact inverse of
  the existing Deactivate, which is the property that matters (a reactivated
  account must be postable again — covered by a test).
- **B8. Error mapping is explicit and stable.** 404 `account_not_found`;
  409 `account_version_conflict`; 400 for unknown parent or missing fields;
  422 `account_effective_date` (date before the current interval),
  `hierarchy_cycle`, `hierarchy_backdated`. This is house-style stable codes
  rather than the spec's unspecified error envelope.
- **B9. Authz scope is the platform CoA scope.** ACC-01 is tenant-wide with no
  entity to scope on (A1), so commands authorize against
  `coaPlatformScopeID` with the `COA_*` actions (A4); the posting override is
  additionally checked at the caller-declared `legal_entity_id` when supplied,
  falling back to the platform scope when not. When entity/book land (A1),
  authorization should move to the account's entity.
- **B10. Verification of B1–B9.** Handler tests (`internal/handler/handler_test.go`):
  amend head/version, 409 stale version, explicit-null parent, activate
  inverse + idempotence, reparent move/cycle/self/backdate/missing-parent,
  eligibility matrix including the denied override, and as-of v1/v2 at
  interval boundaries, missing `as_of` → 400, before-first-version → 404.
  Integration tests (`internal/store/acc01_account_versioning_integration_test.go`,
  Postgres 16; embedded server when `TEST_DATABASE_URL` is unset): version
  appends and prior-interval closure read directly from `account_versions`,
  activate/deactivate round trip, reparent leaves posted `ledger_entries`
  untouched, and `GetAccountAsOf` reconstructs v1 (closed at the amendment),
  v2 at the half-open boundary and 404 before creation. `go build ./...`,
  `go test ./...` and the integration suite are green.
- **B11. `normal_balance` is derived on output, not stored (A2).** It is
  computed in `MarshalJSON` on `domain.Account` and `domain.AccountVersion`,
  the two shapes every account endpoint returns: CreateAccount, GetAccount,
  ListAccounts, AmendAccountVersion, Activate/Deactivate/ReparentAccount
  (Account) and GetAccountAsOf (AccountVersion, using the type in force in
  that version). No handler builds the field itself, so a future account
  endpoint gets it automatically, and no command's request, validation or
  write path changed. A `normal_balance` sent in a request is ignored; it
  is not an input. The spec says that for control account classes "the
  server is expected to resolve" the normal balance. Type is the only input
  today, and a control account takes its type's side. If a contra or
  control class that reverses the side is ever modelled, the derivation
  belongs in `NormalBalance()`, still not in a column. An unrecognised type
  yields no `normal_balance` rather than a guessed one. Covered by
  `internal/handler/acc01_normal_balance_test.go`: the mapping for all five
  types, the field on Create/Get/List/as-of responses, and a request
  carrying `normal_balance` being unable to set it.
- **B12. `AmendAccountVersion` and `ReparentAccount` require and honor an
  `Idempotency-Key` (closes A6).** Migration
  `000017_add_command_idempotency` adds `command_idempotency (tenant_id,
  idempotency_key, command, account_code, created_at, PRIMARY KEY (tenant_id,
  idempotency_key))`, RLS-scoped like the other tables and shaped after
  financial-control-svc's table of the same name. The lookup-then-record order
  is copied from that service's `BeginExecution`
  (`internal/store/execution.go`): both store methods look the key up first
  inside the write transaction; a key recorded for the same command and account
  replays the account as it now stands with `Idempotent-Replay: true` and
  writes no version; a key recorded for a different command or account fails
  409 `idempotency_key_conflict`; otherwise the command executes and the key is
  recorded only after the write has succeeded, in the same transaction, so a
  refused command (stale `expected_version`, cycle, backdate) never consumes
  its key. The handler reads the header, answers 400 `missing_idempotency_key`
  when it is absent, and passes the key straight to the store — request,
  validation and write path only, no response shape changed. A replay returns
  the head as it stands now, not a snapshot of the first response: the same
  semantics as the reference service's run replay, where a later command may
  have advanced the record but the retry still never re-executes. Consequences
  a reviewer should know: keys are tenant-scoped and never expire (the
  reference table does not expire them either); `CreateAccount`,
  `ActivateAccount` and `DeactivateAccount` do not participate because A6's
  rationale still stands (unique code / status make them naturally idempotent);
  the same key with a different payload for the same command and account
  replays the original result rather than comparing bodies, as the reference
  service does. Covered by `internal/handler/handler_test.go` (missing key 400
  for both commands, replay at version 2 with `Idempotent-Replay: true` and no
  second version, cross-command reuse 409) and by
  `internal/store/acc01_account_versioning_integration_test.go` (amend and
  reparent repeated under one key with `account_versions` and
  `command_idempotency` row counts read directly, cross-command conflict, and a
  stale-version refusal that does not consume the key so the corrected retry
  runs).
- **B13. A1 is answered with entity- and book-scoped account versions, not a re-keyed chart.** The chart stays tenant-wide for what an
  account *is*: its code, type and control nature mean the same thing in every entity of a tenant, and every journal line, ledger entry,
  mapping and join keeps pointing at that one row. Re-keying the identity itself would change every one of those references and
  every service that sends an `account_code`, for no behaviour a scoped version does not already give. What can legitimately differ by
  entity or book is now versioned per scope (migration 000026, `account_scope_versions`, append-only, one open version per scope):
  - *What a scoped version sets.* The account name, its parent in the hierarchy and whether it is open for use (ACTIVE or INACTIVE).
    A field left unset inherits from the less specific version. The most specific version in force on a date wins, field by field:
    book, then entity, then the tenant version. Each scope numbers its own versions; a newer one closes the one before it, and an
    earlier date than the open one is refused (`effective_date_invalid`).
  - *API.* `POST` and `GET /v1/chart-of-accounts/{code}/scoped-versions` (action `COA_ACCOUNT_AMEND` / `COA_ACCOUNT_VIEW`, checked on
    the legal entity named). `GET .../as-of` and `.../posting-eligibility` take `legal_entity_id` (and `book_id`) and answer for that
    scope, saying for each of name, parent and status whether it came from the BOOK, the ENTITY or the TENANT. Without them the answer is
    the tenant version, exactly as before.
  - *Where the scoped status is enforced.* The kernel posting engine (an account closed for a book is refused for that book, dated from
    the version's effective date, so history is unchanged) and the legacy journal path (`account_inactive`). A closed account in one
    entity stays open in another.
  - *Scoped hierarchy.* A scoped parent is checked against the hierarchy as that scope sees it, so a loop is refused
    (`hierarchy_cycle`); another entity can hold the opposite arrangement. It is for reading and reporting: whether an account may be
    posted to (a header account has children) is still decided by the tenant hierarchy.
  - *Still tenant-level.* Account type, control type, direct-posting restriction and book applicability (`PUT /v1/account-applicability`).
    A1's consequence "two entities cannot hold different versions of the same account code" no longer holds for the facts above; it
    still does for the type.
- **B14. CLOSE_REVIEW admits a journal-level designated close journal, not a
  permission-only bypass (closes financial-close-svc A4).** ACC-14's posting
  table says CLOSE_REVIEW permits "Only designated close journals/workflows"
  but defines neither the designation nor the mechanism. This service now
  persists a nullable `journal_headers.close_journal_designation` (migration
  `000027_add_close_journal_designation`) from a closed allowlist:
  `ACCRUAL_RECOGNITION` (ACC-07), `PREPAYMENT_RECOGNITION` and
  `PREPAYMENT_TERMINATION` (ACC-08). Every value must agree with the journal's
  ACC-03 type — all three are `ACCRUAL` — and the database CHECK repeats that
  rule. A caller cannot invent a designation; an unrecognised value or a
  type mismatch is 422 `invalid_close_journal_designation` even in an OPEN
  period. The designation is not the SOFT_CLOSE override: `SOFT_CLOSE`
  (`RESTRICTED`) still requires `override_soft_close=true`, a non-empty
  `soft_close_override_reason`, and `GL_SOFT_CLOSE_POSTING_OVERRIDE`; that
  override is not a CLOSE_REVIEW mechanism and an ordinary journal carrying it
  is still refused in CLOSE_REVIEW. During `CLOSE_JOURNALS_ONLY`, a valid
  designation is honored only when the poster also holds the separate
  `GL_CLOSE_REVIEW_POSTING` action (registered by access-control-svc migration
  `000019`), checked at creation, validation-commit, posting, approved posting,
  adoption and reprocessing. Registration only makes the action authorable; a
  deployment must still grant it to the principal that posts close journals
  (financial-close-svc uses the human request principal). A `CLOSED` period
  returns `ErrPeriodHardClosed` and is never turned into an allowance by a
  designation.
  The external refusal for an ordinary non-designated journal in CLOSE_REVIEW
  remains HTTP 412 `period_locked`, exactly as before; internally the close
  client now distinguishes `ErrCloseJournalsOnly` from
  `ErrPeriodHardClosed` so the handler can make the designated-only decision.
  The created outbox event carries the designation as audit evidence.
  Verification: handler tests in `internal/handler/close_review_posting_test.go`
  (ordinary CLOSE_REVIEW refusal, designated create/post, missing action,
  invalid and type-mismatched designations, hard-closed refusal),
  `internal/handler/posting_engine_test.go` (ordinary ACC-04 event refusal),
  `internal/close/client_test.go` (policy mapping), store integration tests in
  `internal/store/close_journal_designation_store_test.go` (round trip, outbox,
  DB CHECK, and the guarded down migration refusing while a row depends), and
  financial-close-svc's `internal/handler/close_journal_meta_test.go` plus
  `internal/clients/gl_journal_contract_test.go` (request shape for ACC-07/08
  recognition and termination, SOFT_CLOSE override only in SOFT_CLOSE).
- **B15. `QueryLedger` gains a transaction-date window and a journal-status
  filter (2026-10-26).** Added for reconciliation-intelligence-svc's A2a: it
  proposes the book side of an UNMATCHED bank statement line from one cash
  account's entries near the statement date. ACC-05 names `QueryLedger` as
  its read contract, so this extends that route in its existing `?field=`
  style rather than adding a search route.
  - *Parameters:* `transaction_date_from` / `transaction_date_to`
    (YYYY-MM-DD, inclusive, either end optional) and `journal_status`. They
    are accepted on `/v1/ledger/entries` and on `/v1/ledger/as-of`, which
    builds the same filter.
  - *Validation (400):* a malformed date, `from` after `to`, or a status
    other than FINALIZED or REVERSED.
  - *Why a status filter:* `ledger_entries` is append-only, so a REVERSED
    journal's entries stay listed. bank-reconciliation-svc refuses to match
    a journal that is not FINALIZED, so a reader looking for live postings
    asks for `journal_status=FINALIZED`. The filter is one EXISTS probe on
    `journal_headers`' primary key per candidate row, not a second query.
  - *transaction_date, not posting_date:* the business date of the cash
    movement is what a bank statement date reflects. posting_date can be
    the period end of an accrual.
  - *Index:* migration 000028 adds `idx_ledger_entries_account_txn_date`
    `(tenant_id, legal_entity_id, account_code, transaction_date)`. The
    existing scope index puts `book_id` before `account_code` and carries no
    date.
  - *Why the down migration has no refusal guard:* the up adds only an
    index, which holds no data. Dropping it loses nothing a re-run cannot
    rebuild; the read stays correct, only slower.
  - *Verification:*
    - handler tests in `internal/handler/acc05_ledger_test.go`: the filter
      reaches the store from both routes, and malformed input gets 400;
    - `internal/store/ledger_window_pg_smoke_test.go` on real Postgres: the
      window is inclusive at both ends, and FINALIZED drops a reversed
      journal and keeps its reversal;
    - 000001–000028 applied from empty with `psql --single-transaction -v
      ON_ERROR_STOP=1`, and 000028 taken down and up again by hand.
- **B16. ACC-01 maker-checker is scoped to control accounts, not every
  hierarchy change or every account (2026-11-07).** A4 closes the spec's SoD
  line for exactly what it names — "material control-account or hierarchy
  change" — not every `ReparentAccount`/`AmendAccountVersion` call.
  - *Why control-account-scoped, not every reparent:* a control account
    (`is_control_account = true`) is the fraud-relevant and rollup-relevant
    case this control exists for — an account other parts of the platform (or
    a bank/intercompany reconciliation) trust without re-checking, and the one
    place a single insider moving or redefining it unilaterally is the actual
    risk. An ordinary account's reparent (e.g. reorganising expense
    sub-accounts) changes no control account's standing and is not gated,
    matching the spec's own word "material" rather than reading it as every
    hierarchy edit.
  - *Mechanism — a side table, not a new state on `account_versions`:*
    `account_change_approvals` (migration 000031) records a pending change;
    `account_versions`/`chart_of_accounts` are untouched until
    `ApproveAccountChange` applies it. This keeps the existing "at most one
    open version per account" invariant and the ordinary, ungated path
    exactly as they were — no existing caller or test changed behaviour.
  - *Re-validated at approval time, not just at proposal time:* `ApproveAccountChange`
    re-checks `expected_version` against the account's current version under
    a fresh row lock, so a change the account has moved past in the meantime
    is refused (`ErrAccountVersionConflict`), not silently replayed against
    stale facts.
  - *Events:* the A5 lifecycle event (`hierarchy-changed` / `amended`) fires
    at approval time, when the change is real, not at proposal time, when it
    may never be approved.
- **B17. `reason` becomes mandatory on the same gate B16 defines as
  "material", not on every command (2026-11-07).** A8's evidence/lineage line
  wants reason retained with "every material change"; this codebase has no
  general notion of "material" to hang that on except the one B16 already
  built. Reusing it, rather than inventing a second materiality test, means
  `reason` is required exactly where a human will actually read it back
  (reviewing a control-account change) and exactly nowhere an existing caller
  — test or real — was already passing an empty one, since every existing
  account in this codebase is non-control and so never reaches the gate.
  - *Why not make it mandatory everywhere:* every one of the five commands'
    existing callers may omit `reason` today; requiring it platform-wide would
    refuse live traffic with no deprecation window, not just fail new tests —
    the same "not a silent addition" reasoning A1 and A9 are recorded under.
  - *Verification:* `internal/store/acc01_maker_checker_integration_test.go`
    — `TestPgStore_MaterialChange_RequiresReason` (real Postgres: a blank or
    whitespace-only reason is refused on both `ReparentAccount` and
    `AmendAccountVersion` for a control account; an ordinary account's
    amendment with no reason still applies immediately, unaffected).
- **B18. `source_policy_ref` is a free-text reference, captured on every
  reparent/amendment, not only the gated path (2026-11-07).** Unlike `reason`
  (B17), nothing here gates whether `source_policy_ref` may be supplied —
  it's accepted and stored on `ReparentAccount`/`AmendAccountVersion`
  regardless of materiality, landing on the pending `AccountChangeApproval`
  for a gated change or directly on the new `account_versions` row otherwise.
  It is never required; `Create`/`Activate`/`Deactivate` do not accept it,
  matching reason/evidence's existing scope to the four commands that produce
  a version with a story behind it.
  - *Why free text, not a typed reference:* the spec's wireframe gives
    "source policy" no type and no referenced entity — this service has no
    policy/workflow table to point a foreign key at, and inventing one here
    would be designing a different capability's data model, not filling
    ACC-01's own gap.
  - *Verification:* `internal/store/acc01_maker_checker_integration_test.go`
    — `TestPgStore_SourcePolicyRef_RoundTrips` (real Postgres: a
    `source_policy_ref` supplied on `ReparentAccount` appears on the pending
    `AccountChangeApproval` immediately, and on the `account_versions` row
    once `ApproveAccountChange` applies it).
- **B19. An unregistered account code posted via `CreateJournal` enriches the
  existing `journal.created` event rather than refusing the post or adding a
  new event type (2026-11-07).** A9 investigated enforcing registration and
  found real cross-service exposure (see A9); this is the non-breaking first
  step — make the fact observable before anyone decides to enforce it.
  - *Why enrich, not a new event:* `created_data` already carries optional,
    conditionally-present facts (`soft_close_override_reason`,
    `close_journal_designation`) — `unregistered_account_codes` follows the
    same shape, present only when at least one line's account code names no
    row in this tenant's chart of accounts, absent otherwise.
  - *Why in the same transaction as the write, not a side query:* the check
    (`unregisteredAccountCodes`) runs inside `CreateJournal`'s own
    transaction, so the fact is exactly as durable as the journal it
    describes — no separate process can fail to record it.
  - *Also logs:* `s.log.Warn` with the journal id, tenant and the codes, for
    anyone watching logs rather than the event stream.
  - *Deduplicated, not per-line:* two lines naming the same unregistered code
    (a debit and its offsetting credit) appear once in
    `unregistered_account_codes`, not twice.
  - *Verification:* `internal/store/acc01_unregistered_account_code_test.go`
    on real Postgres — an unregistered code still posts successfully and the
    event names it exactly once; an all-registered journal carries no such
    field at all.

- **B20. `account-balances` control population: an account's balance at a
  cut-off (BR-02b, 2026-12-02).** bank-reconciliation-svc's balance proof
  needs "book cash balance" at the statement date (ZS-CONTROL-001 §14
  "Statement closing balance = book cash balance +/- approved reconciling
  items"). Nothing here answered that: `QueryAccountBalance` reads the
  derived `ledger_balances` projection for ONE fiscal period's movement, with
  no currency; `trial-balance` is one fiscal period; `account-postings` up to
  the cut-off is the account's whole history, which a consumer must page
  through to verify. So: `GET /v1/control-populations/account-balances`
  (`legal_entity_id`, `account_codes` 1-20, `normal_balance`, `as_of`
  required): one record per account and currency, the exact sum of EVERY
  posted `ledger_entries` row dated on or before `as_of`, across fiscal
  periods, read from the entries themselves, never the projection.
  Reversed originals and their reversals are both included and net to zero.
  An account nobody posted to is an empty population (the consumer reads
  zero); an account with two currencies is two records, never netted.
  Watermark `gl13:n=<records>;entry_seq=<max>;md5=<digest>` (digest over
  amount, entry count and max entry_seq), so a back-dated posting moves it
  even when it nets to zero; a posting after `as_of` does not. Same
  `GL_CONTROL_POPULATION_READ` action, same REPEATABLE READ read-only
  snapshot and paging as the other grouped populations (no new store
  machinery). An unregistered account code (B19) is not an error here: with
  no postings it is an empty population. Tests:
  `internal/store/control_population_account_balances_integration_test.go`
  (cumulative across periods, inclusive cut-off, exact 0.1 + 0.2, sign by
  normal balance, empty account, currencies split, paging with a stable
  watermark, back-dated pair moves the watermark, later posting doesn't,
  entity and tenant isolation, nothing inserted) and
  `internal/handler/control_population_account_balances_test.go` (every
  parameter rule, authz action, fail-closed paths); mutation checks on the
  inclusive cut-off and the entity filter.
- **B21. `RequestCorrection` requires an `Idempotency-Key` and replays a
  retry (tracker ID-08).** ACC-03 lists RequestCorrection as a command with an
  Idempotency-Key. The handler built the correcting journal's `correlation_id`
  as `correction:<original>:<new UUID>`, new on every call, so a retry after a
  lost response created a second correcting journal: a second draft that could
  be approved and posted. The key is now `correction:<original>:<Idempotency-Key>`,
  so a retry resolves through the existing `(tenant_id, correlation_id)` unique
  index (migration `000002`) to the first correction and is answered 200 with
  it; the first call is 201. A new key is a new correction, because one journal
  may legitimately be corrected more than once ("corrections create new
  journals"); for the same reason there is no unique index on
  `correction_of_journal_id`. The key is scoped to the journal being corrected,
  so reusing it on another journal is independent. A missing or blank key is
  400 `missing_idempotency_key`; a key over 200 characters is 400
  `invalid_idempotency_key`, because the correlation id is `VARCHAR(255)` and a
  longer one would fail in the database as a 503. Both refusals happen before
  any read or write. Not covered: the same key with a different body returns
  the first correction without comparing them (tracker ID-15). Callers must now
  send the header; no other service calls this route. Tests:
  `internal/handler/acc03_lifecycle_test.go` (retry replays with one correction
  in the store, a new key creates a second, the same key on another journal is
  independent, missing/blank/over-long key refused with nothing written);
  mutation checks on the key source, its journal scope, the 200 replay, the
  empty, blank and length checks.
- **B22. `RunReconciliation` and `CreateBalanceSnapshot` require an
  `Idempotency-Key` and replay a retry (tracker ID-09).** ACC-06
  StartControlRun and ACC-16 CreateFinancialSnapshot are commands with an
  Idempotency-Key. Both inserted a new row with a fresh UUID per call, so a
  retry after a lost response created a second run (and, for a break, raised
  the exception case and its `reconciliation.break-raised` event again) or a
  second signed snapshot and `balance-snapshot.signed` event. Both now claim
  the key in `command_idempotency` (migration `000017`), in the transaction
  that inserts the run or snapshot, with the command name, the new record's id
  and a SHA-256 of the request; migration `000041` adds the nullable
  `request_hash` column (the ACC-01/02 claims keep comparing command and
  entity). A retry with the same key and request is answered 200 with
  `Idempotent-Replay: true` and the first record, before anything is read,
  computed or signed again, so a ledger that moved in between does not change
  the answer. The same key with another request, or a key claimed by another
  command, is 409 and runs nothing. A missing or blank key is 400
  `missing_idempotency_key`; one over 255 characters is 400
  `invalid_idempotency_key`. Concurrent retries: the claim is inserted before
  the run or snapshot, so the second request waits on the claim's primary key
  and, once the first commits, writes nothing and replays the winner; if the
  first rolls back, the second proceeds. A replayed reconciliation is not
  counted again in the reconciliation metrics, and both commands now count a
  200 as a duplicate-prevention hit. The key is carried on the HTTP request
  struct (`json:"-"`), not on the Actor: consolidation takes one snapshot per
  entity internally with the caller's Actor, and a key carried there would
  have made every entity's snapshot replay the first. Those internal
  snapshots stay un-keyed. Tests:
  `internal/store/kernel_idempotency_integration_test.go` (replay returns the
  first snapshot after the ledger moved, one row and one event; replayed break
  raised once; 409 for another request and for another command's key; 400 for
  missing and over-long keys with nothing written; the claim is
  tenant-scoped; 8 concurrent retries create one run); every kernel test now
  sends a fresh key per call through the shared helper.
- **B23. Versioned creates and the FX override request require an
  `Idempotency-Key` and replay a retry (tracker ID-10).**
  `CreateAllocationRule` (ACC-09), `CreateReconciliationTolerance`,
  `RequestFXOverride` and `PutConsolidationMapping` created a new record per
  call. A retry after a lost response added another version of the same
  content: another allocation-rule DRAFT for an approver to choose between,
  another tolerance version, another PENDING override request, or, for a
  mapping, a new ACTIVE version that superseded the one just written. Each
  retry also raised its event again. Each command now claims the key in
  `command_idempotency` in the transaction of its insert, using the B22
  mechanism, with no new migration. The commands are recorded as
  `CREATE_ALLOCATION_RULE`, `CREATE_RECON_TOLERANCE`, `REQUEST_FX_OVERRIDE`
  and `PUT_CONSOL_MAPPING`. A retry with the same key and request gets 200
  with `Idempotent-Replay: true`. The record is returned as it stands now: a
  draft approved since shows ACTIVE, a request decided since shows its
  decision, and a mapping replaced since shows SUPERSEDED. A replayed mapping
  is not put back in force. The same key with another request, or with
  another command's key, gets 409. A missing key, or one over 255 characters,
  gets 400. The mapping's request hash covers the group id from the path, so
  the same key and body sent for another group is refused, not answered with
  the first group's mapping. A mapping version has no id of its own, so it
  is claimed as `<group_id>:<version>`. Its claim is taken after the next
  version is read, under the existing per-group lock, so a concurrent retry
  waits there and supersedes nothing. The replay is answered before the
  request is validated again. So a retry still gets its result after
  reference data changed (for example a group account deactivated since),
  while a new request with that data is refused. The FX override route
  checks the key after its REF-03 retirement check, so a retired route
  always answers that it is retired. `openapi.yaml` now documents the
  required header and the 200 replay on these four operations and on the two
  B22 operations. That had been missing for B22; a test now keeps the
  document and the handlers in step.
  Tests:
  - `internal/store/kernel_idempotency_versioned_integration_test.go`, per
    command: replay, retry after approval or decision, 409 for another
    request or another command's key, 400, and the mapping group scope and
    the retry after a chart change.
  - The same file holds deterministic concurrent-loser tests for all six
    keyed commands (B22 and B23). The test holds the claim uncommitted until
    the request blocks on it, so the loser path is always taken. The
    8-goroutine race tests only reach it when the requests happen to
    overlap.
  - `internal/kernel/idempotency_test.go` holds the claim decision,
    including another command's claim with an identical request hash.
  - `internal/handler/openapi_parity_test.go` checks the header
    documentation.

  Mutation checks: B23 16 of 17 caught, B22 8 of 9. The B22 figure of 9 of 9
  reported when it was committed came from a broken runner: the test pattern
  was passed through `cmd.exe`, which split it at `|`, so every run failed.
  The two survivors remove the early replay for allocation rules and for
  snapshots. Those mutants are equivalent in output: rule validation reads
  nothing that can change, and a re-executed snapshot still loses its claim
  and returns the first. The early replay there only saves the work.
- **B24. Instantiating a rule pack is one unit, and a repeat completes or
  replays it (tracker ID-11).** `InstantiateRulePack` created each rule set
  of a pack in its own transaction. It answered the first name and version
  already present with 409 `already_exists`. A failure part-way through
  therefore left a partial pack that no retry could complete: every retry
  stopped at the first rule set, with `created: []`. A retry after a lost
  response was refused instead of answered.

  The pack is now identified by the pack and version (the
  `posting_rule_sets_version` unique key, no Idempotency-Key needed). All of
  its rule sets are created in one transaction, or none is.

  Each insert uses `ON CONFLICT ON CONSTRAINT posting_rule_sets_version DO
  NOTHING`. A caught unique violation would not work here: it aborts the
  whole Postgres transaction. A rule set already recorded under the name and
  version is read back, with an explicit tenant filter, and compared:
  - The same content hash, domain, event type, book type, framework,
    jurisdiction, test pack id and effective dates means it is reused and
    returned as it stands. Status, ids and approvals are not compared, so a
    retry after the draft was tested or approved still replays.
  - Anything else refuses the whole pack: 409 AK-DUP
    `RULE_SET_VERSION_CONFLICT` naming the rule set and the field. The
    response body changes from the old `already_exists` shape to the Problem
    body.

  The answer is 200 with `Idempotent-Replay: true` when every rule set
  already existed, otherwise 201. A concurrent instantiation of the same pack
  waits on the first one's uncommitted rows. It then reuses them if that one
  commits, or inserts them itself if it rolls back. `CreateRuleSet` and the
  pack share one draft preparation and one INSERT statement, so the two
  paths cannot drift apart.

  Tests:
  - `internal/store/kernel_rulepack_idempotency_integration_test.go`:
    - a retry replays (same ids and order, no second event);
    - a retry completes a partially created pack and reuses the existing
      rule set;
    - a conflict on the first or the last rule set writes nothing;
    - an 8-way race creates one pack;
    - a deterministic wait on a held, uncommitted rule set, committed then
      rolled back;
    - tenant isolation;
    - a replay through a superuser connection, where RLS does not apply,
      returns only the tenant's own rule sets.
  - `internal/kernel/rulepack_instantiate_test.go`: the comparison, field by
    field.
  - The existing repeat test now expects 200.

  Mutation checks: 10 of 10 caught.

- **B25. A reprocess that loses a race answers with the winner's result and
  never fails a committed execution (tracker ID-12).** `ReprocessFailedPosting`
  retries the commit of a FAILED execution whose journal exists. The journal
  transitions are guarded (`WHERE status = from`), so two concurrent
  reprocesses cannot post it twice. But the loser's refused transition went to
  `failExecution`, and `MarkPostingExecutionFailed` had no status guard: it
  wrote FAILED over the winner's COMMITTED and answered 503. The ledger held a
  posted journal while its execution read as failed, holding up period close,
  until someone reprocessed again.

  Two changes:
  - `MarkPostingExecutionFailed` never updates a COMMITTED execution; the
    write is a no-op. ACC-04's state model has COMMITTED as terminal ("no
    partial committed state"). This also covers the replay path, whose claim
    can be taken over after `ReprocessClaimTimeout`: a stalled first claimant
    that fails after the takeover committed no longer overwrites it.
  - When the transition is refused with `ErrInvalidTransition`, the handler
    re-reads the journal. FINALIZED means the other request won: the handler
    answers 200 with the stored execution, keeping the winner's
    `committed_at`, or records the commit itself when the winner had not yet
    (crashed between the two writes). Any other state means the other
    request is still running: 409 `reprocess_in_progress`, the code the
    replay path already uses, and the execution is left as it was.

  Every other failure still marks the execution FAILED or QUARANTINED, as
  before.

  Tests:
  - `internal/handler/posting_engine_test.go`: the loser of a race, from a
    VALIDATED and from a PENDING journal; a winner that finalized but did not
    record its commit; a winner still running (409, execution untouched); a
    plain store failure still fails the execution. The stub's
    `MarkPostingExecutionFailed` mirrors the store guard, and a
    `beforeTransition` hook stages the concurrent request by replacing the
    stored rows, so the handler keeps the stale copy it read.
  - `internal/store/posting_reprocess_store_test.go` (real Postgres):
    COMMITTED is kept against FAILED and QUARANTINED, with its journal and
    commit time; a claimed (VALIDATING) execution still fails; another tenant
    naming the execution id changes nothing.

  Mutation checks: 8 of 8 caught. Dropping the tenant filter from this
  UPDATE was not caught by any test before ID-12; the tenant-scope test
  closes that.

- **B26. Compiling a trial balance claims the Idempotency-Key; a retry
  returns the dataset the key compiled (tracker ID-13).** ACC-15
  GenerateTrialBalance is a command with an Idempotency-Key, but
  `POST /v1/trial-balance/compile` never read it. Every call stored a new
  dataset under a fresh id and raised `trial-balance.generated`. A retry
  after a lost response therefore left two datasets, possibly with
  different figures if postings landed in between, and consumers saw two
  events for one request.

  The key is now required: 400 `missing_idempotency_key` when absent or
  blank, 400 `invalid_idempotency_key` over 255 characters (the shared
  `requireCommandKey`). It is claimed in `command_idempotency` as the first
  statement of the dataset's REPEATABLE READ transaction, with command
  `COMPILE_TRIAL_BALANCE`, the dataset id and a SHA-256 hash of legal
  entity, fiscal period and book.
  - The same key and scope: 200 with `Idempotent-Replay: true` and the
    stored dataset, with no second dataset or event.
  - The same key for another scope, or a key another command claimed: 409
    `idempotency_key_conflict`, nothing written.
  - A concurrent compile with the same key waits on the claim. If the first
    commits it gets a unique violation (23505; a plain INSERT reports it so
    under REPEATABLE READ too, which the held-claim test pins) and replays
    the first dataset from a new transaction. If the first rolls back it
    compiles itself.

  Choices a reviewer may reverse:
  - A replay returns the dataset as it now stands. Its lines, totals and
    watermarks are those it was compiled with, even if the ledger has moved
    on; its status may since be VALIDATED or SUPERSEDED. A retry repeats the
    request, it does not recompile. A fresh trial balance needs a new key.
    So a retried close whose dataset was superseded meanwhile gets that
    dataset, and validating it is refused (409), which is the right answer
    for stale evidence.
  - The key is looked up before the transaction is opened, so the usual
    retry never takes the REPEATABLE READ snapshot. That look-up is an
    optimisation: without it the claim would still catch the retry
    (mutation M1 below is equivalent).

  financial-close-svc, the only caller, already sent
  `<request id>:compile-trial-balance:<period>`, which repeats with the
  inbound request it serves. Its client accepted only 201 and now accepts
  the 200 replay too (its B28).

  Tests:
  - `internal/store/trial_balance_idempotency_integration_test.go` (real
    Postgres):
    - a retry after new postings returns the first dataset unchanged and a
      new key compiles afresh;
    - a replay after validation and after supersession;
    - the same key for another period, book or entity, and another
      command's key with the same hash, are refused with nothing written;
    - an 8-way race compiles once;
    - a deterministic wait on a held, uncommitted claim, committed then
      rolled back;
    - tenant isolation with the same key and the same request, through the
      superuser test pool.
  - `internal/handler/handler_test.go`: key required (missing, blank, too
    long), the key passed down, 201 for a first compile, 200 with
    `Idempotent-Replay` for a replay, 409 for a conflict. The existing
    compile tests send a key.

  Mutation checks: 10 of 11 caught; the survivor is the equivalent early
  look-up. A first run caught 8 of 12: the command comparison was masked by
  the hash comparison (the test's other-command claim now carries the same
  hash), and a `40001` branch for the claim proved unreachable (Postgres
  reports 23505) and was removed rather than kept untested.

- **B27. REOPEN and RESEAL of a period seal are bound to their
  Idempotency-Key (tracker ID-14).** `POST /v1/period-seals` was safe by
  state alone: SEAL of a sealed period answers `existing`, REOPEN needs
  SEALED and RESEAL needs REOPENED. The state check cannot tell a retry
  from a new request, though. A REOPEN retried after the period was sealed
  again found SEALED and reopened it a second time, and a RESEAL retried
  after a new reopen sealed that reopen too. The kernel spec says an
  infrastructure retry must never create an additional accounting
  consequence, and R2R ACC-14 lists "closed period reopened implicitly" as
  an anti-pattern.

  Every action now requires the key: 400 `missing_idempotency_key` or
  `invalid_idempotency_key` (the shared `requireCommandKey`). REOPEN and
  RESEAL claim it in `command_idempotency` with command `REOPEN_PERIOD` or
  `RESEAL_PERIOD`, the entity `<legal entity>:<period>` and a hash of
  entity, period, action, authority and reason. The claim is written in the
  same transaction as the state change, under the period's advisory lock.
  - The look-up runs under that lock, before the state check. A claimed key
    with the same request answers 200 with `Idempotent-Replay: true` and the
    seal as it now stands, whatever the state. No seal event, no outbox
    event. So a late REOPEN answers SEALED and a late RESEAL answers
    REOPENED, and neither changes anything.
  - The same key for another action, authority, reason or period, or a key
    another command claimed: 409 `state_conflict`, nothing written.
  - The lock serialises one period only. The same key used at the same
    moment on another period is held by an uncommitted claim. The claim
    insert waits for it: if the holder commits, the unique violation is a
    409; if it rolls back, the request goes ahead.
  - SEAL claims nothing. It is already idempotent by state, and a SEAL
    after a reopen is refused by state (RESEAL is the action for that).

  Choices a reviewer may reverse:
  - A replay answers the seal as it now stands, not the seal the first
    request produced. The kernel keeps the seal's history, not every
    response, and the current state is what the caller must act on.
    financial-close-svc checks it (its B29).
  - The envelope middleware already required the key on material writes
    (INV-08), so no well-formed caller sent none. The handler check makes it
    explicit and gives the documented 400 codes.

  Tests: `internal/store/kernel_seal_idempotency_integration_test.go` (real
  Postgres, through the HTTP handler):
  - a retried REOPEN and RESEAL replay with the header and raise nothing;
  - a REOPEN delivered after the re-seal does not reopen, and a RESEAL
    delivered after a new reopen does not seal;
  - another authority, reason, action or period, or another command's key
    with the same hash, is 409 with nothing written;
  - every action without a key is 400 with nothing written;
  - an 8-way concurrent REOPEN reopens once;
  - a deterministic wait on a key held for another period, committed then
    rolled back;
  - tenant isolation through a superuser connection.
  `openapi_parity_test.go` lists `ApplyPeriodSeal` among the operations
  that require the key and document the 200 replay.

  Mutation checks: 11 of 11 caught. Among them, each of the two `claim()`
  calls removed, the look-up removed, the hash or the command not
  compared, the reason left out of the hash, the replay not marked (no
  header), the look-up's tenant filter dropped, a held key not taken as a
  conflict, and the key not required. The command comparison first
  survived: the action is part of the hash, so another action's key fails
  the hash anyway. A key another command claimed with the same hash now
  pins it.

- **B28. A repeated correlation_id on CreateJournal or CopyJournal is
  replayed only for the same request (tracker ID-15).** correlation_id is
  the idempotency key of both commands: the partial unique index on
  `(tenant_id, correlation_id)` makes a repeat return the first journal
  rather than create a second. It returned the first journal whatever the
  repeat said, though. A client that reused a correlation_id for a
  different journal (other lines, amounts, period or entity) got 200 and
  believed its journal was stored. Nothing was duplicated, but the
  mistake was hidden. The kernel spec (§29) scopes the command idempotency
  key to tenant and operation, and the ID-06 rule is that a key reused for
  another request is refused.

  Migration `000042` adds `journal_headers.request_hash` (nullable
  `CHAR(64)`).
  - The handler hashes what the caller sent: the command, the journal
    copied, the body, and the envelope values that shape the journal
    (`X-Book-Id`, reporting basis, evidence refs). A copy is hashed over
    its own body, not the journal it copies, so a draft source amended
    between a copy and its retry does not turn the retry into a conflict.
  - The hash leaves out the three admission overrides
    (`override_control_account_restriction`, `override_soft_close`,
    `soft_close_override_reason`). They decide whether the journal is let
    in now, not what it says, and a caller derives them from the period's
    state at send time. financial-close-svc's `closeJournalMeta` sets the
    soft-close override only while the period is in SOFT_CLOSE, so a retry
    after the move to CLOSE_REVIEW would otherwise be refused for its own
    journal. `close_journal_designation` stays in the hash: it is stored
    and must agree with the journal type.
  - The hash is stored with the journal.
  - A repeat is looked up after authentication and authorization but
    before the period, account and control checks. The same request
    answers 200 with `Idempotent-Replay: true` and the journal as it now
    stands. Another request is 409 `idempotency_key_conflict`, nothing
    written.
  - Because the look-up comes first, a retry is answered with its journal
    even after the period closed or an account changed. Before, it got 412
    `period_locked` for a journal that existed.
  - A concurrent repeat that waited on the unique index is checked the
    same way in `insertJournal`: `domain.ErrIdempotencyKeyConflict` → 409.

  A journal without a hash predates the migration or was written by
  another path. `domain.JournalHeader.AnswersCreate` decides:
  - a plain create from before the migration is still replayed, as it
    always was, because its request was never fingerprinted;
  - a reversal, correction, recurring instance, or event or kernel posting
    (any of `reversal_of_journal_id`, `correction_of_journal_id`,
    `recurring_template_id`, `posting_execution_id`,
    `source_accounting_event_id`, `source_event_id` set) is never a create
    request's journal: 409.

  The other paths record no hash and keep their own replay unchanged.

  Callers checked: financial-close-svc is the only service that posts to
  `POST /v1/journals`. Its correlation_id is the schedule and fiscal period
  and its dates are the period's end, so its retries repeat the request.
  A retry whose amount changed (an amended schedule) is now refused (409,
  which its client reports as `ErrJournalPostingFailed`) instead of being
  answered with a journal for the old amount. That is the point of the
  change. accounts-receivable-svc posts through `/v1/postings/events`, and
  the other ledger clients only read.

  Choices a reviewer may reverse:
  - A legacy create that carried a `source_event_id` is refused on a repeat
    instead of replayed. It cannot be told apart from an event posting. It
    matters only for a retry that straddles the deploy.
  - The replay returns the journal as it now stands (a draft since amended
    shows the amendment), the same rule as B26 and B27.

  Tests:
  - `internal/handler/journal_idempotency_test.go`:
    - a retry replays with the header;
    - another amount, account, description, period or entity is 409, and
      so is another `X-Book-Id`;
    - a retry after the period closed still replays, while a new journal
      there is still refused;
    - a lost race is 409;
    - a copy retry replays even after the source's lines were amended,
      while another copy body, a copy of another journal, or a create
      reusing a copy's correlation_id is 409;
    - a retry with other admission overrides replays, for a create and a
      copy;
    - every kind of journal without a hash.
  - `internal/store/journal_request_hash_store_test.go` (real Postgres):
    - the hash round-trips;
    - same request replays, another is refused, and a path recording no
      hash still replays;
    - legacy plain create replays and event posting is refused;
    - an 8-way race over two different requests creates one journal,
      replays the same request and refuses the other;
    - tenant isolation through the superuser test pool.

  Mutation checks: 13 of 14 caught. The survivor, the command left out of
  the hash, is equivalent: the copied journal's id is in the hash and is
  set exactly for a copy. A first run let the copy-hashed-over-the-source
  mutation survive, because the test amended a field the copy body
  overrides. It now amends the source's lines.

- **B29. The period seal fences every ledger writer against a concurrent
  close (tracker PC-01, reconfirmed 2026-12-16; closes A14's race).** ACC-15
  negative path "posting races close transition" and ACC-04 "closed period
  race during commit". GL's period checks are remote reads made before the
  posting transaction. The fence is the kernel seal: `assertPeriodOpen`
  takes the period's advisory lock shared and reads `period_seals` under
  it, and `POST /v1/period-seals` takes the same lock exclusively. So a
  posting either commits before the seal's watermark is taken, or waits
  and then sees the seal.

  Reconfirmed against the code: `appendLedgerEntries` is the only writer of
  `ledger_entries`, and each of its four callers checks the seal in the
  same transaction, before writing:
  - `TransitionJournal` to FINALIZED (create/post/approved-post);
  - `ReverseJournal`;
  - kernel posting;
  - system journal.

  financial-close-svc seals the period before compiling the trial balance
  (`KERNEL_PERIOD_SEAL_MODE=enforce`, the default, also in docker-compose
  and the Kubernetes manifest).

  Before this, only the kernel posting path was tested against a seal
  landing mid-flight (`TestNoPostingSlipsIntoAPeriodAfterItsWatermark`, a
  timing-based burst). `TestPC01_AnInFlightJournalPostAndReversalWaitForTheSeal`
  now pins the manual journal post and the reversal deterministically:
  - a seal is held in progress (the lock taken exclusively and the SEALED
    row written, not committed);
  - the test waits until both requests are blocked on the lock;
  - committed, both are refused 412 `period_locked`, with nothing in the
    ledger and the journal left VALIDATED;
  - rolled back, both post.

  Mutation checks: 3 of 3 caught (the journal post skipping the seal, the
  reversal skipping it, the seal check taking no lock).

  Not covered: a raw SQL write that bypasses the store (A14), and a period
  closed in accounting-period-svc without the seal (tracker XC-14).

- **B30. Shadow Ledger verified against the Blueprint and DQC-03 (tracker
  SL-01, 2026-12-16; A22).**

  Blueprint Phase 3 asks for Equivalence Reports. ZS-SVC-Z-001 DQC-03 says
  what a reconciliation result must carry:
  - the population, currency, period, tolerance and sign convention stated;
  - the canonical serialization pinned for every hash (INV-24);
  - populations that can be reproduced (INV-25);
  - a re-run never overwrites the earlier run (INV-23).

  Confirmed sound, unchanged:
  - the comparison is exact decimal, with an explicit tolerance and its
    boundary inclusive;
  - an account present on one side only is MATCHED only within tolerance
    of zero;
  - several legacy accounts may map to one ZoikoSuite account;
  - a re-run is a new report, and both tables are append-only;
  - only a VALIDATED dataset is compared;
  - PDC-I-23 holds: nothing is written to the ledger;
  - RLS is FORCE and every query filters on `tenant_id`;
  - the event matches its schema.

  Fixed:
  1. **The success rate described one page.** The listing summarised the
     reports it returned. `?limit=1` gave a rate over a single report, and
     periods past the page dropped out of the metric. The store now
     computes it in SQL over every report in scope (entity, and period when
     given), counting the latest report of each period and book once.
     `shadowledger.Summarize` remains the rule it states, and a test holds
     the SQL equal to it.
  2. **The report could not be re-derived.** Only the per-account rows
     were kept. Where legacy accounts were summed, their own amounts were
     lost, and `lines_hash` matched nothing stored. Migration 000043 adds
     `shadow_equivalence_legacy_lines`:
     - the extract as compared (trimmed identifiers, exact canonical
       amounts), one row per legacy account;
     - append-only, FORCE RLS;
     - returned as `legacy_lines` on a single report and on a replay.

     A test recomputes `lines_hash` and `report_hash` from the stored
     report, and re-performs the comparison from the stored extract and
     dataset.
  3. **A relabelled replay returned another report.** The same dataset,
     extract hash, lines and tolerance under another `source_system` or
     `source_extract_ref` were answered 200 with the earlier report, so
     the evidence named the wrong source. Now 409 `shadow_report_conflict`
     (the ID-15 rule: one key, one request).
  4. **Identifiers could make the hashes ambiguous.** The hashes join
     fields with `|`, legacy accounts with `,` and lines with a newline.
     Two different extracts (`X|1`→`1000` and `X`→`1|1000`) had the same
     `lines_hash`. An identifier carrying `|`, `,` or a control character
     is now refused (422 `invalid_legacy_extract`), so every accepted
     extract hashes unambiguously and stored hashes stay valid. An
     `account_code` over 64 characters (the column) is refused the same
     way; it used to fail in the database as a 503.

  The racing of two identical requests was already right (the dataset's
  advisory lock, with the unique index behind it); it is now proven
  deterministically.

  Tests:
  - `internal/store/shadow_ledger_sl01_integration_test.go`;
  - `internal/shadowledger/shadowledger_test.go` (the collision example,
    canonical lines, summary);
  - `internal/handler/shadow_ledger_test.go` (409, refused identifiers,
    the store's summary passed through).

  Mutation checks: 13 of 13 caught.

  Contract changes:
  - the stricter identifier rule (`|`, `,` and control characters refused;
    `account_code` at most 64 characters);
  - the 409;
  - `legacy_lines` in responses;
  - the summary's scope.

  These routes are not in `openapi.yaml`, which documents the kernel
  routes only. The event is unchanged.

  Not covered (recorded, not changed):
  - **The basis is the dataset's.** A ZoikoSuite dataset is ONE fiscal
    period's net movement in the book's functional currency, debit
    positive. The legacy lines must be the same: a legacy closing-balance
    trial balance compares as NOT_EQUIVALENT on every balance-sheet
    account. A closing-balance comparison needs a cumulative dataset, which
    is a later step.
  - **All-books datasets.** A dataset compiled for every book
    (`book_id` empty) sums them. Compared with one book's legacy figures
    it is not like-for-like.
  - **The extract hash is the caller's statement.** GL never sees the file
    and cannot check `source_extract_hash`.
  - **No algorithm version is stored.** The hashes are SHA-256 over the
    serialization in `LinesHash` / `ReportHash`. Changing that
    serialization needs a version column first.
  - **Older reports cannot be re-derived.** A report made before 000043
    has no `legacy_lines`.
  - **TRUNCATE is not blocked.** The row triggers do not stop it, as with
    the other evidence tables.

- **B31. A key conflict on a kernel command is 409 `idempotency_key_conflict`,
  not `state_conflict` (tracker XC-15).** The kernel answered both "this
  Idempotency-Key was used for another request" and "the record is not in a
  state that allows this" with 409 `state_conflict`. financial-close-svc
  reads `state_conflict` on a period seal as a statement about the seal
  (SEAL refused = the seal was reopened; REOPEN refused = not sealed). A key
  conflict read that way would be taken for a seal state it is not.

  The kernel now answers a key conflict with `idempotency_key_conflict`, the
  code the journal and trial-balance routes already use. This applies to
  every kernel command bound to a key (period seals, allocation rules,
  reconciliation tolerances, consolidation). No service matched on the old
  code. `openapi.yaml` states both codes for `POST /v1/period-seals` and
  for the command Idempotency-Key.

  `kernel_seal_idempotency_integration_test.go` now asserts the code on
  every key conflict, and `state_conflict` on SEAL of a reopened period.

- **B32. A migration reconciliation break is published under a contract
  (tracker PC-03i).** ACC-17 lists MigrationReconciliationFailed. The kernel
  already published it as `kernel.migration-batch.break-raised` when
  Reconcile found differences, but the event had no JSON schema, no
  catalogue entry and no `asyncapi.yaml` message. `reconciled` had no
  `asyncapi.yaml` message either. Reconcile built both names at runtime, so
  the asyncapi parity test could not see them raised, and no test reached a
  break, so the per-test schema check never saw the event.

  Now `contracts/events/accounting.kernel.migration-batch.break-raised.schema.json`
  is written by hand (status BREAK, `differences` at least 1,
  `evidence_hash` always empty: a break freezes no evidence). The catalogue
  has the entry (418 extensions). `asyncapi.yaml` has
  `MigrationBatchReconciled` and `MigrationBatchBreakRaised`. Reconcile
  writes both fact names as literals, with no change in behaviour.

  `TestAMigrationBreakIsPublishedUnderItsContract`
  (`kernel_migration_integration_test.go`) drives a break by changing the
  batch's AR control total after posting (a fixture, as the window fixture
  above does). It then checks the following:
  - one break-raised event, in the tenant, with the batch's data;
  - no reconciled event while broken;
  - the batch still POSTED;
  - once the total agrees again, the batch reconciles and publishes
    reconciled with a 64-character hash;
  - every one of the seven migration-batch facts is emitted and matches its
    schema.

  Red first: the schema check failed on the missing file, and the parity
  test failed once the two messages were documented. Mutation checks: 7
  of 7 caught (wrong name, published as reconciled, differences as text, no
  evidence_hash, break not published, a break freezing evidence, names
  hidden from the parity check).

  Found, not changed here (tracker PC-03k): Reconcile takes no
  Idempotency-Key. A retried request that finds a break records a second
  RECONCILIATION_BREAK history row and publishes a second break-raised.

- **B33. From an approved cut-over an unregistered account code can no longer be posted to (tracker PC-13, A9; CTO
  directive ZS-FIN-CTO-003 Q16).** Q16: "Stop new unregistered raw-code configurations immediately; inventory each
  tenant/entity/book's raw CreateJournal callers and historical registered=false entries. Register legitimate codes through
  approved COA process ... activate reject account_not_registered at approved cutover. No bootstrap exception in
  production ... Block unknown, inactive, nonposting, control-account restricted and wrong-book accounts on all posting
  endpoints, imports and jobs ... Cutover only after dry run shows no unmapped eligible configurations; no rewriting
  historic journals."
  1. **Cut-over.** With `GL_REJECT_UNREGISTERED_ACCOUNTS_FROM` (YYYY-MM-DD) set, from that date (UTC) a journal line on
     a code the chart does not register is refused 422 `account_not_registered`, naming the code, at the one choke
     point every posting path uses (`checkAccountRestrictions`: create, copy, recurring generation, the journal controls,
     and the accounting-event posting that creates journals); inactive, control-restricted and the rest keep their own
     refusals. `GET .../posting-eligibility` answers `eligible=false` for an unregistered code from the same date.
     Unset (the default) is off: the cut-over is the owners' to approve, after the dry run below; an unreadable date
     stops the service. Historic journals are never touched.
  2. **Already closed:** mapped postings (the nine services on `/v1/postings/events`) cannot reach an unregistered account
     (mapping creation refuses it, ACC-02); and a journal that is already posted is not rewritten.
  **Not built here (owners' steps before the date is set):** the inventory of raw-code callers and historic
  `registered=false` postings (the observable signal from B19 is the source), registering the legitimate codes through the
  chart's approval process, migrating financial-close's configured literal account codes to mappings, and the dry run. The
  "stop new raw-code configurations immediately" part needs financial-close-svc to validate a configured code against
  this eligibility answer when a schedule or rule is created: not built (tracker PC-13 follow-up). Wrong-book accounts
  are refused by the existing scoped status check.
  **Deploy:** set `GL_REJECT_UNREGISTERED_ACCOUNTS_FROM` at the approved cut-over. **Frontend:** journal create and copy
  can answer 422 `account_not_registered`; show which code.
  Tests: `internal/handler/pc13_unregistered_accounts_test.go` (off, before, at and after the cut-over; one
  unregistered line among registered ones; registered codes unaffected; the eligibility answer), `internal/config/
  config_unregistered_test.go`. Mutation checks: 4 of 4 caught.

- **B34. Linked corrections on the posting-event command (tracker TR-05d1; CTO directive ZS-FIN-CTO-003 Q8, with the
  Q9 line semantics and the Q11 closed-period refusal; migration 000044).** Q8: "GL owner extends POST
  /v1/postings/events with versioned corrects_journal_id, original line allocations, correction_type, correction_reason,
  evidence_ref and immutable event identity. EXACT_REVERSAL only if every original line/dimension/currency is exactly
  reversed and no previous correction; otherwise ADJUSTMENT ... locks residual by original line and currency, validates
  cumulative principal under concurrency. Same event + same hash returns prior result; differing hash conflicts." The
  command is the legacy one (A21 deprecates it); the directive extends it on purpose, so it is extended, not replaced.
  1. **Request.** An optional `correction` object (`corrects_journal_id`, `correction_type` EXACT_REVERSAL or
     ADJUSTMENT, `correction_reason`, `evidence_ref`, all required when present: 400 `invalid_correction`) and, per line,
     `corrects_line_id`, the original line the line reverses (400 `invalid_line` without a correction). A line that
     reverses an original line takes that line's account (Q9: never re-resolved from today's mappings) unless it names a
     `mapping_key`, which books that part elsewhere (the directive's withheld fee: `TREASURY_TRANSFER_RETURN_FEE`); it is
     allocated to the original line either way. A line with neither is refused; a line with only a mapping key reverses
     nothing and is allowed in an ADJUSTMENT only.
  2. **Checks, all before anything is recorded** (so a refused correction leaves no failed execution to block the
     close), then again inside the posting transaction with the original locked `FOR UPDATE`: the original exists for
     the tenant (404), is FINALIZED (409 `correction_original_not_posted`: pending, and REVERSED, journals are not
     corrected), same legal entity and currency (422 `correction_scope_mismatch`), not dated before it (422
     `correction_date_before_original`), each line one positive amount on the side opposite its original line, the
     journal balances, at least one line is allocated (422 `invalid_correction_line`), and the cumulative allocation of
     each original line stays within the line (409 `correction_exceeds_residual`). The type is derived and must match
     what was sent: exact = first correction, every line reversed in full, to its own account, no other lines (422
     `correction_not_exact_reversal` / `correction_is_exact_reversal`). Account restrictions and the close gate (soft
     close override, hard close refused) apply exactly as to an ordinary event; a period sealed in the ledger is refused
     by the seal fence inside the transaction (Q11: "Closed period refuses automated posting"; routing to the
     Controller is the caller's, TR-05d3).
  3. **Posting.** One transaction: the correcting journal is written FINALIZED (type REVERSAL for an exact reversal,
     ADJUSTMENT otherwise; `correction_of_journal_id` the original; book and reporting basis inherited from the
     original; dimensions and counterparty copied from each reversed line, and tax and provenance fields too when it
     stays on the same account), with its `journal_corrections` link and one `journal_correction_allocations` row per
     allocated line, the period fence, the ledger entries and the seal; `journal.posted` for the correcting journal and
     `journal.adjusted` (ZS-EVENT-001 §19's own name) for the original, carrying the allocations. The original is
     never changed and stays FINALIZED. `correction_kind` is left empty: it says why a journal was corrected
     (ERROR_CORRECTION, ...), which the event does not say.
  4. **Idempotency.** The `source_event_id` is the identity. Repeated with the same request (compared in full, as
     recorded) it answers the prior execution; with anything different, 409 `source_event_conflict`. Ordinary events
     keep their behaviour (the prior result, whatever the repeat says). A transaction that fails after the execution
     is recorded is replayed by `POST /v1/postings/{execution_id}/reprocess`, which checks again against the journal
     as it then is.
  5. **The database enforces it** (as the application role, FORCE RLS on both tables): an allocation must join a line
     of the correcting journal to a line of the original, on the opposite side, for that line's whole amount, in the
     original's currency, within what remains of the original line (the original header is locked while it is
     checked, so concurrent corrections serialise); an EXACT_REVERSAL link must be the first (and only) one; links and
     allocations are append-only; and a journal with links cannot be set REVERSED (the whole-journal reversal answers
     409 `journal_has_corrections`). The down migration refuses once a correction is recorded.
  6. `GET /v1/journals/{journal_id}/corrections` (GL_POSTING_VIEW) lists the links with their allocations and, per
     original line, its amount, what is corrected and what remains, all read from one snapshot.
  **Found and fixed here:** `insertJournal` never wrote `correction_of_journal_id`, so the DRAFT journal from
  `RequestCorrection` lost its link to the journal it corrects once stored; it is now written for both paths.
  **Not here (tracker TR-05d2/TR-05d3/TR-05d4):** the paired intercompany correction (Q10); treasury turning a verified
  return (TR-05e) into this event, with `treasury-return:<return_id>` as the source identity, gross/fee/net from the
  evidence (Q9: never inferred), CORRECTION_PENDING when a mapping is missing, and Controller routing for a closed
  period (Q11); and the treasury workload identity (Q12: treasury still forwards the human principal). "Versioned":
  the fields are optional additions to the existing request and response, so no new contract version is cut; a breaking
  change would need one. Interim and reversible: the exact-reversal rule, the 409/422 split, inheriting the
  original's book.
  **Deploy:** migration 000044. **Frontend:** a posted journal can show its corrections and residuals from the new GET;
  the reverse action can answer 409 `journal_has_corrections`.
  Tests: `internal/domain/tr05d_correction_test.go`, `internal/handler/tr05d_correction_test.go`,
  `internal/store/tr05d_correction_integration_test.go` (the directive's 390 + 10 / 400 example end to end, residuals,
  replay and conflict, over-correction, exact reversal, every refusal writing nothing, closed and sealed periods, ten
  concurrent corrections consuming exactly the residual, every database guard and row security as the application role,
  the event payloads against their schemas, the down migration, and the store called directly: replay by source, the
  planner given earlier corrections, the database backstop reported as the refusal). Mutation checks: 39 of 40 caught
  (1 equivalent: a correction after an earlier one can never be a full reversal, so ignoring "no prior correction"
  changes nothing); the snapshot-read mutant is caught by the ten-way race test over repeated runs.
- **B35. treasury-svc posts its return corrections under its own identity, on a workload port (tracker TR-05d4b; CTO
  directive ZS-FIN-CTO-003 Q12; migration 000045; access-control 000081).** Q12: "Use short-lived treasury workload
  credentials, audience/scope limited to treasury posting commands ... GL/IC must verify independently ... persist
  verifier/accountable actor separately from service principal; reject arbitrary event or manual journal access."
  1. **The workload port.** `WORKLOAD_MTLS_ENABLED=true` serves the same router a second time over mutual TLS on
     `WORKLOAD_MTLS_PORT` (default 8449; certificate from mtls-management-svc, renewed in place), to the certificate
     names in `WORKLOAD_CLIENTS` (default `treasury-svc`; any other: 403 `workload_not_registered`). Every request must
     carry the workload's own identity envelope (identity-context, TR-05d4a): verified against identity-context's keys
     for audience `general-ledger-svc` only, bound to the presented certificate (`cnf x5t#S256`), its session checked
     with identity-context and refused when that cannot be done (fail closed: 503 `identity_status_unavailable`), a
     service account's (`workload_identity_required`), issued to the same workload as the certificate
     (`workload_identity_mismatch`), for one tenant (`workload_tenant_required`), and to one of the workload's routes
     (`workload_scope`): treasury-svc gets `GET /v1/journals/{id}`, `GET /v1/postings/by-source` and
     `POST /v1/postings/events`, nothing else. The plaintext listener is unchanged; the port only narrows.
  2. **What treasury may do there**, checked in the handler whatever the route allows: a linked correction only
     (`workload_scope` for an ordinary event or a soft-close override: a closed period is the Controller's, Q11), under
     its own source events (`treasury-return:<return_id>`, else `workload_source`), of a journal an accounting event
     posted (its source event's execution is an EVENT execution that wrote it; a manual journal, even one carrying a
     source id, or an approved manual journal's: `workload_scope`), authorized as `GL_TREASURY_RETURN_CORRECT` on the
     entity. The same action and journal rule apply to its two reads; a person's reads and posting are unchanged
     (`GL_POSTING_EXECUTE`). Evidence and reason stay required as for anyone (B34).
  3. **The accountable actor.** A workload's correction names `correction.accountable_actor_id`, the person who pressed
     "correct" (required; trimmed; at most 255; not the workload principal: 400 `invalid_accountable_actor`).
     `journal_corrections` records it apart from `created_by_principal_id` (the workload's service-account principal),
     with `created_by_workload`; a person's correction records the person as both (a person naming someone else: 400).
     The reprocess of a workload's failed correction keeps the person it named; the person reprocessing is the creator.
     The read and `journal.adjusted` carry both (optional properties, schema 1.0.0 unchanged). The database enforces it:
     an accountable actor on every new correction (one inserted with neither actor nor workload is a person's and names
     its creator, so code deployed before the migration keeps posting during the rollout; NOT VALID: earlier rows, which
     a person posted, are read as their creator), never blank or padded, and a workload's correction names someone other than the workload; append-only
     as before. The down migration refuses while a correction records an accountable person apart from its creator
     (row security lifted around the check, as in 000044, so the table owner sees every row).
  **Interim and reversible:** the route list and source namespace are code (one workload); the journal rule ("an
  accounting event posted it") is GL's reading of "reject manual journal access". **Operator steps** (identity-context
  RUNBOOK §13): enrol `workload:treasury-svc` in the tenant; create the tenant's authorization-svc workload binding for
  that principal with audience `*` (the binding holds one audience and treasury calls two services, each of which pins
  its own) and actions `GL_TREASURY_RETURN_CORRECT` and `INTERCOMPANY_TREASURY_RETURN_CORRECT`; grant the action on the
  paying entities. **Treasury's side:** TR-05d4c (treasury B48: it calls this port per tenant, with no fallback to forwarding). **Not here:** `GET /v1/journals/{id}` still has no authorization
  check for a person (unchanged, noted for the owner).
  **Deploy:** migration 000045 (before the code, which writes the new columns; the old code keeps working on it);
  access-control 000081; the
  identity-envelope module is now a build dependency (Dockerfile copies it). **Frontend:** a correction shows its
  accountable person and, when present, the workload.
  Tests: `internal/workload/workload_test.go` (real mutual TLS: the workload reaches its routes as itself; 15 refusals;
  a certificate from another authority; an ended or uncheckable session), `internal/handler/tr05d4_workload_test.go`
  (the correction as itself, 17 refusals each recording nothing, reads, a person's actor, the reprocess, the routes),
  `internal/store/tr05d4_workload_integration_test.go` (real Postgres as the application role: columns, event against
  its schema, every guard, the down migration's refusal and a down/up over a correction recorded in between).
  Mutation checks (with intercompany B18): 57 of 58 caught; equivalent: removing the original journal's tenant check
  in `authorizeEventPosting`, which the correction's own check (`precheckCorrection`) repeats.
- **B36. treasury-svc posts a settled cross-entity transfer's own journal under its own identity (tracker TR-05b1; CTO
  directive ZS-FIN-CTO-003 Q12; migration 000046; access-control 000083).** Q12: "short-lived treasury workload
  credentials, audience/scope limited to treasury posting commands ... GL/IC must verify independently ... system-
  generated settlement records provider evidence and authorization lineage; reject arbitrary event or manual journal
  access". Until now the workload port (B35) admitted treasury only for return corrections, so a settled transfer's
  journal still needed a person (treasury forwarding their principal) and nothing could post it automatically (TR-05b).
  1. **What the workload may post**, checked in the handler whatever the route allows: an ordinary event only when it
     is exactly the transfer's two lines, a credit to `TREASURY_TRANSFER_SOURCE` and a debit to
     `TREASURY_TRANSFER_TARGET` of the same positive amount (any other key, a third line, a line with both sides, a
     zero amount, unequal amounts: 403 `workload_scope`); never a soft-close override (`workload_scope`; a closed period
     is the Controller's, Q11); under the transfer's id, a canonical lower-case UUID (`workload_source`), the same
     source a person's posting of the transfer uses; with its lineage (below; 400 `invalid_lineage`); authorized as
     `GL_TREASURY_TRANSFER_POST` on the entity. Another workload has no ordinary event (`workload_scope`). Corrections
     keep B35's rules.
  2. **No second journal, no borrowed answer.** An execution already recorded under the transfer's id (a person posted
     it before the switch, or an earlier attempt's answer was lost) is the workload's answer only when it posted the
     same transfer journal: an EVENT execution whose recorded request (000014) is the same entity, currency, keys and
     amount and not a correction. Anything else, including an execution with no recorded request, is 409
     `source_event_conflict` without the other journal's id, so the workload cannot read another source's posting by
     naming its id. A person's replay is unchanged.
  3. **Lineage, no person** (Q12; decision of 2026-12-26: "lineage, no person"). Nobody presses a button for an
     automatic posting, so nobody is named accountable. The request carries `lineage`: `authorizations` (role,
     principal_id; the transfer's maker, approver, authorizer, executor) and `evidence` (kind, ref; the payment attempt,
     each leg's bank evidence), 1 to 16 of each, roles and kinds `^[A-Z][A-Z0-9_]{0,63}$`, values trimmed and at most
     255, none twice. A person's request, or a correction, carrying lineage: 400 `invalid_lineage`. The execution
     records `created_by_workload` (also on a workload's correction's execution) and `lineage`; both are in
     `GET /v1/postings/by-source` and the posting answer. `journal.posted` is unchanged (the lifecycle path's payload
     names the journal only).
  4. **Reads.** A transfer's execution (any source outside `treasury-return:`) is read by the workload under either
     `GL_TREASURY_TRANSFER_POST` or `GL_TREASURY_RETURN_CORRECT` (the return correction reads the journal it corrects;
     an authorization outage on the first is an outage, not a fall-through); a return's own execution only under
     `GL_TREASURY_RETURN_CORRECT`. `GET /v1/journals/{id}` now answers `source_execution_kind` (EVENT when an accounting
     event's execution wrote the journal under its source event; absent for a manual journal, even one carrying a
     source id), which intercompany-accounting-svc reads before letting the workload pair the journal (its B19); an
     execution that cannot be read is 503, as the intercompany-account lookup already is.
  5. **Database.** `posting_executions.created_by_workload` (trimmed, non-blank) and `lineage` (an object with non-empty
     `authorizations` and `evidence` arrays, only with a workload; a missing key is refused, not read as NULL), both
     written once (a trigger refuses any change; the status still moves). The down migration refuses once a workload
     has recorded an execution (row security lifted around the check, as in 000045).
  **Interim and reversible:** the one allowed event shape and the source rule are code (one workload); "same transfer
  journal" compares entity, currency, keys and amount, not the period (a person's earlier posting in another period is
  still that transfer's journal). **Operator steps:** add `GL_TREASURY_TRANSFER_POST` to the tenant's authorization-svc
  workload binding for `workload:treasury-svc` (with B35's actions and intercompany B19's
  `INTERCOMPANY_TREASURY_TRANSFER_PAIR`) and grant it on the paying entities. **Treasury's side:** TR-05b2 (posts and
  pairs a settled transfer as the workload), TR-05b3 (the resumer). **Deploy:** migration 000046 before the code (which
  writes the columns); access-control 000083. **Frontend:** a posting execution shows its workload and lineage; a
  journal can show whether an accounting event posted it.
  Tests: `internal/domain/tr05b1_system_posting_test.go` (the lineage's bounds), `internal/handler/
  tr05b1_workload_transfer_test.go` (the transfer journal as itself with its lineage and replay, a person's earlier
  posting returned, 20 refusals each recording nothing, the grant and outage, another workload, lineage from a person
  or on a correction, 9 conflicting earlier executions, reads under either action, the journal's source execution),
  `internal/store/tr05b1_workload_transfer_integration_test.go` (real Postgres as the application role: the posting,
  replay, a person's posting returned, another tenant, every guard, written once, row security, the down migration's
  refusal also as the table's owner and a down/up over an execution recorded in between). Mutation checks (with
  intercompany B19 and access-control 000083/000084): 100 mutants, 98 caught; the two left are equivalent (a third line, and a zero credit: each is refused by another check in the same loop). The first run left 12: the entity the grant is checked on, a wrong credit key, a duplicate piece of evidence, an empty evidence list, an empty workload name, renaming the workload, FORCE row security after a successful down, and four rules an earlier check in the request path hid (corrects_line_id, a prior correction, a workload with no correction namespace, a workload with no transfer); each now has a test, three of them direct (`internal/handler/tr05b1_workload_internal_test.go`).
