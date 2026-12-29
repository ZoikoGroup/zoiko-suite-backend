# obligations-svc — Progress

**Status (23 Nov 2026):** Doc 03 §8.5 surface plus R-001 WFC-05 deadline clocks, rebuilt and tested
at unit and store level. Not yet run live (image, dev DB migration, dependency E2E, console): see
"Open" below. Plan and step table: `docs/audit_files/DOMAIN1-DOMAIN2-COMPLETION-TRACKER-2026-11-06.md`
§D2-4. Contracts: `openapi.yaml` (kin-openapi valid, router parity tested) and `asyncapi.yaml`
(two-way contract test).

This file replaces the 18–19 Nov version, which cited tests that never existed (`TestOB1_*`,
`TestWF3_*` before 23 Nov) and claimed S0–S6.

## Suite (23 Nov 2026, commit after `3b3de75d`)

`go build ./...` and `go vet ./...` clean. `go test -count=1 -p 1 ./...` with
`TEST_DATABASE_URL` on a scratch database (`obligations_test_ob`): **129 pass, 0 fail, 0 skip**.
The store suite resets the whole `public` schema before each test and runs the store as a
NOSUPERUSER, NOBYPASSRLS role that does not own the tables (`rlsPool`).

## Owns (Doc 03 §8.5) and where

| Concern | Where | Tests |
|---|---|---|
| Obligations (entity- and jurisdiction-bound, fail closed) | `POST/GET /v1/obligations`, `GET/PATCH …/{id}` | `TestCreateObligation_*`, `TestPgStore_CreateObligation_IdempotencyAnd409`, `TestPatchObligation_NeedsIfMatchAndAuthorizesAtTheEntity` |
| Status OPEN → IN_PROGRESS / OVERDUE / CLOSED | `POST …/{id}/status`; overdue sweep | `TestUpdateObligationStatus_*`, `TestPgStore_UpdateObligationStatus_*`, `TestPgStore_OverdueSweepFindsTenantsUnderRLS` |
| Workflow link | `POST/DELETE …/{id}/workflow` | handler suite |
| Filing requirements and their lifecycle | `…/filing-requirements[/{fr}[/status|/transitions]]` | `TestPgStore_FilingLifecycleAndHistory`, `TestPgStore_FilingRequirement_CreateAndList`, `TestFilingStatus_ValidationAndRoute` |
| Definitions, versions, entity mappings | `/v1/obligation-definitions…` | `TestPgStore_DefinitionsMappingsAndPinnedObligations`, `TestDefinitions_CreateAndRaiseFromDefinition` |
| Applicability decisions (append-only, UNASSESSED never stored, exactly one decider) | `…/applicability-decisions`, `…/applicability` | `TestCreateApplicabilityDecision_*`, `TestPgStore_ApplicabilityIdempotencyKey`, `TestOB2_*` |
| **WFC-05 deadline clocks** | see below | `TestWFC05_*`, `TestWF3_*` |

## WFC-05 deadline clocks (R-001 §7, §9, §10)

