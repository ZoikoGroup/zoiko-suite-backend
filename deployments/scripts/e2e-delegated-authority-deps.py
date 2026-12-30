"""Live e2e of delegated-authority-svc and its dependencies (DA-2, 29 Dec 2026; DA-3/DA-4/F05/F08, 30 Dec 2026).

Needs: postgres redis kafka, mtls-management-svc, identity-context-svc, tenant-entity-registry-svc,
access-control-svc, authorization-svc (:8089, consumes zoiko.delegated-authority.events),
workflow-svc (:8090, the approvals of approval-bound delegations), delegated-authority-svc (:8136,
compose IDENTITY_VERIFY=require since 30 Dec: every call here carries a signed envelope, except the
checks that prove a bare-header call is refused).

Personas (tenant 1111, entity 2222 Zoiko Demo UK):
  admin@         holds DELEGATION_CREATE/VIEW/REVOKE, DELEGATION_ADMINISTER (DA-3) and CONTRACT_* in its own right
  legal.counsel@ the same, including DELEGATION_ADMINISTER: the second administrator and the workflow approver
  cfo@           holds ENTITY_READ on 2222 in its own right and nothing else there (an on-behalf delegator)
  hr.director@   holds no delegation grant and no CONTRACT_* action (the delegate)
  seed.admin@    the checker of the demo authority limit (F05): neither its maker nor its subject

Each run revokes the grants to hr it (or an earlier failed run) left live; history and refusals stay.
Usage: python3 e2e-delegated-authority-deps.py [section ...]   (default: all; `expiry` waits ~60 s)
Exit code = number of failures.
"""
import base64, importlib.util, json, os, sys, time, uuid
from datetime import datetime, timedelta, timezone

spec = importlib.util.spec_from_file_location("seed", os.path.join(os.path.dirname(os.path.abspath(__file__)), "seed-demo-obligations.py"))
seed = importlib.util.module_from_spec(spec)
spec.loader.exec_module(seed)
call, sign_in, brief = seed.call, seed.sign_in, seed.brief
ADMIN, LEGAL, HR, TENANT, ENTITY = seed.ADMIN, seed.LEGAL, seed.HR, seed.TENANT, seed.ENTITY
seed.CREDS[HR] = ("hr.director@zoikosuite.com", "Zoiko@People2026!")
CFO = seed.CFO
seed.CREDS[CFO] = ("cfo@zoikosuite.com", "Zoiko@Finance2026!")
SEED_ADMIN = "5eed0000-0000-4000-8000-00000000a001"
seed.CREDS[SEED_ADMIN] = ("seed.admin@zoiko.local", "Seed@Admin2026!")
PLATFORM = "00000000-0000-0000-0000-00000000f001"  # cfo@ holds DELEGATION_CREATE here, not DELEGATION_ADMINISTER
OTHER_TENANT = "99999999-0000-0000-0000-000000000001"
DA = "http://127.0.0.1:8136"
AUTHZ = "http://127.0.0.1:8089"
WF = "http://127.0.0.1:8090"
RUN = uuid.uuid4().hex[:6]
A_MAIN, A_PROPOSE, A_EXPIRE, A_PAGE = "CONTRACT_APPROVE", "CONTRACT_UPDATE", "CONTRACT_SUBMIT_REVIEW", "CONTRACT_CREATE"
A_ONBEHALF = A_PROPOSE                    # legal -> hr, proposed by admin (DA-3), after the propose section's grant ends
A_CFO = "ENTITY_READ"                     # cfo -> hr, proposed by admin, approved by legal (ADMINISTRATOR_APPROVAL)
A_LIMIT = "CONTRACT_SUBMIT_FOR_APPROVAL"  # admin's own authority limit (F05)
A_BOUND, A_BOUND2 = "CONTRACT_ACTIVATE", "CONTRACT_TERMINATE"  # approval-bound in compose (DA-4)
LIMIT_UPPER = "1000000.00"                # USD: admin@'s demo limit on A_LIMIT
ACTIONS = [A_MAIN, A_PROPOSE, A_EXPIRE, A_PAGE, A_LIMIT, A_BOUND, A_BOUND2, A_CFO]
DELEGATORS = (ADMIN, LEGAL, CFO)

passed = failed = skipped = 0
FAILS = []
S = {}
sys.stdout.reconfigure(encoding="utf-8")


def check(name, ok, detail=""):
    global passed, failed
    if ok:
        passed += 1
        print(f"PASS {name}")
    else:
        failed += 1
        FAILS.append(f"{name} :: {detail}")
        print(f"FAIL {name} :: {detail}")


def skip(name, why):
    global skipped
    skipped += 1
    print(f"SKIP {name} :: {why}")


def H(p, write=False, envelope=True, **extra):
    h = seed.headers(p, write=write)
    if not envelope:
        h.pop("Authorization", None)
    h.update({k.replace("_", "-"): v for k, v in extra.items()})
    return h


def req(method, path, p=ADMIN, body=None, write=None, envelope=True, **extra):
    if write is None:
        write = method != "GET"
    return call(method, DA + path, H(p, write, envelope, **extra), body)


def code(b):
    return b.get("code") if isinstance(b, dict) else None


def expect(name, res, status, want_code=None, cond=None):
    s, hdr, b = res
    ok = s == status and (want_code is None or code(b) == want_code)
    if ok and cond is not None:
        try:
            ok = bool(cond(b, hdr))
        except Exception as e:  # a malformed answer is a failure, not a crash
            ok = False
            b = {"detail": f"condition raised {e!r}: {json.dumps(b)[:200]}"}
    check(name, ok, f"HTTP {s} {code(b) or ''} {brief(b) if s >= 300 or not ok else ''}".strip())
    return res


def iso(dt):
    return dt.astimezone(timezone.utc).isoformat().replace("+00:00", "Z")


def now():
    return datetime.now(timezone.utc)


def body(action, delegate=HR, delegator=ADMIN, hours=48, start=-60, **over):
    b = {"legal_entity_id": ENTITY, "delegator_principal_id": delegator, "delegate_principal_id": delegate,
         "action_type": action, "effective_from": iso(now() + timedelta(seconds=start)),
         "effective_to": iso(now() + timedelta(hours=hours)), "correlation_id": f"e2e-da-{RUN}-{uuid.uuid4().hex[:8]}",
         "reason": f"e2e delegated authority {RUN}"}
    b.update(over)
    return b


def authorize(principal, action, **attributes):
    """Ask authorization-svc whether `principal` may take `action` on the demo entity now."""
    q = {"principal_id": principal, "legal_entity_id": ENTITY, "action_type": action}
    if attributes:
        q["attributes"] = {k: str(v) for k, v in attributes.items()}
    s, _, b = call("POST", AUTHZ + "/v1/authorize", H(ADMIN, write=True), q)
    if s != 200 or not isinstance(b, dict):
        return None, f"HTTP {s} {brief(b)}"
    return b.get("decision_outcome"), b.get("decision_basis", "")


