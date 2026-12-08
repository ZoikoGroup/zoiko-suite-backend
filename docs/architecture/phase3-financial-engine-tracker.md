# Phase 3 — Financial / Revenue Engine: Fix Tracker

The worklist for bringing the Phase 3 domain (Blueprint §07, "PHASE 3 — THE FINANCIAL
ENGINE / REVENUE ENGINE") up to its exit criteria. Work it top to bottom, one row at a time.

**Created:** 2026-11-30, branch `satyaprakash-changes`.
**Spec basis (`docs/architecture/original_doc/`):**
- ZoikoSuite Blueprint §07 Phase 3 (services and exit criteria)
- Accounting Record-to-Report spec (ACC-01…ACC-18)
- Banking, Cash & Treasury spec (BNK-01…BNK-10)
- Procurement, Expenses & Accounts Payable spec (AP-01…AP-12)
- Revenue, Billing & Accounts Receivable spec (AR-01…AR-10)

**Code basis:** where each service's `SPEC_DEVIATIONS.md` "A." section listed a gap as
open on 2026-11-30, it appears here. The source ref is `<service>#A<n>`.

> ⚠️ SPEC_DEVIATIONS files record each service's own view of its gaps, and they can be
> out of date. **Step 1 of every row is to reconfirm the gap against the real code.**
> If the gap is already closed, mark the row `Done (already closed)` with the commit
> that closed it. Don't redo the work.

## Working rule

For each row:
1. Set the row to `In Progress`.
2. **Reconfirm.** Read the handler, store and migration code. Write down what is
   actually there.
3. **Spec check.** Re-read the governing original_doc section. The fix must not
   contradict it.
4. Implement the fix for that row only.
5. Prove it. `gofmt -w .`, `go build ./...`, `go vet ./...`, `go test ./... -count=1` in
   every service touched, plus a test that fails before the fix and passes after.
6. Ship the docs in the same change: update the service's `SPEC_DEVIATIONS.md` (mark the
   A-entry closed), `asyncapi.yaml` or openapi if the contract changed, and the README row
   if behaviour changed.
7. Commit to `satyaprakash-changes`. Mark the row `Done` with the commit hash and a
   one-line note on what was verified.

Never start a second row before the current one is `Done`. One row per commit.

**Status values:** `Not Started` · `In Progress` · `Done` · `Reconfirm` (probably already
fixed, verify only) · `Blocked` (needs a decision; name the owner) · `Won't fix` (reason
given)

---

## Exit-criteria scoreboard (Blueprint Phase 3)

| # | Exit criterion | Today | Rows that close it |
|---|---|---|---|
| E1 | Journal integrity proven | Mostly met | P4 |
| E2 | AP / AR workflows governed | Partial: AP never audited | P7, P9 |
| E3 | No duplicate financial action on retry | **Not met** | P2, P9 (PY-01 to PY-07) |
| E4 | Treasury view available at entity level | **Not met:** balances are 0.00 placeholders | P3 |
| E5 | Reconciliation event model stable | **Partly met** (2026-12-07): bank and book sides are frozen and balance-proofed (BR-02, BR-11b Done), but certified evidence is not yet immutable (BR-17a) | P1 (BR-17a to BR-17i) |
| E6 | Period-close controls functional | Mostly met | P4 |
| E7 | Shadow-mode finance equivalence reporting operational | Built 2026-11-30, not verified | P8 |

---

## P1 — Reconciliation event model (E5): `bank-reconciliation-svc` (BNK-05)

All 16 A-entries were open on 2026-11-30. Exact money (BR-01) comes first because BR-02
compares bank amounts with GL's exact 12-decimal ledger amounts. Building that on `float64`
would bake the error into the new code.

