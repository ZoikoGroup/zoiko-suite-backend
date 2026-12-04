#!/usr/bin/env node
// Payroll end-to-end harness for the local Docker stack (DEMO DATA).
//
// Drives one payroll run from nothing to an open period close gate, over HTTP only, through
// the same service APIs the Payroll Console uses:
//   workforce (jurisdiction, employee, contract, WFP-01 profile + verified payee)
//   -> payee bank destination (ORG-10, maker-checker) and paying account (treasury, maker-checker)
//   -> run: create, calculate (tax engine), finalize
//   -> promote to a WFP result -> post to the ledger -> recognize liabilities (+ governed waiver)
//   -> NET_PAY instructions: create, validate, two approvals, submit to Banking
//   -> payment-status registration (automatic) -> settlement confirmation -> refresh
//   -> reconciliation run -> certification -> close gate
//
// Nothing is invented silently: every demo value (rule manifest, ledger mapping, liability
// classes, the authority counterparty) is labelled DEMO and must be replaced by owner config.
//
// Prerequisites: seed-demo-rbac.ps1, then seed-payroll-e2e-rbac.sql.
// Credentials are never stored here. Two steps need a signed identity (policy-svc and the
// jurisdiction admin API), so pass the demo operator's login through the environment:
//   E2E_LOGIN_EMAIL, E2E_LOGIN_PASSWORD (the operator, 3333), E2E_CHECKER_EMAIL,
//   E2E_CHECKER_PASSWORD (the second person, 6666), E2E_CLIENT_ID, E2E_CLIENT_SECRET
//
// Usage: node e2e-payroll.mjs [--fresh] [--until <step>]
// State is kept in e2e-payroll.state.json beside this file, so a failed step can be re-run.

import { randomUUID, createHash } from "node:crypto";
import { readFileSync, writeFileSync, existsSync } from "node:fs";
import { fileURLToPath } from "node:url";
import { dirname, join } from "node:path";

const HERE = dirname(fileURLToPath(import.meta.url));
const STATE_FILE = join(HERE, "e2e-payroll.state.json");

const TENANT = "11111111-1111-1111-1111-111111111111";
const ENTITY = "22222222-2222-2222-2222-222222222222";
// Principals. Maker-checker needs four people.
const A = "33333333-3333-3333-3333-333333333333"; // demo operator: preparer, receives the result
const B = "66666666-6666-6666-6666-666666666666"; // demo approver: checker of A's setup, accounting/payment preparer
const C = "77777777-7777-7777-7777-777777777777"; // payroll payment approver 1, recon certifier, waiver
const D = "88888888-8888-8888-8888-888888888888"; // payroll payment approver 2, settlement confirmation

const H = (p) => `http://127.0.0.1:${p}`;
const URL_ = {
  identity: H(8080), jurisdiction: H(8082), employee: H(8108), contracts: H(8109), payroll: H(8110),
  counterparty: H(8124), payee: H(8166), treasury: H(8103), paymentStatus: H(8163),
  filingTracker: H(8204),
};
// Ports that differ per checkout are overridable.
for (const k of Object.keys(URL_)) {
  const env = process.env[`E2E_URL_${k.toUpperCase()}`];
  if (env) URL_[k] = env;
}

const CURRENCY = process.env.E2E_CURRENCY ?? "GBP";
const COUNTRY = process.env.E2E_COUNTRY ?? "GB";
const MONTH = process.env.E2E_MONTH ?? "2026-12";
const [Y, M] = MONTH.split("-").map(Number);
const lastDay = new Date(Date.UTC(Y, M, 0)).getUTCDate();
const PERIOD = { start: `${MONTH}-01`, end: `${MONTH}-${String(lastDay).padStart(2, "0")}`, pay: `${MONTH}-${String(Math.min(28, lastDay)).padStart(2, "0")}` };

const args = process.argv.slice(2);
const fresh = args.includes("--fresh");
const until = args.includes("--until") ? args[args.indexOf("--until") + 1] : null;