def wait_for(pred, timeout=25, every=1.5):
    end = time.time() + timeout
    last = None
    while time.time() < end:
        last = pred()
        if last[0]:
            return last
        time.sleep(every)
    return last


def etag_v(hdr):
    return (hdr.get("ETag") or "").strip('W/"')


def session_ends(p, label):
    """identity-context-svc ends the delegate's sessions on authority.suspended/revoked/expired; prove it, then sign in again."""
    res = wait_for(lambda: (lambda r: (r[0] == 401 and code(r[2]) == "session_revoked", r))(req("GET", "/v1/delegations/?limit=1", p)), timeout=30)
    check(f"{label} reaches identity-context-svc: the delegate's live session ends (old envelope refused)", res[0], f"HTTP {res[1][0]} {code(res[1][2])}")
    # Several ending events may be in flight (one per grant); sign in again once they have all landed.
    for _ in range(4):
        time.sleep(3)
        sign_in(p)
        if req("GET", "/v1/delegations/?limit=1", p)[0] == 200:
            return


# ── sections ────────────────────────────────────────────────────────────────


def sec_ready():
    s, _, b = call("GET", DA + "/readyz")
    check("readyz READY with database and authorization-svc", s == 200 and b.get("status") == "READY", f"HTTP {s} {b}")
    for p in (ADMIN, LEGAL, HR, CFO, SEED_ADMIN):
        sign_in(p)
    check("admin@, legal.counsel@, hr.director@, cfo@ and seed.admin@ hold identity envelopes",
          all(p in seed.JWT for p in (ADMIN, LEGAL, HR, CFO, SEED_ADMIN)))


def sec_cleanup():
    s, _, rows = req("GET", "/v1/delegations/?delegate_principal_id=" + HR + "&legal_entity_id=" + ENTITY + "&limit=500")
    live = [g for g in (rows if isinstance(rows, list) else []) if g["delegator_principal_id"] in DELEGATORS
            and g["action_type"] in ACTIONS and g["status"] in ("PROPOSED", "ACTIVE", "SUSPENDED")]
    for g in live:
        req("POST", f"/v1/delegations/{g['delegation_id']}/revoke?expected_version={g['version']}", body={"reason": "e2e cleanup of an earlier run"})
    check(f"setup: earlier runs' live grants to hr revoked ({len(live)})", s == 200, f"HTTP {s}")
    if live:
        session_ends(HR, "cleanup revocations")
    S["refusals_before"] = len(req("GET", "/v1/delegations/refusals?legal_entity_id=" + ENTITY + "&limit=500")[2] or [])
    time.sleep(6)  # authorization-svc decision cache
    out, basis = authorize(HR, A_MAIN)
    check(f"baseline: authorization-svc denies hr {A_MAIN} before any delegation", out == "DENIED", f"{out} {basis}")


def sec_create():
    b = body(A_MAIN)
    key = str(uuid.uuid4())
    s, hdr, g = expect("create own-authority grant admin -> hr: 201 ACTIVE, approved DELEGATOR_SELF",
                       req("POST", "/v1/delegations/", body=b, Idempotency_Key=key), 201,
                       cond=lambda g, h: g["status"] == "ACTIVE" and g["approval_method"] == "DELEGATOR_SELF" and g["version"] == 1
                       and g["approved_by_principal_id"] == ADMIN and g["created_by_principal_id"] == ADMIN)
    if s != 201:
        sys.exit("cannot continue without the main grant")
    S["g"] = g
    check("create answers ETag of version 1", etag_v(hdr) in ("1", "v1"), hdr.get("ETag"))
    expect("same Idempotency-Key and body replays the answer", req("POST", "/v1/delegations/", body=b, Idempotency_Key=key), 201,
           cond=lambda r, h: r["delegation_id"] == g["delegation_id"] and h.get("X-Idempotent-Replay") == "true")
    expect("same Idempotency-Key, different body: 409 idempotency_mismatch",
           req("POST", "/v1/delegations/", body={**b, "reason": "something else"}, Idempotency_Key=key), 409, "idempotency_mismatch")
    expect("same correlation_id, new key: 200 replay of the same grant (not a second one)",
           req("POST", "/v1/delegations/", body=b), 200, cond=lambda r, h: r["delegation_id"] == g["delegation_id"])
    expect("same correlation_id naming another delegate: 409 correlation_reused",
           req("POST", "/v1/delegations/", body={**b, "delegate_principal_id": LEGAL}), 409, "correlation_reused")
    expect("overlapping grant of the same action to the same delegate: 409 overlap_conflict",
           req("POST", "/v1/delegations/", body=body(A_MAIN)), 409, "overlap_conflict")
    expect("delegating to yourself: 400 delegate_is_delegator",
           req("POST", "/v1/delegations/", body=body(A_MAIN, delegate=ADMIN)), 400, "delegate_is_delegator")
    # admin@ holds DELEGATION_ADMINISTER on 2222 since DA-3; cfo@ holds DELEGATION_CREATE on the platform
    # scope only, without DELEGATION_ADMINISTER, so naming someone else there is the mismatch.
    expect("naming another delegator without DELEGATION_ADMINISTER (cfo@ on its scope): 403 delegator_mismatch",
           req("POST", "/v1/delegations/", CFO, body=body(A_CFO, delegator=seed.TAX, legal_entity_id=PLATFORM)), 403, "delegator_mismatch")
    expect("routing someone else's authority to yourself: 403 self_dealing",
           req("POST", "/v1/delegations/", body=body(A_MAIN, delegator=LEGAL, delegate=ADMIN)), 403, "self_dealing")
    expect("a person without DELEGATION_CREATE: 403 forbidden",
           req("POST", "/v1/delegations/", HR, body=body(A_MAIN, delegator=HR, delegate=LEGAL)), 403, "forbidden")
    expect("delegating an action the delegator does not hold: 403 delegator_lacks_authority",
           req("POST", "/v1/delegations/", body=body(f"E2E_NOT_HELD_{RUN.upper()}")), 403, "delegator_lacks_authority")
    expect("end before start: 400 invalid_time_window",
           req("POST", "/v1/delegations/", body=body(A_PAGE, hours=-1)), 400, "invalid_time_window")
    expect("a ceiling with no currency: 400 invalid_limit",
           req("POST", "/v1/delegations/", body=body(A_PAGE, authority_limit_cents=50000)), 400, "invalid_limit")
    expect("missing reason: 400 missing_fields",
           req("POST", "/v1/delegations/", body=body(A_PAGE, reason=" ")), 400, "missing_fields")
    expect("an unknown body field: 400 invalid_json",
           req("POST", "/v1/delegations/", body=body(A_PAGE, efective_to="typo")), 400, "invalid_json")
    expect("no tenant and no principal (bare, unsigned): 401",
           call("POST", DA + "/v1/delegations/", {"Content-Type": "application/json"}, body(A_PAGE)), 401)
    expect("headers naming admin@ but no signed envelope (IDENTITY_VERIFY=require): 401",
           req("POST", "/v1/delegations/", body=body(A_PAGE), envelope=False), 401)
    usd = "USD"
    s, _, g2 = expect("capped grant (500.00 USD, 3 uses) within the delegator's authority: 201",
                      req("POST", "/v1/delegations/", body=body(A_PAGE, authority_limit_cents=50000, authority_limit_currency=usd,
                                                                 authority_limit_quantity=3)), 201,
                      cond=lambda g, h: g["authority_limit_cents"] == 50000 and g["authority_limit_quantity"] == 3)
    S["g2"] = g2 if s == 201 else None


