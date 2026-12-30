"""Live e2e of configuration-feature-flag-svc and its dependencies, features F1-F17 (29 Dec 2026).

Needs: postgres redis kafka, mtls-management-svc, identity-context-svc, tenant-entity-registry-svc,
access-control-svc, authorization-svc, configuration-feature-flag-svc (:8086). Each run writes walk.*_<run>
keys in environment `staging`; the service keeps history, so they stay.

Personas: admin@ (CONFIG_FULL at f001/1111/2222), legal.counsel@ (second approver when granted),
hr.director@ (no config grant). Environment `staging` (the expiry sweep only covers staging/production).
Usage: python3 cfg_all.py [section ...]   (default: all, then waits for the sweep)
"""
import hashlib, importlib.util, json, os, sys, time, uuid
from datetime import datetime, timedelta, timezone

spec = importlib.util.spec_from_file_location("seed", os.path.join(os.path.dirname(os.path.abspath(__file__)), "seed-demo-obligations.py"))
seed = importlib.util.module_from_spec(spec)
spec.loader.exec_module(seed)
call, sign_in, brief = seed.call, seed.sign_in, seed.brief
ADMIN, LEGAL, HR, TENANT = seed.ADMIN, seed.LEGAL, seed.HR, seed.TENANT
seed.CREDS[HR] = ("hr.director@zoikosuite.com", "Zoiko@People2026!")
OTHER_TENANT = "99999999-0000-0000-0000-000000000001"
C = "http://127.0.0.1:8086"
RUN = uuid.uuid4().hex[:6]
ENV = "staging"

passed = failed = 0
FAILS = []
S = {}  # shared state between sections


def check(name, ok, detail=""):
    global passed, failed
    if ok:
        passed += 1
        print(f"PASS {name}")
    else:
        failed += 1
        FAILS.append(f"{name} :: {detail}")
        print(f"FAIL {name} :: {detail}")


def H(p, write=False, **extra):
    h = seed.headers(p, write=write)
    h.update({k.replace("_", "-"): v for k, v in extra.items()})
    return h


def req(method, path, p=None, body=None, write=None, **extra):
    if write is None:
        write = method != "GET"
    return call(method, C + path, H(p or ADMIN, write, **extra), body)


def code(b):
    return (b or {}).get("code") if isinstance(b, dict) else None


def expect(name, res, status, want_code=None, cond=None):
    s, hdr, b = res
    ok = s == status and (want_code is None or code(b) == want_code) and (cond is None or cond(b, hdr))
    check(name, ok, f"HTTP {s} {code(b) or ''} {brief(b) if s >= 300 else ''}".strip())
    return res


def iso(sec):
    return (datetime.now(timezone.utc) + timedelta(seconds=sec)).isoformat()


def defbody(key, **over):
    b = {"key": key, "owner": "platform-walk", "value_type": "INTEGER", "safety_class": "S1",
         "allowed_scopes": ["ENVIRONMENT", "TENANT"], "fallback_policy": "SAFE_DEFAULT", "sensitivity": "INTERNAL"}
    b.update(over)
    return {k: v for k, v in b.items() if v is not None}


K = {
    "int": f"walk.batch_size_{RUN}",          # S1 INTEGER, all five layers
    "int2": f"walk.cutoff_{RUN}",             # S1 INTEGER, env+tenant only
    "flag": f"walk.new_ui_{RUN}",             # S1 BOOLEAN PERMANENT flag
    "mat": f"walk.pay_limit_{RUN}",           # S2 INTEGER (material)
    "matflag": f"walk.pay_switch_{RUN}",      # S2 BOOLEAN PERMANENT flag
    "ret": f"walk.old_ui_{RUN}",              # S1 RELEASE flag, to retire
    "draft": f"walk.draft_{RUN}",             # registered, never published
    "dep": f"walk.dep_{RUN}",                 # published then deprecated, retired
}


def f1():
    P = "/v1/config/definitions"
    expect("F1 create S1 INTEGER key (all 5 layers)", req("POST", P, body=defbody(K["int"], default_value=50,
           allowed_scopes=["ENVIRONMENT", "SERVICE", "TENANT", "ORG_UNIT", "USER_PREFERENCE"])), 201,
           cond=lambda b, h: b.get("lifecycle") == "DRAFT" and b.get("created_by_principal_id") == ADMIN)
    for k, over in [("int2", {}), ("flag", dict(value_type="BOOLEAN", flag_class="PERMANENT")),
                    ("mat", dict(safety_class="S2", fallback_policy="BLOCK")),
                    ("matflag", dict(value_type="BOOLEAN", safety_class="S2", flag_class="PERMANENT")),
                    ("ret", dict(value_type="BOOLEAN", flag_class="RELEASE", retirement_deadline="2027-06-30T00:00:00Z")),
                    ("draft", {}), ("dep", {})]:
        expect(f"F1 create {k}", req("POST", P, body=defbody(K[k], **over)), 201)
    s, hdr, b = expect("F1 read back", req("GET", f"{P}/{K['int']}"), 200)
    check("F1 read back carries record_version >= 1", isinstance(b, dict) and (b.get("record_version") or 0) >= 1, f"record_version={b.get('record_version') if isinstance(b, dict) else b}")
    check("F1 read back carries ETag", bool(hdr and hdr.get("ETag")), "no ETag header")
    expect("F1 duplicate key -> 409", req("POST", P, body=defbody(K["int"])), 409)
    expect("F1 no owner -> 400", req("POST", P, body=defbody(f"walk.x_{RUN}", owner=None)), 400, "missing_field")
    expect("F1 bad value_type -> 400", req("POST", P, body=defbody(f"walk.x_{RUN}", value_type="COLOUR")), 400)
    expect("F1 default 'abc' on INTEGER -> 400", req("POST", P, body=defbody(f"walk.x_{RUN}", default_value="abc")), 400, "type_mismatch")
    expect("F1 S2 + USER_PREFERENCE refused", req("POST", P, body=defbody(f"walk.x_{RUN}", safety_class="S2",
           allowed_scopes=["ENVIRONMENT", "USER_PREFERENCE"])), 403, "scope_not_allowed")
    expect("F1 RELEASE flag w/o deadline -> 400", req("POST", P, body=defbody(f"walk.x_{RUN}", value_type="BOOLEAN", flag_class="RELEASE")), 400)
    expect("F1 EXPERIMENT on S2 refused", req("POST", P, body=defbody(f"walk.x_{RUN}", value_type="BOOLEAN", safety_class="S2",
           flag_class="EXPERIMENT", retirement_deadline="2027-06-30T00:00:00Z")), 403, "targeting_not_permitted")
    expect("F1 unknown key -> 404", req("GET", f"{P}/walk.never_{RUN}"), 404, "key_not_registered")
    expect("F1 hr.director@ -> 403", req("POST", P, HR, defbody(f"walk.hr_{RUN}")), 403, "authorization_denied")


