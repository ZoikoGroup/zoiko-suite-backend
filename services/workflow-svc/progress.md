# workflow-svc — Progress

**Status (19 Nov 2026):** Doc 03 §8.4 complete + WFC-01..03 + WFC-04 + ST-1/2/3 complete; governed under the runtime role.

The Governance Platform audit (14 Oct: 26 ✅ / 23 ⚠️ / 12 ❌) was re-run on
21 Oct and every local gap closed. The first finding was a defect the earlier
audits could not see because their tests ran as the superuser: after 000017
put FORCE RLS on the stage, quorum and transition tables, the stage reads still
used the bare pool, so **as `zoiko_app` an instance had no stages, no approver
could approve, and a same-key retry answered 409**. Every store read and write
now runs under the caller's tenant, and the store suite proves the approval
chain, escalation, timers, re-check and append-only log as a NOBYPASSRLS role
(`internal/store/completion_rls_test.go`, mutants killed).

## S0 Baseline Matrix

| Stage | Description | Status | Evidence |
|-------|-------------|--------|----------|
| S0a | Fix handler test compilation, store suite reset | 🔵 Done | d198c47c · go test -count=1 ./... 18/18 pass · go vet clean · gofmt clean |
| S0 | Baseline matrix with real test counts, migrations up/down/up on scratch DB | 🔵 Done | This commit · go test -count=1 ./... 18/18 pass (unit) · go test -count=1 -tags=integration ./internal/store/... 131s · migrations 000001-000024 up/down/up on scratch postgres:16 clean |
| S1 | Cases schema, commands | ⏳ Pending | |
| S2 | Cases closure gate | ⏳ Pending | |
| S3 | Cases merge/split | ⏳ Pending | |
| S4 | Cases confidentiality | ⏳ Pending | |
| S5 | Cases events, idempotent open | ⏳ Pending | |
| S6 | WFC-01 definition lifecycle | ⏳ Pending | |
| S7 | WFC-02 work items | ⏳ Pending | |
| S8 | State machine registry | ⏳ Pending | |
| S9 | Available-actions | ⏳ Pending | |
| S10 | Transition-history | ⏳ Pending | |
| S11 | WF-1 open rows | ⏳ Pending | |
| S11a | Approval integrity | ⏳ Pending | |
| S11b | Instance list/summary routes | ⏳ Pending | |
| S12-20 | Handler tests, policy events, audit/forms, R-001 mapping, identity, contracts, live, e2e, mutants | ⏳ Pending | |
| S21 | Hand-back | ⏳ Pending | |

What changed (migration 000020):

- **Decisions.** Named approver, delegate (authorization-svc answers "does the
  delegate hold WORKFLOW_APPROVE *from this approver*" and returns the
  delegation id), ROLE stage holder, or the escalation target of an ESCALATED
  instance. Nobody decides two stages of one instance; the initiator never
  decides; a service account or system principal cannot decide
  (`approver_not_human`); REJECT needs a rationale. `workflow_type`,
  `approver_role` and `stage_order` go to authorization-svc as attributes.
- **Quorum.** Votes on one stage are serialised (stage `FOR UPDATE`), every
  vote is recorded, tallies are per review cycle, ESCALATED stages can be
  voted on (concurrent final votes produced two `workflow.completed` in 14 of
  15 runs before).
- **Commands.** Idempotency-Key with a request hash on every command (replay
  200, different body 409); the old `(tenant, correlation_id)` unique index is
  gone (a second workflow in one business flow was a 503).
- **Evidence.** Each transition records its stage, review cycle, access
  decision, authority basis, delegation, definition version and ledger
  decision id; `workflow_transitions` and quorum decisions are append-only by
  trigger. The ledger record is written to the outbox in the decision's own
  transaction and delivered to governance-decision-log-svc as the service
  principal `svc-workflow` (`WORKFLOW_LEDGER_PRINCIPAL_ID`; a 409 parks it,
  anything else retries with backoff). Responses carry `decision_id`.
