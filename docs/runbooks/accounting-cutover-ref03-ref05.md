# Runbook: accounting cutovers — REF-03 exchange rates and REF-05 period authority

Owner: Accounting & Record-to-Report (general-ledger-svc, financial-close-svc, treasury-svc).
Structure per the Operational Runbook standard: every step states trigger, scope, authority, preconditions, safe
actions, forbidden actions, evidence, reconciliation and exit criteria. Run one environment at a time
(dev → staging → production) and one cutover step at a time; never two steps in one change window.

Background and the code behind each flag: general-ledger-svc `SPEC_DEVIATIONS_REF03.md`, `SPEC_DEVIATIONS_REF05.md`;
financial-close-svc `SPEC_DEVIATIONS_REF05.md`; treasury-svc `SPEC_DEVIATIONS.md` (A37).

## 0. Preconditions for both cutovers (once per environment)

| Item | Check |
|---|---|
| Evidence signing keys | general-ledger-svc `SNAPSHOT_SIGNING_KEYS` and financial-close-svc `CLOSE_SIGNING_KEYS` set (ECDSA P-256, PEM from the secret store or `gcpkms://`). Startup log: `balance snapshots are signed` / `close evidence is signed`, algorithm `ES256`. An HMAC key signs only with `ENV=local`. |
| Kernel period seal | financial-close-svc `KERNEL_PERIOD_SEAL_MODE=enforce` (the default). Required before REF-05 is authoritative; the service refuses to start otherwise. |
| Periods registered | Every period that will be posted into is registered (financial-close-svc, then REF-05). An unregistered period is refused (`period_not_registered`) on every path. |
| Grants | Closing principals hold `GL_PERIOD_SEAL`, `GL_PERIOD_REOPEN`, `GL_TRIAL_BALANCE_VALIDATE` in general-ledger-svc. |

## 1. REF-03 exchange rates (general-ledger-svc and treasury-svc)

### 1a. Shadow — `FX_RATE_SOURCE_MODE=shadow` (general-ledger-svc only)

- **Trigger:** REF-03 holds approved rates for the environment's currency pairs.
- **Scope:** general-ledger-svc reads; no conversion changes.
- **Authority:** service owner; change ticket.
- **Preconditions:** `TENANT_REGISTRY_URL` reachable; for mTLS, `TENANT_REGISTRY_MTLS_URL` +
  `MTLS_BOOTSTRAP_TOKEN_PATH` set and the service in the registry's `MTLS_ALLOWED_CLIENTS` (startup fails if the
  identity cannot be provisioned).
- **Safe actions:** set the flag, redeploy, watch `gl_fx_rate_shadow_comparisons_total{agree}`,
  `gl_fx_rate_shadow_skipped_total{reason}`, `gl_fx_rate_shadow_seconds`.
- **Forbidden:** acting on a disagreement by editing either rate store directly.
- **Evidence:** a week of comparison counts; the list of disagreeing pairs with a decision for each.
- **Reconciliation:** every `agree="false"` pair is explained (mapping per `internal/ref03`, source, or a genuine
  difference resolved in REF-03 through its approval flow).
- **Exit:** disagreements are zero or each one accepted in writing; skipped reasons understood.
- **Back out:** set `off` (read-only step, nothing to unwind).

### 1b. Migrate GL rates into REF-03 — `cmd/fx-rate-migration`

- **Trigger:** 1a exit met.
- **Scope:** writes to REF-03 only; GL unchanged.
- **Authority:** maker (FX rate operator) and a different checker (`FX_RATE_SET_APPROVE`); change ticket as
  `--evidence-ref`.
- **Preconditions:** every GL source mapped (`--source NAME=CLASS`).
- **Safe actions:** dry run first (default), review the report; then `--apply --evidence-ref <ticket>`; re-run is
  idempotent. Use `--strict` in automation (exit 2 if anything is left unmigrated).
