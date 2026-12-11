# Support Access (self-service, enforced) Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:**
- A person asks for help from her account page.
- An admin approves the request.
- The chosen support agent reads that person's identity records under his own name, tagged with the grant.

**Architecture:**
- **identity-context-svc:** owns the request, approval and end of a grant (`support_contexts`), and checks a grant carried in the verified envelope on every read.
- **authorization-svc:** turns each approved grant into a subject-scoped, read-only support session, using the existing `identity.support_context.*` events, and enforces it in `/v1/authorize`.
- **Console:** the request card, the approval, and the agent's working mode.

**Tech Stack:**
- Go 1.x services: chi, pgx, zap, Kafka consumer.
- Postgres migrations.
- Next.js console: TypeScript, vitest.

**Spec:** `docs/superpowers/specs/2026-12-11-support-access-design.md`

## Global Constraints
- **New action:** `IDENTITY_SUPPORT_SESSION_WORK` (MEDIUM). Role `SUPPORT_AGENT`.
- **Allowed write under a grant:** `IDENTITY_CONTEXT_CACHE_REFRESH` only. Everything else under a grant is a read.
- **End reasons:** `ENDED_BY_SUBJECT`, `ENDED_BY_HELPER`.
- **Ticket default:** `SR-` + ULID.
- **Helper candidates:** at most 200.
- **Migration numbers:**
  - identity `000028`
  - authorization `000049`
  - access-control `000072`
- **Migrations:** each is checked up, down, up on a scratch database. The store suites run as a NOBYPASSRLS role on a scratch database, which is dropped afterwards.
- **Commits:** each task commits on `shashi-changes`, with the attribution line. No push without asking.

## Review Focus
1. **The subject ends a pending request.** It must become REVOKED and must not be approvable afterwards (identity, Task 2 test `TestSupport_SubjectEndsPendingRequest_NotApprovable`).
2. **A grant is revoked while the agent's console session still carries it.** The next read must be refused straight away by identity's `Verify`, without waiting for the event (Task 4 test `TestReadUnderGrant_RevokedGrantRefused`).
3. **The agent reads someone other than the subject while in a support session.** The session must not grant it; only his standing roles may (Task 7 test `TestSupportLayer_OtherSubjectNotGranted`).
4. **The attached event is delivered twice.** It must create exactly one session (Task 6 test `TestLifecycle_SupportAttachedTwice_OneSession`).
5. **The helper picks himself as approver, or the requester tries to approve.** Both are refused (Task 2 test `TestSupport_OpenApprover_RequesterOrHelperRefused`).

---

### Task 1: identity: open approver (migration 000028) and "my requests" store read

**Files:**
- Create: `services/identity-context-svc/deployments/migrations/000028_support_open_approver.{up,down}.sql`
- Modify: `services/identity-context-svc/internal/store/` (the file holding `InsertSupportContextWithEvent` / `ApproveSupportContextWithEvent`)
- Test: `internal/store/pg_support_self_test.go` (integration)

**Interfaces:**
- Produces:
  - `ApproveSupportContextWithEvent(ctx, id, tenant, approver string, grantedAt, expiresAt time.Time, rec outbox.Record) (bool, error)`. Its signature is unchanged, but it now also sets `approver_principal_id = approver` when it was NULL.
  - `ListMySupportContexts(ctx, tenantID, principalID string, limit int) ([]domain.SupportContext, error)`, which returns rows where the principal is the subject OR the support principal, newest first.
  - `domain.SupportContext.ApproverPrincipalID` stays `string`, with `""` meaning open.

- [ ] Test: insert a PENDING row with an empty approver, approve it as X, and expect `approver_principal_id = X`. `ListMySupportContexts` returns the row for both the subject and the helper, and not for a third principal. Down is refused while a NULL row exists.
- [ ] Run it and expect FAIL: NOT NULL violation.
- [ ] Migration: drop NOT NULL. Down raises an exception if any `approver_principal_id IS NULL`, else sets NOT NULL. Store: write NULL for `""` and read NULL as `""`.
- [ ] Run up, down, up on scratch, then the store test. Expect PASS.
- [ ] Commit `feat(identity): support requests may leave the approver open (000028)`.

### Task 2: identity: self-service request, open approval, end

**Files:**
- Modify: `internal/context/support.go`
- Modify: `internal/domain/gov01.go` (new errors and request type)
- Test: `internal/context/support_self_test.go`

