# Spec deviations — payment-initiation-adapter-svc (BNK-06)

Governing document: `ZoikoSuite_Banking_Cash_Treasury_Detailed_Service_Specifications_v1_0.docx`,
§7 "BNK-06 — Payment Initiation Adapter", its statement of purpose
("Transmit an already approved payment instruction to a bank/PSP through a
durable, idempotent external attempt while preserving exact authorization
subject and provider evidence"), the §2 invariants 13–16, the §4 shared
contract (context, concurrency, idempotency, errors, evidence), the §10
provider-adapter rules, negative tests 21–25 of §12, and the §3 authority row
("BNK-06 | Durable approved payment submission attempt and provider receipt |
Business payment approval, external finality, duplicate retry inference").
First survey of this service against the spec (2026-10-22).

Citation check: every BNK-06/BNK-07 line cited in the review request was
compared with the docx text. The commands, queries, state model, permissions,
SoD, events, failure semantics, evidence and negative-path lines match the
document exactly; no mismatch was found. The only difference is formatting:
the docx tables are flattened into pipe-delimited text in the extracted copy,
and the section number is not printed on the BNK-06 page itself (§7 is the
"Detailed Service Specifications" section that contains it).

Overall: the command surface is complete. `InitiatePayment` is split into a
durable `PrepareAttempt` followed by `SubmitAttempt` (B1), and
`RetrySamePaymentAttempt`, `CancelBeforeSubmission`,
`ResolveAmbiguousSubmission` and `QuarantinePaymentAttempt` all exist, and all
five queries now exist (`ListPaymentAttempts` closed A1). The attempt row
is committed before any provider call, is immutable in its protected fields,
reuses one idempotency key for every retry, and a timeout becomes
`PENDING_UNKNOWN`, never `REJECTED`. The authorized subject is now bound to
the request's payer/payee/amount/currency/date (A2 closed, B14). The
remaining material gap is that the stored evidence is far thinner than the
contract (A4). Roughly 80% of
BNK-06.

The INT-07 provider engine (`PROVIDER_ADAPTERS_ENABLED=true`) is materially
stronger than the legacy stub path: it pins the certified profile, rail and
connector, makes the attempt `SUBMITTING` by compare-and-set before the call,
sweeps a stale in-flight attempt to `PENDING_UNKNOWN`, reconciles a
`PENDING_UNKNOWN` attempt before any resend, and records hash-only transport
evidence. With the engine disabled — the default — every attempt uses the
legacy path described in A3.

A later pass closed A6.

## A. Not implemented / weaker than the spec

- **A1. `ListPaymentAttempts` is not implemented. — Closed (migration
  000008).** `GET /bnk06/attempts?legal_entity_id=...` requires
  `legal_entity_id` (there is no tenant-wide list) and `PAYMENT_ATTEMPT_READ`
  in that entity, exactly like every other BNK-06 read. `status` is an
  optional filter; `after`/`limit` are a keyset cursor over
  `(created_at, attempt_id)` DESC (not offset pagination — proven stable
  under a concurrent insert between pages, see
  `TestPgStore_ListPaymentAttempts_KeysetPaginationIsStableUnderConcurrentInsert`),
  backed by a new composite index
  (`idx_payment_initiation_attempts_entity_list`).

  The sensitive-field decision: the list row
  (`domain.PaymentAttemptSummary`) deliberately excludes
  `payer_account_ref`, `payee_ref`, `authorization_fingerprint`,
  `idempotency_key`, `payment_reference` and the free-text resolution
  notes. `GetPaymentAttempt` already returns all of them raw to the same
  `PAYMENT_ATTEMPT_READ`-holding principal for one attempt at a time; this
  list endpoint is still narrower because bulk-enumerating those fields
  across every attempt for an entity is a materially larger exposure than a
  caller choosing to read them one id at a time, which is exactly
  invariant 2's "raw values never appear in list APIs" concern. This is a
  judgment call, recorded here rather than silently decided, and a reviewer
  who wants list parity with `GetPaymentAttempt` can widen
  `PaymentAttemptSummary` without any schema change.
- **A11. `FindAttempt`, `FindByIdempotencyKey` and `ListEvents` had no
  explicit tenant predicate — closed in this pass, found while testing A1.**
  All three relied on row-level security alone
  (`WHERE attempt_id = $1`/`WHERE idempotency_key = $1`, no `tenant_id`
  anywhere in the query). RLS in this service is `FORCE`d, but `FORCE` does
  not apply to a connection that owns the table — a superuser bypasses RLS
  unconditionally, and this project's own dev/test environments (including
  this service's own embedded-Postgres integration harness) connect as
  exactly that. A real test proved the leak directly: two attempts with the
  same `legal_entity_id` in different tenants, queried from one tenant's
  context, returned both. All three queries now add an explicit
  `(tenant_id IS NULL OR tenant_id::text = NULLIF($N, ''))` predicate —
  mirroring `tenant_isolation`'s own NULL-tenant legacy carve-out (migration
  000003) rather than silently narrowing it — so isolation holds even when
  RLS does not. `FindByIdempotencyKey`'s cross-tenant-duplicate detection
  (B4) is unchanged: it still depends on this lookup not seeing another
  tenant's row, which is now enforced twice instead of once. Covered by
  `TestPgStore_FindAttempt_FindByIdempotencyKey_ListEvents_ScopeByTenant`.
- **A2. The authorized subject is not bound to the attempt's protected
  fields. — Closed (tracker PY-01, B14).** Every attempt must now name its
  authorization source; each source's live record returns the approved
  subject, and any difference from the request is refused 422 before the
  row is inserted. One live attempt per authorized subject is enforced by a
  unique index. The original finding is kept below for the record.

  *Original finding:* this was the largest gap. `PrepareAttempt` re-fetches the upstream
  authorization and compares only the opaque `ProposalFingerprint` string
  (`clients/authorization.go`, `clients/treasury.go`). It never recomputes a
  fingerprint over the request, and it never compares the request's
  `payer_account_ref`, `payee_ref`, `amount`, `currency` or `execution_date`
  with the upstream authorization's own fields. A caller holding any live
  APPROVED/CONSUMED authorization fingerprint can therefore prepare an
  attempt for the same legal entity with a different payee or amount; the
  fingerprint still matches. `treasury.VerifyPayerAccount` checks that the
  payer account is ACTIVE and ownership-verified in the tenant, but not that
  it is the account named by the authorization, nor that it belongs to
  `legal_entity_id`.

  The database trigger only makes those fields immutable **after** the
  `PREPARED` row exists; it cannot detect that the first value was never the
  authorized one. That leaves invariant 13 ("BNK-06 accepts only an exact,
  still-valid authorized payment instruction; it cannot mutate
  payer/payee/amount/currency/date/purpose"), invariant 14 ("A durable
  payment-attempt record and idempotency identity exist before the external
  network side effect") and §12 test 21 ("Payment subject changed after
  authorization") only partly covered. The §4 concurrency rule is explicit:
  "Approval/finality/certification commands bind a protected-field
  fingerprint." *Why it was not fixed here:* the fingerprint algorithms and
  the authoritative field sets live in payment-authorization-svc,
  treasury-svc and payroll-run-svc. The fix is to have each verifier return
  the protected subject (or a canonical subject hash) and to compare it with
  the request before insert; that is a cross-service contract change, not a
  local patch. Until then, `PrepareAttempt` should not be treated as proof
  that the stored subject is the approved one.
- **A3. The legacy (default) send path has no durable in-flight state and no
  reconcile-before-resend. — Durable in-flight state closed 2026-12-11 (B12); reconcile-before-resend still needs a provider query (PY-04/PY-05).** `SubmitAttempt`/`RetrySameAttempt` read the
  attempt, check `PREPARED`/`PENDING_UNKNOWN`, and call
  `provideradapter.Client.Submit`; only after the call returns does
  `MarkSubmitted`/`MarkPendingUnknown`/`MarkRejected` write the outcome. Two
  concurrent submits can both read `PREPARED` and both reach the provider.
  A process crash after the provider accepted the payment but before
  `MarkSubmitted` leaves the row `PREPARED`, with no evidence that a call was
  in flight; the next caller may send again. A retry from `PENDING_UNKNOWN`
  resends immediately, without first asking the provider what it already has.
  The unique idempotency key is passed to the provider, so a correct provider
  can suppress the duplicate, but the service itself provides no fail-safe
  duplicate protection and no durable "the request is leaving" fact. That is
  weaker than invariant 14, the §10 failure rule ("Provider outage degrades
  safely to pending/queued/blocked mode depending side-effect risk; never
  duplicate irreversible payments"), §12 tests 23 ("External network call
  occurs before durable attempt commit") and 24 ("Provider timeout creates a
  new payment instead of resolving original"), and the NFR line "durable
  attempt before network call; strict idempotency; high availability with
  fail-safe duplicate protection."

  The INT-07 engine path does this correctly (`BeginSend` compare-and-set to
  `SUBMITTING`, detached outcome recording, `reconcile` before resend,
  stale-in-flight sweeper). The gap is that the engine is off by default and
  the legacy `provideradapter.Client` boundary is the documented place to
  plug in a real bank/PSP. *Why it was not fixed here:* making the legacy
  path safe means either routing every attempt through the engine (which
  needs a provider profile, connector and vault for every deployment) or
  adding the same `SUBMITTING` CAS, detached-write and query-first retry to
  the legacy store methods. The latter is a real state-machine change with
  its own crash tests; it should not be bolted on as part of a survey.
- **A4. Evidence is thinner than the contract.** The §7 evidence line
  requires "Authorization subject hash, attempt ID/idempotency key, request
  message/version/hash, transport/security evidence, provider ID, raw
  response reference and timestamps", and §4 says every externally material
  command links "request subject, approval/authorization fingerprint,
  attempt/result evidence, source hash/reference, actor/workload, versions
  and timestamps". `GetAttemptEvidence` returns only the authorization
  fingerprint, the idempotency key and the internal `attempt_events` list.
  `GetProviderReceipt` returns only `provider_request_id` and
  `provider_response_ref`. The legacy row stores no request message, message
  family/version, request hash, transport/security evidence or raw response
  (only the opaque ref). The engine path adds the pinned provider context
  columns on the attempt and hash-only `provider_transport_log` rows with
  timestamps, but those are not part of `GetAttemptEvidence`, and
  `GetProviderReceipt` still does not read them. Adding a normalized evidence
  view is a contract design decision
  (which hashes, which message version, how much raw response may be
  retained under ZS-SEC-001), so it is documented rather than improvised.
- **A5. `ResolveAmbiguousSubmission` can assert an outcome without provider
  evidence, and emits no domain event.** The command accepts
  `resolved_status` (`SUBMITTED` or `REJECTED_BEFORE_SUBMISSION`) plus a free
  text note, and writes it directly. There is no requirement to attach the
  result of `QueryProvider`/BNK-07 evidence, no verifier that the provider
  actually has the payment, and no second actor. The §7 evidence line and
  §12 tests 24–25 expect the original attempt to be resolved from
  authoritative evidence, not from an operator's assertion; the §7 event list
  also expects `PaymentSubmitted`/`PaymentSubmissionRejected` when the
  outcome becomes known. Today the store writes only the internal
  `PAYMENT_SUBMISSION_AMBIGUITY_RESOLVED` event, not an outbox event, so
  downstream consumers never learn that the ambiguous attempt was resolved.
  The engine's `QueryProvider` endpoint gives an operator real evidence, but
  the resolve endpoint does not require it. *Not fixed here:* requiring an
  evidence reference and choosing which domain event to emit changes the
  command's request contract and downstream event flow; it needs a policy
  decision (and, for a manual finality assertion, the BNK-07 exceptional
  workflow).
  *Update 2026-12-18 (tracker PY-03, B16):* the evidence reference, the
  recorded resolver, the creator/resolver separation and the outcome event are
  now built. Still open: a second approver (a two-step resolution), which is a
  policy decision, and a check of the evidence against the provider itself.
  *Update 2026-12-19 (CTO directive ZS-FIN-CTO-002 P1, B17):* the second
  approver is built: one person proposes, a second confirms or declines.
  Still open: checking the evidence against the provider (PY-04/PY-05).
- **A6. Money is `float64` in the API and the legacy path can persist a
  rounded amount.** — Closed (B11). `PrepareAttemptRequest.Amount` and
  `PaymentInitiationAttempt.Amount` were `float64`; the column is
  `NUMERIC(18,2)` with `CHECK (amount > 0)`. The provider-bound path called
  `exactAmount`, which checked the float's printed form for more than two
  decimal places after the JSON number had already been decoded into a
  float. The legacy path only checked `Amount > 0`, so `10.005` was sent to
  the adapter as a float and stored as `10.01`: the stored amount and the
  sent amount differed. That is a change to the payment subject (invariant
  13) and a C0 money-precision defect (ZS-DATA-001 D06). Both fields are now
  `domain.Decimal`, decimal text backed by `big.Rat`, the pattern
  intercompany-accounting-svc uses. It is read from a JSON number or a
  quoted string and is never held in a float. `PrepareAttempt` refuses with
  400, on both paths, an amount that is not positive, has more than two
  decimal places or more than 16 integer digits, and the store refuses the
  same before the insert. A valid amount is then held in the column's own
  form (`10.50`). The row is written from that text and read back as
  `amount::text`; the provider check, the legacy adapter's `SubmitRequest`
  and the engine's pinned payload hash all use the same digits.
  `exactAmount` is removed. On the wire `Amount` is still a JSON number, so
  no caller needed changing. payment-run-svc, payroll-run-svc, treasury-svc
  and accounts-receivable-svc all send a `float64`, and a test sends that
  exact shape and checks it is stored and sent unchanged.
  *Still open:* those callers still hold the amount as a `float64` before
  they send it, so a value they have already rounded arrives rounded. This
  service now refuses what it cannot hold, but cannot recover digits a
  caller lost.
- **A7. A replay re-runs all external verification before returning the
  original attempt.** `PrepareAttempt` performs the authorization
  fingerprint check, the treasury payer-account lookup and the provider
  profile check **before** `store.PrepareAttempt`, which is where a duplicate
  idempotency key is detected and the existing row is returned. A legitimate
  retry of an already-created attempt therefore repeats those calls, and if
  treasury-svc, payment-authorization-svc or payroll-run-svc is down, the
  retry returns 503 instead of the stable original result. §4 requires
  "Duplicate calls return the original stable attempt/result rather than
  create a second effect." The lookup itself is indexed
  (`uq_payment_initiation_attempts_idempotency_key`), so the cost is the
  external calls, not the query. *Not fixed here:* an early short-circuit
  must authorize the caller against the existing attempt's legal entity and
  decide what to do when the body differs from the original; doing that
  correctly is a behavior change worth its own review.
- **A8. Read endpoints had no authorization — closed in this pass.**
  `GetPaymentAttempt`, `GetProviderReceipt`, `GetSubmissionState` and
  `GetAttemptEvidence` previously returned any attempt visible under RLS to
  anyone who knew its id; they did not require `X-Principal-Id` or check
  `payment.attempt.read`. All four now go through `fetchReadableAttempt`,
  which requires a principal and authorizes `PAYMENT_ATTEMPT_READ` against
  the attempt's own legal entity before returning data. Handler test
  `TestReadEndpoints_RequirePrincipalAndReadPermission` proves 401 without a
  principal and 403 when the action is denied for all four routes.
- **A9. The source-reference invariant was racy — closed in this pass.**
  `PrepareAttempt` checked for an existing `PREPARED/SUBMITTING/
  PENDING_UNKNOWN/SUBMITTED` row with the same `source_reference` and then
  inserted, but the check and insert were not atomic: two concurrent callers
  with different idempotency keys could both pass the check and create two
  live payments for one instruction. Migration
  `000007_unresolved_source_reference` adds the partial unique index
  `uq_payment_initiation_attempts_unresolved_source_reference` on
  `(COALESCE(tenant_id::text, ''), source_reference)` for exactly those
  statuses (and `source_reference <> ''`); the losing insert is mapped back
  to the winner and returns the existing attempt with the same 200 answer a
  sequential retry gets. Integration test
  `TestPgStore_PrepareAttempt_ConcurrentSameSourceReference_OneWins` runs
  eight concurrent prepares and proves one winner and seven duplicate
  answers, all the same attempt id; the empty-reference case is covered by
  `TestPgStore_PrepareAttempt_EmptySourceReference_NeverDeduped`.
- **A10. The legacy path emitted no outbox events — closed in this pass.**
  Only the INT-07 `FinishSend` wrote the outbox; `MarkSubmitted`,
  `MarkPendingUnknown`, `MarkRejected` and `QuarantineAttempt` wrote just the
  internal `attempt_events` row. A submission through the default path was
  therefore invisible to every downstream consumer, despite the §7 event
  list. Each of those four commands now enqueues the corresponding
  `PaymentSubmitted` / `PaymentSubmissionAmbiguous` /
  `PaymentSubmissionRejected` / `PaymentAttemptQuarantined` event in the
  same transaction as the state change, carrying the caller's
  `X-Correlation-ID`. Integration test
  `TestPgStore_LegacyStub_OutcomeEventsWithCorrelation` proves one event per
  outcome and the correlation id in the payload.

## B. Interpretations and additions (decisions a reviewer may want to reverse)

- **B1. `InitiatePayment` is two REST calls, not one.** `POST
  /bnk06/attempts/` (`PrepareAttempt`) creates the durable `PREPARED` row;
  `POST /bnk06/attempts/{id}/submit` (`SubmitAttempt`) performs the provider
  call. This is the only way to satisfy "durable attempt before network
  call" without a distributed transaction, and the domain comment says so.
  A caller that wants one logical command calls both; a retry of the first
  returns the same row. Routes are REST under `/bnk06/...`, and action names
  are SCREAMING_SNAKE_CASE (`PAYMENT_INITIATE`, `PAYMENT_ATTEMPT_READ`,
  `PAYMENT_ATTEMPT_RESOLVE`, `PAYMENT_CANCEL_PRESUBMIT`), following the
  platform convention rather than the spec's lower-case dotted names.
- **B2. The implemented state set is a superset of the spec's.** The spec's
  BNK-06 line is "Prepared → Submitted / PendingUnknown /
  RejectedBeforeSubmission / Cancelled". The code adds `SUBMITTING` (the
  INT-07 durable in-flight state, never terminal, swept to `PENDING_UNKNOWN`
  if stale) and `QUARANTINED` (the state produced by the spec's own
  `QuarantinePaymentAttempt` command and `PaymentAttemptQuarantined` event).
  Both are justified by the same contract; neither is an extra operator
  choice.
- **B3. Quarantine uses `PAYMENT_ATTEMPT_RESOLVE`.** The spec's permission
  line has no separate quarantine permission, and quarantine is an
  operator-exception action like ambiguous resolution. Read, initiate, retry
  and cancel map to the four named permissions; retry reuses
  `PAYMENT_INITIATE` because it is another send.
- **B4. Idempotency keys are unique platform-wide, not per tenant.** The
  original index is `UNIQUE (idempotency_key)`. A caller in tenant B that
  presents a key already used in tenant A cannot see A's row under RLS, so
  the duplicate was previously reported as a 503. It is now a 409 ("already
  in use in another tenant"): the alternative — returning the other
  tenant's attempt — would leak it, and silently creating a second row
  would defeat the key. The trade-off is that the 409 reveals that some
  other tenant used the key. A per-tenant unique index would remove both the
  leak and the collision, but changes the existing identity guarantee and
  needs a migration decision.
- **B5. `source_reference` deduplication is tenant-scoped and status-scoped
  (changed in this pass).** The partial index uses
  `COALESCE(tenant_id::text, '')` so legacy NULL-tenant rows still collide
  with each other, and the indexed statuses are exactly `PREPARED`,
  `SUBMITTING`, `PENDING_UNKNOWN`, `SUBMITTED`. `REJECTED_BEFORE_SUBMISSION`,
  `CANCELLED` and `QUARANTINED` are deliberately outside it: once an attempt
  is resolved that way, a genuinely new instruction may reuse the source
  reference. An empty `source_reference` is never deduplicated (nothing to
  compare), which is why the index has `source_reference <> ''`.
- **B6. Events use canonical `com.zoikosuite.banking.*` types with the
  spec's names as the legacy event type.** Each event is written to
  `eventing_outbox` in the state-change transaction, with the attempt as
  aggregate, the tenant and legal entity in the envelope, the actor, the
  caller's correlation id and a payload containing the attempt id, status,
  idempotency key and currency (plus provider ref or reason where relevant).
  The five spec events exist. `CancelBeforeSubmission` and
  `ResolveAmbiguousSubmission` still write only internal `attempt_events`
  because the spec's BNK-06 event list has no `PaymentCancelled` or
  ambiguity-resolved event; A5 argues that resolution should nevertheless
  produce `PaymentSubmitted`/`PaymentSubmissionRejected`, which is a
  downstream contract decision. *Update 2026-12-18 (B16):* resolution now
  does produce them; `CancelBeforeSubmission` is unchanged.
- **B7. Read authorization requires `X-Principal-Id` and fails closed.**
  The service already required a principal for every write. Reads now do the
  same: missing header is 401, authorization-service denial is 403, and an
  authorization-service outage is 503. The attempt is fetched before the
  authorization check because the check is scoped to the attempt's legal
  entity; a caller therefore gets 404 for an unknown id and 403 for an
  existing id it cannot read. That existence signal is limited to ids
  already visible under RLS and is the same shape the write endpoints
  already had.
- **B8. Payer-account verification adds a hard treasury-svc dependency.**
  `PayerAccountVerified=false` is rejected 400 before any external call.
  When it is true, `PrepareAttempt` re-fetches the account from treasury-svc
  and requires `account_status == ACTIVE` and
  `is_ownership_verified == true` in the same tenant; a non-200, transport
  error or decode failure is 503, never "assume good". Since PY-01 the
  account must also be owned by the request's `legal_entity_id` (422
  otherwise).
- **B9. The INT-07 engine is an optional, stronger path.** With
  `PROVIDER_ADAPTERS_ENABLED=true`, `PrepareAttempt` can bind a provider
  key, rail and connector; the engine refuses uncertified/mismatched
  profiles, pins the profile version and payload hash, uses a circuit
  breaker and rate-limit not-before, and records transport evidence. This is
  beyond the BNK-06 contract but is the intended production path for a real
  bank/PSP; A3 explains why the default path still matters.
- **B10. Verification in this pass.** `go test ./...` passes for the service.
  The full integration suite (`go test -tags=integration -count=1
  -timeout=400s ./...`) was run against a fresh, disposable
  `postgres:16-alpine` container through `TEST_DATABASE_URL` and passed; the
  container was removed afterwards. New coverage: read authz and cross-tenant
  idempotency (handler), concurrent same-source-reference and empty-reference
  (store), legacy outcome events with correlation (store). The pre-existing
  immutability, CAS, terminal-state, retry-identity, timeout-to-
  `PENDING_UNKNOWN` and suspended-account tests still pass.
- **B11. A6's amount is a JSON number on the wire, and exactness is
  enforced at the boundary, not trusted.**
  1. *Wire shape.* `Decimal` writes a bare JSON number of exactly its
     digits, as `float64` did, and accepts a number or a quoted string.
     Moving responses to a string would break any caller that decodes
     `Amount` into a number. Accepting a string lets callers move to the
     string form D06 prefers without a coordinated release.
  2. *Refuse, never round.* An amount the `NUMERIC(18,2)` column would round
     (`10.005`, `0.001`) or overflow (`10000000000000000`) is refused, never
     rounded to fit. Rounding would change the authorized amount, which
     invariant 13 forbids. The same check runs in the handler (400) and at
     the top of `PgStore.PrepareAttempt`, so no in-process caller can reach
     the column with an amount it would round.
  3. *One text for every consumer.* After validation the amount is held as
     `ColumnText` (`r.FloatString(2)`). That is exactly what `amount::text`
     returns, so `CheckBinding` at prepare time, the stored row,
     `LoadDispatch`'s `AmountText` (the engine's canonical and payload hash)
     and the legacy adapter's `SubmitRequest.Amount` agree digit for digit.
  4. *Verification.* `go test -tags=integration -count=1 -p 1 ./...` ran
     against a fresh `postgres:16-alpine` container through
     `TEST_DATABASE_URL`: 73 passed, 0 failed, 0 skipped. New coverage:
     decoding and encoding `Decimal` (domain); a caller's `float64` body
     stored and sent unchanged and read back as a `float64`, and refused
     amounts storing nothing (handler); `9999999999999999.99`, which has no
     `float64`, round-tripping through the column, the read and the
     prepared event, and the store's own refusal (store).

- **B-2026-10-29. `source_reference` added to the PAYMENT_SUBMITTED /
  PAYMENT_SUBMISSION_AMBIGUOUS outbox payloads.** Found while building
  payment-status-svc's BNK-06 event consumer (its own SPEC_DEVIATIONS A4):
  neither event's payload (`attemptEventData` in `internal/store/pg_store.go`,
  `submittedData` in `internal/store/dispatch_store.go`) carried any field a
  consumer in another service could correlate against — only this attempt's
  own `attempt_id` and `idempotency_key`, neither of which is
  payment-status-svc's `(tenant_id, source_reference)` key. Both builders now
  include `source_reference` (the caller's own instruction reference,
  already a real column on `payment_initiation_attempts`) as an additive,
  backward-compatible payload field. No schema registry entry exists for
  either event type in this repository, and no existing test asserted the
  payloads' exact key set, so this was a safe, self-contained fix — not a
  producer redesign.