let state = !fresh && existsSync(STATE_FILE) ? JSON.parse(readFileSync(STATE_FILE, "utf8")) : { run: randomUUID().slice(0, 8) };
const save = () => writeFileSync(STATE_FILE, JSON.stringify(state, null, 2));

// ── HTTP ───────────────────────────────────────────────────────────────────────
// Signed identity envelopes per principal (only for steps that need one).
const bearers = {};

async function call(method, url, { as = A, body, headers = {}, ok = [200, 201], auth = false } = {}) {
  const h = {
    Accept: "application/json",
    "X-Tenant-Id": TENANT,
    "X-Principal-Id": as,
    "X-Legal-Entity-Id": ENTITY,
    "X-Correlation-ID": randomUUID(),
    ...headers,
  };
  if (method !== "GET") {
    Object.assign(h, {
      "Content-Type": "application/json",
      "X-Request-Id": randomUUID(),
      "X-Source-Channel": "api",
      "X-Purpose-Context": "payroll.e2e.demo",
    });
    if (!h["Idempotency-Key"]) h["Idempotency-Key"] = randomUUID();
  }
  if (auth) {
    if (!bearers[as]) throw new Error(`this step needs a signed identity for ${as}: set E2E_LOGIN_* (operator) / E2E_CHECKER_* (second person)`);
    h.Authorization = `Bearer ${bearers[as]}`;
  }
  const res = await fetch(url, { method, headers: h, body: body === undefined ? undefined : JSON.stringify(body) });
  const text = await res.text();
  let data;
  try { data = text ? JSON.parse(text) : null; } catch { data = text; }
  if (!ok.includes(res.status)) {
    const err = new Error(`${method} ${url} as ${as.slice(0, 8)} -> ${res.status}: ${typeof data === "string" ? data : JSON.stringify(data)}`.slice(0, 900));
    err.status = res.status;
    err.data = data;
    throw err;
  }
  return { status: res.status, data };
}

async function signIn(email, password, principal) {
  const client_id = process.env.E2E_CLIENT_ID ?? "zoiko-console";
  const client_secret = process.env.E2E_CLIENT_SECRET;
  const auth = await fetch(`${URL_.identity}/v1/authenticate`, {
    method: "POST", headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ tenant_id: TENANT, email, password, client_id, client_secret }),
  }).then((r) => r.json());
  const token = auth.access_token ?? auth.bearer_token ?? auth.token;
  if (!token) throw new Error(`login failed for ${principal}`);
  // context/resolve is a write under identity-context's request envelope.
  const ctx = await fetch(`${URL_.identity}/v1/context/resolve`, {
    method: "POST",
    headers: {
      "Content-Type": "application/json", "X-Tenant-Id": TENANT, "X-Principal-Id": principal, "X-Legal-Entity-Id": ENTITY,
      "X-Request-Id": randomUUID(), "X-Correlation-ID": randomUUID(), "X-Source-Channel": "api",
      "X-Source-System": "e2e-payroll", "Idempotency-Key": randomUUID(), "X-Occurred-At": new Date().toISOString(),
    },
    body: JSON.stringify({ bearer_token: token, legal_entity_id: ENTITY }),
  }).then((r) => r.json());
  const jwt = ctx.envelope_jwt;
  if (!jwt) throw new Error(`context resolve returned no envelope: ${JSON.stringify(ctx).slice(0, 300)}`);
  // The signed principal must be the one the harness acts as.
  const sub = JSON.parse(Buffer.from(jwt.split(".")[1], "base64url").toString()).principal_id;
  if (sub && sub !== principal) throw new Error(`the login is principal ${sub}, expected ${principal}`);
  bearers[principal] = jwt;
}

async function login() {
  const env = process.env;
  if (env.E2E_LOGIN_EMAIL && env.E2E_LOGIN_PASSWORD) await signIn(env.E2E_LOGIN_EMAIL, env.E2E_LOGIN_PASSWORD, A);
  if (env.E2E_CHECKER_EMAIL && env.E2E_CHECKER_PASSWORD) await signIn(env.E2E_CHECKER_EMAIL, env.E2E_CHECKER_PASSWORD, B);
}

