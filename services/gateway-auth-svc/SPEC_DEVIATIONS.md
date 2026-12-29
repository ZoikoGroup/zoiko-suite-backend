# Specification Deviations — gateway-auth-svc

**Service:** gateway-auth-svc  
**Date:** 2026-11-06  
**Tracker:** DOMAIN1-DOMAIN2-COMPLETION-TRACKER-2026-11-06.md (D1-5)

This document records deliberate deviations from the original spec (ZS-SVC-M-001 INT-01 §4.1, Security §8, GOV-01 ingress, AU-01/04/12/23/27) and the AUTH-PLANE plan, as required by GW-6b (G-3).

---

## 1. S5-D1 placement (Production internet-edge controls)

**Spec requirement:** DDoS, WAF, bot/abuse, TLS policy, request-size limits at the internet edge.

**Deviation:** These controls are not implemented in gateway-auth-svc. They belong at the GCP Load Balancer / Cloud Armor layer (platform infrastructure). gateway-auth-svc enforces request-size limits (admission Policy) and rate limiting (INT-01), but the full S5-D1 stack (WAF, bot detection, DDoS) is a platform decision.

**Status:** 🧭 Decision — tracked as D1-5.F16 in the tracker. Platform team to provision Cloud Armor in front of the GCP LB.

**Reference:** AUTH-PLANE plan S5-D1; tracker D1-5.F16.

---

## 2. AU-27 (Sender-constrained tokens / DPoP / mTLS binding)

**Spec requirement:** Sender-constrained envelopes per client class (AU-27).

