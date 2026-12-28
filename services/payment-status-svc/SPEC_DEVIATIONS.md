# Spec deviations — payment-status-svc (BNK-07)

Governing document: `ZoikoSuite_Banking_Cash_Treasury_Detailed_Service_Specifications_v1_0.docx`,
§7 "BNK-07 — Payment Status & Confirmation", its statement of purpose
("Resolve and preserve canonical provider/network payment execution state and
finality from authenticated callbacks, polls, bank reports and statement
evidence"), the §2 invariants 15, 17, 18, 19 and 25, the §4 shared contract
(context, concurrency, idempotency, errors, external state, evidence), the §8
Payment Execution State & Accounting Consequence Matrix, negative-path tests
"Forged callback accepted; Out-of-order status regresses settled payment;
Duplicate callback creates duplicate accounting effect; Provider says settled
but statement evidence conflicts and is ignored" of §12, and the §3 authority
row ("BNK-07 | Canonical payment execution/finality status and evidence |
Payment subject mutation, ledger write, business approval").
First survey of this service against the spec (2026-10-22); A1 closure pass
(2026-10-26).

Citation check: every BNK-07 line cited in the review request was compared with
the docx text. The commands, queries, state model, permissions, SoD, events,
failure/degradation semantics, evidence and minimum negative-path lines match
the document exactly; no mismatch was found. The only difference is formatting:
the docx tables are flattened into pipe-delimited text in the extracted copy,
and the section number is not printed on the BNK-07 page itself (§7 is the
"Detailed Service Specifications" section that contains it).

Overall: the profile-driven INT-07 callback path is materially stronger than
the command surface suggests. It verifies a per-tenant vault secret, enforces a
provider profile and replay window, maps provider statuses under a versioned
profile, serialises callbacks on the payment row, writes an append-only receipt
for every authenticated callback, and refuses to regress a governed final
state. All five named queries exist. All nine named commands now exist:
`ConfirmSettlement` and `RecordRejection` are the first-class, evidence-bearing
manual finality commands added in this pass (A1). The remaining material gaps
are that two spec states (`SUBMITTED` and `PENDING_UNKNOWN`) are unreachable or
unrepresentable (A4), `PollPaymentStatus` is caller-attested rather than a
provider poll and emits no event (A2/A3), the legacy webhook is tenant-blind
and weaker than the profile path (A6/A7), callback finality evidence is still
thin (A9), and the older manual commands (`ResolveStatusConflict`,
`RecordReturn`, `CancelPaymentWhereSupported`) still rely on assertion rather
than evidence (A10/A11). `RecordPaymentStatus` idempotency (A5) and A1 are
closed in this pass. Roughly 70% of BNK-07.

## A. Not implemented / weaker than the spec

- **A1. `ConfirmSettlement` and `RecordRejection` were not implemented — closed
  in this pass.** The §7 command line names `RecordPaymentStatus;
  ProcessProviderCallback; PollPaymentStatus; LinkStatementConfirmation;
  ConfirmSettlement; RecordReturn; RecordRejection; CancelPaymentWhereSupported;
  ResolveStatusConflict`. Both missing commands now exist as first-class,
  evidence-bearing paths:

  * `POST /bnk07/payments/{paymentID}/confirm-settlement` and
    `POST /bnk07/payments/{paymentID}/record-rejection`. BNK-07 §7 names the
    commands and their shared contract fields (provider/bank refs, confirmation/
    reject evidence, effective timestamps, finality basis) but does not
    prescribe a per-command JSON schema. The request shape is therefore
    `provider_reference`, `bank_reference`, `reason`, `effective_date` (RFC3339
    or `YYYY-MM-DD`), `evidence_reference` and optional `evidence_hash`
    (SHA-256 hex); at least one provider/bank reference, a reason, an effective
    date and an evidence reference are required. The response is
    `{payment, evidence, replayed}`.
  * Both commands require `Idempotency-Key`. The key is claimed in the same
    transaction as the status change, the append-only
    `payment_finality_evidence` row, the `status_events` row and the
    `PaymentSettled`/`PaymentRejected` outbox event (migration `000008`). A
    retry with the same key and request returns the committed result with
    `Idempotent-Replay: true`; the same key for a different command, payment or
    request is a 409 conflict; a refused command never consumes its key. This
    is the platform command-idempotency pattern, not the natural-key dedup the
    older BNK-07 commands use, because a manual finality decision has no
    provider event reference to dedupe on.
  * Both commands require `PAYMENT_FINALITY_CONFIRM`, the same action
    `PollPaymentStatus` uses for a final status, and enforce creator-different
    SoD in the handler and again in the store: the principal who created the
    payment cannot manually assert its final settlement/rejection. An open
    evidence conflict is refused (409); a payment already in a governed-final
    state is refused (409) unless the request is the exact idempotent replay.
  * `GetFinalityEvidence` now returns the stored manual finality evidence rows
    in addition to the state-level source/version. The four BNK-07 actions are
    now registered in access-control-svc migration
    `000020_register_payment_status_actions` (`PAYMENT_FINALITY_CONFIRM` as
    HIGH risk; the other three STANDARD), closing the pre-existing grantability
    gap that would otherwise make these commands permanently 403 in a real
    environment. Deploy access-control `000020` before enabling the new
    payment-status commands; the action cannot be granted until it exists in the
    registry.
  * Tests: `TestPgStore_ConfirmSettlement_EvidenceAndOutbox`,
    `TestPgStore_ConfirmSettlement_DuplicateSameKeyReplaysWithoutSecondEffect`,
    `TestPgStore_ConfirmSettlement_AlreadyTerminalWithNewKeyRefused`,
    `TestPgStore_ConfirmSettlement_SameKeyDifferentRequestConflict`,
    `TestPgStore_ConfirmSettlement_SameCreatorForbidden`,
    `TestPgStore_ConfirmSettlement_OpenConflictRefused`,
    `TestPgStore_ConfirmSettlement_ConcurrentSameKeyOneEffect`,
    `TestPgStore_RecordRejection_EvidenceAndOutbox`,
    `TestPgStore_RecordRejection_MissingEvidenceDoesNotConsumeKey`,
    `TestPgStore_FinalityEvidence_TenantIsolation`, and the migration down-guard
    test; plus the handler success/duplicate/terminal/missing-evidence/SoD/
    permission tests in `internal/handler/finality_handler_test.go`. The
    access-control integration suite also proves the four actions are
    registered and that 000020's down migration refuses while a bundle names
    one.
  * A4 is not a precursor for A1: both commands accept any non-final state
    (`CanConfirmFinality` is `!IsFinal`), so a future `PENDING_UNKNOWN` would be
    accepted without changing them. A4 remains a separate state-model item
    (below).
- **A2. `PollPaymentStatus` is caller-attested, not a provider poll, and has no
  polling policy.** The handler accepts `reported_status` and an optional
  `mapping_version` in the request body and applies them through the same
  store method as a webhook. There is no outbound provider client, no provider
  status query, no scheduled poll, no backoff, no retry budget, no lag/freshness
  measurement and no authenticated raw response. The §7 purpose names "polls"
  as an authoritative input, and the NFR line promises "near-real-time plus
  eventual statement confirmation" and a "provider-lag/finality-freshness SLI";
  this endpoint provides none of those. It is honest about being manual (the
  package doc and handler comment say so), and it now requires
  `payment.finality.confirm` plus the creator-different rule for SETTLED/
  REJECTED, but a permission gate does not turn an assertion into a poll.
  *Why it was not fixed here:* there is no real bank/PSP integration in this
  repository, and a real poll needs an adapter, provider authentication,
  backoff, durable polling state and a decision on how a stale poll interacts
  with a newer callback.
- **A3. `PollPaymentStatus` changes canonical state without emitting a domain
  event, and `ResolveStatusConflict` emits only the conflict-resolved event.**
  `ApplyCallbackStatus(..., emitEvent=false)` deliberately preserves the old
  poll behavior, so a poll that moves a payment to ACCEPTED/PENDING/SETTLED/
  REJECTED writes only the internal `status_events` row, never the outbox.
  `ResolveStatusConflict` writes `PAYMENT_STATUS_CONFLICT_RESOLVED`
  (`...conflict-resolved`), not the `PaymentSettled`/`PaymentRejected`/
  `PaymentCancelled` event for the final status it sets. Accounting, AP/AR and
  reconciliation consumers that react to the §7 event list therefore do not
  learn about a manual settlement or rejection unless they also poll BNK-07.
  That is weaker than §4 ("Every externally material command links ...") and
  the §7 events line. *Why it was not fixed here:* deciding whether a manual
  path emits one final event, both a conflict-resolved and a final event, or a
  distinct manual-override event is a downstream contract decision; emitting
  from the poll would also change the behavior this service has had since the
  dual-write. The new A1 commands do emit `PaymentSettled`/`PaymentRejected`
  directly through the outbox, so the first-class manual command path is no
  longer silent; the compatibility poll and `ResolveStatusConflict` still are.
- **A4. Two spec states were unreachable or unrepresentable: `SUBMITTED` and
  `PENDING_UNKNOWN` — closed in this pass (2026-10-29).** The §7 state model
  is "Prepared → Submitted → Accepted/Pending → Settled or
  Rejected/Returned/Cancelled; PendingUnknown may occur". Before this pass,
  `StatusSubmitted` existed in the domain, the table CHECK and `CanCancel`,
  but nothing could ever set it: `RecordPaymentStatus` hard-coded `PREPARED`,
  `ValidCallbackStatus` excluded `SUBMITTED`, and there was no BNK-06 event
  consumer. `PENDING_UNKNOWN` did not exist at all.

  *The fix.* A real asynchronous consumer, `internal/paymentinit`, modeled on
  access-control-svc's `internal/hrevents` (this codebase's one other real
  Kafka consumer): a `Reader` interface so tests never need a live broker,
  `Handler.Handle` returning `(outcome string, error)` where a non-nil error
  means retry, and `Run` looping with capped backoff before committing a
  message it could never apply and counting it dropped — never stalling a
  partition forever on one event.

  It consumes payment-initiation-adapter-svc's `PAYMENT_SUBMITTED` (→
  `SUBMITTED`) and `PAYMENT_SUBMISSION_AMBIGUOUS` (→ the new
  `PENDING_UNKNOWN`), both already written through BNK-06's real
  transactional outbox. *A real gap found while building this, not assumed
  away:* neither event's payload carried any field this service could
  correlate against — `attempt_id` and `idempotency_key` are BNK-06's own
  internal ids, not this service's `source_reference` key. Fixed by adding
  `source_reference` to both of BNK-06's event-payload builders
  (`attemptEventData` in `pg_store.go`, `submittedData` in
  `dispatch_store.go`) — an additive, backward-compatible payload field, not
  a redesign.

  `ApplySubmissionEvent` (new store method) looks up the unresolved row by
  `(tenant_id, source_reference)` — the same natural key A5's dedupe uses —
  and is idempotent against every out-of-order/redelivery case: a row already
  at or past the target status (including one real provider evidence already
  moved to `ACCEPTED`/`PENDING`) is a genuine no-op, never a regression.
  `PENDING_UNKNOWN → SUBMITTED` is accepted (BNK-06 resolving its own
  ambiguity by confirming the attempt did reach the provider after all); nothing
  else reaches `SUBMITTED` or `PENDING_UNKNOWN` from `ACCEPTED`/`PENDING`/any
  final state.

  Migration `000009_pending_unknown_state`: adds `PENDING_UNKNOWN` to the
  status CHECK and to `uq_payment_execution_states_unresolved_source_reference`'s
  (007) predicate — a retried `RecordPaymentStatus` for the same
  `source_reference` must still find a `PENDING_UNKNOWN` row, not create a
  second one. Down migration refuses while any row is `PENDING_UNKNOWN`
  (`SET LOCAL row_security = off` first, since `payment_execution_states` is
  FORCE ROW LEVEL SECURITY).

  Decisions made explicitly, not left implicit: `ValidCallbackStatus` does
  NOT accept `PENDING_UNKNOWN` — a real provider callback reports a concrete
  observed status by definition, never an absence of one; only this
  consumer, standing in for BNK-06's own honest "I don't know" admission, can
  set it. `CanCancel` now includes `PENDING_UNKNOWN`: an operator must be
  able to abandon a stuck, ambiguous attempt the same as a `PREPARED` or
  `SUBMITTED` one. `CanConfirmFinality` needed no change — it was already
  written generically as `!IsFinal(s)`.

  Tests: `internal/paymentinit/consumer_test.go` (both event types applying,
  idempotent redelivery, the stale/already-progressed no-op, the
  `PENDING_UNKNOWN → SUBMITTED` recovery path, a not-yet-existing row treated
  as transient/retryable, malformed/ignored events never reaching the store,
  and a `Run`-loop test proving a message that can never be applied is
  eventually committed and dropped rather than retried forever — the one
  failure mode this pattern exists to prevent).