// ── Steps ──────────────────────────────────────────────────────────────────────
const steps = [];
const step = (name, fn) => steps.push({ name, fn });
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
async function until_(what, fn, { tries = 30, every = 2000 } = {}) {
  for (let i = 0; i < tries; i++) {
    const v = await fn();
    if (v) return v;
    await sleep(every);
  }
  throw new Error(`timed out waiting for ${what}`);
}

step("jurisdiction", async () => {
  // Reuse the country if it is registered; otherwise create it (needs a signed identity).
  const list = await call("GET", `${URL_.jurisdiction}/v1/jurisdictions?jurisdiction_code=${COUNTRY}`, { ok: [200] }).catch(() => ({ data: [] }));
  const items = Array.isArray(list.data) ? list.data : list.data?.items ?? list.data?.jurisdictions ?? [];
  const hit = items.find((j) => j.jurisdiction_code === COUNTRY);
  if (hit) return (state.jurisdictionId = hit.jurisdiction_id);
  const r = await call("POST", `${URL_.jurisdiction}/v1/admin/jurisdictions`, {
    auth: true,
    body: { jurisdiction_code: COUNTRY, jurisdiction_name: COUNTRY, jurisdiction_type: "COUNTRY", authority_type: "NATIONAL", effective_from: "2026-01-01T00:00:00Z" },
  });
  state.jurisdictionId = r.data.jurisdiction_id;
});

step("trust-profile", async () => {
  const P = `${URL_.payroll}/v1/payroll/wfp/source-trust-profiles`;
  let prof = await call("GET", `${P}/by-source/zoiko-payroll`, { ok: [200, 404] });
  if (prof.status === 404) {
    prof = await call("POST", P, { body: { source_system_id: "zoiko-payroll", source_kind: "ZOIKO_PAYROLL", allowed_capabilities: ["WORKER_PROFILE", "PAYROLL_RESULT"] } });
  }
  const p = prof.data;
  if (p.status !== "ACTIVE" && p.state !== "ACTIVE") {
    await call("POST", `${P}/${p.profile_id}/activate`, { body: { expected_version: p.version, certification_ref: "DEMO-CERT-zoiko-payroll" } });
  }
  state.trustProfileId = p.profile_id;
});

step("payee-counterparty", async () => {
  // The worker's payee party. counterparty-management-svc is the party master.
  const r = await call("POST", `${URL_.counterparty}/v1/counterparties`, {
    body: { legal_entity_id: ENTITY, name: `Demo Worker ${state.run}`, counterparty_type: "OTHER", jurisdiction_id: state.jurisdictionId, effective_from: "2026-01-01", created_by: A },
  });
  state.payeeRef = r.data.counterparty_id ?? r.data.id;
});

step("payee-destination", async () => {
  const P = `${URL_.payee}/org10/destinations`;
  // A unique, valid GB IBAN per run: the destination fingerprint must be new.
  const iban = gbIban(state.run);
  const prop = await call("POST", P, {
    as: A,
    body: { LegalEntityID: ENTITY, PartyRef: state.payeeRef, Scope: "DEFAULT", FinancialInstitution: "WESTGB2L", AccountIdentifier: iban, CountryCode: "GB", Currency: CURRENCY, PayeeName: `Demo Worker ${state.run}`, SourceType: "MANUAL_ENTRY" },
  });
  const id = prop.data.DestinationID;
  await call("POST", `${P}/${id}/verify`, { as: B, body: { VerificationMethod: "CALLBACK_CONFIRMED", VerificationEvidenceRef: `DEMO-CALLBACK-${state.run}` } });
  await call("POST", `${P}/${id}/approve`, { as: B, body: {} });
  await call("POST", `${P}/${id}/activate`, { as: B, body: {} });
  state.destinationId = id;
});

step("employee", async () => {
  const r = await call("POST", `${URL_.employee}/v1/employees`, {
    body: { legal_entity_id: ENTITY, first_name: "Demo", last_name: `Worker ${state.run}`, email: `demo.worker.${state.run}@example.invalid`, worker_type: "FULL_TIME", hire_date: "2026-01-01" },
  });
  state.employeeId = r.data.employee_id;
});