**Interfaces:**
- Produces:
  - `type SelfSupportRequest struct{ SupportPrincipalID, ReasonCode, Justification, TicketRef string; TTLSeconds int; CorrelationID string }`
  - `func (s *SupportService) RequestForSelf(ctx, tenantID, callerID string, req SelfSupportRequest, helperEligible func(helperID string) (bool, error)) (*domain.SupportContext, error)`. Subject and requester are the caller, and the approver is `""`.
  - `func (s *SupportService) End(ctx, tenantID, supportContextID, callerID, correlationID string) error`. The subject gets reason `ENDED_BY_SUBJECT` and the helper `ENDED_BY_HELPER`. Anyone else gets `domain.ErrSupportContextNotFound`.
  - `func (s *SupportService) ListMine(ctx, tenantID, callerID string) ([]domain.SupportContext, error)`
  - **`Approve` change:** when `ApproverPrincipalID == ""`, any caller other than the requester or the helper passes. The handler has already authorised `IDENTITY_SUPPORT_CONTEXT_APPROVE`.
  - **New errors:** `domain.ErrSupportHelperNotEligible`, `domain.ErrSupportHelperIsSelf`.
  - **Payload:** `supportAttachedPayload` adds `requested_by_principal_id`.

- [ ] Tests, using a fake store:
  - `TestSupport_RequestForSelf_SubjectAndRequesterAreCaller`
  - `TestSupport_RequestForSelf_HelperMustBeEligible`
  - `TestSupport_RequestForSelf_HelperNotSelf`
  - `TestSupport_RequestForSelf_DefaultTicketSR`
  - `TestSupport_OpenApprover_AnyEligibleApproves`
  - `TestSupport_OpenApprover_RequesterOrHelperRefused`
  - `TestSupport_SubjectEndsPendingRequest_NotApprovable`
  - `TestSupport_HelperEndsGrant`
  - `TestSupport_StrangerCannotEnd`
  - `TestSupport_AttachedPayloadNamesRequester`
- [ ] Run them and expect FAIL: undefined.
- [ ] Implement. The SoD check runs as in Attach, with maker = caller, checker = `""` (skipped when empty) and subject = helper.
- [ ] Run `go test ./internal/context/` and expect PASS.
- [ ] Commit `feat(identity): a person can ask for support for themselves; subject or helper can end it`.

### Task 3: identity: routes and OpenAPI

**Files:**
- Modify: `internal/context/handler.go` (routes)
- Create: `internal/context/handler_support_self.go`
- Modify: `openapi.yaml`, route-contract test list
- Test: `internal/context/handler_support_self_test.go`

**Interfaces:**
- Produces the routes:
  - `POST /v1/me/support-requests` returns 202 with a `SupportContext` JSON
  - `GET /v1/me/support-requests` returns `{items:[{...SupportContext, my_role}]}`
  - `POST /v1/me/support-requests/{supportContextID}/end` returns 200 `{support_context_id, ended:true}`
  - `GET /v1/me/support-agents` returns `{items:[{principal_id, display_name, email}]}`
- Consumes: Task 2. The `authz.Client.CheckAllowed(ctx, helperID, entity, "IDENTITY_SUPPORT_SESSION_WORK", tenant)` call is the eligibility function.
- **Approve handler:** when the row's approver is `""`, it authorises the caller for `IDENTITY_SUPPORT_CONTEXT_APPROVE` before calling `Approve`.

- [ ] Handler tests:
  - `TestMeSupport_CreateNeedsLiveEnvelope`, which gives 401 without `Authorization`
  - `TestMeSupport_CreateRefusesIneligibleHelper`, which gives 422 `support_helper_not_eligible`
  - `TestMeSupport_ListShowsRole`
  - `TestMeSupport_EndBySubject`
  - `TestMeSupport_AgentsListsOnlyEligible`
  - `TestApprove_OpenApproverNeedsApprovePermission`
- [ ] Run them and expect FAIL.
- [ ] Implement:
  - The caller comes from `h.mfaCaller` (the verified envelope).
  - The agents list reads `ListPrincipals(status=ACTIVE, type=HUMAN)`, capped at 200.
  - Add the routes to `openapi.yaml` and to the route-contract list.
- [ ] Run `go test ./internal/context/ ./...` (unit) and `go vet ./...`. Expect PASS.
- [ ] Commit `feat(identity): /v1/me/support-requests and /v1/me/support-agents`.

### Task 4: identity: reads under a grant

**Files:**
- Modify: `internal/authz/client.go`
- Modify: `internal/context/handler.go` (`authorize` helpers)
- Modify: `handler_lists.go`, `handler_gov01.go`, `GetPrincipal`
- Test: `internal/context/support_reads_test.go`, `internal/authz/client_test.go`