**Deviation:** Not implemented. The gateway accepts standard Bearer tokens (and DPoP proofs via identity-envelope's DPoPVerifier when presented), but does not enforce sender-constrained tokens as a mandatory requirement. The interface is documented but enforcement is deferred to a Security decision (D-7).

**Status:** 🧭 Decision — tracked as D1-5.F20 in the tracker.

**Reference:** Security Standard AU-27; tracker D1-5.F20.

---

## 3. S5-B2 (Console → service calls bypass ForwardAuth)

**Spec requirement:** Console calls should go through the edge (ForwardAuth) or every service verifies the envelope.

**Deviation:** The console (`app/admin/*`) calls services directly with the `zoiko-internal` audience envelope, bypassing the gateway's ForwardAuth. This is a known migration state controlled by `IDENTITY_ACCEPT_LEGACY_AUDIENCE=true` in compose. Per-service audience exchange (GW-5 / AU-12) is implemented at the gateway for non-console traffic. The console routing remains a frontend follow-up (X5 cross-cutting).

**Status:** 🟡 Partial — GW-5 implements the exchange for the gateway's outbound calls and for `/verify` when `GATEWAY_AUDIENCE_ROUTES` is configured. Console bypass is documented and tracked as X5.

**Reference:** AUTH-PLANE plan S5-B2; tracker D1-5.F17, GW-5.

---

## 4. GW-FE deviation (Console diagnostic page does not read admin surface)

**Spec requirement (original GW-FE-1):** Console reads the per-replica admin API (decisions, usage, rate-limit state, route versions).

**Deviation:** The admin surface (GW-4) is deliberately NOT read by the console. The admin surface exposes in-memory per-replica state (decisions, usage, limiter state) which varies by replica behind a load balancer. A console page load would show a different replica's state each time, and a decision-by-id lookup would miss when landing on another replica. Fleet traffic belongs in Grafana (`gateway_*` metrics) and denials in SIEM. The console page (`/admin/gateway`) is a diagnostic page showing only fleet-true or per-viewer data: probes, the identity JWKS, the viewer's session, and the denial-reason reference.

**Status:** Documented deviation — GW-FE-1 removed, GW-FE-2 revised (2026-11-04). See tracker "Decisions taken" section.

**Reference:** AUTH-PLANE plan GW-FE-1/GW-FE-2; tracker D1-5 Decisions taken.

---

## 5. M-01 / S4-B1 (Per-service mTLS enrolment)

**Spec requirement:** Per-service mTLS enrolment and Traefik `serversTransport` client certificates for edge → service hop.

**Deviation:** Not implemented. Requires mtls-management-svc enrolment (SEC-6) and Traefik infrastructure. The gateway provisions its own client identity at boot (via mtls-management-svc) for upstream mTLS calls (JWKS, tenant registry), but the edge → service hop mTLS is blocked on infrastructure.

**Status:** ⛔ Blocked — tracked as D1-5.F18 in the tracker. Platform decision.

**Reference:** AUTH-PLANE plan M-01, S4-B1; tracker D1-5.F18.

---

## 6. Commercial-account-svc live dependency (GW-3 / S3-D1)

**Spec requirement:** `X-Commercial-Plan` / `X-Org-Unit-Id` edge-set headers require commercial-account-svc to be running.

**Deviation:** The gateway's commercial client is implemented and tested (unit tests pass), but the live half is blocked because commercial-account-svc does not run locally. Compose does not include it in the default stack.

**Status:** 🟡 Partial — unit tests `TestClient_*` pass; live E2E (GW-8) requires commercial-account-svc.

**Reference:** AUTH-PLANE plan GW-3, S3-D1; tracker GW-8, D1-5.F10.

---

## 7. Residency gate fail-closed on unknown policy (GW-1)

**Spec requirement (INT-01 M7):** "fail closed on unknown (write)".

**Deviation:** The residency gate fails closed on unknown policy OR registry outage for material writes. Reads are never blocked. This matches the INT-01 M7 spec text but is stricter than "unknown policy" alone — it also fails closed on registry unavailability for writes. This is deliberate: a write must not proceed on an unconfirmed context.

**Status:** Implemented as designed — see tracker "Decisions taken: Residency gate".

**Reference:** INT-01 M7; tracker GW-1.

---

## 8. CARTA fail-closed on writes, open on reads (S5-D2 / AU-23)

**Spec requirement:** CARTA STEP_UP_MFA → 401 step_up_required; unreachable → closed writes / open reads.

**Deviation:** Implemented as specified. When CARTA is configured but unreachable, material writes get 503 (fail closed), reads proceed unscored (fail open). This is the AU-23 decision (21 Oct 2026).

**Status:** Implemented — tracker D1-5c.

**Reference:** AU-23; tracker D1-5c.

---

## 9. Trusted proxy CIDRs default to RFC 1918 (GW-2 / S5-D3)

**Spec requirement:** `GATEWAY_TRUSTED_PROXY_CIDRS`, `_DEPTH` configuration for client IP extraction behind GCP LB.

**Deviation:** Defaults to RFC 1918 private ranges (10.0.0.0/8, 172.16.0.0/12, 192.168.0.0/16). Production CIDRs are a platform decision (GW-7). Depth defaults to 1 (immediate peer).

**Status:** Implemented — tracker GW-2, D1-5.F08.

**Reference:** AUTH-PLANE plan GW-2, S5-D3; tracker Decisions taken.

---

## 10. Login rate limit separate bucket (GW-2 / AU-04)

**Spec requirement:** Source-level login throttling; 25 failed logins → 429 before the 25th.

**Deviation:** Implemented as a separate `LoginLimiter` bucket keyed by trusted client IP, distinct from the general IP limiter. Default 5 req/s, burst 10. Applies to `/v1/authenticate`, `/v1/authenticate/step-up`, `/v1/account/*`, `/oauth2/login*`, `/oauth2/token`.

**Status:** Implemented — tracker GW-2, D1-5.F09.

**Reference:** AU-04; tracker GW-2.

---

## 11. Admin token sourced from Docker secret file (GW-4)

**Spec requirement:** Admin read surface on `:8192` with token from file.

**Deviation:** The token is sourced from a Docker secret (volume `gateway_admin_token`), never from environment variables. The entrypoint script generates a ≥24-char token file in the volume if missing, `chown 65532`, `chmod 0400`. The console does not read this surface (see GW-FE deviation above).

**Status:** Implemented — tracker GW-4, Decisions taken.

**Reference:** AUTH-PLANE plan GW-4; tracker Decisions taken.

---

## 12. Audience exchange rollout mode (GW-5 / AU-12 / IAM-1)

**Spec requirement:** Per-service audience exchange at `/verify` with route→audience map.

**Deviation:** `IDENTITY_ACCEPT_LEGACY_AUDIENCE=true` kept in compose/k8s for all services. The exchange is proven in tests and one E2E probe; strict mode (audience validation enforced) is BLOCKED on S5-B2 (console routing). The gateway exchanges for its own outbound calls (carta-svc, commercial-account-svc) AND for `/verify` when `GATEWAY_AUDIENCE_ROUTES` is configured. Unknown protected route fails closed (503). Exchange failure → 503, never pass-through. Failures counted in `gateway_auth_exchange_failures_total{audience}`.

**Status:** Implemented — tracker GW-5, D1-5.F12.

**Reference:** AUTH-PLANE plan GW-5, IAM-1, AU-12; tracker G-1.

---

## 13. E2E dependency check script (GW-6a)

**Spec requirement:** Dependency E2E `deployments/scripts/e2e-gateway-auth-deps.py` on pattern of `e2e-authorization-deps.py`.

**Deviation:** The original script had `skip()` calls that counted as passes, wrong OAuth client, wrong commercial URL, and exit code issues. An earlier entry here said it had been rewritten; it had not (still 4 FAIL with bogus passes and exit 0 on 15 Dec 2026). Rewritten 15 Dec 2026 from the gateway walkthrough: a SKIP never counts, the exit status is the failure count, and each check crosses one edge (JWKS over mTLS, sign-in, `/verify` headers and refusals, version gate, registry jurisdiction, revocation within TTL, carta-svc up *or* down + breaker, commercial breaker, AU-04 and failed-auth throttles, admin surface, Traefik GTRM host and the echo-route header check).

**Status:** Done 15 Dec 2026 — 30 passed / 0 failed / 2 skipped (carta up, no edge) and 36 / 0 / 1 (carta down, edge + echo harness up).

**Reference:** AUTH-PLANE plan G-2; tracker GW-6a.

---

## 14. Contract and docs (GW-6b)

**Spec requirement:** SPEC_DEVIATIONS.md, re-certified RELEASE_CERTIFICATE.md, live `scripts/audit.sh`.

**Deviation:** This document exists; `scripts/audit.sh` was run live on 15 Dec 2026 (62 passed, 0 failed; Prometheus and console sections skipped, the console spec run separately 13 passed / 1 skipped). Two stale audit checks were corrected (exchange-failure series only with configured audiences; console spec path). RELEASE_CERTIFICATE.md re-certified the same day.

**Status:** Done 15 Dec 2026.

**Reference:** AUTH-PLANE plan G-3, G-4; tracker GW-6b.

---

## 15. CARTA inputs are placeholders, so the risk engine cannot block (D1-5c)

**Spec requirement:** Continuous risk assessment on every gated request (Doc 05 §3.11); ISOLATE/DENY block, STEP_UP_MFA asks for a second factor.

**Deviation:** Two of carta-svc's inputs have no data source on the platform: device trust (sent as a neutral 50) and known location (sent as true). With those fixed, the lowest score the gateway can produce is 65 (RESTRICTED −20, off-hours −15), so carta-svc answers at worst STEP_UP_MFA and never ISOLATE or DENY (walkthrough 15 Dec 2026, carta-svc called directly and via a stub). The gateway's handling of every outcome is implemented and tested (401 step_up_required with the RFC 9470 challenge, 403 carta_blocked for ISOLATE/DENY/empty/unknown, fail closed on writes).

**Status:** 🧭 Blocked on a device-posture and known-locations source (full-architecture-gap-analysis #16). Also fixed 15 Dec 2026: `CARTA_RESOURCE_SENSITIVITY` takes carta-svc's own values (CRITICAL used to be documented and scored as nothing); the scored action is the forwarded method; off-hours is the tenant's timezone.

---

## 16. Pipeline order: tenant context before the risk assessment (15 Dec 2026)

**Spec requirement:** none on the order between GOV-01 resolution and CARTA.

**Deviation:** `/verify` now resolves the tenant context before calling carta-svc (was after). carta-svc scores off-hours, and the tenant's timezone is known only from the registry; it also stops a refused tenant from spending a carta-svc call. The residency gate on writes still runs after the risk score. When both fail, the tenant refusal now wins (403/503 tenant_context_*), which is the more specific answer.

**Status:** Implemented — `TestVerify_CartaScoresTheForwardedMethodInTheTenantsTimezone`, `TestVerify_RefusedTenantIsNotScored`.

---

## 17. Edge header lists for the commercial headers (S3-D1)

**Spec requirement:** `X-Commercial-Plan` and `X-Org-Unit-Id` are edge-set; client copies stripped.

**Deviation:** progress.md GW-3 said both were added to the GTRM strip list and both authResponseHeaders lists. They were in none, so a client's forged plan or org unit reached configuration-feature-flag-svc (its only trusted plan source) and authorization-svc through the edge, and the compiled Traefik file had not been regenerated since 13 Oct (GW-5's `X-Identity-Envelope` was missing too). Fixed 15 Dec 2026: GTRM compiler lists, recompiled artefact, compose label list; `TestCompiledArtefactMatchesTheMap` (compiler) and the widened `TestEdgeContract_ForwardAuthListsMatchVerify` now fail on either regression. Proven live through Traefik with an echo backend.

**Status:** ✅ Fixed. The live half (the gateway setting real values) still needs commercial-account-svc (§6).

---

## Summary

| Deviation | Spec Ref | Tracker | Status |
|-----------|----------|---------|--------|
| S5-D1 placement | S5-D1 | D1-5.F16 | 🧭 Decision |
| AU-27 sender-constrained | AU-27 | D1-5.F20 | 🧭 Decision |
| S5-B2 console bypass | S5-B2 | D1-5.F17, GW-5 | 🟡 Partial |
| GW-FE admin surface | GW-FE-1 | Decisions taken | Documented |
| M-01/S4-B1 mTLS edge | M-01, S4-B1 | D1-5.F18 | ⛔ Blocked |
| Commercial-account-svc live | GW-3, S3-D1 | GW-8 | 🟡 Partial |
| Residency gate fail-closed | INT-01 M7 | GW-1 | ✅ Implemented |
| CARTA fail-closed writes | S5-D2, AU-23 | D1-5c | ✅ Implemented |
| Trusted proxy defaults | GW-2, S5-D3 | GW-2 | ✅ Implemented |
| Login rate limit bucket | GW-2, AU-04 | GW-2 | ✅ Implemented |
| Admin token from file | GW-4 | GW-4 | ✅ Implemented |
| Audience exchange rollout | GW-5, IAM-1, AU-12 | GW-5, G-1 | ✅ Implemented |
| E2E script rewrite | G-2 | GW-6a | ✅ Rewritten 15 Dec (36/0/1) |
| SPEC_DEVIATIONS + audit | G-3, G-4 | GW-6b | ✅ Done 15 Dec (audit 62/0) |
| CARTA placeholder inputs | Doc 05 §3.11 | D1-5.F04 | 🧭 Blocked (posture data) |
| Tenant before risk | — | — | ✅ Implemented 15 Dec |
| Commercial headers at the edge | S3-D1 | D1-5.F10 | ✅ Fixed 15 Dec |

---

**Next review:** when a device-posture source exists (§15), commercial-account-svc runs (§6), or S5-B2 starts the audience rollout (§12).