- **A5. `RecordPaymentStatus` was not idempotent — closed in this pass.** Every
  call previously generated a new UUID and inserted a new
  `payment_execution_states` row. A lost `201` followed by a retry therefore
  created a second execution state for the same BNK-06 attempt, each able to
  receive its own callbacks and emit its own `PaymentSettled` — exactly the
  duplicate-accounting effect negative-path #3 is meant to prevent. The
  natural key is now `(tenant_id, source_reference)`, **not**
  `provider_request_id` (which the contract allows to be empty):
  `source_reference` is the same field and concept the BNK-06 idempotent-dedup
  fix uses (`uq_payment_initiation_attempts_unresolved_source_reference`,
  migration `000007_unresolved_source_reference`). Migration
  `000007_unresolved_source_reference` adds
  `uq_payment_execution_states_unresolved_source_reference` on
  `(COALESCE(tenant_id::text, ''), source_reference)` for the not-yet-resolved
  statuses `PREPARED`, `SUBMITTED`, `ACCEPTED` and `PENDING`; an empty
  `source_reference` is excluded. `RecordPaymentStatus` now looks up an
  existing unresolved row before inserting and returns it unchanged on a
  sequential retry, and maps a specific unique-constraint loss under a
  concurrent race back to the winning row — the same pattern
  `PrepareAttempt` uses. A duplicate retry creates no second status event or
  outbox event. Test:
  `TestPgStore_RecordPaymentStatus_ConcurrentSameSourceReference_OneRow`
  (plus the sequential-retry, empty-reference and resolved-reuse tests in the
  same file). See B11 for the key and status-set decision.