step("contract", async () => {
  await call("POST", `${URL_.contracts}/v1/contracts`, {
    body: { legal_entity_id: ENTITY, employee_id: state.employeeId, contract_type: "FULL_TIME", title: "Engineer", base_salary_amount: 4000, currency: CURRENCY, pay_frequency: "MONTHLY", effective_from: "2026-01-01", correlation_id: `e2e-contract-${state.run}` },
  });
});

step("worker-profile", async () => {
  const P = `${URL_.employee}/v1/wfp/worker-financial-profiles`;
  const r = await call("POST", P, {
    as: A,
    body: { worker_id: state.employeeId, assignment_id: "A1", legal_entity_id: ENTITY, source_system_id: "zoiko-payroll", source_version: 1, payroll_jurisdiction_id: state.jurisdictionId, pay_currency: CURRENCY, employment_classification: "EMPLOYEE", payee_ref: state.payeeRef, effective_from: "2026-01-01" },
  });
  const prof = r.data;
  state.profileId = prof.profile_id;
  // The payee is verified by someone other than whoever synced the profile.
  await call("POST", `${P}/${prof.profile_id}/verify-payee`, {
    as: B, body: { expected_version: prof.version, evidence_ref: `DEMO-PAYEE-CHECK-${state.run}`, verification_method: "CALLBACK_CONFIRMED" },
  });
});

step("paying-account", async () => {
  const P = `${URL_.treasury}/v1/treasury/accounts`;
  const r = await call("POST", P, {
    as: A,
    body: { legal_entity_id: ENTITY, account_name: `Demo payroll ${CURRENCY}`, masked_account_number: "****5432", bank_identifier: "WESTGB2L", currency_code: CURRENCY, country: COUNTRY, account_type: "CURRENT", requested_operational_use: "PAYROLL", correlation_id: `e2e-payer-${CURRENCY}` },
  });
  state.payerAccount = r.data.bank_account_id;
  if (!r.data.is_ownership_verified) {
    await call("POST", `${P}/${state.payerAccount}/verify-ownership`, { as: B, body: { verification_method: "BANK_LETTER", evidence_ref: "DEMO-BANK-LETTER" }, ok: [200, 201, 409] });
  }
});

step("signer-limits", async () => {
  // DEMO signatory policy (D04 is the owner's): authority limits in authorization-svc for the two
  // payroll approvers, 0 to 1,000,000 ${CURRENCY}, for payroll run approval on this entity.
  // A limit is proposed by one person and approved by another (authorization-svc maker-checker).
  const AZ = "http://127.0.0.1:8089/v1/admin/authority-limits";
  const existing = (await call("GET", AZ, { auth: true, ok: [200] })).data;
  const list = Array.isArray(existing) ? existing : existing.items ?? existing.data ?? existing.authority_limits ?? [];
  for (const who of [C, D]) {
    const live = list.find((l) => l.principal_id === who && l.authority_type === "PAYROLL_RUN_APPROVE" && ["ACTIVE", "APPROVED"].includes(l.status ?? l.state));
    if (live) continue;
    const made = await call("POST", AZ, {
      as: A, auth: true,
      body: { principal_id: who, authority_type: "PAYROLL_RUN_APPROVE", legal_entity_id: ENTITY, limit_kind: "MONETARY", currency: CURRENCY, lower_limit: "0", upper_limit: "1000000", reason_code: "DEMO_SIGNATORY_POLICY", purpose: "DEMO payroll run approval limit; replace with the owner's signatory policy (D04)" },
      ok: [200, 201, 202],
    });
    const lim = made.data;
    await call("POST", `${AZ}/${lim.authority_limit_id}/approve`, { as: B, auth: true, body: { expected_version: lim.version, reason_code: "DEMO_SIGNATORY_POLICY", purpose: "approve DEMO limit" }, headers: { "If-Match": String(lim.version) } });
  }
});

