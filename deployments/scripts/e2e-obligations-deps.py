#!/usr/bin/env python3
"""Live end-to-end check of obligations-svc and its dependencies (17 Dec 2026).

Replaces the earlier script, which sent no identity envelope and used
invented tenant, entity and principal ids, so nothing in it ran against the
stack. This one signs in through identity-context-svc (seed-demo-obligations
helpers) as admin@ (OBLIGATION_FULL on Zoiko Demo UK), legal.counsel@ (the
second approver) and hr.director@ (no obligation grant), and walks every
route of openapi.yaml: create/idempotency, reads and owner-scoped reads,
PATCH under If-Match, the LEGACY and EXTENDED machines, workflow links,
filing requirements, applicability, definitions and mappings, escalation
policies, deadline clocks (jurisdiction-rules calculation, satisfy through
evidence-requirements, waive and not-applicable through workflow-svc
approvals, recalculate, the deprecated alias), evaluate, control links
(policy-svc), events, the decision ledger, and that caller mistakes never
open a circuit breaker.

Needs: postgres redis kafka, mtls-management, identity, tenant registry,
access-control, authorization, jurisdiction-rules, workflow, evidence-
requirements, policy, governance-decision-log and obligations-svc, plus the
demo register (seed-demo-obligations.py). Each run adds E2E-OB-<run> records.

  --outages     also stops and restarts jurisdiction-rules, evidence-
                requirements, policy and authorization one at a time
                (fail-closed checks; about 3 minutes)
  --workers     also waits for the clock worker to fire escalation
                milestones (about 75 s)

Run: python3 deployments/scripts/e2e-obligations-deps.py [--outages] [--workers]
"""
import argparse
import hashlib
import importlib.util
import json
import os
import subprocess
import sys
import time
import uuid
from datetime import datetime, timedelta, timezone

SEED = os.path.join(os.path.dirname(os.path.abspath(__file__)), "seed-demo-obligations.py")
spec = importlib.util.spec_from_file_location("seed", SEED)
seed = importlib.util.module_from_spec(spec)
spec.loader.exec_module(seed)

call, headers, brief = seed.call, seed.headers, seed.brief
TENANT, ENTITY = seed.TENANT, seed.ENTITY
ADMIN, LEGAL, HR = seed.ADMIN, seed.LEGAL, seed.HR
seed.CREDS[HR] = ("hr.director@zoikosuite.com", "Zoiko@People2026!")
OB, JUR, WF = seed.OBLIGATIONS, seed.JURISDICTION, seed.WORKFLOW
RUN = uuid.uuid4().hex[:6].upper()
CLOCK_JUR, CLOCK_RULE = "E2E0CADA", "VAT_RETURN"

results = []


def check(section, name, ok, info=""):
    results.append((section, name, bool(ok), info))
    mark = "PASS" if ok else "FAIL"
    line = f"  [{mark}] {section} {name}"
    if not ok:
        line += f"  -- {str(info)[:400]}"
    print(line, flush=True)
    return ok


def H(p=ADMIN, write=False, extra=None, entity=ENTITY, nokey=False):
    h = headers(p, write=write, entity=entity, extra=extra)
    if nokey:
        h.pop("Idempotency-Key", None)
    return h


def E(b):
    return (b or {}).get("error") or (b or {}).get("code") if isinstance(b, dict) else None


def etag_of(h, body=None, field="version"):
    if h and h.get("ETag"):
        return h.get("ETag")
    return f'"{(body or {}).get(field)}"'


def now_iso(days=0):
    return (datetime.now(timezone.utc) + timedelta(days=days)).replace(microsecond=0).isoformat().replace("+00:00", "Z")


def psql(db, sql):
    out = subprocess.run(["docker", "exec", "zoiko-postgres", "psql", "-U", "postgres", "-d", db, "-tAc", sql],
                         capture_output=True, text=True)
    return out.stdout.strip()


STATE = {}


def ob_body(code, jur, **kw):
    b = {"legal_entity_id": ENTITY, "jurisdiction_id": jur, "obligation_source_type": "FILING_RULE",
         "obligation_source_id": "E2E-SRC", "obligation_code": code, "obligation_type": "FILING",
         "due_date": now_iso(20)[:10] + "T00:00:00Z", "severity_level": "HIGH", "responsible_function": "Tax",
         "source_reference": "E2E probe source", "created_by_principal_id": ADMIN,
         "title": f"E2E probe {code}", "description": "Created by the obligations live probe", "owner_principal_id": LEGAL}
    b.update(kw)
    return b


def create(body, p=ADMIN, key=None):
    extra = {"Idempotency-Key": key} if key else None
    return call("POST", OB + "/v1/obligations", H(p, True, extra), body)


# ── A. probes and identity gate ───────────────────────────────────────────────
def sec_a():
    s, _, _ = call("GET", OB + "/healthz")
    check("A", "GET /healthz -> 200", s == 200, s)
    s, _, _ = call("GET", OB + "/readyz")
    check("A", "GET /readyz -> 200", s == 200, s)
    s, _, b = call("GET", OB + f"/v1/obligations?legal_entity_id={ENTITY}", {})
    check("A", "no identity -> 401", s == 401, f"{s} {brief(b)}")
    h = H()
    h["Authorization"] = "Bearer eyJhbGciOiJSUzI1NiJ9.eyJzdWIiOiJ4In0.c2ln"
    s, _, b = call("GET", OB + f"/v1/obligations?legal_entity_id={ENTITY}", h)
    check("A", "forged envelope -> 401", s == 401, f"{s} {brief(b)}")
    s, _, b = call("GET", OB + f"/v1/obligations?legal_entity_id={ENTITY}&limit=5", H())
    check("A", "valid envelope list -> 200", s == 200 and isinstance(b, list), f"{s} {brief(b)}")


# ── B. create ─────────────────────────────────────────────────────────────────
def sec_b():
    gb = STATE["GB"]
    code = f"E2E-OB-{RUN}-001"
    body = ob_body(code, gb)
    bad = dict(body); bad.pop("source_reference")
    s, _, b = create(bad)
    check("B", "missing source_reference -> 400 missing_field", s == 400 and E(b) == "missing_field", f"{s} {b}")
    s, _, b = create(dict(body, due_dat="x"))
    check("B", "unknown field -> 400 invalid_json", s == 400 and E(b) == "invalid_json", f"{s} {b}")
    s, _, b = create(dict(body, created_by_principal_id=LEGAL))
    check("B", "created_by not the caller -> 400 created_by_mismatch", s == 400 and E(b) == "created_by_mismatch", f"{s} {b}")
    s, _, b = call("POST", OB + "/v1/obligations", H(ADMIN, True, entity="11111111-1111-1111-1111-111111111111"), body)
    check("B", "header entity != body entity -> 400 legal_entity_mismatch", s == 400 and E(b) == "legal_entity_mismatch", f"{s} {b}")
    s, _, b = create(dict(body, jurisdiction_id=str(uuid.uuid4())))
    check("B", "unknown jurisdiction -> 404 jurisdiction_not_found", s == 404 and E(b) == "jurisdiction_not_found", f"{s} {b}")
    s, _, b = create(dict(body, title="x" * 201))
    check("B", "title > 200 chars -> 400 invalid_field", s == 400 and b.get("field") == "title", f"{s} {b}")
    s, _, b = create(dict(body, lifecycle_model="OTHER"))
    check("B", "bad lifecycle_model -> 400", s == 400 and b.get("field") == "lifecycle_model", f"{s} {b}")
    s, _, b = create(dict(body, created_by_principal_id=HR), p=HR)
    check("B", "hr.director (no grant) create -> 403", s == 403, f"{s} {b}")
    key = str(uuid.uuid4())
    s, h, o = create(body, key=key)
    ok = check("B", "valid create -> 201 OPEN v1 with title/description/owner", s == 201 and o.get("obligation_status") == "OPEN"
               and o.get("version") == 1 and o.get("title") == body["title"] and o.get("owner_principal_id") == LEGAL, f"{s} {o}")
    if not ok:
        sys.exit("cannot continue without an obligation")
    check("B", "create carries Location and ETag", bool(h.get("Location")) and bool(h.get("ETag")), dict(h))
    STATE["ob1"] = o
    s, _, r = create(body, key=key)
    check("B", "same Idempotency-Key + body -> 200 same obligation", s == 200 and r.get("obligation_id") == o["obligation_id"], f"{s} {brief(r)}")
    s, _, r = create(dict(body, severity_level="LOW"), key=key)
    check("B", "same Idempotency-Key, other body -> 409", s == 409, f"{s} {r}")
    s, _, r = create(body)
    check("B", "same code, same attributes, new key -> 200 replay", s == 200 and r.get("obligation_id") == o["obligation_id"], f"{s} {brief(r)}")
    s, _, r = create(dict(body, severity_level="LOW"))
    check("B", "same code, other attributes -> 409", s == 409, f"{s} {r}")