| ID | Source | Issue | Status | Commit / note |
|---|---|---|---|---|
| BR-01 | bank-reconciliation-svc#A16 | Amounts are `float64` in the domain. Cents are computed with `math.Round(amount*100)`, and policy thresholds are float. `statement_lines.amount` is `NUMERIC(18,2)`, so 3-decimal currencies are rounded at insert. Money must be exact decimal end to end. | Done | `6a141fdf` (2026-12-01). Exact `internal/exact.Decimal` end to end (types, GL/banking clients, matching, policy ratio and limit); migrations 000016 (statement amount), 000017 (population evidence + `hash_version`), 000018 (allocation evidence), all with refusing down migrations; hash recipe v2, v1 kept and verified. Proof: the 6 tests that failed on the old code now pass, plus guards; full unit + integration suites green; `-race` not runnable locally (32-bit cc), runs in CI. Docs: SPEC_DEVIATIONS A16 closed, B9–B11 added; `ingested` event schema `amount` corrected `integer` → `number`. Spun out XC-01, XC-02 |
| BR-01b | split from BR-01 | Statement-line amounts aren't checked against their currency's minor units (e.g. a USD line with 3 decimals is accepted). Validate the scale against currency-registry-svc, fail-closed, as GL does. | Done | `a7b68b97` (2026-12-02). Reconfirmed and re-aimed: since BR-11b the bank side comes from BNK-03, so the check is in banking-connector-svc `ValidateStatement` (BNK-03 owns statement evidence; ambiguous data quarantines), against currency-registry-svc on the statement date, fail-closed on outage (503, stays RECEIVED), quarantine with reason on bad data; line currency = account currency too. Existing data report only (SQL + runbook `docs/runbooks/br01b-statement-minor-units-review.md`). Legacy bank-rec register route deliberately unchanged. Proof: red first, edge cases (JPY/USD/BHD/CLF, trailing zeros, balances, unknown currency, outage, wrong rule, bounded reason), 5 mutation checks. Docs: banking-connector B15, bank-rec A16 note, k8s `CURRENCY_REGISTRY_URL` |
| BR-02a | bank-reconciliation-svc#A1 (part a) | Freeze the BOOK side too: GL cash-account postings for the statement window through GL's `account-postings` control population (plus a new `date_from`/`date_to` window in GL), frozen beside the bank side with count, exact total, hash and GL watermark. Certification counts unmatched book items as unresolved, so an entry that exists only in the books (a duplicate, an uncleared cheque) blocks like an unmatched bank line. | Done | `b4dacbd5` (2026-12-01). GL `account-postings` gained an optional `date_from`/`date_to` window. Bank-rec freezes the book side via `internal/bookpop` (contract caller rules, fail closed), migration 000019 (`population_sides`, book summary, append-only `reconciliation_book_population_lines`, run `gl_cash_account_code`), and certification counts books-only items in the count and the exposure; one-sided populations are refused. Proof: worked example (duplicate + uncleared cheque) blocks, agreeing books certify, exposure, FX, many-to-one, reproducible hash, down-migration refusal; mutation check made the scenario tests fail; full suites green in both services. Docs: SPEC_DEVIATIONS A1 partially closed, B12–B15; control-population-contract; README. Decided: BNK-05 owns the book side, FIN-CTRL-003 stays independent |
| BR-02b1 | bank-reconciliation-svc#A1 (part b, sources) | The balance proof needs both balances from their owners: GL had no "account balance at a date" read (`QueryAccountBalance` is a per-period projection without currency), and BNK-03's `bank-statements` population exposed the closing balance only. | Done | `2469e7b5` (2026-12-02). GL `account-balances` control population (GL B20); `opening_balance` on `bank-statements` (banking-connector B14). Proof: red-first tests, edge cases (cumulative across periods, inclusive cut-off, exact sums, sign, empty account, currencies split, paging, back-dated pair moves watermark, isolation, exact 5-dp opening), mutation checks |
| BR-02b2 | bank-reconciliation-svc#A1 (part b, proof) | Balance reconciliation: freeze the statement's opening/closing balances and the GL cash balance at the statement date; check opening + frozen lines = closing; at certification, closing = GL balance +/- approved open reconciling items, exactly (ZS-CONTROL-001 §14, invariant 5); result status orthogonal to lifecycle (§7: Not Evaluated / Pass / Pass with Approved Exceptions / Fail / Indeterminate); legacy runs (no statement balances) are Indeterminate and cannot certify (§1, negative path 09). | Done | `81dcc763` (2026-12-02). Decisions from ZS-CONTROL-001 §1, §7, §14, invariant 5, negative path 09. bankpop re-checks opening + lines = closing exactly; bookpop `FetchBalance`; migration 000023 (balance evidence on the append-only population, proof on the certificate; refusing down); `computeBalanceProof` shared by certify and `GET .../balance-proof`; refusals `balance_unexplained_difference` / `balance_not_proven` (422); `run.certified` event and schema carry the proof. Proof: red-first tests and edge cases (duplicate posting outside the day's window, exact to 0.001, pending vs approved, carried-forward items, superseded runs' items, older day certified after a newer one, legacy, other currencies, empty ledger, freeze without evidence, down migration), 5 mutation checks. Tests that certified legacy runs now freeze from BNK-03 with balances; the 'books-only item within tolerance certifies' expectation changed to a refusal (invariant 5). Docs: SPEC_DEVIATIONS A1 closed, B26-B29; README; contract; runbook (deploy after switching to bnk03; legacy can no longer certify). Rollout: switch to `BANK_SIDE_SOURCE=bnk03` before deploying |
| BR-02c | split from BR-02a | Declare an outstanding item (deposit or cheque in transit) with an expected clearing date, owner and reason, under maker-checker, so a legitimate timing item is tracked and aged instead of blocking or being absorbed in the policy tolerance (Recon Control Framework: "Outstanding items carry expected clearing date and age until cleared"). | Done | `f67967f2` (2026-12-01). Migration 000020 (`reconciling_items` with immutable declared facts and forward-only status by trigger, append-only `reconciling_item_transitions`, certificate count/amount); declare / approve / reject / get / list routes with entity-scoped authz; certification honours approved items and clears earlier ones on a certified match; 4 new event schemas. Proof: 9 store scenarios, handler and domain tests, mutation check. Fixed a BR-02a bug found on the way: matched book items inflated the certificate matched_line_count (test added, verified by re-introducing it). Docs: SPEC_DEVIATIONS A1, B16-B19; README |
| BR-03a | bank-reconciliation-svc#A2 (the group) | No `BankMatchGroup`: a match is columns on one line, so a journal can be claimed by two lines, a rematch overwrites the first match, and a match has no identity, evidence or history. | Done | `8c5410bd` (2026-12-02). Migration 000024 (groups + two sides with explicit amounts, append-only lifecycle, exclusivity indexes, back-fill function); every match path writes groups; certification/balance proof/clearing read confirmed groups; `GET /v1/match-groups`; events + schemas. Existing double claims: report only (SQL + runbook). Proof: edge cases on every path (concurrent claims, proposal reservation, unmatch history, maker-checker, many-to-one, immutability, isolation, missing group, back-fill shapes, report, proposed match at certification, down migration), 7 mutation checks. Found and fixed: unmatched many-to-one rows blocked re-proposing (B32); `reconciliation.matched` schema wrongly required a journal id (B33). Docs: SPEC_DEVIATIONS A2 (partial), B30-B33; README; runbook |
| BR-03b1 | split from BR-03b | One-to-many and many-to-many matches within one day's frozen population: one deposit journal for two bank credits; a settlement's gross and fee lines against several journals. | Done | `1a42e1ba` (2026-12-03). `POST /v1/match-groups` + `/confirm` `/reject` `/reverse`; counterparts verified with their owners (re-verified on confirm); decided as a whole; per-line unmatch/reject act on the group, per-line confirm refused (user decision); journal lookup and `matched_journal_ids` find member lines; events carry `statement_line_ids`. No migration. Proof: red-first; 24 store + 10 handler tests incl. concurrency and a deterministic lock test; 19 mutation checks, 18 caught, 1 (line status guard) redundant by design: three layers guard it. Docs: SPEC_DEVIATIONS A2 (multi-line), B34-B36; README |
| BR-03b2 | split from BR-03b | A journal used in part, or across days (a deposit booked once that clears in two bank credits on different days): allocations of a journal across live groups may not exceed its amount; reconciling items and the balance proof must handle the remainder. | Not Started | Changes BR-03a's one-live-group-per-counterpart rule, BR-02c and BR-02b |
| BR-03c | split from BR-03 | Partial matches with an amount difference, only under an explicit approved tolerance (ZS-CONTROL-001 §10, negative path 06). | Not Started | After BR-10 (policy governance) |
| BR-04a | bank-reconciliation-svc#A3 (rules) | There is no matching rule set: no versioned, approved, effective-dated definition of how matching is done, nothing pinned to a run, and a match records only who called, not why it exists. Build: immutable maker-checker rule versions with a canonical digest (DATA-07 pattern, not its algorithm); the governed date tolerance referenced from financial-control, not copied; pinning to the run (while DRAFT, before freeze); three identities on a match (`prepared_by`, `executed_by`, `confirmed_by`); provenance (rule version, digest, pass, confidence class). | Done | This commit (2026-12-03; migration `000025`; financial-control part `e8a8c656`). Decision A (user): bank-reconciliation-svc owns deterministic matching; intelligence-svc stays advisory; reconciliation-engine-svc is not the matcher. Rule sets per entity with immutable maker-checker versions and a re-verified digest; run pinned once before freeze to the rule version and governed tolerance in force (resolved by financial-control's new endpoint, copied with provenance, resolution date = pin date); three identities on an automatic match (`prepared_by`, `executed_by` = the configured engine identity, `confirmed_by` NULL only when the rules confirmed it); certification refused to all three and to the engine identity on every run; `RecordEngineMatch` records an already-determined match under the pin, atomically and idempotently. Deliberately not done: candidate generation, any matching pass, tolerance matching (a pinned tolerance implies none), frozen-window expansion, rejected-pair memory (BR-04b). A DB test caught a real defect: a rule-confirmed match could not be reversed (decision CHECK). Proof: red-first; 26 database-layer, 43 store, 9 handler, 4 client and 7 rule-model test functions incl. concurrency and tamper tests; 39 mutation checks: 38 caught, 1 survived by design (the store's self-approval guard is redundant with the CHECK constraint, same refusal). Docs: SPEC_DEVIATIONS A3 (partial), B37-B40; README; runbook `br04a-matching-rules-rollout.md`; three new event schemas, match-group.created extended. Follow-ups (review 2026-12-03): legacy `/auto-match` refused on a pinned run (unpinned runs unchanged), engine identity refused at the certify handler, each with tests and mutation checks. Deployment order: (1) financial-control with its resolve endpoint, (2) seed `BANKREC_MATCHING_RULES_MANAGE` / `_APPROVE` in authorization-svc (403 on the new routes until then is expected), (3) set `FINANCIAL_CONTROL_SERVICE_URL` and `MATCHING_ENGINE_PRINCIPAL_ID`, (4) deploy bank-reconciliation-svc with migration `000025`. BR-04b must remember rejected pairs (not optional) |
| BR-04b | split from BR-04 | The matching engine's exact passes over the frozen population: duplicate detection, exact stable-key, exact amount + date; unique-or-ambiguous, never a pick; deterministic, idempotent, atomic; exceptions for the rest. | Not Started | After BR-04a |
| BR-04c | split from BR-04 | The governed date-tolerance pass: tolerance-based matches are proposed for a checker, never auto-confirmed. | Not Started | After BR-04b. Needs the frozen-window design settled first: the frozen book population holds only statement-date postings, but a date tolerance reaches postings on other days |
| BR-04d | split from BR-04 | Grouping passes (many-to-one, one-to-many) using BR-03 groups. | Not Started | After BR-03b1 (done) and BR-04c |
| BR-05 | bank-reconciliation-svc#A5 | Four spec lifecycle states can't be reached, and result and certification state are not separate. | Not Started | |
| BR-06 | bank-reconciliation-svc#A7 | `CompleteStatement` is a second, weaker certification path that bypasses the run's certification. | Not Started | |
| BR-07 | bank-reconciliation-svc#A8 | Late data that arrives after freeze or certification isn't detected. | Not Started | |
| BR-08 | bank-reconciliation-svc#A9 | Open `evidence_conflicts` don't block certification. | Not Started | |
| BR-09 | bank-reconciliation-svc#A10 | Read endpoints don't check `BANKREC_READ`. | Not Started | |
| BR-10 | bank-reconciliation-svc#A11 | Policy governance is self-service, and policy inputs are not validated. | Not Started | |
| BR-11a | bank-reconciliation-svc#A12 (entity scope) | Entity scope leaks: `FreezePopulation` selects lines by account and date but not legal entity, so another entity's line can be certified under the run's entity; `StartRun`'s idempotent retry returns an existing run without checking its entity; `BindPolicy` can bind another entity's policy. The account-to-entity invariant isn't constrained in the schema. | Done | `71e627dd` (2026-12-01). Migration 000021 (`bank_account_scopes` registry + trigger on lines and runs; backfill with conflict detection); BNK-01 verification before first use (`internal/accountregistry`, fail closed); StartRun retry, BindPolicy and FreezePopulation entity checks. Proof: every leak reproduced red first, edge cases (per-tenant, concurrent first use via PK, legacy conflict, disagreeing binding, BNK-01 404/403/down, no registry), mutation checks. Docs: SPEC_DEVIATIONS A12 (entity half), B20-B21; README |
| BR-11b | bank-reconciliation-svc#A12 (source) | The bank side comes from bank-rec's own `POST /v1/statement-lines` register, not BNK-03's accepted statements: no statement id, raw hash, balances or source watermark; duplicates possible through a new correlation id. Read BNK-03 lines through a new banking-connector `bank-statement-lines` population; bank-rec lines become a projection keyed by BNK-03 line id; flag-based cutover; retire the ingest route. | Done | `94336aa2` (2026-12-01). Decisions from Banking spec authority table, §9, Microservices §3.3/§17.2/§18, Blueprint §10.3. banking-connector: `bank-statement-lines` population + `date_from`/`date_to` on all banking populations (B13). bank-rec: shared `internal/popclient` contract reader (bookpop moved onto it), `internal/bankpop` (one ACCEPTED statement; missing 422, not accepted / ambiguous 409, QUARANTINED/REJECTED recorded as exclusions with line counts, inconsistent 502, forbidden 403, down 503), migration 000022 (projection columns, references widened to TEXT, population bank-source evidence; down refuses with BNK-03 data), projection keyed by BNK-03 line id with idempotent re-projection and a conflict check, sources never mix, `BANK_SIDE_SOURCE` flag validated at startup, register route 410 in bnk03 mode, bnk03 runs must carry `gl_cash_account_code`. Proof: 20-row edge-case plan covered (red first where a behaviour was new), mutation checks (410 guard, cash-account requirement, source filter). Docs: SPEC_DEVIATIONS A12 closed, B7, B22-B25; control-population-contract; README; runbook `docs/runbooks/br11b-bank-side-cutover.md`; compose/k8s flag. Found: run and BNK-03 ids must match (UUIDs vs free-form), now a cutover precondition |
| BR-11c | split from BR-11a | No governed command to resolve a bank account in conflict (two entities in existing data, or BNK-01 disagreeing with an unverified binding). Needs a maker-checker resolve action that re-verifies with BNK-01 and records evidence; until then it is an operations change. | Not Started | See bank-rec SPEC_DEVIATIONS B21 |
| BR-12 | bank-reconciliation-svc#A13 | The reconciliation certificate and its events are thin. | Not Started | |
| BR-13 | bank-reconciliation-svc#A14 | Concurrency and idempotency gaps outside certification. | Not Started | |
| BR-14 | bank-reconciliation-svc#A4 | Half of the spec's query surface is missing. | Not Started | |
| BR-15 | bank-reconciliation-svc#A6 | Manual-match evidence and approval are incomplete. | Not Started | |
| BR-16 | bank-reconciliation-svc#A15 | N+1 query shape in `FreezePopulation`. | Not Started | |
| BR-11d | split from BR-11b | `BANK_SIDE_SOURCE` is `legacy` in docker-compose and the Kubernetes manifest, so reconciliation reads its own manually entered statement-line register, not BNK-03's accepted statements. Cut over per environment following `docs/runbooks/br11b-bank-side-cutover.md`, then retire the ingest route. | Not Started | The runbook exists. Needs an environment owner. |
| BR-17a | Priority 1 (certified evidence) | Certified evidence isn't protected by the database. Reproduced against the real `CertifyRun` (scratch test, 2026-12-05): `UnmatchWithReason` on a line of a CERTIFIED day returns no error, and the live matched count fell from 2 to 1 while the certificate still says 2. Group confirm and reverse, allocation-row INSERT and DELETE, item writes and line UPDATEs have no certified-state guard. Build: a membership guard as BEFORE ROW triggers. A line that belongs to the population of a CERTIFIED run can't change; a new line for the same day stays insertable; the original lines become mutable again once the run is SUPERSEDED. Raw-SQL tests per table, plus a mutation check (remove the trigger, a test must fail). | Blocked | Design delivered 2026-12-05; waiting for architecture review of the lock mechanism. Scratch-tested only, so not an enforced invariant. Needs no business approval. |
| BR-17b | Priority 1 (live runs) | Nothing limits live runs per account-day: `StartRun` ignores a CERTIFIED run, and `SupersedeRun` inserts the successor before retiring the old run, reads it without a lock and accepts any non-superseded status. Build: a partial unique index on (tenant, account, statement date) where status is not SUPERSEDED or FAILED; `StartRun` returns 409 on conflict; supersede retires first, locks the old row and requires CERTIFIED. Pre-flight first: count existing duplicate live runs, because index creation fails if any exist. | Blocked | Scratch-tested only (20 concurrent inserts gave 1 success and 19 unique violations). Needs the read-only pre-flight on real data, and review. |
| BR-17c | Priority 1 (locking) | Writers are not serialised with certification, and triggers alone don't close the race (guard-only variant diverged in 120 of 150 and 144 of 150 trials). Build: account-level and account-day transaction advisory locks (key = first 8 bytes of SHA-256 over `bankrec:acct:v1\|tenant\|acct` and `bankrec:acctday:v1\|tenant\|acct\|date`, as a signed int64), SQL functions, Go helpers and a key-equality test. Certify, freeze, supersede and `StartRun` take both exclusive, account then day; item declare, approve and reject take them shared; triggers only try-lock (55P03, because a blocking lock inside a BEFORE ROW trigger deadlocks). READ COMMITTED is mandatory. The API must map 55P03 to a retryable response. | Blocked | Scratch-tested only (key equality 2000 of 2000; try-lock avoids the 40P01 deadlock; the late-approval straddle agrees with the lock). Needs architecture review. A state-row alternative (SELECT FOR UPDATE on one row per account-day) is untested. |
| BR-17d | Priority 1 (INSERT paths) | `reconciliation_populations`, `reconciliation_population_lines`, `reconciliation_book_population_lines` and `reconciliation_certificates` reject UPDATE and DELETE but accept INSERT from any path. Build: a lock-held assertion (`bankrec_holds_lock` reading `pg_locks`; both exclusive locks) and run status DRAFT for population inserts; run RUNNING for certificate insert; a certificate insert requires its manifest (deferred check). | Blocked | After BR-17c. Only the lock assertion has been scratch-tested. |
| BR-17e | Priority 1 (manifest) | The certificate stores counts and balances only, so cross-day dependencies (approved items, items cleared by a later run) can't be reconstructed from live tables. Build: an append-only `reconciliation_certificate_manifests` row written under the locks in `CertifyRun` (canonical RFC 8785 JSON, schema version, SHA-256 of the stored text, money as decimal strings, no live joins), an evidence sequence (`bankrec_evidence_seq`, `decided_seq`, `reversed_seq`, `evidence_cutoff_seq` on the certificate) and DB `clock_timestamp()` in place of the application clock now used for `certified_at` and decision times. | Blocked | Scratch overlay test against the real `CertifyRun` reproduced 10 stored certificate fields with 0 differences over two certifications. The hash check caught two leaks of later state in the first draft. Needs approval of content, hash and retention (Evidence, Finance Controls, Platform Architecture). |
| BR-17f | Priority 1 (clearing rule) | An item cleared by an earlier-dated run leaves a day's certificate disagreeing with its own history (scratch: stored unexplained 0, history unexplained 200). Rule: an outstanding item can be cleared only by a run with a statement date strictly later than the declaring run's, enforced in the item transition trigger. Also decide: approving a PENDING item on a certified run, and declaring an item for an already-matched journal. | Blocked | Needs Accounting and Finance Controls approval. Do not build before it. |
| BR-17g | Priority 1 (stale proposals, policy binding) | `decideGroup` does not check that an AUTOMATIC proposal's run is still live and its pin matches, so an old proposal can be confirmed under a successor run (the provenance columns already exist in migration 000025; no schema change needed). `BindPolicy` is DRAFT-only in application code with no trigger on `reconciliation_runs`. Build: a confirm-time guard (`ErrStaleProposal`; reject stays allowed) and a DB trigger that freezes the policy columns once a run is not DRAFT. Also verify a candidate defect (inferred, unverified): `CertifyRun`'s preparer set keys automatic groups by `run_id`, so matches carried over from a superseded run may be outside a successor's separation-of-duties set. | Not Started | Independent of the locking design, so it can go first. |
| BR-17h | Priority 1 (supersede) | `SupersedeRun` ("used when late data arrives after certification") has no period-reopen check, no independent approval and no audit record, and `ReperformRun` has no period check. Build: `BANKREC_RUN_SUPERSEDE_REQUEST` and `BANKREC_RUN_SUPERSEDE_APPROVE` (approver differs from requester and from the original certifier), an append-only `reconciliation_run_supersessions` audit table with an event and catalogue entry, and period authorisation (a short-lived signed single-use token from financial-close, or at minimum an in-transaction expiry re-check), re-checked at the successor's certification. | Blocked | Proposed controls, not decided. Needs Finance Controls, the access-control owner, Security and the financial-close owner (no token endpoint exists there today). |
| BR-17i | Priority 1 (frontend) | The console uses only the legacy `CompleteStatement` flow plus the read-only `GET /v1/reconciliation-runs/period-status`. Its status type lacks `PENDING_CONFIRMATION`, and its copy says an exception counts as resolved while run certification treats every non-MATCHED line as unresolved. Plan: phase 0 backend guards only; phase 1 UI fixes; phase 2 a flagged run panel (create, bind, freeze, certify, items, groups); phase 3 per-account cutover with a `Deprecation` header. No 410 without the console owner's approval and telemetry showing no external callers. | Blocked | Needs the console owner. Overlaps BR-06 (retire `CompleteStatement`). |