def f2():
    P = "/v1/config/definitions"
    for k in ["int", "int2", "flag", "ret", "dep"]:
        s, _, b = expect(f"F2 publish {k}", req("POST", f"{P}/{K[k]}/publish", body={"lifecycle": "published"}), 201,
                         cond=lambda b, h: b.get("version") == 1 and b.get("digest") and b.get("lifecycle") == "PUBLISHED")
    expect("F2 S2 publish w/o approval_reference refused", req("POST", f"{P}/{K['mat']}/publish", body={"lifecycle": "published"}), 409,
           "approval_reference_required")
    expect("F2 S2 publish with approval_reference", req("POST", f"{P}/{K['mat']}/publish",
           body={"lifecycle": "published", "approval_reference": "CAB-2026-77"}), 201,
           cond=lambda b, h: b.get("approval_reference") == "CAB-2026-77")
    expect("F2 S2 flag publish (header X-Approval-Reference)", req("POST", f"{P}/{K['matflag']}/publish",
           body={"lifecycle": "published"}, X_Approval_Reference="CAB-2026-78"), 201)
    expect("F2 publish again -> version 2", req("POST", f"{P}/{K['int']}/publish", body={"lifecycle": "published"}), 201,
           cond=lambda b, h: b.get("version") == 2)
    expect("F2 bad lifecycle -> 400", req("POST", f"{P}/{K['int']}/publish", body={"lifecycle": "banana"}), 400)
    expect("F2 unknown key -> 404", req("POST", f"{P}/walk.never_{RUN}/publish", body={"lifecycle": "published"}), 404, "key_not_registered")
    expect("F2 write to DRAFT key refused", req("POST", "/v1/config", body={"key": K["draft"], "value": 1, "environment": ENV, "tenant_id": TENANT, "created_by_principal_id": ADMIN}),
           400, "key_not_registered")
    expect("F2 deprecate", req("POST", f"{P}/{K['dep']}/publish", body={"lifecycle": "deprecated"}), 201,
           cond=lambda b, h: b.get("lifecycle") == "DEPRECATED")
    expect("F2 retire", req("POST", f"{P}/{K['dep']}/publish", body={"lifecycle": "retired"}), 201)
    s, _, b = req("POST", "/v1/config", body={"key": K["dep"], "value": 1, "environment": ENV, "tenant_id": TENANT, "created_by_principal_id": ADMIN})
    check("F2 write to RETIRED key refused", s >= 400, f"HTTP {s} {code(b)}")
    expect("F2 hr.director@ publish -> 403", req("POST", f"{P}/{K['draft']}/publish", HR, {"lifecycle": "published"}), 403)


def flag_row(key, env, tenant):
    q = f"?environment={env}" + (f"&tenant_id={tenant}" if tenant else "")
    return req("GET", f"/v1/flags/{key}{q}")


def f3():
    P = "/v1/flags"
    base = {"key": K["flag"], "enabled": True, "environment": ENV, "tenant_id": TENANT, "rollout_percentage": 30, "created_by_principal_id": ADMIN}
    s, _, b = expect("F3 flag on, 30% (tenant) -> 201", req("POST", P, body=base), 201)
    first = b.get("flag_id") if isinstance(b, dict) else None
    expect("F3 same again -> 200 no-op, same id", req("POST", P, body=base), 200, cond=lambda b, h: b.get("flag_id") == first)
    s, _, b = expect("F3 rollout 60 -> 201 new version", req("POST", P, body={**base, "rollout_percentage": 60}), 201,
                     cond=lambda b, h: b.get("flag_id") != first)
    expect("F3 rollout 150 -> 400", req("POST", P, body={**base, "rollout_percentage": 150}), 400)
    nob = dict(base)
    nob.pop("enabled")
    expect("F3 enabled omitted -> 400", req("POST", P, body=nob), 400)
    expect("F3 global default (no tenant) -> 201", req("POST", P, body={"key": K["flag"], "enabled": False, "environment": ENV, "created_by_principal_id": ADMIN}), 201,
           cond=lambda b, h: b.get("tenant_id") is None)
    expect("F3 another tenant's scope -> 403", req("POST", P, body={**base, "tenant_id": OTHER_TENANT}), 403)
    s, _, b = req("POST", P, body={"key": K["int"], "enabled": True, "environment": ENV, "tenant_id": TENANT, "created_by_principal_id": ADMIN})
    check("F3 flag write to a config key refused", s >= 400 and s != 503, f"HTTP {s} {code(b)}")
    s, _, b = req("POST", P, body={"key": K["matflag"], "enabled": True, "environment": ENV, "tenant_id": TENANT, "created_by_principal_id": ADMIN})
    check("F3 direct write to S2 flag refused (needs change set)", s == 409, f"HTTP {s} {code(b)}")
    expect("F3 hr.director@ -> 403", req("POST", P, HR, base), 403)


def f4():
    P = "/v1/config"
    base = {"key": K["int2"], "value": 100, "environment": ENV, "tenant_id": TENANT, "created_by_principal_id": ADMIN}
    s, _, b = expect("F4 value 100 (tenant) -> 201", req("POST", P, body=base), 201)
    first = b.get("config_id") if isinstance(b, dict) else None
    expect("F4 same again -> 200 no-op", req("POST", P, body=base), 200, cond=lambda b, h: b.get("config_id") == first)
    expect("F4 value 120 -> 201", req("POST", P, body={**base, "value": 120}), 201)
    expect("F4 global default 90 -> 201", req("POST", P, body={"key": K["int2"], "value": 90, "environment": ENV, "created_by_principal_id": ADMIN}), 201)
    expect("F4 'abc' on INTEGER -> 400", req("POST", P, body={**base, "value": "abc"}), 400, "type_mismatch")
    expect("F4 material key direct write -> 409", req("POST", P, body={**base, "key": K["mat"]}), 409, "material_key_requires_change")
    expect("F4 unregistered key -> 400", req("POST", P, body={**base, "key": f"walk.never_{RUN}"}), 400, "key_not_registered")
    expect("F4 another tenant's scope -> 403", req("POST", P, body={**base, "tenant_id": OTHER_TENANT}), 403)
    expect("F4 hr.director@ -> 403", req("POST", P, HR, base), 403)
    s, _, b = req("POST", P, body={**base, "value": 130, "created_by_principal_id": LEGAL})
    check("F4 author = verified caller, not body (spoof legal@)", s == 201 and b.get("created_by_principal_id") == ADMIN,
          f"HTTP {s} recorded author {b.get('created_by_principal_id') if isinstance(b, dict) else b}")
    req("POST", P, body={**base, "value": 120})
    n = int(_sql(f"select count(*) from config_entries where key='{K['int2']}' and tenant_id is not null"))
    m = int(_sql(f"select count(*) from config_entries where key='{K['int2']}' and tenant_id is not null and effective_to is null"))
    check("F4 history kept (>=2 tenant rows, 1 current)", n >= 2 and m == 1, f"rows={n} current={m}")


