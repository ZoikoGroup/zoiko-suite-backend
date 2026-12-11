# Support access: a person asks for help, an admin approves, a support agent reads

Date: 11 Dec 2026. Approved in conversation (approach A).

## Intent
A person who needs help (the **subject**, for example Priya) can ask for it from her own account page. She picks a **support agent** (for example Arjun). An administrator approves the request. While the approval is live, Arjun can **read** Priya's identity records under his own name, and can refresh the context cache. Every read is tagged with the grant.

The grant ends in one of four ways: Priya ends it, Arjun stops, an admin revokes it, or its time runs out. Today the grant is a label that gives no access, and nobody can raise a request from the console.

## Goals
- Self-service request: the requester and the subject are always the signed-in person. The helper must hold the Support agent permission.
- Approval by anyone who holds `IDENTITY_SUPPORT_CONTEXT_APPROVE`, except the requester and the helper. A request that names an approver still needs that approver.
- The subject can end her request or grant at any time. The helper can end his own grant.
- A live grant gives the helper reads on the subject's records only, plus `IDENTITY_CONTEXT_CACHE_REFRESH`. Nothing else.
- Console:
  - a Get support card on `/admin/account/security`
  - approval in the Identity Support access tab
  - a Support page for agents with Start working and Stop
  - a banner while working
  - a read-only view of the subject

## Non-goals
- Business records (expense claims and the like) in other services. Those come later, service by service, using the same `data_subject_id` field.
- Notifications by email or in the inbox. The console shows counts and status.
- Changing the operator-initiated request route `POST /v1/context/support`. It stays for emergencies.

## Anti-goals
- **No acting as the subject:** the helper never acts as the subject and never sees her secrets (password, TOTP secret).
- **No writes beyond the cache refresh:** a grant never allows a write other than `IDENTITY_CONTEXT_CACHE_REFRESH`, even when the helper's own roles would allow more.
- **No unverified grants:** no grant is accepted from a client header. It comes only from the verified envelope, and identity re-checks that it is live on every use.

## Design (approach A: identity owns the request, authorization enforces)

### identity-context-svc
1. **Migration 000028:** `support_contexts.approver_principal_id` becomes nullable, meaning "any eligible approver". The down migration is refused while a NULL row exists.
2. **`POST /v1/me/support-requests`:**
   - Body: `support_principal_id`, `reason_code`, `justification`, `ttl_seconds`, and an optional `ticket_ref` (default `SR-<ULID>`).
   - Caller, requester and subject are all the envelope's principal. It needs a live session and no special permission.
   - The helper must be an ACTIVE principal in the tenant, must not be the caller, and must hold `IDENTITY_SUPPORT_SESSION_WORK` (asked of authorization-svc about the helper).
   - Answers 202 with `PENDING_APPROVAL`.
3. **`GET /v1/me/support-requests`:** lists the caller's requests as subject and as helper, each with a `my_role` of `subject` or `helper`.
4. **`POST /v1/me/support-requests/{id}/end`:** the subject or the helper ends the request or grant, using Revoke with reason `ENDED_BY_SUBJECT` or `ENDED_BY_HELPER`. It is idempotent.
5. **`GET /v1/me/support-agents`:** lists the ACTIVE human principals in the tenant, other than the caller, who hold `IDENTITY_SUPPORT_SESSION_WORK`. It asks per candidate, capped at 200 candidates. A known limit: production should get a "holders of an action" query from authorization-svc.
6. **Approve:** when `approver_principal_id` is NULL, any caller authorised for `IDENTITY_SUPPORT_CONTEXT_APPROVE` may approve. The caller must not be the requester or the helper, and is recorded as the approver.
7. **Events:** the attached event payload adds `requested_by_principal_id`. This is the event authorization-svc consumes.
8. **Reads under a grant:**
   - The route reads the support context from the verified envelope (`Authorization: Bearer`).
   - It calls `SupportService.Verify(scID, tenant, caller, subject)`.
   - On success it asks authorization-svc with `support_context_id` and `data_subject_id = subject`.
   - The routes are `GET /v1/principals/{id}`, `GET /v1/principals/{id}/assurance-history`, `GET /v1/context/sessions?filter[principal_id]=`, `GET /v1/authentication-events?filter[principal_id]=` and `POST /v1/context/cache/refresh`.

### authorization-svc
1. **Migration 000049:** `support_sessions` gains `support_context_id TEXT` (unique per tenant when set) and `subject_principal_id TEXT`.
2. **Lifecycle consumer:**
   - On `identity.support_context.attached`, it creates an ACTIVE session with `read_only=true`, `allowed_actions=['IDENTITY_CONTEXT_CACHE_REFRESH']`, `tenant_consent_obtained=true` (the tenant's own approver approved it) and `expires_at` from the event. It is idempotent on `support_context_id`.
   - On `identity.support_context.revoked`, it revokes that session.
3. **`/v1/authorize` request fields:** adds `support_context_id` and `data_subject_id`. A given `support_context_id` resolves to the session by that column, with the same liveness rules as a session id.
4. **Support layer:** a session with a subject grants only when `data_subject_id == subject_principal_id`. The read-only and export denials apply as today.

### access-control-svc and demo seed
- **Migration 000072:** registers `IDENTITY_SUPPORT_SESSION_WORK` (MEDIUM) and the template `SUPPORT_AGENT` v1.
- **`seed-demo-rbac.ps1`:** creates the authorization role `SUPPORT_AGENT` with that bundle. The admin then assigns it to Arjun in the Authorization console.

### Console
- **Account security page:** a Get support card with a Request support dialog, a list of the person's requests, and an End access button.
- **Identity Support access tab:** an Approve button for any eligible approver when the approver is open. A Requester column.
- **New `/admin/support` page for agents:**
  - My grants: Start working, Stop
  - the subject view (profile, sessions, sign-in events)
  - a Refresh cache button
- **Session cookie:** gains `supportContextId` and `supportSubjectId`. Start working re-resolves the envelope with `X-Support-Context-Id`. Envelope renewal keeps the support context and drops it when identity refuses it.
- **Banner:** shown in the admin layout while working.

## Builder's calls (mine)
- **Approval window:** 1 h and maximum 4 h, both unchanged.
- **Reason codes:** the existing four. The self-service form offers `CUSTOMER_TICKET` and `DATA_CORRECTION`.
- **Helper list cap:** 200 candidates.
- **Consent:** `true` for every approved grant.