## P2 — No duplicate financial action on retry (E3)

| ID | Source | Issue | Status | Commit / note |
|---|---|---|---|---|
| ID-01 | financial-close-svc#A11 | `Idempotency-Key` and `expected_version` coverage on ACC-06…18 commands is partial. | Not Started | |
| ID-02 | consolidation-svc#A14 | `Idempotency-Key` is done. `expected_version` (optimistic concurrency) is still missing. | Not Started | |
| ID-03 | intercompany-accounting-svc#A10 | `Idempotency-Key` is done. `expected_version` on lifecycle commands is still missing. | Not Started | |
| ID-04 | — | Sweep every Phase 3 service for state-changing routes with no idempotency handling. List them here as new rows. | Not Started | |

## P3 — Treasury view at entity level (E4): `treasury-svc` (BNK-01/08/09/10)

| ID | Source | Issue | Status | Commit / note |
|---|---|---|---|---|
| TR-01 | treasury-svc#A9 | No real bank-balance source. The only writer of `cash_balances` is a 0.00 placeholder written at account registration, so every cash position sums zeros. Must consume BNK-03 statement balances. | Not Started | |
| TR-02 | treasury-svc#A27 | Transfer liquidity is checked against that placeholder balance. | Not Started | Depends on TR-01 |
| TR-03 | treasury-svc#A17 | Stale cash positions don't block treasury decisions. | Not Started | |
| TR-04 | treasury-svc#A16 | `CashPositionBecameStale` fires only at calculation time, not when a position ages. | Not Started | |
| TR-05 | treasury-svc#A23 | Transfer "Completed" means BNK-06 accepted the attempt, not that the money settled (BNK-07 finality). | Not Started | |
| TR-06 | treasury-svc#A24 | A returned transfer that is resubmitted reuses its original payment attempt. | Not Started | |
| TR-07 | treasury-svc#A36 | BNK-09 accepts 4 decimal places, while BNK-06 accepts 2. Precision must follow the currency. | Not Started | |
| TR-08 | treasury-svc#A15 | Only accounts in the reporting currency are counted. There is no FX translation of other-currency balances. | Not Started | |
| TR-09 | treasury-svc#A14 | Restricted cash is supplied by the caller, and the `restricted.cash.read` permission doesn't exist. | Not Started | |
| TR-10 | treasury-svc#A33 | `RunFXScenario` checks the view permission, not `fx.scenario.run`. | Not Started | |
| TR-11 | treasury-svc#A2 | Bank account `DRAFT → PENDING_VERIFICATION → ACTIVE` can't be reached. | Not Started | |
| TR-12 | treasury-svc#A7 | Maker-checker on ownership verification has a legacy hole. | Not Started | |
| TR-13 | treasury-svc#A3 | Account-number masking is trusted from the caller, not enforced. | Not Started | |
| TR-14 | treasury-svc#A5 | No sensitive-read path (`bank.account.sensitive.read`, purpose, step-up or JIT). | Not Started | |
| TR-15 | treasury-svc#A26 | The transfer subject used for approval is incomplete. | Not Started | |
| TR-16 | treasury-svc#A28 | Transfer events and evidence are thin. | Not Started | |
| TR-17 | treasury-svc#A31 | FX exposure population and lineage are thin. | Not Started | |
| TR-18 | treasury-svc#A8 | Other BNK-01 contract gaps (see the entry). | Not Started | |
| TR-19 | treasury-svc#A35 | Efficiency and transactionality items. | Not Started | |