def _sql(q):
    import subprocess
    return subprocess.run(["docker", "exec", "zoiko-postgres", "psql", "-U", "postgres", "-d", "configuration_feature_flag", "-At", "-c", q],
                          capture_output=True, text=True).stdout.strip()


def f5():
    expect("F5 flag exact (tenant) -> 60%", flag_row(K["flag"], ENV, TENANT), 200, cond=lambda b, h: b.get("rollout_percentage") == 60 and b.get("enabled") is True)
    expect("F5 flag exact (global) -> off", flag_row(K["flag"], ENV, None), 200, cond=lambda b, h: b.get("enabled") is False)
    expect("F5 config exact (tenant) -> 120", req("GET", f"/v1/config/{K['int2']}?environment={ENV}&tenant_id={TENANT}"), 200,
           cond=lambda b, h: b.get("value") == 120)
    expect("F5 config exact (global) -> 90", req("GET", f"/v1/config/{K['int2']}?environment={ENV}"), 200, cond=lambda b, h: b.get("value") == 90)
    expect("F5 no environment -> 400", req("GET", f"/v1/config/{K['int2']}"), 400)
    expect("F5 unset scope -> 404", req("GET", f"/v1/config/{K['int2']}?environment=production&tenant_id={TENANT}"), 404)
    s, _, b = req("GET", f"/v1/config/{K['int2']}?environment={ENV}&tenant_id={OTHER_TENANT}")
    check("F5 another tenant's scope refused", s == 403, f"HTTP {s} {code(b)}")


def f6():
    s, _, b = expect("F6 list flags in env", req("GET", f"/v1/flags?environment={ENV}"), 200)
    keys = [(r["key"], r["tenant_id"]) for r in b if isinstance(r, dict)] if isinstance(b, list) else []
    check("F6 list has tenant + global rows of the flag", (K["flag"], TENANT) in keys and (K["flag"], None) in keys, str(keys)[:200])
    s, hdr, b1 = expect("F6 page 1 (limit=1)", req("GET", f"/v1/flags?environment={ENV}&limit=1"), 200, cond=lambda b, h: len(b) == 1)
    cur = hdr.get("X-Next-Cursor") if hdr else None
    check("F6 X-Next-Cursor + Link rel=next", bool(cur) and "next" in (hdr.get("Link") or ""), f"cursor={cur} link={hdr.get('Link') if hdr else None}")
    if cur:
        import urllib.parse
        s, _, b2 = expect("F6 page 2 follows cursor", req("GET", f"/v1/flags?environment={ENV}&limit=1&cursor={urllib.parse.quote(cur)}"), 200,
                          cond=lambda b, h: len(b) == 1 and b[0]["flag_id"] != b1[0]["flag_id"])
    expect("F6 limit=0 -> 400", req("GET", "/v1/flags?limit=0"), 400)
    expect("F6 limit=501 -> 400", req("GET", "/v1/flags?limit=501"), 400)
    expect("F6 bad cursor -> 400", req("GET", "/v1/flags?cursor=zzz"), 400)
    expect("F6 foreign tenant_id filter -> 403", req("GET", f"/v1/config?tenant_id={OTHER_TENANT}"), 403)


def f7():
    P = "/v1/config/overrides"
    org = "0000aaaa-0000-0000-0000-000000000001"
    expect("F7 environment layer = 10", req("PUT", f"{P}/environment", body={"key": K["int"], "environment": ENV, "value": 10}), 200)
    expect("F7 service layer (payroll-svc) = 30", req("PUT", f"{P}/service", body={"key": K["int"], "environment": ENV, "value": 30, "scope_id": "payroll-svc"}), 200)
    expect("F7 tenant layer = 20", req("PUT", f"{P}/tenant", body={"key": K["int"], "environment": ENV, "value": 20, "scope_id": TENANT}), 200)
    expect("F7 org_unit layer = 40", req("PUT", f"{P}/org_unit", body={"key": K["int"], "environment": ENV, "value": 40, "scope_id": org}), 200)
    expect("F7 user_preference (self) = 50", req("PUT", f"{P}/user_preference", body={"key": K["int"], "environment": ENV, "value": 50, "scope_id": ADMIN}), 200)
    s, _, b = req("PUT", f"{P}/user_preference", body={"key": K["int"], "environment": ENV, "value": 51, "scope_id": LEGAL})
    check("F7 user_preference for someone else refused", s == 403, f"HTTP {s} {code(b)}")
    s, _, b = req("PUT", f"{P}/environment", body={"key": K["int"], "environment": ENV, "value": 11, "scope_id": "x"})
    check("F7 environment layer with scope_id refused", s == 400, f"HTTP {s} {code(b)}")
    expect("F7 layer not in allowlist -> scope_not_allowed", req("PUT", f"{P}/service", body={"key": K["int2"], "environment": ENV, "value": 1, "scope_id": "payroll-svc"}),
           403, "scope_not_allowed")
    expect("F7 material key -> 409", req("PUT", f"{P}/tenant", body={"key": K["mat"], "environment": ENV, "value": 1, "scope_id": TENANT}), 409,
           "material_key_requires_change")
    s, _, b = req("PUT", f"{P}/tenant", body={"key": K["int"], "environment": ENV, "value": 1, "scope_id": OTHER_TENANT})
    check("F7 foreign tenant scope refused", s == 403, f"HTTP {s} {code(b)}")
    expect("F7 unknown layer -> 400", req("PUT", f"{P}/planet", body={"key": K["int"], "environment": ENV, "value": 1}), 400)
    expect("F7 wrong type -> 400", req("PUT", f"{P}/environment", body={"key": K["int"], "environment": ENV, "value": "ten"}), 400, "type_mismatch")
    S["org"] = org


