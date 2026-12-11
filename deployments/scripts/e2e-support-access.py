"""Live end-to-end check of self-service support access (11 Dec 2026).

A person asks for help for themselves, picks a support agent, an administrator
approves, the agent reads that person's identity records under the grant, and
the person ends it. Runs against the local stack (identity-context-svc :8080,
authorization-svc :8089, Postgres in zoiko-postgres).

Each run creates two throwaway people (an "E2E Support Subject" and an "E2E
Support Agent"), assigns the agent SUPPORT_AGENT as the seed admin, and leaves
them in place (they hold nothing else).

Usage: python e2e-support-access.py
"""
import json
import subprocess
import sys
import time
import urllib.error
import urllib.request
import uuid
from datetime import datetime, timezone

IDENTITY = "http://127.0.0.1:8080"
AUTHZ = "http://127.0.0.1:8089"
TENANT = "11111111-1111-1111-1111-111111111111"
ENTITY = "22222222-2222-2222-2222-222222222222"
ADMIN = ("33333333-3333-3333-3333-333333333333", "admin@zoikosuite.com", "Zoiko@Governance1")
SEED_ADMIN = ("5eed0000-0000-4000-8000-00000000a001", "seed.admin@zoiko.local", "Seed@Admin2026!")
SUPPORT_AGENT_ROLE = "5eed0000-0000-4000-8000-00000000a040"
PASSWORD = "Zoiko@Console2026!"

results = []


def check(name, cond, detail=""):
    results.append(bool(cond))
    print(("PASS " if cond else "FAIL ") + name + (f"  [{detail}]" if detail else ""))
    return bool(cond)


def call(method, url, headers=None, body=None, timeout=30):
    data = None if body is None else json.dumps(body).encode()
    req = urllib.request.Request(url, method=method, data=data, headers={"Content-Type": "application/json", **(headers or {})})
    try:
        with urllib.request.urlopen(req, timeout=timeout) as r:
            raw = r.read()
            return r.status, json.loads(raw) if raw else {}
    except urllib.error.HTTPError as e:
        raw = e.read()
        try:
            return e.code, json.loads(raw) if raw else {}
        except ValueError:
            return e.code, {"raw": raw[:200].decode(errors="replace")}


def hdrs(principal, jwt=None, write=False, extra=None):
    h = {"X-Tenant-Id": TENANT, "X-Principal-Id": principal, "X-Legal-Entity-Id": ENTITY,
         "X-Correlation-ID": "e2e-support-" + uuid.uuid4().hex[:12], "X-Request-Id": str(uuid.uuid4()),
         "X-Source-Channel": "api", "X-Source-System": "e2e-support-access"}
    if write:
        h["Idempotency-Key"] = str(uuid.uuid4())
        h["X-Occurred-At"] = datetime.now(timezone.utc).isoformat()
    if jwt:
        h["Authorization"] = "Bearer " + jwt
    h.update(extra or {})
    return h


def sign_in(principal, email, password, support_context_id=None):
    """Password sign-in and envelope. Returns (status, envelope_jwt or body)."""
    s, b = call("POST", IDENTITY + "/v1/authenticate", {}, {"tenant_id": TENANT, "email": email, "password": password,
                                                           "client_id": "zoiko-console", "client_secret": "local-dev-console-client-secret"})
    if s != 200 or not b.get("access_token"):
        sys.exit(f"sign-in failed for {email}: HTTP {s} {b}")
    extra = {"X-Support-Context-Id": support_context_id} if support_context_id else None
    s, r = call("POST", IDENTITY + "/v1/context/resolve", hdrs(principal, write=True, extra=extra),
                {"bearer_token": b["access_token"], "legal_entity_id": ENTITY})
    return s, (r.get("envelope_jwt") if s in (200, 201) else r), r


def jwt_claims(jwt):
    import base64
    part = jwt.split(".")[1]
    return json.loads(base64.urlsafe_b64decode(part + "=" * (-len(part) % 4)))


def psql(db, sql):
    out = subprocess.run(["docker", "exec", "zoiko-postgres", "psql", "-U", "postgres", "-d", db, "-Atc", sql],
                         capture_output=True, text=True)
    return out.stdout.strip()


def new_person(admin_jwt, name, email):
    s, p = call("POST", IDENTITY + "/v1/principals", hdrs(ADMIN[0], admin_jwt, write=True),
                {"display_name": name, "principal_type": "HUMAN", "email": email, "invite": True})
    if s >= 300:
        sys.exit(f"create {email}: HTTP {s} {p}")
    pid = p["principal_id"]
    s, link = call("GET", f"{IDENTITY}/v1/dev/credential-links/{pid}?purpose=activation", {"X-Tenant-Id": TENANT})
    token = link["link"].split("token=", 1)[1]
    s, b = call("POST", IDENTITY + "/v1/account/activate", {"X-Tenant-Id": TENANT}, {"token": token, "password": PASSWORD})
    if s >= 300:
        sys.exit(f"activate {email}: HTTP {s} {b}")
    return pid