## P4 — Journal integrity and period close (E1, E6)

| ID | Source | Issue | Status | Commit / note |
|---|---|---|---|---|
| PC-01 | general-ledger-svc#A14, financial-close-svc#A5 | The period guard is API-layer only, so a posting can race the close. | Reconfirm | Probably closed by the kernel period seal on 2026-11-28 (`KERNEL_PERIOD_SEAL_MODE=enforce` default; see financial-close-svc/SPEC_DEVIATIONS_REF05.md). Residual: a period hard-closed directly in accounting-period-svc is not sealed in GL. |
| PC-02 | financial-close-svc#A6 | ACC-14: the close certifier is not fully separated from the preparers (partially closed). | Not Started | |
| PC-03 | financial-close-svc#A12 | Most ACC-06…18 domain events are not emitted (partially closed). | Not Started | |
| PC-04 | financial-close-svc#A1 | ACC-06 control run has no full lifecycle, certification or maker-checker (partially closed). | Not Started | |
| PC-05 | financial-close-svc#A2 | ACC-06 compares live subledger totals to a period balance with no population assertion. | Not Started | |
| PC-06 | financial-close-svc#A3 | ACC-07/08 amendments are mis-spread after recognition and bypass approval. | Not Started | |
| PC-07 | financial-close-svc#A7 | ACC-09 allocations post on execution with no review, and drivers are static percentages (partially closed). | Not Started | |
| PC-08 | financial-close-svc#A8 | ACC-10 FX revaluation rates and classification are asserted by the caller. | Not Started | |
| PC-09 | financial-close-svc#A9 | ACC-17 migration accounting: remaining gaps. | Not Started | |
| PC-10 | financial-close-svc#A10 | ACC-18 lineage is one hop and has no report-fact trace. | Not Started | |
| PC-11 | general-ledger-svc#A3 | ACC-01 accounts have no Draft → Approved state and no approver on the record. | Not Started | |
| PC-12 | general-ledger-svc#A7 | The backdated-hierarchy guard is an approximation with no period linkage. | Not Started | |
| PC-13 | general-ledger-svc#A9 | Unregistered account codes are still postable (observable only). | Blocked | Cross-service enforcement decision is open |
| PC-14 | general-ledger-svc#A12 | Parent-level balance aggregation is not defined. | Not Started | |