| Rule | How | Tests |
|---|---|---|
| Classes HARD_LEGAL / REGULATORY / CONTRACTUAL / INTERNAL_SLA / ADVISORY | 000016 CHECK; SOFT_INTERNAL → INTERNAL_SLA, EXTENSION → HARD_LEGAL (old value kept for the down) | `TestMigration000016_UpDownUp_KeepsOld000014Rows` |
| Due date only from jurisdiction-rules (R-INV-15/16) | `POST …/clocks` calls `POST /v1/obligation-calculations:calculate`; any outcome but DUE_DATE_CALCULATED is 422 naming it; outage 503; no due-date field exists | `TestWF3_StartClock_OnlyACalculatedAnswerMakesAClock`, `TestWF3_StartClock_ACallerDueDateIsRefused` |
| Provenance and trigger evidence stored verbatim (NP-12) | rule, version, digest, calendar code/version/id, time zone, convention, anchor/unadjusted/local due date, extension, pack, decision id; trigger event id/type/time, business time, source object, ingestion latency | `TestWFC05_StartClock_ProvenanceRoundTripsAndKeyIsIdempotent` |
| due_at immutable; history never deleted (R-INV-17) | trigger `obligation_clocks_immutable_provenance`; delete and update refused on clocks, transitions, milestones, escalation events | `TestWFC05_DueAtAndProvenanceAreImmutable_AndNothingIsDeleted` |
| Computed state (R-INV-26, NP-16) | `domain.EffectiveState`; every read resolves at now | `TestWFC05_EffectiveState_FrozenClockReadsOverdueWithoutSweep`, `TestWF3_GetClock_ReadsOverdueWithoutASweep`, `TestWFC05_FrozenClockOverdueOnRead_SweepPersistsOnce` |
| Sweep persists once (NP-37) | row lock + state/version predicate + unique (clock_id, row_version) transitions | `TestWFC05_ConcurrentSweepsPersistOneMove` |
| Fulfilled after overdue keeps the overdue period (NP-38) | `overdue_since` set once, never cleared (trigger) | `TestWFC05_SatisfyAfterOverdue_KeepsTheOverduePeriod` |
| Fulfilment needs evidence (R-INV-14, NP-17) | evidence-requirements `POST /v1/evidence/evaluate` (MISSING 409, outage 503, NO_REQUIREMENTS_DEFINED accepted with refs and logged); DB CHECK | `TestWF3_SatisfyClock_NeedsAcceptedEvidence`, `TestWFC05_FulfilledWithoutEvidenceIsRefusedByTheDatabase` |
| Waiver / N-A with authority (NP-18) | `OBLIGATION_CLOCK_WAIVE` / `_NOT_APPLICABLE` grant; APPROVED `OBLIGATION_WAIVER` / `OBLIGATION_NOT_APPLICABLE` workflow about this clock, released for the subject fingerprint (verify-release), decided by another principal; N/A links a NOT_APPLICABLE decision; DB CHECK approver ≠ requester | `TestWF3_WaiveClock_AuthorityAndASecondPerson`, `TestWF3_NotApplicable_NeedsANotApplicableDecisionOfThisObligation`, `TestWFC05_WaiverNeedsADistinctApprover_AndNALinksADecision` |
| Supersession (R-INV-17, NP-14, NP-32) | `POST …/recalculate`; calendar consumer on `business-calendar.updated` / `jurisdiction.calendar.changed` (replay-safe) | `TestWFC05_Supersede_KeepsTheOldClockAndLinksBothWays`, `TestWF3_Recalculate_SupersedesOnlyWhenTheAnswerChanges`, `TestWFC05_CalendarCorrection_*` |
| Escalation never changes the clock (R-INV-19) | milestones fire once; RAISE_PRIORITY, ADD_OWNER, OPEN_CASE (outbox WORKFLOW_CASE → workflow-svc `POST /v1/cases`), NOTIFY, REQUIRE_APPROVAL; versioned escalation policies | `TestWFC05_MilestoneFiresOnce_EscalationNeverChangesTheClock`, `TestWFC05_EscalationPolicyVersionsAreImmutable`, `TestWFC05_WorkerTick_*` |
| DST (R-INV-18) | the instant is jurisdiction-rules' answer (`ResolveLocalInstant`, JR-DST-1), stored with its time zone | jurisdiction `TestResolveLocalInstant_Rules`; `TestWFC05_DueDayStart_UsesTheClockZone` |
| ST-2 / ST-3 | `…/available-actions`, `…/transitions`; `…/status` is a deprecated alias (`Deprecation: true`) that only activates | `TestWF3_AvailableActions_FollowStateAndGrants`, `TestWF3_ClockStatusRoute_IsADeprecatedAlias` |
| Tenant isolation | FORCE RLS with WITH CHECK on every clock table; system workers read across tenants only under `app.clock_sweep` | `TestWFC05_RLS_AnotherTenantCannotSeeTheClock` |
| Events (R-001 §10.3 envelope) | `asyncapi.yaml` | `TestAsyncAPI_MatchesTheCode` |
| Metrics and alerts | `obligation_clocks_overdue`, `obligation_clock_sweep_lag_seconds`, `obligation_escalation_failures_total`, …; `deployments/prometheus-rules.yml` group `obligations` (promtool SUCCESS) | — |