def sec_projection():
    g = S["g"]
    res = wait_for(lambda: (lambda o: (o[0] == "GRANTED", o))(authorize(HR, A_MAIN)), timeout=30)
    out, basis = res[1]
    check(f"authority.delegated reaches authorization-svc: hr may now {A_MAIN}", out == "GRANTED", f"{out} {basis}")
    check("the decision names the delegation as its basis", "delegat" in (basis or ""), basis)
    out2, basis2 = authorize(HR, A_PROPOSE)
    check(f"only the delegated action: hr still may not {A_PROPOSE}", out2 == "DENIED", f"{out2} {basis2}")
    S["projected"] = out == "GRANTED"


def sec_reads():
    g = S["g"]
    gid = g["delegation_id"]
    expect("GET by id as the delegator: 200 with ETag", req("GET", f"/v1/delegations/{gid}"), 200,
           cond=lambda b, h: b["delegation_id"] == gid and etag_v(h) in (str(b["version"]), f"v{b['version']}"))
    expect("GET by id as the delegate (a party): 200", req("GET", f"/v1/delegations/{gid}", HR), 200)
    expect("GET by id as legal.counsel@ (DELEGATION_VIEW on 2222): 200", req("GET", f"/v1/delegations/{gid}", LEGAL), 200)
    expect("GET naming another tenant in bare headers (no envelope): 401, never a read",
           call("GET", DA + f"/v1/delegations/{gid}", {**H(ADMIN, envelope=False), "X-Tenant-Id": OTHER_TENANT}), 401)
    expect("a signed read whose X-Tenant-Id names another tenant: 403 tenant_scope_mismatch, never that tenant's data",
           call("GET", DA + f"/v1/delegations/{gid}", {**H(ADMIN), "X-Tenant-Id": OTHER_TENANT}), 403, "tenant_scope_mismatch")
    expect("GET a malformed id: 404, not 503", req("GET", "/v1/delegations/not-a-uuid"), 404)

    expect("entity register lists the grant", req("GET", f"/v1/delegations/?legal_entity_id={ENTITY}&limit=500"), 200,
           cond=lambda b, h: any(x["delegation_id"] == gid for x in b))
    expect("hr's own (no entity) register lists it without any grant", req("GET", "/v1/delegations/", HR), 200,
           cond=lambda b, h: any(x["delegation_id"] == gid for x in b) and all(HR in (x["delegator_principal_id"], x["delegate_principal_id"]) for x in b))
    expect("hr reading the entity register without DELEGATION_VIEW: 403", req("GET", f"/v1/delegations/?legal_entity_id={ENTITY}", HR), 403)
    expect("naming another principal with no entity: 403", req("GET", f"/v1/delegations/?delegator_principal_id={ADMIN}", HR), 403)
    expect("a misspelled status filter: 400 unknown_status", req("GET", "/v1/delegations/?status=ACTIV"), 400, "unknown_status")
    expect("limit=0: 400 invalid_paging", req("GET", "/v1/delegations/?limit=0"), 400, "invalid_paging")

    s, hdr, first = expect("cursor paging: limit=1 answers X-Next-Cursor and Link rel=next",
                           req("GET", f"/v1/delegations/?legal_entity_id={ENTITY}&limit=1"), 200,
                           cond=lambda b, h: len(b) == 1 and h.get("X-Next-Cursor") and 'rel="next"' in (h.get("Link") or ""))
    if s == 200 and hdr.get("X-Next-Cursor"):
        _, _, second = req("GET", f"/v1/delegations/?legal_entity_id={ENTITY}&limit=1&cursor={hdr['X-Next-Cursor']}")
        check("following the cursor continues without repeating the row",
              isinstance(second, list) and len(second) == 1 and second[0]["delegation_id"] != first[0]["delegation_id"], str(second)[:200])
    forged = base64.urlsafe_b64encode(b"2026-01-01T00:00:00Z|not-a-uuid").decode().rstrip("=")
    expect("a forged cursor: 400 invalid_cursor", req("GET", f"/v1/delegations/?cursor={forged}"), 400, "invalid_cursor")
    expect("cursor with offset: 400 invalid_cursor", req("GET", f"/v1/delegations/?cursor={forged}&offset=1"), 400, "invalid_cursor")

    expect("as_of now: the grant is effective", req("GET", f"/v1/delegations/?legal_entity_id={ENTITY}&as_of={iso(now())}"), 200,
           cond=lambda b, h: any(x["delegation_id"] == gid for x in b))
    expect("as_of an hour ago: it was not yet effective", req("GET", f"/v1/delegations/?legal_entity_id={ENTITY}&as_of={iso(now() - timedelta(hours=1))}"), 200,
           cond=lambda b, h: all(x["delegation_id"] != gid for x in b))
    expect("as_of with status: 400 invalid_filter", req("GET", f"/v1/delegations/?as_of={iso(now())}&status=ACTIVE"), 400, "invalid_filter")
    expect("as_of not RFC 3339: 400 invalid_as_of", req("GET", "/v1/delegations/?as_of=yesterday"), 400, "invalid_as_of")

    expect("the /v1/iam/delegations alias serves the same grant", req("GET", f"/v1/iam/delegations/{gid}"), 200,
           cond=lambda b, h: b["delegation_id"] == gid)
    expect("explain admin -> hr: found, one step naming the grant",
           req("GET", f"/v1/delegations/explain?legal_entity_id={ENTITY}&start_principal_id={ADMIN}&target_principal_id={HR}&action_type={A_MAIN}"), 200,
           cond=lambda b, h: b["found"] and len(b["chain"]) == 1 and b["chain"][0]["delegation_id"] == gid)
    expect("explain legal -> hr: no chain (found false)",
           req("GET", f"/v1/delegations/explain?legal_entity_id={ENTITY}&start_principal_id={LEGAL}&target_principal_id={HR}&action_type={A_MAIN}"), 200,
           cond=lambda b, h: b["found"] is False and b["chain"] == [])
    expect("explain without an action: 400 missing_fields", req("GET", f"/v1/delegations/explain?legal_entity_id={ENTITY}"), 400, "missing_fields")
    expect("explain by hr (no DELEGATION_VIEW): 403",
           req("GET", f"/v1/delegations/explain?legal_entity_id={ENTITY}&start_principal_id={ADMIN}&target_principal_id={HR}&action_type={A_MAIN}", HR), 403)