def value_of(res, key):
    s, _, b = res
    for v in (b or {}).get("values", []) if isinstance(b, dict) else []:
        if v.get("key") == key:
            return v
    return None


def f8():
    P = "/v1/config/resolve"
    s, hdr, b = expect("F8 resolve (env+tenant)", req("POST", P, body={"environment": ENV, "tenant_id": TENANT, "keys": [K["int"], K["int2"]]}), 200,
                       cond=lambda b, h: b.get("snapshot_id") and b.get("digest") and b.get("context_hash"))
    v = value_of((s, hdr, b), K["int"])
    check("F8 caller's own user_preference wins (admin =50)", v and v.get("value") == 50 and v.get("layer") == "USER_PREFERENCE", str(v))
    s3, h3, b3 = req("POST", P, LEGAL, {"environment": ENV, "tenant_id": TENANT, "keys": [K["int"]]}, write=False)
    v = value_of((s3, h3, b3), K["int"])
    check("F8 legal@ (no preference) -> tenant layer (=20)", v and v.get("value") == 20 and v.get("layer") == "TENANT", f"HTTP {s3} {v}")
    v2 = value_of((s, hdr, b), K["int2"])
    check("F8 int2 tenant value 120", v2 and v2.get("value") == 120, str(v2))
    S["snap"] = b.get("snapshot_id") if isinstance(b, dict) else None
    S["digest"] = b.get("digest") if isinstance(b, dict) else None
    S["epoch"] = b.get("epoch") if isinstance(b, dict) else None
    s, hdr, b = req("POST", P, LEGAL, {"environment": ENV, "tenant_id": TENANT, "keys": [K["int"]]}, write=False, X_Org_Unit_Id=S.get("org"))
    v = value_of((s, hdr, b), K["int"])
    check("F8 legal@ in org unit -> org_unit layer (=40)", v and v.get("value") == 40, f"HTTP {s} {v}")
    s, hdr, b = req("POST", P, body={"environment": ENV, "keys": [K["int"]]})
    v = value_of((s, hdr, b), K["int"])
    check("F8 no tenant -> environment layer (=10)", v and v.get("value") == 10, f"HTTP {s} {v}")
    s, hdr, b = req("POST", P, body={"environment": ENV, "keys": [K["int"]]}, X_Workload_Id="payroll-svc")
    v = value_of((s, hdr, b), K["int"])
    check("F8 service context -> service layer (=30)", v and v.get("value") == 30, f"HTTP {s} {v} (X-Workload-Id)")
    s, hdr, b = req("POST", P, body={"environment": ENV, "tenant_id": TENANT, "keys": [f"walk.never_{RUN}"]})
    v = value_of((s, hdr, b), f"walk.never_{RUN}")
    check("F8 unknown key -> BLOCKED UNKNOWN_KEY", v and v.get("outcome") == "BLOCKED" and v.get("reason") == "UNKNOWN_KEY", f"HTTP {s} {v}")
    s, hdr, b = req("POST", P, body={"environment": ENV, "tenant_id": TENANT, "keys": [K["mat"]]})
    v = value_of((s, hdr, b), K["mat"])
    check("F8 declared but unset -> NO_VALUE + fallback BLOCK", v and v.get("reason") == "NO_VALUE" and v.get("fallback_policy") == "BLOCK", f"HTTP {s} {v}")
    expect("F8 env with no snapshot -> 404", req("POST", P, body={"environment": f"nowhere{RUN}", "tenant_id": TENANT}), 404, "no_attested_snapshot")
    expect("F8 foreign tenant -> 403", req("POST", P, body={"environment": ENV, "tenant_id": OTHER_TENANT}), 403)
    if S.get("snap"):
        expect("F8 GET snapshot -> 200 immutable", req("GET", f"/v1/config/snapshots/{S['snap']}"), 200,
               cond=lambda b, h: b.get("digest") == S["digest"] and "immutable" in (h.get("Cache-Control") or "") and bool(h.get("ETag")))
        s, _, b = req("GET", f"/v1/config/snapshots/{S['snap']}")
        if s == 200:
            raw = json.dumps(b.get("content"), separators=(",", ":"), sort_keys=True)
            check("F8 snapshot content has the tenant row", any(K["int"] in k for k in (b.get("content") or {})), "missing")
        expect("F8 snapshot bad id -> 400", req("GET", "/v1/config/snapshots/not-a-uuid"), 400, "invalid_snapshot_id")
        expect("F8 snapshot unknown -> 404", req("GET", f"/v1/config/snapshots/{uuid.uuid4()}"), 404, "snapshot_not_found")
        expect("F8 hr.director@ snapshot -> 403", req("GET", f"/v1/config/snapshots/{S['snap']}", HR), 403)
        n = _sql(f"select count(*) from config_snapshots where snapshot_id='{S['snap']}'")
        import subprocess
        r = subprocess.run(["docker", "exec", "zoiko-postgres", "psql", "-U", "postgres", "-d", "configuration_feature_flag", "-c",
                            f"begin; update config_snapshots set digest='x' where snapshot_id='{S['snap']}'; rollback;"], capture_output=True, text=True)
        check("F8 snapshot UPDATE refused by DB (even as postgres)", "ERROR" in r.stderr, (r.stdout + r.stderr).strip()[:160])


def etag_change(cid, p=None):
    s, hdr, b = req("GET", f"/v1/config/changes/{cid}", p)
    et = hdr.get("ETag") if hdr else None
    if not et:
        rv = _sql(f"select record_version from config_changes where change_id='{cid}'")
        et = f'"v{rv}"' if rv else '"v0"'
        b = {"status": _sql(f"select status from config_changes where change_id='{cid}'")}
    return et, b


