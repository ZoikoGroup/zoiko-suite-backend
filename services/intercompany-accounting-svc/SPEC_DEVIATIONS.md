# Spec deviations — intercompany-accounting-svc (ACC-11)

Governing document: `ZoikoSuite_Accounting_Record_to_Report_Detailed_Service_Specifications.docx`,
§14 "ACC-11 — Intercompany Accounting", plus the authority table in §2 (ACC-11
"owns Intercompany pair/match state. Must never own: Local entity source
accounting"), the invariant "Unmatched intercompany balances remain visible and
are not silently eliminated", the §23 event table, the §24 data model
(IntercompanyPair) and negative tests 21–22 of §27. First survey of this
service against the spec (2026-10-17). The platform completion tracker's "Not
Started" row for ACC-11 is stale and was ignored.

Overall: all five named commands exist (`CreateIntercompanyPair` = `POST
/v1/intercompany/entries`, `AcknowledgeCounterparty`, `MatchIntercompany`,
`DisputeIntercompany`, `ResolveMismatch`), with guarded state transitions,
transactional-outbox events for create/match/mismatch, idempotent create, and
three of the four negative paths (amount differs, counterparty journal missing,
group relationship lost). `GetIntercompanyPair` is built. What is missing is
mostly on the read side (no reciprocal balances, no real unmatched list, no
structured explanation) and in how much of a pair is captured (one amount, one
currency, no source-side verification). Roughly 60% of the named capabilities
are implemented.

**Non-ownership boundary: holds.** The only calls this service makes to other
services are reads: `GET /v1/journals/{id}` on general-ledger-svc
(`internal/ledger/client.go`), `GET /entities/{id}/hierarchies` on
tenant-entity-registry-svc (`internal/entityregistry/client.go`) and `POST
/v1/authorize` on authorization-svc. Its only writes are to its own
`intercompany_entries` table and the `eventing_outbox`. It never creates,
edits or reverses a journal or ledger entry, the same posture
reconciliation-engine-svc holds for DATA-07.

## A. Not implemented / weaker than the spec

- **A1. `GetReciprocalBalances` is not implemented. — Closed (B10).** `GET
  /v1/intercompany/reciprocal-balances?entity_a=&entity_b=&period=` returns
  the period's intercompany positions between the two entities, split by
  `match_status`: each direction's totals by currency (A's source side
  against B, and B's against A) and their net per currency, summed exactly
  (`domain.SumAmounts`, `big.Rat`; migration 000005's `fiscal_period` is
  required) and never combined across currencies. Authorized on **both**
  entities; CLOSED is included — it was a real settled position (B10).
  Consolidation's elimination bound (consolidation-svc A5) can now read this
  instead of fetching every entry and adding them up itself; moving it onto
  this endpoint is that service's change, not this one.
- **A2. `ListUnmatchedIntercompany` does not exist as such; the list endpoint
  that stands in for it was unscoped. — The unscoped-read gap closed
  2026-11-06.** `GET /v1/intercompany/entries` has no status filter, no
  period filter and no pagination. When neither `source_legal_entity_id` nor
  `target_legal_entity_id` is given it used to **skip the authorization check
  entirely** and return every entry in the tenant to any caller with an
  `X-Principal-Id` header — this conflicted with the spec's "Scoped read"
  control and "cross-entity isolation with authorized group scope" (NFR).
  `ListEntries` now refuses (400 `missing_fields`) a request naming neither
  filter, and the authorization check (against whichever side is given) is
  unconditional rather than skipped when both are empty.
  consolidation-svc's own A5 pass already moved it off the unfiltered call
  (one `source_legal_entity_id`-filtered call per child entity), so no
  caller anywhere in the platform depends on the unfiltered form — checked
  across the repository.
  Still open: `status` and period filters, cursor pagination, and the
  group-scope authorization alternative (a group-level action checked on the
  group entity, for a caller that legitimately wants a group-wide view
  without naming one entity) — none of these are needed to close the
  security gap itself, so left for a separate pass.
  - *Manual check:* `internal/handler/a2_list_scope_test.go` —
    `TestListEntries_NoEntityFilter_Refused` (400), `TestListEntries_SourceOnlyFilter_Authorized`
    and `TestListEntries_TargetOnlyFilter_Authorized` (200, each filter alone
    is enough), `TestListEntries_AuthzDenied_Refused` (403 is still reachable,
    the check is not bypassed by supplying a filter the caller fails
    authorization on).
- **A3. `ExplainMismatch` is a free-text string. — Closed (B9).** Migration
  000007 adds `intercompany_match_attempts`: one append-only, tenant-scoped
  row per applied MatchIntercompany attempt, written in the `UpdateMatch`
  transaction. Each row records the rule that failed, expected against
  observed amount and currency per side, the journal ids examined, the
  tolerance applied, the pair's period, who made the attempt and when.
  `GET …/entries/{id}/explanation` serves the rows. `mismatch_reason` is
  still returned, but it is now read from the latest attempt instead of
  being overwritten on the pair, so earlier attempts are kept. The match
  response also names `failed_rule`.
- **A4. A pair carries one amount and one currency, and no period or
  dimensions. — Closed (B7).** Migration 000005 adds
  `counterparty_amount`/`counterparty_currency_code`, `fiscal_period` and
  `dimensions` to the pair. MatchIntercompany now compares the target journal
  to the counterparty side, currency first: a currency difference is recorded
  as a MISMATCH (`currency_mismatch`), and the amounts are never compared.
  General-ledger-svc already returned the journal's `currency_code`; this
  service never decoded it. Amounts are exact decimals end to end (`big.Rat`,
  never `float64`). A1 and A5 stay open; the period and currency columns they
  need are now there.
- **A5. The match compares the whole target journal, not its intercompany
  line, and its tolerance was a hardcoded, unversioned literal. — Both
  closed (B15 line-level resolution; B16 tolerance governance).** `MatchEntry` used to take the
  larger of the journal's total debits and total credits and compare that to
  the entry amount: a journal that also carried non-intercompany lines (tax,
  a third-party leg) would mismatch, and a journal of the right total but the
  wrong accounts would match. general-ledger-svc now carries ACC-01's
  `IsIntercompanyAccount` classification (mirroring `IsControlAccount`'s
  exact shape, including its maker-checker protection) and resolves it per
  line on the same `GetJournal` response this service already called
  (`JournalLine.IsIntercompanyAccount`, `internal/ledger/client.go`).
  `MatchEntry` now sums only the lines the chart designates intercompany
  (`intercompanyLineTotal`, `internal/handler/handler.go`) and compares that
  to the pair's expected amount — the journal's other lines never enter the
  comparison. A journal with no intercompany-designated line is a new
  MISMATCH rule, `NO_INTERCOMPANY_LINES` (migration 000010), checked after
  the four journal-level checks and before the amount comparison it would
  otherwise make meaningless; multiple intercompany-designated lines are
  summed (B15).

  The matching-policy/tolerance version is now a governed, versioned object
  (migration 000011, `intercompany_tolerance_policy_versions`; B16) rather
  than the fixed `0.001` `big.Rat` literal `matchTolerance` used to be. The
  tolerance's VALUE is unchanged — the spec gives no different number and
  none is invented here — only its governance: who may publish a version
  (an authorized principal, `INTERCOMPANY_TOLERANCE_POLICY_PUBLISH`), when
  it takes effect (`effective_from`), and which version a historical match
  attempt was evaluated under (`intercompany_match_attempts.tolerance_version`,
  recorded on every attempt, never revised by a later publish). A tenant
  that has never published a version still resolves to the fixed 0.001 at
  version 0, so this closes no tenant's existing match outcome.
- **A6. The source side was never verified. — Closed (B12).**
  `CreateIntercompanyPair` now fetches the named source journal from
  general-ledger-svc with the same `GetJournal` call `MatchEntry` uses and
  runs the same four checks on it that `MatchEntry` runs on the target: the
  journal exists, its legal entity is the pair's `source_legal_entity_id`,
  its status is `FINALIZED`, and its currency is a valid ISO 4217 code equal
  to the pair's `currency_code`. A journal that fails one is a real
  accounting fact, so the pair is created directly in MISMATCH, in the same
  transaction as its `intercompany_match_attempts` row (A3), recording
  `SOURCE_JOURNAL_MISSING`, `SOURCE_ENTITY_MISMATCH`,
  `SOURCE_JOURNAL_NOT_FINALIZED`, `SOURCE_CURRENCY_UNVERIFIABLE` or
  `SOURCE_CURRENCY_MISMATCH`; migration 000008 widens the rule CHECK for
  them. The answer is 201 with the pair (MISMATCH plus `mismatch_reason`),
  not a 400/422/503 that would make the caller retry an identically wrong
  request. A general-ledger-svc outage is still a 503 and creates nothing.
  The source amount is not compared at create: A6's scope is the four checks
  `MatchEntry` runs before its amount check, and amount verification is A5's,
  where the journal-total approximation lives. A replay for the same
  `source_journal_id` returns the original pair before the ledger is
  consulted, so it neither re-verifies nor adds an attempt.
- **A7. Events: two of the four named events were missing, and one had a
  misleading name. — Closed (B11).** Emitted: `intercompany-entry.created`
  (IntercompanyPairCreated), `intercompany-entry.mismatch-detected`
  (IntercompanyMismatchDetected), `intercompany-entry.matched`
  (IntercompanyMatched) and `intercompany-entry.dispute-resolved`
  (IntercompanyDisputeResolved), plus `intercompany-entry.dispute-raised`
  for the MISMATCH → DISPUTED transition. A successful match no longer
  publishes under `posted`: the envelope's canonical `type` is `matched`,
  and the pre-standard `event_type` remains `intercompany.entry.posted` as
  the legacy name for one release. Acknowledge emits no event: the
  governing spec's ACC-11 "Events produced" row names only PairCreated,
  Matched, MismatchDetected and DisputeResolved (and §23 repeats
  Matched/MismatchDetected), so no acknowledgement event is invented. All
  three new events are enqueued in the same guarded transaction as the
  state change; a failed enqueue rolls the change back.
- **A8. No segregation of duties on resolution. — Resolver ≠ disputer closed
  2026-11-06.** §14: "One entity cannot certify both sides of material
  mismatch without compensating control." Dispute and resolve use different
  actions, but both are authorized on the **target** entity only, and
  nothing stopped the principal who raised a dispute from resolving it.
  `ResolveMismatch` now refuses (403 `self_resolution_forbidden`) a
  principal who is also the pair's own `DisputedByPrincipalID`, applied
  unconditionally rather than building a materiality model the spec never
  defines — the same interpretation financial-close-svc's B1 made for every
  maker-checker gate in that register.
  Still open: nothing requires source-entity involvement in a resolution a
  target-entity user alone can make (the spec's "both sides" reading beyond
  resolver-independence), and there is still no materiality threshold above
  which that stronger reading would apply. Left open — a real design
  decision on what "both sides" requires, not a mechanical fix.
  - *Manual check:* `internal/handler/acc11_lifecycle_test.go` —
    `TestResolveMismatch_SamePrincipalAsDisputer_Refused` (403, and the pair
    does not move), an independent resolver still succeeds.
- **A9. No `Closed` state, and `RESOLVED` records no outcome. — Closed
  (B8).** Migration 000006 adds `CLOSED`, the terminal state of a MATCHED
  pair (`POST …/entries/{id}/close`, with a required reason). It also
  requires `outcome` (`ACCEPTED` / `CORRECTED` / `WRITTEN_OFF`) on
  ResolveMismatch and stores it as `resolution_outcome`. Every state change
  is now recorded in the append-only `intercompany_pair_transitions` table
  (`GET …/entries/{id}/transitions`). consolidation-svc now also eliminates
  CLOSED pairs, not MATCHED only (see B8) — it still does not read
  `resolution_outcome`.
- **A10. No `Idempotency-Key` or `expected_version` on the lifecycle
  commands. — Closed for `Idempotency-Key` (B14).** The wireframe requires
  both on every command. Create was already idempotent by
  `(tenant_id, source_journal_id)` and stays that way. Acknowledge, match,
  dispute and resolve now require `Idempotency-Key` and claim it in
  `command_idempotency` (migration 000009), the same platform table and rule
  financial-control-svc's `BeginExecution` uses and consolidation-svc follows
  for ACC-12/13: a retry under the same key and target replays the original
  result instead of hitting the status guard a second time; the same key for
  a different command or target is a conflict. `expected_version` is not
  added: see B14 for why the status guard already serves that purpose here.
- **A11. Group relationship check is optional and as-of now. — Closed (B13).**
  `MatchIntercompany` now evaluates the relationship at the end of the pair's
  `fiscal_period` when it is a `YYYY-MM` period — the same "as of the end of
  that month" cut-off the control-population contract gives `period_id` — not
  at the time of the match call. A relationship that held through the period
  and has ended since still matches; one that began after the period, or was
  lost inside it, is a MISMATCH regardless of today's hierarchy.
  `domain.FiscalPeriodEnd` computes the instant. A pair with no period, or a
  period that is not `YYYY-MM` (A4/B7 allow a free reference and
  general-ledger-svc stores it verbatim), is still checked as of now, because
  there is no calendar end to invent. The client is wired by `cmd/server` in
  every deployment (the URL has a non-empty default, and a registry that
  cannot be reached is a 503, never a skip); the nil-client branch is
  reachable only from tests and now logs a warning rather than passing
  silently. B13 has the reasoning and tests.

## B. Interpretations and additions (decisions a reviewer may want to reverse)

- **B1. Match outcome writes are guarded on the current status** (changed in
  this pass). `UpdateMatch` used to overwrite unconditionally, so a dispute
  that landed between `MatchEntry`'s read and its write was overwritten with
  MATCHED or MISMATCH. It now updates only from UNMATCHED,
  AWAITING_COUNTERPARTY or MISMATCH (`domain.MatchableStatuses`) and returns
  `ErrInvalidPairTransition` (422) otherwise, the same compare-and-set the
  other three lifecycle methods already used. In the same change, the five
  mismatch branches of `MatchEntry` stopped discarding the store error: they
  used to answer 422 MISMATCH even when the write (and its event) had failed;
  a failed write is now a 503. Covered by a real-Postgres test and two handler
  tests.
- **B2. `UNMATCHED` is the spec's "Open".** Kept under its pre-existing name
  (migration 000003).
- **B3. `MatchIntercompany` may skip `AwaitingCounterparty`.** A pair can be
  matched straight from UNMATCHED; acknowledgement is optional. The spec draws
  the states as a sequence but does not say acknowledgement is mandatory.
- **B4. MISMATCH is re-matchable.** A caller can re-run the match with a
  corrected `target_journal_id` instead of going through dispute.
- **B5. Routes and action names are not the wireframe's.** Routes are REST
  (`/v1/intercompany/entries/...`) rather than `/internal/v1/acc11/...`;
  actions are `INTERCOMPANY_ENTRY_{CREATE,VIEW,MATCH,ACKNOWLEDGE,DISPUTE,RESOLVE}`
  rather than `intercompany.manage/match/resolve`. Same platform convention as
  the other ACC services.
- **B6. Control population.** `GET /v1/control-populations/{population}`
  serves financial-control-svc (not part of ACC-11's named surface).
- **B7. How the pair's two sides, period and dimensions are modelled (A4).**
  - *Which side is which.* `amount`/`currency_code` keep their meaning as the
    originating (source) side. `counterparty_amount`/`counterparty_currency_code`
    are what the target entity is expected to book.
    `counterparty_currency_code` defaults to `currency_code`. In a
    same-currency pair `counterparty_amount` defaults to `amount` and may not
    differ from it, because otherwise a caller could choose what the target
    journal has to match. A cross-currency pair must state
    `counterparty_amount`. There is no FX rate source, so none is derived.
  - *Backfill.* Existing pairs get counterparty = source. That is exactly
    what the old match compared the target journal against, so their
    behaviour does not change.
  - *Period.* `fiscal_period` uses general-ledger-svc's own rule for a period
    reference (1-20 characters, no control characters; no fiscal calendar
    service exists to check it against). It is optional: treasury-svc's
    BNK-09 pairing does not send one yet. It is NULL on every pre-000005 pair.
    The true period is the source journal's, and inventing one from
    `created_at` would misplace pairs at period boundaries. A1 must decide
    how to report NULL-period pairs; it must not drop them silently.
  - *Dimensions.* A flat string map like general-ledger-svc's line
    dimensions, bounded to 32 entries (names 1-64 characters, values up to
    256, no control characters), and stored as a JSONB object (CHECK).
  - *Currency at match time.* A journal whose currency is not a real ISO
    4217 code is recorded as a MISMATCH (`currency_unverifiable`) and never
    matched. That covers general-ledger-svc's `XXX`, which it backfilled onto
    journals that predate its currency column. New pairs must carry
    three-letter uppercase codes. Existing rows are not re-validated.
  - *Decimals and the wire format.* Amounts are `domain.Decimal`, exact
    decimal text built on the `ParseAmount`/`SumAmounts`/`CanonicalAmount`
    pattern from financial-statements-svc. They are bound as text cast to
    NUMERIC and read back as `::text`. A value NUMERIC(18,4) would round
    (more than 4 decimal places) or overflow (more than 14 integer digits) is
    refused with a 400 instead of being stored as a different number. On the
    wire `amount` and `counterparty_amount` stay **JSON numbers**, written
    from the exact digits. consolidation-svc's `clients.IntercompanyEntry`
    and treasury-svc's create request both use number types, so a string
    would break them. Quoted strings are accepted on input, so callers can
    move to strings before the output changes.
  - *Tolerance.* Still the fixed 0.001 (A5), now compared exactly.
- **B8. CLOSED, resolution outcomes and the transition history (A9).**
  - *Which states may close.* MATCHED only, as A9 scopes it. An open,
    mismatched or disputed pair still has an unsettled difference, and
    closing it would take that difference out of view (the invariant
    "Unmatched intercompany balances remain visible"). RESOLVED is left as
    it was: it is already terminal, and whether a resolved pair should also
    close is a decision for the consolidation change below. CLOSED is
    terminal, and nothing (match included) leaves it.
  - *Who may close.* `INTERCOMPANY_ENTRY_CLOSE` is checked on **both** the
    source and the target entity. A terminal close takes the pair out of
    each side's open set, so neither side alone may do it. The other
    commands check one entity (A8 is about who may certify both sides; that
    question is not settled here).
  - ***Follow-up required before closing pairs in production: closed.***
    consolidation-svc's `FetchMatchedIntercompanyEntries` (renamed
    `FetchEliminableIntercompanyEntries`) kept `match_status == "MATCHED"`
    only, so a CLOSED pair would have dropped out of elimination on any
    re-run for an already-consolidated period. It now keeps MATCHED or
    CLOSED (consolidation-svc's own B6), and its `Amount` field moved off
    `float64` onto exact decimal text in the same change (ZS-DATA-001 D06).
    `resolution_outcome` is still not read there — that remains open.
  - *Resolution outcome.* Required on every new resolution, by the handler
    (400 `invalid_outcome`), by the store, and by a CHECK constraint.
    `chk_resolved_has_outcome` is `NOT VALID`, so pairs resolved before
    000006 keep a NULL outcome rather than an invented one. A consumer must
    read NULL as "unknown", never as eliminable. The endpoint's input is
    exact upper-case codes; lower-case is refused rather than normalised.
  - *History.* `intercompany_pair_transitions` follows
    reconciliation-engine-svc's `reconciliation_run_transitions`: identity
    key, `from_state <> to_state`, ENABLE + FORCE RLS on tenant, and an
    UPDATE/DELETE trigger (`reject_immutable_row`) that rejects any rewrite.
    Each row carries the pair's `fiscal_period` at the time, the reason
    (mismatch reason, dispute reason, resolution note or close reason), the
    outcome on RESOLVED, the actor and the correlation id. Every lifecycle
    write now locks the row (`SELECT … FOR UPDATE`), checks the current
    status, updates it (keeping the WHERE-status guard as a second line of
    defence) and inserts the transition in one transaction. A repeated
    MISMATCH is not a state change and adds no row (each attempt is recorded
    by A3's `match_attempts`). The backfill writes one row per existing
    pair, for the state it is in, with actor `migration:000006`; earlier
    transitions were never recorded and are not reconstructed.
  - *UpdateMatch accepts only MATCHED or MISMATCH* as the target status. It
    used to write whatever status it was handed, which would now have been
    a way to reach CLOSED without the close guard.
  - *No event for close.* Dispute and resolve now emit `dispute-raised` and
    `dispute-resolved` (B11); close remains outside the spec's named event
    set.
- **B9. How match attempts are recorded (A3).**
  - *What counts as an attempt.* Every MatchIntercompany call that reaches
    an outcome and is applied, whether MATCHED or MISMATCH. These calls
    record nothing: a call refused because the pair moved on since it was
    read (422 `invalid_transition`), a call rejected before the ledger is
    consulted (400/403/404), and a dependency outage (503). Recording a
    refused attempt would make a stale result the "latest" and change the
    `mismatch_reason` of a pair it never applied to.
  - *Rules.* `COUNTERPARTY_JOURNAL_MISSING`, `TARGET_ENTITY_MISMATCH`,
    `TARGET_JOURNAL_NOT_FINALIZED`, `CURRENCY_UNVERIFIABLE`,
    `CURRENCY_MISMATCH`, `AMOUNT_MISMATCH`, `GROUP_RELATIONSHIP_LOST`
    (CHECK-constrained), in the order the match applies them. The first
    failing rule is the one recorded. The message keeps the sentence format
    `mismatch_reason` always had.
  - *Sides.* Each attempt stores the source and target side as journal id,
    expected amount and currency, and observed amount, currency, legal
    entity, status and fiscal period. The target's observed amount is the
    journal total the match compared (A5's larger-of-debits-and-credits),
    recorded even when an earlier rule failed. The source side's observed
    columns are NULL until the source journal is verified (A6), and they
    already exist for that change. Observed amounts are unconstrained
    `NUMERIC`: they are general-ledger-svc's figures and must not be rounded
    to fit the pair's NUMERIC(18,4). Expected amounts are the pair's own.
  - *Integrity.* Append-only through the same `reject_immutable_row` trigger
    as B8's transitions, FORCE RLS on tenant, and CHECKs that make a
    MISMATCH carry a rule and message and a MATCHED attempt carry neither.
  - *`mismatch_reason`.* Read from the latest attempt's message (NULL when
    the latest attempt matched, or when there has been none). A DISPUTED,
    RESOLVED or CLOSED pair keeps reporting the reason of the attempt that
    put it there. The pair's own `mismatch_reason` column is no longer
    written or read. It keeps its pre-000007 value only so a rollback has
    something to return to: 000007's down migration writes each pair's
    latest message back before dropping the attempts. The column can be
    dropped once no deployed binary reads it.
  - *Backfill.* A pair with a `mismatch_reason` gets one
    `LEGACY_UNSTRUCTURED` attempt carrying that sentence, attributed to
    `migration:000007` and timestamped at the migration. Only the last
    attempt's text ever survived the overwrite, and when it was made is
    unknown. Expected amounts come from the pair (after 000005), and the
    tolerance is the 0.001 the old match applied. A pair that never
    mismatched gets no attempt; none is invented.
  - *Events.* The `mismatch-detected` event payload still carries
    `mismatch_reason`. `failed_rule` is in the HTTP response and the
    explanation, and is not yet added to the event; A7/B11 did not change
    the mismatch event's payload.
- **B10. How reciprocal balances are aggregated (A1).**
  - *What is summed.* Each pair contributes its own (source) side,
    `amount`/`currency_code`, grouped by `(source_legal_entity_id,
    target_legal_entity_id, currency_code, match_status)` and summed in Go
    with `domain.SumAmounts` (`big.Rat`), never in SQL and never through
    float64. "Entity A to entity B" is the pairs whose source is entity_a
    (the originating side); the other direction is the pairs sourced from
    entity_b. Net is A's direction minus B's, per currency.
  - *Currencies are never combined.* A USD total and a GBP total are
    separate entries in every direction and in the net; a currency carried
    by one direction only gets a signed net of its own, and a zero net is
    stated rather than omitted. A cross-currency pair's counterparty side is
    what the target is expected to book (B7), not a second amount in the
    source side's currency: there is no FX rate source to translate it
    with, so it is not folded into any total.
  - *CLOSED counts.* It is the terminal state of a MATCHED pair — a real
    settled position, the same reasoning that keeps it eliminable in
    consolidation-svc (B8).
  - *The period is required and exact.* Only pairs carrying the requested
    `fiscal_period` are aggregated. A pair with a NULL period (pre-000005,
    or a caller that sends none) belongs to no period: it is left out of
    every period's answer rather than attributed to one, the same choice A4
    made when it refused to invent a period.
  - *Refused rather than rounded.* A total that `CanonicalAmount`'s
    12-place rendering would round is refused by `ExactDecimal` instead of
    returned, and an amount NUMERIC(18,4) would round cannot be stored in
    the first place (`ValidatePositiveAmount`, B7) — so the answer is the
    exact sum of the stored amounts or an error, never a different number. A
    sum may exceed one column's NUMERIC(18,4) range (it is not being
    stored); it is still returned in full.
  - *Answer shape.* One entry per `match_status` present, in the spec's own
    state-model order; an empty direction is `[]`, never null, and a pair
    with no positions in the period is an empty `by_match_status`. A store
    error is a 503, never an empty or partial answer.
  - *Route and controls.* `GET /v1/intercompany/reciprocal-balances` (the
    house REST form, B5). The spec's command table marks GetReciprocalBalances
    a QUERY — "Scoped read; correlation + auth context" — so there is no
    Idempotency-Key: the envelope's write rule (INV-08) does not apply to a
    read. The read is checked with `INTERCOMPANY_ENTRY_VIEW` on both
    entities, the same two-entity shape as `ClosePair` (B8).
- **B11. How A7's event set is emitted (A7).**
  - *Matched, not posted.* `UpdateMatch` now enqueues the canonical
    `com.zoikosuite.accounting.intercompany-entry.matched` with
    `LegacyType: intercompany.entry.posted`. While legacy fields are on, the
    envelope still carries the old `event_type`
    (`intercompany.entry.posted`), so a consumer filtering on the old name
    sees the same name; the canonical `type` is the corrected one. This is
    one event, not two: a second copy under the old canonical name would
    duplicate a fact. No in-repo consumer filtered on either name —
    consolidation-svc reads intercompany entries over HTTP, not this topic —
    and the legacy name is kept for one release regardless.
  - *Dispute and resolution.* `DisputeIntercompany` (MISMATCH → DISPUTED)
    enqueues `...dispute-raised`; `ResolveMismatch` (DISPUTED → RESOLVED)
    enqueues `...dispute-resolved`. Their legacy `event_type` values are
    `intercompany.entry.dispute-raised` and
    `intercompany.entry.dispute-resolved`. The payload carries the pair's
    state as committed, plus `dispute_reason` on a dispute and
    `resolution_note` and `resolution_outcome` on a resolution.
    `resolution_outcome` is the same ACCEPTED / CORRECTED / WRITTEN_OFF
    value stored by A9, so a consumer can act on the decision rather than
    merely on the fact that a resolution happened.
  - *No acknowledgement or close event.* `AcknowledgeCounterparty` and
    `ClosePair` emit none. The governing spec's ACC-11 "Events produced" row
    names IntercompanyPairCreated, IntercompanyMatched,
    IntercompanyMismatchDetected and IntercompanyDisputeResolved only; §23
    repeats Matched and MismatchDetected. Adding an acknowledgement fact
    would be inventing an event the spec does not name. Close is outside
    A7's scope and remains without one.
  - *Transaction.* The lifecycle helper loads the pair after its guarded
    UPDATE, under the same row lock and RLS-scoped transaction, and calls the
    same `enqueueEntryEvent` helper every other event in this service uses.
    If building or enqueuing the envelope fails, the transaction rolls back,
    so a committed state change and its event cannot diverge.
- **B12. How the source journal is verified at create (A6).**
  - *One verification path.* `CreateEntry` and `MatchEntry` both call
    `checkJournal`, which makes the same `ledger.Client.GetJournal` request
    and applies the checks in the same order: exists → entity → FINALIZED →
    currency. Currency has two refusals, `…_CURRENCY_UNVERIFIABLE` for a
    code that is not a real ISO 4217 currency (`XXX`, general-ledger-svc's
    value for journals predating its currency column) and
    `…_CURRENCY_MISMATCH` for a different valid one; both precede any amount
    comparison, which is why a 5,000 GBP source journal cannot back a 5,000
    USD pair.
  - *Side-specific rules.* The target's existing rule names are unchanged.
    The source gets its own five so an explanation cannot mistake which side
    failed; the target's `COUNTERPARTY_JOURNAL_MISSING` wording is not
    reused for the source.
  - *Created in MISMATCH, 201.* The create command succeeds in the sense
    that the pair exists; its state says the source journal did not verify.
    The caller is not asked to retry. The create-time attempt records the
    source journal's observed amount, currency, entity, status and period
    (when the journal was fetched) and both sides' expectations; the target
    journal id is NULL until a match names it. It is append-only like every
    other attempt.
  - *Still 503 for an outage.* A failed general-ledger-svc call, or an
    unreadable journal amount, creates nothing and answers 503
    `gl_query_failed`: unlike a wrong journal, a retry can succeed.
  - *No amount check.* A6's scope is the four checks `MatchEntry` runs
    before its amount check, not amount equality. The pair's `amount` is the
    source side the caller states. A5 already records that the match compares
    a journal total, not its intercompany line, so comparing the source
    journal's total here would reject journals A5 knows are approximated.
    Source amount verification belongs with A5.
  - *Events.* The create transaction enqueues `…created` and, because the
    pair is MISMATCH from birth, `…mismatch-detected`; both carry
    `match_status` MISMATCH and the reason. Both roll back with the pair.
  - *Replay.* `GetEntryBySourceJournal` resolves `(tenant_id,
    source_journal_id)` before `GetJournal`, so a retried POST gets 200 and
    the original pair even during a ledger outage, and
    `CreateEntryWithAttempt` writes no attempt when its insert conflicts. A
    concurrent create between the lookup and the insert is the same: the
    loser returns the original row.
  - *Source is checked once, at create.* `MatchIntercompany` still verifies
    the target only. A source journal edited after the pair was created is
    not re-checked by a match; that is outside A6. Match attempts therefore
    still leave the source's observed columns NULL, and the create-time
    attempt is the one carrying them.
  - *Schema.* Migration 000008 widens
    `intercompany_match_attempts_failed_rule_check`. Its down migration
    restores 000007's list as `NOT VALID`: source-rule rows are immutable
    and must survive a rollback, and a pre-A6 binary only writes rules the
    old list allows. Re-applying 000008 validates them again.
- **B13. How the group-relationship check is anchored to the pair's period (A11).**
  - *As-of instant.* `groupRelationshipAsOf` evaluates the check at the last
    nanosecond of the pair's `fiscal_period` month, in UTC
    (`domain.FiscalPeriodEnd`). That is `control-population-contract.md`'s
    `period_id` rule — "as of the end of that month", all records dated
    on/before the last day — applied to a timestamp rather than a date: the
    last instant is inclusive of anything dated on the month's last day, and a
    relationship end-dated anywhere inside the month (including midnight on
    the last day) is closed by then and fails. Both hierarchy lists are still
    fetched unfiltered (open and closed alike), and
    `entityregistry.SharesOpenGroupRelationship` already applies
    `effective_from`/`effective_to` against the supplied instant, so there is
    no second date algorithm here.
  - *Nil or non-calendar period.* A4/B7 made `fiscal_period` optional and a
    free 1-20 character reference; general-ledger-svc stores it verbatim
    (`TestWave4_FiscalPeriodIsNotAssumedToBeYYYYMM` there). Only exact
    `YYYY-MM` has a month end. A pair with no period, or with one such as
    `FY26-P09`, is checked as of now: the pre-A11 behaviour, kept because
    there is no defensible period instant to substitute and refusing the match
    would reject a period this service already accepted. That is the only case
    in which the call time is used.
  - *Optional client.* `cmd/server` is the only production entrypoint and
    always calls `WithEntityRegistry`; `TENANT_REGISTRY_URL` has a non-empty
    default and config's `env` treats empty as unset, so no deployment can
    omit the client. A configured client that cannot be reached fails the
    match with 503 `entity_registry_unavailable`; it never passes. The nil
    branch is reachable only by handler tests that exercise other rules
    without a registry; it now logs a warning instead of skipping silently.
    It was not turned into a fail-closed 503 because it cannot occur in a
    deployment and doing so would only change the test harness; the existing
    `NoEntityRegistryConfigured` test pins that test-only skip.
  - *Evidence.* The match attempt still records the pair's `fiscal_period`
    (A3), so the instant the relationship was evaluated at can be
    reconstructed from the explanation.
  - *Tests.* `domain.FiscalPeriodEnd` covers normal month ends, a leap
    February and non-calendar periods. Handler tests cover a relationship
    that ended after the pair's period and still matches (it failed under the
    old call-time check), one that began after the period and is MISMATCH
    although open today (it passed under the old check), and one that ended
    inside the period and is MISMATCH. The existing intact/lost tests seed no
    period, so they continue to cover the as-of-now fallback.
- **B14. How the lifecycle commands became idempotent (A10).**
  - *Scope.* `AcknowledgeCounterparty`, `MatchIntercompany`, `DisputeIntercompany`
    and `ResolveMismatch` all claim their `Idempotency-Key` in
    `command_idempotency` (tenant, key, command, the pair acted on) inside the
    same transaction as the write, under the row lock `moveLifecycle` already
    takes for the three commands that share it. `UpdateMatch` (the fourth,
    outside `moveLifecycle`) claims its own key the same way, including on the
    refusal path: a key retried against a pair no longer in a matchable status
    replays the original match/mismatch instead of failing a second time, so a
    client that successfully matched a pair and then retried after a lost
    response does not see a spurious 422. A key claimed for one command or
    pair and reused for another is a 409, not a silent cross-command replay.
  - *`expected_version`: not added.* Every one of these four commands already
    guards its write on the pair's current `match_status` (e.g. `UPDATE …
    WHERE match_status = ANY($n)`), checked under the same row lock the
    `Idempotency-Key` claim is made in. There is no field these commands touch
    that can change independent of `match_status` — unlike general-ledger-svc's
    account (B4), where other fields move without a status change and
    `expected_version` catches a stale read, a stale read of one of these four
    commands is already caught by the status guard itself. Adding a version
    column would duplicate that guard, not strengthen it.
  - *Down migration.* `000009`'s down refuses while any claim is recorded —
    same posture as every other `command_idempotency` down this session
    (financial-control-svc 000007, consolidation-svc 000008): dropping it
    would let a retried command re-execute instead of replaying.
  - *Tests.* Real-database coverage for all four commands' claim/replay and
    conflict paths, plus the existing lifecycle tests updated to send a key —
    each logically distinct action in a test uses its own key, since the real
    store treats a repeated key for the same command and pair as a replay, not
    a new attempt.
- **B15. How the target journal's intercompany line(s) are resolved and
  compared (A5).**
  - *Classification lives in general-ledger-svc, not here.* ACC-11's
    "Server-resolved: intercompany accounts" context is ACC-01's chart of
    accounts, so the designation (`IsIntercompanyAccount`) is a
    general-ledger-svc field, added as the exact structural twin of
    `IsControlAccount` (same struct locations, same request/response
    conventions, same maker-checker gate on `AmendAccountVersion`/
    `ReparentAccount` — extended to trigger when `IsIntercompanyAccount` is
    changing or already true, not a parallel mechanism). This service never
    writes or reads the chart of accounts directly; it only reads the
    classification already resolved onto each line of the journal it was
    calling for anyway.
  - *No new general-ledger-svc endpoint.* `GetJournal`
    (`internal/ledger/client.go`'s only call) now resolves and sets
    `is_intercompany_account` on every returned `JournalLine` from the
    current chart of accounts, reusing `GetAccountByCode` — the same call
    `checkAccountRestrictions` already makes for posting — rather than
    adding a second cross-service call this service would have to make per
    line. An account code the chart has never heard of resolves to `false`,
    the same bootstrap posture every other reader of the chart takes for an
    unregistered code.
  - *Comparison basis.* `intercompanyLineTotal` is the direct, line-scoped
    generalisation of the old `journalTotal`: sum the debit amounts of the
    intercompany-designated lines, sum their credit amounts, take the
    larger — restricted to the lines the chart classifies intercompany
    instead of every line in the journal. `journalTotal` itself is kept
    only for A6's create-time source-journal observation, which never
    compares the amount it records (B12) and is out of this change's scope.
  - *Zero intercompany-designated lines.* The target journal can pass all
    four journal-level checks (exists, entity, FINALIZED, currency) and
    still have no line the chart classifies intercompany — it is simply not
    an intercompany entry. There is nothing to compare the pair's amount
    against, so this is `NO_INTERCOMPANY_LINES`, a new MISMATCH rule
    (migration 000010 widens the attempt table's CHECK), checked right
    after the four journal-level checks and before the amount comparison —
    the same "real accounting fact, not a retryable error" posture every
    other MISMATCH rule already has, following `CURRENCY_MISMATCH`'s
    pattern rather than inventing a new kind of refusal.
  - *Multiple intercompany-designated lines are summed.* Not matched
    against only the first. A pair's intercompany position can legitimately
    be split across several lines (e.g. by dimension), and summing is
    exactly what the old whole-journal comparison already did (sum every
    debit, sum every credit, take the larger) — this is that same
    arithmetic restricted to a different set of lines, not a new judgment
    call about which line "is" the position.
  - *Tolerance/matching-policy version.* Was still the fixed `0.001` as of
    this entry's own writing (A5's other named gap) — out of scope for this
    line-level fix. Closed separately, in a later pass: see B16.
  - *Tests.* `internal/handler/intercompany_line_total_test.go` is a
    white-box test (same package as the handler) proving the old and new
    comparison bases genuinely diverge on one journal (a 5,000 intercompany
    line plus an unrelated 50 tax line: old total 5,050, new total 5,000).
    `internal/handler/a5_intercompany_line_match_test.go` proves the same
    divergence end to end through `MatchEntry` — a journal the old
    whole-journal comparison would have mismatched now matches (the tax-line
    case), and a journal the old comparison would have wrongly matched (an
    unrelated line padding the whole-journal total to the pair's amount
    while the actual intercompany line differs) now correctly mismatches —
    plus the zero-line and multiple-line cases. general-ledger-svc's
    `TestGetJournal_ResolvesIntercompanyAccountPerLine` proves the
    per-line resolution itself, and
    `TestPgStore_AmendMarksIntercompanyAccount_RequiresApproval` /
    `TestPgStore_UnmarksIntercompanyAccount_RequiresApproval` /
    `TestPgStore_ReparentIntercompanyAccount_RequiresApproval` prove the
    maker-checker gate on the classification mirrors `IsControlAccount`'s
    own tests exactly (same-principal propose-and-approve refused, a
    different principal succeeds).
- **B16. The tolerance used in `MatchEntry`'s amount comparison is a
  governed, versioned object, not a magic literal (A5's other named gap).**
  Changed in this pass.
  - *Shape mirrors a sibling service's existing versioned-policy pattern,*
    rather than inventing a new one: `intercompany_tolerance_policy_versions`
    (migration 000011) is structured like commercial-account-svc's
    `entitlement_policy_versions` (its migration 000010) — an explicit,
    caller-chosen `policy_version` (not a `SERIAL`, so a replayed publish for
    the same number is a natural conflict rather than a race on an
    auto-assigned one), `effective_from`-dated, immutable once written
    (`reject_immutable_row`, already defined here by migration 000007),
    `reason` + `created_by_principal_id` for governance evidence.
  - *Tenant-scoped, not cross-tenant.* Unlike `entitlement_policy_versions`
    (a single platform-wide table, because commercial-account-svc has a
    seller plane), this table is keyed `(tenant_id, policy_version)`: this
    service has no cross-tenant plane at all — every table here is
    tenant-partitioned (`internal/store/pg_store.go`'s `withRLS`) — so there
    is no single cross-tenant tolerance to govern, only each tenant's own.
  - *Who may publish.* `POST /v1/intercompany/tolerance-policy`
    (`Handler.PublishTolerancePolicy`), authorized via the existing
    `AuthZClient.CheckAllowed` with a new action,
    `INTERCOMPANY_TOLERANCE_POLICY_PUBLISH`. The call is checked with an
    empty `legalEntityID` — a tenant-wide policy is not any one pair's or
    legal entity's concern, the same "no single entity owns it" posture
    `internal/store/pg_store.go`'s `enqueueEntryEvent` already documents for
    this service's inherently two-entity pairs, reused rather than inventing
    a per-entity scope a tenant-wide policy does not have.
  - *Resolution.* `ResolveTolerancePolicy(tenantID, at)` returns the latest
    published version whose `effective_from` is at or before `at`, or
    version `0` and the fixed pre-governance `0.001` when the tenant has
    never published one effective yet — never a stored row, so a tenant that
    has not opted into tolerance governance sees no behavior change.
    `MatchEntry` and the create-time source-journal check
    (`verifySourceJournal`) both call it and record the result on their
    attempt; the amount comparison itself now compares against the resolved
    `*big.Rat`, not the old package-level `matchTolerance` var.
  - *Append-only evidence, not a mutable config value.* Every
    `intercompany_match_attempts` row now also carries `tolerance_version`
    (migration 000011 adds the column, `DEFAULT 0` for every attempt
    recorded before it existed). Publishing a later version never changes an
    earlier attempt's recorded tolerance or tolerance_version — the same
    append-only doctrine the rest of that table already has.
  - *Not a new business value.* The tolerance amount itself is unchanged —
    `0.001` keeps applying as version 0 until a tenant actually publishes a
    version; the spec gives no different number and none is invented here.
  - *Tests.* `internal/store/tolerance_policy_pg_test.go` (real Postgres):
    `TestPgStore_TolerancePolicy_VersionedNotRetroactive` proves the default
    (version 0, `0.001`) with nothing published; that a published version
    takes effect only from its own `effective_from`, never retroactively
    from when it was published; that a recorded attempt's `tolerance_version`
    is unchanged after a later version is published; that republishing the
    same version number is refused (`ErrTolerancePolicyVersionExists`); and
    tenant isolation on the new table.

- **B17. Paired intercompany correction (TR-05d2, CTO directive
  ZS-FIN-CTO-003 Q10).** ACC-11 had no way to correct a posted pair (e.g. a
  treasury transfer the bank returned in whole or in part). Q10: "Create
  immutable correction linked by corrects_entry_id, original pair ID,
  original/correction source journal IDs, entity/book/leg, principal and
  currency ... Correction <= uncorrected principal ... serialize by original
  pair; allow formerly matched/closed entries to be superseded via governed
  correction without changing history. Partial success stays incomplete,
  queues recovery, blocks affected close and never blindly compensates."
  Migration 000012, `internal/{domain,store,handler}/tr05d2_*`.
  - *Shape.* `intercompany_corrections` (one per correction: pair,
    `correction_ref`, principal in each side's currency, reason,
    evidence_ref, who, when) and `intercompany_correction_legs` (one per
    side: entity, original journal, the general-ledger correction journal,
    amount, currency, that side's own evidence_ref). Both append-only
    (`reject_immutable_row`), ENABLE + FORCE RLS, tenant_id on every row. The
    pair itself is never updated: its history and match status stay as they
    were.
  - *Status is derived, never stored.* COMPLETE when both legs are recorded,
    otherwise INCOMPLETE (`missing_legs` says which). Nothing can mark a
    half-booked correction complete.
  - *Principal.* The sum of a pair's corrections never exceeds its `amount`,
    nor the counterparty principal its `counterparty_amount`, whatever the
    match status (MATCHED and CLOSED pairs can be corrected). Checked in the
    store under the pair's row lock and again by a BEFORE INSERT trigger that
    locks the pair first, so concurrent corrections queue (tested with 10 at
    once, and as a non-superuser role under FORCE RLS). A same-currency pair
    corrects the same principal on both sides; a cross-currency pair must
    state both (no FX rate is assumed).
  - *Legs are verified in general-ledger-svc, not trusted.* Recording a leg
    fetches the journal and requires: it exists, belongs to the leg's entity,
    is FINALIZED, is in the leg's currency, is a TR-05d1 linked correction of
    the leg's original journal (`correction_of_journal_id`), and its net
    movement on intercompany-designated lines reverses the original's by
    exactly the leg's principal (the directive's example: Dr cash 390, Dr fee
    10, Cr intercompany receivable 400 is a 400 source leg). Anything else is
    422 and records nothing. The database repeats the entity, original
    journal, amount and currency checks; one GL journal can be one leg only.
  - *The receiver books its own.* The target leg is that entity's own
    correction journal with its own evidence; payer evidence never stands in
    for it. A pair with no target journal yet has nothing booked on the
    receiver's side: its target leg is refused (409 `target_not_booked`) and
    the correction stays INCOMPLETE until the receiver books, the pair is
    matched, and the receiver corrects. Once a target leg is recorded the
    pair's target journal is fixed (trigger), so a re-match cannot move the
    pair away from the journal the leg corrects; once any correction exists
    the pair's amounts, currencies, entities and source journal are fixed.
  - *Idempotency.* Opening is idempotent by `correction_ref` (unique per
    tenant, e.g. `treasury-return:<return_id>`): same content returns the
    recorded correction (200), different content or another pair is 409.
    Recording a leg is idempotent by (correction, leg): the same journal and
    evidence return 200 without calling general-ledger-svc (so a retry
    survives a GL outage), anything else is 409. No Idempotency-Key header:
    the natural keys are the identity, as for create.
  - *Close blocking and recovery.* Each recorded leg is a record of the
    `entry-legs` control population (negative principal, referencing the
    correction journal). When one side is booked and the other is not, the
    missing side gets a PENDING record referencing `correction:<id>`, which no
    GL journal carries: a break that fails FIN-CTRL-014 (source, close
    gating) until booked. FIN-CTRL-015 (target) is not close-gating today;
    whether it should be is the Intercompany owner's / Controller's decision.
    `GET /v1/intercompany/corrections?legal_entity_id=&status=INCOMPLETE` is
    the recovery queue. Nothing is ever compensated automatically.
  - *Reciprocal balances.* Each correction's principal is subtracted from
    its pair's group; the principal of an INCOMPLETE correction is also shown
    in a `CORRECTION_INCOMPLETE` group, so a MATCHED total never includes
    principal a correction has taken out and a half-booked correction stays
    visible.
  - *Authorization (interim, reversible).* New action
    `INTERCOMPANY_ENTRY_CORRECT` (access-control-svc migration 000079, HIGH),
    checked on the source entity to open and on the leg's entity to record a
    leg. Reads need `INTERCOMPANY_ENTRY_VIEW` on either side. Not enforced:
    the same principal may record both legs (treasury automation, TR-05d3,
    will do both); treasury's own workload identity is TR-05d4.
  - *Events.* `intercompany-correction.opened`, `.leg-recorded`,
    `.completed`, in the same transaction (schemas in `contracts/events`).
  - *Not covered.* "book": this service has no book dimension, only legal
    entity. Which period a correction belongs to is general-ledger-svc's
    (TR-05d1 refuses closed periods); here a correction is attributed to its
    pair's period. Treasury does not call these endpoints yet (TR-05d3).
    Known gap, not changed: an entry's own target-leg population record
    carries the source amount and currency.

- **B18. treasury-svc corrects intercompany pairs under its own identity, on a
  workload port (TR-05d4b; CTO directive ZS-FIN-CTO-003 Q12; migration
  000013; access-control-svc 000082).** Q12: "Use short-lived treasury
  workload credentials, audience/scope limited to treasury posting commands
  ... GL/IC must verify independently ... persist verifier/accountable actor
  separately from service principal."
  - *The workload port.* `WORKLOAD_MTLS_ENABLED=true` serves the same router
    a second time over mutual TLS on `WORKLOAD_MTLS_PORT` (default 8449;
    certificate from mtls-management-svc with `MTLS_BOOTSTRAP_TOKEN_PATH`,
    renewed in place) to the certificate names in `WORKLOAD_CLIENTS`
    (default `treasury-svc`; any other: 403 `workload_not_registered`).
    Every request carries the workload's own identity envelope
    (identity-context, TR-05d4a), verified for audience
    `intercompany-accounting-svc` only, bound to the presented certificate,
    its session checked at identity-context and refused when that cannot be
    done (503 `identity_status_unavailable`), a service account's, issued
    to the certificate's workload, for one tenant, and on one of the
    workload's routes: treasury-svc gets `POST
    /v1/intercompany/entries/{id}/corrections` and `POST
    /v1/intercompany/corrections/{id}/legs`, nothing else (`workload_scope`).
    `internal/workload` is the same file as general-ledger-svc's (B35 there).
    The plaintext listener is unchanged.
  - *What treasury may do there.* Open a correction only under its own refs
    (`treasury-return:<return_id>`, else 403 `workload_source`) and record
    legs only of such a correction, authorized as
    `INTERCOMPANY_TREASURY_RETURN_CORRECT` on the same entities as a person
    (source entity to open, the leg's entity to record a leg); a person
    keeps `INTERCOMPANY_ENTRY_CORRECT`. Reason, evidence and the
    general-ledger verification of each leg's journal are unchanged (B17);
    general-ledger-svc lets treasury correct only journals an accounting
    event posted, so a leg can only record such a correction. Not checked
    here: where the pair itself came from (this service records no source
    for a pair); a correction opened on another pair stays INCOMPLETE and
    blocks the close until its legs are booked or a person resolves it.
  - *The accountable actor.* A workload names `accountable_actor_id` on the
    open and on each leg (required, trimmed, at most 255, not the workload
    principal: 400 `invalid_accountable_actor`); it is recorded apart from
    `created_by_principal_id` / `recorded_by_principal_id`, with
    `created_by_workload` / `recorded_by_workload`. A person is their own
    accountable actor (naming someone else: 400). Replays are not
    conflicts when someone else retries the same correction or leg. The
    reads and the three correction events carry both (optional properties,
    schemas 1.0.0 unchanged). The database enforces it: an accountable actor
    on every new row (a row with neither actor nor workload is a person's
    and names its writer, so code deployed before the migration keeps
    working during the rollout; NOT VALID, so earlier rows are read as their
    writer), never blank or padded, a workload's row naming someone else;
    append-only as before. The down migration refuses while a row records an
    accountable person apart from its writer, also as the tables' owner
    (row security lifted around the check).
  - *Interim and reversible.* The route list and ref namespace are code
    (one workload). Operator steps are general-ledger-svc B35's (one
    authorization-svc workload binding per tenant for both services, with
    audience `*`).
  - *Tests.* `internal/workload` (real mutual TLS), `internal/handler/
    tr05d4_workload_test.go` (open and leg as itself, 13 refusals reaching
    neither the store nor general-ledger-svc, a person's actor, the
    routes), `internal/store/tr05d4_workload_pg_test.go` (real Postgres:
    columns, events against their schemas, every guard, the down
    migration's refusal as owner and a down/up over a row recorded in
    between). Mutation checks with general-ledger-svc B35: 57 of 58 caught
    (the one equivalent is GL's).
- **B19. treasury-svc pairs a settled cross-entity transfer's journal under
  its own identity (TR-05b1, CTO directive ZS-FIN-CTO-003 Q12; migration
  000014; access-control 000084).** Until now the workload port (B18)
  admitted treasury only for return corrections, so a settled transfer's
  pair still needed a person (treasury forwarding their principal).
  - *Route.* The workload port also admits `POST /v1/intercompany/entries`
    for treasury-svc (exactly that path).
  - *Entities.* The workload needs `INTERCOMPANY_TREASURY_TRANSFER_PAIR` on
    both the source and the target entity (a person keeps
    `INTERCOMPANY_ENTRY_CREATE` on the source entity).
  - *Journal.* Before a new pair, general-ledger-svc is asked for the source
    journal: it must say an accounting event posted it
    (`source_execution_kind` EVENT, GL B36) under a transfer's id (a
    canonical lower-case UUID), not be a correction, and be the source
    entity's. Otherwise 403 `workload_scope` and nothing is created; a
    missing journal is 403, general-ledger-svc down is 503
    `gl_query_failed`. A person may still pair a manual journal (A6's checks
    apply as before).
  - *Replay.* A pair already recorded for the journal is the workload's
    answer only when it pairs the same entities, amount (5000 = 5000.00) and
    currency; otherwise 409 `source_journal_conflict`, so the workload
    cannot read another pair by naming its journal. A person's replay is
    unchanged.
  - *Writer.* The pair records `created_by_workload` (trimmed, non-blank,
    written once: a trigger refuses any change while the status still
    moves); its first transition and `intercompany.entry.created` name the
    workload's principal as actor, as before. The read carries it. The
    down migration refuses once a workload created a pair (also as the
    table's owner under FORCE row security).
  - *Interim and reversible.* The route and the journal rule are code (one
    workload). Operator steps are general-ledger-svc B36's (add the action
    to the tenant's workload binding; grant it on both entities).
  - *Tests.* `internal/handler/tr05b1_workload_pairing_test.go` (the pair as
    itself and its replay, a person unchanged, 7 journals that are not a
    transfer's plus a missing journal and GL down, each entity's grant and
    an outage, 4 conflicting pairs and the same pair returned),
    `internal/store/tr05b1_workload_pairing_pg_test.go` (real Postgres: the
    column, replay, written once, blank or padded refused, the down
    migration's refusal as owner and a down/up over a pair created in
    between). Mutation checks: with general-ledger-svc B36.