- **A6. The legacy webhook is tenant-blind and materially weaker than the
  profile-driven endpoint.** `POST /bnk07/webhooks/provider-callback` is
  registered outside the tenant middleware, so its context has an empty tenant
  and the RLS policy (`tenant_id IS NULL OR tenant_id = app.tenant_id`) lets it
  see only NULL-tenant rows. Rows created through the normal
  `X-Tenant-Id` path are invisible to it; conversely, any tenant's signed
  callback can drive a NULL-tenant row. It verifies one deployment-wide
  `WEBHOOK_SHARED_SECRET` over the raw body and has no per-tenant/per-provider
  secret, no timestamp or replay window, no provider key (the payload has no
  provider field), no certified status map or mapping version, no callback
  receipt, and no sequence/event-time ordering. This pass added open-conflict
  blocking (409) and the existing trigger still blocks governed-final
  regressions, but the endpoint is not equivalent to the profile path. The
  profile endpoint
  `POST /bnk07/webhooks/provider-callback/{provider}/{tenantID}` is the strong
  path: per-tenant vault secret, provider binding, replay window, certified
  status map, receipts, row lock, rank and event-time checks. *Why it was not
  removed here:* it is a compatibility surface, and removing a public route is
  a deployment/contract decision. It is now fail-closed unless a secret is
  explicitly configured (A15).
- **A7. Intermediate out-of-order statuses can regress through the legacy and
  poll paths.** `ApplyCallbackStatus` has no `statusRank` and no
  `last_provider_event_at` check. It relies on the database trigger, which only
  protects SETTLED/REJECTED/CANCELLED/RETURNED. A `PENDING` payment can
  therefore be moved back to `ACCEPTED` by an older callback, or by a poll
  whose body says ACCEPTED; the older `mapping_version` overwrites the newer
  one. The profile callback path has `statusRank`, an event-time comparison and
  a `last_provider_event_at` column, so the two paths do not implement the same
  ordering rule. §7 says "Out-of-order callbacks cannot regress final state"
  and invariant 17 says BNK-07 "handles out-of-order statuses without
  regressing governed finality"; governed finality is guarded, but intermediate
  freshness and the "sequence/order decision" evidence are not. *Why it was
  not fixed here:* the callback path can compare event times, but the poll body
  has no event time, and rejecting a manual correction needs a policy decision
  rather than a silent rank check.
- **A8. `ListUnresolvedPayments` is conflict-only and unpaginated.** The store
  query is `WHERE has_open_conflict = TRUE AND legal_entity_id = $1::uuid
  ORDER BY updated_at ASC`. It returns only evidence conflicts; it excludes
  `PREPARED`, `SUBMITTED`, `ACCEPTED`, `PENDING` and (if it existed)
  `PENDING_UNKNOWN` payments that also need resolution or monitoring. The §7
  query name is broader than "open conflict", and the operational need is
  broader still (stuck in-flight, unknown, stale, unmatched). It also has no
  `limit` or cursor, so a large exception population produces an unbounded
  response. This pass added the entity filter and the partial index
  `idx_payment_execution_states_open_conflict (legal_entity_id, updated_at)
  WHERE has_open_conflict`, so the narrow query is efficient; the definition
  and pagination are still missing. *Why it was not fixed here:* "unresolved"
  is a product/control definition (which statuses, age thresholds, conflict vs
  unknown vs stale) and pagination changes the response shape.