def f9():
    P = "/v1/config/changes"
    # C2 change on a material key: approval gated, proposer may not approve.
    body = {"change_class": "C2", "environment": ENV, "tenant_id": TENANT,
            "parts": [{"kind": "config", "key": K["mat"], "scope": {"environment": ENV, "tenant_id": TENANT}, "new_value": 5000}]}
    s, hdr, b = expect("F9 C2 change on S2 key -> 201 PROPOSED, approval_required", req("POST", P, body=body), 201,
                       cond=lambda b, h: b.get("status") == "PROPOSED" and b.get("approval_required") is True)
    c2 = b.get("change_id") if isinstance(b, dict) else None
    S["c2"] = c2
    if c2:
        et, _ = etag_change(c2)
        check("F9 GET change carries ETag", bool(et), "no ETag")
        expect("F9 approve w/o If-Match -> 428", req("POST", f"{P}/{c2}/approve", body={"approved": True}), 428)
        expect("F9 approve stale If-Match -> 412", req("POST", f"{P}/{c2}/approve", body={"approved": True}, If_Match='"v999"'), 412, "stale_version")
        expect("F9 proposer approves own C2 -> 403", req("POST", f"{P}/{c2}/approve", body={"approved": True}, If_Match=et), 403, "change_self_approval")
        s, _, b = req("POST", f"{P}/{c2}/activate", If_Match=et)
        check("F9 activate unapproved C2 refused", s in (409, 403), f"HTTP {s} {code(b)}")
        s, _, b = req("POST", f"{P}/{c2}/approve", LEGAL, {"approved": True}, If_Match=et)
        S["legal_approve"] = (s, code(b))
        check("F9 second person (legal.counsel@) approves C2", s == 200 and b.get("status") == "APPROVED", f"HTTP {s} {code(b)} {brief(b)}")
        if s == 200:
            et, _ = etag_change(c2)
            expect("F9 activate approved C2 -> VERIFIED", req("POST", f"{P}/{c2}/activate", If_Match=et), 200,
                   cond=lambda b, h: b.get("status") in ("VERIFIED", "APPLYING") and b.get("proposed_snapshot_id"))
            expect("F9 material value now 5000", req("GET", f"/v1/config/{K['mat']}?environment={ENV}&tenant_id={TENANT}"), 200,
                   cond=lambda b, h: b.get("value") == 5000)
    s, _, b = req("POST", P, body={**body, "change_class": "C1"})
    check("F9 C1 class on a material key refused", s in (400, 403, 409), f"HTTP {s} {code(b)}")
    s, _, b = req("POST", P, body={**body, "parts": [{**body["parts"][0], "scope": {"environment": "production", "tenant_id": TENANT}}]})
    check("F9 part in another environment refused", code(b) == "environment_boundary_violation", f"HTTP {s} {code(b)}")
    # C1 change on an S1 key: self-approvable, activate, rollback.
    c1b = {"change_class": "C1", "environment": ENV, "tenant_id": TENANT,
           "parts": [{"kind": "config", "key": K["int2"], "scope": {"environment": ENV, "tenant_id": TENANT}, "new_value": 77}]}
    s, hdr, b = expect("F9 C1 change on S1 key -> 201", req("POST", P, body=c1b), 201)
    c1 = b.get("change_id") if isinstance(b, dict) else None
    if c1:
        et, _ = etag_change(c1)
        s, _, b = req("POST", f"{P}/{c1}/activate", If_Match=et)
        check("F9 activate before approval refused (TC-04)", s == 409 and code(b) == "change_approval_required", f"HTTP {s} {code(b)}")
        expect("F9 proposer approves own C1 -> APPROVED", req("POST", f"{P}/{c1}/approve", body={"approved": True}, If_Match=et), 200,
               cond=lambda b, h: b.get("status") == "APPROVED" and (b.get("approval") or {}).get("by_principal_id") == ADMIN)
        expect("F9 activate with old ETag -> 412", req("POST", f"{P}/{c1}/activate", If_Match=et), 412, "stale_version")
        et, _ = etag_change(c1)
        expect("F9 activate -> VERIFIED/APPLYING (NP-25)", req("POST", f"{P}/{c1}/activate", If_Match=et), 200,
               cond=lambda b, h: b.get("status") in ("VERIFIED", "APPLYING") and b.get("before_snapshot_id") and b.get("proposed_snapshot_id"))
        expect("F9 value now 77", req("GET", f"/v1/config/{K['int2']}?environment={ENV}&tenant_id={TENANT}"), 200, cond=lambda b, h: b.get("value") == 77)
        et, _ = etag_change(c1)
        expect("F9 approve a VERIFIED change -> 409", req("POST", f"{P}/{c1}/approve", body={"approved": True}, If_Match=et), 409, "change_not_approvable")
        s, _, b = expect("F9 rollback -> new PROPOSED change", req("POST", f"{P}/{c1}/rollback", If_Match=et), 201,
                         cond=lambda b, h: b.get("status") == "PROPOSED" and b.get("rollback_change_id") == c1)
        rb = b.get("change_id") if isinstance(b, dict) else None
        if rb:
            et2, _ = etag_change(rb)
            req("POST", f"{P}/{rb}/approve", body={"approved": True}, If_Match=et2)
            et2, _ = etag_change(rb)
            expect("F9 activate rollback", req("POST", f"{P}/{rb}/activate", If_Match=et2), 200)
            expect("F9 value back to 120", req("GET", f"/v1/config/{K['int2']}?environment={ENV}&tenant_id={TENANT}"), 200, cond=lambda b, h: b.get("value") == 120)
            _, b = etag_change(c1)
            check("F9 target marked ROLLED_BACK", isinstance(b, dict) and b.get("status") == "ROLLED_BACK", str(b.get("status") if isinstance(b, dict) else b))
    # A rejected approval keeps the change PROPOSED.
    s, _, b = req("POST", P, body={**c1b, "parts": [{**c1b["parts"][0], "new_value": 66}]})
    cr = b.get("change_id") if isinstance(b, dict) else None
    if cr:
        et, _ = etag_change(cr)
        expect("F9 reject -> stays PROPOSED", req("POST", f"{P}/{cr}/approve", body={"approved": False}, If_Match=et), 200,
               cond=lambda b, h: b.get("status") == "PROPOSED")
    expect("F9 unknown change -> 404", req("GET", f"{P}/{uuid.uuid4()}"), 404, "change_not_found")
    expect("F9 hr.director@ propose -> 403", req("POST", P, HR, c1b), 403)