- **Forbidden:** migrating a hand-keyed GL override (`gl_override_excluded`) — re-ingest it as a manual exception
  with evidence; forcing past `conflict_*` findings.
- **Evidence:** the dry-run and apply reports (`--report`), the checker's approvals in REF-03.
- **Reconciliation:** every reported finding has an owner and an outcome; a second dry run reports nothing to do.
- **Exit:** clean dry run.

### 1c. Registry — `FX_RATE_SOURCE_MODE=registry` (general-ledger-svc, then treasury-svc)

- **Trigger:** 1b exit met; shadow still agreeing.
- **Scope:** REF-03 becomes the only rate source; GL's and treasury's own rate stores take no new rates
  (409 `fx_rates_owned_by_ref03`).
- **Authority:** controller sign-off.
- **Preconditions:** `FX_RATE_MAX_AGE_DAYS` (treasury) and the registry timeout agreed.
- **Safe actions:** switch general-ledger-svc, observe a full posting day, then treasury-svc.
- **Forbidden:** switching both services in one window; falling back to a local rate when REF-03 has none
  (the posting is refused, by design).
- **Evidence:** first-day postings with their `RateRef` (REF-03 rate set id) on the FX basis.
- **Reconciliation:** revaluation run on the new source reproduces the expected figures.
- **Exit:** a period closed end to end on REF-03 rates.
- **Back out:** set `shadow`. Postings already made keep their REF-03 rate references; do not rewrite them.

## 2. REF-05 period authority (financial-close-svc and general-ledger-svc)

### 2a. Mirror — financial-close-svc `PERIOD_SERVICE_MIRROR=on`

- **Trigger:** accounting-period-svc and fiscal-calendar-svc deployed, periods registered there.
- **Scope:** close transitions are mirrored to REF-05 best-effort; financial-close-svc still decides.
- **Safe actions:** watch `close_period_mirror_total{command,outcome}` and `close_period_mirror_failures_total{reason}`.
- **Forbidden:** closing a period directly in accounting-period-svc (it is not sealed in the ledger).
- **Evidence / reconciliation:** periods in step in both services (states compared per entity).
- **Exit:** a full close cycle mirrored with no failures.

### 2b. GL shadow — general-ledger-svc `PERIOD_GATE_MODE=shadow`

- **Scope:** GL compares the legacy answer with REF-05's; the legacy answer still decides.
- **Safe actions:** watch `gl_period_gate_comparisons_total{legacy,gate,agree}`, `gl_period_gate_shadow_skipped_total`.
- **Exit:** disagreements zero or explained over a full close cycle.

### 2c. Authoritative — financial-close-svc `PERIOD_SERVICE_MIRROR=authoritative`

- **Preconditions:** `KERNEL_PERIOD_SEAL_MODE=enforce` (startup refuses otherwise); REF-05 highly available — it is
  now a hard dependency of closing and reopening (409 `period_authority_refused`, 503 `period_authority_unavailable`).
- **Forbidden:** reopening beyond the 72h maximum window.
- **Exit:** a close and a governed reopen performed with REF-05 deciding.
- **Back out:** set `on`. Periods closed while authoritative are already in step.

### 2d. GL enforce — general-ledger-svc `PERIOD_GATE_MODE=enforce`

- **Scope:** the stricter of the legacy and REF-05 answers decides every posting; REF-05 404 → `period_not_registered`.
- **Safe actions:** watch `gl_period_gate_enforced_total{outcome,by}`.
- **Forbidden:** turning it off to let a posting through — register or reopen the period instead.
- **Exit:** a full period posted and closed under enforce.

## 3. During any step: a posting or close is refused

Never bypass a control to clear it. Read the error code (`period_not_registered`, `period_locked`,
`trial_balance_mismatch`, `SIGNING_UNAVAILABLE`, `fx_rates_owned_by_ref03`), fix the cause (register the period,
reopen under authority, recompile and validate the trial balance, restore KMS), and retry: every command is
idempotent. A posting that was made is corrected by reversal, never by editing the ledger.