- **A9. Finality evidence is much thinner than the contract — partly improved
  for manual commands, still open for callbacks.** §7 requires
  "Authenticated raw response/reference, mapping/version, sequence/order
  decision, provider/bank refs, finality source, timestamps and conflict
  resolution evidence". `GetFinalityEvidence` now returns the append-only
  manual finality evidence rows added by migration `000008` (provider/bank
  refs, reason, effective timestamp, evidence reference/hash, mapping version,
  finality source, actor and idempotency key) in addition to `payment_id`,
  `status`, `finality_source` and `mapping_version`; `GetProviderReference`
  still returns only `provider_request_id`. The `provider_callback_receipts`
  table does store `body_hash`, `scheme`, `event_time`, `outcome`, `received_at`
  and the provider/event refs, but no read endpoint joins a receipt to the
  payment's finality evidence, and `status_events` has no raw hash or external
  reference column. A conflict's reason is written into `status_events.detail`
  and then cleared from `conflict_reason`; it is not returned as resolution
  evidence either. *Why it was not fixed here:* an evidence view needs schema,
  retention and masking decisions (invariant 2 covers bank identifiers) and a
  contract for which raw response may be retained.
- **A10. The older manual commands still require an assertion, not evidence;
  the new settlement/rejection commands close that part but not the rest.**
  `ConfirmSettlement` and `RecordRejection` now require provider/bank refs,
  evidence, an effective date, a reason, `PAYMENT_FINALITY_CONFIRM` and a
  creator-different principal, so the first-class settlement/rejection path is
  no longer assertion-only. `ResolveStatusConflict` still validates that the
  target is SETTLED/REJECTED/CANCELLED and locks the row, but it accepts a
  free-text `reason` only: no statement or provider evidence reference, no
  second approver, and no check that the chosen final status is supported by
  either side's evidence. `RecordReturn` checks SETTLED, requires a reason and a
  different principal, but does not verify that a return actually happened; a
  caller can move SETTLED to RETURNED on their word.
  `CancelPaymentWhereSupported` moves PREPARED/SUBMITTED to CANCELLED without
  asking the provider whether cancellation is supported or succeeded, and emits
  `PaymentCancelled` regardless. §7 says "manual finality override requires
  exceptional controlled workflow and evidence"; permission separation plus a
  non-creator check is necessary but not sufficient for that sentence. *Why it
  was not fixed here:* it needs evidence/workflow contracts (and, for
  cancellation, a provider capability profile and a cancel-requested state)
  rather than a local patch.
- **A11. Conflicts cannot be recorded or resolved on terminal states because
  the immutability trigger rejects every update.** `LinkStatement` updates
  `has_open_conflict`/`conflict_reason` in place. The trigger rejects any
  update when `OLD.status` is REJECTED, CANCELLED or RETURNED, so late
  statement evidence that disagrees with a rejection or cancellation cannot be
  recorded at all (the store returns a generic 503). For SETTLED the trigger
  allows an update only when `NEW.status` is SETTLED or RETURNED, so a conflict
  can be recorded but `ResolveStatusConflict` can only clear it by choosing
  SETTLED; choosing REJECTED/CANCELLED is correctly blocked as a regression,
  but there is no "keep the current status and close the exception" path.
  §7 requires conflicting evidence to "raise an exception rather than silent
  overwrite" and invariant 19 requires an explicit exception/reconciliation
  path; that path is unavailable for the late-evidence cases above. *Why it
  was not fixed here:* the trigger must distinguish conflict-metadata updates
  from status regressions, which is an immutability-policy change with its own
  security and state-machine tests.
  *Partly closed by B14 (tracker PY-06, migration `000010`):* the trigger now
  lets the conflict flag and reason change on a REJECTED, CANCELLED or
  RETURNED payment while its status, finality source, mapping version and
  provider key stay frozen, and `ResolveStatusConflict` can close such an
  exception keeping the same status (the finality basis is kept, not
  rewritten to MANUAL_OVERRIDE). Still open: resolving it to a *different*
  final status (e.g. REJECTED to SETTLED when the bank shows the money left)
  is refused as a regression, and a RETURNED payment's exception cannot be
  closed at all because `ValidResolutionStatus` does not include RETURNED.
  Both need a governed correction workflow, not a trigger change.
- **A12. Read endpoints had no authorization — closed in this pass.**
  `GetPaymentStatus`, `GetStatusHistory`, `GetFinalityEvidence` and
  `GetProviderReference` previously returned any payment visible under RLS to
  anyone who knew its id; they did not require `X-Principal-Id` or check
  `payment.status.read`. All four now require a principal and authorize
  `PAYMENT_STATUS_READ` against the payment's own legal entity.
  `ListUnresolvedPayments` and `ListCallbackReceipts` now do the same against
  the requested entity, and both validate UUID filters. This required
  forwarding the acting principal from BNK-07's callers: `payment-run-svc` and
  `payable-open-item-svc` were updated, while `payroll-run-svc` and
  `accounts-receivable-svc` already forwarded one. Tests:
  `TestReadEndpointsRequireAPrincipal`,
  `TestReadEndpointsRequirePaymentStatusRead`,
  `TestListUnresolvedPaymentsIsEntityScopedAndAuthorized`,
  `TestListCallbackReceiptsValidatesUUIDFilters` and
  `TestGetStatusForwardsTenantAndPrincipal`.
- **A13. Conflict resolution accepted any status and had a check-then-update
  race — closed in this pass.** `ResolveStatusConflict` now rejects anything
  other than SETTLED/REJECTED/CANCELLED with 400 (`ValidResolutionStatus`),
  returns 409 when there is no open conflict, locks the row with
  `SELECT ... FOR UPDATE`, and updates with `has_open_conflict = TRUE` in the
  same statement. `LinkStatement` also locks the row before comparing statuses,
  so a callback cannot race the comparison. Tests:
  `TestResolveStatusConflictRejectsANonFinalStatus` and the existing
  conflict/SoD tests.