# ── C. read, list, patch, owner-scoped reads ─────────────────────────────────
def sec_c():
    o = STATE["ob1"]
    oid = o["obligation_id"]
    s, h, b = call("GET", OB + f"/v1/obligations/{oid}", H())
    check("C", "GET by id -> 200 with ETag", s == 200 and b.get("obligation_id") == oid and bool(h.get("ETag")), f"{s} {brief(b)}")
    s, _, b = call("GET", OB + f"/v1/obligations/{uuid.uuid4()}", H())
    check("C", "GET unknown id -> 404", s == 404, f"{s} {b}")
    s, _, b = call("GET", OB + "/v1/obligations/not-a-uuid", H())
    check("C", "GET malformed id -> 400/404", s in (400, 404), f"{s} {b}")
    s, _, b = call("GET", OB + "/v1/obligations", H())
    check("C", "list without legal_entity_id -> 400", s == 400, f"{s} {b}")
    s, _, b = call("GET", OB + f"/v1/obligations?legal_entity_id={ENTITY}&limit=abc", H())
    check("C", "list limit=abc -> 400 invalid_limit", s == 400, f"{s} {b}")
    s, _, b = call("GET", OB + f"/v1/obligations?legal_entity_id={ENTITY}&limit=500", H())
    check("C", "list limit=500 -> 400", s == 400, f"{s} {b}")
    s, _, b = call("GET", OB + f"/v1/obligations?legal_entity_id={ENTITY}&status=OPEN&limit=200", H())
    check("C", "filter status=OPEN holds the new one, only OPEN rows", s == 200 and oid in [x["obligation_id"] for x in b]
          and all(x["obligation_status"] == "OPEN" for x in b), f"{s} {len(b) if isinstance(b, list) else b}")
    s, _, b = call("GET", OB + f"/v1/obligations?legal_entity_id={ENTITY}&owner_principal_id={LEGAL}&limit=200", H())
    check("C", "filter owner_principal_id=legal only legal's rows", s == 200 and oid in [x["obligation_id"] for x in b]
          and all(x.get("owner_principal_id") == LEGAL for x in b), f"{s}")
    s, _, b = call("GET", OB + f"/v1/obligations?legal_entity_id={ENTITY}&obligation_type=FILING&jurisdiction_id={STATE['GB']}&limit=200", H())
    check("C", "filter type+jurisdiction", s == 200 and all(x["obligation_type"] == "FILING" and x["jurisdiction_id"] == STATE["GB"] for x in b), f"{s}")
    s, _, b = call("GET", OB + f"/v1/obligations?legal_entity_id={ENTITY}&due_before=2000-01-01T00:00:00Z", H())
    check("C", "filter due_before 2000 -> empty", s == 200 and b == [], f"{s} {brief(b)}")
    s, h1, p1 = call("GET", OB + f"/v1/obligations?legal_entity_id={ENTITY}&limit=2", H())
    cur = h1.get("X-Next-Cursor") if h1 else None
    ok = check("C", "full page carries X-Next-Cursor", s == 200 and len(p1) == 2 and bool(cur), f"{s} {dict(h1 or {})}")
    if ok:
        s, _, p2 = call("GET", OB + f"/v1/obligations?legal_entity_id={ENTITY}&limit=2&cursor={cur}", H())
        check("C", "next page is different rows", s == 200 and len(p2) >= 1 and not ({x["obligation_id"] for x in p1} & {x["obligation_id"] for x in p2}), f"{s} {brief(p2)}")
    # PATCH
    s, _, b = call("PATCH", OB + f"/v1/obligations/{oid}", H(write=True), {"title": "E2E patched"})
    check("C", "PATCH without If-Match -> 428", s == 428, f"{s} {b}")
    s, _, b = call("PATCH", OB + f"/v1/obligations/{oid}", H(write=True, extra={"If-Match": '"99"'}), {"title": "E2E patched"})
    check("C", "PATCH stale If-Match -> 412", s == 412, f"{s} {b}")
    s, _, b = call("PATCH", OB + f"/v1/obligations/{oid}", H(write=True, extra={"If-Match": '"1"'}), {"title": "  "})
    check("C", "PATCH blank title -> 400", s == 400, f"{s} {b}")
    s, h, b = call("PATCH", OB + f"/v1/obligations/{oid}", H(write=True, extra={"If-Match": '"1"'}),
                   {"title": f"E2E patched {RUN}", "severity_level": "CRITICAL", "owner_principal_id": HR})
    check("C", "PATCH -> 200 v2 title/severity/owner changed", s == 200 and b.get("version") == 2 and b.get("title") == f"E2E patched {RUN}"
          and b.get("severity_level") == "CRITICAL" and b.get("owner_principal_id") == HR, f"{s} {b}")
    s, _, b2 = call("PATCH", OB + f"/v1/obligations/{oid}", H(write=True, extra={"If-Match": '"2"'}), {"severity_level": "CRITICAL"})
    check("C", "PATCH with nothing different -> 200 unchanged version", s == 200 and b2.get("version") == 2, f"{s} {b2}")
    s, _, b = call("PATCH", OB + f"/v1/obligations/{oid}", H(HR, True, extra={"If-Match": '"2"'}), {"title": "hr edit"})
    check("C", "hr PATCH (owner, no grant) -> 403 (no write by ownership)", s == 403, f"{s} {b}")
    # owner-scoped reads (hr owns ob1 now)
    s, _, b = call("GET", OB + f"/v1/obligations/{oid}", H(HR))
    check("C", "hr GET own obligation -> 200 (owner read)", s == 200, f"{s} {b}")
    s, _, b = call("GET", OB + f"/v1/obligations?legal_entity_id={ENTITY}&owner_principal_id={HR}", H(HR))
    check("C", "hr list own rows -> 200 holding it", s == 200 and oid in [x["obligation_id"] for x in b], f"{s} {brief(b)}")
    s, _, b = call("GET", OB + f"/v1/obligations?legal_entity_id={ENTITY}", H(HR))
    check("C", "hr list whole entity -> 403", s == 403, f"{s} {b}")
    s, _, b = call("GET", OB + f"/v1/obligations?legal_entity_id={ENTITY}&owner_principal_id={LEGAL}", H(HR))
    check("C", "hr list someone else's rows -> 403", s == 403, f"{s} {b}")
    other = STATE.get("other_ob")
    if other:
        s, _, b = call("GET", OB + f"/v1/obligations/{other}", H(HR))
        check("C", "hr GET an obligation it does not own -> 403", s == 403, f"{s} {b}")
    # put the owner back to legal for later sections
    call("PATCH", OB + f"/v1/obligations/{oid}", H(write=True, extra={"If-Match": '"2"'}), {"owner_principal_id": LEGAL})


# ── D. legacy status machine + available actions ─────────────────────────────
def sec_d():
    gb = STATE["GB"]
    s, _, o = create(ob_body(f"E2E-OB-{RUN}-002", gb))
    oid = o["obligation_id"]
    STATE["ob2"] = o
    st = lambda target, p=ADMIN, extra=None: call("POST", OB + f"/v1/obligations/{oid}/status", H(p, True, extra), {"obligation_status": target})
    s, _, b = call("GET", OB + f"/v1/obligations/{oid}/available-actions", H())
    cmds = {a["command"]: a for a in (b or {}).get("actions", [])}
    check("D", "available-actions OPEN: status:IN_PROGRESS/OVERDUE/CLOSED + update, all allowed for admin",
          s == 200 and {"status:IN_PROGRESS", "status:OVERDUE", "status:CLOSED", "update", "start-clock"} <= set(cmds) and all(a["allowed"] for a in cmds.values()), f"{s} {b}")
    s, _, b = call("GET", OB + f"/v1/obligations/{oid}/available-actions", H(HR))
    check("D", "hr available-actions (not owner, no grant) -> 403", s == 403, f"{s} {b}")
    s, _, b = st("IN_PROGRESS", HR)
    check("D", "hr status update -> 403", s == 403, f"{s} {b}")
    s, _, b = st("BOGUS")
    check("D", "unknown status -> 400", s == 400, f"{s} {b}")
    s, _, b = st("IN_PROGRESS")
    check("D", "OPEN -> IN_PROGRESS 200", s == 200 and b.get("obligation_status") == "IN_PROGRESS", f"{s} {b}")
    s, _, b2 = st("IN_PROGRESS")
    check("D", "same status again -> 200 no-op", s == 200 and b2.get("version") == b.get("version"), f"{s} {b2}")
    s, _, b = st("OPEN")
    check("D", "IN_PROGRESS -> OPEN -> 409 invalid_transition", s == 409, f"{s} {b}")
    s, _, b = st("OVERDUE", extra={"If-Match": '"1"'})
    check("D", "stale If-Match -> 412", s == 412, f"{s} {b}")
    s, _, b = st("OVERDUE")
    check("D", "IN_PROGRESS -> OVERDUE 200", s == 200 and b.get("obligation_status") == "OVERDUE", f"{s} {b}")
    s, _, b = st("CLOSED")
    check("D", "OVERDUE -> CLOSED 200 with closed_at", s == 200 and b.get("obligation_status") == "CLOSED" and b.get("closed_at"), f"{s} {b}")
    s, _, b = st("IN_PROGRESS")
    check("D", "CLOSED -> IN_PROGRESS -> 409", s == 409, f"{s} {b}")
    s, _, b = call("GET", OB + f"/v1/obligations/{oid}/available-actions", H())
    check("D", "available-actions CLOSED -> none", s == 200 and b.get("actions") == [], f"{s} {b}")
    s, _, b = call("PATCH", OB + f"/v1/obligations/{oid}", H(write=True, extra={"If-Match": f'"{b.get("version")}"'}), {"title": "edit closed"})
    check("D", "PATCH a CLOSED obligation -> 409", s == 409, f"{s} {b}")
    s, _, b = call("POST", OB + f"/v1/obligations/{oid}/transition", H(write=True), {"obligation_status": "ACTIVE"})
    check("D", "/transition on a LEGACY obligation -> 409/400", s in (400, 409), f"{s} {b}")


# ── E. workflow link ─────────────────────────────────────────────────────────
def sec_e():
    oid = STATE["ob1"]["obligation_id"]
    wf = str(uuid.uuid4())
    s, _, b = call("POST", OB + f"/v1/obligations/{oid}/workflow", H(HR, True), {"workflow_id": wf})
    check("E", "hr link workflow -> 403", s == 403, f"{s} {b}")
    s, _, b = call("POST", OB + f"/v1/obligations/{oid}/workflow", H(write=True), {})
    check("E", "link without workflow_id -> 400", s == 400, f"{s} {b}")
    s, _, b = call("POST", OB + f"/v1/obligations/{oid}/workflow", H(write=True), {"workflow_id": wf})
    check("E", "link -> 200 workflow_id set", s == 200 and b.get("workflow_id") == wf, f"{s} {b}")
    STATE["linked_wf"] = wf
    s, _, b = call("POST", OB + f"/v1/obligations/{oid}/workflow", H(write=True), {"workflow_id": str(uuid.uuid4())})
    check("E", "link a second workflow -> 409", s == 409, f"{s} {b}")
    s, _, b = call("GET", OB + f"/v1/obligations/{oid}/available-actions", H())
    check("E", "available-actions offers unlink-workflow", s == 200 and "unlink-workflow" in {a["command"] for a in b.get("actions", [])}, f"{s} {b}")
    s, _, b = call("DELETE", OB + f"/v1/obligations/{oid}/workflow", H(write=True))
    check("E", "unlink -> 200 workflow_id null", s == 200 and b.get("workflow_id") is None, f"{s} {b}")
    s, _, b = call("DELETE", OB + f"/v1/obligations/{oid}/workflow", H(write=True))
    check("E", "unlink again -> 409", s == 409, f"{s} {b}")