Grants: access-control 000062 registers the six clock actions (OBLIGATION_MANAGER v2,
OBLIGATION_AUTHORITY v1, COMPLIANCE_CATALOGUE_ADMINISTRATOR v2); authorization 000044 provisions
`svc-obligations` (OBLIGATION_CALCULATION_CALCULATE, CASE_OPEN) in every tenant
(`TestOBS8_ObligationsServiceIdentityProvisionedWithATenantsFirstRole`).

## Mutation check (23 Nov 2026)

17 mutants, all killed: computed OVERDUE ×2, provenance required ×2, waiver authority ×3,
supersession keeps the old clock ×2, satisfy needs evidence ×2, applicability deciders ×2,
sweep once (all three guard layers removed; a single layer removed survives because the other two
still hold), milestone fires once (app guards removed; the DB trigger holds). Runner:
`D:\zoikocomp\.cache\tools\mutate.py` with the specs `ob_mutants*.json` there.

## Decision D-OB-1 (user, 23 Nov 2026)

ComplianceStatus, ExceptionCase and EscalationRecord are not owned here (Doc 03 §13.7, §13.9,
§18). 000015 drops their tables; the 11 routes are gone (404). An overdue clock opens a workflow
case and emits `obligation.*` events their owners can consume.

## Open

- OB-S16 identity `require`: callers still send headers in compose (`warn`).
- OB-S18/S19: image rebuilt and dev DB migrated 30 Nov 2026 (19/19, see below); `e2e-obligations-deps.py`
  rewritten and run live 17 Dec 2026 (233/233, see the last section); still open: `scripts/audit.sh`.
- The escalation case relay needs workflow-svc's `POST /v1/cases` with `source_type` /
  `source_id` / `milestone` idempotency (WF-S2, WF-S7) and its mTLS peer listener (WF-S16).
  17 Dec 2026: OPEN_CASE delivered live through the outbox (workflow case with `source_type`
  OBLIGATION_CLOCK, `source_id` the clock, `milestone` the milestone id); the mTLS listener is not re-checked here.
- NOTIFY needs a notification-svc template and trigger for `obligation.escalated` (D1-7).
- OB-FE-1…3 console; C8 single owner (cross-team); R-OD-05 (clock pauses: none built),
  R-OD-06 (evidence classes per domain) on the decision sheet.

## Decision capture (DL-5, 25 Nov 2026)

Doc 01 §7: an obligation raised by `POST /v1/obligations/evaluate` (`OBLIGATION_EVALUATE` → `RAISED`, basis the
jurisdiction, obligation rule version, pack and calendar version of its due date) and a clock waiver
(`OBLIGATION_CLOCK_WAIVE` → `WAIVED`, basis the reason code and the approval reference, which also goes in
`workflow_instance_id`) reach governance-decision-log-svc as `svc-obligations` (authorization-svc 000046, beside
the 000044 clock-worker role). Queued in the clock's own transaction (`internal/store/decision_ledger.go`,
`PgStore.SetDecisionLedger`), migration 000017 `decision_log_outbox`; metrics `obligations_decision_log_*`.
Tests: `TestEvaluateRecord_RaisedWithItsBasis`, `TestWaiveRecord_WaivedWithReasonAndApproval`.

