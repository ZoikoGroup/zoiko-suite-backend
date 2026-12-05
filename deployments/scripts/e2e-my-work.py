#!/usr/bin/env python3
"""Live checks for My Work -> Tasks & Approvals (ZS-MW-TA-001) on workflow-svc.

GET /v1/workflows/mine lists the caller's own work with no WORKFLOW_READ grant;
a past decider can still open what they decided; the approver the current stage
waits on may request changes (rationale required, initiator refused).

Personas (seed-demo-principals): cfo@ starts the request, legal.counsel@ decides
stage 1, admin@ decides stage 2, hr.director@ is not on it.

Needs postgres, redis, kafka, mtls-management-svc, identity-svc, tenant-svc,
access-control-svc, authorization-svc and workflow-svc (:8090) up.

Usage: python3 e2e-my-work.py
Each run starts two new E2E_MY_WORK workflows in the demo tenant.
"""

import json
import sys
import urllib.error
import urllib.request
import uuid
from datetime import datetime, timezone

TENANT = "11111111-1111-1111-1111-111111111111"
ENTITY = "22222222-2222-2222-2222-222222222222"
ADMIN = "33333333-3333-3333-3333-333333333333"
CFO = "55555555-5555-5555-5555-555555555555"
LEGAL = "66666666-6666-6666-6666-666666666666"
HR = "77777777-7777-7777-7777-777777777777"
CREDS = {
    ADMIN: ("admin@zoikosuite.com", "Zoiko@Governance1"),
    CFO: ("cfo@zoikosuite.com", "Zoiko@Finance2026!"),
    LEGAL: ("legal.counsel@zoikosuite.com", "Zoiko@Legal2026!"),
    HR: ("hr.director@zoikosuite.com", "Zoiko@People2026!"),
}
NAME = {ADMIN: "admin", CFO: "cfo", LEGAL: "legal", HR: "hr"}
IDENTITY = "http://127.0.0.1:8080"
WORKFLOW = "http://127.0.0.1:8090"

JWT = {}
RESULTS = {"pass": 0, "fail": 0}


def call(method, url, headers=None, body=None):
    data = json.dumps(body).encode() if body is not None else None
    req = urllib.request.Request(url, data=data, method=method, headers=dict(headers or {}))
    if data is not None:
        req.add_header("Content-Type", "application/json")
    try:
        with urllib.request.urlopen(req, timeout=30) as r:
            return r.status, r.headers, json.loads(r.read() or b"null")
    except urllib.error.HTTPError as e:
        raw = e.read()
        try:
            return e.code, e.headers, json.loads(raw)
        except ValueError:
            return e.code, e.headers, {"raw": raw[:300].decode("utf8", "replace")}
    except (urllib.error.URLError, OSError) as e:
        return 0, {}, {"error": f"unreachable: {e}"}


def headers(principal, write=False, extra=None):
    h = {
        "X-Tenant-Id": TENANT,
        "X-Principal-Id": principal,
        "X-Legal-Entity-Id": ENTITY,
        "X-Correlation-ID": "e2e-my-work-" + uuid.uuid4().hex[:12],
        "X-Request-Id": str(uuid.uuid4()),
        "X-Source-Channel": "api",
        "X-Source-System": "e2e-my-work",
    }
    if write:
        h["Idempotency-Key"] = str(uuid.uuid4())
        h["X-Occurred-At"] = datetime.now(timezone.utc).isoformat()
    if principal in JWT:
        h["Authorization"] = "Bearer " + JWT[principal]
    h.update(extra or {})
    return h


def sign_in(principal):
    email, password = CREDS[principal]
    s, _, b = call("POST", IDENTITY + "/v1/authenticate", {}, {"tenant_id": TENANT, "email": email, "password": password,
                                                             "client_id": "zoiko-console", "client_secret": "local-dev-console-client-secret"})
    if s != 200 or not isinstance(b, dict) or not b.get("access_token"):
        sys.exit(f"sign-in failed for {email}: HTTP {s} {b}")
    s, _, r = call("POST", IDENTITY + "/v1/context/resolve", headers(principal, write=True), {"bearer_token": b["access_token"], "legal_entity_id": ENTITY})
    if s != 200 or not r.get("envelope_jwt"):
        sys.exit(f"envelope resolve failed for {email}: HTTP {s} {r}")
    JWT[principal] = r["envelope_jwt"]


