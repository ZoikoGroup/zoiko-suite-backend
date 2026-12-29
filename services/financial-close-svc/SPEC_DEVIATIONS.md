# Spec deviations — financial-close-svc (ZS-SVC-B-001)

Governing document: ZS-SVC-B-001, *Accounting & Record-to-Report Detailed
Service Specifications* (ACC-01 through ACC-18), sections 9–13 (ACC-06 to
ACC-10), 17 (ACC-14), 20 (ACC-17), 21 (ACC-18) and the shared §2 invariants,
§22 command/error contract and §23 event baseline. The extracted working copy
is `scratch/accounting_r2r_spec.txt`. This is the first deviation register
for these capabilities; `SPEC_DEVIATIONS_REF05.md` covers only the REF-05
period-mirror cutover and is unchanged.

Scope: ACC-06, -07, -08, -09, -10, -14, -17 and -18 against the real handlers
(`internal/handler/handler.go`, `period_close.go`, `period_mirror.go`), the
store, the GL/subledger clients and migrations 000001–000021. ACC-16 is in
this service too but outside this survey; where a finding applies to it as
well, that is noted.

Cross-reference: the brief for this survey described the ACC-17 ↔
migration-integrity-svc boundary as risk-register item R15. In
`docs/ZoikoSuite Domain Ownership.md`, R15 is "Chart of accounts entity
missing". The boundary itself is recorded in
`services/migration-integrity-svc/SPEC_DEVIATIONS.md` A1/A3/A4.

Verification (2026-10-24): `go build ./...`, `go vet ./...`,
`go vet -tags=integration ./...`, `go test ./... -count=1` and
`go test -tags=integration ./... -count=1` were all run against a fresh,
disposable `postgres:16-alpine` container (database `financial_close_test`,
migrations 000001–000021 applied from empty by the suites). All packages
passed. 45 store tests ran against the database, none skipped. The only
skips are the REF-05 mirror handler tests, which already carry a deliberate
`t.Skip` ("REF-05 mirror rebase pending") and were not touched. Migration
000021 was also checked by hand: `psql --single-transaction -v
ON_ERROR_STOP=1` applied 000001–000021 to an empty database, ran 000021 down
and up again, and then attempted each new guard (results under B1, B2 and
B4). No shared development database was used.

Update (2026-10-24, A13 pass): closes A13, a severe defect found while
tracing A4. Every financial-close-svc posting to general-ledger-svc was
refused. Migration 000022 is added; the scope is now migrations
000001–000022. Verification is under A13.

Update (2026-10-26, A4 pass): closes A4. general-ledger-svc migration 000018
adds `journal_headers.close_journal_designation` and the separate
`GL_CLOSE_REVIEW_POSTING` action (registered by access-control-svc migration
000019); this service now sends the designation on ACC-07/08 recognition and
termination and the existing SOFT_CLOSE override only during SOFT_CLOSE.
A5 remains open and now records the new GL column a future DB-level guard must
consult. Verification is under A4; the full plain and integration-tagged
suites were re-run against a fresh disposable `postgres:16` container.

Update (2026-11-03, A11 pass): closes A11's accrual (B10), prepayment (B11)
and allocation-rule (B12) lifecycle slices, and corrects a real bug found
while doing so — `transitionWithClaim` never refreshed the caller's struct
after a genuinely new, successful transition, only on replay (see the
correction note under B11/B12). Every claim-chain test in this pass was run
with `TEST_DATABASE_URL` pointed at a real, disposable Postgres instance so
it could not silently skip; the full `internal/store` `-tags=integration`
suite was re-run the same way afterward.

Update (2026-11-05, ACC-06 governance pass): narrows A1. The exception
lifecycle, certification/rejection, maker-checker and the three missing
queries are implemented by migration 000025; the asynchronous
Planned/Running/Reperformed state model remains open. The plain and
integration-tagged suites were re-run against a fresh embedded Postgres 16
(migrations 000001–000025 applied from empty); every package passed and the
store integration tests ran rather than skipping.

## Verified controls

Checked against code and schema, not comments:

- **ACC-14 state machine and reopen governance.** OPEN → SOFT_CLOSE →
  CLOSE_REVIEW → HARD_CLOSED → AUTHORIZED_REOPEN → RECLOSED. Each transition
  re-reads the period `FOR UPDATE` and writes an append-only
  `period_state_transitions` row in the same transaction. The one-step reopen
  is retired (410). A reopen needs a request plus a different principal's
  approval; that is checked in the handler, the store and the
  `period_reopen_requests_independent_decision` CHECK. The reopen window is
  bounded (30 days). A reclose accepts only control runs and bank
  reconciliations performed after the reopen. Readiness fails closed on any
  dependency error. The close's reliance manifest is hashed and HMAC-signed
  with `CLOSE_SIGNING_KEY`. The period is now also guarded at the data layer
  (B4).
- **Close gate.** The AR and AP subledger controls are a baseline that cannot
  be removed. Waiving a bank account needs its own permission
  (`PERIOD_CLOSE_EXCLUSION_APPROVE`) and a reason. The latest run of every
  required control must be `MATCHED`, and an `EXCEPTION` blocks the close.
- **Posting refusal in general-ledger-svc.** GL calls
  `GET /v1/close/periods/status` before every journal create, post and
  reverse, and fails closed when this service is unreachable. A period nobody
  registered answers OPEN; that is deliberate and documented in
  `GetPeriodStatus`. A5 covers what this does not do.
- **ACC-07/08 replay safety.** Recognition is unique per (schedule, period),
  and GL dedups on the `schedule:period` correlation id. A reversal is unique
  per recognition instance. Termination requires an explicit final-balance
  treatment. An amendment cannot drop below the number of periods already
  recognized.
- **ACC-09.** At most one run per (rule, period). Reprocess re-posts only the
  recorded result lines of a FAILED run. Supersession keeps exactly one
  current version (partial unique index). Approval checks that drivers sum to
  100% and that every recipient account is ACTIVE.
- **ACC-10.** Book amounts come from GL's trial balance, never from the
  caller. A missing rate or a non-ASSET/LIABILITY account is refused. Posting
  is idempotent on status. A reversal is a new run that negates the recorded
  items.