- **Lifecycle.** Escalation keeps the stage actionable; `escalate-to` is routed
  (it had a handler and no route); request-changes reopens a REJECTED stage for
  a new review cycle (`workflow.reopened`); re-invalidating is an idempotent
  200; `next-approver` on a terminal workflow is 404 `no_current_stage`.
- **Definitions.** A workflow started from a definition follows its route
  (SINGLE / QUORUM / ROLE stages, stage deadlines, expiry, escalation target).
- **Timers** (`internal/timers`). Past `due_at` → EXPIRED
  (`workflow.expired`); a PENDING stage past its deadline → escalated to the
  target, or ESCALATED. Listed across tenants under the SELECT-only
  `app.timer_sweep` policy; every transition runs under the instance's tenant.
- **Consumed events** (`internal/consumer`). policy.updated /
  policy.version.*, authority.*, authorization.denied flag the PENDING
  instances whose current approver they concern; the timer pass re-authorizes
  those approvers and escalates when one may no longer approve. Claimed once
  in `workflow_consumed_events`, committed after apply.
- **Outbox.** One relay per destination (Kafka, decision_log), exponential
  backoff (cap 300 s), parked after 200 failures (was 10 at 1.5 s); Kafka key
  `<tenant>/<workflow_instance_id>`; the envelope carries causation, plane,
  payload hash, review cycle, access decision.
- **Edge.** identity-envelope gate (compose `warn` until the console forwards
  the envelope); reads need WORKFLOW_READ unless the caller is the initiator or
  a current approver (`WORKFLOW_READ_AUTHZ`); X-Tenant-Id and legal entity must
  be UUIDs; body legal entity must match X-Legal-Entity-Id and exist in the
  tenant (tenant-entity-registry-svc); RFC 9457 errors with §16 classes; the
  service no longer invents a correlation id.
- `openapi.yaml` (kin-openapi valid, route parity test) for the approval
  surface; `postman/postman/ZoikoSuite_Workflow.postman_collection.json`.
- Image built from source at the repository root (identity-envelope replace).

Grants: access-control 000021 registers WORKFLOW_READ / CANCEL / ESCALATE /
ESCALATE_TO / INVALIDATE / ADMINISTER / DEFINE and the WORKFLOW_APPROVER,
WORKFLOW_REQUESTER and WORKFLOW_ADMINISTRATOR templates (holds H-1, H-2);
`deployments/supabase/seed-rbac.sql` grants `svc-workflow` (and `svc-policy`)
GOVERNANCE_DECISION_RECORD and nothing else.

Still open, outside this service: relationship independence (R-INV-09) needs
an org-structure source (H-6); automatic invalidation needs the subject owners
to call `/invalidate` (H-5); invoice-approval-svc does not start workflows
correctly (N-3); the gateway route and published port (H-4).

## WFC-01..03 Implementation Status (WF-1)

| Item | Description | Status | Evidence |
|------|-------------|--------|----------|
| L-2 | Quorum races: serialize votes on one stage with `FOR UPDATE` on stage row; tallies per review cycle; ESCALATED stages votable | ✅ Done | TestWF1_QuorumNoRace |
| L-8 | RLS on six tables: stages, transitions, quorum_votes, quorum_tallies, outbox, workflow_definitions; runtime role NOBYPASSRLS | ✅ Done | Migration 000017 (5 tables) + 000022 (outbox); Store integration tests as NOBYPASSRLS |
| Q-3 | State model, common columns, event naming | ✅ Done | TestWF1_StateModelConsistency |
| Q-6 | Per-type approve authority: approve authority resolved per workflow type; authorization attributes workflow_type, approver_role, stage_order | ✅ Done | TestWF1_ApproveAuthorityPerType |

## Feature Matrix (WF-0 Baseline)