# ── F. filing requirements ───────────────────────────────────────────────────
def sec_f():
    oid = STATE["ob1"]["obligation_id"]
    base = OB + f"/v1/obligations/{oid}/filing-requirements"
    s, _, b = call("POST", base, H(write=True), {"filing_type": "VAT_RETURN"})
    check("F", "create without authority/channel -> 400", s == 400, f"{s} {b}")
    s, _, b = call("POST", base, H(HR, True), {"filing_type": "VAT_RETURN", "filing_authority": "HMRC", "submission_channel": "MTD_API"})
    check("F", "hr create -> 403", s == 403, f"{s} {b}")
    s, h, fr = call("POST", base, H(write=True), {"filing_type": "VAT_RETURN", "filing_authority": "HMRC", "submission_channel": "MTD_API",
                                                 "period_key": "26Q4", "due_date": now_iso(30)})
    ok = check("F", "create -> 201 PENDING with Location", s == 201 and fr.get("filing_status") == "PENDING" and bool(h.get("Location")), f"{s} {fr}")
    if not ok:
        return
    fid = fr["filing_requirement_id"]
    s, _, b = call("GET", base, H())
    check("F", "list -> holds it", s == 200 and fid in [x["filing_requirement_id"] for x in b], f"{s} {brief(b)}")
    s, _, b = call("GET", base + f"/{fid}", H())
    check("F", "get -> 200", s == 200 and b.get("filing_requirement_id") == fid, f"{s} {b}")
    s, _, b = call("GET", base + f"/{uuid.uuid4()}", H())
    check("F", "get unknown -> 404", s == 404, f"{s} {b}")
    s, _, b = call("GET", base, H(HR))
    check("F", "hr list (owner is legal) -> 403", s == 403, f"{s} {b}")
    s, _, b = call("POST", base + f"/{fid}/status", H(write=True), {"filing_status": "ACCEPTED"})
    check("F", "PENDING -> ACCEPTED -> 409", s == 409, f"{s} {b}")
    s, _, b = call("POST", base + f"/{fid}/status", H(write=True), {"filing_status": "IN_PREPARATION"})
    check("F", "PENDING -> IN_PREPARATION 200", s == 200 and b.get("filing_status") == "IN_PREPARATION", f"{s} {b}")
    v = b.get("row_version")
    s, _, b = call("POST", base + f"/{fid}/status", H(write=True, extra={"If-Match": '"99"'}), {"filing_status": "SCHEDULED"})
    check("F", "stale If-Match -> 412", s == 412, f"{s} {b}")
    s, _, b = call("POST", base + f"/{fid}/submit", H(write=True), {})
    check("F", "submit without reference -> 400", s == 400, f"{s} {b}")
    s, _, b = call("POST", base + f"/{fid}/submit", H(write=True), {"submission_reference": f"HMRC-{RUN}"})
    check("F", "submit -> 200 SUBMITTED with reference/submitted_by", s == 200 and b.get("filing_status") == "SUBMITTED"
          and b.get("submission_reference") == f"HMRC-{RUN}" and b.get("submitted_by") == ADMIN, f"{s} {b}")
    s, _, b = call("POST", base + f"/{fid}/status", H(write=True), {"filing_status": "REJECTED"})
    check("F", "REJECTED without reason -> 400", s == 400, f"{s} {b}")
    s, _, b = call("POST", base + f"/{fid}/confirm", H(write=True), {"confirmation_reference": f"ACK-{RUN}"})
    check("F", "confirm -> 200 CONFIRMED", s == 200 and b.get("filing_status") == "CONFIRMED" and b.get("confirmation_reference") == f"ACK-{RUN}", f"{s} {b}")
    s, _, b = call("GET", base + f"/{fid}/transitions", H())
    seq = [(t["from_status"], t["to_status"]) for t in (b or [])] if s == 200 else []
    check("F", "transitions history oldest first, actor recorded", s == 200 and len(seq) >= 3 and all(t.get("actor_principal_id") for t in b), f"{s} {seq}")
    # second requirement: withdraw needs a reason
    s, _, fr2 = call("POST", base, H(write=True), {"filing_type": "EC_SALES_LIST", "filing_authority": "HMRC", "submission_channel": "PORTAL"})
    s, _, b = call("POST", base + f"/{fr2['filing_requirement_id']}/status", H(write=True), {"filing_status": "WITHDRAWN", "reason": "not required this period"})
    check("F", "PENDING -> WITHDRAWN with reason 200", s == 200 and b.get("filing_status") == "WITHDRAWN", f"{s} {b}")


# ── G. extended lifecycle (AI candidate -> validate -> active -> fulfilled) ─
def sec_g():
    gb = STATE["GB"]
    s, _, o = create(ob_body(f"E2E-OB-{RUN}-003", gb, lifecycle_model="EXTENDED", clock_class="REGULATORY", extracted_by_ai=True))
    ok = check("G", "create EXTENDED extracted_by_ai -> CANDIDATE", s == 201 and o.get("obligation_status") == "CANDIDATE"
               and o.get("lifecycle_model") == "EXTENDED", f"{s} {o}")
    if not ok:
        return
    oid = o["obligation_id"]
    tr = lambda body, extra=None: call("POST", OB + f"/v1/obligations/{oid}/transition", H(write=True, extra=extra), body)
    s, _, b = tr({"obligation_status": "ACTIVE", "trigger_description": "x", "calculation_method": "y"})
    check("G", "CANDIDATE -> ACTIVE without validation -> 409", s == 409, f"{s} {b}")
    s, _, b = call("POST", OB + f"/v1/obligations/{oid}/status", H(write=True), {"obligation_status": "IN_PROGRESS"})
    check("G", "legacy /status on EXTENDED -> 409/400", s in (400, 409), f"{s} {b}")
    s, _, b = call("POST", OB + f"/v1/obligations/{oid}/validate", H(write=True), {"validated_by": LEGAL})
    check("G", "validate naming someone else as validator -> 400 validated_by_mismatch", s == 400 and E(b) == "validated_by_mismatch", f"{s} {b}")
    s, _, b = call("POST", OB + f"/v1/obligations/{oid}/validate", H(write=True), {"validated_by": ADMIN})
    check("G", "validate -> 200 PLANNED", s == 200 and b.get("obligation_status") == "PLANNED", f"{s} {b}")
    s, _, b = call("POST", OB + f"/v1/obligations/{oid}/validate", H(write=True), {"validated_by": ADMIN})
    check("G", "validate twice -> 409", s == 409, f"{s} {b}")
    s, _, b = tr({"obligation_status": "ACTIVE"})
    check("G", "PLANNED -> ACTIVE without trigger/calculation -> 400", s in (400, 409), f"{s} {b}")
    s, _, b = tr({"obligation_status": "ACTIVE", "trigger_description": "Quarter end", "calculation_method": "1 month 7 days after period end"})
    check("G", "PLANNED -> ACTIVE 200", s == 200 and b.get("obligation_status") == "ACTIVE", f"{s} {b}")
    s, _, b = tr({"obligation_status": "FULFILLED"})
    check("G", "ACTIVE -> FULFILLED without evidence -> 409 evidence_missing (R-INV-14)", s == 409 and E(b) == "evidence_missing", f"{s} {b}")
    s, _, b = tr({"obligation_status": "FULFILLED", "fulfillment_evidence_ref": f"evidence://e2e/{RUN}"})
    check("G", "ACTIVE -> FULFILLED with evidence 200", s == 200 and b.get("obligation_status") == "FULFILLED", f"{s} {b}")
    s, _, b = tr({"obligation_status": "ACTIVE", "trigger_description": "x", "calculation_method": "y"})
    check("G", "FULFILLED -> ACTIVE -> 409", s == 409, f"{s} {b}")
    s, _, o2 = create(ob_body(f"E2E-OB-{RUN}-004", gb, lifecycle_model="EXTENDED", clock_class="INTERNAL_SLA"))
    check("G", "create EXTENDED not AI -> PLANNED", s == 201 and o2.get("obligation_status") == "PLANNED", f"{s} {o2}")
    s, _, b = call("POST", OB + f"/v1/obligations/{o2['obligation_id']}/validate", H(write=True), {"validated_by": ADMIN})
    check("G", "validate a non-CANDIDATE -> 409", s == 409, f"{s} {b}")


# ── H. applicability decisions ───────────────────────────────────────────────
def sec_h():
    oid = STATE["ob1"]["obligation_id"]
    base = OB + f"/v1/obligations/{oid}/applicability-decisions"
    d = {"jurisdiction_code": "GB", "entity_ref": ENTITY, "decision": "APPLICABLE", "source_rule_ref": "HMRC-VAT-MTD",
         "source_rule_version": "1", "effective_from": now_iso(-1), "decided_by_principal_id": ADMIN, "created_by_principal_id": ADMIN,
         "facts_used": {"vat_registered": True}}
    s, _, b = call("POST", base, H(write=True), dict(d, decided_by_system="rules-engine"))
    check("H", "both deciders -> 400", s == 400, f"{s} {b}")
    nd = dict(d); nd.pop("decided_by_principal_id")
    s, _, b = call("POST", base, H(write=True), nd)
    check("H", "no decider -> 400", s == 400, f"{s} {b}")
    s, _, b = call("POST", base, H(write=True), dict(d, decided_by_principal_id=LEGAL))
    check("H", "decided_by someone else -> 400", s == 400, f"{s} {b}")
    s, _, b = call("POST", base, H(write=True), dict(d, decision="UNASSESSED"))
    check("H", "decision UNASSESSED -> 400 (never stored)", s == 400, f"{s} {b}")
    s, _, b = call("POST", base, H(HR, True), dict(d, decided_by_principal_id=HR, created_by_principal_id=HR))
    check("H", "hr record -> 403", s == 403, f"{s} {b}")
    key = str(uuid.uuid4())
    s, h, a = call("POST", base, H(write=True, extra={"Idempotency-Key": key}), d)
    check("H", "record APPLICABLE -> 201", s == 201 and a.get("decision") == "APPLICABLE", f"{s} {a}")
    s, _, r = call("POST", base, H(write=True, extra={"Idempotency-Key": key}), d)
    check("H", "replay same key -> 200 same id", s == 200 and r.get("applicability_decision_id") == a.get("applicability_decision_id"), f"{s} {r}")
    q = f"?jurisdiction_code=GB&entity_ref={ENTITY}"
    s, _, b = call("GET", OB + f"/v1/obligations/{oid}/applicability{q}", H())
    check("H", "current applicability -> APPLICABLE", s == 200 and b.get("status") == "APPLICABLE", f"{s} {b}")
    s, _, b = call("GET", OB + f"/v1/obligations/{oid}/applicability?jurisdiction_code=US&entity_ref={ENTITY}", H())
    check("H", "other jurisdiction -> UNASSESSED", s == 200 and b.get("status") == "UNASSESSED", f"{s} {b}")
    s, _, b = call("GET", OB + f"/v1/obligations/{oid}/applicability", H())
    check("H", "current without query -> 400", s == 400, f"{s} {b}")
    s, _, b = call("POST", base, H(write=True), dict(d, decision="UNCERTAIN", effective_from=now_iso(0), uncertainty_notes="threshold unclear", confidence=0.4))
    check("H", "record UNCERTAIN (new version) -> 201", s == 201, f"{s} {b}")
    s, _, b = call("GET", base + q, H())
    check("H", "history lists both versions", s == 200 and len(b) >= 2, f"{s} {brief(b)}")
    s, _, b = call("GET", base + q, H(HR))
    check("H", "hr read history -> 403", s == 403, f"{s} {b}")