## P5 — Consolidation baseline: `consolidation-svc` (ACC-12/13)

| ID | Source | Issue | Status | Commit / note |
|---|---|---|---|---|
| CN-01 | consolidation-svc#A3 | No currency translation. Child balances in different currencies are summed raw and labelled `target_currency`. | Not Started | |
| CN-02 | consolidation-svc#A6 | Run state model is RUNNING → COMPLETED inside one request. There's no Draft → … → Review → Certified/Superseded and no maker-checker. | Not Started | |
| CN-03 | consolidation-svc#A8 | `ApplyAdjustments` isn't implemented. POSTED adjustments are never applied to a run. | Not Started | |
| CN-04 | consolidation-svc#A4 | Inputs are live journals, not certified snapshots, and are never locked. | Not Started | |
| CN-05 | consolidation-svc#A15 | No `Draft` adjustment state. | Not Started | |
| CN-06 | consolidation-svc#A7 | No ownership %, NCI or effective-dated group structure. | Not Started | |
| CN-07 | consolidation-svc#A11 | `GetGroupBalance` and `DrillEntityContribution` are partial. | Not Started | |
| CN-08 | consolidation-svc#A12 | The snapshot signature is keyed with the tenant id. It should use the ECDSA key ring like GL and close. | Not Started | |