def sec_lifecycle():
    g = S["g"]
    gid, v = g["delegation_id"], g["version"]
    expect("suspend with no version: 428 version_required", req("POST", f"/v1/delegations/{gid}/suspend", body={"reason": "x"}), 428, "version_required")
    expect("suspend with a stale version: 412 stale_version", req("POST", f"/v1/delegations/{gid}/suspend?expected_version={v + 5}", body={"reason": "x"}), 412, "stale_version")
    expect("suspend with no reason: 400 reason_required", req("POST", f"/v1/delegations/{gid}/suspend?expected_version={v}", body={}), 400, "reason_required")
    expect("the delegate cannot suspend (no DELEGATION_REVOKE): 403", req("POST", f"/v1/delegations/{gid}/suspend?expected_version={v}", HR, body={"reason": "x"}), 403)
    s, _, g = expect("the delegator suspends with If-Match: 200 SUSPENDED v2",
                     req("POST", f"/v1/delegations/{gid}/suspend", body={"reason": "e2e audit hold"}, If_Match=f'"v{v}"'), 200,
                     cond=lambda b, h: b["status"] == "SUSPENDED" and b["version"] == v + 1 and b["suspension_reason"] == "e2e audit hold")
    if S.get("projected"):
        res = wait_for(lambda: (lambda o: (o[0] == "DENIED", o))(authorize(HR, A_MAIN)), timeout=30)
        check("authority.suspended reaches authorization-svc: hr refused again", res[1][0] == "DENIED", str(res[1]))
    session_ends(HR, "authority.suspended")
    v = g["version"]
    expect("the delegate cannot resume their own grant: 403 self_dealing", req("POST", f"/v1/delegations/{gid}/resume?expected_version={v}", HR), 403, "self_dealing")
    expect("extend a SUSPENDED grant: 409 cannot_extend",
           req("POST", f"/v1/delegations/{gid}/extend?expected_version={v}", body={"new_effective_to": iso(now() + timedelta(days=5)), "correlation_id": "x" + RUN, "reason": "x"}), 409, "cannot_extend")
    s, _, g = expect("the delegator resumes: 200 ACTIVE", req("POST", f"/v1/delegations/{gid}/resume?expected_version={v}"), 200,
                     cond=lambda b, h: b["status"] == "ACTIVE")
    v = g["version"]
    if S.get("projected"):
        res = wait_for(lambda: (lambda o: (o[0] == "GRANTED", o))(authorize(HR, A_MAIN)), timeout=30)
        check("authority.resumed reaches authorization-svc: hr may act again", res[1][0] == "GRANTED", str(res[1]))
    old_to = g["effective_to"]
    expect("extend to an earlier end: 400 invalid_time_window",
           req("POST", f"/v1/delegations/{gid}/extend?expected_version={v}", body={"new_effective_to": iso(now() + timedelta(hours=1)), "correlation_id": "e" + RUN, "reason": "x"}), 400, "invalid_time_window")
    new_to = now() + timedelta(days=5)
    s, _, g = expect("the delegator extends by three days: 200, same id, later end",
                     req("POST", f"/v1/delegations/{gid}/extend?expected_version={v}", body={"new_effective_to": iso(new_to), "correlation_id": "ext-" + RUN, "reason": "cover extended"}), 200,
                     cond=lambda b, h: b["delegation_id"] == gid and b["effective_to"] > old_to)
    v = g["version"]
    if S.get("g2"):
        g2 = S["g2"]
        expect("the capped grant is revoked too", req("POST", f"/v1/delegations/{g2['delegation_id']}/revoke?expected_version={g2['version']}", body={"reason": "e2e cleanup"}), 200)
    expect("the delegate cannot revoke (no DELEGATION_REVOKE): 403", req("POST", f"/v1/delegations/{gid}/revoke?expected_version={v}", HR, body={"reason": "x"}), 403)
    s, _, g = expect("the delegator revokes: 200 REVOKED with the reason kept",
                     req("POST", f"/v1/delegations/{gid}/revoke?expected_version={v}", body={"reason": "e2e back early"}), 200,
                     cond=lambda b, h: b["status"] == "REVOKED" and b["revocation_reason"] == "e2e back early" and b["revoked_by_principal_id"] == ADMIN)
    S["g"] = g
    expect("a revoked grant cannot be resumed: 409 invalid_transition", req("POST", f"/v1/delegations/{gid}/resume?expected_version={g['version']}"), 409, "invalid_transition")
    expect("nor revoked twice: 409 invalid_transition", req("POST", f"/v1/delegations/{gid}/revoke?expected_version={g['version']}", body={"reason": "again"}), 409, "invalid_transition")
    if S.get("projected"):
        res = wait_for(lambda: (lambda o: (o[0] == "DENIED", o))(authorize(HR, A_MAIN)), timeout=30)
        check("authority.revoked reaches authorization-svc: hr refused for good", res[1][0] == "DENIED", str(res[1]))
    session_ends(HR, "authority.revoked")


def sec_propose():
    s, _, p = expect("the delegator proposes (propose=true): 201 PROPOSED, no approval yet",
                     req("POST", "/v1/delegations/", body=body(A_PROPOSE, propose=True)), 201,
                     cond=lambda b, h: b["status"] == "PROPOSED" and not b.get("approval_method"))
    if s != 201:
        return
    pid, v = p["delegation_id"], p["version"]
    time.sleep(6)
    out, basis = authorize(HR, A_PROPOSE)
    check("a PROPOSED grant confers nothing: hr still refused", out == "DENIED", f"{out} {basis}")
    expect("the delegate cannot approve their own proposal: 403 approval_not_segregated",
           req("POST", f"/v1/delegations/{pid}/activate?expected_version={v}", HR), 403, "approval_not_segregated")
    expect("cfo@ (not the delegator, no DELEGATION_ADMINISTER on the entity) cannot approve: 403",
           req("POST", f"/v1/delegations/{pid}/activate?expected_version={v}", CFO), 403)
    s, _, p = expect("the delegator approves: 200 ACTIVE, DELEGATOR_APPROVAL",
                     req("POST", f"/v1/delegations/{pid}/activate?expected_version={v}", body={"reason": "approved"}), 200,
                     cond=lambda b, h: b["status"] == "ACTIVE" and b["approval_method"] == "DELEGATOR_APPROVAL")
    expect("activating twice: 409 invalid_transition", req("POST", f"/v1/delegations/{pid}/activate?expected_version={p['version']}"), 409, "invalid_transition")
    S["p"] = p