# ── I. catalogue definitions and entity mappings ─────────────────────────────
def sec_i():
    gb = STATE["GB"]
    code = f"E2E_DEF_{RUN}"
    content = {"jurisdiction_id": gb, "obligation_type": "FILING", "obligation_source_type": "FILING_RULE",
               "obligation_source_id": "HMRC-VAT-MTD", "source_reference": "HMRC MTD VAT", "severity_level": "HIGH",
               "responsible_function": "Tax", "description": "Quarterly VAT return"}
    s, _, b = call("POST", OB + "/v1/obligation-definitions", H(HR, True), dict(content, definition_code=code))
    check("I", "hr create definition -> 403", s == 403, f"{s} {b}")
    s, h, d = call("POST", OB + "/v1/obligation-definitions", H(write=True), dict(content, definition_code=code))
    ok = check("I", "create definition -> 201 v1 ACTIVE", s == 201 and d.get("current_version") == 1 and d.get("definition_status") == "ACTIVE", f"{s} {d}")
    if not ok:
        return
    did = d["obligation_definition_id"]
    STATE["def"] = did
    s, _, b = call("POST", OB + "/v1/obligation-definitions", H(write=True), dict(content, definition_code=code))
    check("I", "same code + content -> 200", s == 200 and b.get("obligation_definition_id") == did, f"{s} {b}")
    s, _, b = call("POST", OB + "/v1/obligation-definitions", H(write=True), dict(content, definition_code=code, severity_level="LOW"))
    check("I", "same code, other content -> 409", s == 409, f"{s} {b}")
    s, _, b = call("GET", OB + "/v1/obligation-definitions?status=ACTIVE&limit=200", H())
    check("I", "list ACTIVE holds it", s == 200 and did in [x["obligation_definition_id"] for x in b], f"{s} {brief(b)}")
    s, _, b = call("GET", OB + f"/v1/obligation-definitions/{did}", H())
    check("I", "get -> 200 with current", s == 200 and (b.get("current") or {}).get("version") == 1, f"{s} {b}")
    vurl = OB + f"/v1/obligation-definitions/{did}/versions"
    s, _, b = call("POST", vurl, H(write=True), dict(content, severity_level="CRITICAL", change_reason="Penalty regime tightened"))
    check("I", "new version without If-Match -> 428", s == 428, f"{s} {b}")
    s, _, b = call("POST", vurl, H(write=True, extra={"If-Match": '"5"'}), dict(content, severity_level="CRITICAL", change_reason="x"))
    check("I", "new version stale If-Match -> 412", s == 412, f"{s} {b}")
    s, _, b = call("POST", vurl, H(write=True, extra={"If-Match": '"1"'}), dict(content, severity_level="CRITICAL"))
    check("I", "new version without change_reason -> 400", s == 400, f"{s} {b}")
    s, _, b = call("POST", vurl, H(write=True, extra={"If-Match": '"1"'}), dict(content, severity_level="CRITICAL", change_reason="Penalty regime tightened"))
    check("I", "new version -> 200 current_version 2", s == 200 and b.get("current_version") == 2, f"{s} {b}")
    s, _, b = call("GET", vurl, H())
    check("I", "versions newest first [2,1]", s == 200 and [x["version"] for x in b][:2] == [2, 1], f"{s} {brief(b)}")
    # raising from the definition needs an entity mapping
    body = {"legal_entity_id": ENTITY, "obligation_code": f"E2E-OB-{RUN}-DEF1", "due_date": now_iso(40), "created_by_principal_id": ADMIN,
            "obligation_definition_id": did}
    s, _, b = create(body)
    check("I", "raise from definition before mapping -> 422 entity_not_mapped", s == 422, f"{s} {b}")
    murl = OB + f"/v1/obligation-definitions/{did}/entity-mappings"
    s, _, m = call("POST", murl, H(write=True), {"legal_entity_id": ENTITY, "effective_from": now_iso(-1)})
    check("I", "map entity -> 201", s == 201 and m.get("legal_entity_id") == ENTITY, f"{s} {m}")
    s, _, b = call("POST", murl, H(write=True), {"legal_entity_id": ENTITY})
    check("I", "map again -> 409", s == 409, f"{s} {b}")
    ghost = str(uuid.uuid4())
    s, _, b = call("POST", murl, H(write=True, entity=ghost), {"legal_entity_id": ghost})
    check("I", "map an entity outside the tenant -> 403 (not 503)", s == 403, f"{s} {b}")
    s, _, b = create(dict(body, severity_level="LOW"))
    check("I", "raise with a field that differs from the definition -> 400 definition_mismatch", s == 400 and E(b) == "definition_mismatch", f"{s} {b}")
    s, _, b = create(dict(body, definition_version=1))
    check("I", "raise pinned to old version 1 -> 409", s == 409, f"{s} {b}")
    s, _, o = create(body)
    check("I", "raise from definition -> 201 pinned v2, fields from the definition", s == 201 and o.get("definition_version") == 2
          and o.get("severity_level") == "CRITICAL" and o.get("obligation_definition_id") == did, f"{s} {o}")
    s, _, b = call("GET", murl, H())
    check("I", "list mappings", s == 200 and m.get("mapping_id") in [x["mapping_id"] for x in b], f"{s} {brief(b)}")
    STATE["mapping"] = m.get("mapping_id")
    s, _, b = call("POST", OB + f"/v1/obligation-definitions/{did}/retire", H(write=True))
    check("I", "retire -> 200 RETIRED", s == 200 and b.get("definition_status") == "RETIRED", f"{s} {b}")
    s, _, b = create(dict(body, obligation_code=f"E2E-OB-{RUN}-DEF2"))
    check("I", "raise from a RETIRED definition -> 409", s == 409, f"{s} {b}")
    s, _, b = call("POST", OB + f"/v1/obligation-definitions/{did}/entity-mappings/{m.get('mapping_id')}/end", H(write=True), {})
    check("I", "end mapping -> 200 effective_to set", s == 200 and b.get("effective_to"), f"{s} {b}")
    s, _, b2 = call("POST", OB + f"/v1/obligation-definitions/{did}/entity-mappings/{m.get('mapping_id')}/end", H(write=True), {})
    check("I", "end again -> 200 unchanged", s == 200 and b2.get("effective_to") == b.get("effective_to"), f"{s} {b2}")


# ── J. escalation policies ───────────────────────────────────────────────────
def sec_j():
    code = f"E2E_ESC_{RUN}"
    ms = [{"kind": "WARNING", "offset_seconds": -3 * 86400, "action": "MARK_DUE_SOON"},
          {"kind": "ESCALATION", "offset_seconds": 86400, "action": "RAISE_PRIORITY", "params": {"priority": "HIGH"}}]
    url = OB + "/v1/escalation-policies"
    s, _, b = call("POST", url, H(write=True), {"policy_code": "bad code", "milestones": ms})
    check("J", "bad policy_code -> 400", s == 400, f"{s} {b}")
    s, _, b = call("POST", url, H(write=True), {"policy_code": code, "milestones": []})
    check("J", "no milestones -> 400", s == 400, f"{s} {b}")
    s, _, b = call("POST", url, H(write=True), {"policy_code": code, "milestones": [{"kind": "ESCALATION", "offset_seconds": 0, "action": "TELEPORT"}]})
    check("J", "unknown action -> 400", s == 400, f"{s} {b}")
    s, _, b = call("POST", url, H(HR, True), {"policy_code": code, "milestones": ms})
    check("J", "hr create -> 403", s == 403, f"{s} {b}")
    s, h, p1 = call("POST", url, H(write=True), {"policy_code": code, "milestones": ms})
    check("J", "create -> 201 v1 ACTIVE", s == 201 and p1.get("version") == 1 and p1.get("status") == "ACTIVE", f"{s} {p1}")
    s, _, p2 = call("POST", url, H(write=True), {"policy_code": code, "milestones": ms + [{"kind": "ESCALATION", "offset_seconds": 172800, "action": "OPEN_CASE"}]})
    check("J", "same code again -> 201 v2", s == 201 and p2.get("version") == 2, f"{s} {p2}")
    STATE["esc"] = p2
    s, _, b = call("GET", url + f"?policy_code={code}", H())
    check("J", "list by code -> both versions", s == 200 and sorted(x["version"] for x in b) == [1, 2], f"{s} {brief(b)}")
    s, _, b = call("GET", url + f"/{p1['escalation_policy_id']}", H())
    check("J", "get v1 -> 200", s == 200 and b.get("version") == 1, f"{s} {b}")
    s, _, b = call("POST", url + f"/{p1['escalation_policy_id']}/retire", H(write=True))
    check("J", "retire without If-Match -> 428", s == 428, f"{s} {b}")
    s, _, b = call("POST", url + f"/{p1['escalation_policy_id']}/retire", H(write=True, extra={"If-Match": f'"{p1.get("row_version")}"'}))
    check("J", "retire v1 -> 200 RETIRED", s == 200 and b.get("status") == "RETIRED", f"{s} {b}")
    s, _, b = call("GET", url + f"/{uuid.uuid4()}", H())
    check("J", "get unknown -> 404", s == 404, f"{s} {b}")


# ── K. deadline clocks ───────────────────────────────────────────────────────
def clock_body(period_end="2026-11-30", **kw):
    b = {"clock_class": "REGULATORY", "jurisdiction_code": CLOCK_JUR, "rule_obligation_code": CLOCK_RULE,
         "facts": {"period_end": period_end},
         "trigger": {"event_id": str(uuid.uuid4()), "event_type": "accounting.period.closed", "event_time": now_iso(0),
                     "source_object_type": "ACCOUNTING_PERIOD", "source_object_id": f"P-{period_end}"}}
    b.update(kw)
    return b


def start_clock(oid, body, p=ADMIN, key=None):
    return call("POST", OB + f"/v1/obligations/{oid}/clocks", H(p, True, {"Idempotency-Key": key or str(uuid.uuid4())}), body)


def approve_workflow(wtype, clock_id, fingerprint, requester=ADMIN, approver=LEGAL):
    body = {"tenant_id": TENANT, "legal_entity_id": ENTITY, "workflow_type": wtype, "subject_type": "OBLIGATION_CLOCK",
            "subject_id": clock_id, "subject_fingerprint": fingerprint,
            "stages": [{"stage_type": "SINGLE", "approver_principal_id": approver}]}
    s, _, w = call("POST", WF + "/v1/workflows", H(requester, True), body)
    if s not in (200, 201):
        return None, f"start {s} {w}"
    wid = w["workflow_instance_id"]
    s, h, cur = call("GET", WF + f"/v1/workflows/{wid}", H(approver))
    etag = (h.get("ETag") if h else None) or f'"v{(cur or {}).get("row_version")}"'
    s, _, b = call("POST", WF + f"/v1/workflows/{wid}/actions", H(approver, True, {"If-Match": etag}), {"action": "APPROVE", "rationale": "e2e obligations probe"})
    if s != 200:
        return None, f"approve {s} {b}"
    return wid, ""