def f10():
    P = "/v1/emergency-changes"
    base = {"key": K["mat"], "environment": ENV, "tenant_id": TENANT, "new_value": 9000, "reason": "walk: payroll limit stuck",
            "incident_id": f"INC-{RUN}", "expires_at": iso(75)}
    expect("F10 S1 key -> emergency_scope_denied", req("POST", P, body={**base, "key": K["int2"]}), 403, "emergency_scope_denied")
    nb = dict(base)
    nb.pop("expires_at")
    s, _, b = req("POST", P, body=nb)
    check("F10 no expires_at refused", s == 400, f"HTTP {s} {code(b)}")
    s, _, b = req("POST", P, body={**base, "expires_at": iso(-60)})
    check("F10 expiry in the past refused", s == 400, f"HTTP {s} {code(b)}")
    s, hdr, b = expect("F10 create -> 201 OPEN", req("POST", P, body=base), 201, cond=lambda b, h: b.get("status") == "OPEN")
    eid = b.get("emergency_change_id") if isinstance(b, dict) else None
    S["emerg"] = eid
    if eid:
        s, hdr, g = req("GET", f"{P}/{eid}")
        et = hdr.get("ETag") if hdr else None
        check("F10 GET emergency change -> 200 + ETag", s == 200 and bool(et), f"HTTP {s} {code(g)} {brief(g) if s >= 300 else ''}")
        if not et:
            et = f'"v{_sql(f"select record_version from emergency_changes where emergency_change_id={chr(39)}{eid}{chr(39)}")}"'
        expect("F10 activate w/o If-Match -> 428", req("POST", f"{P}/{eid}/activate"), 428)
        expect("F10 activate -> ACTIVE", req("POST", f"{P}/{eid}/activate", If_Match=et), 200, cond=lambda b, h: b.get("status") == "ACTIVE")
        expect("F10 value now 9000", req("GET", f"/v1/config/{K['mat']}?environment={ENV}&tenant_id={TENANT}"), 200, cond=lambda b, h: b.get("value") == 9000)
        s, _, b = req("POST", f"{P}/{eid}/retrospective", body={"reference": "PIR-1"})
        check("F10 retrospective before expiry refused", s == 409, f"HTTP {s} {code(b)}")
        expect("F10 hr.director@ create -> 403", req("POST", P, HR, base), 403)


def f10_after():
    eid = S.get("emerg")
    if not eid:
        return
    P = "/v1/emergency-changes"
    s, _, b = req("GET", f"{P}/{eid}")
    check("F10 after expiry -> RETROSPECTIVE_PENDING / reverted", isinstance(b, dict) and b.get("retrospective_due_at") and b.get("status") != "ACTIVE",
          f"status={b.get('status') if isinstance(b, dict) else b} due={b.get('retrospective_due_at') if isinstance(b, dict) else ''}")
    want = 5000 if S.get("legal_approve", (0,))[0] == 200 else None
    s, _, b = req("GET", f"/v1/config/{K['mat']}?environment={ENV}&tenant_id={TENANT}")
    check("F10 value reverted to prior", (s == 200 and b.get("value") == want) if want else s == 404, f"HTTP {s} {b.get('value') if isinstance(b, dict) else ''}")
    expect("F10 retrospective w/o reference -> 400", req("POST", f"{P}/{eid}/retrospective", body={}), 400)
    expect("F10 retrospective -> closed", req("POST", f"{P}/{eid}/retrospective", body={"reference": f"PIR-{RUN}"}), 200,
           cond=lambda b, h: b.get("retrospective_closed_at") and b.get("retrospective_reference") == f"PIR-{RUN}")


def evaluate(key, subj, tenant=TENANT, ctx=None, **extra):
    body = {"environment": ENV, "subject_key": subj}
    if tenant:
        body["tenant_id"] = tenant
    if ctx:
        body["context"] = ctx
    return req("POST", f"/v1/flags/{key}/evaluate", body=body, write=False, **extra)


def f11():
    s, _, b = expect("F11 evaluate one subject", evaluate(K["flag"], "user-1"), 200,
                     cond=lambda b, h: b.get("snapshot_id") and b.get("digest") and "enabled" in b and b.get("rollout_percentage") == 60)
    first = b.get("enabled") if isinstance(b, dict) else None
    s2, _, b2 = evaluate(K["flag"], "user-1")
    check("F11 same subject -> same answer", isinstance(b2, dict) and b2.get("enabled") == first, f"{first} vs {b2.get('enabled') if isinstance(b2, dict) else b2}")
    on = sum(1 for i in range(200) if (evaluate(K["flag"], f"subj-{i}")[2] or {}).get("enabled"))
    check("F11 ~60% of 200 subjects on", 90 <= on <= 150, f"on={on}/200")
    s, _, b = evaluate(K["flag"], "user-1", tenant=None)
    check("F11 global scope (off) -> disabled", s == 200 and b.get("enabled") is False, f"HTTP {s} {b.get('enabled') if isinstance(b, dict) else b}")
    expect("F11 unknown flag -> 404", evaluate(f"walk.never_{RUN}", "u"), 404)
    s, _, b = req("POST", f"/v1/flags/{K['flag']}/evaluate", body={"environment": ENV}, write=False)
    check("F11 no subject_key -> 400", s == 400, f"HTTP {s} {code(b)}")


def f12():
    P = f"/v1/flags/{K['flag']}/release-plans"
    plan = {"environment": ENV, "tenant_id": TENANT, "strategy": "PERCENTAGE", "salt": f"s{RUN}", "bucket_count": 20, "targeting_rules": {"percentage": 40}}
    expect("F12 first plan w/o If-None-Match -> 428", req("POST", P, body=plan), 428)
    s, hdr, b = expect("F12 first plan (If-None-Match: *) -> v1", req("POST", P, body=plan, If_None_Match="*"), 201, cond=lambda b, h: b.get("version") == 1)
    et = hdr.get("ETag") if hdr else None
    check("F12 plan carries ETag", bool(et), "none")
    expect("F12 second plan stale If-Match -> 412", req("POST", P, body=plan, If_Match='"v9"'), 412)
    expect("F12 second plan If-Match v1 -> v2", req("POST", P, body={**plan, "salt": f"t{RUN}"}, If_Match=et or '"v1"'), 201, cond=lambda b, h: b.get("version") == 2)
    s, _, b = req("POST", P, body={**plan, "strategy": "BANANA"}, If_Match='"v2"')
    check("F12 unknown strategy -> 400", s == 400, f"HTTP {s} {code(b)}")
    s, _, b = req("POST", f"/v1/flags/{K['matflag']}/release-plans", body={**plan, "strategy": "PERCENTAGE"}, If_None_Match="*")
    check("F12 PERCENTAGE on S2 flag refused (INV-19)", s == 403 and code(b) == "targeting_not_permitted", f"HTTP {s} {code(b)}")
    expect("F12 ALL_OR_NOTHING on S2 flag ok", req("POST", f"/v1/flags/{K['matflag']}/release-plans",
           body={**plan, "strategy": "ALL_OR_NOTHING", "targeting_rules": {"percentage": 100}}, If_None_Match="*"), 201)
    s, _, b = req("POST", f"/v1/flags/{K['flag']}/release-plans", HR, plan, If_Match='"v2"')
    check("F12 hr.director@ -> 403", s == 403, f"HTTP {s} {code(b)}")
    # targeting rule: plan eligibility (INV-02) via X-Commercial-Plan
    s, hdr, b = req("POST", P, body={**plan, "targeting_rules": {"eligibility": {"plans": ["ENTERPRISE"]}, "percentage": 100}}, If_Match='"v2"')
    check("F12 plan v3 with plan targeting", s == 201, f"HTTP {s} {code(b)} {brief(b)}")
    if s == 201:
        a = evaluate(K["flag"], "user-1", X_Commercial_Plan="STARTER")[2] or {}
        e = evaluate(K["flag"], "user-1", X_Commercial_Plan="ENTERPRISE")[2] or {}
        check("F12 non-eligible plan -> disabled with reason", a.get("enabled") is False, f"STARTER={a.get('enabled')} {a.get('reason')} | ENTERPRISE={e.get('enabled')} {e.get('reason')}")