**Interfaces:**
- Produces:
  - `type Query struct{ PrincipalID, LegalEntityID, Action, TenantID, SupportContextID, DataSubjectID string }`
  - `func (c *HTTPClient) Check(ctx, q Query) error`. `CheckAllowed` becomes `Check` with the empty fields. The cache key includes both new fields, and the request JSON carries `support_context_id` and `data_subject_id`.
  - `func (h *Handler) authorizeFor(w, r, caller, tenant, action, subject string) bool`. When the verified envelope carries a support context:
    - it calls `h.support.Verify(scID, tenant, caller, subject)`;
    - if that fails, it answers 403 `support_context_ended`;
    - otherwise it calls `Check` with both fields.
  - Without a support context it is today's `authorize`.
- **Wired:**
  - `GetPrincipal` (subject = path id)
  - `GetAssuranceHistory`
  - `ListSessions` and `ListAuthenticationEvents` (subject = `filter[principal_id]`, required under a grant)
  - `RefreshContextCache` (subject = the grant's subject)

- [ ] Tests:
  - `TestAuthzClient_SendsSupportFields`
  - `TestReadUnderGrant_PassesSubjectAndGrant`
  - `TestReadUnderGrant_RevokedGrantRefused`
  - `TestReadUnderGrant_OtherSubjectRefused`
  - `TestReadUnderGrant_ListWithoutPrincipalFilterRefused`
  - `TestReadWithoutGrant_Unchanged`
- [ ] Run them and expect FAIL.
- [ ] Implement.
- [ ] Run the full identity unit suite and vet. Expect PASS.
- [ ] Commit `feat(identity): reads under a support grant name the grant and the subject`.

### Task 5: authorization: support sessions linked to grants (migration 000049, store)

**Files:**
- Create: `services/authorization-svc/deployments/migrations/000049_support_session_grant.{up,down}.sql`
- Modify: `internal/store/pg_store.go` (support session functions)
- Modify: `internal/domain/types.go`
- Test: store integration

**Interfaces:**
- Produces:
  - `SupportSession.SupportContextID string`, `SupportSession.SubjectPrincipalID string`
  - `CreateSupportSessionFromGrant(ctx, p domain.GrantSupportSessionParams) (*domain.SupportSession, bool, error)`. It is idempotent on `(tenant_id, support_context_id)`, and `created=false` means the session existed already.
  - `RevokeSupportSessionByContext(ctx, tenantID, supportContextID, revokedBy string) (bool, error)`
  - `FindSupportSessionByContextID(ctx, supportContextID, tenantID string) (*domain.SupportSession, error)`

- [ ] Integration tests:
  - `TestPgStore_SupportSessionFromGrant_Idempotent`
  - `TestPgStore_SupportSessionByContext_RevokeAndFind`
- [ ] Run them and expect FAIL.
- [ ] Implement:
  - The migration adds the two nullable columns and a partial unique index `WHERE support_context_id IS NOT NULL`.
  - Down drops them.
- [ ] Run up, down, up on scratch, then the tests. Expect PASS.
- [ ] Commit.

### Task 6: authorization: consume the grant events

**Files:**
- Modify: `internal/events/lifecycle_consumer.go`
- Test: `internal/events/support_grant_test.go`

**Interfaces:**
- Consumes: Task 5's store functions.
- Handles:
  - `identity.support_context.attached`: payload `support_context_id`, `tenant_id`, `support_principal_id`, `subject_principal_id?`, `requested_by_principal_id?`, `ticket_ref`, `reason_code`, `expires_at`. It creates the session with read_only, allowed `[IDENTITY_CONTEXT_CACHE_REFRESH]` and consent true.
  - `identity.support_context.revoked`: payload `support_context_id`, `tenant_id`, `actor`. It revokes the session.
- An event with no tenant or no id is logged and skipped. An `expires_at` in the past creates nothing.

- [ ] Tests:
  - `TestLifecycle_SupportAttached_CreatesScopedSession`
  - `TestLifecycle_SupportAttachedTwice_OneSession`
  - `TestLifecycle_SupportRevoked_RevokesSession`
  - `TestLifecycle_SupportAttachedExpired_Skipped`
- [ ] Run them and expect FAIL.
- [ ] Implement, and add both types to `LifecycleConsumedEventTypes`.
- [ ] Run them and expect PASS.
- [ ] Commit.

### Task 7: authorization: `/v1/authorize` names the grant and the subject

**Files:**
- Modify: `internal/handler/handler.go` (authorizeRequest), `canonical_decisions.go` (evalContext, support layer), `governed_changes.go` (session loading)
- Modify: `openapi.yaml`
- Test: `internal/handler/support_grant_authorize_test.go`

**Interfaces:**
- **Request fields:** `support_context_id`, `data_subject_id`. evalContext gains `SupportContextID` and `DataSubjectID`.
- **Session loading:** when `SupportContextID != ""`, it loads by context id with the same liveness and operator rules.
- **Support layer:** if `ss.SubjectPrincipalID != "" && in.DataSubjectID != ss.SubjectPrincipalID`, the session grants nothing (no early deny) and evaluation continues with standing grants.

- [ ] Tests:
  - `TestAuthorize_SupportGrant_ReadOnSubjectPermitted`
  - `TestSupportLayer_OtherSubjectNotGranted`
  - `TestAuthorize_SupportGrant_WriteDenied`
  - `TestAuthorize_SupportGrant_CacheRefreshPermitted`
  - `TestAuthorize_SupportGrant_RevokedNotGranted`
- [ ] Run them and expect FAIL.
- [ ] Implement.
- [ ] Run the full authz unit suite, the store suite on scratch, and vet. Expect PASS.
- [ ] Commit.

### Task 8: access-control 000072 and the demo seed

**Files:**
- Create: `services/access-control-svc/deployments/migrations/000072_register_support_agent.{up,down}.sql`
- Modify: `deployments/scripts/seed-demo-rbac.ps1`

**What it does:**
- Registers `IDENTITY_SUPPORT_SESSION_WORK` (MEDIUM) and the template `SUPPORT_AGENT` v1.
- The seed ensures the authorization role `SUPPORT_AGENT` and its bundle exist. It assigns nobody.

- [ ] Up, down, up in a rolled-back transaction on the live database, then `migrate.py up`.
- [ ] Run the seed and expect `SUPPORT_AGENT` to be listed.
- [ ] Commit.

### Task 9: console: the request card and the approval

**Files (FE repo):**
- `lib/api/identity.ts`: `requestSupportForMe`, `listMySupport`, `endMySupport`, `listSupportAgents`
- `lib/support-access.ts`: pure helpers, with `lib/support-access.test.ts`
- `app/admin/account/security/`: Get support card and dialog
- `components/admin/identity/console/registers.tsx`: approve for an open approver, Requester column
- `app/admin/identity/actions.ts`

**Tests:**
- `lib/support-access.test.ts`:
  - the state label per row
  - who may approve (not the requester, not the helper)
  - the duration options `[1800, 3600, 7200, 14400]`
- [ ] Red, then green.
- [ ] Run `tsc`, `eslint` and vitest.
- [ ] Commit.

### Task 10: console: agent working mode and Support page

**Files (FE repo):**
- `lib/auth.ts`: `SessionPayload.supportContextId?`, `supportSubjectId?`
- `lib/oidc.ts`: `resolveEnvelope(..., supportContextId?)` sends `X-Support-Context-Id`
- `proxy.ts`: renewal keeps the grant, and drops it on a 401 `BREAK_GLASS_*`
- `app/admin/support/{page,actions}.tsx`: My grants, Start working, Stop, the subject view and Refresh cache
- `components/admin/layout/`: the banner

**Tests:**
- `lib/support-mode.test.ts`:
  - `startWorking` keeps the grant on the session
  - renewal keeps it when identity accepts it
  - it drops it on 401 `BREAK_GLASS_REQUIRED` or `BREAK_GLASS_EXPIRED`
- [ ] Red, then green.
- [ ] Run `tsc`, `eslint` and vitest.
- [ ] Commit.

### Task 11: deploy, live walkthrough, docs

- [ ] **Deploy:**
  - Rebuild the identity and authorization images from the host binaries, with rollback tags `:pre-11dec-support`.
  - Apply the migrations with `migrate.py`.
  - Run the seed.
- [ ] **Live script `deployments/scripts/e2e-support-access.py`.** Priya requests help with Arjun as helper (Arjun holds `SUPPORT_AGENT`), then:
  - admin approves
  - Arjun resolves with the grant
  - Arjun reads Priya: 200
  - Arjun reads admin: 403
  - Arjun tries a write: 403
  - Arjun refreshes the cache: 200
  - Priya ends the grant
  - Arjun reads Priya: 403
  - the authorization session is REVOKED
- [ ] **Re-run regressions:** the identity e2e (37/39 baseline).
- [ ] **Docs and tracker:**
  - a dated note in `docs/architecture/05-security.md` §6.2–6.3
  - tracker rows
  - an OpenAPI check
- [ ] Commit both repos.
