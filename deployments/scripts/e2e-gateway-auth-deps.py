#!/usr/bin/env python3
"""End-to-end check of gateway-auth-svc and every edge it depends on.

Rewritten 15 Dec 2026 from the gateway walkthrough (the 6 Nov version counted
skips and empty sections as passes, called commercial-account-svc on identity's
port and Traefik on :80, and exited 0 with failures). Each check crosses one
real edge of the local compose stack, so a failure names the edge that broke:

  identity-context-svc        JWKS (the gateway fetches it over mTLS), sign-in,
                              session introspection (revocation, AU-01)
  tenant-entity-registry-svc  GOV-01 context (jurisdiction, timezone, residency)
  carta-svc                   risk assessment (ALLOW recorded with the forwarded
                              method), or, when down: writes 503 + Retry-After
                              and the circuit breaker skipping it
  commercial-account-svc      best-effort plan lookup; breaker when down
  Traefik (zoiko-gateway)     GTRM tenant host: no token, spoofed tenant; the
                              walkthrough's echo route, when present: forged
                              identity/commercial headers replaced or stripped
  admin surface :8192         decision by id, token from the Docker secret

A SKIP is never a pass: it is listed and does not change the exit status.
The exit status is the number of FAILED checks.

Needs (minimum): postgres redis kafka, mtls-management-svc, identity-context-svc,
tenant-entity-registry-svc, access-control-svc, authorization-svc,
gateway-auth-svc. carta-svc, commercial-account-svc and Traefik are each checked
in whichever state they are in. Run seed-demo-rbac.ps1 first.

    python deployments/scripts/e2e-gateway-auth-deps.py [--no-db] [--no-admin]
"""
import argparse, collections, http.client, json, os, ssl, subprocess, sys, time, urllib.error, urllib.request, uuid

sys.stdout.reconfigure(encoding="utf-8")

TENANT = "11111111-1111-1111-1111-111111111111"
ENTITY = "22222222-2222-2222-2222-222222222222"
ADMIN = "33333333-3333-3333-3333-333333333333"
H = "127.0.0.1"
GATEWAY, ADMIN_API, IDENTITY, REGISTRY = f"http://{H}:8092", f"http://{H}:8192", f"http://{H}:8080", f"http://{H}:8081"
CARTA, COMMERCIAL, TRAEFIK_API = f"http://{H}:8142", f"http://{H}:8144", f"http://{H}:8091"
TRAEFIK_TLS_PORT = 8443
CLIENT_ID = os.environ.get("IDENTITY_CONSOLE_CLIENT_ID", "zoiko-console")
CLIENT_SECRET = os.environ.get("IDENTITY_CONSOLE_CLIENT_SECRET", "local-dev-console-client-secret")
EMAIL = os.environ.get("E2E_ADMIN_EMAIL", "admin@zoikosuite.com")
PASSWORD = os.environ.get("E2E_ADMIN_PASSWORD", "Zoiko@Governance1")
PG = os.environ.get("PG_CONTAINER", "zoiko-postgres")

results = []  # (status, name, detail)


def check(name, ok, detail=""):
    results.append(("PASS" if ok else "FAIL", name, detail))
    print(f"{'PASS' if ok else 'FAIL'}  {name}" + (f"  — {detail}" if detail else ""), flush=True)


def skip(name, why):
    results.append(("SKIP", name, why))
    print(f"SKIP  {name}  — {why}", flush=True)


def section(title):
    print(f"\n--- {title} ---", flush=True)


def call(method, url, headers=None, body=None, timeout=15):
    data = json.dumps(body).encode() if body is not None else None
    req = urllib.request.Request(url, data=data, method=method, headers={**({"Content-Type": "application/json"} if data else {}), **(headers or {})})
    try:
        with urllib.request.urlopen(req, timeout=timeout) as r:
            status, hdrs, raw = r.status, {k.lower(): v for k, v in r.headers.items()}, r.read()
    except urllib.error.HTTPError as e:
        status, hdrs, raw = e.code, {k.lower(): v for k, v in e.headers.items()}, e.read()
    except (urllib.error.URLError, OSError) as e:
        return 0, {}, {"error": f"unreachable: {e}"}
    try:
        return status, hdrs, json.loads(raw) if raw else {}
    except ValueError:
        return status, hdrs, {"raw": raw[:200].decode("utf8", "replace")}