def sec_evidence():
    g = S["g"]
    gid = g["delegation_id"]
    s, hdr, hist = expect("GET /{id}/history: every transition, oldest first",
                          req("GET", f"/v1/delegations/{gid}/history"), 200,
                          cond=lambda b, h: [e["transition"] for e in b] == ["ACTIVATED", "SUSPENDED", "RESUMED", "EXTENDED", "REVOKED"]
                          and [e["version"] for e in b] == [1, 2, 3, 4, 5])
    if s == 200 and len(hist) == 5:
        check("history keeps who and why (suspension reason, revoke reason, actors)",
              hist[1]["reason"] == "e2e audit hold" and hist[4]["reason"] == "e2e back early" and all(e["actor_principal_id"] == ADMIN for e in hist), str(hist)[:300])
        check("the EXTENDED row carries the new window", hist[3]["effective_to"] > hist[2]["effective_to"], f"{hist[2]['effective_to']} -> {hist[3]['effective_to']}")
    expect("history as the delegate (party): 200", req("GET", f"/v1/delegations/{gid}/history", HR), 200, cond=lambda b, h: len(b) == 5)
    expect("history as an entity viewer (legal.counsel@): 200", req("GET", f"/v1/delegations/{gid}/history", LEGAL), 200, cond=lambda b, h: len(b) == 5)
    expect("history naming another tenant in bare headers (no envelope): 401",
           call("GET", DA + f"/v1/delegations/{gid}/history", {**H(ADMIN, envelope=False), "X-Tenant-Id": OTHER_TENANT}), 401)
    expect("history of an unknown id: 404", req("GET", f"/v1/delegations/{uuid.uuid4()}/history"), 404)
    expect("history via the IAM alias", req("GET", f"/v1/iam/delegations/{gid}/history"), 200, cond=lambda b, h: len(b) == 5)

    s, hdr, log = expect("event log of entity 2222 (DELEGATION_VIEW), newest first, holds this run's revoke",
                         req("GET", f"/v1/delegations/history?legal_entity_id={ENTITY}&limit=50"), 200,
                         cond=lambda b, h: any(e["delegation_id"] == gid and e["transition"] == "REVOKED" for e in b)
                         and all(b[i]["history_id"] > b[i + 1]["history_id"] for i in range(len(b) - 1)))
    expect("event log narrowed to SUSPENDED", req("GET", f"/v1/delegations/history?legal_entity_id={ENTITY}&transition=SUSPENDED&limit=50"), 200,
           cond=lambda b, h: b and all(e["transition"] == "SUSPENDED" for e in b))
    expect("hr's own event log (no entity) holds only grants hr is party to", req("GET", "/v1/delegations/history?limit=200", HR), 200,
           cond=lambda b, h: b and all(HR in (e["delegator_principal_id"], e["delegate_principal_id"]) for e in b))
    expect("hr reading the entity event log: 403", req("GET", f"/v1/delegations/history?legal_entity_id={ENTITY}", HR), 403)
    expect("event log, unknown transition: 400 unknown_transition", req("GET", "/v1/delegations/history?transition=DELETED"), 400, "unknown_transition")
    expect("event log refuses offset: 400 invalid_paging", req("GET", "/v1/delegations/history?offset=5"), 400, "invalid_paging")
    s, hdr, p1 = req("GET", f"/v1/delegations/history?legal_entity_id={ENTITY}&limit=2")
    if s == 200 and hdr.get("X-Next-Cursor"):
        _, _, p2 = req("GET", f"/v1/delegations/history?legal_entity_id={ENTITY}&limit=2&cursor={hdr['X-Next-Cursor']}")
        check("event log cursor continues below the first page", isinstance(p2, list) and p2 and p2[0]["history_id"] < p1[-1]["history_id"], str(p2)[:200])
    else:
        check("event log pages by cursor", False, f"HTTP {s} no X-Next-Cursor")

    s, _, refs = expect("refusals of entity 2222 hold this run's attempts",
                        req("GET", f"/v1/delegations/refusals?legal_entity_id={ENTITY}&limit=500"), 200,
                        # delegator_mismatch is refused on the platform scope (cfo@), not on 2222, since DA-3.
                        cond=lambda b, h: {"overlap_conflict", "delegate_is_delegator", "self_dealing",
                                           "delegator_lacks_authority", "invalid_window", "invalid_limit", "approval_not_segregated"}
                        <= {r["refusal_reason"] for r in b if r["correlation_id"].startswith(f"e2e-da-{RUN}") or r["refused_at"] >= S.get("t0", "")})
    if s == 200:
        check("every refusal names caller, delegator, delegate, action and time",
              all(r["caller_principal_id"] and r["delegator_principal_id"] and r["action_type"] and r["refused_at"] for r in refs), "")
    expect("refusals narrowed to self_dealing", req("GET", f"/v1/delegations/refusals?legal_entity_id={ENTITY}&refusal_reason=self_dealing"), 200,
           cond=lambda b, h: b and all(r["refusal_reason"] == "self_dealing" for r in b))
    expect("hr's own refusals hold hr's refused attempt (no_create_grant)", req("GET", "/v1/delegations/refusals", HR), 200,
           cond=lambda b, h: any(r["refusal_reason"] == "no_create_grant" and r["caller_principal_id"] == HR for r in b)
           and all(HR in (r["caller_principal_id"], r["delegator_principal_id"]) for r in b))
    expect("legal.counsel@'s own scope shows the attempt that named them as delegator", req("GET", "/v1/delegations/refusals", LEGAL), 200,
           cond=lambda b, h: any(r["refusal_reason"] in ("delegator_mismatch", "self_dealing") and r["delegator_principal_id"] == LEGAL for r in b))
    expect("hr naming another caller without an entity: 403", req("GET", f"/v1/delegations/refusals?caller_principal_id={ADMIN}", HR), 403)
    expect("refusals, unknown reason: 400 unknown_reason", req("GET", "/v1/delegations/refusals?refusal_reason=bribery"), 400, "unknown_reason")
    expect("hr reading the entity refusals: 403", req("GET", f"/v1/delegations/refusals?legal_entity_id={ENTITY}", HR), 403)

    s, _, reg = req("GET", f"/v1/delegations/?legal_entity_id={ENTITY}&limit=500")
    s2, _, sm = expect("summary of entity 2222", req("GET", f"/v1/delegations/summary?legal_entity_id={ENTITY}"), 200,
                       cond=lambda b, h: b["scope"] == "entity" and b["expiring_within_days"] == 7)
    if s == 200 and s2 == 200 and isinstance(reg, list) and len(reg) < 500:
        by = {}
        for x in reg:
            by[x["status"]] = by.get(x["status"], 0) + 1
        check("summary totals equal the register rows (total and every status)",
              sm["total"] == len(reg) and all(sm["by_status"].get(k, 0) == n for k, n in by.items()), f"summary {sm['total']} {sm['by_status']} vs list {len(reg)} {by}")
        live_main = sum(1 for x in reg if x["status"] == "ACTIVE" and x["action_type"] == A_PROPOSE)
        check("summary by_action counts the approved proposal",
              any(a["action_type"] == A_PROPOSE and a["live"] >= 1 for a in sm["by_action"]) or live_main == 0, str(sm["by_action"])[:200])
        check("summary counts this run's refusals in refusals_30d", sm["refusals_30d"] >= 8, str(sm["refusals_30d"]))
    expect("hr's own summary (no grant needed)", req("GET", "/v1/delegations/summary", HR), 200,
           cond=lambda b, h: b["scope"] == "self" and b["total"] >= 2)
    expect("hr's entity summary without DELEGATION_VIEW: 403", req("GET", f"/v1/delegations/summary?legal_entity_id={ENTITY}", HR), 403)
    expect("summary horizon out of range: 400 invalid_horizon", req("GET", "/v1/delegations/summary?expiring_within_days=365"), 400, "invalid_horizon")
    expect("summary horizon 30 days", req("GET", f"/v1/delegations/summary?legal_entity_id={ENTITY}&expiring_within_days=30"), 200,
           cond=lambda b, h: b["expiring_within_days"] == 30)
    if S.get("p"):
        p = S["p"]
        expect("the approved proposal is revoked (cleanup)", req("POST", f"/v1/delegations/{p['delegation_id']}/revoke?expected_version={p['version']}", body={"reason": "e2e cleanup"}), 200)
        session_ends(HR, "the proposal's revocation")