step("run", async () => {
  const R = `${URL_.payroll}/v1/payroll/runs`;
  const run = await call("POST", R, {
    body: { legal_entity_id: ENTITY, run_number: `E2E-${state.run}`, pay_period_start: PERIOD.start, pay_period_end: PERIOD.end, pay_date: PERIOD.pay, is_shadow_run: false, correlation_id: `e2e-run-${state.run}`, jurisdiction_code: COUNTRY, payment_currency: CURRENCY, payer_account_ref: state.payerAccount },
  });
  state.runId = run.data.run_id;
  await call("POST", `${R}/${state.runId}/calculate`, { body: {} });
  // Two independent signers approve the exact calculation snapshot (neither created nor calculated it).
  const snap = (await call("GET", `${R}/${state.runId}/approvals`)).data;
  for (const who of [C, D]) {
    await call("POST", `${R}/${state.runId}/approval`, {
      as: who, headers: { "Idempotency-Key": `e2e-approve-${state.runId}-${who}` },
      body: { decision: "APPROVE", expected_calculation_hash: snap.calculation_hash, reason: "Checked the register and totals (e2e demo)" },
    });
  }
  state.approvals = (await call("GET", `${R}/${state.runId}/approvals`)).data;
  await call("POST", `${R}/${state.runId}/finalize`, { body: { confirmation_note: "e2e demo" } });
  const done = (await call("GET", `${R}/${state.runId}`)).data;
  state.runTotals = { status: done.status, gross: done.total_gross_pay, tax: done.total_tax_deductions, net: done.total_net_pay, employees: done.employee_count, currency: done.payment_currency };
});

step("promote", async () => {
  const W = `${URL_.payroll}/v1/payroll/wfp`;
  const digest = createHash("sha256").update(`DEMO payroll-tax 2026.1 ${COUNTRY}`).digest("hex");
  const man = await call("POST", `${W}/rule-manifests`, {
    body: { source_system_id: "zoiko-payroll", jurisdiction_id: state.jurisdictionId, manifest_version: "payroll-tax:2026.1", manifest_digest: digest, effective_from: "2026-01-01", evidence_ref: "DEMO-MANIFEST: payroll-tax-svc rule version 2026.1 (uncertified)" },
    ok: [200, 201, 409],
  });
  state.manifestId = man.data?.manifest_id ?? state.manifestId;
  if (!state.manifestId) {
    const m = await call("GET", `${W}/rule-manifests/resolve?source_system_id=zoiko-payroll&jurisdiction_id=${state.jurisdictionId}&as_of=${PERIOD.pay}`);
    state.manifestId = m.data.manifest_id;
  }
  const res = await call("POST", `${W}/results/from-run`, { as: A, body: { payroll_run_id: state.runId, payroll_period_id: MONTH, rule_manifest_id: state.manifestId } });
  state.runRefId = res.data.run_ref_id ?? res.data.run_ref?.run_ref_id;
  state.resultOutcome = res.data.outcome ?? res.data.result?.outcome;
});