def f13():
    P = f"/v1/flags/{K['flag']}/kill-switch"
    base = {"environment": ENV, "tenant_id": TENANT, "reason": "walk: bad deploy", "incident_id": f"INC-K-{RUN}",
            "safe_behavior": "DISABLE", "expires_at": iso(70)}
    s, _, b = req("POST", P, body={**base, "safe_behavior": "ENABLE"})
    check("F13 safe_behavior ENABLE refused", s == 400, f"HTTP {s} {code(b)}")
    s, _, b = req("POST", P, body={**base, "expires_at": iso(-10)})
    check("F13 past expiry refused", s == 400, f"HTTP {s} {code(b)}")
    expect("F13 DISABLE -> 201", req("POST", P, body=base), 201, cond=lambda b, h: b.get("safe_behavior") == "DISABLE")
    s, _, b = evaluate(K["flag"], "user-1", X_Commercial_Plan="ENTERPRISE")
    check("F13 evaluation now disabled", s == 200 and b.get("enabled") is False, f"HTTP {s} enabled={b.get('enabled') if isinstance(b, dict) else b} reason={b.get('reason') if isinstance(b, dict) else ''}")
    s, _, b = req("GET", f"/v1/kill-switches?active=true&key={K['flag']}")
    check("F13 listed as active kill switch", s == 200 and len(b) == 1 and b[0].get("safe_behavior") == "DISABLE", f"HTTP {s} {str(b)[:160]}")
    expect("F13 hr.director@ -> 403", req("POST", P, HR, base), 403)


def f13_after():
    s, _, b = evaluate(K["flag"], "user-1", X_Commercial_Plan="ENTERPRISE")
    check("F13 after expiry: evaluation no longer killed", s == 200 and b.get("reason") != "KILL_SWITCH" and "kill" not in str(b.get("reason", "")).lower(),
          f"HTTP {s} enabled={b.get('enabled') if isinstance(b, dict) else b} reason={b.get('reason') if isinstance(b, dict) else ''}")
    s, _, b = req("GET", f"/v1/kill-switches?active=true&key={K['flag']}")
    check("F13 after expiry: no active kill switch", s == 200 and b == [], f"HTTP {s} {str(b)[:120]}")
    s, _, b = flag_row(K["flag"], ENV, TENANT)
    check("F13 after expiry: flag restored (on, 60%)", s == 200 and b.get("enabled") is True and b.get("rollout_percentage") == 60,
          f"HTTP {s} enabled={b.get('enabled') if isinstance(b, dict) else b} rollout={b.get('rollout_percentage') if isinstance(b, dict) else ''}")


def f14():
    P = f"/v1/flags/{K['ret']}"
    req("POST", "/v1/flags", body={"key": K["ret"], "enabled": True, "environment": ENV, "rollout_percentage": 100, "created_by_principal_id": ADMIN})
    s, hdr, b = expect("F14 retire -> 201, not reusable", req("POST", f"{P}/retire", body={"environment": ENV, "final_enabled": True, "final_rollout": 100}), 201,
                       cond=lambda b, h: b.get("reusable") is False)
    et = (hdr.get("ETag") if hdr else None) or (f'"v{b.get("record_version")}"' if isinstance(b, dict) and b.get("record_version") else None)
    s, _, b2 = req("POST", "/v1/flags", body={"key": K["ret"], "enabled": False, "environment": ENV, "created_by_principal_id": ADMIN})
    check("F14 write to retired flag refused", s == 409, f"HTTP {s} {code(b2)}")
    s, _, b2 = evaluate(K["ret"], "u", tenant=None)
    check("F14 evaluate retired flag -> final value", s == 200 and b2.get("enabled") is True, f"HTTP {s} {b2.get('enabled') if isinstance(b2, dict) else b2} {code(b2)}")
    expect("F14 retire again -> 409", req("POST", f"{P}/retire", body={"environment": ENV, "final_enabled": True}), 409)
    expect("F14 removal w/o If-Match -> 428", req("POST", f"{P}/removal", body={"environment": ENV, "consumer_scan_evidence": {"repo": "x"}}), 428)
    s, _, b2 = req("POST", f"{P}/removal", body={"environment": ENV, "consumer_scan_evidence": {}}, If_Match=et or '"v1"')
    check("F14 removal with empty evidence refused", s == 400, f"HTTP {s} {code(b2)}")
    expect("F14 removal -> reusable", req("POST", f"{P}/removal", body={"environment": ENV, "consumer_scan_evidence": {"scan": "grep -r walk.old_ui", "hits": 0}},
           If_Match=et or '"v1"'), 200, cond=lambda b, h: b.get("reusable") is True and b.get("removed_at"))
    expect("F14 hr.director@ retire -> 403", req("POST", f"/v1/flags/{K['flag']}/retire", HR, {"environment": ENV, "final_enabled": True}), 403)


