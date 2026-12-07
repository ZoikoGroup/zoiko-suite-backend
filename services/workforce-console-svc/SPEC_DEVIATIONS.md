# workforce-console-svc: spec status and deviations

Source: `ZS-PP-HR-020-R` Dashboard 20, HR & Workforce Console, Reconstruction V2.0 (2 Dec 2026), at `c:\dev\ui-specification\`. The spec states that its endpoints and states are **proposals pending reconciliation** (decisions D01 to D06, gates G0 to G5). This service implements the register part of section 08 under that caveat.

Home chosen by the owner on 5 Dec 2026: a **new service** (not an extension of employee-master-svc), so the register and its receipts do not mix into the employee source of truth (spec D01, "ownership boundary").

## What it owns

The register of workforce actions and their decision receipts. Source records stay with their owning services (employees, leave requests, compliance alerts, HR cases) and are linked by `source_service` + `source_ref`. No title, name, reason or finding is copied out of a source service; the employee is a UUID link.

## Implemented (spec section, test)

| Spec | What | Evidence |
|---|---|---|
| 05 state machine | OPEN, IN_PROGRESS, WAITING_REVIEW, BLOCKED, COMPLETED, CANCELLED and the exact edge table; guards: assignee starts, evidence before review, reason on every move except start and submit, independent verifier | `internal/domain` tests; store and e2e tests |
| 05 invariants | `expected_version` on every command (409 on stale, nothing overwritten); idempotency key on every write (replay returns the original receipt; a key reused for another command is 422); overdue is **derived** in SQL from `due_at` and the action's own IANA zone and never written to the state (AT-12, AT-13, AT-15) | store tests on real Postgres |
| 05 immutable evidence | one receipt per registration, assignment and transition, written in the same transaction as the change; a trigger refuses UPDATE, DELETE and TRUNCATE; policy version stamped on each (AT-22) | `TestReceiptsAreAppendOnly` |
| 06 SoD and grants | the verifier must differ from the actor who submitted for review; working an action, verifying it, cancelling it, assigning it, registering it and reading privileged records are **separate** authorization actions | domain, handler and e2e tests |
| 07 data dictionary | tenant and entity scope on every row, `due_at` + `timezone`, `privacy_class`, `evidence_refs`, `decision_receipt` | migration 000001 |
| 08 API | `GET /v1/workforce/summary` (ETag, 304), `GET /v1/workforce/actions` (keyset cursor, server-side filters, aggregate count), `GET .../actions/{id}` (permitted actions, audit excerpt), `POST .../transition`, `GET .../actions/{id}/audit` (cursor) | handler tests; HTTP e2e |
| 08 patterns | outbox: events are written in the change's transaction and delivered by a relay; a broker outage delays, never loses | `TestEventsAreWrittenWithTheChange...`, `TestFailedPublishKeepsEvents` |
| 09 privacy | privileged records are redacted (title, employee link, source ref, evidence, receipt reasons) unless the caller holds `WORKFORCE_ACTION_VIEW_PRIVILEGED`; error bodies carry fixed domain text only; events carry identifiers and states only (AT-16) | handler tests |
| 10 AT-01, 02, 12, 13, 15, 16, 22 | tenant isolation through FORCE row level security (tested as a non-superuser role); entity authorised on every read and per entity in the summary | store and e2e tests |

## Deviations and additions (all deliberate)

1. **`POST /v1/workforce/actions` and `POST .../assign` are not in the spec.** The spec lists no way to create or assign an action, yet its OPEN to IN_PROGRESS guard needs an assigned actor. Both are idempotent and receipted. Registration is idempotent on `(tenant, action_type, source_ref)`.
2. **The summary counts the register only.** The spec's summary also has workforce population counts; those come from employee-master-svc and the console computes them there. The response says so in `denominator_note`.
3. **`entity_id` is required on the list** and `entity_ids` on the summary: the service scopes every read to authorised entities. A forbidden entity refuses the whole summary request instead of being dropped, so totals never quietly cover less than was asked for.
4. **Due dates for HR cases are a console policy**, not a service SLA (workflow-svc cases carry no due date). The console labels this.
5. **`LIFECYCLE` action type** is accepted and stored but nothing registers it yet.

## HR to Payroll handoff (built 5 Dec 2026; spec J06, AT-14; owner decision D01)

employee-master-svc stays the HR system of record. A completed action is published to Payroll as an event; Payroll answers. HR completion and Payroll's answer are **separate facts**: the action stays COMPLETED whatever Payroll says, and the handoff has its own state.

| Spec | What | Evidence |
|---|---|---|
| 08 `POST /v1/workforce/handoffs` | Hands off a COMPLETED onboarding, leave or lifecycle action that names an employee. Bound to the completion receipt (`source_event_id`), so Payroll is never sent something HR did not decide. `version` is the action's version (stale = 409). One handoff per action and destination (second = 409 `handoff_exists`). | store, e2e |
| AT-14 | States PENDING, ACKNOWLEDGED, REJECTED. PENDING until Payroll answers (nothing implied complete). A rejection carries a fixed reason code (never free text) and is retried with `POST .../retry` (attempt + 1, announced afresh). ACKNOWLEDGED is final. | store, e2e, live |
| AT-13, AT-22 | Idempotent on the request key (replay returns the original receipt; a key reused for another command is 422). Append-only handoff receipts (trigger), written in the change's transaction. | store |
| 06 | Separate grants: `WORKFORCE_HANDOFF_CREATE` (ask, retry), `WORKFORCE_HANDOFF_VIEW`, `WORKFORCE_HANDOFF_ACKNOWLEDGE` (answer). The requester cannot answer their own handoff, whatever they hold. The demo HR principals do not hold ACKNOWLEDGE (the seed checks it). | handler, e2e, seed |
| 09 | Events (`workforce.handoff.requested/acknowledged/rejected`) carry identifiers and states only; the employee is a UUID. A PRIVILEGED handoff hides the employee link unless the caller holds `WORKFORCE_ACTION_VIEW_PRIVILEGED`. | store, handler |

Payroll side, in `payroll-run-svc/internal/workforcehandoff`: a Kafka consumer group reads `zoiko.workforce-console.events`, runs payroll's existing WFP-01 worker-context check (employee-master-svc) for the worker, entity and date, and answers over HTTP as the service identity `payroll-run-svc` (ACCEPTED with a fixed reference, or REJECTED with the check's reason code if it is already a code, else `WORKER_CONTEXT_INVALID`). It commits a message only after the answer is recorded or is provably stale, and retries with backoff when the check or the grant is unavailable, so a handoff is never answered from a guess and never dropped. Acknowledging changes no payroll data and no HR record.

Verified through the real stack: Kafka, payroll's check against employee-master-svc, the real authorization-svc, in the browser (a click on "Hand off to Payroll", Payroll's answer appearing without a reload) and by `WF_LIVE=1 npx vitest run lib/api/workforce.handoff.live.test.ts`.

Handoff deviations: **only PAYROLL is accepted as a destination.** The spec also names time consumers; no ZoikoTime service exists in this stack, so any other destination is refused (400) rather than silently dropped. Acknowledging means "received, and this worker is payable here"; it is not a payroll change.

### Operating the Payroll consumer (added 7 Dec 2026)

payroll-run-svc serves these on its `/metrics` (Prometheus):

| Metric | Meaning |
|---|---|
| `workforce_handoff_messages_total{outcome}` | Messages handled, by fixed outcome: `accepted`, `rejected` (answer recorded), `stale`, `refused` (register refused the answer; skipped, handoff stays PENDING), `retry_check` (worker check unavailable), `retry_answer` (answer could not be recorded), `skipped` (other event types on the shared topic, unreadable or incomplete). Every outcome exists from start, so "none yet" is 0. Labels never carry a handoff id, worker or entity. |
| `workforce_handoff_stuck` | 1 while the consumer is retrying one request it cannot answer, else 0. |
| `workforce_handoff_stuck_seconds` | How long that request has been retried; 0 when none is. |

**Why a stuck request matters:** the consumer answers in order and never drops a handoff, so one request that cannot be answered blocks the ones behind it. After `StuckAfter` (5 minutes) each retry logs at error level: `a handoff request has been stuck and needs attention`, with the `handoff_id` and `stuck_for`. That is the "stuck message view": find the handoff id in that log line, then read it in the console (Payroll handoff panel) or `GET /v1/workforce/handoffs/{id}`. Typical causes: employee-master-svc down (`retry_check`), or the `WORKFORCE_HANDOFF_ACKNOWLEDGE` grant missing for `payroll-run-svc` (`retry_answer`). A suggested alert: `workforce_handoff_stuck_seconds > 300`. No alert rule is shipped; there is no alerting config for this service in the repo.

Verified live on 7 Dec 2026: after one real handoff the counters read accepted 1, rejected 2 (a rejection and its retry), and the stuck gauges read 0.

## Mandatory onboarding prerequisite: identity and eligibility (built 7 Dec 2026; AT-10, decision D04)

Of the four onboarding items D04 made mandatory, this is the one the stack can read, so it is the one enforced.

| Spec | What | Evidence |
|---|---|---|
| AT-10 | An ONBOARDING action that names an employee cannot be submitted for review (IN_PROGRESS to WAITING_REVIEW) or completed (to COMPLETED) while that worker has an open work-eligibility alert. Refused `422 prerequisites_unmet`; nothing is recorded. Starting, blocking, reopening and cancelling are never held. Both guarded moves are checked because an alert can be raised between submission and verification. | domain, handler, live |
| Fail closed | If workforce-compliance-svc cannot be read the move is refused `503 prerequisites_unavailable`. Unknown is never "met". | handler, client tests; live run refused the move with the service stopped |
| 09 privacy | The refusal bodies are fixed text. The compliance read returns a count to the handler; no alert, category, message or name is passed on or logged. | handler test |

Implementation: `internal/eligibility` (HTTP read of `GET /v1/compliance/alerts?legal_entity_id=`, made as the service identity `workforce-console-svc`, filtered to the worker, unresolved, category matching WORK_AUTH|VISA|RIGHT_TO_WORK|I9|ELIGIB), `handler/eligibility.go` (the guard, after authorization and before the store), `domain.NeedsEligibilityCheck`. Config: `COMPLIANCE_SERVICE_URL`, `ELIGIBILITY_PRINCIPAL_ID` (set in compose). Verified: `WF_LIVE=1 npx vitest run lib/api/workforce.prereq.live.test.ts` (frontend; plants and resolves a real alert via `docker exec`).

Limits, stated plainly:
- **The check is not in the locking transaction.** It runs just before the move, so an alert raised in that gap is missed for that one move. The second check at completion narrows it; it does not close it.
- **The category rule exists twice** (this service and the console's checklist). The server is the authority; the console only labels.
- **workforce-compliance-svc's `GET /v1/compliance/alerts` makes no authorization check at all** (it only filters by entity). That predates this work and I did not change it; it is why this read needs no grant. It is worth fixing in that service.
- Only registered onboarding actions are guarded. A derived row that is not in the register has no transition to guard.
- The other three mandatory items are not enforced (see the list below).

## D04 decisions (Yash, 7 Dec 2026) and what they leave open

Decision D04 is "manager/delegate decision matrix, escalation deadlines and exceptions" (HR/Policy). Answered:

| Question | Decision |
|---|---|
| Who may decide a pending leave request | The line manager **or** an HR specialist (manager for direct reports; HR within their entity). |
| Source of a delegate's authority (AT-07) | authorization-svc delegated authorities (scoped by entity, period and action type). No second HR-held list. |
| Escalation of an undecided leave request | **Before the leave starts**: escalate when the start date is near. The number of working days before the start was **not** given. |
| Mandatory onboarding items (AT-10) | All four: identity & eligibility clear, contract documents, policy acknowledgement, payroll handoff acknowledged. |

**Not yet buildable, found while applying them (only the identity and eligibility item above is built):**
- **"Payroll handoff acknowledged" cannot be a pre-completion block.** The handoff is only offered once the action is COMPLETED, so requiring it before completion is circular. It is either a post-completion item ("onboarding fully closed") or the handoff rule has to change.
- **Contract documents and policy acknowledgement have no source the console reads.** The decision says they are mandatory, not which service holds them.
- **Escalation needs the number of working days before the start**, and who it escalates to.
- **"Line manager" cannot be resolved to a person.** employee-master-svc records `manager_employee_id`, but nothing links an employee to a signed-in principal, so "this approver is the employee's line manager" cannot be computed (same gap as the separation-of-duties line).

## In-app notifications and escalation of undecided leave (built 7 Dec 2026; spec F11, decision D04)

Owner decisions (Yash, 7 Dec 2026): escalate **2 working days before the leave starts**, to **one configured HR contact**; notify on **a rejected handoff** (to whoever requested the handoff) and on **a leave escalation** (to the escalation contact). Not chosen, so not built: "action overdue" to the assignee and "review requested".

How it works
- Notices go through a transactional outbox, `workforce_notifications` (migration 000003), written in the same transaction as the change that causes them. A relay sends them to notification-svc (`POST /v1/notifications`, IN_APP) with an idempotency key, retries with back-off and gives up after 20 attempts (the row keeps the last error). Delivery is judged by the notice's `status`, not the HTTP code, because notification-svc answers 201 even when delivery failed.
- A rejected handoff enqueues one notice for `requested_by` when Payroll's rejection is recorded. A retry that is rejected again notices again (the key includes the attempt).
- A sweeper (every 10 min, `ESCALATION_INTERVAL_SECS`) finds register LEAVE actions that are not finished, have a due date and an employee, and start within the horizon. For each it reads the leave request from leave-absence-svc; only a request still SUBMITTED is escalated. One escalation per action, ever (key `leave-escalation:<action>`), so restarts and repeated sweeps do not repeat it.
- Notice text is fixed wording with ids, codes and dates only. No names, reasons or other personal data are put in a notice.

Verified live on 7 Dec 2026 (local stack): a SUBMITTED request starting 9 Dec was escalated once and reached the HR contact's IN_APP inbox; a re-sent handoff that Payroll rejected (WORKER_NOT_FOUND, attempt 3) reached the requester and showed as "1 unread" in the console bell; a restart did not escalate again.

Limits to know
- **Working days ignore public holidays.** The count skips Saturday and Sunday only; there is no holiday calendar source yet. The candidate query is deliberately generous and the caller applies the rule.
- **One tenant, one recipient.** The sweeper runs only when `ESCALATION_TENANT_ID` and `ESCALATION_PRINCIPAL_ID` are both set; otherwise the service logs that it is off. The compose file sets the demo tenant and the demo HR director; set your own per environment. Several tenants or per-entity contacts need a recipient table (a follow-up decision).
- **Grant per legal entity.** `workforce-console-svc` needs `NOTIFICATION_SEND` on each legal entity it notifies for. The seed grants it through role WORKFORCE_NOTIFIER on the demo entity; a new entity needs the same grant.
- **The leave read** uses the escalation contact's tenant and the service identity; a request leave-absence-svc cannot read is counted as "unreadable" in the sweep log and tried again next sweep.
- The recipient is a principal id. A handoff requested by a service principal gets a notice nobody reads.

## Not built (needs an owner decision or another service)

- **Onboarding checklist items** (AT-10): the console reads "Not read here" for contract documents, policy acknowledgement and payroll handoff. Needs D02 and D04 (what counts as mandatory per entity or country).
- **Leave decision preview** (F07, AT-06, AT-07): a read-only "Decision preview" in the console's action drawer (built 7 Dec 2026) shows the leave request's status and the held hours and balance from leave-absence-svc (decision D05). The decision itself stays in leave-absence-svc. Two lines are shown as **not read, deliberately**, never as passed:
  - *Requester is not the approver* (AT-06). Nothing links a signed-in person (principal) to an employee (employee-master-svc has no principal field) and a leave request records no submitter, so the check cannot be computed. leave-absence-svc does not enforce it either: it checks only the approve grant, and authorization-svc applies own-object separation of duties only when the caller names the object's owner, which leave-absence-svc does not. **This is a gap in the owning service, not in the console.** Closing it needs an employee-to-principal link and a recorded submitter.
  - *Delegation* (AT-07): the delegation matrix is open decision D04.
  The balance read needs `LEAVE_BALANCE_VIEW`, which the demo seed does not grant, so locally the line reads "You may not read this balance" (the 403 is shown for what it is, not as a zero).
- **Entity switcher** (AT-03): **not built, and not just a missing second entity.** The session carries one legal entity bound into its signed envelope, and nothing in the stack lists the entities a person may use. A switcher is a platform session change (a re-signed envelope for the chosen entity, validated server-side against the person's assignments), not an HR console feature. This console already scopes every read and the register to `identity.legalEntityId`.
- **Notifications** (F11): notification-svc exists (IN_APP is real delivery; EMAIL means a provider accepted it) but nothing in the HR console sends through it, and a producer would send to real people, so it needs a decision on recipients, channel and which events (due date, escalation, handoff, review). **Step-up assurance:** no HR action in the spec's flows requires it yet. **Export approvals** (AT-09): the HR console has no export; the only export flow is audit events in reporting-orchestration-svc, so there is nothing here to gate yet.
- **`WORKFORCE_ACTION_VIEW_PRIVILEGED` is deliberately not seeded**: who may read privileged HR content is the owner's decision. Until it is granted those fields stay redacted.

## Running it

- Unit: `go test ./...`
- Real Postgres (embedded, as an unprivileged role so row level security is actually exercised): `go test -tags=integration -count=1 -timeout=400s ./internal/store/ ./internal/e2e/`
- Serve the real register on `:8193` for the console without the stack: `WF_SERVE=1 go test -tags=integration -count=1 -run TestServeForConsole -timeout=0 ./internal/e2e/` (every authorization granted); then in the frontend `WF_LIVE=1 npx vitest run lib/api/workforce.live.test.ts`.
- Port **8193**, database `workforce_console`, topic `zoiko.workforce-console.events`. Authorization actions are seeded in `deployments/scripts/seed-demo-rbac.ps1` (`WORKFORCE_CONSOLE_OPERATOR`, `WORKFORCE_CONSOLE_VERIFIER`).

## Deployment status (verified 5 Dec 2026)

Built into an image and running in the compose stack (`docker compose up -d --no-deps workforce-console-svc`), healthy on `:8193`.

- **Database on an existing volume.** `init-db.sh` only runs on a fresh volume, so on a volume created before this service the database must be added by hand: create `workforce_console`, apply `deployments/migrations/000001_initial_schema.up.sql`, then grant `zoiko_app` the same privileges as the `init-db.sh` loop. Later migrations (000002, the handoff) are applied the same way, by hand, on such a volume; a fresh volume gets all of them from `init-db.sh`.
- **Authz seed.** `deployments/scripts/seed-demo-rbac.ps1` grants all six `WORKFORCE_ACTION_*` actions to the demo principal (GRANTED in its own verification). `WORKFORCE_ACTION_VIEW_PRIVILEGED` is still not seeded. The script's last check, `ROLE_MANAGE` for `svc-identity-context`, fails independently of this service (it verifies a grant that access-control-svc migration 000061 provisions).
- **Handoff grants.** The seed gives the demo principals `WORKFORCE_HANDOFF_VIEW` and `_CREATE` and gives the service identity `payroll-run-svc` `WORKFORCE_HANDOFF_ACKNOWLEDGE` plus the read-only `WFP_FINANCIAL_PROFILE_VIEW` its worker check needs. It verifies the demo principals do NOT hold ACKNOWLEDGE.
- **Contract.** `WF_LIVE=1 npx vitest run lib/api/workforce.live.test.ts` (frontend) passes against the container with the real authorization-svc.
- **Sync.** `WF_LIVE=1 npx vitest run lib/api/workforce.sync.live.test.ts` reads the real employee-master, leave-absence, workforce-compliance and workflow services, registers what is open, and a second pass registers nothing. Only work-eligibility alerts become actions; other alert categories are ignored by design.
- **Page.** `/admin/hr` on the running console, signed in, renders the register rows with `incomplete: false`.
- **Events.** Registration and transition events reach `zoiko.workforce-console.events` (checked on the broker); they carry identifiers and states only.
- **Docker Desktop caveat.** After Docker Desktop restarts, containers can come up with their host ports configured but not published (symptom: a service "unreachable" from the console while healthy in `docker ps`). `docker restart <service>` republishes the port.
- **Not exercised:** clicking the controls in a browser as a second signed-in person. The same commands are covered at the client and HTTP level (two principals, separation of duties, stale version, replay).