def sec_expiry():
    end = now() + timedelta(seconds=25)
    s, _, g = expect("a grant ending in 25 s: 201 ACTIVE", req("POST", "/v1/delegations/", body=body(A_EXPIRE, hours=0, start=-5, effective_to=iso(end))), 201)
    if s != 201:
        return
    gid = g["delegation_id"]
    if S.get("projected"):
        res = wait_for(lambda: (lambda o: (o[0] == "GRANTED", o))(authorize(HR, A_EXPIRE)), timeout=20)
        check(f"hr may {A_EXPIRE} while it lasts", res[1][0] == "GRANTED", str(res[1]))
    print("  … waiting for the expiry sweeper (30 s interval)")
    res = wait_for(lambda: (lambda r: (r[0] == 200 and r[2]["status"] == "EXPIRED", r))(
        call("GET", DA + f"/v1/delegations/{gid}", H(ADMIN))), timeout=90, every=5)
    # The sweep also runs on read paths, so the history row's actor (system:expiry) is what proves the
    # background sweeper did it.
    st, _, cur = res[1]
    check("the grant is EXPIRED after its window", st == 200 and cur["status"] == "EXPIRED", f"HTTP {st} {cur.get('status')}")
    if st == 200 and cur.get("expired_at"):
        check("expired_at is when the authority ended (effective_to), not when it was noticed",
              cur["expired_at"][:19] == cur["effective_to"][:19], f"{cur['expired_at']} vs {cur['effective_to']}")
    _, _, hist = req("GET", f"/v1/delegations/{gid}/history")
    check("history records EXPIRED by system:expiry", isinstance(hist, list) and hist and hist[-1]["transition"] == "EXPIRED"
          and hist[-1]["actor_principal_id"] == "system:expiry", str(hist)[-200:])
    if S.get("projected"):
        res = wait_for(lambda: (lambda o: (o[0] == "DENIED", o))(authorize(HR, A_EXPIRE)), timeout=30)
        check("authority.expired reaches authorization-svc: hr refused", res[1][0] == "DENIED", str(res[1]))
    session_ends(HR, "authority.expired")
    expect("an expired grant cannot be extended: 409", req("POST", f"/v1/delegations/{gid}/extend?expected_version={cur['version']}",
                                                            body={"new_effective_to": iso(now() + timedelta(days=1)), "correlation_id": "x2" + RUN, "reason": "x"}), 409)

def sec_identity():
    """F08 / X5: compose runs IDENTITY_VERIFY=require; a bare-header call is refused on every route."""
    expect("bare-header list naming admin@ (no envelope): 401", req("GET", "/v1/delegations/?limit=1", envelope=False), 401)
    expect("bare-header summary (no envelope): 401", req("GET", "/v1/delegations/summary?legal_entity_id=" + ENTITY, envelope=False), 401)
    expect("bare-header approval policy (no envelope): 401", req("GET", "/v1/delegations/approval-policy", envelope=False), 401)
    expect("a forged envelope (signature broken): 401",
           call("GET", DA + "/v1/delegations/?limit=1", {**H(ADMIN, envelope=False), "Authorization": "Bearer " + seed.JWT[ADMIN][:-6] + "AAAAAA"}), 401)
    expect("the same read with admin@'s signed envelope: 200", req("GET", "/v1/delegations/?limit=1"), 200)
    expect("admin@'s envelope with an X-Principal-Id naming hr@: 403 identity_mismatch (a header cannot borrow an envelope)",
           req("GET", "/v1/delegations/?limit=1", X_Principal_Id=HR), 403, "identity_mismatch")


def wf_decide(wid, action, p=LEGAL):
    """`p` decides workflow `wid` in workflow-svc (If-Match from its current ETag)."""
    _, h, _ = call("GET", WF + f"/v1/workflows/{wid}", H(p))
    extra = {"If-Match": h.get("ETag")} if hasattr(h, "get") and h.get("ETag") else {}
    s, _, b = call("POST", WF + f"/v1/workflows/{wid}/actions", {**H(p, write=True), **extra},
                   {"action": action, "rationale": f"e2e delegation approval ({action.lower()})"})
    return s, b


def request_approval(g, approver, p=ADMIN, reason="needs a second approver"):
    return req("POST", f"/v1/delegations/{g['delegation_id']}/request-approval?expected_version={g['version']}", p,
               body={"approver_principal_id": approver, "reason": reason})


def activate(g, p=ADMIN):
    return req("POST", f"/v1/delegations/{g['delegation_id']}/activate?expected_version={g['version']}", p, body={"reason": "approval recorded"})


def revoke(g, p=ADMIN, reason="e2e cleanup"):
    return req("POST", f"/v1/delegations/{g['delegation_id']}/revoke?expected_version={g['version']}", p, body={"reason": reason})