- **B12. The default send path puts an attempt in flight by compare-and-set before the provider is called (tracker PY-02, closes
  A3's durable-in-flight part; no migration: `SUBMITTING` and `in_flight_since` exist since INT-07's 000006).** `SubmitAttempt` and
  `RetrySameAttempt` without the provider engine now call `BeginLegacySend` first: one UPDATE moves the attempt from the status the
  caller read (only PREPARED, or PENDING_UNKNOWN for a retry) to SUBMITTING with `in_flight_since`, and records
  `PROVIDER_SEND_STARTED`. Only its winner calls the provider; a loser answers 409 and sends nothing (eight concurrent claims on one
  attempt: one winner). The outcome marks now accept SUBMITTING and clear `in_flight_since`. A process that dies between the claim
  and the outcome leaves a durable SUBMITTING row, never PREPARED, so nothing sends it again; the sweeper (now also run when the engine
  is off, `PROVIDER_STALE_AFTER`/`PROVIDER_SWEEP_INTERVAL`) releases it to PENDING_UNKNOWN, after which exactly one retry can claim it.
  Still open: the retry from PENDING_UNKNOWN resends without asking the provider first, because the default adapter interface has
  only `Submit` (no status query); it carries the attempt's own idempotency key every time, so a provider that dedupes on it does not
  execute it twice. Real reconcile-before-resend needs a provider query (PY-04/PY-05). Tests: `internal/store/legacy_send_test.go`
  (real Postgres as the unprivileged role: one sender of eight, outcome recorded from SUBMITTING, no send from SUBMITTED, a crashed send
  is not resendable, swept to PENDING_UNKNOWN, one retry claims it) and `TestSubmitAttempt_LostInFlightClaimSendsNothing` (handler), with
  mutations of the claim and of the allowed start statuses caught.
