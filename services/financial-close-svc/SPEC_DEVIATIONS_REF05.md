# REF-05 cutover, phases 1 and 3 - financial-close-svc notes

Scope: phase 1 (`PERIOD_SERVICE_MIRROR=on`) keeps financial-close-svc (ACC-14)
AUTHORITATIVE for period state and adds (a) the provenance endpoint REF-05 calls
back and (b) a best-effort dual-write mirror of soft close / hard close / reopen
into accounting-period-svc (REF-05). Phase 3 (`PERIOD_SERVICE_MIRROR=authoritative`)
makes REF-05 the authority: see "Phase 3" below. Nothing here changes live
behaviour with the defaults. `GetPeriodStatus` still answers OPEN for an
unregistered period; phase 4 (general-ledger-svc `PERIOD_GATE_MODE=enforce`)
closes that gap on the posting side, by refusing any date accounting-period-svc
has no period for. See `services/general-ledger-svc/SPEC_DEVIATIONS_REF05.md`.

## Flags (all default to the safe state)

| Variable | Default | Meaning |
|---|---|---|
| `PERIOD_SERVICE_MIRROR` | `off` | `on` enables the mirror and the replay endpoint (phase 1). `authoritative` additionally makes REF-05 decide every close step (phase 3). Any other value is treated as `off` (and logged). |
| `ACCOUNTING_PERIOD_URL` | `http://accounting-period-svc:8174` | REF-05 base URL. |
| `PERIOD_MIRROR_REOPEN_WINDOW` | `24h` | Fallback `expires_at` (now + this) for an AUTHORIZE_REOPEN with no approved window. ACC-14 reopens always carry `reopen_until`, which is used instead. Clamped to 72h (REF-05 `REOPEN_MAX_WINDOW` default); unparseable or <= 0 -> 24h. Logged at startup when adjusted. |
| `WORKFLOW_REF_CALLERS` | `accounting-period-svc` | Comma list of `X-Workload-Id` values allowed to call `GET /v1/close/workflow-refs/{ref}`. Empty list refuses everyone. |

## Decisions and deviations

1. **Who "requests" which step (SoD).** REF-05 refuses a HARD_CLOSE or
   AUTHORIZE_REOPEN requested by the same actor that requested the soft close.
   *Revised:* ACC-14 now has separate soft-close, close-review and hard-close
   steps, so each REF-05 step is requested by the human who performed it. The
   soft close is mirrored when it happens (`X-Principal-Id` = the soft-closer);
   the HARD_CLOSE is the certifier's. A hard close whose REF-05 period is still
   OPEN (an earlier mirror failed) sends the SOFT_CLOSE as the *recorded*
   soft-closer from `period_state_transitions`; only a pre-state-machine period
   with no recorded soft-closer falls back to the workload. ACC-14's hard close
   now also refuses a certifier who soft-closed, so the two authorities enforce
   the same rule. Each human who performs a step needs REF-05's
   `PERIOD_STATE_COMMAND` (the "REF-04/05 Period Maker/Checker" roles).
2. **Prerequisite grants.** REF-05 authorizes `PERIOD_STATE_COMMAND` on the actor
   of every command: every human who soft-closes, hard-closes, approves a reopen
   or replays needs that grant in authorization-svc, or the step fails closed
   (counted as `forbidden`; in phase 3 the command itself is refused). The
   workload `financial-close-svc` needs it only for pre-state-machine periods
   with no recorded soft-closer.
3. **Reopen window.** The AUTHORIZE_REOPEN `expires_at` is the approved
   `reopen_until` of the ACC-14 reopen request, so both authorities close the
   window at the same instant. ACC-14 allows up to 30 days; REF-05 refuses past
   its `REOPEN_MAX_WINDOW` (72h). In phase 1 the mirrored window is clamped to
   72h (logged; the shadow gate then reports the remainder as a disagreement).
   In phase 3 a reopen request past 72h is refused up front with 400
   `invalid_reopen_window`, since REF-05 could never authorize it.
3a. **Reopen scope.** The reopen is mirrored with `reopen_scope: {}` = the entire
   period (REF-05 requires book/module scope to equal the period's own; an empty
   scope only matches entity-wide periods - a scoped period fails with
   `context_invalid`/`rejected`). ACC-14 has no scoped reopen, so none is invented.