| ID | Requirement | Route / consumer | Test | Status |
|---|---|---|---|---|
| D2-6.F01 | Create workflow instance | `POST /v1/workflows`, `GET /v1/workflows`, `GET …/{id}` | TestWF1_Create, TestWF1_Get, TestWF1_List | DONE |
| D2-6.F02 | Submit action (approve/reject/request-changes) | `POST …/{id}/actions` | TestWF1_Actions | DONE |
| D2-6.F03 | Quorum voting | `POST …/{id}/vote` | TestWF1_QuorumNoRace | DONE |
| D2-6.F04 | Escalation / escalate-to | `POST …/{id}/escalate`, `POST …/{id}/escalate-to` | TestWF1_Escalation | DONE |
| D2-6.F05 | Cancel / invalidate / next-approver | `POST …/{id}/cancel`, `POST …/{id}/invalidate`, `GET …/{id}/next-approver` | TestWF1_Lifecycle | DONE |
| D2-6.F06 | Workflow definitions | `GET/POST /v1/workflow-definitions`, `GET …/{id}`, `GET/POST …/{id}/versions`, `POST …/{id}/retire` | TestWF1_Definitions | DONE |
| D2-6.F07 | Transactional outbox | `event_outbox`, relay, Kafka | TestWF1_Outbox | DONE |
| D2-6.F08 | Idempotency-Key, If-Match, RLS | All mutations | TestWF1_Idempotency, TestAPI3_* | DONE |
| D2-6.F09 | Registry check of legal entity | `GET /v1/entities/{id}/status` | TestWF1_RegistryCheck | DONE |
| D2-6.F10 | Timer sweep | `internal/timers` | TestWF1_Timers | DONE |
| D2-6.F11 | Consumed events (policy.updated, etc.) | `internal/consumer` | TestWF1_ConsumedEvents | DONE |
| D2-6.F12 | **WFC-01..03: Quorum, RLS, State Model, Authority** | | TestWF1_* | DONE |
| D2-6.F13 | Audit Engagement module | `GET/POST /v1/audit-engagements`, transitions, workpapers | TestAUD_* | DONE |
| D2-6.F14 | Forms module | `GET/POST /v1/forms`, submissions, routing | TestFORM_* | DONE |
| D2-6.F15 | **WFC-04: Cases** | Case lifecycle, linking | TestWF2_* | 🔵 WF-S0a, S0 done |
| D2-6.F16 | **ST-1/2/3: State Machine Registry** | Registry, available-actions, transition-history, no generic status writes | TestST_* | ⏳ WF-S8-S10 pending |
| D2-6.F17 | API-4 cursor paging | All list endpoints | TestWF1_API4Paging | DONE |
| D2-6.F18 | Dependency E2E + console v2.0 | `e2e-workflow-deps.py`, console | WF-8, WF-FE | ⏳ WF-FE-1..3 pending |

## History: v1 built and verified end-to-end (2026-07-09)

*The v1 notes below are kept as written; the consumed-events and single-action
decisions in them are superseded by the 21 Oct section above.*

Implements Workflow & Approvals Service per `docs/architecture/03-microservices.md`
§8.4 — the last unbuilt Phase 1 Sovereign Spine service. It couldn't be built
before today because the docs are explicit: "approval workflows extend
authorization, they do not replace it" — this service has a real, load-bearing
dependency on authorization-svc, which only just merged.

## What's built

- `WorkflowInstance` / `WorkflowStage` / `WorkflowTransition` — ordered
  multi-stage approval chains, entity-bound, append-only transition log.
- `POST /v1/workflows`, `GET /v1/workflows/{id}`,
  `GET /v1/workflows/{id}/next-approver`, `POST /v1/workflows/{id}/actions`,
  `POST /v1/workflows/{id}/escalate`, `POST /v1/workflows/{id}/cancel`.
- Every approval action is checked against authorization-svc's
  `POST /v1/authorize` before being applied — fail-closed, same pattern as
  every other synchronous cross-service call in this platform.