def sec_onbehalf():
    """DA-3: an administrator proposes a delegation for someone else; it confers nothing until approved."""
    s, _, p = expect("admin@ (DELEGATION_ADMINISTER) proposes legal.counsel@ -> hr: 201 PROPOSED, made by admin@, no approval",
                     req("POST", "/v1/delegations/", body=body(A_ONBEHALF, delegator=LEGAL)), 201,
                     cond=lambda b, h: b["status"] == "PROPOSED" and b["created_by_principal_id"] == ADMIN
                     and b["delegator_principal_id"] == LEGAL and not b.get("approval_method"))
    if s != 201:
        return
    time.sleep(6)
    out, basis = authorize(HR, A_ONBEHALF)
    check("the on-behalf proposal confers nothing: hr still refused", out == "DENIED", f"{out} {basis}")
    expect("its maker (admin@) cannot approve it: 403 approval_not_segregated", activate(p, ADMIN), 403, "approval_not_segregated")
    expect("its delegate cannot approve it: 403 approval_not_segregated", activate(p, HR), 403, "approval_not_segregated")
    expect("cfo@ (no DELEGATION_ADMINISTER on the entity) cannot approve it: 403", activate(p, CFO), 403)
    s, _, p = expect("its delegator (legal.counsel@) approves: 200 ACTIVE, DELEGATOR_APPROVAL by legal.counsel@",
                     activate(p, LEGAL), 200,
                     cond=lambda b, h: b["status"] == "ACTIVE" and b["approval_method"] == "DELEGATOR_APPROVAL"
                     and b["approved_by_principal_id"] == LEGAL)
    if s == 200:
        res = wait_for(lambda: (lambda o: (o[0] == "GRANTED", o))(authorize(HR, A_ONBEHALF)), timeout=30)
        check(f"authority.delegated: hr may now {A_ONBEHALF}, on legal.counsel@'s authority", res[1][0] == "GRANTED"
              and "delegat" in (res[1][1] or ""), str(res[1]))
        expect("its maker cannot extend it alone: 403 approval_not_segregated",
               req("POST", f"/v1/delegations/{p['delegation_id']}/extend?expected_version={p['version']}",
                   body={"new_effective_to": iso(now() + timedelta(days=4)), "correlation_id": "ob-" + RUN, "reason": "longer"}),
               403, "approval_not_segregated")

    s, _, c = expect("admin@ proposes cfo@ -> hr (ENTITY_READ, cfo@'s own right): 201 PROPOSED",
                     req("POST", "/v1/delegations/", body=body(A_CFO, delegator=CFO)), 201,
                     cond=lambda b, h: b["status"] == "PROPOSED" and b["created_by_principal_id"] == ADMIN)
    if s == 201:
        expect("its delegator is not the only approver: legal.counsel@, a second administrator (not maker, delegate or delegator), "
               "approves: 200 ADMINISTRATOR_APPROVAL", activate(c, LEGAL), 200,
               cond=lambda b, h: b["status"] == "ACTIVE" and b["approval_method"] == "ADMINISTRATOR_APPROVAL"
               and b["approved_by_principal_id"] == LEGAL)
        c = req("GET", f"/v1/delegations/{c['delegation_id']}")[2]
    _, _, sm = req("GET", "/v1/delegations/summary?legal_entity_id=" + ENTITY)
    check("summary counts the two live on-behalf grants", isinstance(sm, dict) and sm.get("on_behalf_live", 0) >= 2, str(sm)[:160])
    for g in (p, c):
        if isinstance(g, dict) and g.get("status") == "ACTIVE":
            expect(f"the on-behalf grant from {g['delegator_principal_id'][:8]} is revoked (cleanup)", revoke(g), 200)
    session_ends(HR, "the on-behalf revocations")


def ensure_limit():
    """admin@'s demo authority limit on A_LIMIT: 1,000,000.00 USD on 2222, made by legal.counsel@ and approved by seed.admin@."""
    s, _, b = call("GET", AUTHZ + f"/v1/admin/authority-limits?principal_id={ADMIN}&authority_type={A_LIMIT}", H(LEGAL))
    rows = b.get("authority_limits", []) if isinstance(b, dict) else (b if isinstance(b, list) else [])
    live = [x for x in rows if x.get("status") == "ACTIVE" and (x.get("currency") or "").upper() == "USD"]
    if live:
        return live[0], "already in force"
    s, _, made = call("POST", AUTHZ + "/v1/admin/authority-limits", H(LEGAL, write=True), {
        "principal_id": ADMIN, "authority_type": A_LIMIT, "legal_entity_id": ENTITY, "limit_kind": "MONETARY",
        "currency": "USD", "lower_limit": "0", "upper_limit": LIMIT_UPPER,
        "reason_code": "DEMO_AUTHORITY_LIMIT", "purpose": "D1-8.F05: a delegator's own limit bounds what they delegate"})
    if s not in (200, 201, 202) or not isinstance(made, dict):
        return None, f"create HTTP {s} {brief(made)}"
    lid = made.get("authority_limit_id")
    s, _, dec = call("POST", AUTHZ + f"/v1/admin/authority-limits/{lid}/approve", H(SEED_ADMIN, write=True), {
        "reason_code": "DEMO_AUTHORITY_LIMIT", "purpose": "independent approval of the demo limit", "expected_version": made.get("version", 1)})
    if s != 200 or dec.get("status") != "ACTIVE":
        return None, f"approve HTTP {s} {brief(dec)}"
    return dec, "created and approved now"


def sec_limit():
    """F05: the delegator's own authority limit bounds the ceiling they delegate, and authorization-svc holds the delegate to it."""
    lim, why = ensure_limit()
    if not check(f"fixture: admin@ holds an ACTIVE {LIMIT_UPPER} USD authority limit on {A_LIMIT} ({why})", lim, why):
        return
    over = 200_000_000  # 2,000,000.00 USD in cents
    expect(f"a ceiling of 2,000,000.00 USD, above admin@'s own limit: 403 delegator_exceeds_limit",
           req("POST", "/v1/delegations/", body=body(A_LIMIT, authority_limit_cents=over, authority_limit_currency="USD")), 403, "delegator_exceeds_limit")
    _, _, rows = req("GET", "/v1/delegations/refusals?legal_entity_id=" + ENTITY + "&reason=delegator_exceeds_limit&limit=5")
    check("the refusal is evidence: Refused attempts lists it", isinstance(rows, list) and any(r["action_type"] == A_LIMIT for r in rows), str(rows)[:200])
    s, _, g = expect("a ceiling of 500,000.00 USD, within admin@'s limit: 201 ACTIVE",
                     req("POST", "/v1/delegations/", body=body(A_LIMIT, authority_limit_cents=50_000_000, authority_limit_currency="USD")), 201,
                     cond=lambda b, h: b["status"] == "ACTIVE" and b["authority_limit_cents"] == 50_000_000)
    if s != 201:
        return
    res = wait_for(lambda: (lambda o: (o[0] == "GRANTED", o))(authorize(HR, A_LIMIT, amount="400000.00", currency="USD")), timeout=30)
    check("hr may act for 400,000.00 USD through the delegation", res[1][0] == "GRANTED", str(res[1]))
    out, basis = authorize(HR, A_LIMIT, amount="700000.00", currency="USD")
    check("hr may not act for 700,000.00 USD: above the delegated ceiling", out == "DENIED", f"{out} {basis}")
    out, basis = authorize(HR, A_LIMIT, amount="1500000.00", currency="USD")
    check("nor for 1,500,000.00 USD: above the delegator's own limit too", out == "DENIED", f"{out} {basis}")
    expect("the capped grant is revoked (cleanup)", revoke(g), 200)
    session_ends(HR, "the capped grant's revocation")