- **A14. A callback could overwrite an open conflict or come from a different
  provider — closed in this pass.** The profile path now returns
  `CONFLICT_BLOCKED`/`PROVIDER_MISMATCH` receipts and HTTP 202, changes
  nothing, and does not consume the event's one-decision slot; the receipt
  uniqueness predicate excludes both outcomes. `provider_key` is bound at
  record time or by the first applied callback, and a later callback from a
  different provider is refused. The legacy webhook and `PollPaymentStatus`
  now return 409 `ErrOpenConflictExists` instead of scanning and returning the
  conflicted state. Migration
  `000006_callback_outcomes_and_unresolved_index` adds the receipt outcomes
  and the unresolved index. Tests:
  `TestCallback_OpenConflictBlocksAndDoesNotDecideTheEvent`,
  `TestCallback_ProviderMismatchIsRefused`,
  `TestLegacyCallbackAndPollCannotDecideAnOpenConflict`,
  `TestProcessProviderCallback_OpenConflictIsRefused` and
  `TestPollPaymentStatus_OpenConflictIsRefused`.
- **A15. The legacy webhook trusted a known default secret — closed in this
  pass.** `WEBHOOK_SHARED_SECRET` no longer has a development default. Empty
  means the legacy receiver fails closed with 503 before reading the body; the
  compose file now passes `${WEBHOOK_SHARED_SECRET:-}`. The profile endpoint is
  unaffected because it fetches a per-tenant secret from the vault. Test:
  `TestProcessProviderCallbackWithoutAConfiguredSecretFailsClosed`.
- **A16. A poll could assert finality with only ingest permission — closed in
  this pass.** A poll reporting SETTLED/REJECTED now requires
  `PAYMENT_FINALITY_CONFIRM` (intermediate ACCEPTED/PENDING stays on
  `PAYMENT_STATUS_INGEST`), and the creator cannot assert a final status on
  their own payment. Test:
  `TestPollPaymentStatus_UsesFinalityPermissionForFinalStatus` plus the
  existing SoD tests.
- **A17. Index-defeating casts and an unindexed unresolved query — closed in
  this pass.** `ListReceipts` now compares UUID columns with `$n::uuid`
  instead of casting the column to text; `ApplyProviderCallback` parses the
  provider reference as a UUID before comparing `payment_id`; and
  `ListUnresolved` has the partial index above. No N+1 was found in the list
  or history paths: `ListUnresolved`, `ListEvents` and `ListReceipts` are each
  one query, and the profile callback path is one vault secret fetch followed
  by one store transaction, not a per-payment external call. `GetStatusHistory`
  is also a single indexed query, but it has no limit/cursor either; a payment
  with a long conflict/replay history returns every row.

## B. Interpretations and additions (decisions a reviewer may want to reverse)

- **B1. `RecordPaymentStatus` is a projection/ingest endpoint, not the BNK-06
  submission command.** BNK-06 owns the durable attempt and the external call;
  BNK-07 owns canonical execution/finality state. The endpoint creates a
  `PREPARED` row and lets callbacks or polls move it. That is why
  `RecordPaymentStatus` does not perform an external side effect (and why its
  missing idempotency, A5, is still serious but not the same failure as a
  duplicated bank call). The unreachable `SUBMITTED` transition in A4 is the
  other side of this boundary: a BNK-06 `PaymentSubmitted` projection would
  normally set it.
- **B2. The INT-07 profile callback is the supported production path; the
  legacy shared-secret webhook is a compatibility path.** All examples and
  receipts in this register refer to the profile endpoint unless the legacy
  route is named explicitly. Operationally, the legacy route should stay
  unconfigured (A15) and be removed once no caller depends on it.
- **B3. `CONFLICT_BLOCKED` and `PROVIDER_MISMATCH` are deliberately "not
  decided" and return 202.** A provider that gets a non-2xx retries; retrying a
  blocked event must be able to apply once the conflict is resolved or the
  correct provider calls. Treating these as 4xx and consuming the event would
  lose the provider's evidence or force a manual replay. The receipt unique
  index therefore excludes both outcomes (A14). A reviewer could prefer 409
  with a retry contract instead; 202 was chosen to match the provider-facing
  retry semantics already used for unknown/ambiguous payments.
- **B4. A conflict may only be resolved to a governed final status.**
  `ValidResolutionStatus` accepts SETTLED/REJECTED/CANCELLED. RETURNED is
  excluded because it has its own command and its own SETTLED precondition;
  intermediate statuses are excluded because "resolving" an exception to
  PENDING would leave the exception open in substance. This is a deliberate
  narrowing of the request contract, not a spec permission.
- **B5. `ListUnresolvedPayments` requires `legal_entity_id`.** An unscoped list
  would cross entities and, for a principal entitled in several, leak rows they
  are not entitled to see. The entity scope plus `PAYMENT_STATUS_READ` is the
  authorization boundary; A8 records that the result set is still too narrow
  (conflicts only) and unpaginated.
- **B6. Tenant scoping is optional, and NULL-tenant rows are globally
  visible.** `TenantContext` only sets a tenant when `X-Tenant-Id` is present;
  `RecordPaymentStatus` can therefore insert a NULL-tenant row, and the RLS
  policies on `payment_execution_states` and `status_events` explicitly allow
  `tenant_id IS NULL` for every tenant. This is a compatibility choice that
  makes the legacy webhook work (A6), but it is also a cross-tenant visibility
  risk: a caller that omits `X-Tenant-Id` creates a row every tenant can read,
  so entity-level authorization becomes the only remaining boundary for that
  row. The directional fix is to require a tenant on the
  authenticated routes and reserve NULL-tenant rows for a migration window;
  that is a security-policy change, so it is recorded rather than silently
  changed here.
- **B7. `provider_key` is optional at record time and bound by the first
  applied profile callback.** BNK-06 callers are not forced to know the
  provider key, and a payment created before the provider is known can still
  be updated. Once bound, a callback from a different provider is refused;
  before binding, there is nothing to compare. The legacy webhook cannot bind
  or enforce a provider key because its payload has no provider field (A6).
- **B8. Reads fetch the payment before authorizing it.** The authorization
  check is scoped to the payment's legal entity, so the row must be read first.
  A caller therefore gets 404 for an unknown id and 403 for an existing id it
  cannot read. That existence signal is limited to ids already visible under
  RLS and matches the shape BNK-06's read endpoints use.