4. **Period lookup.** REF-05 periods are found with
   `GET /v1/accounting-periods:resolve?legal_entity_id=&date=<UTC date of the legacy
   period_start>&purpose=read`. No book/module scope is sent. `PERIOD_NOT_FOUND`
   (404) or ambiguous (409) records a failure and stops. The legacy period is not
   cross-checked against REF-05's start/end (resolve does not return them); a
   calendar mismatch between the two services would mirror the wrong period.
5. **Legacy lock after a mirrored reopen = RECLOSE.** If REF-05 is
   `REOPEN_AUTHORIZED` when the legacy period is locked again, the mirror sends
   RECLOSE (requested by the human principal) instead of soft/hard close. If
   REF-05 is already HARD_CLOSED/RECLOSED the lock is a no-op (idempotent).
   A reopen when REF-05 is OPEN/SOFT_CLOSED cannot be mirrored (no such
   transition) and is recorded as failure `state_mismatch`.
6. **Refs are written first and kept.** A `close_workflow_refs` row (APPROVED) is
   committed in its own transaction *before* each REF-05 command, because REF-05
   calls back to verify it. If the command then fails the row stays (append-only;
   deleting a record of a decision that was presented is worse than keeping it). A
   retry creates a *new* ref; REF-05's own state, not the ref table, decides what
   is still to do. Idempotency-Key = `close-mirror-<ref_id>`.
7. **control_snapshot_ref.** `sha256(hex)` of the canonical JSON
   `{"v":1,"fiscal_period_id","command","evidence_document_id","readiness":{"is_ready","blocking_issues":[sorted]}|null}`
   (`internal/periodmirror/snapshot.go`; also in migration 000015). For a live
   lock the readiness is the (empty) blocking-issue list that passed the lock; for
   a *replay* it is recomputed at replay time (so a replay hash can differ from
   what a live close would have produced if readiness changed since); for a reopen
   it is `null`. If readiness cannot be computed during a replay the action is
   `failed: readiness_unavailable` and nothing is sent.
8. **Failed close evidence.** If the local lock succeeds but the close-evidence
   write fails (the existing 500 `evidence_not_recorded` path) the mirror is NOT
   run: that close is flagged "not evidenced". Use the replay endpoint once fixed.
9. **Mirror runs synchronously, bounded.** After the local lock/reopen, before the
   response, under a total deadline of 5s (3s per request), detached from the
   caller's cancellation. A hung REF-05 can therefore add up to ~5s to a lock/
   reopen response when the mirror is ON (never when off). The HTTP server
   WriteTimeout is 15s. Failures are logged at error level and counted; the
   local result is never changed. A panic in the mirror is recovered.
10. **Replay endpoint always answers 200 with per-action outcomes** (`applied` |
    `skipped` | `failed`, plus an additive `reason` on failures) - a REF-05 failure
    is NOT an HTTP error, so callers must inspect `actions`. Legacy `OPEN` => 200 with
    `actions: []`. 409 `period_mirror_disabled` when the mirror is off. It authorizes
    as `PERIOD_CLOSE_INITIATE` (same as lock). `Idempotency-Key` is required but not
    stored: idempotence comes from REF-05 state (a second run reports `skipped`).
    The response field is spelled `legacy_state` and carries the ACC-14 state.
    Replay reads the ACC-14 state: SOFT_CLOSE / CLOSE_REVIEW (and legacy CLOSED)
    mirror a soft close; HARD_CLOSED / RECLOSED (and legacy LOCKED) soft + hard
    close. Every step is requested by the principal recorded for it in
    `period_state_transitions`, not by the operator replaying; the replaying
    principal stands in only when no certifier was recorded. AUTHORIZED_REOPEN is
    refused 422 `replay_unsupported_state` (reclose, then replay). It previously
    matched only the legacy values, so every ACC-14 period failed with
    `unknown_legacy_state`.
11. **A REJECTED ref** is served as 200 with `"status":"REJECTED"` (never APPROVED);
    nothing creates REJECTED rows yet. REF-05 treats any non-APPROVED as
    `SOURCE_UNVERIFIED`.

## Phase 3: `PERIOD_SERVICE_MIRROR=authoritative`

REF-05 decides; ACC-14 follows. Each step is commanded in REF-05 *before* the
local transition, and the local transition happens only if REF-05 accepted it:

| ACC-14 command | REF-05 first | On refusal / no answer |
|---|---|---|
| `POST .../soft-close` | SOFT_CLOSE as the soft-closer | period stays OPEN |
| `POST .../hard-close` (`/lock`) | any missing SOFT_CLOSE (as the recorded soft-closer), then HARD_CLOSE (or RECLOSE) as the certifier | period stays in CLOSE_REVIEW; no close evidence; the kernel seal is lifted again |
| `POST /v1/close/reopen-requests/{id}/approve` | AUTHORIZE_REOPEN as the approver, `expires_at` = `reopen_until` | request stays pending; period stays closed; the kernel seal is untouched |

- **Verdict.** A command is accepted only when every REF-05 step reports
  `applied` or `skipped` (already in place). A refusal (forbidden, SoD,
  invalid transition, version conflict, source unverified, period not found,
  ...) answers **409 `period_authority_refused`**. Failing to reach a decision
  (unreachable, timeout, 5xx, bad response, ref store, readiness unavailable)
  answers **503 `period_authority_unavailable`**. No results, or a panic in the
  call, is treated as unavailable, never as acceptance.
- **Retries converge.** If REF-05 accepted but the local commit then failed, the
  retry finds the step already in place in REF-05 (`skipped`) and completes the
  local transition. The reverse (local ahead of REF-05) cannot happen in this mode.
- **Close review** and **reject reopen** have no REF-05 counterpart and are not
  sent there.
- The post-hoc mirror hooks do nothing in this mode (no double commands).
- **Rollback** to `on` is a flag change: the local transition again happens first
  and REF-05 is mirrored best-effort. Periods closed while authoritative are
  already in step in both services.

## Hard close fences in-flight postings (audit #9, 2026-11-28)

ACC-15 negative path 2, "posting races close transition", and ACC-04 #4,
"closed period race during commit", must be blocked. GL's period checks
(legacy close status, REF-05 in `PERIOD_GATE_MODE=enforce`) are remote reads
made before the posting transaction, so on their own a period can close between
the read and the commit. The fence is the kernel period seal: every GL ledger
writer (journal finalize, reversal, kernel posting, system journal) calls
`assertPeriodOpen` inside its transaction, taking the period's advisory lock
shared, and `POST /v1/period-seals` takes it exclusively. A close therefore
waits for postings in flight, and every later posting sees the seal and is
refused (`period_locked`).

The close seals the period before it compiles the trial balance, but only with
`KERNEL_PERIOD_SEAL_MODE=enforce`, which defaulted to `off`. Now:

- `KERNEL_PERIOD_SEAL_MODE` defaults to **`enforce`**; `off` is an explicit
  opt-out, logged at startup as reopening the race.
- `PERIOD_SERVICE_MIRROR=authoritative` with `KERNEL_PERIOD_SEAL_MODE=off`
  refuses to start (`config.Load` error).
- docker-compose, `.env.example` and `tools/gak-rollout/README.md` follow.

A close now needs GL's `POST /v1/period-seals` to succeed (`GL_PERIOD_SEAL`
for the closing principal; `GL_PERIOD_REOPEN` for reopen); if it cannot, the
close fails closed (503 `close_failed`). A period hard-closed directly in
accounting-period-svc, bypassing this service, is not sealed in GL; closes go
through financial-close-svc. Once REF-05 has accepted a close, a later local
failure keeps the seal (B30, tracker PC-01). A replay of an APPROVED workflow ref
straight to REF-05 is tracker XC-14.

Tests: `internal/config/config_kernel_test.go`
(`TestKernelCloseFlags`, `TestAuthoritativePeriodsRequireTheKernelSeal`); the
seal/posting serialization itself is covered by GL's store suite.

## Known risks

- The workflow-ref endpoint is a GET. Under the default `write-strict` envelope
  enforcement it is admitted without request-id/correlation/source-channel; if the
  deployment sets `ZS_ENVELOPE_ENFORCEMENT=strict`, REF-05's callback (which sends
  only `X-Tenant-Id` and `X-Workload-Id`) would be refused 400/401 and every mirrored
  command would fail closed `source_unverified`. `contract.go` is generated, so this
  was not changed here.
- The callback is authenticated only by the `X-Workload-Id` header (no mTLS in this
  path), the same trust model as the rest of the internal estate.
- Unit tests run against an `httptest` stub written from REF-05's code and
  openapi. Phase 1 was also run end to end against real accounting-period-svc,
  fiscal-calendar-svc, authorization-svc and general-ledger-svc instances
  (soft close and hard close attributed to different humans, GL shadow gate in
  agreement). In phase 3, REF-05 availability becomes a hard dependency of
  closing and reopening a period.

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
