# delegated-authority-svc — implementation progress

## 30 Dec 2026 — approval-bound delegation (DA-4), on-behalf path live (DA-3), delegator limit live (F05), identity `require` (F08)

The four rows left open on 29 Dec were closed and proved live. No row of D1-8 is open.

**Approval-bound delegation (Doc 03 §9.3, DA-4).** The deployment names in
`APPROVAL_BOUND_ACTIONS` the action types whose delegation needs a second human
beyond the delegator. Compose binds `CONTRACT_ACTIVATE`, `CONTRACT_TERMINATE`,
`PAYMENT_RELEASE`, `TREASURY_TRANSFER_AUTHORIZE`, `TREASURY_TRANSFER_EXECUTE` and
`BANK_ACCOUNT_CLOSE` (binding commitments, money movement, account closure); the
governance owners change the list through change control. For those:

| Step | Route | Rule |
|---|---|---|
| Create | `POST /v1/delegations` | Always PROPOSED with `workflow_bound: true`, even for the delegator's own authority. Nothing is published. |
| Ask | `POST /{id}/request-approval` | Opens a single-stage `DELEGATION_APPROVAL` approval in workflow-svc (subject `delegation_grant`/id) as the caller. The approver is not the maker, delegator or delegate and holds the action in their own right (checked here, and again at activation). The caller is the delegator, the maker or a `DELEGATION_ADMINISTER` holder, never the delegate. History `APPROVAL_REQUESTED`. One open approval at a time; a rejected one may be replaced. |
| Record | `POST /{id}/activate` | Reads the workflow as the caller: APPROVED, bound to this grant, decided by an independent person who holds the action. ACTIVE with `approval_method` `WORKFLOW_APPROVAL` and the decider as `approved_by_principal_id`. Otherwise `workflow_approval_required` or `approval_not_valid`, both recorded as refusals. workflow-svc down fails closed (503). |
| Extend | `POST /{id}/extend` | Refused `workflow_approval_required`: the approval covered the window asked for; a longer one is a new delegation. |
| Policy | `GET /approval-policy` | The bound list, the approver rule, whether workflow-svc is configured. |

Migration 000014 adds `workflow_bound`, `approval_workflow_id`,
`approval_workflow_approver_id`, the `WORKFLOW_APPROVAL` method (CHECK: a workflow
and an approver independent of the three parties), "a bound grant takes no other
approval method", the `APPROVAL_REQUESTED` history transition and two refusal
reasons. The binding is fixed when the grant is created: adding an action to the
list later does not re-bind proposals already open. openapi 1.4.0 (15 routes per
mount).