def fingerprint(clock_id, action, reason, refs):
    raw = json.dumps({"clock_id": clock_id, "action": action, "reason_code": reason, "evidence_refs": sorted(refs)}, separators=(",", ":"))
    return "sha256:" + hashlib.sha256(raw.encode()).hexdigest()


def sec_k():
    gb = STATE["GB"]
    s, _, o = create(ob_body(f"E2E-OB-{RUN}-010", gb, lifecycle_model="EXTENDED", clock_class="REGULATORY"))
    oid = o["obligation_id"]
    STATE["clock_ob"] = oid
    s, _, b = start_clock(oid, clock_body(due_date="2027-01-01"))
    check("K", "start with a due_date field -> 400 (R-INV-15)", s == 400, f"{s} {b}")
    s, _, b = call("POST", OB + f"/v1/obligations/{oid}/clocks", H(write=True, nokey=True), clock_body())
    check("K", "start without Idempotency-Key -> 400/428", s in (400, 428), f"{s} {b}")
    fut = clock_body(); fut["trigger"]["event_time"] = now_iso(2)
    s, _, b = start_clock(oid, fut)
    check("K", "trigger in the future -> 400", s == 400 and b.get("field") == "trigger.event_time", f"{s} {b}")
    s, _, b = start_clock(oid, clock_body(rule_obligation_code="NO_SUCH_RULE"))
    check("K", "unknown rule -> 422 calculation_refused naming the outcome", s == 422 and E(b) == "calculation_refused" and b.get("outcome"), f"{s} {b}")
    s, _, b = start_clock(oid, clock_body(), p=HR)
    check("K", "hr start -> 403", s == 403, f"{s} {b}")
    key = str(uuid.uuid4())
    body = clock_body()
    s, h, c = start_clock(oid, body, key=key)
    ok = check("K", "start -> 201 ACTIVE with jurisdiction provenance", s == 201 and c.get("clock_state") == "ACTIVE" and c.get("calculation_ref")
               and c.get("rule_version") and c.get("due_at") and c.get("timezone") and c.get("rule_content_digest"), f"{s} {c}")
    if not ok:
        return
    cid = c["clock_id"]
    STATE["clock"] = c
    check("K", "start carries Location and ETag", bool(h.get("Location")) and bool(h.get("ETag")), dict(h))
    s, _, r = start_clock(oid, body, key=key)
    check("K", "replay same key -> 200 same clock", s == 200 and r.get("clock_id") == cid, f"{s} {brief(r)}")
    s, _, r = start_clock(oid, clock_body(period_end="2026-10-31"), key=key)
    check("K", "same key, other request -> 409", s == 409, f"{s} {r}")
    cb = OB + f"/v1/obligations/{oid}/clocks/{cid}"
    s, h, g = call("GET", cb, H())
    check("K", "get clock -> 200 ETag", s == 200 and g.get("clock_id") == cid and bool(h.get("ETag")), f"{s} {brief(g)}")
    s, _, b = call("GET", OB + f"/v1/obligations/{oid}/clocks", H())
    check("K", "list clocks holds it", s == 200 and cid in [x["clock_id"] for x in b], f"{s} {brief(b)}")
    s, _, b = call("GET", OB + f"/v1/obligations/{oid}/clocks?stored_state=FULFILLED", H())
    check("K", "list clocks stored_state=FULFILLED -> none yet", s == 200 and cid not in [x["clock_id"] for x in b], f"{s}")
    s, _, b = call("GET", cb + "/transitions", H())
    check("K", "transitions: the start is recorded", s == 200 and len(b) >= 1 and b[0].get("to_state") == "ACTIVE", f"{s} {b}")
    s, _, b = call("GET", cb + "/milestones", H())
    check("K", "milestones listed (due-soon warning)", s == 200 and isinstance(b, list), f"{s} {b}")
    s, _, b = call("GET", cb + "/escalations", H())
    check("K", "escalations listed (none yet)", s == 200 and b == [], f"{s} {b}")
    s, _, b = call("GET", cb + "/available-actions", H())
    cmds = {a["command"] for a in (b or {}).get("actions", [])}
    check("K", "available-actions ACTIVE: satisfy/waive/not-applicable/recalculate", s == 200 and {"satisfy", "waive", "not-applicable", "recalculate"} <= cmds and "activate" not in cmds, f"{s} {b}")
    s, _, b = call("GET", cb, H(HR))
    check("K", "hr get clock -> 403", s == 403, f"{s} {b}")
    # recalculate: same answer -> not superseded
    v = g["row_version"]
    s, _, b = call("POST", cb + "/recalculate", H(write=True, extra={"If-Match": f'"{v}"'}), {})
    check("K", "recalculate without reason -> 400", s == 400, f"{s} {b}")
    s, _, b = call("POST", cb + "/recalculate", H(write=True), {"reason_code": "CHECK"})
    check("K", "recalculate without If-Match -> 428", s == 428, f"{s} {b}")
    s, _, b = call("POST", cb + "/recalculate", H(write=True, extra={"If-Match": f'"{v}"'}), {"reason_code": "CHECK"})
    check("K", "recalculate, same answer -> 200 superseded=false", s == 200 and b.get("superseded") is False, f"{s} {b}")
    # deprecated alias
    s, h, b = call("POST", cb + "/status", H(write=True, extra={"If-Match": f'"{v}"'}), {"clock_state": "FULFILLED"})
    check("K", "status alias FULFILLED -> 409 use_named_command + Deprecation", s == 409 and E(b) == "use_named_command" and (h or {}).get("Deprecation") == "true", f"{s} {b}")
    s, _, b = call("POST", cb + "/status", H(write=True, extra={"If-Match": f'"{v}"'}), {"clock_state": "OVERDUE"})
    check("K", "status alias OVERDUE -> 409 computed_state", s == 409 and E(b) == "computed_state", f"{s} {b}")
    # satisfy
    s, _, b = call("POST", cb + "/satisfy", H(write=True, extra={"If-Match": f'"{v}"'}), {})
    check("K", "satisfy without evidence -> 409 evidence_missing", s == 409 and E(b) == "evidence_missing", f"{s} {b}")
    s, _, b = call("POST", cb + "/satisfy", H(write=True, extra={"If-Match": f'"{v}"'}), {"evidence_refs": ["just-a-ref"]})
    check("K", "satisfy with malformed ref -> 400", s == 400, f"{s} {b}")
    s, _, b = call("POST", cb + "/satisfy", H(write=True, extra={"If-Match": '"99"'}), {"evidence_refs": [f"FILING_RECEIPT:HMRC-{RUN}"]})
    check("K", "satisfy stale If-Match -> 412", s == 412, f"{s} {b}")
    s, _, b = call("POST", cb + "/satisfy", H(HR, True, extra={"If-Match": f'"{v}"'}), {"evidence_refs": [f"FILING_RECEIPT:HMRC-{RUN}"]})
    check("K", "hr satisfy -> 403", s == 403, f"{s} {b}")
    s, _, b = call("POST", cb + "/satisfy", H(write=True, extra={"If-Match": f'"{v}"'}), {"evidence_refs": [f"FILING_RECEIPT:HMRC-{RUN}"]})
    check("K", "satisfy with evidence -> 200 FULFILLED, evaluation stored", s == 200 and b.get("clock_state") == "FULFILLED"
          and b.get("evidence_evaluation_id") and b.get("satisfied_by") == ADMIN, f"{s} {b}")
    s, _, b2 = call("POST", cb + "/satisfy", H(write=True, extra={"If-Match": f'"{b.get("row_version")}"'}), {"evidence_refs": [f"FILING_RECEIPT:HMRC-{RUN}"]})
    check("K", "satisfy a FULFILLED clock -> 409", s == 409, f"{s} {b2}")
    s, _, b = call("GET", cb + "/transitions", H())
    check("K", "transitions: ACTIVE then FULFILLED", s == 200 and [t["to_state"] for t in b][-1:] == ["FULFILLED"], f"{s} {[t.get('to_state') for t in (b or [])]}")

    # planned clock + activate + alias ACTIVE
    s, _, pc = start_clock(oid, clock_body(period_end="2026-12-31", planned=True))
    check("K", "start planned -> 201 PLANNED", s == 201 and pc.get("clock_state") == "PLANNED", f"{s} {pc}")
    pcb = OB + f"/v1/obligations/{oid}/clocks/{pc.get('clock_id')}"
    s, _, b = call("POST", pcb + "/activate", H(write=True))
    check("K", "activate without If-Match -> 428", s == 428, f"{s} {b}")
    s, h, b = call("POST", pcb + "/status", H(write=True, extra={"If-Match": f'"{pc.get("row_version")}"'}), {"clock_state": "ACTIVE"})
    check("K", "status alias ACTIVE -> 200 ACTIVE + Deprecation", s == 200 and b.get("clock_state") == "ACTIVE" and (h or {}).get("Deprecation") == "true", f"{s} {b}")
    s, _, b = call("POST", pcb + "/activate", H(write=True, extra={"If-Match": f'"{b.get("row_version")}"'}))
    check("K", "activate an ACTIVE clock -> 409", s == 409, f"{s} {b}")
    STATE["clock2"] = pc.get("clock_id")

    # overdue computed on read (due date in the past)
    s, _, oc = start_clock(oid, clock_body(period_end="2026-09-30"))
    ok = check("K", "start a clock whose due date has passed -> 201", s == 201, f"{s} {oc}")
    if ok:
        check("K", "computed clock_state OVERDUE at read, stored ACTIVE until the sweep", oc.get("clock_state") == "OVERDUE", f"{oc.get('clock_state')}/{oc.get('stored_state')} due {oc.get('due_at')}")
        STATE["overdue_clock"] = oc["clock_id"]

    # waive: needs approval by another person
    ref = [f"WAIVER_MEMO:{RUN}"]
    wcb = pcb
    s, _, cur = call("GET", wcb, H())
    v = cur["row_version"]
    s, _, b = call("POST", wcb + "/waive", H(write=True, extra={"If-Match": f'"{v}"'}), {"reason_code": "REGULATOR_EXEMPTION", "evidence_refs": ref})
    check("K", "waive without approval_reference -> 400/409", s in (400, 409), f"{s} {b}")
    s, _, b = call("POST", wcb + "/waive", H(write=True, extra={"If-Match": f'"{v}"'}), {"reason_code": "REGULATOR_EXEMPTION", "evidence_refs": ref, "approval_reference": str(uuid.uuid4())})
    check("K", "waive naming an unknown workflow -> 409 approval_required", s == 409, f"{s} {b}")
    fp = fingerprint(pc["clock_id"], "WAIVE", "REGULATOR_EXEMPTION", ref)
    wid_self, err = approve_workflow("OBLIGATION_WAIVER", pc["clock_id"], fp, requester=LEGAL, approver=ADMIN)
    if wid_self:
        s, _, b = call("POST", wcb + "/waive", H(write=True, extra={"If-Match": f'"{v}"'}), {"reason_code": "REGULATOR_EXEMPTION", "evidence_refs": ref, "approval_reference": wid_self})
        check("K", "waive approved by the caller themself -> 409", s == 409, f"{s} {b}")
    else:
        check("K", "self-approved waiver workflow set up", False, err)
    wid, err = approve_workflow("OBLIGATION_WAIVER", pc["clock_id"], fingerprint(pc["clock_id"], "WAIVE", "OTHER_REASON", ref))
    if wid:
        s, _, b = call("POST", wcb + "/waive", H(write=True, extra={"If-Match": f'"{v}"'}), {"reason_code": "REGULATOR_EXEMPTION", "evidence_refs": ref, "approval_reference": wid})
        check("K", "waive with an approval for another reason (fingerprint differs) -> 409", s == 409, f"{s} {b}")
    wid, err = approve_workflow("OBLIGATION_WAIVER", pc["clock_id"], fp)
    if not check("K", "waiver workflow started by admin, approved by legal", bool(wid), err):
        return
    STATE["waiver_wf"] = wid
    s, _, b = call("POST", wcb + "/waive", H(write=True, extra={"If-Match": f'"{v}"'}), {"reason_code": "REGULATOR_EXEMPTION", "evidence_refs": ref, "approval_reference": wid})
    check("K", "waive -> 200 WAIVED approved_by legal", s == 200 and b.get("clock_state") == "WAIVED" and b.get("approved_by") == LEGAL and b.get("requested_by") == ADMIN, f"{s} {b}")

    # not-applicable on a fresh clock
    s, _, nc = start_clock(oid, clock_body(period_end="2027-01-31"))
    ncb = OB + f"/v1/obligations/{oid}/clocks/{nc.get('clock_id')}"
    refs = [f"LEGAL_OPINION:{RUN}"]
    s, _, b = call("POST", ncb + "/not-applicable", H(write=True, extra={"If-Match": f'"{nc.get("row_version")}"'}),
                   {"reason_code": "NOT_IN_SCOPE", "evidence_refs": refs, "approval_reference": str(uuid.uuid4())})
    check("K", "not-applicable without applicability_decision_id -> 400", s == 400, f"{s} {b}")
    d = {"jurisdiction_code": "GB", "entity_ref": ENTITY, "decision": "NOT_APPLICABLE", "source_rule_ref": "HMRC-VAT-MTD",
         "source_rule_version": "1", "effective_from": now_iso(0), "decided_by_principal_id": ADMIN, "created_by_principal_id": ADMIN}
    s, _, ad = call("POST", OB + f"/v1/obligations/{oid}/applicability-decisions", H(write=True), d)
    check("K", "NOT_APPLICABLE applicability decision -> 201", s == 201, f"{s} {ad}")
    fp = fingerprint(nc["clock_id"], "NOT_APPLICABLE", "NOT_IN_SCOPE", refs)
    wid, err = approve_workflow("OBLIGATION_NOT_APPLICABLE", nc["clock_id"], fp)
    if check("K", "not-applicable workflow approved by legal", bool(wid), err):
        s, _, b = call("POST", ncb + "/not-applicable", H(write=True, extra={"If-Match": f'"{nc.get("row_version")}"'}),
                       {"reason_code": "NOT_IN_SCOPE", "evidence_refs": refs, "approval_reference": wid,
                        "applicability_decision_id": ad.get("applicability_decision_id")})
        check("K", "not-applicable -> 200 NOT_APPLICABLE", s == 200 and b.get("clock_state") == "NOT_APPLICABLE" and b.get("applicability_decision_id"), f"{s} {b}")

    # obligation-level satisfy (every running clock)
    s, _, ob = call("GET", OB + f"/v1/obligations/{oid}", H())
    s, _, b = call("POST", OB + f"/v1/obligations/{oid}/satisfy", H(write=True), {"evidence_refs": [f"FILING_RECEIPT:ALL-{RUN}"]})
    check("K", "obligation satisfy without If-Match -> 428", s == 428, f"{s} {b}")
    s, _, b = call("POST", OB + f"/v1/obligations/{oid}/satisfy", H(write=True, extra={"If-Match": f'"{ob["version"]}"'}), {"evidence_refs": [f"FILING_RECEIPT:ALL-{RUN}"]})
    check("K", "obligation satisfy -> 200 fulfils every running clock", s == 200 and len(b.get("clocks", [])) >= 1
          and all(c.get("clock_state") == "FULFILLED" for c in b.get("clocks", [])), f"{s} {b}")
    s, _, b = call("POST", OB + f"/v1/obligations/{oid}/satisfy", H(write=True, extra={"If-Match": f'"{ob["version"]}"'}), {"evidence_refs": [f"FILING_RECEIPT:ALL-{RUN}"]})
    check("K", "obligation satisfy again -> 409 no_running_clock", s == 409, f"{s} {b}")

    # entity clocks and summary
    s, _, b = call("GET", OB + "/v1/obligation-clocks", H())
    check("K", "entity clocks without legal_entity_id -> 400", s == 400, f"{s} {b}")
    s, h, b = call("GET", OB + f"/v1/obligation-clocks?legal_entity_id={ENTITY}&limit=200", H())
    check("K", "entity clocks hold this run's clocks", s == 200 and cid in [x["clock_id"] for x in b], f"{s} {brief(b)}")
    s, _, b = call("GET", OB + f"/v1/obligation-clocks?legal_entity_id={ENTITY}", H(HR))
    check("K", "hr entity clocks -> 403", s == 403, f"{s} {b}")
    s, _, b = call("GET", OB + "/v1/obligations/summary", H())
    check("K", "summary -> 200 with KPI fields", s == 200 and "obligations_by_status" in b and "overdue_clocks" in b
          and ENTITY in (b.get("obligations_by_entity") or {}) and b.get("awaiting_review") is None, f"{s} {b}")
    STATE["summary"] = b
    s, _, b = call("GET", OB + "/v1/obligations/summary", H(HR))
    check("K", "hr summary -> 403", s == 403, f"{s} {b}")


