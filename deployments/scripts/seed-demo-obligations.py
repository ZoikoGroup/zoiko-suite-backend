#!/usr/bin/env python3
"""Seed demo obligations for the Obligations console, through the real APIs.

Every record is written by a service's own API as a demo principal, so every
number the console shows comes from the services and nothing is invented:

  1. jurisdiction-rules-svc: makes sure GB, US, IN and SG exist, through the
     registry's own maker-checker import (admin proposes, legal counsel approves).
  2. obligations-svc: about 30 obligations on Zoiko Demo UK with title,
     description and owner (migration 000018), mixed sources and due dates,
     then status moves (IN_PROGRESS / OVERDUE / CLOSED), three AI-extracted
     CANDIDATE obligations (awaiting validation), three FULFILLED with
     evidence, and links to existing policy-svc controls.
  3. workflow-svc: three OBLIGATION_REVIEW approvals (subject_type obligation),
     requested by admin, decided by legal counsel.

Idempotent: a second run creates nothing (obligation_code dedup, live-link and
pending-review checks, status checks). Signs in once per person
(identity-context-svc throttles /v1/authenticate per IP).

Run: python3 seed-demo-obligations.py [--dry-run]
"""

import argparse
import json
import sys
import urllib.error
import urllib.request
import uuid
from datetime import datetime, timedelta, timezone

TENANT = "11111111-1111-1111-1111-111111111111"
ENTITY = "22222222-2222-2222-2222-222222222222"  # Zoiko Demo UK

ADMIN = "33333333-3333-3333-3333-333333333333"
TAX = "44444444-4444-4444-4444-444444444444"
CFO = "55555555-5555-5555-5555-555555555555"
LEGAL = "66666666-6666-6666-6666-666666666666"
HR = "77777777-7777-7777-7777-777777777777"
PROCUREMENT = "88888888-8888-8888-8888-888888888888"
SECURITY = "99999999-9999-9999-9999-999999999999"

CREDS = {
    ADMIN: ("admin@zoikosuite.com", "Zoiko@Governance1"),
    LEGAL: ("legal.counsel@zoikosuite.com", "Zoiko@Legal2026!"),
}

IDENTITY = "http://127.0.0.1:8080"
JURISDICTION = "http://127.0.0.1:8082"
POLICY = "http://127.0.0.1:8085"
OBLIGATIONS = "http://127.0.0.1:8088"
WORKFLOW = "http://127.0.0.1:8090"

JURISDICTIONS = [
    ("GB", "United Kingdom"),
    ("US", "United States"),
    ("IN", "India"),
    ("SG", "Singapore"),
]