**On-behalf path live (DA-3).** `seed-demo-rbac.ps1` grants `DELEGATION_ADMINISTER`
(role `DELEGATION_ADMINISTRATOR`, demo entity only) to admin@ and legal.counsel@
(the user's go-ahead, 30 Dec). Live: admin@ proposes legal.counsel@ → hr; the maker,
the delegate and cfo@ are refused; the delegator approves (DELEGATOR_APPROVAL);
admin@ proposes cfo@ → hr (ENTITY_READ) and legal.counsel@ approves as second
administrator (ADMINISTRATOR_APPROVAL); the maker cannot extend alone.

**Delegator limit live (F05).** A demo authority limit (1,000,000.00 USD on admin@'s
`CONTRACT_SUBMIT_FOR_APPROVAL`, made by legal.counsel@, approved by seed.admin@ in
authorization-svc). A 2,000,000.00 ceiling is refused `delegator_exceeds_limit` and
listed; a 500,000.00 grant is accepted, and authorization-svc lets the delegate act
for 400,000 but not 700,000 (the delegated ceiling) nor 1,500,000.

**Identity `require` (F08, X5 for this service).** Compose
`DELEGATED_AUTHORITY_IDENTITY_VERIFY` defaults to `require`: no service calls this
one over HTTP, and the console and the e2e send the signed envelope on every call.
A bare-header call and a forged envelope are 401; a header that disagrees with the
envelope is 403 `identity_mismatch` / `tenant_scope_mismatch`. `audit.sh` detects
the gate: under `require` it checks the gate and skips its bare-header sections 4,
7 and 8 (the signed e2e covers them); run it against a warn instance to exercise
them.

**Evidence.** `e2e-delegated-authority-deps.py` 165/0 (new sections identity,
onbehalf, limit, workflow); unit 112/0; store suite 31/0 on a scratch DB as
NOBYPASSRLS; 5/5 mutants killed; `audit.sh` 99/0 under `require`, 108/0 against a
warn instance; console `delegations.spec.ts` 9/9 and a 28-check UI walk on
`next start`. Image from host binaries, rollback `deployments-delegated-authority-svc:pre-30dec`.

## 29 Dec 2026 — evidence reads, live dependency E2E (DA-2), console routing

The service recorded three kinds of fact it never let anybody read. All three
are now served, scoped exactly like `GET /v1/delegations` (with
`legal_entity_id` the caller needs `DELEGATION_VIEW` on it; without one the
answer is the caller's own; naming somebody else without an entity is 403).
Every route is mounted under `/v1/delegations` and `/v1/iam/delegations`.

| Route | What it answers | Why it matters |
|---|---|---|
| `GET /{id}/history` | Every transition of one grant, oldest first, from the append-only `delegation_history` (000010): version, window, actor, reason. Read like the grant (a party, or `DELEGATION_VIEW`); anyone else gets 404, as for a missing id. | The grant row keeps only the latest of each step, so a resume, an extension or a second suspension left no readable trace. Doc 04 §22: history replayable. |
| `GET /history` | The register's event log, newest first; `?transition=`; keyset cursor (`X-Next-Cursor`), `offset` refused. | The console's Audit events tab was reconstructed from grant fields and missed resumes and extensions. |
| `GET /refusals` | Refused attempts (`refused_escalations`), newest first; `?refusal_reason=` (12-value vocabulary, unknown is 400), `?caller_/delegator_/delegate_principal_id`; self scope = the caller's own attempts plus those naming the caller as delegator. | Doc 04 §6.3: "denials are as important as grants". The table had a writer and no reader. |
| `GET /summary` | The register in figures, counted by the database: by status, in force, scheduled, expiring within `?expiring_within_days` (1–90, default 7), awaiting approval, live on-behalf, live capped, live per action, refusals over 30 days. Window-aware. | The console paged up to 500 rows to count; the tracker's KPI spec asked for this route. |

Code: `internal/handler/evidence.go`, `internal/store/evidence_reads.go`,
domain types in `internal/domain/types.go`; openapi 1.3.0 documents all eight
operations (router-parity test passes, 13 routes per mount). No migration: the
tables, RLS and grants already existed.

Proof (all re-run in this session):

- Unit: 97 pass (`TestEvidence_*` ×5 new); store suite on a scratch DB as a
  NOSUPERUSER NOBYPASSRLS role: 28 pass / 0 fail (3 new: history in version
  order with keyset pages and RLS, refusals scoped and paged, summary counts).
- Mutants killed 4/4: named-principal refusal dropped; self scope not narrowed;
  history view check skipped; history refusal answered 403 (existence leak).
- Live `deployments/scripts/e2e-delegated-authority-deps.py` (new, DA-2):
  **115 pass / 0 fail** with real envelope logins (admin@ delegator, legal.counsel@
  entity viewer, hr.director@ delegate). Covers create + 11 refusals,
  Idempotency-Key replay and mismatch, `correlation_reused`, overlap, capped
  grant; projection into authorization-svc (hr is GRANTED on delegation, DENIED
  again on suspend / revoke / expiry); identity-context-svc ending the delegate's
  sessions on `authority.suspended` / `.revoked` / `.expired`; reads, cursor,
  `as_of`, explain, IAM alias; lifecycle with 428/412/403/409; the
  propose → delegator-approve path; the four evidence reads (summary totals equal
  the register rows); the background expiry sweep with `expired_at = effective_to`.
- `scripts/audit.sh` (SKIP_FE=1): **106 / 0**. Four checks were stale and are
  fixed: `ecode` read the legacy `error_code` (the service answers API-2 `code`),
  the route count was 4 (now 13), three probe bodies lacked the required
  `reason`, and the expiry probe seeded an ACTIVE row without the approval
  evidence 000010 requires.
- Image rebuilt from host binaries over `deployments-delegated-authority-svc:latest`
  (rollback `:pre-29dec`, build dir `.cache/da-img`).

Console (`/admin/delegations`, frontend): the drawer's Audit history pane and
the Audit events tab read the service history; new "Refused attempts" tab; the
guardrail panel shows the 30-day refused figure; header "Explain a chain"
(ExplainDelegationChain now, or the grants in force at a past instant via
`as_of`); register reads follow the cursor (5 × 500 per scope) and the summary
flags a short read. Console spec `delegations.spec.ts` 8/8, UI walk 27/0.

Still open: the on-behalf path (`DELEGATION_ADMINISTER` → PROPOSED →
`ADMINISTRATOR_APPROVAL`) is proved by unit tests and by its live refusals only —
nobody holds `DELEGATION_ADMINISTER` locally, and granting it needs the owner's
OK. The delegator's own authority limit (F05) has no demo `authority_limits` row
to exercise live. `IDENTITY_VERIFY` stays `warn` in compose (estate-wide X5).
No workflow approval step (see "Not done"). *All four closed on 30 Dec 2026 (section above).*

## 6 Oct 2026 — independent re-audit: three defects in the 5 Oct remediation, fixed

The 5 Oct "23 of 23" was 20 of 23 in fact. Detail in
`docs/audit_files/Identity, Scope & Foundation-audit-2026-09-23.md`, section 8/9, "Re-audit, 6 October 2026".

- `authority.expired` carried no `version`, so authorization-svc's replay guard discarded every
  expiry. Every event now carries `version`, `effective_at` and `recorded_at` (asyncapi 1.2.0).
- The maker of an on-behalf grant could extend or resume it alone. Extend and resume now apply
  activation's segregation (`approval_not_segregated`).
- An uncapped delegation escaped the delegator's own authority limit at decision time. Fixed in
  authorization-svc: the delegator's limits apply to every delegation-based decision.

106 tests (0 skip) here, 388 in authorization-svc. Live: `live_lifecycle_check.py` 20/20 (delegates
now unique per run), `live_kafka_projection_check.py` 22/22.

**Second pass, same day: four more.** A reused correlation_id naming another delegate returned the
first grant as a 200 replay (now 409 `correlation_reused`); a delegator with no limit could not
delegate a CAPPED grant (limit no longer required); re-delegating authority held only by delegation
is refused (403 `delegator_authority_delegated`, migration 000011); GET by id no longer reveals which
ids exist, and parties may read their own grant. Every event carries `evidence_ref`. The true 5 Oct
state was 19/23 (83%). Now 109 tests (0 skip); live lifecycle 24/24, Kafka 23/23.

Tracked against `docs/architecture/03-microservices.md` §9.3 and the data-model
rules in `docs/architecture/04-data-model.md` §6.3. There is no dedicated
`ZS-SVC-*` specification document for this service — §9.3 is four lines, and
most of what this register has to get right follows from those four lines plus
the estate-wide invariants rather than from a detailed spec.

Last updated: 2026-09-22.

---

## §9.3, clause by clause

| Clause | Status | Evidence |
|---|---|---|
| "Time-bound" | **Done** | `effective_from`/`effective_to` required; a window with no positive duration is refused `invalid_time_window`. Expiry is enforced by a background sweeper, not by trusting the reader — see below. |
| "Scope-bound" | **Done** | Every grant is bound to one `legal_entity_id` and one `action_type`. There is no "all actions" or "all entities" form. |
| "Approval-bound" | **Done** (30 Dec 2026) | Creation is gated on a live authorization decision, administered creation needs `DELEGATION_ADMINISTER` and a second approver, and the action types in `APPROVAL_BOUND_ACTIONS` are activated only through an APPROVED workflow-svc approval by an independent person who holds the action (DA-4, see the 30 Dec section). |
| "Delegated authority must never exceed the delegator's own authority" | **Done** | `CheckAllowed` on the **delegator**, for the exact `action_type`, against authorization-svc at creation time. Never trusted from the request body. `TestCreateDelegation_DelegatorLacksAuthority`; audit §7. |
| Publishes `authority.delegated` | **Done** | Through the transactional outbox. audit §6, §11. |
| Publishes `authority.revoked` | **Done** | Through the outbox, in the same transaction as the status change. |
| Publishes `authority.expired` | **Done** | Background sweeper across all tenants; enqueued in the transaction that flips the row. audit §9, §10. |

## Doc 04 §6.3 modelling rules

| Rule | Status | Note |
|---|---|---|
| "Delegated authority must be effective-dated" | **Done** | Both ends required and validated. |
| "Access decisions are evidence and must not be ephemeral" | **Done** | Nothing is hard-deleted; `ACTIVE` → `REVOKED`/`EXPIRED` are both terminal and both retain the row. This is also why `expired_at` was corrected — see below. |
| "Denials are as important as grants from an evidential standpoint" | **Partial** | Refusals are counted by decision in Prometheus and logged, but there is no durable per-refusal evidence row in this service's own tables. authorization-svc records its own decisions; a refusal this service makes *before* calling it (self-dealing, delegator mismatch) exists only in logs and metrics. See "Not done". |

---

## Gaps closed in this pass (2026-09-22)

| Gap | Where it was | Status |
|---|---|---|
| **Expiry waited for somebody to read the register.** `ExpireDue` ran only from the three HTTP handlers and was tenant-scoped, so a tenant whose register nobody opened expired nothing at all — indefinitely. Its delegates kept authority past their window and `authority.expired` was never published, so identity-context-svc was never told to end their sessions. | `internal/handler/handler.go` (read-path only), `internal/store/pg_store.go` | **Done** — `internal/expiry` sweeps every tenant every `EXPIRY_SWEEP_INTERVAL` (30s). Proved live in audit §10: a grant seeded in a tenant nothing reads is expired with no request made. |
| **`expired_at` recorded when the sweep noticed, not when the authority ended.** A grant whose window closed on a Friday and was next swept on Monday asserted, in evidence, that its authority ran all weekend. The event carried the same wrong timestamp. | `ExpireDue` set `expired_at = now()` | **Done** — `expired_at = effective_to`; `updated_at` keeps the observation time. Migration `000004` backfills the misdated rows from `effective_to`, which was always present in the same row. |
| **The store suite skipped silently** when `TEST_DATABASE_URL` was unset, reporting `ok` having verified nothing. | `internal/store/pg_store_test.go` | **Done** — fails under `CI` or `REQUIRE_DB_TESTS`. |
| **The isolation tests could pass as a superuser**, which bypasses RLS unconditionally — `FORCE ROW LEVEL SECURITY` forces it for the table *owner*, not for a superuser. `TestCrossTenantIsolation` would have passed with every policy dropped. | same file | **Done** — the suite refuses to run as a superuser and says which role to use instead. |
| **No Prometheus scrape job and no alert rules**, on a service whose every interesting failure produces no 5xx and no latency. | `deployments/prometheus.yml`, `prometheus-rules.yml` | **Done** — scrape job plus six alerts, each one checked by the audit to read a series that exists and to point at a runbook section that exists. |
| **No contract or operational documents**: no `openapi.yaml`, `asyncapi.yaml`, `RUNBOOK.md`, `RELEASE_CERTIFICATE.md` or audit script — the four artifacts that define "complete" for a service here. | — | **Done** — all present; `scripts/audit.sh` re-proves the service against a running stack. |

### Two defects found in the audit script itself

Recorded because an audit that reports a false failure is worse than one that
does not run: it points at working code and costs someone a morning.

- Every `python` helper emitted **CRLF**. CR is not IFS whitespace, so each
  token the shell read back carried a trailing `\r` and every `grep` for it
  failed — five FAILs on checks whose subject was present in the output being
  searched. The queries now live in `scripts/spec_query.py`, which writes LF
  only.
- The runbook-pointer check scanned the **whole** rules file, so
  gateway-auth-svc's and secret-vault-integration-svc's `RUNBOOK section N.N`
  annotations were reported dangling against *this* service's runbook. Now
  scoped to this service's alert group.

---

## Not done, and deliberately

- ~~**No workflow approval step.**~~ Built 30 Dec 2026 (DA-4): the action types in
  `APPROVAL_BOUND_ACTIONS` are activated only through an APPROVED workflow-svc
  approval by a person independent of the grant who holds the action. The list is
  the governance owners' and lives in the deployment's configuration.

- **No durable evidence row for refusals this service makes itself.** Doc 04
  §6.3 says denials matter evidentially. Refusals that reach authorization-svc
  are recorded there; the two this service decides alone — `self_dealing` and
  `delegator_mismatch`, which are precisely the escalation attempts — exist
  only as a metric and a log line. Those are the refusals most worth having in
  evidence. Adding an evidence table here is the right fix and was not made in
  this pass.

- **The pre-existing write paths are not migrated onto the outbox in full.**
  `CreateDelegation` and `RevokeDelegation` enqueue correctly. There is no
  other producer in this service, so this is complete for the paths that exist
  — noted only because the estate-wide row 63 tracks outbox rollout per
  service and this service should be counted as done.

- **`Idempotency-Key` is required but not used to deduplicate.** The envelope
  contract demands it on writes and the middleware enforces its presence;
  actual replay protection comes from `(tenant_id, correlation_id)`, which is a
  different key. A retried write with a fresh correlation id and a repeated
  idempotency key creates a second grant. Same gap as tenant-entity-registry-svc.

- **Expiry cannot be turned off.** There is deliberately no `false` setting for
  the sweeper, and an unparseable `EXPIRY_SWEEP_INTERVAL` falls back to the
  default rather than disabling it. Given what the missing sweep did, a config
  typo must not be able to reproduce it.

- **A second delegation surface exists elsewhere in the estate.**
  authorization-svc serves `/v1/admin/delegated-authorities` and the console
  renders it at `/admin/access-control`, separately from this service's
  `/v1/delegations/` at `/admin/delegations`. Doc 03 §9.3 makes *this* service
  the authoritative owner of the concept, and `docker-compose.yml` says so in a
  comment. Reconciling them is a breaking change to another service's console
  and needs a team decision; it is not this service's to make unilaterally.
  Recorded here so the duplication is not mistaken for an oversight.

---

## Re-proving this

```bash
cd services/delegated-authority-svc && bash scripts/audit.sh
```

`SKIP_FE=1` skips the console section. `TEST_DATABASE_URL` must point at a
**scratch** database owned by a **`NOSUPERUSER NOBYPASSRLS`** role — the suite
drops its tables, and a superuser would make the isolation assertions
meaningless.

One environment note that cost a run: `deployments/init-db.sh` applies
migrations **only on a fresh Postgres volume**. Migrations `000003` and `000004`
therefore do not reach an existing stack on `docker compose up`, and the symptom
is the outbox relay logging `relation "delegation_outbox" does not exist` every
250ms while the service reports healthy. Apply them by hand against a running
volume.