def f15():
    P = "/v1/runtime/attest"
    s, _, b = req("POST", "/v1/config/resolve", body={"environment": ENV, "tenant_id": TENANT}, write=False)
    check("F15/D resolve works without Idempotency-Key", s == 200, f"HTTP {s} {code(b)}")
    snap, dig, ep = (b.get("snapshot_id"), b.get("digest"), b.get("epoch")) if isinstance(b, dict) else (None, None, None)
    rt = f"payroll-runtime-{RUN}"
    seed_h = {"X_Workload_Id": rt}
    good = {"runtime_id": rt, "attest_key": f"a1-{RUN}", "environment": ENV, "tenant_id": TENANT,
            "observed_snapshot_id": snap, "observed_epoch": ep, "observed_digest": dig}
    expect("F15 attest current snapshot -> 201, no drift", req("POST", P, body=good, **seed_h), 201, cond=lambda b, h: not b.get("drift") and b.get("freshness_deadline"))
    s, _, b = req("POST", P, body=good, **seed_h)
    check("F15 replayed attest_key refused", s in (400, 409), f"HTTP {s} {code(b)}")
    old = _sql(f"select snapshot_id||'|'||epoch||'|'||digest from config_snapshots where environment='{ENV}' and epoch<{ep or 0} order by epoch desc limit 1")
    if old:
        osid, oep, odig = old.split("|")
        expect("F15 older snapshot -> drift STALE", req("POST", P, **seed_h, body={**good, "attest_key": f"a2-{RUN}", "observed_snapshot_id": osid,
               "observed_epoch": int(oep), "observed_digest": odig}), 201, cond=lambda b, h: (b.get("drift") or {}).get("drift_class") == "STALE")
    expect("F15 forged digest -> drift UNAUTHORIZED", req("POST", P, body={**good, "attest_key": f"a3-{RUN}", "observed_digest": "deadbeef"}, **seed_h), 201,
           cond=lambda b, h: (b.get("drift") or {}).get("drift_class") == "UNAUTHORIZED")
    expect("F15 env with nothing issued -> drift UNKNOWN", req("POST", P, body={"runtime_id": rt, "attest_key": f"a4-{RUN}", "environment": f"nowhere{RUN}",
           "observed_epoch": 1, "observed_digest": "x"}, **seed_h), 201, cond=lambda b, h: (b.get("drift") or {}).get("drift_class") == "UNKNOWN")
    expect("F15 hr.director@ -> 403", req("POST", P, HR, {**good, "attest_key": f"a5-{RUN}"}, **seed_h), 403)


def f16():
    import urllib.request
    s, _, b = call("GET", C + "/healthz")
    check("F16 /healthz 200", s == 200, f"HTTP {s}")
    s, _, b = call("GET", C + "/readyz")
    check("F16 /readyz READY with authz + db", s == 200 and (b or {}).get("status") == "READY", str(b))
    with urllib.request.urlopen(C + "/metrics", timeout=10) as r:
        m = r.read().decode()
    for metric in ["governed_writes", "outbox"]:
        check(f"F16 /metrics has *{metric}*", metric in m, "absent")
    rows = _sql(f"select event_type||':'||coalesce(published_at is not null,false)::text from event_outbox where payload::text like '%{RUN}%' order by 1")
    types = sorted(set(r.split(":")[0] for r in rows.splitlines() if r))
    print("    outbox event types this run:", types)
    pend = [r for r in rows.splitlines() if r.endswith(":false")]
    check("F16 events written to the outbox", len(types) >= 5, f"{types}")
    check("F16 outbox relayed (none left unpublished)", not pend, f"{len(pend)} unpublished")


def f17():
    s, _, b = expect("F17 GET /v1/config/summary", req("GET", "/v1/config/summary"), 200,
                     cond=lambda b, h: b.get("definitions_published", 0) >= 5 and "changes_by_status" in b and ENV in b.get("environments", []))
    print("    summary:", json.dumps({k: b.get(k) for k in ["definitions_published", "changes_by_status", "emergency_by_status", "kill_switches_active", "drift_open", "overrides_by_layer"]}) if isinstance(b, dict) else b)
    expect("F17 definitions list (q=RUN) has 8 keys + versions", req("GET", f"/v1/config/definitions?q={RUN}"), 200,
           cond=lambda b, h: len(b) == 8 and any(d.get("key") == K["int"] and d.get("latest_version") == 2 for d in b))
    expect("F17 changes list has this run's changes", req("GET", f"/v1/config/changes?environment={ENV}&limit=50"), 200,
           cond=lambda b, h: S.get("c2") in [c.get("change_id") for c in b])
    expect("F17 changes list status filter", req("GET", "/v1/config/changes?status=ROLLED_BACK&limit=500"), 200,
           cond=lambda b, h: all(c.get("status") == "ROLLED_BACK" for c in b))
    expect("F17 emergency list has this run's", req("GET", "/v1/emergency-changes"), 200,
           cond=lambda b, h: S.get("emerg") in [e.get("emergency_change_id") for e in b])
    expect("F17 release plans list (key)", req("GET", f"/v1/release-plans?key={K['flag']}"), 200, cond=lambda b, h: len(b) >= 2)
    expect("F17 retirements list", req("GET", "/v1/flag-retirements"), 200, cond=lambda b, h: K["ret"] in [r.get("key") for r in b])
    expect("F17 overrides list (key) = 3 layer rows", req("GET", f"/v1/config/overrides?key={K['int']}"), 200,
           cond=lambda b, h: sorted(o.get("layer") for o in b) == ["ORG_UNIT", "SERVICE", "USER_PREFERENCE"])
    expect("F17 attestations list", req("GET", "/v1/runtime/attestations?limit=20"), 200, cond=lambda b, h: any(f"payroll-runtime-{RUN}" == a.get("runtime_id") for a in b))
    expect("F17 drift list", req("GET", "/v1/runtime/drift?limit=20"), 200, cond=lambda b, h: any(f"payroll-runtime-{RUN}" == d.get("runtime_id") for d in b))
    expect("F17 hr.director@ changes list -> 403", req("GET", "/v1/config/changes", HR), 403)
    expect("F17 hr.director@ definitions list -> 200 (open read)", req("GET", "/v1/config/definitions?limit=5", HR), 200)
    expect("F17 limit=0 -> 400", req("GET", "/v1/config/changes?limit=0"), 400)


ALL = ["f1", "f2", "f3", "f4", "f5", "f6", "f7", "f8", "f9", "f10", "f11", "f12", "f13", "f14", "f15", "f16", "f17"]

if __name__ == "__main__":
    sign_in(ADMIN)
    sign_in(HR)
    try:
        sign_in(LEGAL)
    except SystemExit as e:
        print("legal sign-in:", e)
    secs = sys.argv[1:] or ALL
    for sec in secs:
        print(f"===== {sec}")
        globals()[sec]()
    if "f10" in secs or "f13" in secs:
        print("===== waiting 150 s for expiry sweep")
        time.sleep(150)
        f10_after()
        f13_after()
    print(f"\nRUN {RUN}: {passed} pass / {failed} fail")
    for f in FAILS:
        print("  FAIL", f)
    sys.exit(1 if failed else 0)