# ── K2. evaluate (definition + trigger -> obligation + clock) ────────────────
def sec_k2():
    gb = STATE["GB"]
    code = f"E2E_EVAL_{RUN}"
    content = {"jurisdiction_id": gb, "obligation_type": "FILING", "obligation_source_type": "FILING_RULE",
               "obligation_source_id": "HMRC-VAT-MTD", "source_reference": "HMRC MTD VAT", "severity_level": "HIGH", "responsible_function": "Tax"}
    s, _, d = call("POST", OB + "/v1/obligation-definitions", H(write=True), dict(content, definition_code=code))
    did = d.get("obligation_definition_id")
    call("POST", OB + f"/v1/obligation-definitions/{did}/entity-mappings", H(write=True), {"legal_entity_id": ENTITY, "effective_from": now_iso(-1)})
    ob = {"legal_entity_id": ENTITY, "obligation_code": f"E2E-OB-{RUN}-EVAL", "obligation_definition_id": did,
          "lifecycle_model": "EXTENDED", "clock_class": "REGULATORY", "title": "Evaluated VAT return"}
    key = str(uuid.uuid4())
    url = OB + "/v1/obligations/evaluate"
    s, _, b = call("POST", url, H(write=True, extra={"Idempotency-Key": key}), {"obligation": dict(ob, due_date=now_iso(5)), "clock": clock_body()})
    check("K2", "evaluate with obligation.due_date -> 400", s == 400, f"{s} {b}")
    s, _, b = call("POST", url, H(write=True, extra={"Idempotency-Key": key}), {"obligation": {k: v for k, v in ob.items() if k != "obligation_definition_id"}, "clock": clock_body()})
    check("K2", "evaluate without a definition -> 400", s == 400, f"{s} {b}")
    s, _, b = call("POST", url, H(HR, True), {"obligation": dict(ob, created_by_principal_id=HR), "clock": clock_body()})
    check("K2", "hr evaluate -> 403", s == 403, f"{s} {b}")
    body = {"obligation": ob, "clock": clock_body()}
    s, _, r = call("POST", url, H(write=True, extra={"Idempotency-Key": key}), body)
    ok = check("K2", "evaluate -> 201 obligation + clock, due_date = clock's due", s == 201 and r.get("obligation", {}).get("obligation_id")
               and r.get("clock", {}).get("clock_id") and r["obligation"].get("due_date", "")[:10] == (r["clock"].get("due_at") or "")[:10], f"{s} {r}")
    if ok:
        STATE["evaluated"] = r
        s, _, r2 = call("POST", url, H(write=True, extra={"Idempotency-Key": key}), body)
        check("K2", "evaluate replay -> 200 same obligation and clock", s == 200 and r2.get("obligation", {}).get("obligation_id") == r["obligation"]["obligation_id"]
              and r2.get("clock", {}).get("clock_id") == r["clock"]["clock_id"], f"{s} {brief(r2)}")