step("ledger-setup", async () => {
  // DEMO chart of accounts and tenant-wide mappings for every payroll mapping key. The owner's
  // real chart replaces these. Mappings are tenant-wide because that is what the posting path resolves.
  const GL = "http://127.0.0.1:8098";
  const accounts = [
    ["6100", "DEMO Salaries expense", "EXPENSE"], ["6110", "DEMO Employer payroll costs", "EXPENSE"],
    ["2100", "DEMO Net pay payable", "LIABILITY"], ["2110", "DEMO Employee tax payable", "LIABILITY"],
    ["2120", "DEMO Employee social payable", "LIABILITY"], ["2130", "DEMO Employee pension payable", "LIABILITY"],
    ["2190", "DEMO Other employee deductions payable", "LIABILITY"], ["2140", "DEMO Employer payroll liabilities", "LIABILITY"],
  ];
  for (const [code, name, type] of accounts) {
    await call("POST", `${GL}/v1/chart-of-accounts`, { body: { account_code: code, account_name: name, account_type: type }, ok: [200, 201, 409] });
  }
  const keys = (await call("GET", `${URL_.payroll}/v1/payroll/wfp/accounting/events/mapping-keys`)).data;
  const list = (Array.isArray(keys) ? keys : keys.mapping_keys ?? keys.keys ?? []).map((k) => (typeof k === "string" ? k : k.mapping_key));
  const accountFor = (k) =>
    k === "PAYROLL_GROSS_EXPENSE" ? "6100"
    : k.endsWith("_EXPENSE") ? "6110"
    : k === "PAYROLL_NET_PAY_PAYABLE" ? "2100"
    : k === "PAYROLL_EMPLOYEE_TAX_PAYABLE" ? "2110"
    : k === "PAYROLL_EMPLOYEE_SOCIAL_PAYABLE" ? "2120"
    : k === "PAYROLL_EMPLOYEE_PENSION_PAYABLE" ? "2130"
    : k.startsWith("PAYROLL_EMPLOYEE_") ? "2190"
    : "2140";
  for (const k of list) {
    const cur = await call("GET", `${GL}/v1/account-mappings/${k}/resolve`, { ok: [200, 404, 422] });
    if (cur.status === 200) continue;
    await call("POST", `${GL}/v1/account-mappings`, { body: { mapping_key: k, account_code: accountFor(k) } });
  }
  state.mappingKeys = list.length;
});

step("accounting", async () => {
  // The ledger posting needs the DEMO mapping in general-ledger-svc (seeded separately).
  const P = `${URL_.payroll}/v1/payroll/wfp/accounting/events`;
  const ev = await call("POST", P, { as: B, body: { run_ref_id: state.runRefId } });
  const id = ev.data.bridge_id ?? ev.data.accounting_event_id ?? ev.data.id;
  state.accountingId = id;
  await call("POST", `${P}/${id}/submit`, { as: B, body: { expected_version: ev.data.version ?? 1 } });
  const st = await until_("the payroll journal to be POSTED", async () => {
    const s = await call("GET", `${P}/${id}/posting-status`, { as: B });
    const v = s.data.state ?? s.data.status;
    if (v === "FAILED" || v === "REJECTED") throw new Error(`posting ${v}: ${JSON.stringify(s.data)}`);
    return v === "POSTED" ? s.data : null;
  }, { tries: 30, every: 3000 });
  state.posting = st.state ?? st.status;
});

step("liability-classes", async () => {
  // DEMO liability classes for the deduction components this result actually carries, owed to a
  // DEMO authority counterparty. Not required (so no completeness exception is invented) and with
  // a DEMO due rule: statutory authorities and due dates are owner configuration.
  if (!state.authorityRef) {
    const r = await call("POST", `${URL_.counterparty}/v1/counterparties`, {
      body: { legal_entity_id: ENTITY, name: `DEMO tax authority ${COUNTRY}`, counterparty_type: "REGULATOR", jurisdiction_id: state.jurisdictionId, effective_from: "2026-01-01", created_by: A },
    });
    state.authorityRef = r.data.counterparty_id ?? r.data.id;
  }
  // A liability is owed only to an ACTIVE authority; a second person activates it.
  const auth = (await call("GET", `${URL_.counterparty}/v1/counterparties/${state.authorityRef}`)).data;
  if (auth.status !== "ACTIVE") {
    await call("PUT", `${URL_.counterparty}/v1/counterparties/${state.authorityRef}`, { as: B, body: { status: "ACTIVE" } });
  }
  const res = (await call("GET", `${URL_.payroll}/v1/payroll/wfp/results/${state.runRefId}/components`)).data;
  const comps = Array.isArray(res) ? res : res.components ?? res.items ?? [];
  const typeOf = (kind) => (kind.endsWith("_TAX") ? "TAX" : kind.endsWith("_SOCIAL") ? "SOCIAL" : kind.endsWith("_PENSION") ? "PENSION" : kind.endsWith("_BENEFIT") ? "BENEFIT" : "OTHER");
  const seen = new Set();
  for (const c of comps) {
    const kind = c.component_kind ?? c.kind;
    const code = c.component_code ?? c.code;
    if (!kind || kind === "EARNING" || seen.has(`${kind}:${code}`)) continue;
    seen.add(`${kind}:${code}`);
    await call("POST", `${URL_.payroll}/v1/payroll/wfp/liabilities/classes`, {
      body: { legal_entity_id: ENTITY, component_kind: kind, component_code: code, class_code: `DEMO_${kind}_${code}`.slice(0, 64), liability_type: typeOf(kind), authority_counterparty_id: state.authorityRef, jurisdiction_id: state.jurisdictionId, due_rule_kind: "DAY_OF_FOLLOWING_MONTH", due_rule_value: 22, required: false, rule_ref: "DEMO-NOT-STATUTORY", effective_from: "2026-01-01" },
      ok: [200, 201, 409],
    });
  }
  state.liabilityClasses = [...seen];
});