Built before the 23 Nov D2-4 step table is ✅ (the assignment's order asked for after); the user asked on
25 Nov 2026 for the whole assignment.

The record is written to `decision_log_outbox` in the transaction of the decision it records and delivered by `identity-envelope/decisionledger`'s relay (lease-based claim, backoff to 10 minutes, a 409 parks the row for an operator, delivered rows purged after `LEDGER_RETENTION_HOURS`, default 168) to `GOVERNANCE_DECISION_LOG_MTLS_URL` with this service's own workload certificate (`mtlsclient`, bootstrap token `MTLS_BOOTSTRAP_TOKEN_PATH`). Deliveries are capped at `LEDGER_RELAY_MAX_PER_SECOND` (default 20): a ledger outage or a burst delays the evidence, it never fails or slows the decision. Status: 🔵 built, not verified (tracker "Assignment 25 Nov 2026").

## Console surface (30 Nov 2026) — migration 000018, verified live in session

The Obligations console (user's mock, `/admin/obligations`) needs what is owed in words, who owns it and
which controls evidence it. Added, all optional so earlier callers and rows are unchanged:

| Concern | Where | Tests |
|---|---|---|
| `title`, `description`, `owner_principal_id` on obligations (create, PATCH under If-Match, `?owner_principal_id=` filter); a replay naming a different title is 409, one omitting it still matches | 000018; `pg_store.go`, `completion_store.go`, `handler.go`, `completion_handler.go` | `TestPgStore_000018_TitleDescriptionOwner`, `TestConsole_CreateObligation_CarriesTitleDescriptionOwner`, `TestConsole_PatchObligation_TitleAndOwner` |
| Control links: `GET/POST /v1/obligations/{id}/controls`, `POST …/controls/{link_id}/end` (Idempotency-Key, `OBLIGATION_UPDATE` on the entity). The control is confirmed in policy-svc (`GET /v1/control-test-definitions?filter[control_ref]=`, caller's envelope forwarded): unknown 404, policy-svc down 503, refused 403. One live link per control; ended once with a reason; never deleted or edited (trigger); FORCE RLS; `obligation.updated` with `changed_fields: ["control_links"]` | 000018 `obligation_control_links`; `internal/policyctl`; `control_link_store.go`; `console_handler.go` | `TestPgStore_000018_ControlLinks`, `TestHTTPChecker_ResolvesOnlyAnExactControlAndFailsClosed`, `TestConsole_LinkControl_*`, `TestConsole_ControlLink_DuplicateAndEnd`, `TestConsole_ControlLinks_UnwiredIs503` |
| `GET /v1/obligation-clocks?legal_entity_id=` (OBLIGATION_READ on the entity; each clock resolved at now) | `console_handler.go`, `ListClocksFilter.LegalEntityID` | `TestPgStore_000018_ListClocksByEntity`, `TestConsole_ListEntityClocks` |
| Summary `obligations_by_entity` (so the console reads only entities that hold obligations) | `clock_store.go` Summary | `TestPgStore_Summary_CountsPerEntity` |
| Fix: `ExtendedTransitionEvidence` had no json tags, so `POST …/transition` refused every documented snake_case body as `invalid_json` | `domain/types.go` | `TestConsole_TransitionExtended_AcceptsTheDocumentedSnakeCaseBody` |
| Migration up/down/up keeps rows and leaves 000016's shared delete guard | 000018 down | `TestMigration000018_UpDownUp` |

Suite (30 Nov 2026, scratch DB `obligations_test_ob`, NOBYPASSRLS store role): `go test -count=1 -p 1 ./...`
**158 pass, 0 fail, 0 skip** (top-level tests); `go build`, `go vet` clean; openapi parity and asyncapi contract tests pass.

Live (30 Nov 2026): image from host binaries over `deployments-obligations-svc:latest` (old `:pre-30nov`);
`migrate.py up --db obligations` → 19/19 (000013_extended_lifecycle, 000015 with its three tables empty,
000016, 000017, 000018); compose sets `POLICY_SERVICE_URL`; live probe 17/17; logs show the decision-log
relay started and the workload certificate installed. `OBLIGATION_UPDATE` and
`FILING_REQUIREMENT_STATUS_UPDATE` added to the console demo role's `OBLIGATION_FULL` bundle through
`seed-demo-rbac.ps1`. Demo register: `deployments/scripts/seed-demo-obligations.py` (idempotent; GB/US/IN/SG
added through jurisdiction-rules' maker-checker import; 30 obligations; 3 review approvals in workflow-svc).

### 30 Nov 2026 — authorization fixes found by My Work → Assigned Actions

| Change | Where | Proof |
|---|---|---|
| Fix: the authorization-svc circuit breaker counted every DENIED decision as a failure, so 5 refusals from any caller opened it and every obligation read answered 503 for 30 s. A denial is now carried out of the breaker; only unreachable / non-200 / unusable answers count. | `internal/authz/client.go` | `TestCheckAllowed_DenialsDoNotOpenBreaker` (fails on the old code at call 5) |
| Owner-scoped reads (ZS-MW-AA-002 §6, "Assigned contributor: own scoped actions"; same pattern as workflow-svc `/v1/workflows/mine`): `GET /v1/obligations?owner_principal_id=<caller>`, `GET /v1/obligations/{id}` and the obligation's sub-reads (clocks, control links, available-actions) are answered for the obligation's own owner without entity-wide OBLIGATION_READ. Only a DENIED decision is overridden, only for the caller's own rows; an unavailable authorization-svc still fails closed; no write is opened. Approved by the user on 30 Nov 2026. | `handler.go` `authorizeRead`, `clock_handler.go` `authorizeObligationRead` | `TestListObligations_OwnerSeesOwnRowsWithoutReadGrant`, `TestListObligations_OwnerReadStillFailsClosed`, `TestGetObligation_OwnerWithoutReadGrant` |

Suite: `go test ./internal/...` all pass; live image rebuilt from host binaries (old `:pre-30nov-aa`); hr.director@ (no OBLIGATION_READ) now sees their 4 open obligations in the console, and 10 refusals in a row leave the breaker closed.

## Live feature test (17 Dec 2026) — four faults found and fixed

Stack: 14 containers (postgres redis kafka, mtls-management, identity, tenant registry, access-control,
authorization, jurisdiction-rules, workflow, evidence-requirements, policy, governance-decision-log,
obligations-svc). Image rebuilt from host binaries at HEAD plus these fixes (rollback
`deployments-obligations-svc:pre-17dec`, build dir `D:/zoikocomp/.cache/ob-img`); DB `obligations` 19/19.

| Fault (found live) | Fix | Test |
|---|---|---|
| Five requests naming a legal entity outside the caller's tenant made every obligation read and write answer 503 `authorization_unavailable` for 30 s, for every caller: authorization-svc answers HTTP 403 `tenant_scope_mismatch` there, and the client read any non-200 as an outage and counted it in the breaker. | `internal/authz/client.go`: a 403 is a denial (caller gets 403), carried out of the breaker | `TestCheckAllowed_ScopeRefusalIsADenialAndKeepsTheBreakerClosed`, `TestCheckAllowed_ServerErrorsStillOpenBreaker` |
| Five creates naming an unknown `jurisdiction_id` (404), or five clock starts with facts jurisdiction-rules rejects (400) / may not run (403) / an idempotency conflict (409), opened the jurisdiction breaker: every create and clock start answered 503 for 30 s. | `internal/jurisdiction/client.go`, `calculate.go`: caller refusals carried out of the breaker; only outages count | `TestValidateExists_UnknownJurisdictionsDoNotOpenBreaker`, `TestValidateExists_OutagesStillOpenBreaker`, `TestCalculate_CallerRefusalsDoNotOpenBreaker` |
| `POST …/clocks/{id}/recalculate` with an unchanged answer superseded the clock with an identical successor (and so would every calendar event): jurisdiction-rules answers the end-of-day due instant as `23:59:59.999999999Z`, the stored copy is `23:59:59.999999Z`, and `Equal` never matched. The unit test used whole seconds. | `clock_store.go` `sameInstant` compares at microsecond precision | `TestWFC05_Supersede_SameEndOfDayAnswerKeepsTheClock` |
| `POST /v1/obligations/{id}/transition` moved an EXTENDED obligation to FULFILLED with an empty body (R-INV-14, reference B5). | `pg_store.go` TransitionExtended requires `fulfillment_evidence_ref` (409 `evidence_missing`); console form field now required | `TestPgStore_ExtendedLifecycle_FulfilmentRequiresEvidence` |

Docs: openapi `MilestoneSpec.params` keys (RAISE_PRIORITY `priority`, ADD_OWNER `owner`) and the FULFILLED
evidence rule written down.

Suite: `go test -count=1 -p 1 ./...` on scratch DB `obligations_test_ob`: **169 pass, 0 fail** (top-level).
Live: `deployments/scripts/e2e-obligations-deps.py --workers --outages` (rewritten: envelope sign-in as admin@,
legal.counsel@, hr.director@) **233 pass, 0 fail** — probes and identity gate 5, create 14, reads/owner reads/PATCH 23,
LEGACY machine 14, workflow link 7, filing 16, EXTENDED machine 12, applicability 13, definitions/mappings 23,
escalation policies 11, clocks 53, evaluate 5, control links 13, events + ledger 6, breakers 5, escalation worker 4,
dependency outages 9. Console spec `playwright.obligations.config.ts` 8/8 on :3000.

## Live feature test (21 Dec 2026) — fourteen faults found and fixed

Same 14-container stack as 17 Dec. The 17 Dec e2e still passed (233/233) before any change, so the
search went to edge cases it never sent: column widths, malformed ids, replays naming other
attributes, idempotency on every create, attribution, the EXTENDED machine past FULFILLED, finality,
concurrency, events, metrics, the overdue sweep. Image rebuilt from host binaries (rollback
`deployments-obligations-svc:pre-21dec`, build dir `D:/zoikocomp/.cache/ob-img`); no migration.

| # | Fault (found live) | Fix | Test |
|---|---|---|---|
| 1 | `?legal_entity_id=not-a-uuid`: authorization-svc answers 400, the client read it as an outage (503) and counted it; five of them opened the breaker and every caller got 503 for 30 s | `refuseMalformedEntity` (400 before authz) on list, create, mapping; `authz/client.go` keeps other 4xx out of the breaker | `TestMalformedLegalEntityIsRefusedBeforeAuthorization`, `TestCheckAllowed_RequestRejectionsKeepTheBreakerClosed` |
| 2 | A value longer than its column (obligation_code, severity, type, source type, filing fields, applicability fields, definition code/severity, PATCH severity) and a non-UUID `jurisdiction_id` filter or clock id answered 503: 114 store wraps used `%w: %v`, dropping the SQLSTATE | wraps are `%w: %w`; `writeCallerDataErr` answers 22001/22P02/22007/22008 as 400 | `TestStoreCallerMistakesAre400NotOutages` |
| 3 | Same obligation_code naming another lifecycle_model, clock_class, source type/id, extracted_by_ai or source_clause_id answered 200 with the stored row | store replay comparison covers them (optional ones match when left out) | `TestPgStore_CreateObligation_ReplayNamingOtherAttributesIs409` |
| 4 | An Idempotency-Key replay of `POST /v1/obligations` answered before authorization: hr.director@ (no grant) read admin@'s obligation | replay only for the creator (else 409) and only with OBLIGATION_CREATE | `TestCreateObligation_KeyReplayIsOnlyForTheCreator` |
| 5 | `effective_to` before `effective_from` stored | 400 `effective_to` | `TestCreateObligation_EffectivePeriodMustEndAfterItStarts` |
| 6 | Applicability `confidence` 1.7 stored (NUMERIC(5,4); 12 would overflow to 503) | 0 ≤ confidence ≤ 1 | `TestCreateApplicabilityDecision_ConfidenceIsBetweenZeroAndOne` |
| 7 | Filing create ignored Idempotency-Key: same key + other body made a second requirement | key honoured (retry 200, mismatch 409) | `TestCreateFilingRequirement_HonoursIdempotencyKey` |
| 8 | Escalation policy create required the key and ignored it: a retry made v2 | key honoured | `TestEscalationPolicy_CreateHonoursIdempotencyKey` |
| 9 | `validate` stored the body's `validated_by`: admin@ recorded legal.counsel@ as the validator of an AI extraction | must be the caller (400 `validated_by_mismatch`) | `TestValidateExtractedObligation_ValidatorIsTheCaller` |
| 10 | Filing `…/status` reached SUBMITTED and CONFIRMED with no reference, bypassing `…/submit` / `…/confirm` | 409 `use_named_command` | `TestFilingStatus_SubmittedAndConfirmedNeedTheirCommands` |
| 11 | EXTENDED SUPERSEDED accepted with no successor, an unknown one or itself (spec §7.1 successor link); BREACHED with no note, DISPUTED with no reason | 409 `successor_required` / 422 `successor_not_found` / 400; 409 `breach_note_required`, `dispute_reason_required` | `TestPgStore_ExtendedLifecycle_SupersedeBreachAndDisputeNeedTheirFacts`, `TestTransitionExtended_RefusalsAndStaleVersion` |
| 12 | `…/transition` stale If-Match answered 409 (openapi and every other route: 412) | 412 | same |
| 13 | "Final" was spelled `CLOSED` everywhere: a SUPERSEDED/FULFILLED obligation was editable (PATCH 200), could take a control link, and the summary counted it (and unvalidated CANDIDATEs) in `applicable_obligations` / `due_within_30_days` | `domain.IsFinalObligationStatus`, `domain.IsOpenDuty`; EXTENDED table moved to `domain.ExtendedTransitions` | `TestPgStore_ExtendedFinalStatusesAreFinal` |
| 14 | `available-actions` on an EXTENDED obligation offered no `…/transition` move or `validate`, LEGACY `status:*` moves where names coincide, and edits/clocks on final ones | lifecycle-aware: `transition:<target>`, `validate`, nothing when final | `TestObligationAvailableActions_FollowTheExtendedMachine` |

Console (frontend): the move-status form collects `breach_note`, `dispute_reason`,
`superseded_by_obligation_id` (it offered those moves but never sent them).

Proof: `go test -count=1 -p 1 ./...` on scratch DB `obligations_test_ob` **184 pass, 0 fail, 0 skip**;
`e2e-obligations-deps.py --workers --outages` **254 pass, 0 fail** (new section R, 20 regression checks;
G now validates as the caller; F's stale-If-Match check uses SCHEDULED); console spec
`playwright.obligations.config.ts` 8/8 plus a one-off form check (BREACHED/DISPUTED through the console,
note and reason stored). Verified fine with no change: LEGACY overdue sweep (past-due OPEN → OVERDUE within a
minute), concurrent writers on one version (one 200, one 412), `/metrics`, event envelope keys
(tenant, entity, jurisdiction, actor, correlation, source_service, schema_version).

Open (needs a decision): EXTENDED `WAIVED` on the obligation itself needs only free-text
`waiver_authority_reference` + `waiver_reason_code`; spec §7.1 says a waiver "requires policy authority,
reason code, approver and evidence". Clock waivers already verify an approved workflow decided by another
person; the obligation-level one does not.