## P6 — Intercompany: `intercompany-accounting-svc` (ACC-11)

| ID | Source | Issue | Status | Commit / note |
|---|---|---|---|---|
| IC-01 | intercompany-accounting-svc#A2 | No `ListUnmatchedIntercompany` query as the spec names it (the unscoped-read part is closed). | Not Started | |

## P7 — AP / procure-to-pay governance (E2): never audited

These services have no `SPEC_DEVIATIONS.md`, so their gaps against the spec are unknown.
Each row is an audit: produce the file, then add the gaps it finds as new rows.

| ID | Scope | Issue | Status | Commit / note |
|---|---|---|---|---|
| AP-AUD-01 | accounts-payable-svc (AP-05/06) | No spec-deviation audit. Last touched 2026-10-09. | Not Started | |
| AP-AUD-02 | invoice-approval-svc | Thin: create, list, get and decide only; 1 migration; untouched since 2026-09-02. Audit against the Blueprint "Invoice Approval Service" and AP-05/AP-10. | Not Started | |
| AP-AUD-03 | purchase-request-svc (AP-02) | No spec-deviation audit. | Not Started | |
| AP-AUD-04 | purchase-order, goods-service-receipt, supplier-financial-profile (AP-01/03/04) | No spec-deviation audit. | Not Started | |
| AP-AUD-05 | expense-claim, payable-open-item (AP-07/08) | No spec-deviation audit. | Not Started | |
| AP-AUD-06 | payment-proposal, payment-authorization, payment-run, supplier-recovery (AP-09…12) | No spec-deviation audit. | Not Started | |
| AR-AUD-01 | accounts-receivable-svc (AR-01…10) | Code for all 10 specs exists in `internal/ar01…ar10`, but there's no `SPEC_DEVIATIONS.md`. | Not Started | |

## P8 — Shadow Ledger (E7)

| ID | Source | Issue | Status | Commit / note |
|---|---|---|---|---|
| SL-01 | general-ledger-svc#A22 | Shadow Ledger and Equivalence Reports were built 2026-11-30 (migration 000040) with no independent verification. Verify against Blueprint §07 Phase 3 "Shadow Ledger". | Not Started | |

---

## P9 — Payment execution chain: initiation, status and finality (E2, E3)

Found while mapping the payment workflow (2026-12-05). `payment-initiation-adapter-svc` (BNK-06) and `payment-status-svc` (BNK-07) carry their own `SPEC_DEVIATIONS.md`; the rows below are the gaps that can send the wrong money or accept a payment outcome on assertion. Reconfirm each against the real code first (working rule, step 1).

| ID | Source | Issue | Status | Commit / note |
|---|---|---|---|---|
| PY-01 | payment-initiation-adapter-svc#A2 | The authorized subject is not bound to the attempt. `PrepareAttempt` compares only the opaque `ProposalFingerprint`, never the request's payer account, payee, amount, currency or execution date with the authorization's own fields, so anyone holding one live APPROVED authorization fingerprint can prepare an attempt for a different payee or amount for the same legal entity (BNK-06 invariant 13, negative path 21). Fix: each verifier returns the protected subject (or a canonical hash) and the adapter recomputes and compares it before insert. | Not Started | The largest money-moving gap in the chain. A cross-service contract change (payment-authorization-svc, treasury-svc, payroll-run-svc): confirm who owns those first. |
| PY-02 | payment-initiation-adapter-svc#A3 | The default (legacy) send path has no durable in-flight state: two concurrent submits can both reach the provider; a crash after the provider accepted but before `MarkSubmitted` leaves the row PREPARED and the next caller may send again; a retry from PENDING_UNKNOWN resends without asking the provider (BNK-06 invariant 14, negative paths 23 and 24). The INT-07 provider engine already does compare-and-set and reconcile-before-resend, but only when `PROVIDER_ADAPTERS_ENABLED=true`, which is the non-default. Fix: make that path the only one, or add compare-and-set to the legacy path. | Not Started | |
| PY-03 | payment-initiation-adapter-svc#A5 | `ResolveAmbiguousSubmission` can assert SUBMITTED or REJECTED on a free-text note, with no provider evidence, no second actor and no outbox event, so downstream consumers never learn the outcome. Needs an evidence reference, a second approver and the right domain event. | Not Started | Needs a policy decision (and the BNK-07 exceptional workflow for a manual finality assertion). |
| PY-04 | payment-status-svc#A2, #A10 | `PollPaymentStatus` is caller-attested, not a provider poll (no outbound provider query, schedule, backoff or freshness measure). `ResolveStatusConflict`, `RecordReturn` and `CancelPaymentWhereSupported` accept an assertion or free text, not evidence. Fix once a provider exists: an authenticated provider poll with durable polling state, and an evidence reference plus a second approver on manual finality and conflict resolution. | Blocked | Depends on PY-05. |
| PY-05 | payment-initiation-adapter-svc, payment-status-svc#A2 | There is no real bank or PSP integration in this repo. The default adapter is a stub that "never calls anything external", and `PROVIDER_ADAPTERS_ENABLED` is set in no deployment manifest I found (docker-compose, kubernetes). The chain from AP-11 to BNK-07 has only ever run against the stub. Connect one provider in a sandbox end to end (prepare, submit, ambiguous timeout, callback, poll, settle, return) before any production claim. | Blocked | Needs a provider and contract decision (Treasury, Banking, Security). |
| PY-06 | BNK-07 / BNK-03 | Statement evidence does not confirm payments automatically: `link-statement` has no caller outside payment-status-svc, and nothing consumes an accepted bank statement or canonical transaction to confirm settlement (spec negative path: "Provider says settled but statement evidence conflicts and is ignored"). Build the automated link from BNK-03/04 canonical transactions to payment attempts, raising a conflict when they disagree. | Not Started | Design can start now; realistic testing depends on PY-05. |
| PY-07 | payment-initiation-adapter-svc#A6 (still open) | payment-run-svc, payroll-run-svc, treasury-svc and accounts-receivable-svc hold amounts as `float64` before calling the adapter, so a value they have already rounded arrives rounded. The adapter now refuses what it can't hold but can't recover lost digits. Send decimal text from each caller. | Not Started | Cross-service; the same money rule as BR-01. |