# ── L. control links ─────────────────────────────────────────────────────────
def sec_l():
    oid = STATE["ob1"]["obligation_id"]
    url = OB + f"/v1/obligations/{oid}/controls"
    s, _, b = call("POST", url, H(write=True, nokey=True), {"control_ref": "FIN-AP-01"})
    check("L", "link without Idempotency-Key -> 400/428", s in (400, 428), f"{s} {b}")
    s, _, b = call("POST", url, H(HR, True, {"Idempotency-Key": str(uuid.uuid4())}), {"control_ref": "FIN-AP-01"})
    check("L", "hr link -> 403", s == 403, f"{s} {b}")
    s, _, b = call("POST", url, H(write=True, extra={"Idempotency-Key": str(uuid.uuid4())}), {"control_ref": f"NO-SUCH-{RUN}"})
    check("L", "unknown control -> 404", s == 404, f"{s} {b}")
    key = str(uuid.uuid4())
    s, _, l = call("POST", url, H(write=True, extra={"Idempotency-Key": key}), {"control_ref": "FIN-AP-01"})
    ok = check("L", "link FIN-AP-01 -> 201 with policy-svc title", s == 201 and l.get("control_ref") == "FIN-AP-01" and l.get("control_title"), f"{s} {l}")
    if not ok:
        return
    s, _, r = call("POST", url, H(write=True, extra={"Idempotency-Key": key}), {"control_ref": "FIN-AP-01"})
    check("L", "replay same key -> 200 same link", s == 200 and r.get("link_id") == l["link_id"], f"{s} {r}")
    s, _, r = call("POST", url, H(write=True, extra={"Idempotency-Key": str(uuid.uuid4())}), {"control_ref": "FIN-AP-01"})
    check("L", "link the same control again -> 409", s == 409, f"{s} {r}")
    s, _, b = call("GET", url, H())
    check("L", "list holds it", s == 200 and l["link_id"] in [x["link_id"] for x in b], f"{s} {brief(b)}")
    eurl = url + f"/{l['link_id']}/end"
    s, _, b = call("POST", eurl, H(write=True, extra={"Idempotency-Key": str(uuid.uuid4())}), {})
    check("L", "end without reason -> 400", s == 400, f"{s} {b}")
    s, _, b = call("POST", eurl, H(write=True, extra={"Idempotency-Key": str(uuid.uuid4())}), {"reason": "control retired in policy review"})
    check("L", "end -> 200 ended_at/ended_by/reason", s == 200 and b.get("ended_at") and b.get("ended_by") == ADMIN, f"{s} {b}")
    s, _, b = call("POST", eurl, H(write=True, extra={"Idempotency-Key": str(uuid.uuid4())}), {"reason": "again"})
    check("L", "end again -> 409", s == 409, f"{s} {b}")
    s, _, b = call("GET", url + "?live=true", H())
    check("L", "live=true leaves the ended link out", s == 200 and l["link_id"] not in [x["link_id"] for x in b], f"{s} {brief(b)}")
    s, _, b = call("GET", url, H())
    check("L", "full list keeps the ended link (never deleted)", s == 200 and l["link_id"] in [x["link_id"] for x in b], f"{s}")
    s, _, b = call("POST", url, H(write=True, extra={"Idempotency-Key": str(uuid.uuid4())}), {"control_ref": "FIN-AP-01"})
    check("L", "re-link after end -> 201 new link", s == 201 and b.get("link_id") != l["link_id"], f"{s} {b}")


# ── M. events and decision ledger ────────────────────────────────────────────
def sec_m():
    time.sleep(6)
    ids = [STATE["ob1"]["obligation_id"], STATE["ob2"]["obligation_id"]]
    rows = psql("obligations", "select event_type||'|'||status from event_outbox where event_payload::text like '%" + ids[0] + "%' or event_payload::text like '%" + ids[1] + "%'")
    types = [r.split("|") for r in rows.splitlines() if r]
    check("M", "outbox holds obligation.created/updated/closed for this run", {"obligation.created", "obligation.closed"} <= {t for t, _ in types}, rows)
    check("M", "every outbox row of this run is PUBLISHED", types and all(st == "PUBLISHED" for _, st in types), rows)
    clk = STATE.get("clock", {}).get("clock_id", "none")
    rows = psql("obligations", f"select event_type||'|'||status from event_outbox where event_payload::text like '%{clk}%'")
    ct = {r.split("|")[0] for r in rows.splitlines() if r}
    check("M", "clock events emitted (started, fulfilled)", {"obligation.clock.started", "obligation.clock.fulfilled"} <= ct, rows)
    pend = psql("obligations", "select count(*) from event_outbox where status<>'PUBLISHED'")
    check("M", "nothing stuck in the event outbox", pend == "0", pend)
    ev = STATE.get("evaluated", {}).get("clock", {}).get("clock_id")  # RAISED is keyed by the clock
    wc = STATE.get("clock2")
    time.sleep(4)
    rows = psql("obligations", f"select decision_id||'|'||(delivered_at is not null) from decision_log_outbox where decision_id = 'obl-raise-{ev}' or decision_id like 'obl-waive-{wc}%'")
    check("M", "decision-log outbox: RAISED (evaluate) and WAIVED records delivered", len(rows.splitlines()) == 2 and all(r.endswith("|true") or r.endswith("|t") for r in rows.splitlines()), rows)
    gdl = psql("governance_decision_log", f"select outcome||'|'||actor_id from governance_decisions where decision_id = 'obl-raise-{ev}' or decision_id like 'obl-waive-{wc}%' order by 1")
    check("M", "governance ledger holds RAISED and WAIVED as svc-obligations", gdl.splitlines() == ["RAISED|svc-obligations", "WAIVED|svc-obligations"], gdl)


# ── N. breaker: caller refusals must not open it ─────────────────────────────
def sec_n():
    gb = STATE["GB"]
    for i in range(6):
        create(ob_body(f"E2E-OB-{RUN}-BAD{i}", str(uuid.uuid4())))
    s, _, b = create(ob_body(f"E2E-OB-{RUN}-AFTERBAD", gb))
    check("N", "after 6 unknown-jurisdiction refusals a valid create -> 201 (breaker stays closed)", s == 201, f"{s} {b}")
    for i in range(6):
        call("GET", OB + f"/v1/obligations?legal_entity_id={uuid.uuid4()}", H())
    s, _, b = call("GET", OB + f"/v1/obligations?legal_entity_id={uuid.uuid4()}", H())
    check("N", "list naming a foreign entity -> 403 forbidden", s == 403, f"{s} {b}")
    s, _, b = call("GET", OB + f"/v1/obligations?legal_entity_id={ENTITY}&limit=1", H())
    check("N", "after 7 foreign-entity refusals own reads still 200 (authz breaker closed)", s == 200, f"{s} {b}")
    oid = STATE["clock_ob"]
    for i in range(6):
        start_clock(oid, clock_body(rule_obligation_code="NO_SUCH_RULE"))
    s, _, b = start_clock(oid, clock_body(period_end="2027-02-28"))
    check("N", "after 6 refused calculations a valid clock start -> 201", s == 201, f"{s} {b}")
    for i in range(6):
        start_clock(oid, clock_body(facts={"period_end": "not-a-date"}))
    s, _, b = start_clock(oid, clock_body(period_end="2027-03-31"))
    check("N", "after 6 bad-facts calculations a valid clock start -> 201", s == 201, f"{s} {b}")


# ── O. fail closed when a dependency is down ─────────────────────────────────
def docker(*args):
    subprocess.run(["docker", *args], capture_output=True, text=True)


