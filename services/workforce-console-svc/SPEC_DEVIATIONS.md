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

## Not built (needs an owner decision or another service)

- **HR to Payroll handoff** (`POST /v1/workforce/handoffs`, AT-14, journey J06): needs D01 (system of record and HR to Payroll ownership boundary) and a payroll-side consumer acknowledgement.
- **Onboarding checklist items** (AT-10): the console reads "Not read here" for contract documents, policy acknowledgement and payroll handoff. Needs D02 and D04 (what counts as mandatory per entity or country).
- **Delegation and separation-of-duties preview for leave decisions** (AT-06, AT-07): the decision itself stays in leave-absence-svc; needs D04 (delegation matrix) and D05 (leave balance source).
- **Entity switcher** (AT-03): the demo session has one legal entity; the service already scopes everything by entity.
- **Notifications** (F11), **step-up assurance**, **export approvals** (AT-09).
- **`WORKFORCE_ACTION_VIEW_PRIVILEGED` is deliberately not seeded**: who may read privileged HR content is the owner's decision. Until it is granted those fields stay redacted.

## Running it

- Unit: `go test ./...`
- Real Postgres (embedded, as an unprivileged role so row level security is actually exercised): `go test -tags=integration -count=1 -timeout=400s ./internal/store/ ./internal/e2e/`
- Serve the real register on `:8193` for the console without the stack: `WF_SERVE=1 go test -tags=integration -count=1 -run TestServeForConsole -timeout=0 ./internal/e2e/` (every authorization granted); then in the frontend `WF_LIVE=1 npx vitest run lib/api/workforce.live.test.ts`.
- Port **8193**, database `workforce_console`, topic `zoiko.workforce-console.events`. Authorization actions are seeded in `deployments/scripts/seed-demo-rbac.ps1` (`WORKFORCE_CONSOLE_OPERATOR`, `WORKFORCE_CONSOLE_VERIFIER`).

## Deployment status (verified 5 Dec 2026)

Built into an image and running in the compose stack (`docker compose up -d --no-deps workforce-console-svc`), healthy on `:8193`.

- **Database on an existing volume.** `init-db.sh` only runs on a fresh volume, so on a volume created before this service the database must be added by hand: create `workforce_console`, apply `deployments/migrations/000001_initial_schema.up.sql`, then grant `zoiko_app` the same privileges as the `init-db.sh` loop.
- **Authz seed.** `deployments/scripts/seed-demo-rbac.ps1` grants all six `WORKFORCE_ACTION_*` actions to the demo principal (GRANTED in its own verification). `WORKFORCE_ACTION_VIEW_PRIVILEGED` is still not seeded. The script's last check, `ROLE_MANAGE` for `svc-identity-context`, fails independently of this service (it verifies a grant that access-control-svc migration 000061 provisions).
- **Contract.** `WF_LIVE=1 npx vitest run lib/api/workforce.live.test.ts` (frontend) passes against the container with the real authorization-svc.
- **Sync.** `WF_LIVE=1 npx vitest run lib/api/workforce.sync.live.test.ts` reads the real employee-master, leave-absence, workforce-compliance and workflow services, registers what is open, and a second pass registers nothing. Only work-eligibility alerts become actions; other alert categories are ignored by design.
- **Page.** `/admin/hr` on the running console, signed in, renders the register rows with `incomplete: false`.
- **Events.** Registration and transition events reach `zoiko.workforce-console.events` (checked on the broker); they carry identifiers and states only.
- **Docker Desktop caveat.** After Docker Desktop restarts, containers can come up with their host ports configured but not published (symptom: a service "unreachable" from the console while healthy in `docker ps`). `docker restart <service>` republishes the port.
- **Not exercised:** clicking the controls in a browser as a second signed-in person. The same commands are covered at the client and HTTP level (two principals, separation of duties, stale version, replay).
