"""Live probe of the secret-vault routes services/secret-vault-integration-svc/
scripts/audit.sh does not cover (3 Dec 2026, 49 checks).

sign, use, lease verify, lease revoke (If-Match), secret-paths/status,
shared-secret exceptions (create/list/revoke) and emergency retrieval with
two-person control. Prints PASS/FAIL per check and the totals; exits 1 on any
failure.

Needs secret-vault-integration-svc on :8087 (IDENTITY_VERIFY=warn, so the
identity headers are trusted), authorization-svc, and the VAULT_FULL bundle
with all fourteen SECRET_* actions held by admin@ (3333…) and legal.counsel@
(6666…) via seed-demo-rbac.ps1. Each run registers four zoiko/probe/<stamp>/*
secrets and one shared-secret exception (revoked by the run).

    python -I deployments/scripts/e2e-secret-vault-routes.py
"""
import base64, hashlib, hmac, json, sys, time, uuid, urllib.request, urllib.error
from datetime import datetime, timedelta, timezone

B = "http://127.0.0.1:8087"
TEN = "11111111-1111-1111-1111-111111111111"
ADMIN = "33333333-3333-3333-3333-333333333333"
COUNSEL = "66666666-6666-6666-6666-666666666666"
HR = "77777777-7777-7777-7777-000000000077"  # no vault grant
WL = "77777777-7777-7777-7777-777777777777"
INTRUDER = "99999999-9999-9999-9999-999999999999"
S = str(int(time.time()))
P = F = 0


def call(method, path, body=None, principal=ADMIN, workload=None, if_match=None, purpose=True, tenant=TEN):
    rid = "pr-" + uuid.uuid4().hex[:12]
    h = {"Content-Type": "application/json", "X-Tenant-Id": tenant, "X-Source-Channel": "api",
         "X-Request-Id": rid, "X-Correlation-ID": rid}
    if workload:
        h["X-Workload-Id"] = workload
    else:
        h["X-Principal-Id"] = principal
    if method == "POST":
        h["Idempotency-Key"] = rid
        if purpose:
            h["X-Purpose-Context"] = "OPERATIONS"
    if if_match:
        h["If-Match"] = if_match
    data = json.dumps(body).encode() if body is not None else None
    req = urllib.request.Request(B + path, data=data, headers=h, method=method)
    try:
        with urllib.request.urlopen(req, timeout=20) as r:
            raw = r.read()
            return r.status, (json.loads(raw) if raw else None), {k.lower(): v for k, v in r.headers.items()}
    except urllib.error.HTTPError as e:
        raw = e.read()
        try:
            return e.code, json.loads(raw), {k.lower(): v for k, v in e.headers.items()}
        except Exception:
            return e.code, raw.decode(errors="replace"), {k.lower(): v for k, v in e.headers.items()}


def chk(name, got, want):
    global P, F
    if got == want:
        P += 1
        print(f"  PASS  {name} ({got})")
    else:
        F += 1
        print(f"  FAIL  {name} (got {got!r}, want {want!r})")


def code_of(resp):
    return resp[1].get("code") if isinstance(resp[1], dict) else None


def setup(cls, path, material, workloads):
    st, pol, _ = call("POST", "/v1/secret-policies", {"secret_class": cls, "secret_path": path, "created_by_principal_id": ADMIN})
    assert st in (200, 201), (st, pol)
    pid = pol["secret_policy_id"]
    st, ver, hdr = call("POST", f"/v1/secret-policies/{pid}/versions", {
        "tenant_id": TEN, "allowed_workload_ids": workloads, "max_lease_duration_seconds": 300,
        "effective_from": "2026-01-01T00:00:00Z", "created_by_principal_id": ADMIN})
    assert st in (200, 201), (st, ver)
    vid = ver["secret_policy_version_id"]
    st, act, _ = call("POST", f"/v1/secret-policies/{pid}/versions/{vid}/activate",
                      {"activated_by_principal_id": ADMIN}, if_match=hdr.get("etag") or '"v1"')
    assert st == 200 and act["version_status"] == "ACTIVE", (st, act)
    if material is not None:
        st, m, _ = call("POST", f"/v1/secret-policies/{pid}/material",
                        {"material_base64": base64.b64encode(material).decode()})
        assert st == 200, (st, m)
    return pid, vid