def context_headers(jwt=None, write=False):
    rid = str(uuid.uuid4())
    h = {"X-Tenant-Id": TENANT, "X-Principal-Id": ADMIN, "X-Legal-Entity-Id": ENTITY,
         "X-Correlation-ID": "e2e-gw-" + rid[:8], "X-Request-Id": rid, "X-Source-Channel": "api"}
    if jwt:
        h["Authorization"] = "Bearer " + jwt
    if write:
        h["Idempotency-Key"] = str(uuid.uuid4())
    return h


def sign_in():
    """Password sign-in with the console's confidential client, then the
    signed envelope for the demo entity."""
    s, _, b = call("POST", f"{IDENTITY}/v1/authenticate", body={
        "tenant_id": TENANT, "email": EMAIL, "password": PASSWORD, "client_id": CLIENT_ID, "client_secret": CLIENT_SECRET})
    if s != 200 or "access_token" not in b:
        return None, None, f"authenticate {s}: {str(b)[:120]}"
    s, _, ctx = call("POST", f"{IDENTITY}/v1/context/resolve", context_headers(write=True),
                     {"bearer_token": b["access_token"], "legal_entity_id": ENTITY})
    if s != 200 or not ctx.get("envelope_jwt"):
        return None, None, f"resolve {s}: {str(ctx)[:120]}"
    return ctx["envelope_jwt"], b["access_token"], ""


def verify(method, uri, token=None, extra=None):
    """/verify as Traefik's ForwardAuth calls it: an outer GET describing the
    forwarded request in X-Forwarded-*."""
    h = {"X-Forwarded-Method": method, "X-Forwarded-Uri": uri, "X-Forwarded-Proto": "https",
         "X-Correlation-Id": str(uuid.uuid4())}
    if token:
        h["Authorization"] = "Bearer " + token
    h.update(extra or {})
    t = time.time()
    s, hdrs, b = call("GET", f"{GATEWAY}/verify", h)
    return s, hdrs, b, (time.time() - t) * 1000


def psql(db, sql):
    r = subprocess.run(["docker", "exec", PG, "psql", "-U", "postgres", "-d", db, "-Atc", sql], capture_output=True, text=True)
    return r.stdout.strip() if r.returncode == 0 else None


def edge(host, token=None, extra=None, method="GET", path="/v1/policies"):
    c = http.client.HTTPSConnection(H, TRAEFIK_TLS_PORT, context=ssl._create_unverified_context(), timeout=20)
    h = {"Host": host}
    if token:
        h["Authorization"] = "Bearer " + token
    h.update(extra or {})
    c.request(method, path, headers=h)
    r = c.getresponse()
    body = r.read().decode(errors="replace")
    return r.status, {k.lower(): v for k, v in r.getheaders()}, body