## X — Cross-cutting findings raised while working rows

| ID | Found in | Issue | Status | Commit / note |
|---|---|---|---|---|
| XC-07 | BR-04 analysis | reconciliation-intelligence-svc picks its governed date tolerance as the highest-version policy row from financial-control-svc's list, decoding only four fields. It ignores `approved_by`, `effective_from` and `permitted_contexts`, so a pending or future-dated version (for example a widened tolerance) would be applied. financial-control's own run creation resolves only `approved_by IS NOT NULL AND effective_from <= today`. The tolerance is also fetched at call time, not pinned, and the search horizon is an ungoverned environment setting. Required: select only approved, effective versions for a permitted context. | Not Started | Advisory only today, so nothing is auto-matched wrongly. BR-04 must not reuse this selection |
| XC-08 | BR-04 analysis | reconciliation-intelligence-svc reads live data on both sides (bank-rec's UNMATCHED statement-line register by account/date, GL entries over a window around the statement date), not the run's frozen population. Results are not reproducible (no hash or watermark), and a re-run can differ. bank-rec offers no way to read the population's lines (A4). Required: read the frozen population. | Not Started | BR-04 owns its own matching, so this does not block it |
| XC-09 | BR-04 analysis | reconciliation-intelligence-svc's line query (`GET /v1/statement-lines?bank_account_id&statement_date&status=UNMATCHED`) has no source filter. In `BANK_SIDE_SOURCE=bnk03` mode it could read leftover register lines that are outside the run's frozen population and suggest matches for them. Required: respect the run's bank-side source. | Not Started | Not reproduced by a test yet; confirm first |
| XC-10 | BR-04 analysis | financial-control-svc stores and returns a tolerance policy's `permitted_contexts` but nothing enforces them: not the list endpoint, not `CreateRun`'s resolution. A policy meant for one use could be applied to another. | Partially closed | `e8a8c656` (2026-12-03): the new `GET /controls/v1/tolerance-policies/resolve` enforces the context (explicit, exact, an empty list refuses) and returns only approved, effective policies with a provenance digest; policy creation validates context names. Open: `CreateRun`'s internal resolution still ignores contexts; the list endpoint still returns everything (XC-07 is its consumer-side defect). financial-control SPEC_DEVIATIONS B11 |
| XC-01 | BR-01 | bank-reconciliation-svc's Docker image can't build: `go.mod` has `replace zoiko.io/eventing => ../eventing`, but docker-compose builds with the service folder as context, so `../eventing` is outside it and `go mod download` fails. Probably every service using a `../` replace has the same problem. Needs a repo-root build context or vendoring. | Not Started | Pre-existing; not caused by BR-01 |
| XC-02 | BR-01 | `_contract/types.MoneyDecimal` (the shared ZS-DATA-001 money type, unused by any service so far) has three problems: `Value()` pads to 12 dp, JSON is a string, and the parser accepts "1/3". Every service has built its own exact type instead (GL `Amount`, bank-rec `exact.Decimal`). Decide: fix and adopt platform-wide, or retire it. | Not Started | Needs an owner decision; see bank-reconciliation-svc SPEC_DEVIATIONS B9 |
| XC-03 | BR-02a | `GL_CONTROL_POPULATION_READ` (and every other control-population read action) is not seeded in authorization-svc, so in a real environment every freeze is refused 403 `book_source_forbidden` until it is granted. | Not Started | Belongs to authorization-svc's owner; fails closed until then |
| XC-04 | BR-02b analysis | banking-connector-svc BNK-03 `ValidateStatement` (the statement guard opening + lines = closing) reads balances and line sums as `float64` and compares within a 0.005 epsilon, the BR-01 defect class: a 3-decimal statement or a large one can pass or fail wrongly. BNK-03 negative path: "Closing balance inconsistent with source population". | Done | `ab66509a` (2026-12-01). Exact `internal/exact.Decimal` on every BNK-03/04 money type; ingestion sends exact text (no float8); exact SQL guard with no tolerance; migration 013 (NUMERIC + CHECK, min scale 4, refusing down); event schemas corrected; empty-statement `lines: null` fixed. Proof: 7 red-first tests + edge cases, report SQL tested, mutation check. Existing data: report only (SQL + runbook `docs/runbooks/xc04-statement-balance-review.md`). Docs: banking-connector SPEC_DEVIATIONS A26 closed, B10-B12. Spun out XC-05 (legacy bypass; also the ingest route refuses a no-line statement) and XC-06 (treasury float consumer) |
| XC-05 | XC-04 analysis | banking-connector-svc legacy route `POST /v1/banking/connections/{id}/statements` (`RecordStatement`) inserts a statement straight into ACCEPTED with balances and no lines, never checking opening = closing: BNK-03 negative path "Statement closing balance inconsistent but accepted" by another door. | Not Started | Bypass, not precision; kept out of XC-04 |
| XC-06 | XC-04 analysis | treasury-svc consumes `bank-statement.accepted` `closing_balance` as `float64` (`internal/events/bank_statement_consumer.go`), its BNK-08 bank-balance input; XC-04 makes the producer exact but this consumer still rounds. Also suggests TR-01 ("no real bank-balance source") may be stale: reconfirm. | Not Started | Consumer side of XC-04 |
| XC-11 | PR #274 CI check | Seven finance services are in no CI workflow, so nothing builds, vets or tests them on a PR: banking-connector-svc, financial-control-svc, payment-run-svc, payment-proposal-svc, payment-authorization-svc, payable-open-item-svc and reconciliation-intelligence-svc (verified 2026-12-07: not mentioned anywhere in `.github/workflows/`). A test that no longer compiled in banking-connector-svc after the merge from main was not caught by CI. Add them to the matrix, with `TEST_DATABASE_URL` and the integration step where they have store tests. | Not Started | Check the rest of the roughly 120 services against the matrix too. |
| XC-12 | PR #274 merge repair | The merge of main into satyaprakash-changes (`73e7ea8f`) was resolved by deleting both sides of several conflicts, which left a broken build: eventing `catalogue_test.go` (the count check), general-ledger-svc `config.go` (11 `Config` fields), `cmd/server/main.go` (the handler wiring and the certification-watch block) and `kernel_integration_test.go` (the handler setup). A semantic clash also broke banking-connector-svc `mapping_exception_authz_test.go` (`Amount: 9` against the `exact.Decimal` type from XC-04). The four GL kernel event types that had schemas but no catalogue entry were registered (extension count 373 to 377), and the fake legacy-HMAC fixture `0123456789abcdef0123456789abcdef` was allowlisted in `.gitleaksignore`. Rule from now on: after resolving a conflict, build, vet and test every touched service, with and without `-tags integration`. | Done | `647f542a` (2026-12-07). Verified locally (vet and tests in eventing, general-ledger-svc, banking-connector-svc and both signing packages), then green in CI on PR #274 (all jobs, including eventing, general-ledger-svc and gitleaks). |

## Explicitly not on this tracker

- general-ledger-svc#A10, #A11: spec negative paths that have no counterpart because
  there is no delete and no activate route. Nothing to fix.
- general-ledger-svc#A13: routes follow house style. That's a style decision, not a gap.
- treasury-svc#A37: a note on the REF-03 registry mode, already rolled out.

## Change log

| Date | Change |
|---|---|
| 2026-11-30 | Tracker created from Blueprint Phase 3, the four detailed specs, and open A-entries in the services' SPEC_DEVIATIONS files. |
| 2026-12-01 | BR-01 Done. BR-01b split out. XC-01 and XC-02 added. |
| 2026-12-01 | BR-02 split into BR-02a (book population) and BR-02b (balances). BR-01 commit is `6a141fdf`. |
| 2026-12-01 | BR-02a Done. BR-02c and XC-03 added. |
| 2026-12-01 | BR-02c Done. BR-02a commit is `b4dacbd5`. XC-04 added (BNK-03 float balance check). |
| 2026-12-01 | XC-04 Done. BR-02c commit is `f67967f2`. XC-05 and XC-06 added. |
| 2026-12-01 | BR-11 split into BR-11a (entity scope) and BR-11b (source). BR-11a Done; BR-11c added. XC-04 commit is `ab66509a`. |
| 2026-12-01 | BR-11b Done (BR-11a commit is `71e627dd`). Next: BR-02b (balance proof), whose bank-side balance source is now BNK-03. |
| 2026-12-02 | BR-02b split into BR-02b1 (balance sources) and BR-02b2 (the proof). BR-11b commit is `94336aa2`. BR-02b1 Done. |
| 2026-12-02 | BR-02b2 Done (BR-02b1 commit is `2469e7b5`). bank-reconciliation-svc A1 fully closed. |
| 2026-12-02 | BR-01b Done (BR-02b2 commit is `81dcc763`), re-aimed to BNK-03 validation. |
| 2026-12-02 | BR-03 split into BR-03a (the group), BR-03b (one-to-many / many-to-many), BR-03c (partial, after BR-10). BR-01b commit is `a7b68b97`. BR-03a Done. |
| 2026-12-03 | BR-03b split into BR-03b1 (multi-line groups within a day) and BR-03b2 (partial use across days). BR-03a commit is `8c5410bd`. BR-03b1 Done. |
| 2026-12-03 | financial-control-svc: tolerance resolution endpoint with context enforcement (XC-10, first part of BR-04a). |
| 2026-12-03 | BR-03b1 commit is `1a42e1ba`. BR-04 explained and its owner decided (A: bank-reconciliation-svc owns deterministic matching); split into BR-04a/b/c/d. XC-07, XC-08 and XC-09 added from the inspection of reconciliation-intelligence-svc. No BR-04 code written. |
| 2026-12-03 | BR-04a Done (financial-control part is `e8a8c656`; the bank-reconciliation commit is recorded in the next entry). Next: BR-04b (exact passes). BR-04c still needs the frozen-window design settled first. |
| 2026-12-04 | Eventing: the 11 bank-reconciliation event types missing from the central catalogue (`match-group.*`, `reconciling-item.*`, `matching-rules.*`) are registered in `a5986bf6` (owner Bank Reconciliation Service; only consumer found: audit-event-store-svc). Verified: the eventing catalogue package, `policy`, accounting-period-svc events and the bank-reconciliation unit and integration suites pass. **The central catalogue test still fails**, solely on 4 general-ledger types not registered by their owner: `accounting.kernel.trial-balance.generated`, `.validated`, `.mismatch-detected` and `accounting.kernel.shadow-equivalence.reported` (reported to the GL owner, untouched here). |
| 2026-12-07 | Rows added from the Priority 1 certified-evidence investigation (BR-17a to BR-17i), the bank-side cutover (BR-11d), the payment execution chain (new group P9: PY-01 to PY-07) and two cross-cutting findings (XC-11 CI coverage, XC-12 merge repair). Scoreboard E2, E3 and E5 updated. Nothing was built for these rows; BR-04b is still not started. The Priority 1 design is not approved. |