step("liabilities", async () => {
  const L = `${URL_.payroll}/v1/payroll/wfp/liabilities`;
  await call("POST", `${L}/recognize`, { as: B, body: { run_ref_id: state.runRefId }, ok: [200, 201, 422] });
  const ex = await call("GET", `${L}/exceptions?run_ref_id=${state.runRefId}`, { as: B });
  const open = (Array.isArray(ex.data) ? ex.data : ex.data.data ?? ex.data.items ?? []).filter((e) => (e.state ?? e.status) === "OPEN");
  state.liabilityExceptions = open.map((e) => e.code ?? e.exception_code);
  for (const e of open) {
    if ((e.code ?? e.exception_code) !== "EMPLOYER_LIABILITIES_NOT_COMPUTED") continue;
    await call("POST", `${L}/exceptions/${e.exception_id}/waive`, {
      as: C,
      body: { ...(e.version !== undefined ? { expected_version: e.version } : {}), reason: "Employer liabilities are not computed by payroll-tax-svc; accepted for the demo run pending the owner's employer-contribution rules.", evidence_ref: `DEMO-WAIVER-${state.run}` },
    });
  }
});

step("instructions", async () => {
  const P = `${URL_.payroll}/v1/payroll/wfp/payment-instructions`;
  const created = await call("POST", P, {
    as: B, body: { run_ref_id: state.runRefId, instruction_type: "NET_PAY", worker_id: state.employeeId, payer_account_ref: state.payerAccount, value_date: PERIOD.pay },
  });
  let i = created.data;
  state.instructionId = i.instruction_id;
  // Validate asks policy-svc for the approval threshold, which needs a signed identity.
  i = (await call("POST", `${P}/${i.instruction_id}/validate`, { as: A, auth: true, body: { expected_version: i.version } })).data;
  for (const who of [C, D]) {
    const fp = (await call("GET", `${P}/${i.instruction_id}/approval-fingerprint`, { as: who })).data;
    i = (await call("POST", `${P}/${i.instruction_id}/approve`, { as: who, body: { fingerprint: fp.fingerprint ?? fp } })).data;
  }
  i = (await call("POST", `${P}/${i.instruction_id}/submit`, { as: B, body: { expected_version: i.version } })).data;
  state.instructionState = i.state;
  state.paymentId = i.payment_id ?? null;
});

step("settlement", async () => {
  const P = `${URL_.payroll}/v1/payroll/wfp/payment-instructions`;
  if (!state.paymentId) {
    state.paymentId = await until_("payment-status registration", async () => {
      const i = (await call("GET", `${P}/${state.instructionId}`, { as: B })).data;
      return i.payment_id;
    }, { tries: 20, every: 3000 });
  }
  // In production the provider's callback settles the payment. The demo has no provider, so a
  // second person confirms finality manually with evidence (payment-status refuses its creator).
  await call("POST", `${URL_.paymentStatus}/bnk07/payments/${state.paymentId}/confirm-settlement`, {
    as: D, body: { bank_reference: `DEMO-BANK-${state.run}`, reason: "Demo: no payment provider in the local stack", effective_date: PERIOD.pay, evidence_reference: `DEMO-STATEMENT-${state.run}` },
  });
  await call("POST", `${URL_.payroll}/v1/payroll/wfp/banking-outcomes/${state.instructionId}/refresh`, { as: B, body: {} , ok: [200, 201, 202] });
});