# code, title, description, type, source type, source id, source reference,
# jurisdiction, due in days, severity, function, owner, plan, control refs.
# plan: open | in_progress | overdue | closed | candidate | fulfilled | review
OBLIGATIONS_SPEC = [
    ("OBL-2026-001", "Data protection records refresh", "Refresh the record of processing activities for every system that holds personal data, and confirm each lawful basis.",
     "DISCLOSURE", "JURISDICTION_RULE", "UK-GDPR-ART30", "UK GDPR Art. 30 — records of processing activities", "GB", 4, "HIGH", "Compliance", SECURITY, "open", ["IAM-SOD-02"]),
    ("OBL-2026-002", "Annual corporate filing (U.S.)", "File the Delaware annual franchise tax report and pay the franchise tax for the U.S. subsidiary.",
     "FILING", "FILING_RULE", "US-DE-ANNUAL-REPORT", "Delaware annual franchise tax report", "US", 12, "HIGH", "Legal", LEGAL, "in_progress", []),
    ("OBL-2026-003", "Vendor security assessment", "Annual security assessment of critical vendors to ensure ongoing compliance with the Group's information security requirements.",
     "CONTRACTUAL_DELIVERABLE", "POLICY_MANDATE", "IT-SEC-001", "IT-SEC-001 – Vendor Security Standard (v3.0)", "GB", -18, "CRITICAL", "Compliance", PROCUREMENT, "overdue", ["FIN-AP-01", "IAM-SOD-02"]),
    ("OBL-2026-004", "Employment policy review", "Review the employee handbook and employment policies against this year's statutory changes.",
     "REGULATORY_REPORT", "POLICY_MANDATE", "HR-POL-004", "HR-POL-004 – Employment Policy Framework (v2.1)", "GB", 34, "MEDIUM", "HR", HR, "open", []),
    ("OBL-2026-005", "Licence renewal – Communications", "Renew the general authorisation for electronic communications services before it lapses.",
     "LICENCE_RENEWAL", "JURISDICTION_RULE", "OFCOM-GA-2026", "Ofcom general authorisation – annual renewal", "GB", 40, "HIGH", "Legal", LEGAL, "review", []),
    ("OBL-2026-006", "VAT return Q4 2026", "Prepare and submit the quarterly VAT return under Making Tax Digital and settle the liability.",
     "TAX_PAYMENT", "FILING_RULE", "HMRC-VAT-MTD", "HMRC Making Tax Digital – VAT return", "GB", 7, "HIGH", "Tax", TAX, "open", []),
    ("OBL-2026-007", "Payroll RTI submission", "Send the Full Payment Submission for the November payroll on or before payday.",
     "FILING", "FILING_RULE", "HMRC-RTI-FPS", "HMRC RTI – Full Payment Submission", "GB", 2, "HIGH", "Payroll", CFO, "open", []),
    ("OBL-2026-008", "Corporate income tax return (India)", "File the ITR-6 return for the Indian branch with the audited statements attached.",
     "FILING", "FILING_RULE", "IN-ITR-6", "Income Tax Act – ITR-6 return", "IN", 25, "HIGH", "Tax", TAX, "open", []),
    ("OBL-2026-009", "GST annual return (GSTR-9)", "File the annual GST return reconciling every monthly GSTR-1 and GSTR-3B for the year.",
     "FILING", "FILING_RULE", "IN-GST-GSTR9", "CGST Rules – GSTR-9 annual return", "IN", -6, "CRITICAL", "Tax", TAX, "open", []),
    ("OBL-2026-010", "Singapore annual return (ACRA)", "Hold the AGM and file the annual return with ACRA for the Singapore entity.",
     "FILING", "FILING_RULE", "SG-ACRA-AR", "Companies Act s197 – annual return", "SG", 55, "MEDIUM", "Legal", LEGAL, "open", []),
    ("OBL-2026-011", "Customer SLA uptime report", "Deliver the monthly availability report with incident root causes to the customer.",
     "CONTRACTUAL_DELIVERABLE", "CONTRACT_CLAUSE", "MSA-4821-12.3", "MSA #4821 Clause 12.3 – monthly uptime report", "GB", 3, "MEDIUM", "Compliance", SECURITY, "open", []),
    ("OBL-2026-012", "Supplier insurance certificate", "Obtain the supplier's renewed professional indemnity certificate before the policy lapses.",
     "CONTRACTUAL_DELIVERABLE", "CONTRACT_CLAUSE", "PSA-2207-9.1", "PSA #2207 Clause 9.1 – insurance evidence", "US", 21, "LOW", "Finance", PROCUREMENT, "open", []),
    ("OBL-2026-013", "SOX control attestation Q4", "Management attestation over the quarter's key financial controls, with test evidence.",
     "REGULATORY_REPORT", "POLICY_MANDATE", "FIN-CTRL-002", "FIN-CTRL-002 – Financial Controls Policy (v4.0)", "US", 18, "HIGH", "Finance", CFO, "in_progress", ["FIN-AP-01"]),
    ("OBL-2026-014", "Information security policy review", "Annual review and re-approval of the information security policy set.",
     "REGULATORY_REPORT", "POLICY_MANDATE", "IT-SEC-000", "IT-SEC-000 – Information Security Policy (v5.2)", "GB", 28, "MEDIUM", "Compliance", SECURITY, "open", []),
    ("OBL-2026-015", "Anti-bribery training completion", "Every employee completes the annual anti-bribery and corruption course.",
     "REGULATORY_REPORT", "POLICY_MANDATE", "HR-ABC-01", "HR-ABC-01 – Anti-Bribery Policy (v3.0)", "GB", -3, "MEDIUM", "HR", HR, "overdue", []),
    ("OBL-2026-016", "Data breach register review", "Review the personal data breach register and confirm each notifiable breach was reported within 72 hours.",
     "DISCLOSURE", "JURISDICTION_RULE", "UK-GDPR-ART33", "UK GDPR Art. 33 – breach notification", "GB", 9, "HIGH", "Compliance", SECURITY, "candidate", []),
    ("OBL-2026-017", "Software licence true-up (Microsoft EA)", "Count deployed seats and settle the annual enterprise agreement true-up.",
     "LICENCE_RENEWAL", "CONTRACT_CLAUSE", "EA-7781-5.2", "Enterprise Agreement #7781 Clause 5.2 – true-up", "US", 45, "MEDIUM", "Finance", PROCUREMENT, "open", []),
    ("OBL-2026-018", "Pension auto-enrolment re-declaration", "Re-enrol eligible staff and submit the re-declaration of compliance.",
     "FILING", "FILING_RULE", "TPR-REDECL", "The Pensions Regulator – re-declaration of compliance", "GB", 60, "MEDIUM", "Payroll", HR, "open", []),
    ("OBL-2026-019", "Board minutes filing", "File the signed board minutes approving the interim dividend in the statutory register.",
     "FILING", "BOARD_RESOLUTION", "BR-2026-11", "Board resolution BR-2026-11 – interim dividend", "GB", 14, "LOW", "Legal", LEGAL, "open", []),
    ("OBL-2026-020", "Transfer pricing documentation", "Prepare the local file and master file for international related-party transactions.",
     "REGULATORY_REPORT", "JURISDICTION_RULE", "IN-TP-92D", "Income Tax Act s92D – transfer pricing documentation", "IN", 50, "HIGH", "Tax", TAX, "candidate", []),
    ("OBL-2026-021", "Customer data deletion SLA", "Delete customer personal data within 30 days of contract end and certify the deletion.",
     "CONTRACTUAL_DELIVERABLE", "CONTRACT_CLAUSE", "DPA-3310-7.4", "DPA #3310 Clause 7.4 – deletion on termination", "GB", 6, "HIGH", "Compliance", SECURITY, "review", []),
    ("OBL-2026-022", "1099 vendor information returns", "Issue Forms 1099-NEC to vendors and file them with the IRS.",
     "FILING", "FILING_RULE", "US-IRS-1099", "IRS – Form 1099-NEC filing", "US", 62, "MEDIUM", "Tax", TAX, "open", []),
    ("OBL-2026-023", "Business continuity test", "Run the annual business continuity exercise and record the lessons learned.",
     "REGULATORY_REPORT", "POLICY_MANDATE", "IT-BCP-01", "IT-BCP-01 – Business Continuity Standard (v2.0)", "SG", 35, "MEDIUM", "Compliance", SECURITY, "open", []),
    ("OBL-2026-024", "VAT return Q3 2026", "Quarterly VAT return under Making Tax Digital (filed and paid).",
     "TAX_PAYMENT", "FILING_RULE", "HMRC-VAT-MTD", "HMRC Making Tax Digital – VAT return", "GB", -23, "HIGH", "Tax", TAX, "closed", []),
    ("OBL-2026-025", "Modern slavery statement", "Publish the annual modern slavery statement approved by the board.",
     "DISCLOSURE", "JURISDICTION_RULE", "UK-MSA-S54", "Modern Slavery Act 2015 s54 – annual statement", "GB", -10, "MEDIUM", "Legal", LEGAL, "fulfilled", []),
    ("OBL-2026-026", "Annual accounts filing (Companies House)", "File the audited annual accounts with Companies House.",
     "FILING", "FILING_RULE", "CH-AA-01", "Companies Act 2006 s441 – annual accounts", "GB", -40, "HIGH", "Finance", CFO, "fulfilled", []),
    ("OBL-2026-027", "Gender pay gap report", "Publish the gender pay gap figures and written statement.",
     "DISCLOSURE", "JURISDICTION_RULE", "UK-GPG-2017", "Equality Act 2010 (Gender Pay Gap Information) Regulations 2017", "GB", -55, "MEDIUM", "HR", HR, "fulfilled", []),
    ("OBL-2026-028", "Penetration test remediation", "Remediate the high findings of the annual external penetration test.",
     "REGULATORY_REPORT", "POLICY_MANDATE", "IT-SEC-014", "IT-SEC-014 – Vulnerability Management Standard (v1.3)", "GB", -15, "HIGH", "Compliance", SECURITY, "closed", []),
    ("OBL-2026-029", "Export control screening refresh", "Re-screen every customer and supplier against the current denied-party lists.",
     "REGULATORY_REPORT", "JURISDICTION_RULE", "US-EAR-744", "Export Administration Regulations Part 744", "US", 16, "HIGH", "Legal", PROCUREMENT, "open", []),
    ("OBL-2026-030", "Whistleblowing policy review", "Review the whistleblowing policy and the reporting channel's response times.",
     "REGULATORY_REPORT", "POLICY_MANDATE", "HR-WB-02", "HR-WB-02 – Whistleblowing Policy (v1.4)", "GB", 26, "LOW", "HR", HR, "review", []),
]

