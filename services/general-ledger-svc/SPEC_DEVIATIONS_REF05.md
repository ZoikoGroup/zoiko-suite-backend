# REF-05 period gate - general-ledger-svc notes

Every posting path asks whether its date may be posted to. Today the answer
comes from financial-close-svc (ACC-14, `GET /v1/close/periods/status`). The
REF-05 cutover moves that authority to accounting-period-svc (`GET
/v1/accounting-periods:resolve?purpose=post`). `PERIOD_GATE_MODE` selects the
phase. financial-close-svc's side of the cutover (phases 1 and 3) is in
`services/financial-close-svc/SPEC_DEVIATIONS_REF05.md`.

## Flags

| Variable | Default | Meaning |
|---|---|---|
| `PERIOD_GATE_MODE` | `off` | `off`: legacy check only. `shadow` (phase 2): accounting-period-svc is asked and compared, never binding. `enforce` (phase 4): its answer is binding. Any other value fails startup. |
| `ACCOUNTING_PERIOD_URL` | `http://accounting-period-svc:8174` | REF-05 base URL. |
| `PERIOD_GATE_SHADOW_TIMEOUT` | `300ms` | Budget of one shadow call. |
| `PERIOD_GATE_ENFORCE_TIMEOUT` | `2s` | Budget of one binding call. Running out refuses the posting (503). |

## Phase 2: `shadow`

`internal/periodgate/shadow.go`. Returns exactly the legacy result; the REF-05
call runs concurrently, bounded (64 in flight, a 5-failure / 10s breaker), and is
only counted (`gl_period_gate_comparisons_total{legacy,gate,agree}`) and logged
on disagreement. Every legacy refusal (soft close, close review, hard close,
locked) counts as `locked`; only a failed check is `unavailable`.

## Phase 4: `enforce`

`internal/periodgate/enforce.go`. Each dated check asks both services at once
and returns the **stricter** answer:

| accounting-period-svc says | GL treats it as |
|---|---|
| `posting_allowed: true` (OPEN; REOPEN_AUTHORIZED in scope and window) | no objection |
| SOFT_CLOSED | soft-close override required (GL's authorized override with a reason) |
| any other block (HARD_CLOSED, RECLOSED, reopen expired / out of scope, unknown state) | period closed: 412 `period_locked` |
| 404 `PERIOD_NOT_FOUND` | 412 `period_not_registered` |
| 409 `RULE_AMBIGUOUS` | 409 `period_ambiguous` |
| timeout, transport error, 5xx, 401/422, bad body, breaker open, panic | 503 `period_authority_unavailable` |

Order, least to most strict: allowed < override required < close journals
only < could not confirm < not registered / ambiguous < closed. A definitive
refusal is reported over "could not confirm" so a caller is not told to retry
a posting a closed period will always refuse.

Decisions and deviations:

1. **The legacy answer stays in the decision.** REF-05 has one SOFT_CLOSED
   state; ACC-14 distinguishes SOFT_CLOSE (authorized override) from
   CLOSE_REVIEW (designated close journals only). Taking the stricter answer
   keeps both rules. Consequence: financial-close-svc remains a dependency of
   posting until a later phase retires the legacy check.
2. **REF-05's soft-close exception is GL's override.** REF-05 allows a
   SOFT_CLOSED posting "only with the soft-close exception". GL does not send
   the exception assertion to REF-05; it enforces it itself with the existing
   override (non-empty reason + `GL_SOFT_CLOSE_POSTING_OVERRIDE` authorization).
3. **Unregistered dates are refused.** No period in accounting-period-svc for
   the entity and posting date means no posting, never a default OPEN. This
   closes the long-standing fail-open of the legacy check, which answers an
   unregistered close period OPEN.
4. **Undated checks are refused.** REF-05 resolves by date. The undated
   `CheckPeriodOpen` returns `ErrPostingDateRequired` (500
   `period_check_undated`: a code defect, not a transient). The two posting
   paths that still used it (posting-execution replay and its commit) now pass
   the posting date (replay: `posting_date`, else `document_date`, as the first
   attempt does).
5. **No retries inside the gate.** A failed call refuses with 503 and the
   caller retries. The breaker makes a dead REF-05 fail fast (refuse) instead
   of costing every posting the full timeout.
6. **Drift stays visible.** The shadow comparison keeps being recorded in
   enforce mode, and `gl_period_gate_enforced_total{outcome,by}` says which
   answer decided (`gate`, `legacy`, `both`, `none`).
7. **Kernel postings.** The accounting kernel's period gate maps the new
   refusals to `PERIOD_NOT_REGISTERED` / `PERIOD_AMBIGUOUS`, and "could not
   confirm" to `PERIOD_SERVICE_UNAVAILABLE`. It also now maps close review to
   `PERIOD_CLOSED`; before, close review fell through to
   `PERIOD_SERVICE_UNAVAILABLE`, telling callers to retry a definite refusal.

## Switching to `enforce` (per environment)

Enforcement refuses every posting whose date has no REF-05 period, so it is
switched on only when the shadow says it is safe:

1. **Materialize periods.** For every legal entity that posts, an active
   fiscal calendar (fiscal-calendar-svc) and materialized periods
   (`POST /v1/accounting-periods:materialize`) covering every date that will be
   posted to, including the next fiscal year before it starts and any back
   dates still open for posting.
2. **Bring REF-05 state in line.** financial-close-svc in
   `PERIOD_SERVICE_MIRROR=on` or `authoritative`, and every already-closed
   period replayed (`tools/period-backfill`).
3. **Shadow clean over a full close cycle.** With `PERIOD_GATE_MODE=shadow`:
   zero `gl_period_gate_comparisons_total{gate="not_found"}`, zero
   `{gate="ambiguous"}`, zero `{agree="false"}`, and shadow errors at a rate
   the business accepts as refusals.
4. **Grant.** accounting-period-svc must accept GL's resolve call for every
   tenant (it is a read; no `PERIOD_STATE_COMMAND` needed).
5. Set `PERIOD_GATE_MODE=enforce`. **Rollback** is setting it back to `shadow`;
   nothing is stored by the gate.

Alerts after the switch: `gl_period_gate_enforced_total{outcome="refused",by="gate"}`
rising (REF-05 refusing what ACC-14 allows), and any
`period_not_registered` / `period_authority_unavailable` responses.

## An unregistered period is not open (2026-11-28)

financial-close-svc's `GET /v1/close/periods/status` answered a period it had no
record of `200 OPEN` — the one fail-open answer to a security question in the
estate (audit #1: a typo'd period, an old year or the wrong entity posted
freely; REF-05: no silent fallback). It now answers `UNREGISTERED` in
`close_status`, `period_state` and `posting_policy`. Callers:

- general-ledger-svc maps it to `period_not_registered` (412), as its REF-05
  enforce mode already did; this brings that behaviour to the legacy gate.
- bank-reconciliation-svc, asset-management-svc, inventory-management-svc and
  project-accounting-svc refuse it as a locked period (`ErrPeriodNotRegistered`,
  matched by `errors.Is` as `ErrPeriodLocked`, own message). They also treated a
  404 as "open" (the bug audit #1 fixed only in GL) and anything other than
  LOCKED/CLOSED as open; now a 404 is a misrouted call and any status other than
  OPEN, LOCKED/CLOSED or UNREGISTERED fails closed.

**Behaviour change:** posting requires the fiscal period to be registered in
financial-close-svc (or REF-05 once authoritative). An environment that posted
into periods nobody registered now gets `period_not_registered` until they are.