def sec_workflow():
    """DA-4: an approval-bound action type is ACTIVE only through an APPROVED workflow-svc approval."""
    s, _, pol = expect("approval policy names the bound action types and workflow-svc", req("GET", "/v1/delegations/approval-policy"), 200,
                       cond=lambda b, h: A_BOUND in b["approval_bound_actions"] and b["workflow_available"] and b["workflow_type"] == "DELEGATION_APPROVAL")
    s, _, g = expect(f"the delegator grants {A_BOUND} (approval-bound): 201 PROPOSED, workflow_bound, not ACTIVE on their word",
                     req("POST", "/v1/delegations/", body=body(A_BOUND)), 201,
                     cond=lambda b, h: b["status"] == "PROPOSED" and b["workflow_bound"] is True and not b.get("approval_method"))
    if s != 201:
        return
    expect("the delegator activating it without an approval: 403 workflow_approval_required", activate(g), 403, "workflow_approval_required")
    expect("legal.counsel@ (an administrator) cannot stand in for the workflow: 403 workflow_approval_required", activate(g, LEGAL), 403, "workflow_approval_required")
    expect("the approver may not be the delegate: 400 approver_not_independent", request_approval(g, HR), 400, "approver_not_independent")
    expect(f"the approver must hold {A_BOUND} in their own right (cfo@ does not): 422 approver_lacks_authority",
           request_approval(g, CFO), 422, "approver_lacks_authority")
    expect("the delegate cannot ask for the approval: 403 approval_not_segregated", request_approval(g, LEGAL, p=HR), 403, "approval_not_segregated")
    s, _, g = expect("admin@ asks legal.counsel@ to approve: 200, still PROPOSED, workflow recorded",
                     request_approval(g, LEGAL), 200,
                     cond=lambda b, h: b["status"] == "PROPOSED" and b.get("approval_workflow_id") and b["approval_workflow_approver_id"] == LEGAL)
    if s != 200:
        return
    wid = g["approval_workflow_id"]
    expect("a second request while it is open: 409 approval_already_requested", request_approval(g, LEGAL), 409, "approval_already_requested")
    _, _, hist = req("GET", f"/v1/delegations/{g['delegation_id']}/history")
    check("history records APPROVAL_REQUESTED by admin@", isinstance(hist, list) and [x["transition"] for x in hist] == ["PROPOSED", "APPROVAL_REQUESTED"]
          and hist[-1]["actor_principal_id"] == ADMIN, str(hist)[:200])
    s, _, w = call("GET", WF + f"/v1/workflows/{wid}", H(LEGAL))
    check("workflow-svc holds the approval: PENDING, subject delegation_grant/<id>, for legal.counsel@",
          s == 200 and w.get("workflow_status") == "PENDING" and w.get("subject_type") == "delegation_grant" and w.get("subject_id") == g["delegation_id"],
          f"HTTP {s} {brief(w)}")
    expect("activating while the approval is PENDING: 403 approval_not_valid", activate(g), 403, "approval_not_valid")
    s, b = wf_decide(wid, "APPROVE")
    check("legal.counsel@ approves it in workflow-svc", s in (200, 201), f"HTTP {s} {brief(b)}")
    expect("the delegate cannot record the approval: 403 approval_not_segregated", activate(g, HR), 403, "approval_not_segregated")
    s, _, g = expect("admin@ activates: 200 ACTIVE, WORKFLOW_APPROVAL, approved by the decider (legal.counsel@)", activate(g), 200,
                     cond=lambda b, h: b["status"] == "ACTIVE" and b["approval_method"] == "WORKFLOW_APPROVAL" and b["approved_by_principal_id"] == LEGAL)
    if s == 200:
        res = wait_for(lambda: (lambda o: (o[0] == "GRANTED", o))(authorize(HR, A_BOUND)), timeout=30)
        check(f"authority.delegated: hr may now {A_BOUND}", res[1][0] == "GRANTED", str(res[1]))
        expect("an approval-bound grant is not extended: 409 workflow_approval_required",
               req("POST", f"/v1/delegations/{g['delegation_id']}/extend?expected_version={g['version']}",
                   body={"new_effective_to": iso(now() + timedelta(days=5)), "correlation_id": "wx-" + RUN, "reason": "longer"}), 409, "workflow_approval_required")

    s, _, r2 = expect(f"a second bound grant ({A_BOUND2}): 201 PROPOSED", req("POST", "/v1/delegations/", body=body(A_BOUND2)), 201,
                      cond=lambda b, h: b["status"] == "PROPOSED" and b["workflow_bound"] is True)
    if s == 201:
        _, _, r2 = request_approval(r2, LEGAL)
        s, b = wf_decide(r2["approval_workflow_id"], "REJECT")
        check("legal.counsel@ rejects that one in workflow-svc", s in (200, 201), f"HTTP {s} {brief(b)}")
        expect("activating a REJECTED approval: 403 approval_not_valid", activate(r2), 403, "approval_not_valid")
        old = r2["approval_workflow_id"]
        s, _, r2 = expect("a rejected approval may be replaced: 200 with a new workflow", request_approval(r2, LEGAL, reason="asked again"), 200,
                          cond=lambda b, h: b.get("approval_workflow_id") and b["approval_workflow_id"] != old)
        if isinstance(r2, dict) and r2.get("delegation_id"):
            expect("the unapproved proposal is revoked (cleanup)", revoke(r2), 200)
    _, _, rows = req("GET", "/v1/delegations/refusals?legal_entity_id=" + ENTITY + "&limit=50")
    reasons = {r["refusal_reason"] for r in rows} if isinstance(rows, list) else set()
    check("Refused attempts lists workflow_approval_required and approval_not_valid", {"workflow_approval_required", "approval_not_valid"} <= reasons, str(reasons))
    if isinstance(g, dict) and g.get("status") == "ACTIVE":
        expect("the approved bound grant is revoked (cleanup)", revoke(g), 200)
    session_ends(HR, "the approval-bound revocations")


SECTIONS = [("ready", sec_ready), ("cleanup", sec_cleanup), ("identity", sec_identity), ("create", sec_create),
            ("projection", sec_projection), ("reads", sec_reads), ("lifecycle", sec_lifecycle), ("propose", sec_propose),
            ("evidence", sec_evidence), ("onbehalf", sec_onbehalf), ("limit", sec_limit), ("workflow", sec_workflow),
            ("expiry", sec_expiry)]

if __name__ == "__main__":
    want = set(sys.argv[1:])
    S["t0"] = iso(now())
    for name, fn in SECTIONS:
        if want and name not in want and name not in ("ready",):
            continue
        print(f"\n== {name}")
        fn()
    print(f"\n{passed} passed, {failed} failed, {skipped} skipped (run {RUN})")
    for f in FAILS:
        print("  FAIL", f)
    sys.exit(failed)