def check(name, ok, detail=""):
    RESULTS["pass" if ok else "fail"] += 1
    print(f"{'PASS' if ok else 'FAIL'}  {name}" + ("" if ok else f"  -- {detail}"))


def mine(principal, view):
    s, _, b = call("GET", f"{WORKFLOW}/v1/workflows/mine?view={view}&limit=200", headers(principal))
    return s, b


def ids_of(body):
    return {r["workflow_instance_id"]: r for r in (body or {}).get("records") or []}


def start(stages):
    key = str(uuid.uuid4())
    body = {"tenant_id": TENANT, "legal_entity_id": ENTITY, "workflow_type": "E2E_MY_WORK", "stages": stages}
    s, _, b = call("POST", f"{WORKFLOW}/v1/workflows", headers(CFO, write=True, extra={"Idempotency-Key": key, "X-Correlation-ID": key}), body)
    if s not in (200, 201):
        sys.exit(f"cfo could not start a workflow: HTTP {s} {b}")
    return b


def version(principal, wid):
    s, h, b = call("GET", f"{WORKFLOW}/v1/workflows/{wid}", headers(principal))
    return s, (h.get("ETag") if h else None) or f'"v{(b or {}).get("row_version")}"', b


def main():
    for p in CREDS:
        sign_in(p)
    print("signed in: cfo, legal, admin, hr\n")

    wf = start([{"stage_type": "SINGLE", "approver_principal_id": LEGAL, "due_at_hours": 6},
                {"stage_type": "SINGLE", "approver_principal_id": ADMIN}])
    wid = wf["workflow_instance_id"]
    print(f"started {wid} (cfo -> legal -> admin)\n")

    # 1. decide / requested views before any decision.
    s, b = mine(LEGAL, "decide")
    check("legal: GET /mine 200 without a listing grant", s == 200, f"HTTP {s} {b}")
    row = ids_of(b).get(wid)
    check("legal: decide view holds the new workflow", row is not None)
    check("legal: row carries both stages and its last transition", bool(row) and len(row.get("stages") or []) == 2 and row.get("last_transition") is not None, row)
    check("legal: response carries as_of", bool((b or {}).get("as_of")))
    for p in (ADMIN, CFO, HR):
        s, b = mine(p, "decide")
        check(f"{NAME[p]}: decide view does NOT hold it (stage 1 waits on legal)", s == 200 and wid not in ids_of(b), f"HTTP {s}")
    s, b = mine(CFO, "requested")
    check("cfo: requested view holds it", s == 200 and wid in ids_of(b), f"HTTP {s}")
    s, b = mine(LEGAL, "requested")
    check("legal: requested view does not hold it", s == 200 and wid not in ids_of(b), f"HTTP {s}")
    s, b = mine(LEGAL, "everything")
    check("unknown view -> 400", s == 400, f"HTTP {s} {b}")
    s, _, b = call("GET", f"{WORKFLOW}/v1/workflows/mine", {"X-Tenant-Id": TENANT})
    check("no principal -> 401", s == 401, f"HTTP {s} {b}")

    # 2. hr is not on it: nothing listed, and a guessed id is refused.
    s, _, b = call("GET", f"{WORKFLOW}/v1/workflows/{wid}", headers(HR))
    check("hr: GET the workflow by id -> 403", s == 403, f"HTTP {s} {b}")
    for view in ("decide", "requested", "decided"):
        s, b = mine(HR, view)
        check(f"hr: {view} view never holds it", s == 200 and wid not in ids_of(b), f"HTTP {s}")

    # 3. legal approves stage 1: it moves to admin and into legal's history.
    s, etag, _ = version(LEGAL, wid)
    s, _, b = call("POST", f"{WORKFLOW}/v1/workflows/{wid}/actions", headers(LEGAL, write=True, extra={"If-Match": etag}),
                   {"action": "APPROVE", "rationale": "e2e my-work: stage 1 fine"})
    check("legal: approve stage 1 -> 200", s == 200, f"HTTP {s} {b}")
    s, b = mine(LEGAL, "decide")
    check("legal: decide view no longer holds it", s == 200 and wid not in ids_of(b))
    s, b = mine(ADMIN, "decide")
    check("admin: decide view now holds it (stage 2)", s == 200 and wid in ids_of(b))
    s, b = mine(LEGAL, "decided")
    hist = ids_of(b).get(wid)
    act = (hist or {}).get("my_last_action") or {}
    check("legal: decided view holds it with my_last_action", s == 200 and hist is not None and act.get("acted_by") == LEGAL, hist)
    check("legal: my_last_action is the stage-1 decision", act.get("stage_order") == 1, act)
    s, b = mine(CFO, "decided")
    check("cfo: own request is never in decision history", s == 200 and wid not in ids_of(b))
    s, _, b = call("GET", f"{WORKFLOW}/v1/workflows/{wid}", headers(LEGAL))
    check("legal: past decider can still GET the workflow", s == 200, f"HTTP {s} {b}")
    s, _, b = call("GET", f"{WORKFLOW}/v1/workflows/{wid}/evidence", headers(LEGAL))
    check("legal: past decider can still read its evidence", s == 200 and isinstance(b, list) and len(b) >= 2, f"HTTP {s}")

    # 4. request changes: rationale required, initiator refused, approver allowed.
    s, etag, _ = version(ADMIN, wid)
    s, _, b = call("POST", f"{WORKFLOW}/v1/workflows/{wid}/request-changes", headers(ADMIN, write=True, extra={"If-Match": etag}), {"rationale": "  "})
    check("admin: request changes with no rationale -> 400", s == 400, f"HTTP {s} {b}")
    s, _, b = call("POST", f"{WORKFLOW}/v1/workflows/{wid}/request-changes", headers(CFO, write=True, extra={"If-Match": etag}), {"rationale": "mine"})
    check("cfo (initiator): request changes -> 403", s == 403, f"HTTP {s} {b}")
    s, _, b = call("POST", f"{WORKFLOW}/v1/workflows/{wid}/request-changes", headers(HR, write=True, extra={"If-Match": etag}), {"rationale": "not mine"})
    check("hr (not on it): request changes -> 403", s == 403, f"HTTP {s} {b}")

    # A second workflow whose stage-1 approver (legal) holds no WORKFLOW_ADMINISTER.
    wf2 = start([{"stage_type": "SINGLE", "approver_principal_id": LEGAL}, {"stage_type": "SINGLE", "approver_principal_id": ADMIN}])
    wid2 = wf2["workflow_instance_id"]
    s, etag, _ = version(LEGAL, wid2)
    s, _, b = call("POST", f"{WORKFLOW}/v1/workflows/{wid2}/request-changes", headers(LEGAL, write=True, extra={"If-Match": etag}),
                   {"rationale": "e2e my-work: attach the signed quote"})
    check("legal (current-stage approver): request changes -> 200", s == 200, f"HTTP {s} {b}")
    s, b = mine(CFO, "requested")
    lt = (ids_of(b).get(wid2) or {}).get("last_transition") or {}
    check("cfo: requested row shows the request for changes as last transition",
          lt.get("from_state") == "PENDING" and lt.get("to_state") == "PENDING" and not lt.get("stage_order") and lt.get("acted_by") == LEGAL, lt)
    s, b = mine(LEGAL, "decided")
    check("legal: the request for changes is in their decision history", s == 200 and wid2 in ids_of(b))

    print(f"\n{RESULTS['pass']} passed, {RESULTS['fail']} failed")
    sys.exit(1 if RESULTS["fail"] else 0)


if __name__ == "__main__":
    main()