def wait_healthy(name, secs=90):
    for _ in range(secs // 3):
        out = subprocess.run(["docker", "inspect", "-f", "{{.State.Health.Status}}", name], capture_output=True, text=True).stdout.strip()
        if out == "healthy":
            return True
        time.sleep(3)
    return False


def sec_o():
    gb = STATE["GB"]
    docker("stop", "jurisdiction-rules-svc")
    s, _, b = create(ob_body(f"E2E-OB-{RUN}-JDOWN", gb))
    check("O", "jurisdiction-rules down: create -> 503 jurisdiction_service_unavailable", s == 503, f"{s} {b}")
    s, _, b = start_clock(STATE["clock_ob"], clock_body(period_end="2027-04-30"))
    check("O", "jurisdiction-rules down: clock start -> 503", s == 503, f"{s} {b}")
    s, _, b = call("GET", OB + f"/v1/obligations/{STATE['ob1']['obligation_id']}", H())
    check("O", "jurisdiction-rules down: reads still 200", s == 200, f"{s} {b}")
    docker("start", "jurisdiction-rules-svc")
    wait_healthy("jurisdiction-rules-svc")
    time.sleep(31)  # breaker timeout
    s, _, b = create(ob_body(f"E2E-OB-{RUN}-JUP", gb))
    check("O", "jurisdiction-rules back: create -> 201", s == 201, f"{s} {b}")

    docker("stop", "evidence-requirements-svc")
    s, _, c = start_clock(STATE["clock_ob"], clock_body(period_end="2027-05-31"))
    if s == 201:
        s, _, b = call("POST", OB + f"/v1/obligations/{STATE['clock_ob']}/clocks/{c['clock_id']}/satisfy",
                       H(write=True, extra={"If-Match": f'"{c["row_version"]}"'}), {"evidence_refs": [f"FILING_RECEIPT:DOWN-{RUN}"]})
        check("O", "evidence-requirements down: satisfy -> 503 (fail closed)", s == 503, f"{s} {b}")
        s, _, g = call("GET", OB + f"/v1/obligations/{STATE['clock_ob']}/clocks/{c['clock_id']}", H())
        check("O", "clock still not fulfilled", g.get("clock_state") != "FULFILLED", g.get("clock_state"))
    docker("start", "evidence-requirements-svc")
    wait_healthy("evidence-requirements-svc")

    docker("stop", "policy-svc")
    s, _, b = call("POST", OB + f"/v1/obligations/{STATE['ob1']['obligation_id']}/controls", H(write=True, extra={"Idempotency-Key": str(uuid.uuid4())}), {"control_ref": "IAM-SOD-02"})
    check("O", "policy-svc down: link control -> 503", s == 503, f"{s} {b}")
    docker("start", "policy-svc")
    wait_healthy("policy-svc")

    docker("stop", "authorization-svc")
    s, _, b = call("GET", OB + f"/v1/obligations/{STATE['ob1']['obligation_id']}", H())
    check("O", "authorization down: read -> 503 authorization_unavailable", s == 503, f"{s} {b}")
    s, _, b = create(ob_body(f"E2E-OB-{RUN}-ADOWN", gb))
    check("O", "authorization down: create -> 503", s == 503, f"{s} {b}")
    docker("start", "authorization-svc")
    wait_healthy("authorization-svc")


# ── P. clock worker: escalation milestones ───────────────────────────────────
def sec_p():
    gb = STATE["GB"]
    s, _, o = create(ob_body(f"E2E-OB-{RUN}-ESC", gb, lifecycle_model="EXTENDED", clock_class="HARD_LEGAL"))
    oid = o["obligation_id"]
    ms = [{"kind": "ESCALATION", "offset_seconds": 60, "action": "RAISE_PRIORITY", "params": {"priority": "CRITICAL"}},
          {"kind": "ESCALATION", "offset_seconds": 120, "action": "ADD_OWNER", "params": {"owner": LEGAL}},
          {"kind": "ESCALATION", "offset_seconds": 180, "action": "NOTIFY"},
          {"kind": "ESCALATION", "offset_seconds": 240, "action": "OPEN_CASE"}]
    s, _, c = start_clock(oid, clock_body(period_end="2026-09-30", milestones=ms))
    if not check("P", "overdue clock with 4 escalation milestones -> 201", s == 201, f"{s} {c}"):
        return
    cb = OB + f"/v1/obligations/{oid}/clocks/{c['clock_id']}"
    ev = []
    for _ in range(40):
        time.sleep(5)
        s, _, ev = call("GET", cb + "/escalations", H())
        done = {(e["action"], e["outcome"]) for e in ev} if s == 200 else set()
        if {("RAISE_PRIORITY", "APPLIED"), ("ADD_OWNER", "APPLIED"), ("NOTIFY", "APPLIED"), ("OPEN_CASE", "COMPLETED")} <= done:
            break
    done = {(e["action"], e["outcome"]) for e in ev}
    check("P", "worker fired RAISE_PRIORITY, ADD_OWNER, NOTIFY and opened a workflow case", {("RAISE_PRIORITY", "APPLIED"), ("ADD_OWNER", "APPLIED"),
          ("NOTIFY", "APPLIED"), ("OPEN_CASE", "COMPLETED")} <= done, ev)
    check("P", "each milestone fired once", sorted(e["action"] for e in ev if e["outcome"] in ("APPLIED", "COMPLETED")) == ["ADD_OWNER", "NOTIFY", "OPEN_CASE", "RAISE_PRIORITY"], ev)
    s, _, g = call("GET", cb, H())
    check("P", "escalation raised priority and owners but never moved the clock (R-INV-19)", g.get("priority") == "CRITICAL"
          and LEGAL in (g.get("additional_owners") or []) and g.get("clock_state") == "OVERDUE" and g.get("due_at") == c.get("due_at"), g)


# ── R. regressions of the 21 Dec 2026 live test ───────────────────────────
def sec_r():
    gb = STATE["GB"]
    ob = lambda code, **kw: ob_body(code, gb, **kw)
    # caller mistakes are 400, never an outage, and never open a breaker
    for _ in range(6):
        s, _, b = call("GET", OB + "/v1/obligations?legal_entity_id=not-a-uuid", H())
    check("R", "?legal_entity_id=not-a-uuid -> 400 invalid_field", s == 400, f"{s} {b}")
    s, _, b = call("GET", OB + f"/v1/obligations?legal_entity_id={ENTITY}&limit=1", H())
    check("R", "after 6 malformed entities own reads still 200 (authz breaker closed)", s == 200, f"{s} {b}")
    s, _, b = create(ob(f"E2E-OB-{RUN}-R01", severity_level="S" * 40))
    check("R", "severity_level longer than its column -> 400 (not 503)", s == 400, f"{s} {b}")
    s, _, b = call("GET", OB + f"/v1/obligations?legal_entity_id={ENTITY}&jurisdiction_id=x", H())
    check("R", "?jurisdiction_id=x -> 400 (not 503)", s == 400, f"{s} {b}")
    s, _, b = create(ob(f"E2E-OB-{RUN}-R02", effective_from=now_iso(10), effective_to=now_iso(1)))
    check("R", "effective_to before effective_from -> 400", s == 400, f"{s} {b}")
    # replays
    key = str(uuid.uuid4())
    body = ob(f"E2E-OB-{RUN}-R03")
    s, _, o = create(body, key=key)
    oid = o.get("obligation_id")
    s, _, b = create(dict(body, lifecycle_model="EXTENDED"))
    check("R", "same code, other lifecycle_model -> 409", s == 409, f"{s} {brief(b)}")
    s, _, b = create(body, p=HR, key=key)
    check("R", "hr replays admin's Idempotency-Key + body -> refused without the record", s in (400, 403, 409) and not b.get("obligation_id"), f"{s} {brief(b)}")
    fb = {"filing_type": "VAT_RETURN", "filing_authority": "HMRC", "submission_channel": "MTD_API", "period_key": "R" + RUN[:4]}
    fkey = {"Idempotency-Key": str(uuid.uuid4())}
    base = OB + f"/v1/obligations/{oid}/filing-requirements"
    s, _, f1 = call("POST", base, H(write=True, extra=fkey), fb)
    s, _, f2 = call("POST", base, H(write=True, extra=fkey), fb)
    check("R", "filing retry with the same key -> 200 the first requirement", s == 200 and f2.get("filing_requirement_id") == f1.get("filing_requirement_id"), f"{s} {brief(f2)}")
    s, _, b = call("POST", base, H(write=True, extra=fkey), dict(fb, filing_type="EC_SALES_LIST"))
    check("R", "filing same key, other body -> 409", s == 409, f"{s} {brief(b)}")
    fid = f1.get("filing_requirement_id")
    s, _, b = call("POST", base + f"/{fid}/status", H(write=True), {"filing_status": "SUBMITTED"})
    check("R", "/status -> SUBMITTED -> 409 use_named_command (needs /submit)", s == 409 and E(b) == "use_named_command", f"{s} {b}")
    ekey = {"Idempotency-Key": str(uuid.uuid4())}
    eb = {"policy_code": f"E2E_ESC_R_{RUN}", "milestones": [{"kind": "WARNING", "offset_seconds": -86400, "action": "MARK_DUE_SOON"}]}
    s, _, p1 = call("POST", OB + "/v1/escalation-policies", H(write=True, extra=ekey), eb)
    s, _, p2 = call("POST", OB + "/v1/escalation-policies", H(write=True, extra=ekey), eb)
    check("R", "escalation policy retry with the same key -> 200 v1, no v2", s == 200 and p2.get("escalation_policy_id") == p1.get("escalation_policy_id") and p2.get("version") == 1, f"{s} {brief(p2)}")
    d = {"jurisdiction_code": "GB", "entity_ref": ENTITY, "decision": "APPLICABLE", "source_rule_ref": "HMRC-VAT-MTD",
         "source_rule_version": "1", "effective_from": now_iso(-1), "decided_by_principal_id": ADMIN, "created_by_principal_id": ADMIN, "confidence": 1.7}
    s, _, b = call("POST", OB + f"/v1/obligations/{oid}/applicability-decisions", H(write=True), d)
    check("R", "applicability confidence 1.7 -> 400", s == 400, f"{s} {b}")
    # EXTENDED facts, finality and actions
    def active(code):
        s, _, x = create(ob(code, lifecycle_model="EXTENDED", clock_class="REGULATORY"))
        call("POST", OB + f"/v1/obligations/{x['obligation_id']}/transition", H(write=True),
             {"obligation_status": "ACTIVE", "trigger_description": "Quarter end", "calculation_method": "1 month 7 days after period end"})
        return x["obligation_id"]
    tr = lambda xid, body, extra=None: call("POST", OB + f"/v1/obligations/{xid}/transition", H(write=True, extra=extra), body)
    a, succ = active(f"E2E-OB-{RUN}-R10"), active(f"E2E-OB-{RUN}-R11")
    s, _, b = tr(a, {"obligation_status": "SUPERSEDED"})
    check("R", "SUPERSEDED without a successor -> 409 successor_required", s == 409 and E(b) == "successor_required", f"{s} {b}")
    s, _, b = tr(a, {"obligation_status": "SUPERSEDED", "superseded_by_obligation_id": str(uuid.uuid4())})
    check("R", "SUPERSEDED naming an unknown successor -> 422", s == 422, f"{s} {b}")
    s, _, b = tr(a, {"obligation_status": "IN_PROGRESS"}, {"If-Match": '"1"'})
    check("R", "/transition stale If-Match -> 412", s == 412, f"{s} {b}")
    s, _, b = call("GET", OB + f"/v1/obligations/{a}/available-actions", H())
    cmds = {x["command"] for x in (b or {}).get("actions", [])}
    check("R", "EXTENDED available-actions offer transition:* and no status:*", "transition:FULFILLED" in cmds and not any(c.startswith("status:") for c in cmds), f"{s} {sorted(cmds)}")
    s, _, b = tr(a, {"obligation_status": "SUPERSEDED", "superseded_by_obligation_id": succ})
    check("R", "SUPERSEDED naming a real successor -> 200", s == 200 and b.get("obligation_status") == "SUPERSEDED", f"{s} {brief(b)}")
    s, _, b = call("PATCH", OB + f"/v1/obligations/{a}", H(write=True, extra={"If-Match": f'"{b.get("version")}"'}), {"title": "edit after final"})
    check("R", "PATCH a SUPERSEDED obligation -> 409 already_closed", s == 409, f"{s} {b}")
    s, _, b = call("GET", OB + f"/v1/obligations/{a}/available-actions", H())
    check("R", "a final EXTENDED obligation offers no actions", s == 200 and b.get("actions") == [], f"{s} {b}")
    c = active(f"E2E-OB-{RUN}-R12")
    tr(c, {"obligation_status": "OVERDUE"})
    s, _, b = tr(c, {"obligation_status": "BREACHED"})
    check("R", "BREACHED without breach_note -> 409", s == 409 and E(b) == "breach_note_required", f"{s} {b}")


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--only", default="")
    ap.add_argument("--outages", action="store_true")
    ap.add_argument("--workers", action="store_true")
    a = ap.parse_args()
    for p in (ADMIN, LEGAL, HR):
        seed.sign_in(p)
    s, _, rows = call("GET", JUR + "/v1/jurisdictions?active=true&limit=200", H())
    STATE["GB"] = next(j["jurisdiction_id"] for j in rows if j["jurisdiction_code"] == "GB" and j["jurisdiction_type"] == "COUNTRY")
    s, _, rows = call("GET", OB + f"/v1/obligations?legal_entity_id={ENTITY}&owner_principal_id={LEGAL}&limit=1", H())
    STATE["other_ob"] = rows[0]["obligation_id"] if s == 200 and rows else None
    print(f"run {RUN}  GB={STATE['GB']}")
    secs = [("A", sec_a), ("B", sec_b), ("C", sec_c), ("D", sec_d), ("E", sec_e), ("F", sec_f), ("G", sec_g), ("H", sec_h),
            ("I", sec_i), ("J", sec_j), ("K", sec_k), ("K2", sec_k2), ("L", sec_l), ("M", sec_m), ("N", sec_n), ("R", sec_r)]
    if a.workers:
        secs.append(("P", sec_p))
    if a.outages:
        secs.append(("O", sec_o))
    only = set(x for x in a.only.split(",") if x)
    for name, fn in secs:
        if only and name not in only and name not in ("B",):
            continue
        print(f"\n== {name} ==", flush=True)
        try:
            fn()
        except Exception as e:  # keep going: a crash in one section is a finding
            check(name, "section ran without a crash", False, repr(e))
    p = sum(1 for r in results if r[2])
    f = [r for r in results if not r[2]]
    print(f"\n{p} pass, {len(f)} fail")
    for r in f:
        print(f"  FAIL {r[0]} {r[1]} -- {str(r[3])[:300]}")
    sys.exit(1 if f else 0)


if __name__ == "__main__":
    main()