- Idempotency (explicit doctrine requirement — "duplicate approval submission
  must not create double-state transition"): a replayed action is recognized
  by looking up the actor's *own* stage directly, not just "the current
  stage" — so a retry that arrives after the workflow has already advanced
  past that actor's stage is still correctly recognized as a no-op, not
  rejected as a wrong-approver error.
- Kafka producer: `workflow.started`, `approval.granted`, `approval.rejected`,
  `workflow.escalated`, `workflow.completed`.

## Deliberate v1 scope decisions

- **No rule engine for resolving approvers.** The spec's "resolve next
  approver" capability is implemented as a query over a chain the *caller*
  supplies at creation time. Nothing in the architecture docs specifies how
  approvers should be derived from workflow_type/amount/role — inventing that
  business logic isn't this service's call to make.
- **No consumed events in v1**, despite the spec listing `authorization.denied`,
  `policy.updated`, `authority.delegated`:
  - `authorization.denied` is now genuinely published by authorization-svc,
    but no behavior is specified anywhere for what workflow-svc should *do*
    with it — building a consumer with nothing to do would be dead
    infrastructure (same reasoning policy-svc used to defer `entity.created`).
  - `policy.updated` is published by policy-svc, same gap: no specified
    reaction.
  - `authority.delegated` isn't published by anything yet — authorization-svc
    owns `DelegatedAuthority` but doesn't emit an event on creation. Genuinely
    blocked, not a decision this service can make.
- **Single platform-wide `action_type`** (`WORKFLOW_APPROVE`) checked against
  authorization-svc for every approval, regardless of `workflow_type`. No
  per-workflow-type action codes are specified in the docs.
- **One stage per approver per workflow assumed.** If the same principal is
  listed as the approver for two stages in one chain, idempotency lookups by
  approver could resolve ambiguously. Revisit if that scenario is a real
  requirement — the docs don't mention it.

## Verified end-to-end (not just unit tests)

Booted the real image against the live compose stack (real Postgres, real
Kafka, real authorization-svc):

1. Granted `WORKFLOW_APPROVE` to two principals via authorization-svc's real
   admin API (role + permission bundle + role assignment).
2. Created a 2-stage workflow over HTTP.
3. Confirmed a principal with **no** authorization-svc grant is rejected with
   403 before the workflow's own approver logic is ever reached (proves the
   "extends authorization" integration is real, not a stub).
4. Approved stage 1, then replayed the identical request — confirmed it's a
   no-op (didn't double-advance to stage 3, which doesn't exist).
5. Approved the final stage — confirmed `workflow_status` transitioned to
   `APPROVED`, `current_stage` reset to 0, `completed_at` stamped.
6. Independently consumed the real `zoiko.workflow.events` Kafka topic and
   confirmed `workflow.started`, `approval.granted`, and `workflow.completed`
   all actually landed on the wire — not just that the write call returned
   no error.

## Bug found and fixed during this build