print("-- A. secret-paths/status (S3-B3) ---------------------------------")
tok_path = f"zoiko/probe/{S}/integration-token"
tok_pid, _ = setup("INTEGRATION_TOKEN", tok_path, b"probe-token-" + S.encode(), [WL])
st, body, _ = call("GET", f"/v1/secret-paths/status?secret_path={tok_path}&tenant_id={TEN}")
chk("governed path answers 200", st, 200)
print("        body:", json.dumps(body)[:220])
chk("  ... and relays no value", "probe-token" in json.dumps(body), False)
chk("tenant-scoped rule needs tenant_id (global lookup 404)", call("GET", f"/v1/secret-paths/status?secret_path={tok_path}")[0], 404)
chk("ungoverned path answers 404", call("GET", f"/v1/secret-paths/status?secret_path=zoiko/none/{S}")[0], 404)
chk("missing secret_path answers 400", call("GET", "/v1/secret-paths/status")[0], 400)
chk("no vault grant answers 403", call("GET", f"/v1/secret-paths/status?secret_path={tok_path}&tenant_id={TEN}", principal=HR)[0], 403)

print("-- B. sign (WEBHOOK_SIGNING only) ----------------------------------")
key = b"probe-hmac-key-" + S.encode()
sig_path = f"zoiko/probe/{S}/webhook-signing"
setup("WEBHOOK_SIGNING", sig_path, key, [WL])
msg = b"payload-" + S.encode()
sign_body = {"secret_path": sig_path, "requested_by_principal_id": WL, "request_id": "sg-" + S,
             "message_base64": base64.b64encode(msg).decode(), "tenant_id": TEN}
st, body, _ = call("POST", "/v1/secrets/sign", sign_body, workload=WL)
chk("listed workload signs", st, 200)
want = hmac.new(key, msg, hashlib.sha256).hexdigest()
chk("  ... signature is HMAC-SHA256(key, message)", (body or {}).get("signature_hex"), want)
chk("  ... key never in the response", base64.b64encode(key).decode() in json.dumps(body) or key.decode() in json.dumps(body), False)
st, body, _ = call("POST", "/v1/secrets/sign", {**sign_body, "requested_by_principal_id": INTRUDER, "request_id": "sg2-" + S}, workload=INTRUDER)
chk("unlisted workload refused", st, 403)
st, body, _ = call("POST", "/v1/secrets/sign", {**sign_body, "secret_path": tok_path, "request_id": "sg3-" + S}, workload=WL)
chk("non-signing class refused (no signing oracle)", st, 403)
st, body, _ = call("POST", "/v1/secrets/sign", {**sign_body, "algorithm": "MD5", "request_id": "sg4-" + S}, workload=WL)
chk("unsupported algorithm 400", st, 400)

print("-- C. use (PROVIDER_CREDENTIAL / CALLBACK_SECRET only) -------------")
cred = b"provider-bearer-" + S.encode()
use_path = f"zoiko/probe/{S}/provider-credential"
setup("PROVIDER_CREDENTIAL", use_path, cred, [WL])
use_body = {"secret_path": use_path, "requested_by_principal_id": WL, "request_id": "us-" + S, "tenant_id": TEN}
st, body, _ = call("POST", "/v1/secrets/use", use_body, workload=WL)
chk("listed workload gets the provider credential", st, 200)
chk("  ... credential matches what was stored", base64.b64decode((body or {}).get("credential_base64", "")), cred)
st, body, _ = call("POST", "/v1/secrets/use", {**use_body, "secret_path": tok_path, "request_id": "us2-" + S}, workload=WL)
chk("other classes cannot be pulled through use", (st, code_of((st, body))), (403, "not_a_usable_secret"))
st, body, _ = call("POST", "/v1/secrets/use", {**use_body, "requested_by_principal_id": INTRUDER, "request_id": "us3-" + S}, workload=WL)
chk("requester must match the caller identity", (st, code_of((st, body))), (403, "workload_identity_mismatch"))
st, body, _ = call("POST", "/v1/secrets/use", {**use_body, "requested_by_principal_id": INTRUDER, "request_id": "us4-" + S}, workload=INTRUDER)
chk("unlisted workload refused", st, 403)