created = {"jurisdictions": 0, "obligations": 0, "transitions": 0, "links": 0, "reviews": 0}
notes = []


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


def brief(b):
    if isinstance(b, dict):
        return b.get("detail") or b.get("error") or b.get("code") or b.get("title") or json.dumps(b)[:200]
    return str(b)[:200]


JWT = {}


def headers(principal, write=False, entity=ENTITY, extra=None):
    h = {
        "X-Tenant-Id": TENANT,
        "X-Principal-Id": principal,
        "X-Legal-Entity-Id": entity,
        "X-Correlation-ID": "seed-obligations-" + uuid.uuid4().hex[:12],
        "X-Request-Id": str(uuid.uuid4()),
        "X-Source-Channel": "api",
        "X-Source-System": "seed-demo-obligations",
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
        sys.exit(f"sign-in failed for {email}: HTTP {s} {brief(b)}")
    s, _, r = call("POST", IDENTITY + "/v1/context/resolve", headers(principal, write=True), {"bearer_token": b["access_token"], "legal_entity_id": ENTITY})
    if s != 200 or not r.get("envelope_jwt"):
        sys.exit(f"envelope resolve failed for {email}: HTTP {s} {brief(r)}")
    JWT[principal] = r["envelope_jwt"]


def ensure_jurisdictions(dry):
    s, _, rows = call("GET", JURISDICTION + "/v1/jurisdictions?active=true&limit=200", headers(ADMIN))
    if s != 200:
        sys.exit(f"jurisdiction list failed: HTTP {s} {brief(rows)}")
    by_code = {(j["jurisdiction_code"], j["jurisdiction_type"]): j["jurisdiction_id"] for j in rows if j.get("active_flag")}
    missing = [(c, n) for c, n in JURISDICTIONS if (c, "COUNTRY") not in by_code]
    if missing and not dry:
        when = (datetime.now(timezone.utc) - timedelta(days=1)).replace(microsecond=0).isoformat()
        body = {
            "source_standard": "ISO 3166-1",
            "source_version": "zoiko-demo-2026-11",
            "evidence_ref": "https://www.iso.org/iso-3166-country-codes.html",
            "summary": "Demo countries for the Obligations console: " + ", ".join(c for c, _ in missing),
            "items": [{"action": "ADD", "target": {"code": c, "type": "COUNTRY"}, "jurisdiction_name": n,
                       "authority_type": "NATIONAL", "effective_from": when} for c, n in missing],
        }
        s, _, batch = call("POST", JURISDICTION + "/v1/admin/jurisdiction-imports", headers(ADMIN, write=True), body)
        if s not in (200, 201):
            sys.exit(f"jurisdiction import proposal refused: HTTP {s} {brief(batch)}")
        if batch.get("invalid_count"):
            sys.exit(f"jurisdiction import has invalid rows: {json.dumps(batch)[:500]}")
        if batch.get("status") != "APPLIED":
            s, h, cur = call("GET", JURISDICTION + f"/v1/admin/jurisdiction-imports/{batch['batch_id']}", headers(LEGAL))
            etag = h.get("ETag") if h else None
            s, _, done = call("POST", JURISDICTION + f"/v1/admin/jurisdiction-imports/{batch['batch_id']}/approve",
                              headers(LEGAL, write=True, extra={"If-Match": etag} if etag else None), {"reason": "Demo countries for the Obligations console"})
            if s != 200:
                sys.exit(f"jurisdiction import approval refused: HTTP {s} {brief(done)}")
        created["jurisdictions"] += len(missing)
        s, _, rows = call("GET", JURISDICTION + "/v1/jurisdictions?active=true&limit=200", headers(ADMIN))
        by_code = {(j["jurisdiction_code"], j["jurisdiction_type"]): j["jurisdiction_id"] for j in rows if j.get("active_flag")}
    out = {}
    for c, _ in JURISDICTIONS:
        jid = by_code.get((c, "COUNTRY"))
        if not jid and not dry:
            sys.exit(f"jurisdiction {c} is still missing after the import")
        out[c] = jid
    return out


def existing_obligations():
    s, _, rows = call("GET", OBLIGATIONS + f"/v1/obligations?legal_entity_id={ENTITY}&limit=200", headers(ADMIN))
    if s != 200:
        sys.exit(f"obligation list failed: HTTP {s} {brief(rows)}")
    return {o["obligation_code"]: o for o in rows}


def iso_due(days):
    d = (datetime.now(timezone.utc) + timedelta(days=days)).date()
    return f"{d.isoformat()}T00:00:00Z"


def post_obligation(spec, jur, dry):
    code, title, desc, typ, src, src_id, src_ref, jcode, due, sev, fn, owner, plan, _ = spec
    body = {
        "legal_entity_id": ENTITY, "jurisdiction_id": jur[jcode], "obligation_source_type": src, "obligation_source_id": src_id,
        "obligation_code": code, "obligation_type": typ, "due_date": iso_due(due), "severity_level": sev,
        "responsible_function": fn, "source_reference": src_ref, "created_by_principal_id": ADMIN,
        "title": title, "description": desc, "owner_principal_id": owner,
    }
    if plan in ("candidate", "fulfilled"):
        body["lifecycle_model"] = "EXTENDED"
        body["clock_class"] = "REGULATORY"
    if plan == "candidate":
        body["extracted_by_ai"] = True
    if dry:
        return None
    s, _, o = call("POST", OBLIGATIONS + "/v1/obligations", headers(ADMIN, write=True), body)
    if s not in (200, 201):
        sys.exit(f"{code}: create refused HTTP {s} {brief(o)}")
    if s == 201:
        created["obligations"] += 1
    return o


def legacy_move(o, target):
    if o["obligation_status"] == target:
        return o
    s, _, r = call("POST", OBLIGATIONS + f"/v1/obligations/{o['obligation_id']}/status", headers(ADMIN, write=True), {"obligation_status": target})
    if s != 200:
        notes.append(f"{o['obligation_code']}: {target} refused HTTP {s} {brief(r)}")
        return o
    created["transitions"] += 1
    return r


def extended_move(o, target, evidence):
    s, _, r = call("POST", OBLIGATIONS + f"/v1/obligations/{o['obligation_id']}/transition", headers(ADMIN, write=True),
                   {"obligation_status": target, **evidence})
    if s != 200:
        notes.append(f"{o['obligation_code']}: {target} refused HTTP {s} {brief(r)}")
        return o
    created["transitions"] += 1
    return r


def apply_plan(spec, o):
    code, plan = spec[0], spec[12]
    st = o["obligation_status"]
    if plan == "in_progress" and st == "OPEN":
        return legacy_move(o, "IN_PROGRESS")
    if plan == "overdue" and st in ("OPEN", "IN_PROGRESS"):
        return legacy_move(o, "OVERDUE")
    if plan == "closed" and st != "CLOSED":
        return legacy_move(o, "CLOSED")
    if plan == "fulfilled":
        if st == "PLANNED":
            o = extended_move(o, "ACTIVE", {"trigger_description": "Financial year end 31 March 2026",
                                            "calculation_method": "Statutory period after year end per " + spec[6]})
            st = o["obligation_status"]
        if st == "ACTIVE":
            o = extended_move(o, "FULFILLED", {"fulfillment_evidence_ref": f"evidence://filings/{code.lower()}/receipt"})
    return o


def ensure_links(spec, o, controls):
    refs = [r for r in spec[13] if r in controls]
    skipped = [r for r in spec[13] if r not in controls]
    for r in skipped:
        notes.append(f"{spec[0]}: control {r} is not in policy-svc; not linked")
    if not refs or o["obligation_status"] == "CLOSED":
        return
    s, _, live = call("GET", OBLIGATIONS + f"/v1/obligations/{o['obligation_id']}/controls?live=true", headers(ADMIN))
    have = {l["control_ref"] for l in live} if s == 200 else set()
    for ref in refs:
        if ref in have:
            continue
        s, _, l = call("POST", OBLIGATIONS + f"/v1/obligations/{o['obligation_id']}/controls", headers(ADMIN, write=True), {"control_ref": ref})
        if s in (200, 201):
            created["links"] += 1 if s == 201 else 0
        else:
            notes.append(f"{spec[0]}: link {ref} refused HTTP {s} {brief(l)}")


def pending_reviews():
    s, _, r = call("GET", WORKFLOW + "/v1/workflows?workflow_type=OBLIGATION_REVIEW&limit=200", headers(ADMIN))
    rows = r if isinstance(r, list) else (r or {}).get("records") or []
    return {w.get("subject_id") for w in rows if w.get("workflow_status") in ("PENDING", "ESCALATED", "IN_PROGRESS")}


def ensure_review(o, open_subjects):
    if o["obligation_id"] in open_subjects:
        return
    body = {"tenant_id": TENANT, "legal_entity_id": ENTITY, "workflow_type": "OBLIGATION_REVIEW", "subject_type": "obligation", "subject_id": o["obligation_id"],
            "stages": [{"stage_type": "SINGLE", "approver_principal_id": LEGAL}]}
    s, _, w = call("POST", WORKFLOW + "/v1/workflows", headers(ADMIN, write=True), body)
    if s in (200, 201):
        created["reviews"] += 1 if s == 201 else 0
    else:
        notes.append(f"{o['obligation_code']}: review request refused HTTP {s} {brief(w)}")


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--dry-run", action="store_true")
    args = ap.parse_args()

    sign_in(ADMIN)
    sign_in(LEGAL)
    jur = ensure_jurisdictions(args.dry_run)
    print("jurisdictions:", {c: (j or "missing") for c, j in jur.items()})

    s, _, page = call("GET", POLICY + "/v1/control-test-definitions?page_size=200", headers(ADMIN))
    controls = {c["control_ref"] for c in page.get("items", [])} if s == 200 and isinstance(page, dict) else set()
    if s != 200:
        notes.append(f"policy-svc control list HTTP {s} {brief(page)}: no links made")

    have = existing_obligations()
    print(f"obligations already on the entity: {len(have)}")
    if args.dry_run:
        print("dry run: would create", [s[0] for s in OBLIGATIONS_SPEC if s[0] not in have])
        return

    open_reviews = pending_reviews()
    for spec in OBLIGATIONS_SPEC:
        o = post_obligation(spec, jur, False)
        o = apply_plan(spec, o)
        ensure_links(spec, o, controls)
        if spec[12] == "review":
            ensure_review(o, open_reviews)

    print("created:", created)
    for n in notes:
        print("note:", n)


if __name__ == "__main__":
    main()