- **B13. The outcome events carry the payment's subject (tracker PY-06).** PAYMENT_SUBMITTED, PAYMENT_SUBMISSION_AMBIGUOUS,
  PAYMENT_SUBMISSION_REJECTED and the quarantined event now also carry `amount` (the exact column text as a JSON string, never a
  number), `payer_account_ref` (the treasury-svc bank account id) and `end_to_end_id` (the idempotency key, which the provider engine
  sends as the end-to-end identification). payment-status-svc keeps these so a bank-statement transaction can be checked against the
  payment it claims to settle. Choices a reviewer may reverse: (1) the fields are additive and the schemas under `contracts/events`
  list them as required, since every emitter now writes them; (2) `end_to_end_id` is the value a bank is expected to echo on the
  statement. No real bank has confirmed that (PY-05), so the matching side treats it as an assumption. Also fixed: the in-flight
  sweeper's PAYMENT_SUBMISSION_AMBIGUOUS carried only `{attempt_id, reason}`, without `source_reference`, so payment-status-svc
  refused it as malformed and a swept attempt never reached PENDING_UNKNOWN there; it now carries the same payload as every other
  ambiguous event. Tests: `TestPgStore_LegacyStub_OutcomeEventsWithCorrelation` checks the three fields on all four events, and the
  suite's event contract check validates every emitted event against the updated schemas (71 events, 0 problems).
