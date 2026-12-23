# identity-context-svc: spec deviations

Where this service's behaviour differs from a specification, and why (implementation plan §2 R15).

## ZS-API-001 §12: problem details on protocol endpoints

ZS-API-001 §12 asks for every error to be an RFC 9457 `application/problem+json` document. The service
follows that on every `/v1/...` route. Three families of routes keep the error format their own protocol
mandates instead, because the clients that call them are written against that protocol:

| Routes | Error format kept | Mandated by |
|---|---|---|
| `/oauth2/*` (authorize, token, introspect, revoke, userinfo, login) | `{"error": "...", "error_description": "..."}` as `application/json`, plus `WWW-Authenticate` on 401 | RFC 6749 §5.2, RFC 6750 §3, OpenID Connect Core |
| `/scim/v2/*` | SCIM error schema (`urn:ietf:params:scim:api:messages:2.0:Error`) | RFC 7644 §3.12 |
| `/.well-known/*`, `/health`, `/readyz` | discovery documents and probe bodies | OIDC Discovery; the orchestrator reads only the status |

The API-2 review of 27 Oct 2026 exempted these paths and no others: every other 4xx/5xx in `openapi.yaml`
references `#/components/schemas/Problem` as `application/problem+json`.

## AU-07 / ZS-IAM-001 §17: SAML federation

AU-07 and IAM §17 name OIDC or SAML for enterprise federation. Federation here is OIDC only
(`internal/federation`: discovery, JWKS with rotation, signed id_token, nonce, claim-to-subject mapping,
SCIM provisioning). A `saml_assertion` at `POST /v1/context/resolve` is refused with 400
`saml_assertion is not supported`, deliberately not 401: no assertion a caller could send would work.
SAML waits on decision D-4 (build or buy the IdP, Auth-Service audit §D); a tenant whose IdP speaks only SAML
federates through a broker that issues OIDC until then.

## ZS-IAM-001 §3 and §13: passkey attestation

Passkeys are registered with attestation conveyance `none` and no FIDO Metadata Service: the service proves
possession of the key, user presence and user verification, and the origin and relying party, but not the
authenticator's make or model. That is the WebAuthn default for consumer and workforce passkeys (synced
passkeys carry no attestation). An allow-list of authenticator models (AAGUIDs) for administrators is a
Security decision; the library supports one (a metadata provider and AAGUID filtering) for `internal/webauthn`'s
config to pass through once it is made.

## ZS-IAM-001 §16: tenant-scoped workload envelopes (TR-05d4a, 2026-12-23)

IAM §16 issues a workload its own envelope by client credentials, scoped to the tenant the client is registered
for (or `platform`). CTO directive ZS-FIN-CTO-003 Q12 asks for a platform service that acts in every tenant
(treasury-svc posting its return corrections to general-ledger-svc and intercompany-accounting-svc) to use short-lived
workload credentials, restricted by audience and scope, verified independently by the receiving service, with no
forwarding of a person's token and with cross-tenant calls rejected. Neither existing shape fits: one registration per
tenant would be a manual step for every new tenant, and a `platform` envelope names no tenant at all.

A workload client can now be registered `tenant_scoped`. It asks for `client_credentials` with `tenant_id`, and gets an
envelope for that tenant only while the tenant holds an ACTIVE `SERVICE_ACCOUNT` subject with external_id
`workload:<client_id>`, the tenant's own enrolment of the workload (`internal/oidc/workload_tenant.go`):

| Rule | Where |
|---|---|
| Registration: workload client, `tls_client_auth_subject` and no secret, no fixed `tenant_id`, `client_credentials` only (no token exchange: Q12 forbids human token forwarding), each audience named (no `*`) | `validTenantScoped`, refused when the clients file loads |
| Issuance: the client authenticated by its certificate over mTLS; the envelope is bound to that certificate (`cnf.x5t#S256`) | `workloadSubject` |
| Principal: the tenant's enrolment subject (its own principal id), type `SERVICE_ACCOUNT`, `azp` = client id, session `wl:<client_id>:<jti>`; lifetime `ENVELOPE_JWT_TTL_SECONDS` (300 s) | `grantClientCredentials` |
| Refusals: no enrolment, a disabled or pending one, or one that is not a service account: `unauthorized_client`, logged, SIEM `security.workload.unenrolled_tenant` (high); an enrolment lookup outage: 503 `temporarily_unavailable` | `workloadSubject` |
| Revocation (AU-01): session status follows the enrolment; disabling the subject ends every live envelope at the next relying-party check; a re-created enrolment is a new subject and does not revive old envelopes | `workloadSessionStatus` |
| A pinned client asking for another tenant: `invalid_request` | `workloadSubject` |

The receiving service still decides what the workload may do: the envelope only proves which workload is calling, for
which tenant and audience. Authorization in that tenant (authorization-svc workload binding and grants) applies to the
enrolment subject like to any principal. Tests: `internal/oidc/workload_tenant_test.go` (registration, issuance,
every refusal, the outage, the pinned client, revocation, a non-workload session), `internal/store/pg_workload_enrollment_test.go`
(real Postgres: per-tenant lookup and the unique enrolment). Mutation checks: 19 of 21 caught; the two left are
equivalent (a non-workload client already cannot use client_credentials; a tenant-scoped client is authenticated only by
the certificate it names, so the second peer check in `workloadSubject` is defence in depth). Owner review: Identity
(Shashi).