print("-- D. lease verify + revoke with If-Match ---------------------------")
st, lease, _ = call("POST", "/v1/secrets/broker", {"secret_path": tok_path, "requested_by_principal_id": WL, "tenant_id": TEN, "request_id": "br-" + S}, workload=WL)
chk("broker grants a lease", st, 201 if st == 201 else 200)
lid, token = lease["lease_id"], lease["lease_token"]
st, v, _ = call("POST", f"/v1/secrets/leases/{lid}/verify", {"lease_token": token})
chk("verify: genuine token valid", (st, (v or {}).get("valid")), (200, True))
bad = token[:-4] + ("0000" if not token.endswith("0000") else "1111")
st, v, _ = call("POST", f"/v1/secrets/leases/{lid}/verify", {"lease_token": bad})
print("        tampered verify:", st, json.dumps(v)[:200])
chk("verify: tampered token refused", (st, (v or {}).get("code") if isinstance(v, dict) else None), (400, "invalid_lease_token"))
st, got, hdr = call("GET", f"/v1/secrets/leases/{lid}")
chk("GetLease returns an ETag", hdr.get("etag"), '"v1"')
chk("revoke without If-Match 428", call("POST", f"/v1/secrets/leases/{lid}/revoke", {"revoked_by_principal_id": ADMIN})[0], 428)
chk("revoke with stale If-Match 412", call("POST", f"/v1/secrets/leases/{lid}/revoke", {"revoked_by_principal_id": ADMIN}, if_match='"v7"')[0], 412)
st, r, hdr = call("POST", f"/v1/secrets/leases/{lid}/revoke", {"revoked_by_principal_id": ADMIN}, if_match='"v1"')
chk("revoke with current If-Match", (st, (r or {}).get("transitioned")), (200, True))
chk("  ... answers the new ETag", hdr.get("etag"), '"v2"')
st, r, _ = call("POST", f"/v1/secrets/leases/{lid}/revoke", {"revoked_by_principal_id": ADMIN}, if_match=hdr.get("etag"))
chk("revoke repeat is a no-op", (st, (r or {}).get("transitioned")), (200, False))
st, v, _ = call("POST", f"/v1/secrets/leases/{lid}/verify", {"lease_token": token})
chk("verify after revoke: invalid", (v or {}).get("valid"), False)
chk("no vault grant cannot revoke", call("POST", f"/v1/secrets/leases/{lid}/revoke", {"revoked_by_principal_id": HR}, principal=HR, if_match='"v2"')[0], 403)