def main():
    ap = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    ap.add_argument("--no-db", action="store_true", help="skip the carta-svc assessment check read from the carta DB")
    ap.add_argument("--no-admin", action="store_true", help="skip the :8192 admin surface (needs docker to read the token)")
    a = ap.parse_args()

    section("identity-context-svc")
    s, _, jwks = call("GET", f"{IDENTITY}/.well-known/jwks.json")
    check("JWKS publishes signing keys", s == 200 and len(jwks.get("keys", [])) > 0, f"status {s}, {len(jwks.get('keys', []))} key(s)")
    s, _, _ = call("GET", f"{GATEWAY}/readyz")
    check("gateway /readyz (fetches the JWKS over mTLS)", s == 200, f"status {s}")
    tok, _, why = sign_in()
    check("sign-in and envelope resolve", tok is not None, why or "envelope issued")
    if not tok:
        return finish()

    section("gateway /verify: identity")
    s, h, b, _ = verify("GET", "/policy-svc/v1/policies")
    check("no token -> 401 no_token", s == 401 and h.get("x-auth-denial-reason") == "no_token", f"{s} {h.get('x-auth-denial-reason')}")
    check("refusal carries a decision id and a problem body", bool(h.get("x-gateway-decision-id")) and "application/problem+json" in h.get("content-type", ""))
    s, h, _, _ = verify("GET", "/policy-svc/v1/policies", "not.a.token")
    check("garbage token -> 401 invalid_token", s == 401 and h.get("x-auth-denial-reason") == "invalid_token", f"{s} {h.get('x-auth-denial-reason')}")
    s, h, _, _ = verify("GET", "/policy-svc/v1/policies", tok, {"X-Source-Channel": "system", "X-Assurance-Level": "MFA"})
    check("valid envelope -> 200", s == 200, f"status {s} {h.get('x-auth-denial-reason')}")
    for name, want in [("x-principal-id", ADMIN), ("x-tenant-id", TENANT), ("x-legal-entity-id", ENTITY)]:
        check(f"{name} from the verified envelope", h.get(name) == want, f"got {h.get(name)}")
    check("caller cannot set the channel (envelope wins, basis verified)",
          h.get("x-source-channel") == "web" and h.get("x-source-channel-basis") == "verified", f"{h.get('x-source-channel')}/{h.get('x-source-channel-basis')}")
    check("caller cannot set the assurance level", h.get("x-assurance-level") == "SINGLE_FACTOR", f"got {h.get('x-assurance-level')} (password sign-in)")
    check("X-Authn-Age-Seconds from auth_time", (h.get("x-authn-age-seconds") or "").isdigit(), f"got {h.get('x-authn-age-seconds')}")
    s, h2, _, _ = verify("GET", "/v1/policies", tok, {"X-Zoiko-Resolved-Tenant-Id": "tenant_acme_eu"})
    check("token tenant != resolved tenant -> 403 tenant_hostname_mismatch", s == 403 and h2.get("x-auth-denial-reason") == "tenant_hostname_mismatch", f"{s} {h2.get('x-auth-denial-reason')}")

    section("gateway /verify: admission")
    for uri, want in [("/v2/policies", 400), ("/policy-svc/v2/policies", 400), ("/policy-svc/v1/policies", 200)]:
        s, h3, _, _ = verify("GET", uri, tok)
        check(f"version gate {uri} -> {want}", s == want, f"{s} {h3.get('x-auth-denial-reason')}")

    section("tenant-entity-registry-svc (GOV-01)")
    s, _, ent = call("GET", f"{REGISTRY}/v1/entities/{ENTITY}", context_headers(tok))
    juris = ent.get("primary_jurisdiction_id") if isinstance(ent, dict) else None
    if s == 200 and juris:
        check("X-Jurisdiction-Context is the registry's entity jurisdiction", h.get("x-jurisdiction-context") == juris, f"header {h.get('x-jurisdiction-context')} registry {juris}")
    else:
        check("registry entity read (ENTITY_READ)", False, f"status {s}: {str(ent)[:120]}")
    check("X-Timezone and X-Residency-Policy-Id resolved", bool(h.get("x-timezone")) and bool(h.get("x-residency-policy-id")),
          f"{h.get('x-timezone')} / {h.get('x-residency-policy-id')}")

    section("revocation (AU-01)")
    tok2, _, why = sign_in()
    if tok2:
        # /v1/logout ends the session the presented envelope belongs to.
        s, _, _ = call("POST", f"{IDENTITY}/v1/logout", {"Authorization": "Bearer " + tok2}, {})
        time.sleep(6)  # the gateway reuses live answers for IDENTITY_REVOCATION_TTL_SECONDS (5)
        s2, h4, _, _ = verify("GET", "/policy-svc/v1/policies", tok2)
        check("ended session -> 401 session_revoked within the TTL", s2 == 401 and h4.get("x-auth-denial-reason") == "session_revoked", f"logout {s}, verify {s2} {h4.get('x-auth-denial-reason')}")
    else:
        check("second sign-in for the revocation check", False, why)

    section("carta-svc (risk) and the dependency breaker")
    carta_up = call("GET", f"{CARTA}/healthz", timeout=3)[0] == 200
    if carta_up:
        s, h5, _, _ = verify("POST", "/policy-svc/v1/policies", tok)
        check("carta up: a write is scored and allowed", s == 200, f"{s} {h5.get('x-auth-denial-reason')}")
        if a.no_db:
            skip("carta assessment records the forwarded method", "--no-db")
        else:
            row = psql("carta", "select context->>'action_requested' from carta_assessments order by assessment_timestamp desc limit 1")
            check("carta assessment records the forwarded method", row == "POST /policy-svc/v1/policies", f"newest row: {row}")
    else:
        rows = [verify("POST", "/policy-svc/v1/policies", tok) for _ in range(4)]
        check("carta down: writes -> 503 carta_unavailable", all(r[0] == 503 and r[1].get("x-auth-denial-reason") == "carta_unavailable" for r in rows), str([r[0] for r in rows]))
        check("every carta_unavailable says when to retry", all((r[1].get("retry-after") or "").isdigit() for r in rows), str([r[1].get("retry-after") for r in rows]))
        check("breaker open: the refusal is immediate (< 500 ms)", rows[-1][3] < 500, f"{rows[-1][3]:.0f} ms, Retry-After {rows[-1][1].get('retry-after')}")
        s, _, _, ms = verify("GET", "/policy-svc/v1/policies", tok)
        check("carta down: reads pass unscored", s == 200, f"status {s}")
    try:
        with urllib.request.urlopen(f"{GATEWAY}/metrics", timeout=5) as r:
            text = r.read().decode()
    except (urllib.error.URLError, OSError) as e:
        text = str(e)
    check("breaker state metric exported", "gateway_auth_dependency_breaker_state" in text)

    section("commercial-account-svc (best effort)")
    if call("GET", f"{COMMERCIAL}/healthz", timeout=3)[0] == 200:
        s, h6, _, _ = verify("GET", "/policy-svc/v1/policies", tok)
        if h6.get("x-commercial-plan"):
            check("X-Commercial-Plan set from the account", True, h6.get("x-commercial-plan"))
        else:
            skip("X-Commercial-Plan set from the account", "commercial-account-svc is up but holds no account for tenant 1111")
    else:
        times = [verify("GET", "/policy-svc/v1/policies", tok)[3] for _ in range(4)]
        check("commercial down: allowed reads stop waiting for it (breaker)", times[-1] < 500, " / ".join(f"{t:.0f}" for t in times) + " ms")

    section("throttles")
    xff = "203.0.113.%d" % (int(time.time()) % 200 + 20)
    res = [verify("POST", "/v1/authenticate", None, {"X-Forwarded-For": xff}) for _ in range(25)]
    first = next((i + 1 for i, r in enumerate(res) if r[0] == 429), None)
    check("AU-04: 25 sign-in attempts from one address -> 429 before the 25th", first is not None and first < 25,
          f"first 429 at attempt {first}, Retry-After {next((r[1].get('retry-after') for r in res if r[0] == 429), None)}")
    s, h7, _, _ = verify("POST", "/v1/authenticate", None, {"X-Forwarded-For": "203.0.113.250"})
    check("another address is not throttled", s != 429, f"status {s}")
    bad = [verify("GET", "/v1/x", "bad.token.value", {"X-Forwarded-For": "198.51.100.%d" % (int(time.time()) % 200 + 20)})[0] for _ in range(22)]
    check("failed-authentication throttle (compose: 1/s, burst 20)", 429 in bad, f"{dict(collections.Counter(bad))}")

    section("admin surface (:8192)")
    if a.no_admin:
        skip("admin decision lookup", "--no-admin")
    else:
        tokfile = subprocess.run(["docker", "run", "--rm", "-v", "deployments_gateway_admin_token:/t:ro", "alpine:3.19", "cat", "/t/token"],
                                 capture_output=True, text=True).stdout.strip()
        if not tokfile:
            check("admin token readable from the secret volume", False, "volume deployments_gateway_admin_token has no token")
        else:
            s, _, _ = call("GET", f"{ADMIN_API}/internal/v1/gateway/denied")
            check("admin surface refuses a missing credential", s == 401, f"status {s}")
            _, h8, _, _ = verify("GET", "/v1/e2e-admin?secret=x")
            did = h8.get("x-gateway-decision-id")
            s, _, d = call("GET", f"{ADMIN_API}/internal/v1/gateway/decisions/{did}", {"Authorization": "Bearer " + tokfile})
            check("decision by id, query string not stored", s == 200 and d.get("path") == "/v1/e2e-admin" and d.get("outcome") == "no_token", f"{s} {d.get('path')} {d.get('outcome')}")
            s, _, _ = call("GET", f"{GATEWAY}/internal/v1/gateway/denied")
            check("admin surface is not on the public port", s == 404, f":8092 answered {s}")

    section("Traefik edge (GTRM)")
    try:
        s, h9, _ = edge("acme.zoikosuite.dev.internal")
        edge_up = True
    except OSError as e:
        edge_up, why = False, str(e)
    if not edge_up:
        skip("edge checks", f"Traefik not on :{TRAEFIK_TLS_PORT} ({why})")
    else:
        check("tenant host, no token -> 401 no_token", s == 401 and h9.get("x-auth-denial-reason") == "no_token", f"{s} {h9.get('x-auth-denial-reason')}")
        s, h9, _ = edge("acme.zoikosuite.dev.internal", tok, {"X-Zoiko-Resolved-Tenant-Id": TENANT})
        check("tenant 1111's token on acme's host -> 403 (client copy stripped, GTRM stamps acme)", s == 403 and h9.get("x-auth-denial-reason") == "tenant_hostname_mismatch", f"{s} {h9.get('x-auth-denial-reason')}")
        s, _, routers = call("GET", f"{TRAEFIK_API}/api/http/routers")
        if any(r.get("name", "").startswith("edge-echo") for r in (routers if isinstance(routers, list) else [])):
            forged = {"X-Principal-Id": "evil", "X-Assurance-Level": "MFA", "X-Source-Channel-Basis": "forged",
                      "X-Commercial-Plan": "enterprise-forged", "X-Org-Unit-Id": "evil-org", "X-Identity-Envelope": "forged.jwt"}
            s, _, body = edge("echo.zoikosuite.dev.internal", tok, forged)
            got = json.loads(body) if s == 200 else {}
            check("echo backend sees the verified principal", got.get("X-Principal-Id") == ADMIN, str(got.get("X-Principal-Id")))
            leaked = [k for k in ("X-Commercial-Plan", "X-Org-Unit-Id", "X-Identity-Envelope", "X-Assurance-Level", "X-Source-Channel-Basis") if got.get(k) == forged[k]]
            check("no forged identity or commercial header reaches the backend", s == 200 and not leaked, f"leaked: {leaked}" if leaked else "all replaced or stripped")
        else:
            skip("forged headers at a backend", "no edge-echo route (walkthrough harness: D:/zoikocomp/.cache/edge-walk)")

    section("per-service audience (GW-5)")
    skip("audience exchange at /verify", "covered by TestVerify_ExchangesForRouteAudience; live rollout blocked on S5-B2 (no GATEWAY_AUDIENCE_ROUTES, no gateway OAuth client)")
    return finish()


def finish():
    c = collections.Counter(r[0] for r in results)
    print(f"\n=== Summary: {c['PASS']} passed, {c['FAIL']} failed, {c['SKIP']} skipped ===")
    for st, name, detail in results:
        if st != "PASS":
            print(f"  {st}: {name} — {detail}")
    return c["FAIL"]


if __name__ == "__main__":
    sys.exit(main())