`SubmitAction`'s SQL had the same Postgres type-inference conflict found
earlier in obligations-svc: a single bound parameter (`$1`) used both as a
plain assignment and inside a `CASE`/`IN` comparison in the same query
confuses Postgres's type inference (`inconsistent types deduced for
parameter $1`, SQLSTATE 42P08). Fixed with an explicit `::VARCHAR` cast in
both occurrences.

## Decision capture (DL-2, 25 Nov 2026)

A workflow started for an escalated governance decision stores it (`causation_id` in the body or
`X-Causation-Id`, which must agree; default the bound signatory decision) in `workflow_instances.causation_decision_id`
(migration 000027). Every ledger record the workflow writes carries it as `causation_id` unless the action names
its own, so the decision log links the escalation to the approval that resolved it. Tests:
`TestCreateWorkflow_DL2_CausationDecision`, `TestSignatureWorkflow_CreatedFromVerifiedDecision` (handler);
`TestPgStore_DL2_LedgerRecordsCarryTheResolvedDecision` (store).

**Blocked (25 Nov 2026):** the store suite fails on this HEAD: `CreateWorkflow` as rewritten by 7a59de35
(WF-S1..S7) inserts `workflow_stages.quorum_approvers`, a column no migration creates, and other WF-S SQL names
tables that do not exist (`authorization_svc_role_holders`, `workflow_stages.tenant_id`). DL-2 fixed what it
touched (scanInstance read 33 targets for 32 columns; the instance INSERT passed 19 arguments for 18 placeholders;
migration 000025 did not parse). Store suite on a scratch DB: 33 pass / 35 fail, every failure in `CreateWorkflow`.
The user chose (25 Nov) to repair WF-S separately. The running image (18 Nov) predates WF-S and DL-2.

## Approver and requester notices (26 Nov 2026)

The person who must decide is now told a request waits on them, and the requester is told how it was decided,
with the reason (Doc 03 §9.7). No frontend change: the approver still decides on Workflows & Approvals → "My
Approvals"; the notice reaches the topbar bell and the mailbox.

- **Where.** Every transition writes its notices to `outbox_events` (destination `notification`) in its own
  transaction (`internal/store/notices.go`, called from `CreateWorkflow`, `advanceTx`, `transitionInstanceStatus`,
  `EscalateToWorkflow`, `RequestChanges`, `InvalidateWorkflow`, so the timers are covered too). A rolled-back or
  replayed command writes none. A third relay (`internal/notifyclient`) sends each to notification-svc
  `POST /v1/notifications` as `svc-workflow` with `Idempotency-Key: workflow-notice:<outbox id>` (a redelivery is a
  replay). Only 409 parks a notice; anything else retries with the outbox backoff. A notice never touches the
  decision.
- **Who hears what** (`internal/notify`, table-tested): started → stage-1 approvers; stage approved → the next
  stage's approvers and the requester (with the comment); approved / rejected → the requester (with the reason);
  reopened → stage-1 approvers and the requester; escalated → the target and the requester; expired → the requester;
  cancelled / invalidated → whoever was due to decide and the requester. Never the actor, never a `svc-*` or
  `system:` principal. SINGLE stage: its approver; QUORUM: the pool; ROLE: nobody (no named holder here; logged).
- **Channels.** Each recipient gets IN_APP (the bell, plain text) and EMAIL. notification-svc sends a free-text body
  as `text/html` as given, so the EMAIL copy is escaped HTML with the request linked (`notify.HTMLBody`): an
  approver's reason can never become markup in the requester's mailbox.
- **Config.** `NOTIFICATION_SERVICE_URL` (empty = off, no rows written), `WORKFLOW_NOTIFY_PRINCIPAL_ID` (default
  `svc-workflow`), `CONSOLE_BASE_URL` (link prefix). Compose sets all three.
- **Grant.** authorization-svc `000048_workflow_notifier`: role `SVC_WORKFLOW_NOTIFIER` for `svc-workflow` with
  `NOTIFICATION_SEND` and `IDENTITY_PRINCIPAL_READ` in every tenant (notification-svc resolves an email recipient
  from identity-context-svc as the sender; without the read every email waited RECIPIENT_UNRESOLVED, seen live).
  Same in `deployments/supabase/seed-rbac.sql` section 5.
- **Evidence.** `go test ./...` with the store suite on a scratch DB: 362 pass / 0 fail, including
  `TestPgStore_Notices_*` (10) and `TestPgStore_RLS_NoticesAsTheRuntimeRole` (NOBYPASSRLS); a mutant dropping the
  approver lookup failed 3 of them. authorization `TestWN_WorkflowNotifierProvisionedWithATenantsFirstRole` and the
  four grant tests beside it pass; 000048 up/down/up clean. Live (image from host binaries, old kept as
  `deployments-workflow-svc:pre-26nov`; notification-svc at HEAD on a scratch DB): a scratchpad e2e signed in as
  cfo@ (requester), legal.counsel@ and admin@ (approvers): 20/20, covering each bell, the reason, IN_APP+EMAIL
  delivered, the escaped email in Mailpit, a redelivered row answered as a replay, and notification-svc down → the
  workflow still starts and the notice arrives once it is back. The bell showed the items with no frontend change.
- **Open** (tracker D1-7.F25 / F26 / F27, NT-9 / NT-10): ROLE-stage holders; a link on the bell item; notification-svc's
  retry worker resolves recipients without the legal entity, so an email whose first attempt failed never succeeds;
  under `IDENTITY_VERIFY=require` notification-svc needs an mTLS peer path for `svc-workflow`.

## My Work → Tasks & Approvals (30 Nov 2026, ZS-MW-TA-001)

The personal inbox at `/admin/my-work/tasks` (spec `docs/architecture/ZoikoSuite_01_Tasks_and_Approvals_Console_Wireframe_Engineering_Spec_V1.0.docx`).
Until now an approver without platform-scope `WORKFLOW_READ` could not list the decisions waiting on them.

- **`GET /v1/workflows/mine?view=decide|requested|decided`** (`internal/handler/my_work.go`, `internal/store/my_work_store.go`).
  Rows are chosen by the caller's part in them, so no read grant is asked: decide = open, not started by the caller,
  current stage waits on them (escalation owner when named, else named approver or quorum member who has not voted;
  ROLE stages not listed); requested = started by the caller; decided = a decision transition by the caller on someone
  else's workflow. Each row has its stages with quorum pools, `last_transition`, and `my_last_action` (decided view).
  Runs under the caller's tenant (withRLS) with an explicit tenant predicate; `limit` ≤ 200, `truncated` when full.
- **Read rule.** `authorizeRead` also admits the escalation owner and a past actor (`HasActedOn`: a transition or a
  quorum vote), so Decision history opens the workflow and its evidence.
- **Request changes.** The current stage's decider (named, quorum, escalation owner, or a ROLE stage that
  authorization-svc admits) may send an open workflow back after `CheckApprovalAllowed` with the approval attributes;
  everyone else still needs `WORKFLOW_ADMINISTER`. Rationale required (400 `rationale_required`); the initiator of an
  open workflow is refused (403 `self_approval_not_allowed`); REJECTED reopen is unchanged. The store now accepts
  PENDING (it accepted only REJECTED / ESCALATED, so the console's "Request Changes" button always answered 409):
  stages reset, stage 1 again, review cycle + 1, transition PENDING → PENDING with no stage.
- **Migration 000033** `my_work_indexes`: approver, quorum-pool member, transition actor, and initiator lookups.
- **Evidence.** `go test ./...` green; store suite on a scratch DB as the NOBYPASSRLS role green twice (316 s), new
  `TestPgStore_ListMyWork_*` (5) and `TestPgStore_RequestChanges_ApproverSendsPendingBack`; mutants dropping the
  quorum-vote clause and its review-cycle match failed `..._QuorumVoterLeavesTheQueue` / `..._QuorumVoterReturnsAfterReopen`
  (votes are kept per review cycle, so a reopened workflow waits on its voters again). Handler: `TestListMyWork_*` (3),
  `TestAuthorizeRead_PastDeciderAndEscalationOwner`, `TestRequestChanges_*` (3), openapi parity. 000033 up/down/up
  clean. Live (image from host binaries, old kept as `deployments-workflow-svc:pre-30nov-ta`):
  `deployments/scripts/e2e-my-work.py` 29/29 (cfo@ requester, legal.counsel@ and admin@ approvers, hr.director@
  outsider: views, 400/401, outsider 403 and nothing listed, approve moves the row, past-decider read, request-changes
  400/403/403/200). Console: `tests/e2e/console/tasks-approvals.spec.ts` 5/5 against `next dev` :3000.
- **Open** (tracker): ROLE-stage and delegate-only items are not listed in decide; due-soon skips weekends only (no
  holiday calendar).

## Operator repair and emergency approval routed (28 Dec 2026, tracker D2-6.F30 / F31)

000026 had added the tables and store code for WF-S24 / WF-S25, but no route reached them and the code could
not have run: the emergency approval dereferenced a nil pointer before its insert and wrote `legal_entity_id`,
a column `emergency_approvals` did not have; the operator list put its cursor after `ORDER BY`; an approval
accepted any state (twice, or after a rejection); FORCE_ESCALATE / FORCE_EXPIRE were bare UPDATEs with no
transition, event, notice or ledger record; a definition could not be given `emergency_allowed` through any API.

- **Migration 000034** `operator_emergency_repair`: `emergency_approvals.legal_entity_id` (NOT NULL),
  `stage_order`, `review_cycle` and one emergency decision per stage and cycle; `operator_actions` may target an
  outbox event (`outbox_event_id`, workflow optional, CHECK one of the two), Idempotency-Key storage, rejection
  columns, and a DB CHECK that the approver is never the requester; index for parked outbox rows.
- **Routes** (`internal/handler/operator.go`, store `internal/store/operator_store.go`):
  `POST/GET /v1/operator-actions`, `GET …/{id}`, `POST …/{id}/approve`, `POST …/{id}/reject`,
  `GET /v1/outbox/parked`, `POST /v1/workflows/{id}/emergency-approve`, `GET /v1/emergency-approvals[/{id}]`.
  Operator commands need WORKFLOW_ADMINISTER at the instance's legal entity (platform scope for an outbox
  event); lists are tenant-wide reads. RETRY_TIMER, RECOMPUTE_NEXT_ACTION and REQUEUE_PARKED_EVENT run when
  asked; FORCE_ESCALATE, FORCE_EXPIRE and RELEASE_CLAIM wait for a second person. Execution runs in the same
  transaction through `transitionInstanceStatusTx` (split out of `transitionInstanceStatus`), so a forced
  escalation or expiry has its transition, `workflow.*` events, notices and ledger record.
- **Emergency approval**: authorization-svc must grant WORKFLOW_APPROVE *through* the named break-glass session
  (`authz.CheckEmergency`, basis `break_glass:session=<id>:…`, the policy-svc rule); a standing grant is 403
  `break_glass_session_required`. Only a definition with `emergency_allowed` may be decided this way, and only for
  a condition it names and that holds now (QUORUM: the stage is a quorum; TIMING: overdue or escalated). It
  decides the current stage through `advanceTx`; later stages still run; the initiator and a person who decided
  another stage are refused. A mandatory `EMERGENCY_REVIEW` work item is filed in the same transaction, and
  `SatisfyWorkItem` refuses its completion by the emergency approver (also through bulk completion).
- **Definitions** take `emergency_allowed` + `emergency_conditions` at creation (400 when allowed with none).
- **Evidence.** `go build`, `go vet` clean; `go test ./...` 20 packages ok (handler: 18 new tests in
  `operator_test.go`); store suite on a scratch DB as the NOBYPASSRLS role 95 pass / 0 fail, new
  `TestPgStore_OperatorAction_*` (3), `TestPgStore_EmergencyApproval_*` (2), `TestPgStore_DefinitionCarriesItsEmergencySettings`;
  mutant "skip the review self-completion guard" killed; 000034 down/up/down/up clean. Live (image from host
  binaries, old kept as `deployments-workflow-svc:pre-28dec`; `workflow` DB 33/33): scratchpad probe 24/24
  (cfo@ requester, admin@ operator, legal.counsel@ second person: low-risk executes, no reason 400, no grant 403,
  high-risk pending, replay 200, requester approve 403, second person executes and the trail shows it, reject,
  cursor page 2, parked list, emergency definition 201/400, initiator 403, standing grant 403, list 200).
- **Open.** The emergency happy path was not driven live: it needs a break-glass session, which needs a TOTP
  step-up (store tests cover it). The stuck-instance reconciler of F30 (flag, `workflow.stuck_detected`, open an
  OPERATIONAL case) is not built. Demo requesters hold no WORKFLOW_CANCEL, so the console's Withdraw is refused
  for them (grant decision).