print("-- E. shared-secret exceptions + emergency retrieval ----------------")
bg_path = f"zoiko/probe/{S}/break-glass"
bg_val = b"break-glass-value-" + S.encode()
bg_pid, _ = setup("DATABASE_CREDENTIAL", bg_path, bg_val, [WL])
st, e, _ = call("POST", f"/v1/secret-policies/{bg_pid}/emergency-retrieval", {"request_id": "eg0-" + S, "reason": "incident probe"}, principal=COUNSEL)
chk("emergency retrieval without an exception refused", (st, code_of((st, e))), (403, "no_active_exception"))
exp = (datetime.now(timezone.utc) + timedelta(hours=1)).strftime("%Y-%m-%dT%H:%M:%SZ")
exc_body = {"secret_path": bg_path, "reason": "probe incident", "evidence_reference": "INC-" + S, "tenant_id": TEN, "expires_at": exp}
chk("exception with past expiry 400", call("POST", "/v1/shared-secret-exceptions", {**exc_body, "expires_at": "2020-01-01T00:00:00Z"})[0], 400)
chk("exception without evidence 400", call("POST", "/v1/shared-secret-exceptions", {k: v for k, v in exc_body.items() if k != "evidence_reference"})[0], 400)
chk("no vault grant cannot create an exception", call("POST", "/v1/shared-secret-exceptions", exc_body, principal=HR)[0], 403)
chk("exception for another tenant refused", (lambda x: (x[0], code_of(x)))(call("POST", "/v1/shared-secret-exceptions", {**exc_body, "tenant_id": "22222222-2222-2222-2222-222222222222"})), (403, "tenant_scope_mismatch"))
st, exc, hdr = call("POST", "/v1/shared-secret-exceptions", exc_body)
chk("admin creates (approves) the exception", st, 201)
eid = exc["exception_id"]
chk("  ... approver recorded as the creator", exc.get("approved_by_principal_id"), ADMIN)
st, lst, _ = call("GET", f"/v1/shared-secret-exceptions?secret_path={bg_path}")
chk("list shows it", (st, any(x.get("exception_id") == eid for x in (lst or []))), (200, True))
st, e, _ = call("POST", f"/v1/secret-policies/{bg_pid}/emergency-retrieval", {"request_id": "eg1-" + S, "reason": "incident probe"})
chk("approver may not retrieve (two people)", (st, code_of((st, e))), (403, "exception_self_approval"))
chk("retrieval without a reason 400", call("POST", f"/v1/secret-policies/{bg_pid}/emergency-retrieval", {"request_id": "eg2-" + S}, principal=COUNSEL)[0], 400)
st, e, _ = call("POST", f"/v1/secret-policies/{bg_pid}/emergency-retrieval", {"request_id": "eg3-" + S, "reason": "incident probe"}, principal=COUNSEL)
chk("second person retrieves under the exception", st, 200)
mat = (e or {}).get("material_base64") or (e or {}).get("credential_base64") or ""
chk("  ... value matches what was stored", base64.b64decode(mat) if mat else None, bg_val)
print("        response keys:", sorted((e or {}).keys()) if isinstance(e, dict) else e)
chk("exception revoke without If-Match 428", call("POST", f"/v1/shared-secret-exceptions/{eid}/revoke", {})[0], 428)
st, r, _ = call("POST", f"/v1/shared-secret-exceptions/{eid}/revoke", {}, if_match=hdr.get("etag") or '"v1"')
chk("exception revoke with If-Match", st, 200)
chk("  ... status REVOKED", (r or {}).get("status"), "REVOKED")
chk("  ... revoked by the caller", (r or {}).get("revoked_by"), ADMIN)
st, r2, _ = call("POST", f"/v1/shared-secret-exceptions/{eid}/revoke", {}, principal=COUNSEL, if_match='"v2"')
chk("repeat revoke reports already_revoked", (st, (r2 or {}).get("status")), (200, "already_revoked"))
st, lst2, _ = call("GET", f"/v1/shared-secret-exceptions?secret_path={bg_path}")
row = next((x for x in (lst2 or []) if x.get("exception_id") == eid), {})
chk("  ... and keeps the first revoker", (row.get("revoked_by"), row.get("record_version")), (ADMIN, 2))
st, e, _ = call("POST", f"/v1/secret-policies/{bg_pid}/emergency-retrieval", {"request_id": "eg4-" + S, "reason": "incident probe"}, principal=COUNSEL)
chk("retrieval after the exception is revoked refused", (st, code_of((st, e))), (403, "no_active_exception"))
st, aud, _ = call("GET", f"/v1/secrets/audit?secret_path={bg_path}&limit=50")
types = sorted({x.get("event_type") for x in (aud or [])})
chk("audit records the break-glass retrieval", "EMERGENCY_RETRIEVAL" in types, True)
print("        audit event types:", types)
chk("audit holds no value", bg_val.decode() in json.dumps(aud), False)

print(f"\n RESULT: {P} passed, {F} failed")
sys.exit(1 if F else 0)