- **ACC-17 (retired here, 2026-11-18).** This service's own migration-batch
  write side (`/v1/migration-batches` create/validate/approve/commit/
  certify) and read side (`GET /v1/control-populations/migration-batch-tieout`)
  are removed. The real migration posting path is now general-ledger-svc's
  own kernel (`internal/kernel/migration.go`), driven by
  migration-integrity-svc (commits `72e85124`/`8e46ff3f`/`7cbc33fe`/
  `dc49e781`), and the one real reader of the tieout population
  (financial-control-svc's `FIN-CTRL-038`) now reads the equivalent
  population from general-ledger-svc instead (commits `8a274de2`/
  `a04fd131`). See A9 for the full history and rationale. The
  `migration_batches`/`migration_crosswalk_entries` tables and their
  migrations are left in place (dead, unused, harmless) — nothing writes to
  them anymore, but dropping a real migration history is not worth the risk
  for a cleanup that doesn't require it.
- **ACC-18.** Lineage edges, verifications and quarantines are append-only,
  with unique keys. `GetLineageAsOf` is a stable point-in-time read. A
  quarantine needs a reason and is still counted. The Kafka consumer records
  edges for four source event types.
- **Outbox.** Period lifecycle events, the control-exception event and the
  snapshot-integrity event are enqueued in the same transaction as their
  write (migrations 000019/000020).

## A. Not implemented, weaker than the spec, or still open

### A1. ACC-06 has no control-run lifecycle, certification or maker-checker — partially closed 2026-11-05

§9 requires:

> "Commands | StartControlRun; AssignException; RecordResolution;
> ReperformControl; CertifyControl; RejectControl"

> "State model | Planned → Running → Exception/Passed → Reperformed → Certified
> or Failed."

> "Segregation of duties | Preparer cannot certify own material control where
> maker-checker required; close role cannot waive unresolved mandatory break."

`RunSubledgerControl` is a single synchronous comparison. It appends one
`subledger_control_runs` row with status `MATCHED` or `EXCEPTION`, and that
is the whole lifecycle. There is no Planned/Running/Reperformed/Certified/
Failed state, no exception entity, and none of the commands AssignException,
RecordResolution, CertifyControl or RejectControl. The queries
ListOpenExceptions, GetCloseBlockingControls and ExplainVariance are also
absent.

On the two questions this survey was asked:

- *Is the maker-checker a real check?* For ACC-06 there is nothing to check:
  no certify step exists, so maker-checker is neither implemented nor only
  documented. It is absent.
- *Is certifying with an unresolved material break blocked?* There is no
  certification to block. What the close does enforce is that the latest run
  of each required control is `MATCHED`. That is real, but weaker than the
  spec in three ways:
  1. A break is "resolved" by running the control again until it matches. No
     resolution, owner or approval is recorded.
  2. A checklist-added control (`SUBLEDGER_CONTROL` requirement) can be
     removed by a `PERIOD_CLOSE_CONFIG` holder while its latest run is an
     `EXCEPTION`. That is a close-adjacent role waiving an unresolved
     mandatory break. Only the AR/AP baseline is protected from this.
  3. `SUBLEDGER_CONTROL_GATE_MODE=off` disables the gate for the deployment.
     The reliance manifest records it, and an unrecognised value fails closed
     to `enforce`.

Building the ACC-06 lifecycle (with financial-control-svc's
exception/certification model as the obvious reference) is the largest open
item in this register.

**Update (2026-11-05, ACC-06 governance pass).** The exception, certification,
maker-checker and query gaps are closed; the asynchronous state model is not.

- Migration 000025 adds `control_exceptions` (one companion row per run,
  OPEN → ASSIGNED → RESOLVED, resolution note mandatory) and the
  certification columns on `subledger_control_runs` (`CERTIFIED`/`FAILED`,
  certifier, timestamp and note). The run's own finding stays append-only:
  the 000004 trigger now permits only certification-column updates, and still
  refuses finding changes and deletes.
- `AssignException`, `RecordResolution`, `CertifyControl` and `RejectControl`
  are implemented. Certification refuses the run's author and the exception's
  resolver (maker-checker), refuses `CERTIFIED` while its exception is
  unresolved, and refuses a second certification. `FAILED` is the explicit
  reject path and is allowed without resolving the exception.
- `ListOpenExceptions`, `GetCloseBlockingControls` and `ExplainVariance` are
  implemented. The blocking query and close readiness share one
  classification, so they cannot disagree about whether a run blocks.
- `RemoveCloseRequirement` now refuses (422
  `control_has_unresolved_exception`) to remove a `SUBLEDGER_CONTROL`
  requirement whose latest run carries an OPEN/ASSIGNED exception, closing
  finding 2 above. The AR/AP baseline remains unremovable, and
  `SUBLEDGER_CONTROL_GATE_MODE=off` still exists (finding 3).
- Still open: `StartControlRun`/`ReperformControl` and the full
  Planned/Running/Reperformed state model are not implemented; re-running a
  control appends a new run rather than transitioning a planned one. A2
  (period/cutoff population assertion) is unchanged.

**Update (2026-12-19, tracker PC-04, B40).** Finding 1 is closed and the two
missing commands exist. A control whose latest run for the period broke can no
longer be run again on its own: `RunSubledgerControl` answers 422
`control_has_unresolved_exception` while the exception is open and 409
`control_requires_reperformance` once it is resolved, before measuring
anything. The break is cleared by `ReperformControl`
(`POST /v1/subledger-control/runs/{id}/reperform`), which measures the same
control account again and records the result as the reperformance of `{id}`;
`{id}` can then no longer be certified or rejected, and whoever resolved a
break anywhere in the chain cannot certify its reperformance. Every run
publishes `control-run.started` and every reperformance
`control-run.reperformed`. Still open: Planned and Running are not persisted
states and nothing schedules a run (a run is measured and recorded in one
request); a resolved EXCEPTION run can still be certified without being
reperformed (tracker PC-04a, Accounting decision); re-performance re-reads
live totals, so it is not deterministic until the population is frozen (A2);
`SUBLEDGER_CONTROL_GATE_MODE=off` still exists (finding 3).

### A2. ACC-06 compares live subledger totals to a period balance, with no population assertion

§9 requires:

> "Required source inputs | subledger totals/populations; GL control-account
> totals; entity/book/period; cutoff watermark."

> "Failure / degradation semantics | Matching totals alone insufficient if
> population assertion fails"

> "Evidence / lineage | Freeze population/watermark, control definition
> version, totals, matching evidence, exceptions and approver."

`GetAPSubledgerTotal`, `GetARSubledgerTotal`, `GetInventoryValueTotal` and
`GetAssetNetBookValueTotal` take no period and no cutoff. They return the
subledger as it stands now, which is then compared with the trial balance for
the requested period.

Failure scenario: an October control run made in mid-November compares the
November AP subledger with the October AP control balance. It reports an
EXCEPTION that is not a break, or a MATCH that hides one.

Nothing freezes a population or a watermark, and a matching total is never
tested against a missing or duplicated item. That is negative path 1, "Totals
match but missing/duplicate items", and negative path 4, "Late item after
cutoff". The tolerance is a fixed 0.01 constant. It cannot be widened
mid-run, so negative path 2 holds trivially, but there is no materiality
policy behind it. A fix needs cutoff-scoped population endpoints in AP, AR,
assets and inventory first.

**Update (2026-12-19, tracker PC-05): decision requested.** AP, AR and GL now
serve cut-off populations with watermarks and declared totals
(`docs/architecture/control-population-contract.md`), and financial-control-svc
(the ZS-CONTROL engine, an ACC-06 dependency in §9) already runs FIN-CTRL-001/002,
AR and AP subledger to GL, on them: frozen records, item matching and late-data
re-checks. §9 gives ACC-06 "population snapshot references", not the snapshots.
Building a second freeze-and-match here would duplicate that engine, and running
ACC-06 through it puts two exception and certification lifecycles on one break.
Which service freezes the population, and which lifecycle is the record, is put to
the CTO in `docs/architecture/cto-decision-request-round-2.md` (D1 to
D4). Assets, inventory value and project revenue still have no balance population
(D3). Nothing changes until then.

**Update (2026-12-19, tracker PC-05 D3, B42): totals-only runs are diagnostics.**
The CTO answered (ZS-FIN-CTO-002 D3): "Keep existing total comparison only as
diagnostic marked POPULATION_NOT_ASSERTED, never certify or satisfy required
control." Every run is now stored and published with `population_assertion =
POPULATION_NOT_ASSERTED`; such a run cannot be certified (409
`population_not_asserted`), and a MATCHED one no longer satisfies a required
control at hard close, reclose or in the readiness view. Soft close does not read
the runs and is unaffected. The population itself (D1/D2: the engine freezes and
matches it, ACC-06 projects the engine's run) and the per-entity/book gate mode
(D4) are still to build; until D1/D2 land, **hard close is blocked for every
entity** whose required controls are measured here. Assets, inventory and
project revenue populations belong to their owning services (D3 option B).

**Update (2026-12-21, tracker PC-05a, B44): AP and AR mirror the engine.** D1/D2 are
built: an AP or AR control run is a projection of financial-control-svc's
FIN-CTRL-002/001 run (its id, states, rule and frozen populations by reference),
MATCHED and POPULATION_ASSERTED only for an engine pass on frozen populations, and
the close relies on it only when the engine confirms it live. Hard close is no
longer blocked for AP and AR where the engine's runs are certified. Still open: the
per-entity/book gate mode (D4, PC-05b) and the asset, inventory and project
populations (D3).

### A3. ACC-07/08 amendments mis-spread after recognition and bypass approval

§11 (ACC-08) requires:

> "Segregation of duties | Material manual schedule changes require
> independent approval."

> "Failure / degradation semantics | Schedule version change cannot rewrite
> recognized history; rounding residual handled by explicit policy."

and §10 (ACC-07) lists AmendFutureSchedule among the commands, with negative
path 2, "Accrual changed after some periods recognized".

`AmendFutureSchedule` and `ModifyPrepayment` overwrite `total_amount` and
`period_count` on an APPROVED or ACTIVE schedule, immediately. There is no
re-approval and no schedule version (no `ExplainScheduleVersion`). Each
period's amount is then recomputed from the new totals as
`total/period_count`, with the last period taking `total - base × (n-1)`.
That formula ignores what has already been recognized.

Failure scenario: 1,200 over 12 periods; 3 periods recognized at 100 each;
amended to 2,400 over 12. The remaining nine periods recognize 200 each, the
last 2,400 − 200×11 = 200. Total recognized is 300 + 1,800 = 2,100, so the
schedule never reaches its amended total.

Recognized history itself is not rewritten (the instances are append-only),
but the future spread is wrong and the change was never independently
approved. A fix needs schedule versions with a pending-amendment approval
step, and a remaining-balance spread. Left open rather than patched, because
the spread rule is an accounting-policy decision.

**Update (2026-12-19, tracker PC-06): approval and versions done; the spread
after recognition stays blocked.** Amend and modify now only *request* an
amendment. A different person approves it, and only the approval applies the
new terms and steps the schedule version. Recognition is blocked while an
amendment is pending, and each recognized period records the schedule version
its amount came from (B41). The failure scenario above can no longer happen:
a schedule with any recognized period is refused (409
`schedule_has_recognized_periods`), at request and again at approval, because
re-spreading the remainder is the accounting-policy decision this entry
describes. The choice between a remaining-balance (prospective) spread and a
catch-up adjustment in the period of change is put to Accounting/the
Controller as tracker PC-06a (`docs/architecture/cto-decision-request-round-2.md`,
S1). "Material" changes need approval, but no materiality threshold exists:
R2R §29 lists "Journal classes requiring maker-checker/dual approval" as a
controlled open decision for Finance Control and Product ("risk/materiality
matrix"), and the framework leaves materiality thresholds to Finance
Controls/Controller/Audit. Until a threshold is set, every amendment needs an
independent approver (S2). Still open: amounts are `float64` (R2R §30
anti-pattern 6), as everywhere else in this service.

**Update (2026-12-22, tracker PC-06a): the re-spread after recognition is
built (B46).** CTO directive ZS-FIN-CTO-003 Q13 chose a prospective
remaining-balance spread for a change in estimate under straight-line policy:
the recognized periods are preserved and the revised total less what was
recognized is spread over the remaining eligible periods, the last absorbing
the residual. Any other change after recognition goes to the Controller. Q14
kept an independent approver for every amendment.

### A4. Designated close journals cannot actually post in SOFT_CLOSE or CLOSE_REVIEW — Closed (2026-10-26)

The kernel posting table quoted in `domain/period_state.go` gives CLOSE_REVIEW
as "Only designated close journals/workflows permitted", and
`CloseJournalsAllowed` lets ACC-07/08 recognition and termination through
SOFT_CLOSE and CLOSE_REVIEW. general-ledger-svc used to refuse both states for
these journals: its period check answered `RESTRICTED` with
`soft_close_override_required` and treated `CLOSE_JOURNALS_ONLY` as hard
closed, and this service's GL client sent neither an override nor a
close-journal designation. An accrual recognized during close review was
therefore refused by GL (503 `journal_posting_failed`) — fail-safe, but the
designated close-journal path the state machine promises did not exist end to
end.

Resolution (general-ledger-svc change, plus the client wiring here):

- GL now distinguishes `CLOSE_JOURNALS_ONLY` (`ErrCloseJournalsOnly`) from
  `CLOSED` (`ErrPeriodHardClosed`). A hard-closed period still refuses every
  journal, designated or not.
- GL migration `000018_add_close_journal_designation` adds a nullable
  `journal_headers.close_journal_designation` with a closed allowlist:
  `ACCRUAL_RECOGNITION` (ACC-07), `PREPAYMENT_RECOGNITION` and
  `PREPAYMENT_TERMINATION` (ACC-08). Every value must agree with the journal's
  ACC-03 type (all three are `ACCRUAL`); the database CHECK repeats the rule.
  The designation is journal-level evidence, not a caller-trusted permission.
- A separate `GL_CLOSE_REVIEW_POSTING` action (registered by access-control-svc
  migration `000019`) is checked whenever a designation is actually used in
  CLOSE_REVIEW, at create, validate-commit, post, approved-post, adopt and
  reprocess. The designation alone does not grant access. Registration makes
  the action authorable; it does not grant it to anyone. Deployments must grant
  it to the principal that posts close journals — this service uses the human
  request principal, and the same is true for the existing
  `GL_SOFT_CLOSE_POSTING_OVERRIDE` grant.
- This service's GL client now sends the matching designation on ACC-07
  accrual recognition, ACC-08 prepayment recognition and ACC-08 prepayment
  termination. During `SOFT_CLOSE` only, it also sends the existing
  `override_soft_close=true` + non-empty `soft_close_override_reason` pair, so
  GL's `GL_SOFT_CLOSE_POSTING_OVERRIDE` path is satisfied. CLOSE_REVIEW sends
  the designation and no override: the two mechanisms remain distinct.
- An ordinary, non-designated posting during CLOSE_REVIEW is still refused
  with HTTP 412 `period_locked` and the same `period_locked` error code as
  before. The internal sentinel changed; the external refusal did not.
- ACC-07 reversal through `ReverseGLJournal` still sends neither a designation
  nor an override. Reversal is outside the recognition/termination scope this
  A4 pass covers and remains a separate narrow path if the close policy is
  ever extended to it.

Evidence: `general-ledger-svc/internal/handler/close_review_posting_test.go`
(ordinary refusal, designated create/post, missing action, invalid and
type-mismatched designations, hard-closed refusal),
`internal/handler/posting_engine_test.go` (ordinary ACC-04 event refusal),
`internal/close/client_test.go`
(policy mapping), `internal/store/close_journal_designation_store_test.go`
(round trip, outbox evidence, DB CHECK, guarded down migration), and this
service's `internal/handler/close_journal_meta_test.go` plus
`internal/clients/gl_journal_contract_test.go` (ACC-07/08 request shape and
SOFT_CLOSE override only in SOFT_CLOSE). Both services' plain and
integration-tagged suites are green against a fresh disposable Postgres
container.

### A5. HardClosed is enforced at GL's API layer, not its data layer, and a posting can race the close

§2 invariant 6:

> "Hard-closed periods reject ordinary posting; reopen is explicit, scoped,
> approved and evidenced."

§17:

> "Failure / degradation semantics | Mandatory unresolved control, unposted
> material events or failed certification blocks close; ordinary postings
> denied in HardClosed."

and negative path 2, "Posting races close transition".

The ledger is general-ledger-svc's database. Its only period enforcement is
the synchronous status call before create/post/reverse, which fails closed.
There is no period guard in GL's schema, and no fence between that check and
GL's commit. A posting that read OPEN before SOFT_CLOSE could therefore
commit after it.

In practice the window is narrow. GL refuses ordinary postings from
SOFT_CLOSE onwards (A4's override rule), and hard close re-reads unposted
journals, the posting backlog and the trial balance at close time. But it is
not zero, and it is not data-layer enforcement.

A4's new `journal_headers.close_journal_designation` column (GL migration
`000018`) is part of the row a future DB-level guard must consult. A guard that
knows only the period state would either refuse a legitimate designated close
journal in CLOSE_REVIEW or be too permissive; a guard that consults the
designation must still refuse every journal in CLOSED. The migration's down
migration refuses while any row carries a designation. This is a note for the
future A5 fix, not a fix: GL still has no DB-level period guard.

This service's side is now data-layer enforced (B4). Closing the GL side
needs GL to check period state transactionally, for example a period-version
token re-checked at commit, or a local period mirror read under a row lock.
That is a general-ledger-svc change.

*Closed (tracker PC-01, reconfirmed 2026-12-16).* The race is fenced by the kernel period seal
(SPEC_DEVIATIONS_REF05.md, "Hard close fences in-flight postings"; general-ledger B29): a close seals the
period in GL before it compiles the trial balance, every GL ledger writer reads the seal under the period's
lock, and `KERNEL_PERIOD_SEAL_MODE` defaults to `enforce`. One hole in it is closed by B30.

### A6. ACC-14 does not separate the close certifier from the preparers — partially closed 2026-11-06

§17:

> "Segregation of duties | Requester cannot unilaterally reopen hard-closed
> material book; close certifier independent from preparers where required."

The first clause is enforced (see Verified controls). The second clause's
independence is now enforced too, unconditionally rather than behind a
materiality switch — the same interpretation B1 already made for every other
maker-checker gate in this service (see B1's own note on why: applying it to
every item avoids building a materiality model this spec never defines).

`HardClosePeriod` and `ReclosePeriod` now also require the certifier to differ
from the preparer — the principal who most recently performed the transition
into the state being closed from (`EnterCloseReview` for a hard close, the
reopen approval into `AUTHORIZED_REOPEN` for a reclose). `GetLatestTransitionPrincipal`
reads this from `period_state_transitions`, the same append-evidence table
`GetCloseHistory` already serves from. A period with no such transition on
record (constructed directly rather than through the tracked lifecycle, e.g.
a pre-existing or test-seeded row) has no identifiable preparer and the check
is a no-op for it — in production every period reaches CLOSE_REVIEW or
AUTHORIZED_REOPEN only through the tracked transition, so this is not a real
bypass, only a graceful default for untracked history.

Still open: Reopen scope is always the whole period — `RequestReopen` takes
no book or module scope, and §17's evidence list includes "reopen scope".
That needs a scoping model this service does not have yet (which books or
modules a reopen covers), left for a separate pass.

*Update 2026-12-18 (tracker PC-02, B32):* a reclose now also refuses the
principal who requested the reopen, and the "no transition on record, check
is a no-op" default above is gone: a close whose preparers are not on record
is refused (409 `preparer_not_recorded`).

*Update 2026-12-19 (tracker PC-02b, B43, CTO directive ZS-FIN-CTO-002 C1(a)):*
whoever approved a bank-account exclusion, or removed a checklist control,
that the close relies on cannot certify it (403 `certifier_approved_waiver`).
Still open (C1(b)): the certifiers of the bank reconciliations and controls
the close relies on are not known here.

Evidence: `internal/handler/period_close_test.go`
(`TestHardClose_SamePrincipalAsCloseReviewPreparer_Refused`,
`TestReclose_SamePrincipalAsReopenApprover_Refused`, plus the existing
state-machine and kernel-seal tests updated to use independent principals),
`internal/store/certifier_independence_integration_test.go` (real-Postgres:
no prior transition, a tracked SOFT_CLOSE preparer, a tracked CLOSE_REVIEW
preparer, each independently addressable by `toState`).

### A7. ACC-09 posts on execution with no review, and its drivers are static percentages — partially closed 2026-11-06

§12:

> "State model | Rule: Draft→Approved→Active→Superseded; Run:
> Planned→Calculated→Posted/Failed."

> "Segregation of duties | Rule author cannot approve material allocation
> where configured; run certifier separate from driver owner for high-risk
> pools."

> "Failure / degradation semantics | Driver population incomplete or allocated
> total not reconciling to source blocks posting."

> "Evidence / lineage | Persist source watermark, driver values, rule version,
> rounding and posting refs."

Rule maker-checker is now enforced (B1). The run-certifier clause is now
enforced too: `ExecuteAllocation` refuses a principal who is also the rule's
`CreatedByPrincipalID` (403 `self_approval_forbidden`, reusing the same
shared sentinel and literal state model — the spec's own Run state is
Planned→Calculated→Posted/Failed with no separate Review state, so this is
enforced as a certifier/driver-owner identity check at execution rather than
by inventing a state the spec does not name). Applied unconditionally like
every other maker-checker gate in this service (B1's own interpretation),
not only for a "high-risk pool" the spec never defines how to identify.

`ExecuteAllocation` still moves Planned → Calculated → Posted inside one
request — there remains no standalone run-review step distinct from the
certifier check above. Drivers are fixed percentages on the rule, not a
driver population such as headcount or square metres, so "driver population
incomplete" cannot arise and cannot be detected. The source amount is read
from the trial balance with no watermark persisted on the run — GL's trial
balance endpoint does not expose one to capture.

Evidence: `internal/handler/handler_test.go`
(`TestExecuteAllocation_SamePrincipalAsRuleCreator_Refused`, plus the
existing execution tests updated to use an independent executor principal).

### A8. ACC-10 rates and classification are caller-asserted

§13:

> "Required source inputs | entity/book; open monetary balances; valuation
> date; approved rate set."

> "Failure / degradation semantics | Missing/unsupported rate or ambiguous
> monetary classification blocks affected run; non-monetary items excluded
> unless policy explicitly permits."

> "Evidence / lineage | Item amount, source balance, rate source/version,
> calculation, accounts, approvals and posting refs."

The rate set is a map in the request body. There is no reference to an
approved rate set and no rate source/version, so negative path 3 ("Closing
rate amended after approval") is closed only because items are frozen at
start. Monetary classification is "account type is ASSET or LIABILITY",
which admits non-monetary assets such as inventory or PP&E. Foreign amounts
are caller-declared, not read from AR/AP/bank open balances. The commands and
queries ReprocessFailedRevaluation, GetItemCalculation, ExplainRateUsage and
ListExcludedItems are absent.

### A9. ACC-17: remaining gaps after reconciliation

§20:

> "Failure / degradation semantics | No production acceptance without
> source-to-target reconciliation; unexplained balancing plug prohibited."

> "Evidence / lineage | Source extract hashes, crosswalk, mappings,
> exceptions, opening postings, reconciliations and certificate."

> "Segregation of duties | Migration preparer cannot certify own material
> cutover; production posting still routed through ACC-04."

Source-to-target reconciliation and preparer/certifier separation are now
real (B6, B1). Still open:

- **Suspense detection is a substring check.** A "balancing plug" is
  detected only when a target account code contains "SUSPENSE". A plug booked
  to an ordinary-looking code passes, provided the batch balances and matches
  its declared control totals.
- **The source extract hash is not verified.** It is a caller-declared string
  stored as evidence.
- **Posting goes through ACC-03, not ACC-04.** The opening journal goes
  through GL's journal create/validate/post lifecycle, not an ACC-04 posting
  engine. No "control-account strategy" is resolved, and it was not verified
  whether GL's `direct_posting_restricted` accounts refuse opening AR/AP
  control lines.
- **No repeatable dry run.**
- **The ACC-17 events are not emitted**: `MigrationAccountingBatchCreated`,
  `OpeningPostingCommitted`, `MigrationReconciliationFailed` and
  `MigrationAccountingCertified` (A12).
- **Certification is not tied to a migration certificate.** It records a
  certifier and a reason only; see migration-integrity-svc A3.
- **Two concurrent creates for one source system** — closed 2026-11-06. The
  store's `mapPgError` recognized a unique-violation on `migration_batches`
  (`domain.ErrMigrationBatchRaceLost`) and `CreateMigrationAccountingBatch`
  re-read and answered the actual winner (200) instead of a 503 that told the
  loser to retry a request that would just lose again. (This whole write side
  is retired — see the note below.)

**Update (2026-11-18, retirement).** This service's ACC-17 migration-batch
capability — everything above in this section — is retired. It was always a
parallel, service-local implementation of what general-ledger-svc's own
migration kernel does properly: the write side
(`/v1/migration-batches` create → validate → approve → commit → certify,
`internal/handler/handler.go`, `internal/store/pg_store.go`) had zero real
callers (confirmed before removal: nothing in the platform posted a batch
through this service), and the read side
(`GET /v1/control-populations/migration-batch-tieout`,
`internal/handler/control_population.go`,
`internal/store/control_population.go`) had exactly one real consumer,
financial-control-svc's `FIN-CTRL-038` control, which now reads the
equivalent population from general-ledger-svc instead.

What replaced it:

- general-ledger-svc grew its own migration kernel
  (`internal/kernel/migration.go`) and the matching
  `migration-batch-tieout` control population
  (`internal/handler/control_population_migration_tieout.go`,
  `internal/store/control_population_migration_tieout.go`) — commit
  `a04fd131`.
- migration-integrity-svc now owns batch-ref, identity-crosswalk and
  certificate schema (commit `72e85124`), promotes validated batches into
  general-ledger-svc's kernel and issues certificates (commit `8e46ff3f`),
  with its Dockerfile fixed so it actually builds (commit `7cbc33fe`), and a
  minimal compose slice to run it against general-ledger-svc (commit
  `dc49e781`).
- financial-control-svc's `FIN-CTRL-038` (`services/financial-control-svc/
  internal/catalogue/wave6.go`) was repointed from this service's
  `SysFinancialClose` population to general-ledger-svc's `SysGL` one —
  commit `8a274de2` — proven end-to-end with both a matched case and a real
  mismatch-detection case against the new population (commit `a04fd131`).

What stayed, deliberately: the `migration_batches` and
`migration_crosswalk_entries` tables and their migrations
(`000009_add_migration_accounting`, `000023_migration_batch_idempotency`,
and the `migration_batches`-touching parts of `000021_acc_controls_
hardening`/`000022_journal_currency`) are left in the schema. Nothing writes
to them anymore — that would require a destructive down-migration against a
real migration history, which is not worth the risk for a cleanup that does
not need it. A dead, unused table is harmless and reversible; a dropped
column or table in production migration history is not. ACC-18's
`ListPostedJournalRefs` still reads `migration_batches` as one of its UNION
sources, for whatever rows already exist there from before this retirement —
that query is untouched by this change.

### A10. ACC-18 lineage is one hop and has no report-fact trace

§21:

> "Purpose / bounded scope | Provide permission-aware immutable lineage from
> reported facts and snapshots back through consolidation, ledger, journals,
> accounting events and source evidence."

> "Queries / read contracts | TraceReportFact; TraceJournalToSource;
> GetLineageAsOf; VerifyLineageCompleteness"

> "Evidence / lineage | Store edge provenance, source IDs, event/journal/
> snapshot refs, version and verification state."

Every edge is `<capability record> → journal`. The capability records are
accrual recognition, prepayment recognition, allocation run, FX run,
migration batch, and the four Kafka-sourced asset/inventory/project types.
There are no report-fact, snapshot, consolidation, trial-balance, ledger-entry,
accounting-event or source-document nodes, so the chain cannot be traced end
to end. `TraceJournalToSource` returns one hop.

`TraceReportFact` does not exist. Edges carry no provenance, version or
verification state. GL manual journals and every other source domain have no
lineage. `LineageProjectionRebuilt`, `LineageGapDetected` and
`LineageVerificationFailed` are not emitted.

Permission-awareness is now real for what exists (B8). One remainder: a
trace with no edges answers 200 `[]` without an authorization check, because
there is no entity to authorize against. It reveals only that nothing is
recorded under that id in the tenant.

### A11. Command idempotency and expected_version coverage is partial

§22:

> "idempotency_key | Mandatory for I2–I4 accounting writes; request
> fingerprint retained."

> "expected_version | Required for mutable pre-posting state transitions."

Every command row of the §9–§21 wireframes carries "Idempotency-Key;
expected_version where stateful". B3 adds claims to the four creates that
mint an aggregate with no natural key. B10 closes the accrual lifecycle slice
(Submit/Approve/Amend/Cancel); B11 closes the mirror prepayment slice
(Approve/Modify/Terminate); B12 closes the ACC-09 allocation rule slice
(Approve/Supersede); B13 closes ACC-10's Approve (Post already answers a
replay with the run's current state via its own status check, not a claim);
B14 closes ACC-17's Approve and Certify, and records why Validate is left
open — it has two possible terminal outcomes (VALIDATED or QUARANTINED)
that this house pattern does not yet model; B15 closes ACC-14's two simple
period transitions below (StartSoftClose, EnterCloseReview) and corrects a
stale claim this table made about HardClose/Reclose. The remaining
commands rely on natural
keys or status guards, so a retry after a lost response returns a 4xx
instead of the original result, or a duplicate append-only row:

| Command | Replay today |
|---|---|
| Accrual submit/approve/amend/cancel | original result (B10, claimed) |
| Accrual recognize / reverse | original result (natural key) |
| Prepayment approve/modify/terminate | original result (B11, claimed) |
| Prepayment recognize | original result (natural key) |
| Allocation approve/supersede | original result (B12, claimed) |
| Allocation execute / reprocess | original run (natural key / status) |
| FX approve | original result (B13, claimed); post: original (status) |
| Migration validate/approve/certify | validate: still 422 (A11 residual, see B14); approve/certify: original result (B14, claimed); commit: original (status), now also retries reconciliation |
| Period soft-close / close-review | original result (B15, claimed) |
| Period hard-close / reclose | 422 `period_already_locked` if already at the target state (corrected from this table's prior "200 with current state" claim, which did not match the code; not claimed this pass — see B15) |
| Reopen request | original result (B23, claimed; 409 `reopen_request_pending` only for another caller's pending request) |
| RunSubledgerControl | original result (B21, claimed; answered before anything is recomputed) |
| VerifyTracePath | original result (B22, claimed: the first verdict) |
| Snapshot supersede | original result (B38, claimed: the first replacement; one transaction with the prior's supersession) |
| Mirror replay | idempotent by reconciliation, no claim needed (B25) |

`expected_version` is required on Amend/Cancel (ACC-07) and Modify/Terminate (ACC-08) since B26; the other commands rely on their status guard (B26 says why). ACC-16's two snapshot creates claim a key since B24, and its supersede since B38.

### A12. Most ACC-06..18 domain events are not emitted — partially closed 2026-11-06

§23 lists, among others:

> "ACC-06 | ControlExceptionRaised; ControlCertified"

> "ACC-07/08/09 | Recognition/AllocationDue; Recognition/AllocationPosted"

> "ACC-10 | RevaluationCalculated; RevaluationPosted"

> "ACC-17 | OpeningPostingCommitted; MigrationAccountingCertified"

> "ACC-18 | LineageGapDetected; LineageVerificationFailed"

The outbox carries the period lifecycle events, the subledger-control
exception and the snapshot integrity failure. ACC-09's `AllocationPosted`
and ACC-10's `RevaluationPosted` are now emitted too:
`MarkAllocationRunPosted` and `MarkFXRevaluationPosted` enqueue
`com.zoikosuite.accounting.allocation-run.posted` /
`com.zoikosuite.accounting.fx-revaluation-run.posted` to the transactional
outbox in the same transaction as the POSTED status write — both call sites
(the first-execution path and the FAILED-run reprocess path for allocation;
the net-zero no-journal path and the ordinary posting path for FX), so the
event fires exactly once per run regardless of which path reached POSTED.
No *Due event precedes either (there is no separate "due" state in this v1's
collapsed Planned/Calculated model — see each capability's own state-model
note). Still open: ACC-06's ControlCertified (ACC-06's ControlExceptionRaised
equivalent, `subledger-control-exception`, was already emitted before this
pass), and every ACC-17/ACC-18 event listed above.

*Update 2026-12-18 (tracker PC-03a, B33):* the "still open" list above is out
of date. ACC-06's ControlCertified and ControlFailed are emitted
(`accounting.period.control-certified` / `.control-failed`), and so are the
reopen requested/rejected and reperform-grant events (two of them,
`period.reopen-rejected` and `financial-snapshot.integrity-failed`, had no
JSON schema, and the first no catalogue entry, until tracker PC-03c: no
real-Postgres test emitted either, so the outbox contract check never saw
them; `internal/store/pc03c_unschemaed_events_integration_test.go` now does). ACC-07 now emits
AccrualCreated, AccrualApproved, AccrualRecognized and AccrualReversed (B33),
and ACC-08 its four schedule events plus termination (B34), and ACC-09 the
rest of its list (B35), ACC-10 the rest of its list (B36), ACC-16 the rest of
its list plus superseded (B37), ACC-18 its whole list (B39). Not emitted here,
by decision: ACC-06 AccountingControlRunStarted and ControlReperformed report
StartControlRun and ReperformControl, which do not exist yet (A1); they ship
with that lifecycle (tracker PC-04). ACC-17's events belong to the services
that own migration since its retirement here (A9): general-ledger-svc's
kernel emits `kernel.migration-batch.staged` (MigrationAccountingBatchCreated),
`.posted` (OpeningPostingCommitted) and `.break-raised`
(MigrationReconciliationFailed), and migration-integrity-svc
`migration.certificate.issued` (MigrationAccountingCertified). Their contracts
are incomplete (no schema or catalogue entry for `break-raised` or for any
migration-integrity-svc type): tracker PC-03i and PC-03j.

*Update 2026-12-19 (tracker PC-04, B40):* ACC-06's last two events are
emitted with the lifecycle they report: `accounting.control-run.started`
(AccountingControlRunStarted) for every run and
`accounting.control-run.reperformed` (ControlReperformed) for every
reperformance. Every ACC-06 event in the spec's §9 list is now published.

Evidence: `internal/store/posted_events_integration_test.go` (real-Postgres:
one `allocation-run.posted` / `fx-revaluation-run.posted` outbox row per
posted run, keyed by the run's own aggregate_id).

### A13. Every journal this service posted was refused by general-ledger-svc — closed 2026-10-24

**Severity:** every ledger consequence this service owns was failing. This
covered ACC-07 accrual recognition and reversal, ACC-08 prepayment
recognition and termination settlement, ACC-09 allocation, ACC-10 FX
revaluation and ACC-17 opening balances. They failed in every period state,
OPEN included. Nothing was posted wrongly: each failure was fail-closed and
surfaced as 503 `journal_posting_failed`. Nothing was posted at all.

**Finding.** Commit d18abaa9 (2026-08-24, the §4 envelope rollout) made
general-ledger-svc enforce two contracts this service's GL client never met.

- *The envelope.* In its default `write-strict` mode GL's envelope middleware
  refuses a write (400 `envelope_incomplete`) unless it carries
  `X-Request-Id`, `X-Correlation-ID`, `X-Source-Channel`, `Idempotency-Key`
  and `X-Legal-Entity-Id`. `createGLJournal`, `transitionGLJournal` (validate
  and post) and `ReverseGLJournal` sent only tenant and principal.
  `compileTrialBalance`, in the same file, already sent the full set.
- *ACC-03's required journal inputs.* `CreateJournal` refuses a body without
  `journal_type`, `transaction_date`, `posting_date` and `currency_code` (400
  `missing_field`). ZS-SVC-B-001 ACC-03 makes these caller-supplied: "Required
  source inputs: entity/book; journal type; document/transaction/posting
  dates; currency; ...". Only the FX rate is server-resolved. GL enforcing
  them is correct; this service not sending them was the defect.

None of the five records that post journals carried a currency, so there was
nothing to send. The handler tests stub the GL client, so neither contract
was ever exercised.

**Resolution.**

- *One envelope helper.* `setLedgerEnvelope` sets the §4 headers on every GL
  write. `compileTrialBalance`'s inline copy became it.
- *Idempotency keys.* Each key is built from the write's business key, so a
  retried posting presents the key GL saw the first time:
  - create: `gl-journal-create:<correlation_id>`, where the correlation id is
    schedule:period, run or batch;
  - validate and post: `gl-journal-<action>:<journal_id>`;
  - reverse: `gl-journal-reverse:<correlation_id>`.
- *One body builder.* Every create body is built by
  `newGLCreateJournalRequest` from a `domain.GLJournalMeta`, so no path can
  leave ACC-03's inputs out again.
- *Journal type per path.* general-ledger-svc accepts STANDARD, ADJUSTMENT,
  ACCRUAL, REVERSAL, OPENING, CLOSING and RECLASS. The kernel standard's §8.1
  also names Allocation and Revaluation, which GL does not accept.

  | Path | `journal_type` |
  |---|---|
  | ACC-07 recognition | ACCRUAL |
  | ACC-08 recognition and termination settlement | ACCRUAL |
  | ACC-09 allocation | RECLASS (nearest to the kernel's Allocation) |
  | ACC-10 revaluation | ADJUSTMENT (nearest to the kernel's Revaluation) |
  | ACC-17 opening balances | OPENING |

- *Dates.* Every journal this service posts is a period-end consequence, so
  both dates are the period's last day. That is the registered period's
  `period_end` when the period is in the register, and otherwise the last day
  of a `YYYY-MM` name. Any other period name is refused with 422
  `posting_date_unresolvable`, never guessed.
- *Currency.* Migration 000022 adds `currency_code` to `accrual_schedules`,
  `prepayment_schedules`, `allocation_rules`, `fx_revaluation_runs` and
  `migration_batches`. For an FX run it is the book currency the adjustment
  is booked in, not an item's foreign currency.
  - All five create commands require it as a three-letter upper-case ISO 4217
    code, otherwise 400.
  - An allocation supersede keeps the rule's currency. An FX reversal
    inherits the reversed run's.
  - The column is sourced from a new service-local field because REF-02 (the
    Currency Registry) doesn't exist yet. Reconcile it against the registry
    once it ships. No functional currency exists on any legal entity
    anywhere in the platform, so there is nothing to derive it from today.
- *Data-layer guard.* Migration 000022's triggers refuse a new row without a
  currency, which also catches an internal insert that forgets to copy one.
  They also refuse changing a currency once set, because journals already
  posted in it would disagree with the record that produced them. A format
  CHECK refuses anything that is not three upper-case letters.

**Legacy rows.** A record created before migration 000022 has a NULL
currency, and the platform has nothing to backfill it from.

- Its postings are refused before any GL call, and before any state moves,
  with 422 `currency_code_missing`. They no longer reach GL as a 400 that
  surfaced as "GL unavailable".
- An ACC-09 rule acquires a currency through a governed supersede-and-approve:
  the supersede may set one only when the current version has none.
- The other four record types have no API to set one. The guard allows a
  legacy NULL to be set exactly once (an operator `UPDATE`) and never changed
  after that. A governed set-currency command for them is open.

**Not changed (noted).**

- `ErrJournalPostingFailed`'s text still reads "rejected the accrual
  recognition journal" on every path, including FX and migration.
- GL's `tenant_id` and `legal_entity_id` are uuid columns, so a non-UUID
  entity id is refused there as a store error (503). Real ids are
  registry-issued UUIDs, but this service does not validate the shape.

**Tests.**

- `internal/clients/gl_journal_contract_test.go`: create, validate, post and
  reverse each carry the envelope; the create body carries the ACC-03 fields;
  a retry presents the same Idempotency-Key.
- `internal/handler/acc_journal_shape_test.go`:
  - every path sends the right type, dates and currency;
  - a registered `period_end` wins over the calendar month;
  - an unresolvable period, or a legacy record without a currency, is
    refused before GL;
  - allocation leaves no run behind, and the migration batch stays APPROVED;
  - all five creates require a valid currency;
  - the supersede currency rules hold, and the FX reversal inherits;
  - the reversal names the legal entity.
- `internal/store/journal_currency_pg_smoke_test.go` (real Postgres):
  - the insert guard, including FX reversal and supersede without a copied
    currency;
  - the format CHECK;
  - immutability;
  - a legacy NULL can be set once, and its status transitions still work.
- `internal/handler/gl_journal_e2e_test.go` (integration tag, runs with
  `GL_E2E_URL`): this service's real handlers and GL client against a running
  general-ledger-svc binary. That means GL's real envelope middleware, handler
  and Postgres under RLS, connected as a `NOSUPERUSER NOBYPASSRLS` role.
  Authorization and close-period status were stubbed to grant and to report
  OPEN.
  - It replays the pre-fix request shape and gets 400 `envelope_incomplete`,
    then, with the envelope, 400 `missing_field`.
  - ACC-07 recognition and reversal, ACC-10 revaluation and ACC-17
    commit-and-reconcile each post FINALIZED journals carrying the expected
    type, posting date and currency. The ACC-17 case also exercises B6's
    read-back reconciliation.
  - Negative control: with the client's `journal_type` blanked, all three
    posting paths fail with 503 `journal_posting_failed`.
  - The run also found the B6 status defect (see B6).
- Existing fixtures: the existing fixtures now carry a currency. The ACC-09
  duplicate-version test now asserts `idx_allocation_rules_current_version`
  by name. Without that, the new currency guard would have made it pass for
  the wrong reason.

**Verification (2026-10-24).**

- *Database:* a fresh disposable `postgres:16-alpine` container, `a13-pg`.
- *Build and vet:* `go build ./...`, `go vet ./...` and
  `go vet -tags=integration ./...` pass.
- *Test suites:* `go test -count=1 -p 1 ./...` and
  `go test -tags=integration -count=1 -p 1 ./...` pass. The integration run
  had `GL_E2E_URL` set, and recorded 413 passes and 17 skips. The 17 skips are
  the REF-05 mirror tests' existing deliberate `t.Skip`.
- *Migrations, by hand:* migrations 000001–000022 applied from empty with
  `psql --single-transaction -v ON_ERROR_STOP=1`. 000022 down removed all
  five columns, and 000022 up applied again over the now-legacy rows.
- *Guards, by hand* (each case its own single-transaction script):

  | Case | Result |
  |---|---|
  | Insert with no currency, each of the five tables | refused |
  | Lower-case currency | refused by the format CHECK |
  | Changing a set currency | refused |
  | Changing a legacy row's currency after setting it once | refused |
  | Insert with `GBP` | accepted |
  | Legacy NULL row | accepted |
  | Legacy row status change that leaves currency alone | accepted |
  | Setting a legacy row's currency once | accepted |

- *general-ledger-svc:* its code is unchanged by this pass. Its migrations
  were applied the same way to the e2e database.

## B. Interpretations and additions (decisions a reviewer may reverse)

- **B1. Maker-checker on approval and certification is unconditional.**
  Changed in this pass. The approver may not be the creator for ACC-08
  schedules, ACC-09 rule versions, ACC-10 runs and ACC-17 batches, and may be
  neither the creator nor the submitter for ACC-07 accruals. The ACC-17
  certifier may not be the batch's preparer. It is checked in the handler
  (403 `self_approval_forbidden`, the code a self-approved reopen already
  returns), and migration 000021's `sod_*` CHECK constraints make the row
  refuse it as well. `mapPgError` maps a violation to `ErrSelfApproval`, so a
  race or a non-handler caller is not answered 503.
  - *Why this was needed:* before this, separation was by permission name
    only, and one principal holding both grants approved their own item.
  - *Interpretations:* the spec's wording is conditional ("where configured",
    "material"), and ACC-10's is "may be separated". Applying it to every
    item avoids a materiality model, as commercial-account-svc's B1 did.
    ACC-10 approval and ACC-17 approval (as distinct from certification) are
    the two places this goes beyond an explicit spec sentence.
  - *Deployment prerequisite:* the constraints are validating. A database
    with a historical self-approved row fails 000021 until that row is
    remediated.
  - *Manual check:* creator approval, submitter approval and
    preparer-certification were each refused with the named constraint, and
    an independent approval succeeded.
- **B2. One reversal per FX revaluation run.** Changed in this pass.
  `ReversePriorRevaluation` used to create a new reversal on every call, so
  two reversals could each be approved and posted, undoing the revaluation
  twice. `CreateFXReversalRun` now returns the existing reversal (200) and
  `fx_revaluation_runs_one_reversal` enforces the rule. A concurrent second
  attempt retries once and replays the winner. The prior run is the natural
  idempotency key, so this command takes no `Idempotency-Key` claim.
  - *Manual check:* a second reversal insert was refused by the index.
- **B3. command_idempotency for the four aggregate creates.** Changed in this
  pass. `CreateAccrual`, `CreatePrepayment` (claimed as
  `CreateRecognitionSchedule`, the spec's command name), `CreateAllocationRule`
  and `StartRevaluation` now require `Idempotency-Key` (400 without one).
  - *Mechanism:* the house table and rule (consolidation-svc 000008,
    financial-control-svc `BeginExecution`). The claim is per tenant, names
    the command and its one target through a typed foreign key, is recorded
    in the creating transaction, and is append-only. A replay returns the
    original resource (200). The same key with another command or another
    body is 409.
  - *Request fingerprint:* the sha256 of the decoded request re-encoded, so
    whitespace and key order do not turn a retry into a conflict.
  - *Concurrency:* concurrent first attempts are resolved on the claim's
    primary key; the store test runs eight in parallel and gets one row.
  - *What this is not:* the periodmirror package's `Idempotency-Key` is
    outbound only (sent to REF-05). This service had no inbound claim table
    before.
- **B4. fiscal_periods is guarded at the data layer.** Changed in this pass.
  A BEFORE UPDATE trigger admits only the six-state graph and keeps a
  period's identity and dates immutable. A DEFERRED constraint trigger checks
  at commit that entering AUTHORIZED_REOPEN is accompanied by an APPROVED
  request whose decision time and window equal the period's. It is deferred
  because `ApproveReopenRequest` moves the period before it marks the
  request, in one transaction.
  - *Why it matters:* this makes "recovery does not auto-open closed periods"
    hold against scripts and direct SQL, not only the API.
  - *Interpretation:* `ApplyPeriodTransition` takes a caller-chosen
    `allowedFrom`, and the guard now refuses jumps through it too. Three
    store-test fixtures that jumped OPEN → HARD_CLOSED now walk the graph
    (`advancePeriod`).
  - *Manual check:* HARD_CLOSED → OPEN and an AUTHORIZED_REOPEN with no
    request were refused; a reopen committed together with its approved
    request succeeded.
- **B5. Guarded status transitions bound their id to the wrong parameter.**
  Changed in this pass. This is an implementation correction, not policy.
  - *The bug:* the accrual, prepayment and migration-batch transition helpers
    appended `(toStatus, setClause values…, id, fromStatus)` while their SQL
    read the id from `$2` and the from-status from `$3`. Every transition
    that also sets columns therefore compared the id with a timestamp or
    principal and failed with SQLSTATE 22P02, which `mapPgError` reported as
    "fiscal period not found".
  - *Impact:* ACC-07 submit/approve/cancel, ACC-08 approve/terminate and
    ACC-17 validate/approve/post/reconcile/certify/quarantine all failed
    against a real database.
  - *Why it went unseen:* only stub-store tests exercised these paths, and
    the existing smoke tests insert rows already in their target status.
  - *Fix and test:* `transitionArgs` fixes the order; the new store tests
    walk every one of these transitions against Postgres.
- **B6. ACC-17 reconciliation reads the ledger back.** Changed in this pass.
  `CommitOpeningPosting` used to set RECONCILED straight after posting, with
  nothing compared; `ErrReconciliationMismatch` was declared but never used.
  It now reads the posted journal back from GL (`GetPostedJournal`) and
  requires: status FINALIZED, the batch's entity and period, and per-account
  debit and credit totals equal to the crosswalk, with no account on one side
  only.
  - *Correction (2026-10-24, A13 pass):* this pass first required status
    `POSTED`. general-ledger-svc has no such status: its posted state is
    `FINALIZED` (PENDING → VALIDATED → FINALIZED → REVERSED). Every correctly
    posted batch would have been quarantined as a mismatch. The stub GL
    reported `POSTED`, so the handler tests passed. A13's run against a real
    general-ledger-svc found it. The check now uses
    `domain.GLJournalStatusFinalized`; a REVERSED journal still does not
    reconcile.
  - *On a mismatch:* the batch moves POSTED → QUARANTINED with the first
    discrepancy as its reason, the response is 422
    `migration_reconciliation_failed` (§22's `MIGRATION_RECONCILIATION_FAILED`
    class), and certification stays impossible.
  - *If GL cannot be read:* the batch stays POSTED (503). Repeating the
    commit retries the reconciliation without posting again.
  - *Lineage:* the population now includes QUARANTINED batches that have a
    journal.
  - *Interpretation:* "source-to-target" here means crosswalk (already tied to
    the source's declared control totals at validation) against the posted
    journal. It is not checked against the trial balance, because the TB
    includes other activity in the period.
- **B7. Set-based reads and writes where this pass touched the path.** Changed
  in this pass.
  - *Lineage completeness:* `VerifyLineageCompleteness` and
    `RebuildLineageProjection` issued one edge query per posted journal of
    the entity's whole history. `ListPostedJournalLineage` classifies them
    all in one statement using two indexed `EXISTS` probes.
  - *Chart reads:* ACC-09 approval, ACC-10 calculation and ACC-17 validation
    made one GL HTTP call per driver, item or crosswalk entry; they now read
    the chart once per command (`chartIndex`). GL authorizes the listing
    exactly as the single-account read. The now-unused `GetAccountStatus` and
    `GetAccountType` client methods were removed.
  - *Inserts:* crosswalk entries, FX items and allocation drivers are written
    with one `unnest` insert instead of a round trip per row.
  - *Remaining:* the per-entry AR/AP open-item existence checks in
    `ValidateOpeningBalances`; AR and AP expose no bulk lookup.
- **B8. ACC-18 permission and rebuild corrections.** Changed in this pass.
  - *Trace and as-of:* `TraceJournalToSource` and `GetLineageAsOf` now
    require `LINEAGE_VIEW` on every legal entity in the result, not only the
    first edge's. A trace spanning an unauthorized entity is refused whole
    rather than silently filtered, because a filtered trace reads as complete
    (interpretation).
  - *VerifyTracePath:* counts only edges of the entity it is asked about.
    Before, a caller authorized for entity A could confirm, and record under
    A's name, a path in entity B. VerifyTracePath and QuarantineBrokenLineage
    now require the tenant scope at the edge, like every other handler.
  - *Rebuild:* `RebuildLineageProjection` re-verifies after recording edges
    and reports DEGRADED if gaps remain. It used to mark CURRENT
    unconditionally, which overwrote the DEGRADED a failed edge write had
    just recorded.
- **B9. Housekeeping.** The duplicated `/v1/close/workflow-refs/{ref}` route
  registration was removed. gofmt corrected three small pre-existing
  misalignments in code this pass edited.
- **B10. The accrual lifecycle claims an Idempotency-Key (closes A11's
  accrual row).** `SubmitAccrual`, `ApproveAccrual`, `AmendFutureSchedule`
  and `CancelFutureAccrual` now require `Idempotency-Key` and claim it in
  `command_idempotency` (the same table B3 added) in the same transaction as
  the guarded status UPDATE, via a new `transitionWithClaim` — `createWithClaim`
  applied to a command that moves an existing resource instead of minting
  one. A retry returns the schedule as it now stands (200) instead of 422
  `invalid_transition` on a transition that already happened; the same key
  reused for a different command or a different schedule is 409. The request
  hash folds in the schedule id (these commands are addressed by URL path,
  not body, so the id is the only thing distinguishing "the same request" for
  the bodyless three; Amend's hash also folds in the request body).
  - *A real bug found while doing this, not assumed:* `CancelFutureAccrual`'s
    handler-level pre-check (refuse if the schedule is COMPLETED or
    CANCELLED) read the schedule's status from the GET that preceded the
    idempotency claim lookup. On a retry of an already-succeeded cancel, that
    snapshot is CANCELLED, so the pre-check would have rejected a legitimate
    replay with 422 before the claim lookup ever ran. The store's
    `CancelAccrualSchedule` no longer trusts a caller-supplied `fromStatus` as
    its guard (the old signature took one, defeating the point of a fixed
    disallowed set — a stale `fromStatus` argument equal to the current status
    would let the UPDATE succeed from any status); it now refuses COMPLETED
    and CANCELLED unconditionally in the UPDATE's WHERE clause, and the
    handler's pre-check was removed so the claim lookup runs first.
  - *What did not change:* `AmendFutureSchedule`'s handler-level
    `would_drop_recognized_periods` check still reads the *current* count of
    recognized periods before the claim lookup. A retry made after more
    periods were recognized since the first (successful) amend can therefore
    be rejected even though the original call is replayable — a narrower,
    pre-existing-shape version of the same ordering issue, left open because
    fixing it needs the claim lookup to run before the recognized-period
    count is read, which only the store can do and `AmendAccrualSchedule`
    does not currently expose that count to its own guard.
    *Resolved 2026-12-19 (B41):* the recognized-period check now runs in the
    store, after the claim lookup, so a retry replays.
  - *Tests:* `internal/handler/handler_test.go`
    (`TestSubmitAccrual_RetryUnderSameKeyReplays`,
    `TestSubmitAccrual_NoIdempotencyKey_Returns400`,
    `TestCancelFutureAccrual_RetryAfterSuccess_Replays`) and
    `internal/store/accrual_lifecycle_idempotency_integration_test.go`
    (replay for submit/amend/cancel, and same-key-different-schedule
    conflict), run against a real, disposable Postgres container. The
    existing `TestPgStore_TransitionsWithSetClause_ApplyAgainstRealDB` and
    `TestPgStore_SoD_SelfApprovalRefusedByDatabase_RealDB` were updated for
    the new signatures and now also prove a *second, newly-keyed* cancel
    attempt on an already-cancelled schedule is still refused (as distinct
    from a replay of the same key).
- **B11. The prepayment lifecycle claims an Idempotency-Key (closes A11's
  prepayment row), mirroring B10.** `ApprovePrepayment`, `ModifyPrepayment`
  and `TerminatePrepayment` now require `Idempotency-Key` and claim it via the
  same `transitionWithClaim`, targeting `targetPrepaymentSchedule`.
  - *Terminate's guard, not its journal path, is what changed.*
    `TerminatePrepaymentSchedule` no longer takes a caller-supplied
    `fromStatus`; like `CancelAccrualSchedule` it now refuses COMPLETED and
    TERMINATED unconditionally in the UPDATE's own WHERE clause. The
    handler's `COMPLETED/TERMINATED` pre-check (reading the GET's stale
    `sch.Status`) was removed for the same reason B10 removed
    `CancelFutureAccrual`'s: it would have rejected a legitimate replay
    before the claim lookup ran. The RECOGNIZE_REMAINING branch above the
    store call is unaffected and was not made claim-aware itself — it is
    already replay-safe without one: general-ledger-svc dedups the final
    settlement journal on the `schedule:TerminationPseudoPeriod` correlation
    id, and `CreatePrepaymentRecognition` dedups the evidence row on its own
    `UNIQUE(schedule_id, fiscal_period)` constraint, so a retried Terminate
    re-reads both instead of duplicating either, exactly as the handler's own
    pre-existing doc comment on that branch describes.
  - *Tests:* `internal/handler/handler_test.go`
    (`TestApprovePrepayment_RetryUnderSameKeyReplays`,
    `TestTerminatePrepayment_RetryAfterSuccess_Replays`) and
    `internal/store/prepayment_lifecycle_idempotency_integration_test.go`
    (replay for approve/modify/terminate, and a freshly-keyed terminate
    attempt on an already-terminated schedule still refused), run against a
    real, disposable Postgres container. The existing
    `TestPgStore_SoD_SelfApprovalRefusedByDatabase_RealDB` and
    `TestPgStore_TransitionsWithSetClause_ApplyAgainstRealDB` were updated
    for the new signatures.

- **Correction to B10/B11 found while adding B12 (`transitionWithClaim` never
  refreshed the caller's struct on a genuinely new, successful transition).**
  `transitionWithClaim` originally just called `createWithClaim`.
  `createWithClaim`'s own non-replay path never calls its `load` callback —
  correct for a create, whose caller-supplied struct already holds exactly
  what it is about to insert — but wrong for a transition, whose
  caller-supplied struct reflects the resource's state *before* the
  transition. The result: a genuinely new (non-replay) Submit, Approve,
  Amend or Cancel left the handler's in-memory schedule exactly as the GET
  had returned it — e.g. still `DRAFT` after a successful Submit — so a real
  client's first call to any of these got back a response whose status had
  not moved, even though the row in the database had. Only a *replay* (the
  second call under the same key) ever returned the correct, current state,
  because only the replay path calls `load`.
  - *Why the stub-backed handler tests never caught it.* Every stub
    implementation in `handler_test.go` explicitly copies the updated row
    back into the caller's struct on its own first-success path (`*sch =
    *s.schedules[...]`), independently of the claim/replay machinery. That
    was written to match the *intended* behavior, which happened to diverge
    from what `PgStore` actually did — a test double drifting from the real
    implementation it stands in for.
  - *How it surfaced.* Running the `openTestPool`-based integration suites
    (`acc_controls_hardening_pg_smoke_test.go`,
    `accrual_lifecycle_idempotency_integration_test.go`, and this pass's own
    new tests) against a real, disposable Postgres with `TEST_DATABASE_URL`
    exported — not the `tenant_isolation_test.go` `TestMain`, which starts
    its own embedded Postgres for a *different* set of tests and does not
    export `TEST_DATABASE_URL`, so every `openTestPool`-based test silently
    skips unless the variable is set from outside the test binary. The B10
    and B11 commits had only ever been verified with it unset, so this
    defect shipped in both without a real-database test ever having run
    against the new code paths.
  - *The fix.* `transitionWithClaim` is no longer a one-line call to
    `createWithClaim`; it has its own full attempt/retry loop that calls
    `load(tx, targetID)` once more, in the same transaction, immediately
    after a successful `perform` and claim insert — so both the replay path
    and the genuinely-new-success path now leave the caller's struct current.
    `createWithClaim` itself is untouched: the four aggregate creates (B3)
    never needed this and still don't.
  - *Verification.* Every B10/B11/B12 test was re-run with
    `TEST_DATABASE_URL` pointed at a real, disposable Postgres instance (not
    skipped), and the whole `internal/store` package's `-tags=integration`
    suite was run the same way afterward — all pass. This is now the
    standard this register holds every future `A11` pass to: a claim-chain
    test that only ever ran skipped is not verification.

- **B12. The ACC-09 allocation rule lifecycle claims an Idempotency-Key
  (closes A11's allocation row).** `ApproveAllocationRule` and
  `SupersedeAllocationRule` now require `Idempotency-Key`.
  - *Two different claim shapes, same table.* `ApproveAllocationRule` is a
    transition — it claims the EXISTING `rule_version_id` via
    `transitionWithClaim`, the same shape B10/B11 use. `SupersedeAllocationRule`
    is not: it mints a brand-new `rule_version_id` on every call (the handler
    generates a fresh UUID even on a retry), so it uses `createWithClaim`
    directly, exactly like `CreateAllocationRule` (B3) — the claim's target is
    the *new* version's id, and `requestHash` is computed from the request
    body plus the path's `rule_id` (never from the freshly-minted version id,
    which would make a retry's own fresh id fail to match its first attempt's
    hash). Both claim `targetAllocationRule` (`allocation_rule_version_id`);
    the `command` column disambiguates which of the two (or `CreateAllocationRule`)
    a given key was used for.
  - *Tests:* `internal/handler/handler_test.go`
    (`TestApproveAllocationRule_RetryUnderSameKeyReplays`,
    `TestSupersedeAllocationRule_RetryUnderSameKeyReplays`, the latter also
    proving a retry mints no second version and a genuinely new key against
    an already-superseded rule is refused) and
    `internal/store/allocation_rule_idempotency_integration_test.go` (replay
    for both commands, and the same already-superseded refusal), run against
    a real, disposable Postgres container per the verification note above.
- **B13. ACC-10's Approve claims an Idempotency-Key; Post is deliberately
  left as it was (closes A11's FX row).** `ApproveFXRevaluationRun` is a
  transition, claimed via `transitionWithClaim` exactly like B10/B11/B12's
  approve commands, targeting `targetFXRevaluationRun`. `PostRevaluation`
  is NOT given a claim: its own handler-level check — a run already POSTED
  returns its current state untouched, before any journal-posting work runs
  — already gives a retry the original result without a second journal,
  which is the same outcome a claim would produce, and predates this A11
  pass (it is the spec's own negative path, "Revaluation replay duplicates
  journal"). Adding `command_idempotency` on top would duplicate, not
  strengthen, a guard that already works correctly.
  - *Tests:* `internal/handler/handler_test.go`
    (`TestApproveRevaluation_RetryUnderSameKeyReplays`) and
    `internal/store/fx_revaluation_idempotency_integration_test.go` (replay
    for Approve), run against a real, disposable Postgres container per the
    verification note above.
- **B14. ACC-17's Approve and Certify claim an Idempotency-Key; Commit and
  Validate are deliberately not given one (closes A11's migration row for
  two of its three named commands).**
  - *Schema.* `command_idempotency` had no column for a migration batch.
    Migration `000023` adds `migration_batch_id` (a real FK to
    `migration_batches`), widens `chk_command_idempotency_one_target` to the
    five columns, and adds the matching lookup index — the same shape B3's
    four columns already have. The down migration refuses while any claim
    names a batch, same posture as every other `command_idempotency` change
    in this register.
  - *Approve and Certify.* Both are plain transitions —
    `ApproveMigrationBatch` (VALIDATED → APPROVED) and `CertifyMigrationBatch`
    (RECONCILED → CERTIFIED) — claimed via `transitionWithClaim` exactly like
    B10-B13's approve commands, targeting the new `targetMigrationBatch`.
    `loadMigrationBatch` is the tx-scoped counterpart of `GetMigrationBatch`
    (batch header plus crosswalk entries), used as the load callback so a
    replay — and, per the B10/B11/B12/B13 correction note, a genuinely new
    success too — carries the entries, not just the header.
  - *Commit is unaffected.* `CommitOpeningPosting`'s own
    RECONCILED/CERTIFIED/POSTED switch already answers a retry with the
    batch's current state before doing any journal-posting work, predating
    this pass (the spec's own negative path, "Commit repeated after
    timeout"). Adding a claim on top would duplicate, not strengthen, a
    guard that already works.
  - *Validate is NOT claimed — left open.* Unlike every other command this
    A11 pass closes, `ValidateOpeningBalances` does not have one fixed
    success transition: it ends in VALIDATED (`MarkMigrationBatchValidated`)
    or, on any of several validation failures, QUARANTINED
    (`QuarantineMigrationBatch`), and both are reached only after real
    external-dependency work (a chart-of-accounts read, and an AR/AP
    existence check per open-item crosswalk entry). `transitionWithClaim`
    and `createWithClaim` both assume one fixed target transition decided
    before the claim is recorded; Validate would need the claim lookup to
    gate entry to that external work BEFORE either branch runs, then record
    the claim against whichever of the two transitions actually happened —
    a different shape from every command this register has closed so far,
    and not one to retrofit without its own design pass. Today a retry of
    Validate still 422s regardless of which terminal state the first
    attempt reached, exactly as before this pass; the only change is that it
    is now a documented, scoped gap rather than an unexamined one.
  - *Tests:* `internal/handler/handler_test.go`
    (`TestApproveMigrationBatch_RetryUnderSameKeyReplays`,
    `TestCertifyMigrationBatch_RetryUnderSameKeyReplays`) and
    `internal/store/migration_batch_idempotency_integration_test.go` (replay
    for both commands, the latter also proving the crosswalk entries survive
    a replay), run against a real, disposable Postgres container per the
    verification note above. Migration `000023`'s down/up round-trip was
    also checked by hand against the same running instance, per this
    register's established convention for a schema change (A4, B4).
- **B15. ACC-14's two simple period transitions claim an Idempotency-Key;
  HardClose/Reclose/Reopen are deliberately not given one, and this table's
  prior claim about HardClose/Reclose was wrong (closes A11's period row
  for StartSoftClose/EnterCloseReview).**
  - *Schema.* Migration `000024` adds `fiscal_period_id` to
    `command_idempotency`, widens `chk_command_idempotency_one_target` to
    six columns, and adds the matching lookup index — same shape as B14's
    `000023` for migration batches.
  - *Why only two of the period commands.* `ApplyPeriodTransition` is the
    one function behind every period transition (soft-close, close-review,
    hard-close, reclose, and the reopen commands), but StartSoftClose and
    EnterCloseReview are the only callers that do nothing beyond that one
    guarded UPDATE. `HardClosePeriod`/`ReclosePeriod` (`closeWithEvidence`)
    run readiness checks, seal the period in the accounting kernel, and
    build and sign an evidence manifest before ever calling it; the reopen
    commands have their own request/approval object. Wrapping either in a
    claim is a separate, larger design question (where does the claim lookup
    sit relative to a kernel seal that already happened?), not a drop-in
    extension of this pass's pattern — so this closes only the two commands
    that fit the house shape.
  - *The new store methods.* `StartSoftCloseTransition` and
    `EnterCloseReviewTransition` each call a shared, unexported
    `periodTransitionWithClaim` — `transitionWithClaim` wrapping the
    existing `applyPeriodTransition` — with their own fixed `allowedFrom`
    and target state (`u.To` is set inside the method, not by the caller:
    the whole point of having two methods instead of one parameterised by
    target state). On a refusal (`ErrInvalidPeriodTransition`), the period
    as it actually stands is still returned, matching
    `ApplyPeriodTransition`'s own existing contract, so
    `writeTransitionErr`'s "the period is X, this needs Y" message needs no
    second read.
  - *The handler.* `simpleTransition` now takes the claimed store method as
    a function value (`apply`) instead of the `to` state string, since each
    of the two store methods already knows its own target; this avoids
    giving the `handler` package a dependency on the `store` package's
    exported command-name constants, which nothing else in this codebase
    does either.
  - *The stale claim corrected.* This table previously said "Period
    hard-close / reclose | 200 with current state". Reading
    `closeWithEvidence` while scoping this pass found that is not what the
    code does: a hard-close/reclose attempt against a period already at the
    target state answers 422 `period_already_locked`, not 200. The table
    now says what the code actually does; the behavior itself is unchanged
    by this pass.
  - *Tests:* `internal/handler/period_close_test.go`
    (`TestStartSoftClose_RetryUnderSameKeyReplays`,
    `TestEnterCloseReview_RetryUnderSameKeyReplays`, the former also proving
    a freshly-keyed soft-close attempt on an already-SOFT_CLOSE period is
    still refused) and
    `internal/store/period_transition_idempotency_integration_test.go`
    (replay for both commands; the refusal case also proves the current
    period is still returned on a real refusal, not just a replay), run
    against a real, disposable Postgres container per the verification note
    above. Migration `000024`'s down/up round-trip was also checked by hand
    against the same running instance.
- **B16. The bank reconciliation blocker cannot be switched off outside
  ENV=local (audit #14, 2026-11-28).** ACC-14 negative path 1, "hard close
  with unresolved bank break", must be blocked. `BANK_RECON_GATE_MODE=off`
  removed that blocker for every tenant and entity with a single environment
  variable, recorded only as a log line and the `bank_reconciliation_gate:
  off` field of the close reliance. It is now accepted only with `ENV=local`
  (same posture as `MTLS_REVOCATION_CHECK=off`); anywhere else `config.Load`
  refuses to start. The governed alternative already exists: an operational
  bank account without a feed is excluded on the entity's close checklist,
  a per-entity, attributed decision that the close reliance lists
  (`excluded_bank_accounts`). The default stays `enforce`.
  `SUBLEDGER_CONTROL_GATE_MODE=off` has the same shape and is left as it is
  (its documented use is until control-account mappings exist).
  Test: `internal/config/config_bankrecon_test.go`.
- **B17. A close and an ACC-16 snapshot certify only a validated trial
  balance (2026-11-28).** ACC-15 negative path 4, "snapshot built from
  unvalidated TB". After compiling, the hard close
  (`CompileValidatedTrialBalance`) and the snapshot-from-trial-balance command
  (`CompileTrialBalanceDecimal`) call general-ledger-svc's
  `POST /v1/trial-balance/{id}/validate`; a dataset that does not reconcile to
  the ledger refuses the request with 422 `trial_balance_mismatch` and nothing
  is closed or signed. The closing principal needs `GL_TRIAL_BALANCE_VALIDATE`
  in general-ledger-svc. Allocation, subledger control and revaluation keep
  the unvalidated compile (working figures, not certifications). See
  general-ledger-svc SPEC_DEVIATIONS A18. Tests:
  `internal/clients/trial_balance_validate_test.go`,
  `TestLockPeriod_TrialBalanceMismatch_Returns422AndDoesNotClose`,
  `TestCreateFinancialSnapshotFromTrialBalance_UnvalidatedTrialBalance_Returns422`.
- **B18. Evidence is signed by a rotatable ECDSA key ring, and ACC-16's
  ownership is stated (audits #5, #6; 2026-11-28).**
  - *Signing.* Close evidence (trial-balance hash, reliance manifest) and
    ACC-16 snapshots were signed with one HMAC secret (`CLOSE_SIGNING_KEY`),
    with no record of the key: a symmetric key in configuration lets anyone
    who has it forge evidence, and rotating it would have made every earlier
    signature unverifiable. They are now signed by `internal/signing` (the
    same key ring as general-ledger-svc A19): ECDSA P-256 under a PEM or
    Cloud KMS key (`CLOSE_SIGNING_KEYS`, `CLOSE_SIGNING_ACTIVE_KID`,
    `CLOSE_VERIFY_KEYS`), and migration 000026 stores `signing_key_id` with
    each signature. Verification uses the key that signed; a key that is no
    longer configured answers 503, never a false integrity failure. A signing
    failure (KMS down) refuses the close or the seal before anything is
    written. `CLOSE_SIGNING_KEY` keeps verifying what it signed (key id
    `CLOSE_SIGNING_KEY_ID`, default "legacy", also for rows with no key id)
    and signs only with `ENV=local` and no asymmetric key; the service starts
    with either `CLOSE_SIGNING_KEYS` or `CLOSE_SIGNING_KEY`.
  - *ACC-16 ownership (audit #6, "implemented twice").* The ACC-16 contract
    (FinancialSnapshot: create, seal, certify, supersede, verify, supersession;
    Draft -> Sealed -> Certified -> Superseded) is this service's
    `/v1/financial-snapshots`. general-ledger-svc's `/v1/balance-snapshots`
    is not a second ACC-16: it is the accounting kernel's signed ledger
    attestation at a watermark, an input that consolidation certification
    and the kernel's reconciliations consume, with no lifecycle of its own.
    What was genuinely duplicated was the signing scheme; both now use the
    same key ring design. Not done: a financial snapshot does not yet carry
    the id of a kernel balance snapshot as its ledger attestation.
  - *Revocation (ACC-16 negative path "signing key invalid/revoked").*
    `CLOSE_REVOKED_KEYS` names compromised key ids: they never sign, and a
    snapshot they sealed verifies as not verified with `key_revoked: true`,
    without being recorded as tampered (its content still matches its hash).
  - *Tests:* `internal/signing/signing_test.go`,
    `internal/handler/acc16_verify_integrity_test.go`
    (`TestSnapshotSigning_KeyIDsAndRotation`, including revocation),
    `internal/store/snapshot_signing_key_pg_test.go`.

- **B19. Period reperform grants for BNK-05 BR-17h (ACC-14; CTO directive ZS-BNK05-CTO-001 D3; migration `000027`).** Built per the
  directive's disposition, pending Finance Controls, Accounting and financial-close owner sign-off; default off
  (`FINCLOSE_REPERFORM_GRANTS`). The directive asks for a short-lived, single-use grant scoped to tenant, entity, book, period,
  account, action and run/certificate, tied to the period revision, consumed atomically, failing closed. Built: issue, get,
  revoke and consume (`POST /v1/close/periods/{id}/reperform-grants`, `/v1/close/reperform-grants/{id}/...`), an append-only table
  whose trigger enforces expiry, the period revision and the lifecycle against raw SQL, and outbox events with schemas.
  Interpretations a reviewer may reverse: (1) the "period revision" is the count of `period_state_transitions` rows (append-only,
  so it only grows), not a new column; a lapsed reopen window writes no transition, so consume also re-checks that the period
  accepts ordinary activity now. (2) Only OPEN or reopened-inside-its-window periods issue a grant (`OrdinaryPostingAllowed`);
  SOFT_CLOSE and CLOSE_REVIEW refuse. (3) "Book" and "certificate" are not separate scope fields: the run id names its one
  certificate, and this service has no book concept for a bank reconciliation. (4) The grant's issuer must differ from the
  amendment's requester and approver (the consumer sends both); the directive asks for independence without saying from whom.
  (5) TTL default 15 minutes, maximum one hour: my choice. Not built: no use of the grant by anything but bank-reconciliation-svc;
  the REF-05 authority mode is not consulted (see the runbook). Tests: embedded-Postgres store tests with a mutation check on each
  consume predicate (revision, state, issuer independence, expiry), handler tests, a rollback and re-apply test. Runbook:
  `docs/runbooks/acc14-reperform-grants.md`.
- **B20. Close blocks on open bank-reconciliation amendments and unresolved downstream reviews (BNK-05 CTO directive ZS-BNK05-CTO-001 D3.3/D3.4).**
  Adds `amendment_pending` and `review_required_run_ids` to the mirrored period-status account digest; `bankReconciliationIssues` emits
  `bank_reconciliation_amendment_pending` / `bank_reconciliation_review_required` and withholds the account from reliance proofs, so close
  fails closed even when a later day's certificate exists. Absent fields (older bank-reconciliation-svc) read as false, i.e. no new blocker.
  Not built: reading the effective-certificate pointer itself. Tests: `TestClose_AmendmentPendingBlocks`, `TestClose_ReviewRequiredBlocks`.
- **B21. RunSubledgerControl claims an Idempotency-Key (tracker ID-01, closes A11's RunSubledgerControl row; migration `000028`).**
  A retry after a lost response appended a second control run, so a period's control evidence could show two runs (and, for an
  EXCEPTION, two open exceptions and two `subledger-control-exception` events) for one act. The command now requires `Idempotency-Key`
  (400 `idempotency_key_required`). Interpretations a reviewer may reverse: (1) the key is checked BEFORE the subledger total and trial
  balance are recomputed (`ReplayControlRun`), so a retry returns the recorded run (200) even when general-ledger-svc or the subledger
  service is unreachable at retry time, and the answer is the original finding, not a recomputation; (2) the run, its exception and its
  event are written with the claim in one transaction (`CreateControlRunClaimed`, the house `createWithClaim`), so concurrent first
  attempts with one key record one run; (3) the same key with another request body is 409 `idempotency_key_conflict`; (4) the request
  fingerprint is the decoded request re-encoded, as for every other claimed command. No external caller of the route exists in the
  repository (checked: no service or console page calls it), so requiring the key breaks nobody. Still open from A11: VerifyTracePath,
  the mirror replay header, the reopen request, HardClose/Reclose (deliberately excluded, see B15), ACC-16 snapshot creates, and
  `expected_version` on every stateful command. Tests: `internal/store/control_run_idempotency_test.go` (real Postgres: replay returns
  the stored run, one run, one exception and one event; other request and no key refused; six concurrent attempts under one key record
  one run; another tenant does not see the claim), `internal/handler/control_run_idempotency_test.go` (retry answered while both
  dependencies fail, conflict, no key), with mutations of the pre-computation replay and the conflict check caught.
- **B22. VerifyTracePath claims an Idempotency-Key (tracker ID-01, closes A11's VerifyTracePath row; migration `000029`).** A retry
  recorded a second verification of the same check. The command now requires `Idempotency-Key`; a retry with the same key and request
  returns the FIRST verification (its id, verdict and time) even if the lineage changed in between, and records nothing; another request
  under the same key is 409. A later, deliberate re-verification uses a new key and is a new record, which is the point of keeping
  verifications append-only. No caller of the route exists in the repository. Tests: `TestTraceVerificationClaim_RetryReturnsTheFirstVerdict`
  (real Postgres), `TestVerifyTracePath_RetryUnderSameKeyReturnsTheFirstVerification` (handler).
- **B23. RequestReopen claims an Idempotency-Key (tracker ID-01, closes A11's reopen-request row; migration `000030`).** A retry
  after a lost response was answered 409 `reopen_request_pending` by the first attempt's own request, so a client could not tell
  "mine exists" from "someone else's does". The command now requires `Idempotency-Key`; the request fingerprint folds in the period id
  from the URL. Interpretations a reviewer may reverse: (1) the key is looked up after authorization (a replay is still only the
  caller's to see) and BEFORE the reopen window is judged against "now", so a late retry of a request that was accepted returns it
  rather than failing window validation (not covered by a test: the handler has no injectable clock); (2) the replay returns the
  request as it stands now (for example APPROVED), the same way every other claimed command reloads its resource; (3) a different key
  while a request is pending is still the real 409, one pending request per period. Tests: `TestReopenRequestClaim_RetryReturnsTheOriginalRequest`
  (real Postgres: replay, replay after approval, conflict, one request, one event) and `TestRequestReopen_RetryUnderSameKeyReturnsTheOriginalRequest` (handler).
- **B24. The ACC-16 snapshot creates claim an Idempotency-Key, and a snapshot read carries an explicit tenant filter (tracker ID-01;
  migration `000031`).** A retry minted a second DRAFT snapshot. Both creates (plain and from-trial-balance) now require
  `Idempotency-Key` under their own command names, so a key used for one is a conflict for the other. The key is checked before the
  trial balance is recompiled, so a from-trial-balance retry returns the first draft even while general-ledger-svc is unreachable.
  While here: `GetFinancialSnapshot` read by id alone and relied on row-level security, which the doctrine forbids (the service may
  connect as a role that bypasses it); it now filters by tenant explicitly, and a test reads another tenant's snapshot through a
  superuser pool and gets not-found. Tests: `TestFinancialSnapshotClaim_RetryReturnsTheFirstDraft` (real Postgres) and
  `TestFinancialSnapshotCreates_RetryUnderSameKeyReturnsTheFirstDraft` (handler).
- **B25. The period mirror replay is idempotent by reconciliation; no claim is added (tracker ID-01, closes A11's mirror row by analysis).**
  `POST /v1/close/periods/{id}:mirror-to-period-service` resolves the period's current state in accounting-period-svc and sends only
  the transitions that are missing, each with `expected_version` and its own downstream `Idempotency-Key` (`close-mirror-<ref>`). A
  retry therefore finds the earlier transitions already applied and sends nothing for them, so storing the caller's key would replay
  a result the reconciliation already reproduces. The header stays required (the platform contract) but is deliberately not stored.
  If a reviewer wants a stored claim anyway, the target would be the period and the answer the resolution, as for StartSoftClose (B15).
- **B26. expected_version on the commands that change an approved or active schedule (tracker ID-01, closes A11's expected_version
  half; migration `000032`).** ZS-ACC §22: "expected_version | Required for mutable pre-posting state transitions". Interpretations a
  reviewer may reverse: (1) it is required where a stale read can actually lose an update: ACC-07 Amend/Cancel and ACC-08
  Modify/Terminate act on an APPROVED/ACTIVE schedule whose CONTENT can change while its status does not (an approved schedule can be
  amended again), so two amenders who read the same schedule both succeeded and the second silently overwrote the first; (2) it is NOT
  added to submit/approve/supersede, the FX and allocation transitions or the period transitions: each moves a status the command
  guards on (`UPDATE ... WHERE status = ...`) and no content of those aggregates changes while they wait, so a version would duplicate
  the guard (the same reasoning as consolidation-svc B11 and intercompany-accounting-svc B14); (3) the version is the database's: a
  `version` column advanced by a BEFORE UPDATE trigger on every change, returned on every schedule read, which a caller cannot set or
  hold still; (4) the caller sends it as `If-Match` ("3", W/"3" or 3); none is 428 `expected_version_required`, another is 412
  `stale_version` and changes nothing; (5) the check runs inside the command's own transaction with the schedule locked, AFTER an
  Idempotency-Key replay is answered, so a retry is never refused because the version moved since the first attempt; (6) a create
  reports version 1. No external caller of these four routes exists in the repository. Tests: real Postgres
  (`TestScheduleExpectedVersion_StaleRefusedAndRacesHaveOneWinner`: version after create/submit/approve, none refused, stale refused,
  two concurrent amenders who read the same version have exactly one winner, a caller cannot set the counter; existing lifecycle tests
  updated to name the version), handler (`TestScheduleCommands_ExpectedVersion`: 428, 412 with nothing changed, success advances the
  version, replay after the version moved, the lost update refused), with mutations of the stale comparison and the requirement caught.
- **B27. Every store query carries an explicit tenant predicate (tracker XC-13).** Doctrine: Postgres RLS (FORCE) AND an explicit
  `tenant_id` filter in every query, because the runtime may connect as a role that bypasses RLS. Before this change 41 statements
  selected or updated by id alone (accrual schedules, recognitions and reversals; prepayment schedules and recognitions; allocation
  rules, runs and result lines; FX revaluation runs and items; snapshot seal, certify and supersede) plus the two dynamic status
  transitions, so a connection that bypasses RLS let tenant B read tenant A's records by id and seal and certify A's snapshot. Choices a
  reviewer may reverse: (1) the predicate's value is `tenantOf(ctx)`, the same context tenant `withRLS` writes to `app.tenant_id`, and
  `withRLS` is the only way the store opens a transaction, so the predicate and the RLS setting cannot disagree; (2) an empty tenant
  matches no row: a missing tenant fails closed as not found rather than being an error class of its own; (3) `allocation_drivers`
  has no `tenant_id` column, so its read is scoped through the parent rule (`rule_version_id IN (SELECT ... FROM allocation_rules
  WHERE tenant_id = $2)`) instead of adding a column and a migration; (4) two statements keep no predicate on purpose: the drivers
  INSERT (its rule version was just written in the same tenant-checked transaction) and `period_revision_of($1, $2)`, which already
  takes the tenant. No SQL exists outside `internal/store`. Tests: real Postgres through the test pool, which bypasses RLS as a
  superuser runtime would (`TestXC13_*` in `tenant_isolation_xc13_pg_test.go`: per aggregate, tenant B cannot read, list or transition
  A's accrual schedule, prepayment schedule, allocation rule and run, FX run, nor seal or certify A's snapshot, and A's
  record is unchanged afterwards). All five failed against the previous store and pass now; the full suite, plain and
  integration-tagged, passes.
- **B28. A replayed trial-balance compile is a success (general-ledger tracker ID-13).** general-ledger-svc now claims the
  Idempotency-Key of `POST /v1/trial-balance/compile` (its B26) and answers a retry with 200, `Idempotent-Replay: true` and the
  dataset that key compiled. The client already sent `<request id>:compile-trial-balance:<period>`, so a retried close request
  now gets the same dataset rather than a second one; but it accepted only 201 and would have read the replay as
  `ErrGLServiceUnavailable`. It now accepts 200 and 201 alike. Test: `TestCompileTrialBalance_AReplayedCompileIsAccepted`
  (failed before the change).
- **B29. Kernel seal calls carry a key of their own and check the seal they get back (general-ledger tracker ID-14).**
  general-ledger-svc now binds REOPEN and RESEAL of a period seal to the Idempotency-Key (its B27): a resend with the same key
  changes nothing and is answered with the seal as it now stands. The client used to put a fresh UUID on every call, so no resend
  could be recognised. `ApplyKernelPeriodSeal` now takes the caller's key:
  - the reopen of an approved request is keyed `reopen-request:<request id>`, so a retried approval cannot reopen twice;
  - the close's SEAL or RESEAL is keyed `period-close:<attempt>:<action>`, and the lifting of a failed close's seal is keyed
    `close-aborted:<attempt>`. The attempt is a fresh UUID per close request, not the correlation ID. A caller that retries a failed
    close under the same correlation must seal again: a key bound to the correlation would replay the first attempt's RESEAL, which
    that attempt itself lifted, answer REOPENED, and the retry could never close.
  A 200 or 201 is now checked against the state the action leads to: SEALED for SEAL and RESEAL (also after the fallback from
  RESEAL to SEAL), REOPENED for REOPEN. Any other state, or none, is `ErrGLServiceUnavailable`, never "done". A replayed REOPEN
  answered SEALED (the period was sealed again since) therefore stops the approval instead of reporting a reopen that is not there.
  Not changed, and worth a row of its own: any 409 on SEAL or RESEAL (after the fallback) is still read as "nothing to do", and a
  REOPEN 409 as "never sealed". With per-attempt keys the kernel's key conflict cannot arise from this service, but a 409 does not
  say which case it is.
  *Closed by B31 (tracker XC-15).* The 409 that mattered was not a key conflict. A retried close sends SEAL to a seal its
  aborted attempt reopened, and GL refuses that with `state_conflict`.
  Tests: `TestKernelSealCarriesTheCallersKeyAndChecksTheOutcome` (client against a stub kernel: the caller's key on every resend,
  a wrong or missing state is an error for each action, the RESEAL→SEAL fallback is checked as a SEAL), `TestARetriedCloseSealsUnderANewKey`,
  and key assertions in the existing close, reopen, re-close and abort tests. Mutation checks: 6 of 6 caught (the kernel's own key
  sent instead of the caller's, the outcome not checked, REOPEN checked against SEALED, the close and the abort keyed by the
  correlation, the reopen keyed at random).
- **B30. A hard close the period authority accepted keeps its kernel seal (tracker PC-01).** In authoritative
  mode (`PERIOD_SERVICE_MIRROR=authoritative`) the close seals the period in GL, then commands REF-05's HARD_CLOSE,
  then records the close locally. If the local step failed after REF-05 accepted, the deferred block lifted the
  seal. REF-05 then said HARD_CLOSED while GL took postings again, the race PC-01 is about, until someone retried.
  The seal now stays once REF-05 has accepted (logged at error level). A retry completes the close, as the
  existing comment intended. A close REF-05 refuses still lifts its seal: the period is closed nowhere.
  Tests: `TestAuthority_HardClose_LocalFailureAfterREF05Accepted_KeepsTheKernelSeal` (failed before:
  `SEAL,REOPEN`; checks the retry completes and nothing lifts the seal) and
  `TestAuthority_HardClose_RefusedByREF05_LiftsTheKernelSeal`.
  Not covered: `close_workflow_refs` are append-only and stay APPROVED. REF-05 was not seen to refuse a ref
  it has already been shown, so a HARD_CLOSE ref from a close REF-05 refused might be replayed to REF-05
  directly, closing the period there without a GL seal. Tracker XC-14, to confirm first.
- **B31. A retried close seals a period its aborted attempt reopened (tracker XC-15).** A hard close that fails after it
  sealed the period in GL lifts its seal, so GL's seal is REOPENED. The retry sends SEAL, and GL refuses SEAL of a
  reopened seal with 409 `state_conflict`. `ApplyKernelPeriodSeal` read every 409 as "nothing to do", so the retry
  completed: the period was HARD_CLOSED here while GL accepted postings into it. That is the race PC-01 closed (ACC-15
  "posting races close transition"), back through an ordinary retry, and aborted closes are common (a trial-balance
  mismatch, an evidence upload or GL being briefly unavailable).

  A 409 is now read by its code and is never a success on its own:
  - `state_conflict` on SEAL means the seal was reopened: the client seals it again with RESEAL, under the attempt's
    key, and checks that the answer is SEALED;
  - `state_conflict` on RESEAL means there is no reopened seal: SEAL, as before;
  - `state_conflict` on REOPEN means the period is not sealed: nothing to reopen, as before.

  One switch only: if the other action is refused too, the seal moved under the request and the close stops. Any
  other 409 is an error and the close fails closed: `idempotency_key_conflict` (a key used for another request, now a
  separate code in GL, general-ledger B31), an unknown code, or no code at all.

  The RESEAL is this attempt's own seal. If the retry fails as well, it lifts the seal again, and a later attempt can
  still close.

  Tests:
  - `internal/handler/kernel_seal_retry_test.go` drives close, abort and retry through the real client against a
    ledger that keeps state, as GL's store does. It failed before the fix: HARD_CLOSED with GL's seal REOPENED.
  - `internal/clients/kernel_test.go`: RESEAL after a refused SEAL; every other 409 is an error.

  Mutation checks: 6 of 6 caught.

  Deploy order does not matter. Against a GL that still sends `state_conflict` for a key conflict, a key conflict
  on SEAL cannot happen (SEAL claims no key). On RESEAL it falls back to SEAL as before, and if that is refused too the
  close now stops. On REOPEN it reads as "not sealed", as before.

  The closing principal needs `GL_PERIOD_REOPEN` to RESEAL. The aborted-close lift already needs it; without it the
  retry fails closed (503).

  Tracker XC-15 first rated this low risk, on the grounds that close-svc keys are per attempt. That was wrong: the
  conflict that matters is the seal's state, not the key.

- **B32. The reclose certifier differs from the reopen requester, and an unrecorded preparer blocks the close (tracker PC-02,
  2026-12-18; A6).** ACC-14 §17: "close certifier independent from preparers where required". A6 compared the certifier
  with the principal who brought the period into the state being closed from, plus (for a hard close) the soft-closer. Two
  gaps remained:

  1. **The reopen requester could reclose.** A reclose was checked only against the reopen's approver. So accountant A asks
     for the reopen, controller B approves it, A makes the corrections the reopen was for, and A recloses: A certifies A's own
     corrections. Now the requester of the reopen behind the period's latest move into AUTHORIZED_REOPEN is a preparer too
     (403 `certifier_not_independent`). Only the current reopen counts: whoever asked for an earlier, already reclosed reopen
     prepared nothing in this one. The store reads it with `GetCurrentReopenRequester` (the latest AUTHORIZED_REOPEN
     transition, joined to its reopen request; explicit tenant predicates on both).
  2. **No record meant no check.** When no transition into the state was on record, the preparer was "" and the check
     passed. Every period this service moves has its transitions (the only state writer records one in the same
     transaction), so this only covered rows written around the service, but it failed open. Now a missing soft-closer,
     close-review preparer, reopen approver or reopen requester (including an AUTHORIZED_REOPEN transition not linked to its
     request) is refused with 409 `preparer_not_recorded`, before the kernel seal and before anything is compiled. Legacy
     periods are unaffected: migration 000018 mapped LOCKED/CLOSED to HARD_CLOSED, and their reopen goes through
     `ApproveReopen`, which records both.

  Both checks run in `certifierIndependent` (handler), in this order: every preparer must be on record (409), then none may be
  the certifier (403). REF-05 enforces no separation on reclose (its `NeedsSoD` covers HARD_CLOSE and AUTHORIZE_REOPEN), so
  ACC-14 is stricter here; REF-05 never sees a reclose ACC-14 refused.

  *Update 2026-12-19: (a) is built (B43); (b) waits for the reliance contracts (tracker PC-02c).*
  **Not covered (decisions, see tracker PC-02b):** (a) whoever approved a bank-account exclusion or removed a checklist
  control the close relies on is not treated as a preparer; (b) the certifiers of the controls and bank reconciliations the
  close relies on are not known here (the reliance manifest records run ids, not principals). Both turn on "where required",
  which the spec leaves to policy.

  Tests: `internal/handler/pc02_certifier_test.go` (requester refused and an independent principal allowed; only the
  current reopen's requester excluded across two reopen cycles; hard close with no transition, no soft close or no close
  review on record; reclose with no transition, a reopen not linked to its request, or a linked request missing), and
  `internal/store/pc02_reopen_requester_integration_test.go` (real Postgres: before any reopen, after a hard close, first
  and second reopen, another tenant, an unlinked latest transition). The handler stub answers a period with no transitions
  at all as prepared by `seed-preparer`, standing for the many fixtures seeded straight into a state; `strictTransitions`
  turns that off (the PC-02 tests and the REF-05 mirror tests use it). Mutation checks: 7 of 8 caught; the survivor removes
  the transition subquery's tenant predicate, which the join's own tenant predicate makes unobservable (another tenant's
  transition can only yield "").
  Added the same day: failure (a preparer lookup that errors gives 503 `store_unavailable`, the period does not move, and
  the same command succeeds once the store is back) and recovery (a close refused for independence never calls the
  accounting kernel, so it cannot leave the ledger sealed for a period still open here; moving the check after the seal
  fails this test).

- **B33. ACC-07 accrual schedules publish their lifecycle as events (tracker PC-03a).** The spec's ACC-07 row lists
  "AccrualCreated; AccrualApproved; AccrualRecognitionDue; AccrualRecognized; AccrualReversed". The service now writes
  four of them to the transactional outbox, in the same transaction as the state change, as
  `com.zoikosuite.accounting.accrual-schedule.{created,approved,recognized,reversed}` (aggregate `accrual-schedule`, the
  schedule id as aggregate id). Decisions:
  1. **No AccrualRecognitionDue.** This v1 has no "due" state: a recognition is created and posted in one command, as for
     allocation and FX runs (A12). Emitting "due" with nothing behind it would be a fact that never happened.
  2. **One event per fact, never per call.** A replayed create, approve, recognition or reversal returns the stored row
     and writes no event; concurrent recognitions of the same (schedule, period) publish once. If the event cannot be
     written, the state change rolls back with it.
  3. **Exact money.** Amounts are read back from Postgres as NUMERIC text (`900.10`), never formatted from a float, and
     the schemas carry them as decimal strings.
  4. **Who and why.** `actor_id` is the principal who made the change (creator, approver, recogniser, reverser);
     `legal_entity_id` comes from the schedule row. The correlation id is the caller's `X-Correlation-ID` (trimmed); with
     none, recognition falls back to `<schedule>:<period>` and reversal to its own business key, so a retry carries the
     same id. It travels in the request context (`middleware.WithCorrelationID`).
  5. **Amend and cancel publish nothing.** The spec's ACC-07 row names no event for them; left for a later pass if a
     consumer needs them.
  No consumer subscribes yet; the catalogue lists the four types with consumers "Not yet declared".

  Tests: `internal/store/pc03a_accrual_events_integration_test.go` (real Postgres: each fact once across replays, envelope
  correlation/actor/legal entity and exact amounts, no "submitted" or "due" event, nothing visible to another tenant;
  eight concurrent recognitions publish once; a refused outbox insert leaves no recognition behind and the retry
  succeeds), `internal/handler/pc03a_correlation_test.go` (caller id trimmed and passed on; business-key fallback). Every
  outbox row is checked against its JSON schema by the store suite's contract verification. Mutation checks: 10 of 10
  caught (no created/approved/reversed event, a replay that publishes, rounded amount, wrong legal entity, dropped
  correlation, wrong actor, caller id ignored, no fallback).

- **B34. ACC-08 prepayment schedules publish their lifecycle as events (tracker PC-03b).** The spec's ACC-08 row lists
  "RecognitionScheduleCreated; RecognitionPeriodPosted; RecognitionScheduleModified; RecognitionScheduleCompleted". The
  service writes them to the transactional outbox in the transaction that makes each true, as
  `com.zoikosuite.accounting.prepayment-schedule.{created,period-posted,future-periods-amended,completed}`, plus
  `terminated`. Decisions:
  1. **`future-periods-amended`, not `modified`.** The event catalogue's §27 lint forbids a generic CRUD verb for a
     material fact; the command is ModifyFutureSchedule and only periods not yet recognized change, so the name says
     that. The event carries the total and period count before and after.
  2. **`terminated` is added.** The spec's list has no event for TerminateSchedule, but termination is the other way a
     schedule ends and the only one that can leave a balance unrecognized (WRITE_OFF). Without it a consumer waiting for
     `completed` never learns the schedule stopped. It carries the reason, the final balance treatment and the
     `remaining_balance` left (the written-off amount; zero once a RECOGNIZE_REMAINING settlement is recorded).
  3. **The termination settlement is a posted period.** RECOGNIZE_REMAINING posts one journal, recorded under the
     pseudo-period `TERMINATION`; its `period-posted` says `recognition_kind` TERMINATION_SETTLEMENT (otherwise
     PERIODIC). The row does not store the ledger period it posted to; `journal_id` leads to it.
  4. **Running balance on every event.** `recognized_total` and `remaining_balance` are computed in the same transaction
     from the recognition rows (the spec's evidence list names "remaining balance"), as exact NUMERIC text.
  5. **Approval and activation publish nothing**; the spec's ACC-08 row names no event for them.
  6. **Who acted.** Modify and Complete now take the acting principal (the schedule row records neither); completion is
     attributed to whoever ran the final recognition. Correlation id as B33 (caller's, else the recognition or settlement
     business key; terminate shares the settlement's).
  7. **Once per fact.** Replayed commands and recognitions write nothing; completion is guarded ACTIVE to COMPLETED, so
     concurrent or repeated completes publish once. Completion runs in its own transaction after the final
     recognition (as before); if it fails, retrying that recognition replays it and completes the schedule.
  A modify that races a missing schedule now answers not found instead of invalid transition (it reads the previous
  values first). No consumer subscribes yet; the catalogue lists the five types with consumers "Not yet declared".

  Tests: `internal/store/pc03b_prepayment_events_integration_test.go` (real Postgres: each fact once across replays with
  correlation, actor, legal entity, exact amounts and the running balance; write-off and recognize-remaining
  terminations; eight concurrent recognitions and eight concurrent completions publish once; a refused outbox insert
  leaves the modify and the completion undone and the retry succeeds) and `internal/handler/pc03b_prepayment_events_test.go`
  (correlation and actor reach the store on create, recognition with completion, modify with If-Match kept, and
  terminate). Every outbox row is checked against its schema; dropping a schema field fails the suite. Mutation checks:
  17 of 17 caught. Load, measured once: 960 recognition calls (each period sent twice) from 20 workers in 0.47 s, p50
  5.4 ms, p99 94 ms, no errors, exactly 480 events.

- **B35. ACC-09 allocation rules and runs publish the rest of their lifecycle (tracker PC-03d).** The spec's ACC-09 row
  lists "AllocationRuleActivated; AllocationRunCalculated; AllocationRunPosted; AllocationRunFailed"; Posted was already
  emitted (A12). The other three are now written to the outbox in the transaction that makes each true:
  `accounting.allocation-rule.activated`, `accounting.allocation-run.calculated`, `accounting.allocation-run.failed`.
  Decisions and fixes:
  1. **Only a real change publishes.** Calculation is now guarded PLANNED to CALCULATED (it was an unguarded update), and
     a second calculation is refused. Activation publishes only from the call that moves the version APPROVED to ACTIVE.
     Posting is now guarded too: two reprocesses of one FAILED run racing used to both mark it POSTED and publish
     `posted` twice; the loser now finds it POSTED and returns quietly. A POSTED run can no longer be marked FAILED.
  2. **Each failed attempt is a fact.** A reprocess that fails again publishes `failed` again, with `previous_status`
     FAILED, so a consumer can tell a first failure from a repeated one.
  3. **The calculated event shows reconciliation.** It carries the recorded result lines, their `allocated_total` and the
     `source_amount`, as exact NUMERIC text, so a reviewer sees an allocation that does not reconcile to its source (the
     spec's failure rule). `activated` carries the rule version's drivers and weights.
  4. **A reprocess that posts now activates the rule.** Before, a rule whose first execution failed stayed APPROVED after
     its reprocess succeeded, and would never have published `activated`.
  5. **One correlation id per request.** Execute and reprocess take the caller's `X-Correlation-ID` once (else mint one)
     and pass it to every store write; before, each call minted its own when the caller sent none. These functions take
     correlation and actor as arguments, like `MarkAllocationRunPosted` already did.
  Not changed: `allocation-run.posted` keeps `source_amount` as a JSON number (its published schema says number;
  changing the type would break the contract).

  Tests: `internal/store/pc03d_allocation_events_integration_test.go` (real Postgres: lifecycle with refusals, two failed
  attempts then a post, a second post and a late failure refused quietly, activation once; another tenant can neither
  move nor publish about the rule or run; eight racing posts and eight racing activations publish once; an unreconciled
  run shows both totals; a refused outbox insert leaves the run PLANNED and the retry succeeds) and
  `internal/handler/pc03d_allocation_events_test.go` (one correlation id and the executor on every write, caller's or
  minted, on success and failure; reprocess posts and activates). Mutation checks: 13 of 14 caught; the survivor drops
  the tenant predicate from the driver query, which the guarded update's tenant predicate makes unobservable. Load,
  measured once: 200 runs calculated, posted and activated from 20 workers in 0.28 s, p99 145 ms for the four calls, no
  errors, 200/200/1 events.

- **B36. ACC-10 revaluation runs publish calculated, approved and reversed (tracker PC-03e).** The spec's ACC-10 row
  lists "RevaluationCalculated; RevaluationApproved; RevaluationPosted; RevaluationReversed"; Posted was already emitted
  (A12). The other three are now written to the outbox in the transaction that makes each true, as
  `accounting.fx-revaluation-run.{calculated,approved,reversed}`. Decisions:
  1. **Calculated at creation.** This v1 calculates a run from its items and closing rates when it is started and stores
     it in REVIEW (the spec's Planned and Calculated collapse into that step), so `calculated` is published by the call
     that inserts the run. A reversal run is a calculated run too, with `reversal_of_run_id` set; asking to reverse the
     same run again returns the existing reversal and publishes nothing.
  2. **Reversed when the reversal posts.** The prior revaluation is undone when its reversal run is posted to the ledger,
     not when the reversal is calculated or approved, so `reversed` is published there, on the prior run's aggregate,
     beside the reversal run's own `posted`. If it cannot be written, the reversal is not marked POSTED either.
  3. **Exact amounts and the booked net.** Items carry every amount and the closing rate as exact NUMERIC text (rates
     to six decimals); `net_gain` is what the posting journal books to the gain/loss account (assets' adjustments as
     gains, liabilities' as losses, as `fxRevaluationJournalLines`).
  4. **Correlation.** Start, reverse and approve pass the caller's `X-Correlation-ID` (trimmed) through the request
     context; no store signature changed.

  Tests: `internal/store/pc03e_fx_revaluation_events_integration_test.go` (real Postgres: lifecycle with start and
  approve replays and a refused second approval, an ordinary post reverses nothing; a reversal is calculated once,
  reversed only when posted and only once; eight racing reversal requests make one reversal and eight racing posts one
  reversed event; a refused outbox insert leaves the reversal APPROVED and the retry posts it and publishes both) and
  `internal/handler/pc03e_fx_revaluation_events_test.go`. Mutation checks: 13 of 13 caught. Load, measured once: 200
  runs started, approved and posted from 20 workers in 0.39 s, p99 193 ms, no errors, 200 of each event.

- **B37. ACC-16 financial snapshots publish created, sealed, certified and superseded (tracker PC-03f).** The spec's
  ACC-16 row lists "FinancialSnapshotCreated; FinancialSnapshotSealed; FinancialSnapshotCertified;
  SnapshotIntegrityFailed"; IntegrityFailed was already emitted (A12, PC-03c). The other three are now written to the
  outbox in the transaction that makes each true, as `accounting.financial-snapshot.{created,sealed,certified}`, plus
  `superseded`. Decisions:
  1. **Superseded is published although the spec does not list it.** The state model is Draft, Sealed, Certified,
     Superseded; reporting, audit, tax and evidence consume a certified snapshot (§23), and they must hear when it is
     replaced. The event carries the status it left (SEALED or CERTIFIED) and the replacement's id.
  2. **Only the call that moves the row publishes.** Seal, certify and supersede are guarded UPDATEs (`status = <from>`)
     with `RETURNING`; a second, racing or other tenant's call finds no row, answers invalid transition and publishes
     nothing. A claimed create publishes on the inserting call only; a replay loads the stored snapshot.
  3. **No signature in any event, and no content.** Like `integrity-failed`, the events carry the sealed content hash
     and the signing key id; the signature is checked through VerifySnapshotIntegrity, which holds the key. The content
     is read with GetSnapshot. `certified` carries the hash read back from the row, tying the certification to the
     content it covers.
  4. **Who sealed and who superseded.** The table has no column for either; `SealFinancialSnapshot` and
     `SupersedeFinancialSnapshot` (now `SupersedeFinancialSnapshotClaimed`, B38) take the principal, and the event (actor and `*_by_principal_id`) is where it is
     recorded.
  5. **Correlation.** Each command passes the caller's `X-Correlation-ID` (trimmed) through the request context. A
     supersession is two writes (the replacement's `created` and the prior's `superseded`); both get the caller's id or,
     without one, one id minted for the request. That the two writes were separate transactions was a pre-existing gap,
     found here and fixed by B38 (tracker PC-03h).

  Tests: `internal/store/pc03f_snapshot_events_integration_test.go` (real Postgres: lifecycle with a create replay and
  refused second seal, certify and supersede, the signature in no payload; a key-less seal and a supersede from SEALED;
  another tenant moves and publishes nothing; eight racing creates under one key, seals, certifies and supersedes each
  win once and publish once; a refused outbox insert leaves no snapshot and an unused key, or the snapshot SEALED, and
  the retry succeeds) and `internal/handler/pc03f_snapshot_events_test.go`. Mutation checks: 17 of 17 caught. Load, measured
  once: 200 snapshots created, sealed and certified from 20 workers in 0.26 s, p50 14.6 ms, p99 145 ms, no
  errors, 200 of each event.

- **B38. ACC-16 SupersedeSnapshot is one claimed transaction (tracker PC-03h).** It created the replacement DRAFT and then,
  in a second transaction, marked the prior SUPERSEDED, with no Idempotency-Key. A retry after a lost response, or a
  second request racing the first, created another DRAFT (published as `created` since B37) that superseded nothing and
  answered 500 `supersession_not_recorded`; a failure between the two writes did the same. Now:
  1. **One transaction.** `SupersedeFinancialSnapshotClaimed` locks the prior (`FOR UPDATE`), checks it is SEALED or
     CERTIFIED and of the replacement's legal entity, inserts the replacement, marks the prior SUPERSEDED pointing at it
     and publishes both events, or does none of it. Whether the prior can be superseded is decided there, under the
     lock; the handler's own status pre-check is gone, because it turned the retry of a successful supersession into 422.
  2. **Idempotency-Key required** (like the two creates, B24), under its own command name, with the prior's id folded
     into the request hash: a retry returns the first replacement (200), the key reused for another prior or for a create
     is 409, a missing key is 400. No migration: the claim names the replacement in `financial_snapshot_id`.
  3. **The same request twice at once** both find no claim; the second waits on the prior's lock and then finds it
     SUPERSEDED by its own key, whose claim is now visible. That is a retry, so the attempt is rolled back and run again,
     and the second run replays instead of answering 422. Different keys racing leave one replacement; the losers'
     replacements roll back with their 422.
  4. **API change.** `POST /v1/financial-snapshots/{id}/supersede` now requires `Idempotency-Key`; the 500
     `supersession_not_recorded` answer no longer exists. No other service calls this route (checked); a client that
     sent no key gets 400 `idempotency_key_required`.

  Tests: `internal/store/pc03h_snapshot_supersede_integration_test.go` (real Postgres: retry replays the first
  replacement; key conflicts across priors and with a create; missing key; refused supersedes of a missing snapshot, a
  DRAFT, another legal entity's replacement and another tenant's snapshot leave no replacement and no event; eight keys
  racing leave one replacement, one key racing answers one replacement eight times; a refused `superseded` outbox insert
  rolls the replacement back and the retry under the same key succeeds) and
  `internal/handler/pc03h_snapshot_supersede_test.go` (replay 200, 409, 422 without an orphan, 400 without a key, 404).
  Red first: both handler tests failed on the old code (retry 422, no key 201). Mutation checks: 9 of 9 caught; the
  same-key race mutation caught in 4 of 4 runs. Load, measured once: 100 supersessions each sent twice under its key
  from 20 workers in 0.24 s, p99 142 ms, no errors, 100 replays, 100 superseded events, no extra snapshot.

- **B39. ACC-18 publishes LineageVerificationFailed, LineageGapDetected and LineageProjectionRebuilt (tracker PC-03g;
  migration `000033`).** The spec's ACC-18 row lists all three; none was emitted. Now, in the transaction that records
  each fact:
  1. **`accounting.lineage-verification.failed`** when VerifyTracePath finds no recorded edge for the path. Aggregate the
     verification; a retry under the same Idempotency-Key replays and publishes nothing; a verified path publishes
     nothing.
  2. **`accounting.lineage-projection.gap-detected`** once per gap, for each posted journal a RebuildLineageProjection
     finds without an edge (in its first scan, or still open after it), with `repaired` true only when the rebuild's
     second scan found the gap closed and its edge is recorded (checked in the same transaction): a gap quarantined
     while the rebuild ran also leaves the second scan, and it was accepted, not repaired. "Once" is held by `lineage_gap_detections` (tenant, from, journal), inserted with
     `ON CONFLICT DO NOTHING ... RETURNING` in the same transaction: a later rebuild, or a concurrent one, that sees the
     same gap publishes nothing more. The table is append-only evidence (000014's reject trigger), under FORCE RLS; its
     down migration refuses while rows exist, since dropping them would make the next rebuild report every gap again.
  3. **`accounting.lineage-projection.rebuilt`** once per rebuild, with the status it leaves (CURRENT or DEGRADED), what
     it checked, found, recorded and left open, and the quarantined count. The status row, the detections and both
     events are one transaction (`CompleteLineageRebuild`); before, the final status was a separate write.
  Decisions a reviewer may reverse: gaps are detected only by the rebuild command, never by the VerifyLineageCompleteness
  query (a query does not publish); a gap reported once is not reported again when a later rebuild repairs it (the
  rebuilt event counts repairs). Concurrent rebuilds of one entity take turns on its status row, which the transaction
  writes first; detections are also inserted in a fixed order.

  Tests: `internal/store/pc03g_lineage_events_integration_test.go` (real Postgres: a failed verification once across a
  replay, none for a verified path; a rebuild reports found, unrepaired and mid-rebuild gaps with the right `repaired`
  and counts, and does not count as repaired a gap closed by a quarantine during the rebuild or one whose edge another
  writer recorded after the second scan, a second rebuild reports only the new gap, an empty rebuild reports none; tenants detect their own gaps;
  one tenant's edge does not repair another tenant's gap; eight concurrent rebuilds listing the gaps in different orders report each once and eight verifications under one key
  fail once; a refused gap-detected insert records no status, detection or rebuilt event and the retry reports the gap;
  detections refuse update and delete) and `internal/handler/pc03g_lineage_events_test.go` (correlation and actor on
  verify and rebuild; the rebuild passes its first scan as found and what is left as remaining). Mutation checks: 11 of
  12 caught; the survivor (dropping the sort) is equivalent while the status row is written first. The edge-backed
  `repaired` rule, added after review, has its own six (red first: a quarantined gap was reported repaired), 6 of 6
  caught. Load, measured once:
  200 rebuilds over 10 entities of 20 gaps and 200 verifications from 20 workers in 0.26 s, p99 129 ms, no errors,
  exactly 200 gap-detected events.
- **B40. ACC-06 refuses to re-run a broken control, adds ReperformControl, and publishes AccountingControlRunStarted and
  ControlReperformed (tracker PC-04; migration `000034`).** A1 finding 1 was that a break is "resolved" by running the
  control again until it matches: the close gate reads a control's latest run, so a second run hid the first one's
  unresolved break. Now:
  1. **Start guard.** A run of a control (entity, period, subledger, book) whose latest run is an uncertified
     `EXCEPTION`, not yet reperformed, is refused: 422 `control_has_unresolved_exception` while its exception is OPEN or
     ASSIGNED, 409 `control_requires_reperformance` once it is RESOLVED. The handler checks before measuring, so a
     refused run calls no subledger service and compiles no trial balance; the store checks again under the control's
     transaction-scoped advisory lock, so two racing runs cannot both pass. A rejected (FAILED) break still refuses a
     fresh run until its exception is resolved: a rejection records that the control failed, it does not explain the
     break, so reject-then-rerun cannot clear it either; once resolved, a fresh run is a new attempt (a rejected run is
     terminal and is not reperformed). A MATCHED or certified latest run does not block (on-demand re-runs of a passing
     control stay possible); another book, period, subledger or entity is another control.
  2. **ReperformControl**, `POST /v1/subledger-control/runs/{id}/reperform`: permission `SUBLEDGER_CONTROL_RUN` on the
     run's entity, `Idempotency-Key` required (a retry returns the first reperformance, 200, without measuring again;
     the key cannot be reused for another run or for `RunSubledgerControl`). `{id}` must be its control's latest run (409
     `control_run_not_latest`), uncertified (409 `control_already_certified`), not already reperformed (409
     `control_already_reperformed`) and, if it broke, its exception RESOLVED (422 `control_has_unresolved_exception`).
     The new run measures the control account `{id}` measured (no mapping lookup, so a mapping changed since cannot
     turn it into another control), names `{id}` in `reperformance_of_run_id`, and is placed after `{id}` in `run_at`
     even if this instance's clock is behind, so it is the run the close gate reads. Lock, checks, the run, its own
     exception if it still breaks, both events and the claim are one transaction. Two reperformances of one run under
     different keys record one; the same request sent concurrently is answered with the one run (the PC-03h same-key
     pattern).
  3. **Certification.** A reperformed run can be neither certified nor rejected (409 `control_already_reperformed`):
     its reperformance replaced it. Maker-checker follows the chain: whoever resolved the exception of any run the
     certified run reperformed, directly or further back, cannot certify it (403 `control_self_certification`), as
     well as the run's own author.
  4. **Events.** `accounting.control-run.started` for every run, from either command, with
     `reperformance_of_run_id` empty for a run started on its own; `accounting.control-run.reperformed` for every
     reperformance, with the prior and new status and the new measurement. Both written to the outbox in the run's
     transaction; schemas in `contracts/events`, catalogue entries (consumers not declared: §23 names ACC-06
     consumers only for ControlExceptionRaised and ControlCertified). Also fixed: the
     `period.subledger-control-exception` schema typed its three amounts `integer` (it was inferred from whole-number
     samples); they are money with cents, now `number`. A reperformance that still broke by 4.50 would have failed the
     contract.
  5. **Migration 000034.** `reperformance_of_run_id` (foreign key to the run; a unique partial index allows one
     reperformance per run, so a control's history is one chain), added to the append-only finding the 000025 trigger
     protects. The down migration refuses while any reperformance exists, since dropping the column would erase which
     run replaced which.
  Decisions a reviewer may reverse:
  - Planned and Running are not persisted states. A run is measured and recorded in one synchronous request, so
    `started` is published with the outcome already known; nothing schedules runs ("scheduled and on-demand" is
    on-demand only). Exception/Passed is the run's status, Reperformed is "named by a later run", Certified/Failed is
    its certification.
  - A RESOLVED `EXCEPTION` run may still be certified without being reperformed (the 2026-11-05 behaviour, e.g. for an
    explained timing difference). The spec's state model routes Exception through Reperformed; refusing that is an
    Accounting decision (tracker PC-04a).
  - A passing, uncertified run may be reperformed (Passed → Reperformed), and run again on its own.
  - `HasUnresolvedException`, which guards `RemoveCloseRequirement`, still reads the control's latest run across
    periods, so a later period's run hides an earlier period's unresolved break from that one check (tracker PC-04b);
    the close gate reads each period's latest run and is unaffected.
  - "Deterministic re-performance" is not met: a reperformance re-reads live totals, so it cannot reproduce the prior
    measurement until the population is frozen (A2, tracker PC-05).
  Frontend impact: after an EXCEPTION, the UI resolves the exception and calls `/reperform`; `POST /runs` for that
  control is refused until then.

  Tests: `internal/store/pc04_control_lifecycle_integration_test.go` (real Postgres: started for every run; a break
  refuses a re-run before and after resolution and is reperformed, the reperformance is the latest run even with a
  clock behind, publishes started and reperformed with exact cents, and replaces the prior for certification; a chain
  of reperformances keeps maker-checker back to the first resolver; a rejected break refuses a fresh run until it is
  resolved; not-latest, unknown, other-period and
  other-account reperformances record nothing; a break holds only its own book, period, subledger and entity; a retry
  replays and the key cannot be reused across runs or commands; 8 racing breaking runs record one, 8 racing
  reperformances record one, 8 same-key reperformances answer with one; another tenant's runs are invisible; a failed
  reperformed event records nothing and the retry succeeds; the database refuses a rewritten pointer (P0001), a second
  reperformance (23505) and a dangling one (23503); end to end over HTTP with the caller's correlation id, no trial
  balance for a refused run and no mapping lookup for a reperformance) and
  `internal/handler/pc04_control_reperform_test.go` (status codes and error codes of every refusal, authorization on
  the prior run's entity, a retry answered while the ledger is down, the frozen control account). Four existing tests
  encoded finding 1 (a later MATCHED run clearing an unresolved break in the same period) and now use a later period or
  expect the refusal. Mutation checks: 21 of 22 caught (start guard, rejected break, handler pre-check, control lock, both events, every refusal, same-key retry, certify of a replaced run, chain maker-checker, other-control check, run_at placement, frozen account, HTTP codes, tenant filter, unique index, append-only pointer, command-scoped replay); the survivor (no tenant filter on the reperformed-by lookup) is equivalent while pointers are only written by the store within a tenant: run ids are globally unique and the unique index allows one pointer per run. The racing-starts test slows each insert with a test-only trigger, so it fails deterministically without the lock (the first version did not). Load, measured once: 1,000 calls (20 workers each running 10 break, refused re-run, reperform and fresh-run cycles, plus 4 workers contending on one control) in 0.66 s, p50 10 ms, p99 106 ms, no errors, exactly 200 reperformed events. Migration 000034 down then up applies cleanly with no reperformances and is refused, leaving the column, once one exists.

- **B41. ACC-07/08 amendments need an independent approval and step a schedule version (tracker PC-06; migration
  `000035`).** Closes the approval and versioning half of A3. Now:
  1. **Request.** `POST /v1/accruals/{id}/amend` and `POST /v1/prepayments/{id}/modify` record a
     `PENDING_APPROVAL` amendment and answer 202 with it; the schedule's terms do not change. Body: `total_amount`,
     `period_count` and a required `reason` (400 `missing_fields` without one). Permission `ACCRUAL_AMEND` /
     `PREPAYMENT_MODIFY`; `Idempotency-Key` and `If-Match` as before. Refused with 409
     `schedule_has_recognized_periods` once any period is recognized (the re-spread is PC-06a), 409
     `schedule_amendment_pending` while another amendment waits (one pending per schedule, also a unique partial
     index), and when the schedule is not APPROVED/ACTIVE.
  2. **Decide.** `POST /{id}/amendments/{amendment_id}/approve` (permission `ACCRUAL_APPROVE` / `PREPAYMENT_APPROVE`,
     optional note) by anyone but the requester (403 `self_approval_forbidden`, also a `sod_` CHECK constraint), and
     `POST .../reject` with a required reason. Approval re-checks under the schedule's row lock: still amendable, no
     period recognized since the request, schedule version unchanged since the request (409
     `schedule_amendment_stale`). Then, in one transaction, the amendment becomes APPROVED, the schedule takes its
     terms and `schedule_version` + 1, and the event is written to the outbox. A decided amendment cannot be decided
     again (409 `schedule_amendment_not_pending`); an unknown one, or one of another schedule, is 404
     `schedule_amendment_not_found`. `GET /{id}/amendments` lists the history (view permission). Rejection has no
     separation rule, so the requester withdraws a request by rejecting it; a pending amendment left on a cancelled or
     terminated schedule can only be rejected.
  3. **Recognition.** `RunAccrualRecognition` and prepayment recognition answer 409 `schedule_amendment_pending` while
     an amendment waits. Each recognition instance stores the `schedule_version` its amount was computed from.
     Recognition takes the schedule row `FOR SHARE` and approval takes it `FOR UPDATE`, so they serialize: an approval
     either sees the recognized period and refuses, or the recognition waits and computes from the new terms. A
     recognition computed from old terms that commits after an approval is recorded as it happened (logged), then
     further recognition is refused with 409 `schedule_spread_undecided` until Accounting decides PC-06a; a replay of
     an already recorded period is still answered.
  4. **Database guards.** A trigger on both schedule tables refuses any change to `total_amount`, `period_count` or
     `schedule_version` unless the version steps by exactly one and an APPROVED amendment names exactly those terms for
     that version; raw SQL cannot amend a schedule without one. Amendments cannot be deleted, and only the decision
     columns of a pending one can change. The decision-shape CHECK is NULL-safe (`IS NOT DISTINCT FROM`, wrapped in
     `COALESCE(..., false)`): a CHECK passes when it evaluates to NULL, so the first version accepted an APPROVED row
     with no resulting version. RLS FORCE and explicit `tenant_id` filters as elsewhere. The down migration refuses
     while any amendment exists.
  5. **Idempotency.** New commands `RequestAccrualAmendment`, `RequestPrepaymentModification`,
     `ApproveScheduleAmendment` and `RejectScheduleAmendment`, claiming a new `schedule_amendment_id`
     column of `command_idempotency`. Because the names are new, a key used before PC-06 for amend/modify is answered
     as a key conflict, never replayed as if it had applied the terms. The B10 ordering note is resolved: the
     recognized-period check runs in the store after the claim lookup.
  6. **Events.** `accounting.prepayment-schedule.future-periods-amended` (schema 1.1.0) and the new
     `accounting.accrual-schedule.future-periods-amended` are published on approval, not on request. The actor is the
     approver; the data carries `amendment_id`, `reason`, previous and new totals, period counts and schedule versions,
     `amended_by_principal_id` (the requester) and `approved_by_principal_id`. Catalogue entry added.
  Decisions a reviewer may reverse:
  - Every amendment needs an independent approver: §11 asks it for "material" changes, and no materiality threshold
    exists (R2R §29, framework; tracker PC-06a, S2).
  - A schedule with a recognized period cannot be amended at all, rather than re-spread by a rule nobody approved.
  - Schedules amended before PC-06 recorded their recognitions as version 1; their true history is unknown.
  - `ExplainScheduleVersion` is the amendment list, not a separate query.
  Frontend impact: amend/modify return 202 with an amendment, need `reason`, and a second user calls `/approve`;
  recognition returns 409 while an amendment is pending.

  Tests: `internal/store/pc06_schedule_amendment_integration_test.go` (real Postgres, both schedule kinds: applied only
  by an independent approval with the exact event; rejection changes nothing; refusals when not amendable and across
  tenants; an approval racing a slow in-flight recognition; recognition from replaced terms blocks the rest but a
  replay is answered; six concurrent approvers apply once; raw-SQL guards; down migration refusal and down/up) and
  `internal/handler/pc06_schedule_amendment_test.go` (status and error codes, authorization per action, reason
  validation, stale If-Match). Existing amend/modify tests were rewritten to the request-approve flow. Mutation checks:
  22 of 25 caught (request and approval recognized-period checks, approval status check, recognition lock, approval
  event, every blocker branch, handler blocker, recorded version, reason on request and reject, approve permission,
  terms trigger, amendment append-only, decided twice, sod constraint, pending index, tenant filters on list and lock,
  version step, stale check). The stale check first survived: the service cannot move a schedule's version while an
  amendment is pending, so a test now makes the drift with triggers off (`TestPC06_ApprovalRefusesAnAmendmentFromAnotherVersion`).
  The three survivors are each caught by a second layer with the same result: the store's self-approval check (the
  `sod_` constraint returns the same 403), its pending check (the unique index returns the same 409), and the NULL-safe
  comparison in the decision CHECK (the `COALESCE(..., false)` wrapper alone refuses the NULL). The layers behind them
  are tested on their own.

- **B42. ACC-06 totals-only runs are labelled POPULATION_NOT_ASSERTED and neither certify nor satisfy the close (tracker
  PC-05 D3; ZS-FIN-CTO-002 D3; migration `000036`).** The directive: "Keep existing total comparison only as diagnostic
  marked POPULATION_NOT_ASSERTED, never certify or satisfy required control ... No hard-close/compliance assertion for
  missing required population" and "Preserve old runs and mark as legacy totals-only; never rewrite as
  engine-certified." Every run ACC-06 measures (AP, AR, ASSETS, INVENTORY_VALUE, PROJECT_REVENUE and the completeness
  checks) reads live totals or counts with no cut-off population, so all of them are diagnostics.
  1. **Label.** `subledger_control_runs.population_assertion` (NOT NULL, default `POPULATION_NOT_ASSERTED`) labels every
     run, past and future. A CHECK admits only `POPULATION_NOT_ASSERTED` until runs are projected from the engine's
     frozen populations (D1/D2), so no write can claim an assertion that was never made. The label is part of the
     append-only finding (`reject_control_run_mutation()` redefined). The run response and
     `accounting.control-run.started` (schema 1.1.0) carry `population_assertion`.
  2. **Certification.** `CertifyControlRun` refuses CERTIFIED on a not-asserted run with
     `ErrControlPopulationNotAsserted` (409 `population_not_asserted`), after the existing refusals (unknown run,
     already decided, reperformed, maker-checker, unresolved exception), so those still answer first. Rejection
     (FAILED) stays possible. A NOT VALID CHECK (`subledger_control_runs_certified_population_asserted`) refuses a
     certification of a not-asserted run written with the service bypassed; runs certified before 000036 keep their
     history (legacy totals-only) and are not relied on.
  3. **Close.** `controlFindings` has a new kind: a MATCHED run without an asserted population blocks with
     `subledger_control_population_not_asserted: the latest <control> control run (<id>) matched on live totals with no
     asserted population ...`, and `GET /v1/subledger-control/blocking` lists it with `blocking_reason =
     POPULATION_NOT_ASSERTED`. An EXCEPTION run still reports its break. Soft close does not read the runs.
  4. **Envelope versions.** A new `factSchemaVersion` stamps 1.1.0 on `control-run.started` and on
     `prepayment-schedule.future-periods-amended`. The latter fixes a PC-06 defect: its contract said 1.1.0 while the
     envelope said 1.0.0. A store test now compares every envelope it publishes with the version its contract declares.
  Decisions a reviewer may reverse:
  - Hard close is blocked for every entity until D1/D2 (engine projection) land; there is no totals-only waiver
    ("No permanent totals-only exception"). An entity can only close with the subledger gate off, the existing
    deployment switch that D4 will replace with a per-entity/book OFF/OBSERVE/ENFORCE mode.
  - Soft close is unaffected but has no Controller-approved time-bounded scope or compensating-control record yet
    (directive D3); it never asserted controls, so nothing is weakened.
  - `POPULATION_ASSERTED` exists in the domain and the gate already accepts it; the database refuses it until D1/D2 add
    the columns that prove it (engine run id, snapshot references, watermark, hashes).
  Frontend impact: control runs show `population_assertion`; certify of such a run returns 409
  `population_not_asserted`; hard close lists `subledger_control_population_not_asserted` until the engine projection
  exists.

  Tests: `internal/handler/pc05_population_assertion_test.go` (a recorded run is labelled; a totals-only MATCHED run
  blocks hard close and is named, an asserted one does not; a break is still a break; soft close unaffected; the blocking
  read names the reason; certify refused after maker-checker, reject allowed) and
  `internal/store/pc05_population_assertion_integration_test.go` (real Postgres: stored and published label, schema
  1.1.0, certify refused with nothing recorded or published, reject allowed; raw SQL refused for an assertion claim, an
  unknown label and a certification, with valid controls; the trigger keeps the label immutable; down/up keeping a legacy
  certification and binding new ones; every envelope matches its contract's version). Existing certify tests now expect
  the refusal, or mark a stub run as asserted where they test the certification path itself. Mutation checks: 14 of 14 caught (store certify
  refusal, insert label, event label, both envelope versions, gate, handler label, blocking reason, 409 mapping, both
  CHECKs, trigger, NOT VALID, down's trigger).
- **B43. The close certifier did not approve a waiver the close relies on (tracker PC-02b, CTO directive ZS-FIN-CTO-002
  C1(a), 2026-12-19; extends B32).** The directive: "Independent close certifier must differ from ... anybody approving
  relied-upon exclusion or checklist removal ... Implement (a) immediately ... Fail closed when identities or lineage are
  unavailable ... no self-waiver." A close relies on two kinds of waiver, both recorded only here:
  1. **A bank-account exclusion** the close uses: an in-scope account (ACTIVE or SUSPENDED, existing by period end) the
     checklist excludes, so no reconciliation is asked for it. Its approver is the principal who added the exclusion (that
     needs `PERIOD_CLOSE_EXCLUSION_APPROVE`; there is no second step). An exclusion of an account out of scope, or any
     exclusion while the bank gate is off, waives nothing and bars nobody.
  2. **A removed subledger control** the close no longer requires: for each subledger and book, the latest removal of a
     `SUBLEDGER_CONTROL` requirement, unless the same control is required again (an active requirement for the same
     subledger and book). Its approver is the remover. An earlier removal that was later undone and removed again by
     someone else bars only the later remover. While the subledger gate is off no control is relied on, so no removal is.
  Both are now part of the signed reliance manifest: `excluded_bank_accounts[].approved_by_principal_id` and a new
  `removed_subledger_controls[]` (requirement, subledger, book, removed at, by, reason). Both are optional in the JSON, so
  manifests signed before this still decode and verify (their signed bytes are kept as they were).
  A hard close or reclose by the approver of any of these waivers is refused with **403 `certifier_approved_waiver`**,
  naming the requirement ids; a waiver whose approver is not on record (blank) is **409 `preparer_not_recorded`**, whoever
  certifies (fail closed). The check runs after the readiness read (which finds the waivers) and before the kernel seal,
  the trial balance and REF-05, so a refused close changes nothing anywhere. A failure to read the removed controls is
  503, like the checklist itself. The store reads removals with `ListRemovedSubledgerControls` (explicit tenant and entity
  predicates under RLS, latest first).
  **Interpretation a reviewer may reverse:** "relied-upon" is read as "in force at this close", not "approved during this
  period": an exclusion added two years ago still waives this month's reconciliation, so its approver still cannot
  certify. A small team needs a second certifier, or the waiver withdrawn and re-approved by someone else; the directive
  says small teams need alternate authorized staff, not a weaker control. **Not covered here:** C1(b) (the certifiers of
  the bank reconciliations and controls relied on; needs principals in the reliance contracts, tracker PC-02c), and telling
  a human from a service principal (this service sees only principal ids; noted for the identity work).
  **Frontend impact:** hard close and reclose can answer 403 `certifier_approved_waiver` (another person must certify) and
  409 `preparer_not_recorded` for a waiver with no recorded approver; the evidence view's reliance shows the two new fields.
  Tests: `internal/handler/pc02b_waiver_certifier_test.go` (exclusion approver refused and an independent certifier allowed
  with the approver in the signed reliance; out-of-scope account and bank gate off bar nobody; remover refused and named
  in the reliance; a removal required again is not a waiver, another book's is; only the removal in force counts;
  subledger gate off; blank approver for either kind is 409; unreadable removals 503 then recovery; reclose; a refused
  close never touches the kernel), `internal/store/pc02b_removed_controls_integration_test.go` (as the application role:
  kind, entity, tenant, order, active rows excluded, no tenant refused). Existing close fixtures now carry the exclusion's
  approver, as the database requires. Mutation checks: 19 of 20 caught; the survivor removes the handler's kind filter,
  which the store's own `kind` predicate makes unobservable.
- **B44. ACC-06's AP and AR controls mirror the ZS-CONTROL engine's runs; the close relies on them only when the engine
  confirms them live (tracker PC-05a; CTO directive ZS-FIN-CTO-002 D1/D2; migration `000037`).** D1: "financial-control-svc
  owns FIN-CTRL-001 AR and FIN-CTRL-002 AP, matching, frozen population and certified exception decisions ... ACC-06
  records run ID, snapshot references, counts, totals, watermark, hashes and result; never stores a parallel population
  or computes a competing result." D2: "Engine is the only lifecycle authority for AP/AR ... ACC-06 mirrors MATCH as
  MATCHED only when population asserted; VARIANCE/PARTIAL/INDETERMINATE as EXCEPTION with reasons; certification is a
  read-only reliance on the current certified engine run (no second certification) ... projection lag cannot grant
  close. Hard close must validate live authoritative certificate/version and watermarks ... A timeout or incompatible
  contract denies close."
  1. **Projection.** `POST /v1/subledger-control/runs` for AP or AR (`source` ENGINE, the default) measures nothing: it
     asks financial-control-svc for the control's definition (FIN-CTRL-002 AP, FIN-CTRL-001 AR) and its current run for
     the entity and period (the latest not superseded; or `engine_run_id`, checked to be that control, entity and
     period), reads the run and its frozen populations, and records a run carrying the engine run id, rule version and
     digest, lifecycle, result and certification states, version, prior run, and per side the population id, row count,
     control totals, hash and source watermark. No population records are copied.
  2. **What it shows.** PASS or PASS_WITH_APPROVED_EXCEPTIONS with both sides frozen (hash and watermark) is MATCHED and
     `POPULATION_ASSERTED`; FAIL is EXCEPTION (asserted); INDETERMINATE, NOT_EVALUATED or a side not frozen is EXCEPTION
     and not asserted; a SUPERSEDED, FAILED or EXPIRED engine run is EXCEPTION; each with its reasons. The subledger and
     GL figures are the two sides' totals when each is one and the same currency, else 0 (the totals per currency stay
     in the populations). Asking again records a new projection; the latest is the one the close reads.
  3. **Lifecycle in the engine.** A mirrored run opens no ACC-06 exception and is never certified, rejected or
     reperformed here (409 `engine_owns_control_lifecycle`); that happens in financial-control-svc.
  4. **Close.** Hard close, reclose and the readiness views rely on a mirrored MATCHED control only after asking the
     engine again at that moment: the run must still be certified, passing, not superseded, at the version and rule
     recorded, with the same populations (ids, counts, hashes, watermarks). Anything else is a blocker
     (`subledger_control_engine_not_reliable`, blocking reason `ENGINE_NOT_RELIABLE`); no answer is
     `subledger_control_engine_unavailable` (close denied). A mirrored EXCEPTION blocks as
     `subledger_control_engine_exception`. What was relied on, as the engine answered, is in the close's signed reliance
     (`subledger_controls[].engine`).
  5. **Database** (migration `000037`): only a projection may be `POPULATION_ASSERTED`; a projection is whole (every
     engine column, populations an array; NULLs refuse, not pass), AP is FIN-CTRL-002 and AR FIN-CTRL-001, never an
     ACC-06 reperformance, never certified here; every engine column is part of the append-only finding. Down is
     refused once a projection is recorded. `control-run.started` 1.2.0 carries `engine` for a projection.
  **Interpretations a reviewer may reverse:** (a) ACC-06 does not create or execute engine runs; it takes the run the
  engine's own workflow produced (D1's "requests existing engine run" read as asking the engine for its run). Scope
  beyond tenant, entity, period and control (book, control-account set, currency, cut-off) is the engine run's own,
  recorded through its rule version and digest. (b) The engine's period id is ACC-06's fiscal period name, as the close
  gate already uses; the engine reads it as a calendar month (`YYYY-MM`), so a non-calendar fiscal period finds no
  engine run and the close stays blocked (fail closed). (c) AP and AR default to the engine; `source
  TOTALS_DIAGNOSTIC` keeps the old live-totals measurement as a POPULATION_NOT_ASSERTED diagnostic. (d) The live check
  is a read immediately before the close commits, not a cross-service lock: an engine change in between is caught by
  the next read (the engine's certified runs change only by supersession or revocation). Engine events are not
  consumed; nothing depends on them, since the close always asks live.
  **Not in this row:** D4's per-entity/book OFF/OBSERVE/ENFORCE mode (PC-05b); asset, inventory and project populations
  (D3, owning services).
  **Deploy:** migration `000037`; `FINCTRL_SERVICE_URL` must reach financial-control-svc; the closing principal needs
  the engine's read permission for runs and definitions; FIN-CTRL-001/002 seeded and run (PERIOD_END) and certified per
  entity in financial-control-svc, or hard close stays blocked.
  **Frontend:** the AP/AR control panel runs "Record from engine" (no mapping key), shows the engine run, its states,
  rule version and each side's count, totals, hash and watermark, and links to financial-control-svc for exceptions,
  reperformance and certification; certify/reject/reperform buttons are hidden for mirrored runs (409
  `engine_owns_control_lifecycle`); new blockers `ENGINE_NOT_RELIABLE`, `subledger_control_engine_unavailable` and
  `subledger_control_engine_exception`; errors 409 `engine_run_not_found`, `engine_run_mismatch`, 503
  `financial_control_unavailable`, 400 `invalid_source`.
  Tests: `internal/domain/pc05a_engine_projection_test.go` (mapping, sorting, exact totals, multi-currency, mismatch,
  every reliance check), `internal/clients/pc05a_engine_test.go` (definition, current-run choice, echoes, 404, no
  answer), `internal/handler/pc05a_engine_projection_test.go` (projection and replay without asking the engine again,
  each engine answer, no run or wrong run, source checks, lifecycle refusals, hard close confirmed or blocked for each
  change and for no answer, engine exception wording, the blocking view), `internal/store/pc05a_engine_projection_integration_test.go`
  (round trip, no ACC-06 exception, not blocked by an ACC-06 break, event 1.2.0, certify refused, every database rule
  by raw SQL with valid controls, down refused then down/up). Mutation checks: 49 of 50 caught; the first pass left
  four survivors (sides in different currencies, a recorded population missing live, the domain's reperform refusal,
  the engine evidence in the signed reliance), each closed by a test above. The one equivalent: the handler's reperform
  refusal, which the domain rule repeats with the same answer (kept so the refusal follows authorization).
- **B45. From an approved cut-over an ACC-06 EXCEPTION run is reperformed, not certified on its explanation (tracker
  PC-04a; CTO directive ZS-FIN-CTO-003 Q15).** Q15: "Require frozen-evidence reperformance before certifying any
  EXCEPTION run from approved cutover. Explanation alone is not reperformance ... CertifyControlRun rejects EXCEPTION
  ... Preserve older certificates, inventory deviations and risk-assess affected closes."
  1. **Rule.** With `FINCLOSE_EXCEPTION_REPERFORM_FROM` (YYYY-MM-DD) set, certifying (not rejecting) an EXCEPTION run
     recorded on or after it is refused, 409 `exception_requires_reperformance`, after the maker-checker refusals and
     before the exception-resolution checks. Rejecting (FAILED) stays possible. A reperformance (PC-04) is a new run
     and is certified on its own result. Runs recorded before the cut-over, and certifications already made, are not
     touched. Unset (the default) is off: the cut-over is the owners' to approve, and an unreadable date stops the service.
  2. **Reach.** Since PC-05 D3/PC-05a an ACC-06 run can be certified here only if its population is asserted, which only
     an engine projection is, and that is certified in the engine (409 `engine_owns_control_lifecycle`). So today the
     rule is defence in depth for the day ACC-06 runs are certified here, and it already decides what a certifier is
     told for an explained EXCEPTION run: reperform it.
  **Not built:** carrying timing items forward with evidence, expected clearing date and owner (Q15), which needs the
  reperformance's evidence model (the engine's exception workflow owns it for AP/AR); the inventory of deviations and
  risk assessment of affected closes (an operational step for Accounting).
  **Deploy:** set `FINCLOSE_EXCEPTION_REPERFORM_FROM` at the approved cut-over. **Frontend:** certify on an EXCEPTION run
  can answer 409 `exception_requires_reperformance`; offer reperform instead.
  Tests: `internal/store/pc04a_exception_reperform_integration_test.go` (refused after the cut-over, not before, rejection
  allowed, a matched run untouched, off when unset), `internal/config/config_reperform_test.go`. Mutation checks: 4 of
  4 caught.

- **B46. A schedule with recognized periods is re-spread for a change in estimate; anything else goes to the Controller
  (tracker PC-06a; CTO directive ZS-FIN-CTO-003 Q13 "qualified option A" and Q14; migration `000038`).** Replaces B41's
  refusal (409 `schedule_has_recognized_periods`, now removed) for the one case the directive allows. Now:
  1. **Request.** Amend/modify take an optional `change_class`: `ESTIMATE_CHANGE`, `ERROR_CORRECTION`, `POLICY_CHANGE` or
     `UNSPECIFIED` (the default; anything else is 400 `invalid_change_class`). It is part of the request fingerprint and
     cannot be changed after the request (trigger). On a schedule with nothing recognized every class is accepted, as
     before. Once a period is recognized only `ESTIMATE_CHANGE` is accepted; the others are 422 `routed_to_controller`
     (an error or policy change is the Controller's, not a blind redistribution).
  2. **The re-spread** (`domain.ComputeRespread`, integer cents). The recognized periods are preserved exactly as posted.
     The revised total less the amount recognized is spread evenly over the *eligible* periods: the periods of the revised
     horizon (`start_fiscal_period` + `period_count`) that are neither recognized nor closed to close journals
     (`FiscalPeriod.CloseJournalsAllowed`; a period nobody registered is open, as for recognition). Each period gets
     remaining / n rounded half up to the cent; the last eligible period takes what is left, so recognized + re-spread
     equals the revised total exactly. Directive example: 2,400 less 300 over 9 periods gives eight of 233.33 and 233.36.
     Refused with 422, and the amendment stays pending: `respread_balance_not_spreadable` (the balance is zero, negative,
     or too small to give every period a positive amount), `respread_no_eligible_periods`,
     `respread_recognized_outside_horizon` (the new period count would drop a recognized period).
  3. **Approval** recomputes the re-spread under the schedule's row lock, from what is recognized and closed *then* (a
     recognition in flight is waited for and preserved; a period closed since the request is skipped), and records it
     on the amendment in the same transaction: `recognized_amount`, `recognized_periods`, `eligible_periods`. That row is
     the version's evidence: what the version preserved, its effective periods, and who approved it (Q13 "version
     schedule, effective period and prior recognition"). A CHECK refuses preserved periods on anything but an approved
     change in estimate with a positive balance and disjoint, non-empty eligible periods. Independent approval is B41's,
     unchanged (Q14: every amendment, no threshold, no self-approval; the terms are immutable after the request).
  4. **Recognition** of a re-spread schedule takes the amount of an eligible period from the approved amendment of the
     schedule's current version, never from total / period_count; a preserved period is a replay posted with the amount
     it was recorded at; any other period is 422 `period_out_of_range`. The schedule completes when every recognized and
     eligible period is recognized. A period recognized from replaced terms while the approval ran (its journal was being
     posted) is not in the preserved set and still blocks the schedule (409 `schedule_spread_undecided`) for the
     Controller.
  5. **Event.** `future-periods-amended` carries `change_class`, `recognized_amount`, `recognized_periods` and
     `eligible_periods`: accrual schema 1.1.0, prepayment 1.2.0.
  **Not built:** a non-straight-line spread method (none exists in this service; adding one must route its schedules to
  the Controller here); amounts are still `float64` at the API edge (A3), the re-spread itself is computed in cents.
  **Frontend:** send `change_class` when amending a schedule that has recognized periods; show the approved
  re-spread (`eligible_periods`) and route 422 `routed_to_controller` to the Controller. **Deploy:** migration `000038`
  (additive; down refused once a re-spread is recorded).
  Tests: `internal/domain/pc06a_respread_test.go` (the directive example, rounding, 5,000 random cases summing exactly,
  every Controller route, closed periods and gaps across a year end), `internal/handler/pc06a_respread_test.go` (both
  kinds end to end: preserved replay, 233.33 x 8 + 233.36, completion, out-of-range, key bound to the class),
  `internal/store/pc06a_respread_integration_test.go` (two successive re-spreads on both kinds with the instances
  untouched, every refusal, closed periods at approval, another tenant's closed period ignored, an in-flight recognition
  preserved, raw-SQL guards, down/up). Mutation checks: 28 of 31 caught. The 3 survivors are equivalent: a zero balance
  is also refused by the positive-last-period check; the spread-basis read without its tenant filter still finds only
  this schedule (ids are UUID primary keys, and RLS applies); the respread CHECK's COALESCE cannot see NULL (every
  column it reads is NOT NULL).

- **B47. The close gates are set per legal entity and book: OFF, OBSERVE or ENFORCE (tracker PC-05b; CTO directive
  ZS-FIN-CTO-002 D4 option B; migration `000039`; access-control `000078`).** Replaces the deployment-wide
  `FINCTRL_CLOSE_GATE_MODE` and `SUBLEDGER_CONTROL_GATE_MODE` as the deciding setting. D4 gives the Controller the
  legal-entity/book readiness list, Finance Controls the evidence check, and Platform the versioned mode; it says "default
  deny on missing mode/invalid policy or inaccessible gate" and "never use deployment-wide toggle to weaken an already
  enforced entity". Interim choices, each reversible by the owner named:
  1. **Scope** (Platform; D4 names "tenant/entity/book"). A mode is recorded for tenant, `legal_entity_id`, `book_id` and
     gate. `book_id` `''` is the entity-wide scope, as control runs already use it. A close is per entity, so it applies
     the strictest of the entity-wide mode and every book's mode for that gate.
  2. **Gates** (Platform). `FINANCIAL_CONTROL` (financial-control-svc's close gate) and `SUBLEDGER_CONTROL` (ACC-06's
     required AR/AP/asset/inventory/project controls, which since PC-05a includes the engine's live confirmation). The
     bank reconciliation gate keeps B16's rule (off only in ENV=local) and is not part of this register.
  3. **Default deny** (D4, CTO). With no entity-wide mode, outside ENV=local the gate is ENFORCE (source `default_deny`).
     An unknown mode counts as ENFORCE. If the modes cannot be read the close is refused (503), never treated as OFF.
  4. **Production** (D4: "OFF/OBSERVE are non-production or provisional diagnostic only"; Controller and CTO). Only
     ENV=local is non-production, the same rule as `BANK_RECON_GATE_MODE`. Elsewhere an OFF or OBSERVE request must carry
     a future `provisional_until` (422 `provisional_required`); ENFORCE must not carry one (400). When the date passes the
     gate is ENFORCE again (source `... (provisional period over)`) without anyone acting. **Open for the Controller/CTO:**
     whether a hard close (lock) may run under an approved provisional OBSERVE/OFF at all, or only a soft close; today it
     may, and the close evidence names the mode it ran under.
  5. **OBSERVE** (D4's "observe-mode dry run"). The gate's checks still run and its upstream services are still asked.
     What would have blocked, and a check that could not be made (`<gate>: not checked: <error>`), is recorded in the
     close evidence as `observed_issues`; nothing blocks.
  6. **Changes** (D4 "versioned"; "gate removal requires formal change control"). `POST /v1/close/gate-modes` records a
     PENDING_APPROVAL request as the scope's next version (202); one pending request per scope (409
     `close_gate_mode_pending`). Another principal approves (`/{mode_id}/approve`; 403 `self_approval_forbidden`) or
     anyone with approve permission rejects with a reason (`/{mode_id}/reject`). A weakening, including the first OFF or
     OBSERVE (no mode counts as ENFORCE), needs a `change_control_ref` (422 `change_control_required`). The approval
     publishes `accounting.close-gate-mode.approved` 1.0.0. Rows are append-only. The database enforces the version
     sequence, the change-control rule, requester ≠ approver, the decision shape and the provisional rules for any writer.
     Actions `CLOSE_GATE_MODE_MANAGE` (STANDARD), `CLOSE_GATE_MODE_APPROVE` (HIGH), `CLOSE_GATE_MODE_VIEW` (STANDARD);
     no role template grants them (IAM's decision).
  7. **Environment variables** (D4 "never use deployment-wide toggle to weaken"). `FINCTRL_CLOSE_GATE_MODE` and
     `SUBLEDGER_CONTROL_GATE_MODE` set to `enforce` (or any unreadable value) raise every entity's gate to ENFORCE; unset
     or `off` lowers nothing. In ENV=local they are also the default for an entity with no mode, as before.
  **Not decided here:** which entities and books go to OBSERVE or ENFORCE and when (the Controller's readiness list,
  verified by Finance Controls). No modes are seeded.
  **Deploy:** `ENV` defaults to `local` and the Kubernetes manifest does not set it, so a production deployment must set
  `ENV` to anything else (the same precondition as B16) or every rule above that depends on "outside local" is off.
  Outside ENV=local, after `000039` every entity's financial-control gate is ENFORCE until a mode is recorded,
  so `FINCTRL_SERVICE_URL` must be reachable and the mandatory controls certified, or a provisional mode approved, before
  the next close. The Kubernetes and compose settings keep `SUBLEDGER_CONTROL_GATE_MODE=enforce`, which keeps the
  subledger gate ENFORCE for every entity (as before); set it to `off` only when the Controller wants per-entity
  subledger OBSERVE.
  **Frontend:** `subledger_control_gate` and `financial_control_gate` in the close evidence can be `observe`; new
  evidence fields `gate_modes` (gate, mode, source) and `observed_issues`; new endpoints under `/v1/close/gate-modes`
  (list and `/effective` take `?legal_entity_id=`) and the error codes above. Evidence signed before PC-05b is unchanged
  (both fields are omitted when empty).
  Tests: `internal/domain/pc05b_gate_mode_test.go` (every resolution branch), `internal/config/config_pc05b_test.go`,
  `internal/handler/pc05b_gate_mode_test.go` (default deny, local fallback per gate, OBSERVE on each gate, expiry,
  strictest book, unreadable modes, raising only, request validation, idempotency, maker-checker, permissions),
  `internal/store/pc05b_gate_mode_integration_test.go` (versioning, events against the contract, tenant isolation,
  concurrent approvals and requests, raw-SQL attacks on every database guard, stale request, migration down refused with
  rows and clean without), access-control `registered_actions_test.go`. Mutation checks: 48 of 51 caught. The 3 survivors are equivalent: the
  store's pending check, self-approval check and scope lock each have a database guard that gives the same answer (the
  one-pending unique index, the `sod_` CHECK, and the unique index plus `FOR UPDATE` plus the approval trigger).

- **B48. Treasury's close blockers are a close gate, TREASURY_TRANSFER, set per legal entity and book like the others
  (tracker TR-05c4; CTO directive ZS-FIN-CTO-002 T8 and D4 option B; migration `000040`).** T8: "If debit precedes
  credit, approved in-transit accounting is necessary for accurate cutoffs; otherwise hold accounting exception and block
  affected close." treasury-svc lists, per legal entity and day, the settled cross-entity transfers that keep the
  entity's books from closing (treasury B49, `GET /v1/treasury/close-blockers`): `JOURNAL_HELD` (the journal is not
  posted: a leg's evidence or bank value date is missing, or it waits to be posted), `LEG_VALUE_DATES_DIFFER` (the
  accounting exception) and `CREDIT_EVIDENCE_REVERSED` (posted on a credit Banking has since reversed). Until now nothing
  read them, so a close could pass over them.
  1. **The check.** The readiness check (hard close, reclose, the readiness view and the period mirror's check) asks
     treasury for the entity's blockers through the period's last day (UTC), as the person closing (`X-Principal-Id`;
     treasury requires `TREASURY_POSITIONS_VIEW` on the entity). Any blocker is one issue
     `treasury_transfer_blocked: <n> cross-entity treasury transfer(s) blocking the close: transfer <id> <kind> from
     <day>, <amount> <currency>: <treasury's reason>; ...` naming up to ten (then `and <n> more`). The issue is the
     blocker; resolving it is treasury's (link the credit, post the journal) or, for different dates, Accounting's
     in-transit policy, which does not exist yet.
  2. **Fail closed.** treasury unreachable, not deployed, answering anything but 200, or answering about another entity
     or day, without a blocker list, or with a blocker naming neither leg's entity as this one: the close is refused
     (503 `readiness_check_failed`). treasury's 403 is reported as a permission (403
     `treasury_close_blockers_not_permitted`), as GL's posting backlog is. "Nothing blocks" is only an empty list.
  3. **The mode** (D4). The gate is in B47's register: `TREASURY_TRANSFER` modes are requested, approved, versioned and
     published (`accounting.close-gate-mode.approved` 1.1.0 adds the gate) exactly as the other two; the strictest book
     applies; OBSERVE asks treasury and records the findings (or `treasury_transfers: not checked: ...`) in
     `observed_issues` without blocking; OFF does not ask. Default deny: outside ENV=local an entity with no mode is
     ENFORCE; wired without the register (no ENV=local marker) it is ENFORCE too, never silently skipped. The close
     evidence names the gate in `gate_modes` and, when treasury was asked,
     `treasury_close_blockers_through` (the day); both are absent from evidence signed before TR-05c4.
  4. **`TREASURY_TRANSFER_GATE_MODE`** (B47's rule for deployment settings): `enforce` (default) or `off`, which only
     ENV=local accepts (startup refuses it elsewhere). In ENV=local it is the mode of an entity with no recorded mode;
     set to `enforce` by name, or an unreadable value (logged), it raises every entity to ENFORCE and never lowers one.
     The Kubernetes manifest leaves it unset so the Controller can approve a provisional per-entity OBSERVE.
  **Interim, reversible:** the gate's day is the period's last calendar day in UTC, the same day treasury's blockers are
  dated by (bank value dates and booking dates are calendar dates); the issue is one line per close, not one per
  transfer (the evidence names the transfers); a blocker whose transfer is already resolved in treasury disappears on
  the next check (nothing is stored here).
  **Deploy:** migration `000040` (the gate CHECK; down refused once a TREASURY_TRANSFER mode is recorded, also as the
  table's owner); treasury-svc with B49 first (before it, its `close-blockers` route answers 404, which refuses the
  close). **Outside ENV=local, from release every entity's treasury gate is ENFORCE**: the people who close need
  `TREASURY_POSITIONS_VIEW` on their entities, and any cross-entity transfer settled but not yet posted blocks the
  close until treasury resolves it or the Controller approves a provisional OBSERVE with change control.
  **Frontend:** the close and readiness screens show the new issue and the 403 code; the gate-mode screens offer
  `TREASURY_TRANSFER`; the close evidence can carry `treasury_close_blockers_through`.
  Tests: `internal/domain/tr05c4_treasury_blockers_test.go` (the issue text, ten named then the rest counted, the gate
  name), `internal/clients/tr05c4_treasury_blockers_test.go` (request, headers, the UTC day, every malformed or refused
  answer an error, the receiving entity's blocker counted), `internal/handler/tr05c4_treasury_gate_test.go` (default deny
  blocks and names the transfer, the readiness view, nothing blocking recorded with the day, outage 503, permission 403,
  no source, OBSERVE with a blocker and with no answer, OFF not asking, an expired OFF enforcing, the local default both
  ways, the deployment raise, the strictest book, unreadable modes, the effective view and the request endpoint),
  `internal/config/config_tr05c4_test.go`, `internal/store/tr05c4_treasury_gate_integration_test.go` (a treasury mode
  approved and published against the 1.1.0 contract, an unknown gate refused by the database, 000040 down refused also
  as the table's owner, then down/up; the contract's gate enum equals the domain's gates, because the shared contract
  check `eventing/integration.ValidatePayload` does not read enums), `internal/handler/tr05c4_treasury_gate_modes_test.go`
  (an unreadable treasury mode refuses the close and the effective view without asking treasury; the gate wired
  without the register still blocks). Mutation checks: 38 mutants, all caught; the first run left 4 alive (the
  unwired-register path, which was fail-open and now fails closed; the two unreadable-treasury-mode paths; the
  contract enum) and 3 that did not compile, all fixed with the tests above.