- **B9. `LinkStatementConfirmation` trusts the caller's statement status and
  reference.** It does not fetch the BNK-03 statement or BNK-05 reconciliation
  result; it compares the supplied `reported_status` with the current canonical
  status and raises a conflict on disagreement. That is enough to enforce the
  negative path ("provider says settled but statement evidence conflicts and is
  ignored"), but it is not independent evidence. A10 records the related
  evidence gap for manual resolution.
  B14 adds the independent path: banking-connector-svc's confirmed
  statement transactions are matched to payments automatically, so
  `LinkStatementConfirmation` is no longer the only way statement evidence
  reaches this service.
- **B10. Verification.** `go build ./...`, `go vet ./...` (including
  `go vet -tags=integration ./...`) and `go test ./...` pass. The full
  integration suite (`go test -tags=integration -count=1
  -timeout=900s ./...`) was run against a fresh, disposable embedded Postgres
  16 instance with a pid-derived runtime path; no shared dev database was used.
  The access-control-svc integration store suite was run the same way and
  passes, including the 000020 registration and down-guard test. A1 coverage:
  command success/evidence/outbox, duplicate replay with no second effect,
  terminal-state refusal with a new key, key/request conflict, creator-different
  SoD, open-conflict refusal, concurrent same-key one-effect, rejection evidence
  and missing-evidence key preservation, tenant isolation of the new evidence,
  and all three 000008 down guards (evidence, idempotency claim, manual-finality
  state). Previous coverage still passes: read authorization and UUID-filter
  validation (handler), legacy/poll conflict blocking (handler and store),
  profile conflict/provider blocking and non-decision (store), entity-scoped
  unresolved listing (store), invalid resolution status (handler/store),
  empty-secret fail-closed (handler), poll finality permission/SoD (handler),
  and concurrent/sequential `source_reference` idempotency (store). The
  existing forged-callback, duplicate, out-of-order, statement-conflict, return
  and cancellation tests still pass. `payment-run-svc` and
  `payable-open-item-svc` were updated for the principal-forwarding contract;
  their tests pass with the same change.
- **B11. `RecordPaymentStatus` deduplicates on `(tenant_id, source_reference)`
  only while the execution state is unresolved.** The key is BNK-06's
  `source_reference`, not `provider_request_id`: the latter is optional and
  may be empty, so it cannot identify a retry. The index covers `PREPARED`,
  `SUBMITTED`, `ACCEPTED` and `PENDING` — this service's pre-terminal states,
  i.e. the complement of `domain.finalStates`. SETTLED, REJECTED, CANCELLED
  and RETURNED are resolved, so the index deliberately releases the reference
  for a genuine later instruction, mirroring BNK-06's
  `uq_payment_initiation_attempts_unresolved_source_reference` (migration
  `000007`). The pre-insert lookup uses the same tenant/status predicate as the
  index; the index, not the lookup, is the concurrency guarantee. NULL tenant
  ids are coalesced to the empty string so legacy tenant-less rows still
  collide with each other, and an empty `source_reference` is excluded from
  both the lookup and the index. A reviewer could prefer deduplicating after a
  resolution too, but that would make an exhausted source_reference
  permanently unusable, which is why BNK-06's precedent scopes it to
  unresolved attempts.
- **B12. Manual finality commands use header idempotency and a service-owned
  finality basis.** BNK-07 §7 names `ConfirmSettlement`/`RecordRejection` and
  requires provider/bank references, evidence, effective timestamps and a
  finality basis, but it does not define a per-command JSON schema. The chosen
  request fields are the minimum that records that evidence. The
  `Idempotency-Key` is a header rather than a body field so it is handled
  uniformly by middleware and cannot be confused with payment data; it is
  scoped per tenant, and the stored request hash covers command, payment and
  every evidence field. A replay returns the current state plus the stored
  evidence, not a cached HTTP body. The finality source and mapping version are
  service-owned constants, not caller input, so a caller cannot label a manual
  command as a provider callback or statement link. Creator-different SoD is
  enforced in addition to `PAYMENT_FINALITY_CONFIRM`; the spec does not name a
  separate second-approver record, so none is invented here. If a later
  interpretation requires maker-checker, the right change is an approval
  record/state in front of this command, not weakening the existing checks.
  The provider/bank references are recorded as evidence but are not
  independently verified against BNK-06/BNK-03 in this pass (A10).
- **B13. Read-only settlement-alias lookup for BNK-05 (D4.1/D4.2).**
  `POST /bnk07/settlement-aliases/lookup` (`{legal_entity_id, reference}`)
  returns the SETTLED, conflict-free payments whose `CONFIRM_SETTLEMENT`
  evidence carries the reference as its bank or provider reference, with the
  payment's `source_reference` (the instruction reference), evidence id, hash
  and mapping version. It is a POST because the reference is a body value that
  should not sit in a URL or access log; it changes nothing. It authorizes
  `PAYMENT_STATUS_READ` on the requested legal entity and filters by tenant
  explicitly as well as by RLS. Rejection evidence, unsettled payments and
  conflicted payments never resolve, and zero or several matches are both
  valid answers (the caller, bank-reconciliation-svc, fails closed on anything
  but exactly one). It is a lookup, not an authority: nothing here lets a
  caller settle, link or change a payment.
- **B14. Statement evidence settles, confirms or contradicts a payment
  automatically (tracker PY-06).** BNK-07's purpose names "statement
  evidence", §7 asks for "near-real-time plus eventual statement
  confirmation", and "conflicting provider/statement evidence raises exception
  rather than silent overwrite". Until now nothing called
  `LinkStatementConfirmation` (B9). Three pieces, one per service:
  1. *payment-initiation-adapter-svc* (its B13) puts the payment subject
     (`attempt_id`, `amount` as exact text, `currency`, `payer_account_ref`,
     `end_to_end_id`, plus `provider_ref` where known) on its submitted,
     ambiguous, rejected and quarantined events. This service's BNK-06
     consumer keeps it in `payment_attempt_subjects`, keyed by attempt, so the
     order the event and `RecordPaymentStatus` arrive in does not matter. A
     rejection only records the subject (outcome `subject_only`); it changes
     no status, as before. An event without a complete subject (an adapter
     build before B13) still moves the status and is simply not
     statement-checkable.
  2. *banking-connector-svc* announces
     `com.zoikosuite.banking.canonical-transaction.confirmed` once a
     transaction is both NORMALIZED and on an ACCEPTED statement.
  3. A new consumer here (`internal/statementevidence`, group
     `STATEMENT_EVENT_GROUP_ID`, topics `STATEMENT_EVENT_TOPICS`, default
     `zoiko.banking.connector.events`) matches each money-out line whose
     reference is *exactly* an attempt's end-to-end id or provider reference,
     within the line's tenant and legal entity, and decides
     (`domain.DecideStatementMatch`, in this order): an open exception on the
     payment holds the evidence (HELD); a second line for a payment a line
     already settled or confirmed is a possible duplicate debit (CONFLICT);
     any difference in paying account, currency or exact amount is a CONFLICT
     even on a SETTLED payment; otherwise SETTLED is CONFIRMED, a payment not
     yet final is SETTLED, and REJECTED/CANCELLED/RETURNED is a CONFLICT (the
     bank shows the money left). A reference naming several attempts or
     payments is AMBIGUOUS; an attempt with no payment recorded is UNLINKED;
     an unknown reference writes nothing (most lines are not our payments).
  A settlement writes status SETTLED with finality source `STATEMENT`, a
  `CONFIRM_SETTLEMENT` finality-evidence row (bank reference = the line's
  reference, evidence reference `bank-statement-line:<id>`, a SHA-256 of the
  line's facts), a status event and `PaymentSettled`, so B13's alias lookup
  finds it. A conflict sets the open exception and emits
  `com.zoikosuite.banking.payment-execution-state.statement-conflict-raised`
  — deliberately *not* `conflict-raised`: bank-reconciliation-svc consumes
  that one and resolves its `statement_line_id` against its own lines, which
  banking-connector-svc's line ids are not, so every such event would be
  retried and quarantined there. Every decided line is kept in the
  append-only `statement_payment_matches`, unique per (tenant, line), so a
  redelivery, a re-normalization or two concurrent deliveries decide a line
  once. A store outage is retried until it clears (statement evidence is
  never dropped and the offset is committed only after); an invalid line is
  logged and skipped. Amounts are compared as exact decimals and stored
  unscaled, never rounded.
  *Known limits.* (a) The reference a real bank echoes on the statement is
  unproven until a real provider is connected (tracker PY-05); with no echo
  every line is NO_MATCH, which is safe. (b) `payer_account_ref` (BNK-06) and
  `bank_account_id` (BNK-03) are assumed to name the same account; if they do
  not, every match is a CONFLICT (fails loud, never settles wrongly), and a
  legacy connection with no bank account id always conflicts. (c) AMBIGUOUS
  and UNLINKED lines are recorded but not re-evaluated when the missing
  payment arrives later; an operator works them from the table. (d) A11's
  remaining half: a terminal payment's statement conflict can only be closed
  keeping its status.
- **B15. A statement-proven settlement keeps the line's booking date, the
  bank's value date and the line (tracker TR-05c2; CTO directives
  ZS-FIN-CTO-002 T8, ZS-FIN-CTO-003 Q18; migration `000011`).** T8:
  "authenticate actual debit/credit settlement evidence and value/effective
  dates" per leg; Q18: the BNK-07 status receipt date "is not the accounting
  or bank value date ... do not fabricate date". `UpdatedAt` is when this
  service learned of the status, so a consumer posting on a settlement had no
  bank date at all. Banking's `canonical-transaction.confirmed` now carries
  the bank's value date (banking-connector B17, schema 1.1.0) when the bank
  gave one.
  1. *Stored once.* `payment_execution_states` gains
     `settlement_booking_date` (the line's posted date, as a UTC calendar
     date), `settlement_value_date` (the bank's, NULL when the bank gave
     none; never filled from the booking date) and
     `settlement_evidence_reference` (`bank-statement-line:<id>`, the same
     text as the finality evidence). They are set by the line that SETTLES a
     payment (B14) or CONFIRMS one already settled by a provider or by hand,
     and never change: a trigger refuses any rewrite (`ZK002`) and a CHECK
     keeps them together (the value date may stay unknown), non-blank, and
     only on a SETTLED or RETURNED payment. A later return keeps them. The
     finality source is not rewritten by a confirmation (B14).
     `statement_payment_matches.value_date` keeps every decided line's value
     date beside its `transaction_date`.
  2. *Events.* The payment state JSON carries `SettlementBookingDate`,
     `SettlementValueDate` and `SettlementEvidenceReference` (each **absent**,
     never null, when unknown), so `settled`, `returned` and
     `conflict-resolved` carry them (schemas 1.1.0, additive). A settlement a
     line merely confirms was announced before it had dates, so the
     confirmation emits a new event,
     `com.zoikosuite.banking.payment-execution-state.settlement-evidenced`
     (legacy `PAYMENT_SETTLEMENT_EVIDENCED`), once per payment, with the whole
     state (status SETTLED). A statement settlement says it once, on
     `settled`. Treasury's payment-status consumer reads every
     `payment-execution-state.*` event by its state: until TR-05c3 it treats
     this one as a repeated SETTLED (`already-completed` on a completed
     transfer), so it is safe to deploy first.
  3. *Malformed input.* A `value_date` that is not a calendar date written
     `YYYY-MM-DD` breaks Banking's contract: the line is logged and skipped as
     malformed (never guessed at, never stored), like any other invalid line.
  4. *Evidence hash.* A dated line's facts include `value_date=<date>`; an
     undated line hashes exactly as before, so every earlier finality-evidence
     hash still verifies.
  *Not here, recorded:* a provider-reported settlement has no bank dates
  until a statement line confirms it (an authenticated provider value date is
  PY-05's); a payment settled before `000011` has none and is not backfilled
  (one settled by a provider or by hand gets them if a confirming line arrives
  later). **Rollback:**
  `000011` down is refused while any payment carries settlement evidence or
  any match a value date (bank evidence treasury posts on); with none it drops
  the trigger, CHECK and columns. **Deploy:** run `000011`; no configuration.
  **Frontend:** show the settlement's booking and value dates and the
  statement line on the payment, "not given by the bank" for an absent value
  date. Tests: `internal/store/tr05c2_settlement_dates_test.go` (dated and
  undated settlement: state, `settled` payload, match value date, evidence
  hash, redelivery; manual settlement then a confirming line: dates once, the
  new event once, a second line a conflict with nothing changed; return keeps
  them; the trigger and CHECK with a control; `000011` down refused twice,
  then down/up/up inside a rolled-back transaction), the consumer and domain
  tests; every emitted event validated against its schema (contract test).
  The store suite now also removes its embedded-Postgres runtime directory.
  Mutation checks: 27 mutants over the date parser, the consumer, the
  state read, the settle and confirm writes, the match row, the evidence hash,
  the CHECK, the trigger and `000011` down; all caught (the last, dropping
  `row_security = off` from the down, only after a test ran it as a migrator
  that cannot bypass row security).

- **B16. Every refusal is an RFC 9457 problem document; CALLBACK_REPLAYED and
  FINAL_STATE_CONFLICT are returned (tracker TR-18b2d; Banking spec
  ZS-SVC-E-001 §4; ZS-API-001 §12).** §4: "Stable problem types include ...
  CALLBACK_REPLAYED, FINAL_STATE_CONFLICT ..."; BNK-07: "Authenticate,
  replay-protect, deduplicate and correlate", "duplicate callback is
  idempotent; conflicting provider/statement evidence raises exception rather
  than silent overwrite". Every refusal was `{"error": <message>}` as
  `application/json`, with no machine code.
  1. *The document.* Every refusal (the handlers, the provider-callback
     endpoints, unknown routes and wrong methods) is
     `application/problem+json` with §12's members (`type`, `title`,
     `status`, `detail`, `instance`, `code`, `request_id`, `correlation_id`,
     `retryable`), written by `internal/problem` on the shared
     `identity-envelope/apicontract`, as treasury (B52), bank-reconciliation
     (B68), banking-connector (B18) and the payment adapter (B19) do.
     `apicontract.RequestID` runs before chi's, so the response's
     `X-Request-Id` and `request_id` are one id; `CaptureRequest` is at the
     top of the router (not inside the tenant group), because the provider
     webhooks sit outside it. `code` is a stable lower_snake code and the
     legacy `error` member carries it; the sentence is `detail`. About 60
     call sites name their code (`payment_not_found`, `store_unavailable`,
     `segregation_of_duties`, `idempotency_key_required`/`_conflict`,
     `invalid_finality_request`, `signature_invalid`, `invalid_resolution`,
     `no_open_conflict`, ...); the rest are validation sentences under
     `invalid_request`. 503s are `retryable: true`.
  2. *The §4 types (interim, reversible: a later mapping changes only
     `type`).* CALLBACK_REPLAYED: `outside_replay_window`, a provider callback
     correctly signed but outside its replay window (401, never applied). A
     duplicate inside the window is not a refusal: it stays 200
     `"outcome":"duplicate"`, because BNK-07 makes a duplicate idempotent.
     FINAL_STATE_CONFLICT: `final_state_conflict`, a command that contradicts
     a governed final state (return or cancel of a SETTLED / REJECTED /
     CANCELLED / RETURNED payment, the detail naming the state; a finality
     decision on a final payment), and `open_status_conflict`, any command
     refused while a provider/statement conflict is open (the "raises
     exception rather than silent overwrite" case). A step the lifecycle does
     not allow from a status that is not final (return of an ACCEPTED
     payment, cancel of a PENDING one), and a write the store's
     compare-and-set refuses after the handler's check passed (a lost race),
     are `invalid_transition`, with no §4 type.
  3. *Provider callbacks (INT-07).* The profile-driven endpoint's refusals
     keep the processor's reason as the code (`signature_invalid`,
     `outside_replay_window`, `unknown_provider`, `malformed_callback`,
     `status_not_mapped`, `body_too_large`, `secret_unavailable` and
     `store_unavailable` with `Retry-After: 30`); its decided and
     not-decided outcomes (200 / 202) are unchanged JSON. The processor's own
     result is unchanged.
  4. *Callers.* No caller parses these bodies: accounts-receivable,
     payment-run, payroll, payable-open-item and bank-reconciliation read the
     status code only, and the console only reads. Nothing changes for them.
  **Found, not fixed (needs the service owner):** `middleware.TenantContext`
  does not refuse a request without `X-Tenant-Id`, so `RecordPaymentStatus`
  stores a payment with a NULL tenant (`nullableTenant`) and the
  transaction's `app.tenant_id` is empty, as in the payment adapter (B19).
  Behind the gateway the header is always set; a direct call is not.
  Refusing it (401 `missing_tenant_scope`) needs the callers checked first.
  **Deploy:** nothing to migrate. **Rollback:** revert. **Docker:** the
  Dockerfile copies `identity-envelope/` and `_contract/` and the
  dockerignore admits them; pgx 5.9.2 to 5.10.0 through identity-envelope.
  Tests: `internal/problem/problem_test.go` (every member, §4 type and title,
  retryable outages, no request, unknown routes and methods, `CodeAndDetail`
  edge cases, the exact mapping, every coded call site lower_snake, the
  callback processor's reasons included),
  `internal/handler/tr18b2d_problem_test.go` (return/cancel on a final state
  with nothing changed, four non-final refusals, two lost races, finality on
  a final payment, an open conflict on confirm / reject / poll / the legacy
  webhook, `no_open_conflict`, the other codes, a sentence as detail, a
  replayed callback (stale and future) never reaching the store, a duplicate
  answered 200, the other callback refusals, a retryable secret outage with
  `Retry-After`, request and correlation ids end to end),
  `internal/handler/tr18b2d_internal_test.go` (writeError's code-versus-
  sentence split; every status through the final-state choice). Mutation
  checks: 29 mutants over the §4 mapping, the problem writer, the code
  split, the final-state choice and each call site using it, the finality
  and open-conflict sites, the legacy webhook and the callback endpoint; 29
  caught (one first-run survivor closed: a 400 callback refusal untested;
  one anchor rewritten).