def main():
    for name, url in [("identity-context-svc", IDENTITY + "/health"), ("authorization-svc", AUTHZ + "/readyz")]:
        s, _ = call("GET", url, timeout=5)
        check(f"health {name}", s == 200, f"HTTP {s}")

    run = uuid.uuid4().hex[:6]
    _, admin_jwt, _ = sign_in(*ADMIN)
    subject = new_person(admin_jwt, f"E2E Support Subject {run}", f"e2e.support.subject.{run}@zoikosuite.com")
    agent = new_person(admin_jwt, f"E2E Support Agent {run}", f"e2e.support.agent.{run}@zoikosuite.com")
    print(f"subject {subject}  agent {agent}")
    _, subject_jwt, _ = sign_in(subject, f"e2e.support.subject.{run}@zoikosuite.com", PASSWORD)
    _, agent_jwt, _ = sign_in(agent, f"e2e.support.agent.{run}@zoikosuite.com", PASSWORD)

    # ── the agent is not a support agent yet ────────────────────────────────
    s, b = call("POST", IDENTITY + "/v1/me/support-requests", hdrs(subject, subject_jwt, write=True),
                {"support_principal_id": agent, "reason_code": "CUSTOMER_TICKET",
                 "justification": "E2E: my profile details look wrong, please check them.", "ttl_seconds": 900})
    check("a helper without SUPPORT_AGENT is refused", s == 422 and b.get("code") == "support_helper_not_eligible", f"HTTP {s} {b.get('code')}")

    _, seed_jwt, _ = sign_in(*SEED_ADMIN)
    s, a = call("POST", AUTHZ + "/v1/admin/role-assignments", hdrs(SEED_ADMIN[0], seed_jwt, write=True),
                {"principal_id": agent, "role_id": SUPPORT_AGENT_ROLE, "legal_entity_id": ENTITY,
                 "effective_from": "2020-01-01T00:00:00Z", "assigned_by": SEED_ADMIN[0]})
    assignment = a.get("principal_role_assignment_id") or a.get("assignment_id")
    status = a.get("approval_status") or a.get("status")
    if s < 300 and status and "PENDING" in str(status).upper():
        s2, a2 = call("POST", f"{AUTHZ}/v1/admin/role-assignments/{assignment}/approve", hdrs(ADMIN[0], admin_jwt, write=True), {"reason": "e2e support agent"})
        check("SUPPORT_AGENT assignment approved by a second administrator", s2 < 300, f"HTTP {s2} {a2}")
    check("SUPPORT_AGENT assigned to the agent", s < 300, f"HTTP {s} status={status}")

    # Identity caches each authorization answer for 5 s, so the refusal above
    # stands for a few seconds after the assignment: poll, as a person would
    # simply see the agent appear.
    deadline = time.time() + 15
    while True:
        s, b = call("GET", IDENTITY + "/v1/me/support-agents", hdrs(subject, subject_jwt))
        ids = [x["principal_id"] for x in b.get("items", [])]
        if agent in ids or time.time() > deadline:
            break
        time.sleep(1)
    check("the subject's agent list shows the agent", s == 200 and agent in ids and subject not in ids, f"HTTP {s} {len(ids)} agents")

    # ── the subject asks for help ───────────────────────────────────────────
    s, req = call("POST", IDENTITY + "/v1/me/support-requests", hdrs(subject, subject_jwt, write=True, extra={"X-Principal-Id": ADMIN[0]}),
                  {"support_principal_id": agent, "reason_code": "CUSTOMER_TICKET",
                   "justification": "E2E: my profile details look wrong, please check them.", "ttl_seconds": 900})
    check("a header naming someone else is refused (identity is the envelope)", s == 403, f"HTTP {s} {req.get('code')}")
    s, req = call("POST", IDENTITY + "/v1/me/support-requests", hdrs(subject, subject_jwt, write=True),
                  {"support_principal_id": agent, "reason_code": "CUSTOMER_TICKET",
                   "justification": "E2E: my profile details look wrong, please check them.", "ttl_seconds": 900})
    sc_id = req.get("support_context_id", "")
    check("the subject's request is recorded, pending, with no approver named",
          s == 202 and req.get("approval_status") == "PENDING_APPROVAL" and req.get("subject_principal_id") == subject
          and req.get("requested_by_principal_id") == subject and not req.get("approver_principal_id"), f"HTTP {s} {sc_id}")
    s, mine = call("GET", IDENTITY + "/v1/me/support-requests", hdrs(agent, agent_jwt))
    roles = {x["support_context_id"]: x.get("my_role") for x in mine.get("items", [])}
    check("the agent sees it in their queue as helper", roles.get(sc_id) == "helper", f"HTTP {s}")

    st, _, body = sign_in(agent, f"e2e.support.agent.{run}@zoikosuite.com", PASSWORD, sc_id)
    check("before approval: resolve under the grant refused", st == 401 and body.get("code") == "BREAK_GLASS_EXPIRED", f"HTTP {st} {body.get('code')}")

    # ── approval ─────────────────────────────────────────────────────────────
    approve_url = f"{IDENTITY}/v1/context/support/{sc_id}/approve"
    s, b = call("POST", approve_url, hdrs(agent, agent_jwt, write=True, extra={"If-Match": '"v1"'}), {})
    check("the helper cannot approve", s == 403, f"HTTP {s} {b.get('code')}")
    s, b = call("POST", approve_url, hdrs(ADMIN[0], admin_jwt, write=True, extra={"If-Match": '"v1"'}), {})
    check("an administrator approves the open request", s == 200 and b.get("approval_status") == "APPROVED", f"HTTP {s} {b}")
    check("the approver is recorded", psql("identity_context", f"select approver_principal_id from support_contexts where support_context_id='{sc_id}'") == ADMIN[0])

    deadline = time.time() + 20
    session_row = ""
    while time.time() < deadline:
        session_row = psql("authorization_svc", f"select status||'|'||coalesce(subject_principal_id,'')||'|'||read_only||'|'||array_to_string(allowed_actions,',') from support_sessions where support_context_id='{sc_id}'")
        if session_row:
            break
        time.sleep(1)
    check("authorization-svc made a support session from the grant", session_row == f"ACTIVE|{subject}|false|IDENTITY_CONTEXT_CACHE_REFRESH", session_row)

    # ── the agent works under the grant ────────────────────────────────────
    st, grant_jwt, body = sign_in(agent, f"e2e.support.agent.{run}@zoikosuite.com", PASSWORD, sc_id)
    claims = jwt_claims(grant_jwt) if st in (200, 201) else {}
    check("the agent resolves under the grant; the envelope names it", st in (200, 201) and claims.get("support_context_id") == sc_id,
          f"HTTP {st} {claims.get('support_context_id')}")
    if st not in (200, 201):
        return

    def get(path, jwt):
        return call("GET", IDENTITY + path, hdrs(agent, jwt))

    s, b = get(f"/v1/principals/{subject}", grant_jwt)
    check("reads the subject's profile", s == 200 and b.get("principal_id") == subject, f"HTTP {s}")
    s, b = get(f"/v1/context/sessions?filter[principal_id]={subject}", grant_jwt)
    check("reads the subject's sessions", s == 200, f"HTTP {s}")
    s, b = get(f"/v1/authentication-events?filter[principal_id]={subject}", grant_jwt)
    check("reads the subject's sign-in events", s == 200, f"HTTP {s} {len(b.get('items', []))} events")
    s, b = get(f"/v1/principals/{ADMIN[0]}", grant_jwt)
    check("cannot read anyone else", s == 403, f"HTTP {s}")
    s, b = get("/v1/context/sessions", grant_jwt)
    check("cannot list everyone's sessions", s == 403, f"HTTP {s}")
    s, b = get(f"/v1/principals/{subject}", agent_jwt)
    check("without the grant, the same read is refused", s == 403, f"HTTP {s}")
    s, b = call("POST", IDENTITY + "/v1/context/cache/refresh", hdrs(agent, grant_jwt, write=True), {})
    check("may refresh the context cache (the one allowed write)", s == 200, f"HTTP {s} {b}")
    s, b = call("PUT", f"{IDENTITY}/v1/principals/{subject}/status", hdrs(agent, grant_jwt, write=True, extra={"If-Match": '"v2"'}),
                {"status": "SUSPENDED", "reason": "e2e"})
    check("cannot change the subject (write refused)", s == 403, f"HTTP {s} {b.get('code')}")
    basis = psql("authorization_svc", f"select decision_basis||'|'||coalesce(session_kind,'') from access_decision_log where principal_id='{agent}' and decision_outcome='GRANTED' and action_type='IDENTITY_PRINCIPAL_READ' order by decided_at desc limit 1")
    check("the grant decision is tagged with the support session", basis.startswith("support:session=") and basis.endswith("|SUPPORT"), basis)

    # ── the subject ends it ─────────────────────────────────────────────────
    s, b = call("POST", f"{IDENTITY}/v1/me/support-requests/{sc_id}/end", hdrs(subject, subject_jwt, write=True), {})
    check("the subject ends the grant", s == 200 and b.get("ended") is True, f"HTTP {s}")
    s, b = get(f"/v1/principals/{subject}", grant_jwt)
    check("the agent's next read is refused at once", s == 403 and b.get("code") == "support_context_ended", f"HTTP {s} {b.get('code')}")
    deadline, status = time.time() + 20, ""
    while time.time() < deadline:
        status = psql("authorization_svc", f"select status from support_sessions where support_context_id='{sc_id}'")
        if status == "REVOKED":
            break
        time.sleep(1)
    check("authorization-svc revoked the support session", status == "REVOKED", status)
    st, _, body = sign_in(agent, f"e2e.support.agent.{run}@zoikosuite.com", PASSWORD, sc_id)
    check("the ended grant cannot be used to sign in", st == 401 and body.get("code") == "BREAK_GLASS_REQUIRED", f"HTTP {st} {body.get('code')}")
    reason = psql("identity_context", f"select revocation_reason from support_contexts where support_context_id='{sc_id}'")
    check("recorded as ended by the subject", reason == "ENDED_BY_SUBJECT", reason)


if __name__ == "__main__":
    main()
    print(f"\n{sum(results)}/{len(results)} checks passed")
    sys.exit(0 if all(results) else 1)