step("filings", async () => {
  // A DEMO statutory filing linked to the run: the close gate stays shut until the authority's
  // acknowledgement is recorded. The type, authority and due date are DEMO values, not a real
  // return; which returns a country requires is configuration in filing-tracker-svc (spec D07).
  const F = `${URL_.filingTracker}/v1/filing-tracker/requirements`;
  const list = (await call("GET", `${F}?legal_entity_id=${ENTITY}&source_type=PAYROLL_RUN&source_ref=${state.runId}`)).data;
  let filing = (list.filing_requirements ?? [])[0];
  if (!filing) {
    filing = (await call("POST", `${F}/`, {
      as: A, body: { legal_entity_id: ENTITY, jurisdiction_id: COUNTRY, filing_authority: "DEMO-AUTHORITY", filing_type: "DEMO_PAYROLL_RETURN",
        period_key: MONTH, due_date: `${MONTH}-28`, source_type: "PAYROLL_RUN", source_ref: state.runId, notes: "DEMO filing for the e2e run" },
    })).data;
  }
  if (filing.status !== "SUBMITTED" && filing.status !== "CONFIRMED") {
    filing = (await call("POST", `${F}/${filing.filing_id}/submit`, { as: A, body: { submission_reference: `DEMO-SUB-${state.run}`, evidence_ref: `DEMO-RECEIPT-${state.run}` } })).data;
  }
  if (filing.status === "SUBMITTED") {
    // The authority's answer is recorded by someone other than the submitter.
    filing = (await call("POST", `${F}/${filing.filing_id}/confirm`, { as: C, body: { confirmation_reference: `DEMO-ACK-${state.run}`, evidence_ref: `DEMO-ACK-EVIDENCE-${state.run}` } })).data;
  }
  state.filing = { id: filing.filing_id, status: filing.status };
});

step("reconciliation", async () => {
  const R = `${URL_.payroll}/v1/payroll/wfp/reconciliation`;
  const posted = (await call("POST", `${R}/runs`, { as: B, body: { run_ref_id: state.runRefId, reperform: false } })).data;
  const run = posted.run ?? posted.recon_run ?? posted;
  state.recon = { id: run.recon_run_id ?? run.run_id, outcome: run.outcome };
  if (state.recon.outcome === "MATCHED") {
    await call("POST", `${R}/runs/${state.recon.id}/certify`, { as: C, body: {} });
    state.recon.certified = true;
  }
  const gate = (await call("GET", `${R}/close-gate?legal_entity_id=${ENTITY}&period_id=${MONTH}`, { as: A })).data;
  state.closeGate = gate;
});

// ── helpers ────────────────────────────────────────────────────────────────────
function gbIban(seed) {
  // GBkk WEST 123456 + 8 digits, with a valid mod-97 check.
  const acct = String(parseInt(createHash("sha256").update(seed).digest("hex").slice(0, 8), 16) % 1e8).padStart(8, "0");
  const bban = `WEST123456${acct}`;
  const num = (bban + "GB00").replace(/[A-Z]/g, (c) => String(c.charCodeAt(0) - 55));
  let mod = 0;
  for (const d of num) mod = (mod * 10 + Number(d)) % 97;
  return `GB${String(98 - mod).padStart(2, "0")}${bban}`;
}

// ── main ───────────────────────────────────────────────────────────────────────
state.done ??= [];
await login();
for (const s of steps) {
  if (state.done.includes(s.name)) { console.log(`- ${s.name} (done)`); continue; }
  process.stdout.write(`> ${s.name} ... `);
  try {
    await s.fn();
    state.done.push(s.name);
    save();
    console.log("ok");
  } catch (e) {
    save();
    console.log("FAILED");
    console.error(e.message);
    process.exit(1);
  }
  if (until && s.name === until) break;
}
const { done, ...summary } = state;
console.log(JSON.stringify(summary, null, 2));