- **B14. Each attempt is bound to the subject its authorization approved (tracker PY-01, closes A2).** `PrepareAttempt` now:
  (1) refuses an empty `AuthorizationSource` (400). The old "empty source skips the check" path is gone; every caller names one of
  `PAYMENT_AUTHORIZATION_SVC`, `TREASURY_SVC`, `PAYROLL_RUN_SVC` or the new `ACCOUNTS_RECEIVABLE_SVC`. (2) re-reads the source's live
  record and gets back the approved subject: legal entity, paying account, payee, amount, currency and (where the source has one)
  execution date. AP: the AP-10 authorization (APPROVED/CONSUMED, fingerprint equal) and then its AP-09 proposal from
  payment-proposal-svc (FROZEN, live fingerprint equal to the authorization's, same legal entity); the amount is the exact sum of the
  payee's active items in the proposal, and a payee that is not in the proposal is a mismatch. Treasury: the transfer fingerprint
  endpoint now also returns source/target account, amount and currency, and (treasury TR-15, 2026-12-17) `value_date`: when
  present it is the approved execution date and is bound like payroll's; it is empty only for a transfer created before
  treasury bound one, and a value that is not a date is 503. Payroll: the instruction fingerprint endpoint returns a
  `subject` only while the instruction still re-derives its approved fingerprint. AR: the new query
  `getRefundPaymentSubject` returns the subject only while the refund still re-derives its approved binding hash, and only
  SUBMITTED or UNKNOWN refunds are accepted (AR moves the refund to SUBMITTED under its row lock before it prepares; UNKNOWN is its
  crash-recovery re-prepare). (3) compares field by field (`domain.SubjectDifferences`): amounts exactly as decimals, currency
  case-insensitively, the date as a UTC day; any difference is 422 and lists the fields. A missing or unreadable subject is 503,
  never "assume good". (4) the paying account must belong to the request's legal entity (B8). (5) migration 000010 adds
  `uq_payment_initiation_attempts_live_authorized_subject`: at most one PREPARED / SUBMITTING / PENDING_UNKNOWN / SUBMITTED attempt
  per (tenant, source, authorization id, payee). A second prepare with a different idempotency key is 409; the same key is the
  normal idempotent replay. REJECTED, QUARANTINED and CANCELLED free the subject so a corrected attempt can be prepared. The
  migration refuses to apply if live duplicates already exist (it names the count) rather than guessing which one to keep.
  Choices a reviewer may reverse: (a) for AP, one authorization pays each payee once, as the sum of that payee's items; a proposal
  that should pay one payee in several separate payments would need a per-item subject. (b) Legacy rows with an empty source are
  outside the index (they predate the rule). **Rollout order:** the upstream services (payment-authorization-svc needs no change;
  payment-proposal-svc, treasury-svc, payroll-run-svc, accounts-receivable-svc) must be deployed before or with this adapter. An old
  upstream returns no subject, and the adapter then refuses with 503 (fail closed), so deploying the adapter first stops payments
  rather than letting an unbound one through. New config: `PAYMENT_PROPOSAL_SERVICE_URL`, `ACCOUNTS_RECEIVABLE_SERVICE_URL`. Tests:
  `domain/subject_test.go`, `clients/subject_clients_test.go`, `handler/authorized_subject_test.go` (each field, each source),
  `store/live_subject_test.go` (integration: one payment per approval, a refusal frees it, 8 concurrent prepares give 1 winner,
  legacy rows unaffected, the migration's duplicate guard).
- **B15. A treasury transfer is accepted from the status treasury sends it from (tracker XC-16, 2026-12-18).** Treasury sends a
  same-entity transfer from APPROVED and a cross-entity transfer only once AUTHORIZED (its second control; treasury refuses to
  execute a cross-entity transfer that is only APPROVED). `AuthorizedTransferSubject` accepted APPROVED only, so every
  cross-entity treasury payment was refused here with a fingerprint mismatch (422): the fingerprint is computed over the
  status, and treasury's own tests stub this service, so nothing failed. It also meant a direct call naming a cross-entity
  transfer that was only APPROVED would have been accepted, skipping the authorization. The treasury fingerprint answer now
  carries `is_cross_entity` (treasury B35), and the accepted status is exactly AUTHORIZED when it is true and APPROVED when it
  is false; any other status is 422. A missing, null or non-boolean `is_cross_entity` is 503 (fail closed, never a guess).
  **Rollout order:** treasury-svc before or with this adapter, as for B14: an older treasury sends no flag and every treasury
  payment is then refused with 503 until it is deployed. Tests: `clients/xc16_cross_entity_test.go` (both classifications
  against every status, the flag missing, null or not a boolean, a mismatched fingerprint), existing treasury fixtures now
  carry the flag; treasury's `handler/xc16_bnk06_callback_test.go` makes the real callback in process with this rule.
  Mutation checks: 6 of 6 caught across both services (including the original APPROVED-only rule).
- **B16. Resolving an ambiguous attempt needs evidence, a different person, and tells downstream (tracker PY-03, 2026-12-18; closes
  most of A5).** `ResolveAmbiguousSubmission` asserts what the provider did with an attempt left PENDING_UNKNOWN. Before, it took
  an outcome and a free-text note, could be called by the payment's own creator, and published nothing, so payment-status-svc
  never learned the outcome. Now:
  (1) **Request** (PascalCase keys, as every request here): `ResolvedStatus` (`SUBMITTED` or `REJECTED_BEFORE_SUBMISSION`),
  `Note` (why), `EvidenceRef` (what it rests on: a provider status query result, a statement line, a provider ticket) and, for
  `SUBMITTED`, `ProviderRef` (the provider's payment id). All trimmed; any missing one is 400; `Note` is capped at 2000
  characters and the references at 255.
  (2) **Separation of duties:** the principal who created the payment cannot resolve it (403), applying BNK-07's rule "same
  actor should not create payment and manually assert final settlement". Checked in the handler, mapped from the store, and
  enforced by the database (`payment_attempts_resolver_not_creator`).
  (3) **Recorded:** `resolution_evidence_ref` and `resolved_by_principal_id` are stored with the attempt (migration 000011) and
  returned on reads. A resolution with no evidence or no resolver is refused by the database too
  (`payment_attempts_resolution_has_evidence`). Both checks are `NOT VALID`: attempts resolved before this change keep their
  missing evidence (they are terminal and cannot be rewritten anyway); every new resolution is checked. `SUBMITTED` also sets
  `provider_request_id` and `submitted_at`; `REJECTED_BEFORE_SUBMISSION` sets `rejection_reason` to the note.
  (4) **Published:** in the same transaction, the spec's own outcome event: `...attempt.submitted` / `PAYMENT_SUBMITTED` (with
  `provider_ref`) or `...attempt.rejected` / `PAYMENT_SUBMISSION_REJECTED` (with `reason`), each marked `"resolution": "MANUAL"`
  with `evidence_ref`, so a consumer can tell an asserted outcome from a provider-reported one. Both schemas list the two new
  optional fields. payment-status-svc already moves PENDING_UNKNOWN to SUBMITTED on `PAYMENT_SUBMITTED`; on a rejection it
  keeps the subject and changes no status (its existing B13 rule), see tracker PY-03b.
  (5) **Retries:** the same resolution repeated by the same principal (same outcome, evidence and provider reference) returns
  200 with the attempt; any other request on a resolved attempt is 409. Concurrent resolutions have one winner and one event.
  **Not built (policy):** *(superseded 2026-12-19 by B17: the second approver is built)* a second approver (one person proposes, another confirms) for the BNK-07 "exceptional controlled
  workflow", and checking the evidence against the provider (the default adapter has no status query, PY-04/PY-05). Both are
  asked in `docs/architecture/cto-decision-request-round-2.md`. **Contract change:** a caller sending only `ResolvedStatus`
  and `Note` now gets 400; no service in this repo calls the endpoint (it is an operator action). Tests:
  `handler/py03_resolution_test.go` (every missing or oversized field, creator refused, stored values trimmed, both outcomes,
  replay and its conflicts, permission), `store/py03_resolution_test.go` (as the unprivileged role: outcome events and their
  payloads, terminal after resolution, creator refused with nothing published, raw UPDATEs refused by both checks, 8 concurrent
  resolutions, another tenant, migration down and up over a legacy resolution). Mutation checks: 16 of 17 caught; the survivor
  removes the handler's own creator check, which the store and database still enforce (same 403).
  Added the same day (test types the first pass missed): failure (store or authorization-svc down: 503, nothing changes;
  no principal: 401), recovery (a failed outbox write rolls the whole resolution back; the retry then publishes once;
  `store/py03_resolution_test.go`), and integration with payment-status-svc: the exact envelopes this service's outbox
  recorded for both manual outcomes are fixtures in `payment-status-svc/internal/paymentinit/testdata/` and go through
  that service's real consumer (`py03_manual_resolution_test.go`). Load, measured once and not kept as a test: 400
  resolutions by 20 workers on embedded Postgres 16 took 0.24 s (p50 6.5 ms, p99 122 ms), 0 errors, 400 events.
- **B17. Resolving an ambiguous attempt is two people's: one proposes, a second confirms or declines (tracker PY-03, CTO
  directive ZS-FIN-CTO-002 P1, 2026-12-19; supersedes B16's single resolver).** The directive chose option 2 for every
  PENDING_UNKNOWN resolution, whatever the amount: "Independent resolver proposes ... second authorized reviewer must differ
  from maker and proposer ... If inconclusive retain unknown and escalate ... Only after confirmation publish status once via
  outbox; stable idempotency and payload digest." Now:
  (1) **Propose.** `POST /bnk06/attempts/{id}/resolve-ambiguous` (same route and body as B16) no longer changes the attempt.
  It records a proposal (`ambiguous_resolution_proposals`, migration 000012) with the outcome, note, evidence, provider
  reference, the attempt's `send_count` and a SHA-256 `payload_digest` of exactly what was proposed, and answers **202** with
  the proposal (`ProposalID`, `Status` `PENDING_REVIEW`, ...). The same proposer repeating the same proposal gets it back with
  200; any other proposal while one is under review is 409. The payment's creator cannot propose (403). One proposal can be
  under review per attempt, and one can be confirmed (unique indexes).
  (2) **Review.** `POST .../resolution-proposals/{proposalID}/confirm` (no body) and `.../decline` (`{"Reason": "..."}`,
  required, at most 2000 characters). The reviewer must be neither the payment's creator nor the proposer (403). Confirming
  applies the outcome exactly as B16 did (status, evidence, provider reference, submission time or rejection reason), with
  `resolved_by_principal_id` = the proposer and the new `resolution_confirmed_by_principal_id` = the reviewer, and publishes
  the outcome event once, in the same transaction; its payload adds `resolution_proposal_id`, `resolution_digest`,
  `proposed_by_principal_id` and `confirmed_by_principal_id`, and its actor is the reviewer. Declining ("inconclusive")
  leaves the attempt PENDING_UNKNOWN, publishes nothing, and a new proposal can then be made. A decided proposal never
  changes: a second confirm or decline by another reviewer is 409, a repeat by the same reviewer returns the decision (200).
  `GET .../resolution-proposals` lists an attempt's proposals (PAYMENT_ATTEMPT_READ).
  (3) **Stale evidence.** A proposal judges the send that preceded it. If the attempt was sent again after the proposal
  (`send_count` moved), or is no longer PENDING_UNKNOWN, confirming is 409 and the proposal can only be declined.
  (4) **Database.** The rules hold for any writer: proposer not creator (`sod_resolution_proposer_not_creator`), reviewer not
  proposer (`sod_resolution_reviewer_not_proposer`) and not creator (`sod_resolution_reviewer_not_creator`), evidence present
  (`resolution_proposal_has_evidence`), review fields consistent and a decline carrying its reason, proposal tenant equal to
  the attempt's, no delete, no change after a decision and no change to what was proposed; and an attempt resolved from now
  on must name its confirmed proposal and a confirmer who is neither its resolver nor its creator
  (`payment_attempts_resolution_reviewed`, `NOT VALID` so attempts resolved by one person under B16 keep their history). The
  000012 down migration is refused once any proposal exists.
  (5) **Permission.** Proposing and reviewing are both `PAYMENT_ATTEMPT_RESOLVE`, the spec's single BNK-06 permission;
  separation comes from the subjects, not from two actions. *A reviewer may want this reversed:* a separate review action
  would let a role hold one without the other. Found while building this: `PAYMENT_ATTEMPT_READ`, `PAYMENT_ATTEMPT_RESOLVE`
  and `PAYMENT_CANCEL_PRESUBMIT` were never registered in access-control-svc, so every check of them was denied outside
  tests; access-control migration 000075 registers them (RESOLVE is HIGH). They still have to be granted to roles.
  **Frontend impact:** resolve now answers 202 with a proposal, not the resolved attempt; the attempt view needs the
  proposals list, and a second user's confirm or decline (with reason) actions; 403 for the creator or proposer as reviewer,
  409 for stale or decided proposals.
  **Not built:** checking the evidence against the provider ("authenticated bank/provider evidence"; the default adapter has
  no status query, PY-04/PY-05), the escalation queue and ageing alerts for attempts left unknown (directive: "prioritize
  provider inquiry automation, escalation queues and aging alerts"), and quarantining a conflicting replay (a conflicting
  proposal or review is refused with 409 and nothing changes). Tests: `handler/py03_resolution_test.go` (propose changes
  nothing until a second person confirms; rejection path; decline; idempotent proposal; permission on all four routes and
  which action each checks; store outage at confirmation and recovery), `store/py03_resolution_test.go` (as the unprivileged role: confirmed outcome and its
  payload once, creator/proposer refused, decline and re-propose, stale after a new send, every database rule by raw SQL
  with valid controls, 6 concurrent proposers give one proposal and 8 concurrent reviewers one decision and at most one
  event, another tenant, 000012 down refused and down/up over a one-person resolution, failed outbox write rolls the
  confirmation back). payment-status-svc's PY-03 fixtures were re-captured from this outbox and pass its real consumer.
  Mutation checks: 26 of 33 caught. Each of the 7 survivors removes one of two layers (a service check whose database rule,
  unique index or guarded UPDATE still refuses the same thing with the same error); every such pair removed together is
  caught.
- **B18. P0 containment: the stub adapter never sends outside development, and an unknown outcome is never resent from
  the legacy path (CTO directive ZS-FIN-CTO-003 P0: "Disable ... stub-to-production paths, blind retry of unknown
  outcomes"; Q17: "Never resend UNKNOWN merely because a request timed out").**
  1. **Stub.** With no live provider for an attempt, `submit` is refused with 503 `no_payment_provider` and nothing
     changes (the attempt stays PREPARED, the stub is not called), unless `PAYMENT_STUB_PROVIDER_ALLOWED=true`, which
     only local development (docker-compose, with a warning at start) and tests set.
  2. **Retry.** `retry` of a PENDING_UNKNOWN attempt on the legacy path is refused with 409
     `unknown_outcome_requires_resolution`, stub allowed or not: that path cannot ask the provider what it has. The
     attempt is resolved from provider evidence by two people (`resolve-ambiguous`, B17). The provider-engine path is
     unchanged: it asks the provider before any resend.
  Errors carry `code` beside `error`. **Deploy:** never set `PAYMENT_STUB_PROVIDER_ALLOWED` in a real environment.
  Tests: `internal/handler/r3_containment_test.go`; existing handler tests run as development (stub allowed); the retry
  test now expects the refusal and an unchanged attempt.
- **B19. Every refusal is an RFC 9457 problem document; a changed payment subject, an unknown outcome and an unverified
  payer account carry their Banking §4 types (tracker TR-18b2c; ZS-API-001 §12, §33; ZS-SVC-E-001 §4).** Before: handlers
  answered `{"error": <sentence>}` as `application/json`, and the two B18 refusals `{"error": <sentence>, "code": <code>}`;
  unknown routes were chi's plain text. Now every refusal is `application/problem+json` with §12's members (`type`,
  `title`, `status`, `detail`, `instance`, `code`, `request_id`, `correlation_id`, `retryable`) through the shared
  `identity-envelope/apicontract`, in `internal/problem` (as treasury B52, bank-reconciliation B68, banking-connector B18).
  (1) **Codes.** About 95 call sites name a stable code (`writeErrorCode`), among them `attempt_not_found`,
  `invalid_transition`, `attempt_in_flight`, `submission_conflict`, `store_unavailable`, `invalid_amount`,
  `idempotency_key_required`/`idempotency_key_conflict`, the authorization-source codes (`authorization_source_required`,
  `authorization_source_unrecognized`, `authorization_fingerprint_required`, `authorization_source_unavailable`),
  `segregation_of_duties` (creator, proposer or author acting on their own payment, resolution or profile), the resolution
  review codes (`resolution_pending_review`, `resolution_proposal_decided`, `resolution_proposal_stale`,
  `resolution_proposal_not_found`, `invalid_resolution`, `decline_reason_required`) and the provider-engine codes
  (`provider_not_before`, `provider_circuit_open`, `connector_refused`, `provider_profile_unusable`, `credential_refused`,
  `dependency_unavailable`, `profile_conflict`, `invalid_profile`, ...). The rest (field validation) keep `writeError`: a
  lower_snake msg stays the code and a sentence becomes `detail` under the status's own code (`invalid_request`, ...).
  `error` is kept and equals `code` (B18's two refusals had the sentence there; their codes `no_payment_provider` and
  `unknown_outcome_requires_resolution` are unchanged).
  (2) **§4 types (interim, reversible: a later mapping changes only `type`).** PAYMENT_SUBJECT_CHANGED:
  `authorization_fingerprint_mismatch` (the fingerprint is not the live authorization record's, any source),
  `authorized_subject_mismatch` (payer, payee, amount, currency or approved date differ; the differences stay in `detail`)
  and `payload_changed` (the provider engine found the payload differs from the one first sent; it was one refusal with
  "in flight" before and is now its own). PAYMENT_OUTCOME_UNKNOWN: `payment_outcome_unknown` when submit, cancel or
  quarantine-precheck meets a PENDING_UNKNOWN attempt, and the legacy retry's `unknown_outcome_requires_resolution`. An
  attempt still SUBMITTING is `attempt_in_flight`; any other refused step is `invalid_transition`. BANK_ACCOUNT_UNVERIFIED:
  `payer_account_unverified` when treasury-svc says the payer account is not ACTIVE, ownership-verified and owned by the
  legal entity (the caller's own `payer_account_verified=false` flag is `payer_account_unattested`, no type: it is not
  treasury's verdict). `authorized_payment_in_flight` (another live attempt pays the same authorization) has no type: the
  other attempt may be merely prepared, not of unknown outcome.
  (3) **Plumbing.** `apicontract.RequestID` before chi's RequestID (one request id in the problem and the
  `X-Request-Id`/`Zoiko-Request-Id` headers); `apicontract.CaptureRequest` inside the tenant group; unknown routes and wrong
  methods answer `route_not_found`/`method_not_allowed`. The 202 "unresolved" answer of a provider send is not a refusal
  and is unchanged.
  (4) **Callers.** treasury-svc's `readAnswer` (tracker TR-18b2c, same change) now takes the code from `code`, then `error`,
  and the sentence from `detail`, then `message`, reading members one by one; general-ledger-svc's `{"error","detail"}`
  now also yields its detail. payment-run-svc and accounts-receivable-svc read only the status. No frontend caller.
  **Found, not fixed (needs the service owner):** `middleware.TenantContext` does not refuse a request without
  `X-Tenant-Id`, so a prepare without it stores an attempt with a NULL tenant, which the NULL-tenant legacy carve-out (A11,
  migration 000003) then shows to every tenant. Behind the gateway the header is always set; a direct call is not.
  Refusing it (401 `missing_tenant_scope`, as banking-connector does) needs the callers checked first.
  **Deploy:** nothing to migrate. **Rollback:** revert. **Docker:** the Dockerfile copies `identity-envelope/` and
  `_contract/` and the dockerignore admits them; pgx 5.9.2 to 5.10.0 through identity-envelope.
  Tests: `internal/problem/problem_test.go` (every member, §4 type and title, retryable outages, no request, unknown routes
  and methods, `CodeAndDetail` edge cases, the exact mapping, every coded call site lower_snake),
  `internal/handler/tr18b2c_problem_test.go` (fingerprint and subject mismatches with nothing stored, the payer-account
  refusal, submit/cancel/retry on PENDING_UNKNOWN leaving it unchanged, nine SUBMITTING/SUBMITTED/PREPARED conflicts, two
  lost races (cancel, quarantine) as invalid_transition, a sentence as detail, missing principal and tenant, request and
  correlation ids end to end),
  `internal/handler/tr18b2c_engine_internal_test.go` (eleven engine errors, retryable on 429/503, the 202 left alone, writeError's
  code-versus-sentence split);
  treasury `internal/clients/tr18b2c_problem_answer_test.go` (eight body shapes). Mutation checks: 29 mutants over the §4 mapping, the problem writer, the
  code split, the outcome-unknown / in-flight / invalid-transition choice and each call site using it, the engine's payload
  split, the subject and payer-account sites and treasury's reader; 29 caught (four first-run survivors closed: a code
  repeated as detail, a lost race answered on a generic code, and two orderings in treasury's reader; one anchor rewritten
  after a build failure).
