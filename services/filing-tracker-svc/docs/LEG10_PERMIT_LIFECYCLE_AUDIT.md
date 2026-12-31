# LEG-10 License / Permit Register: lifecycle audit

Service: `filing-tracker-svc` (spec conflict: the CTO directive says filing tracking must not be equated with permit coverage).
Spec: Legal domain spec §12 (LEG-10) and §12.1. Method: read of the code and migrations in this service, then the tests
run against a throwaway Postgres. Nothing here was checked against a live authority, ORG, GOV or INT service.

Status key: IMPLEMENTED, PARTIAL, MISSING. Line numbers are as of this audit (after the changes in section 5).

## 1. Permit coverage versus plain filing tracking

The service hosts two unrelated registers that share a process, a tenant/RLS model, an outbox and a permission client.

| Function | Tables | Code | Is it LEG-10 permit coverage? |
|---|---|---|---|
| Statutory filing requirements: schedule, due, submit, confirm, reject, overdue | `filing_requirements` (000001-000005) | `internal/handler/handler.go`, `internal/store/pg_store.go`, `internal/sweep` | **No.** Plain filing tracking (LEG-12-adjacent). A filing is an obligation with a due date and an outcome. It has no grant, scope, conditions or suspension. |
| Permit register: application to grant, scope, conditions, renewal, suspension, revocation, surrender, expiry, evidence, history | `permits`, `permit_conditions`, `permit_scope_items`, `permit_evidence`, `permit_events`, `permit_lead_profiles` (000006-000013) | `internal/handler/permits.go`, `permit_lead.go`, `permit_waiver.go`, `internal/store/permits.go`, `permit_lead.go`, `permit_sweep.go`, `permit_waiver.go`, `internal/domain/permit*.go`, `internal/events/permit.go` | **Yes.** This is the only part of the service that is permit coverage. |
| Shared plumbing: RLS, outbox, `row_version`, jurisdiction check, authz client | n/a | `internal/outbox`, `internal/middleware`, `internal/jurisdictions`, migrations 000002-000004, 000011, 000012 | Infrastructure for both. |

No filing-tracker function is used as a stand-in for a permit function. The permit tables are separate from the filing
tables and there is no foreign key between them. The one link between the two registers is conceptual: a filing can
be a renewal filing, but nothing in the code ties a filing to a permit (see OPEN QUESTION Q5).
Whether the permit register should stay in this service is an ownership decision for the service owner and architecture
(Q1); this audit does not move it and creates no new service.

## 2. Lifecycle audit

Spec states: Draft/Application → Pending → Granted/Active → Renewing → Suspended/Expired/Revoked/Abandoned.
Mapping used by the code: APPLIED (draft) → PENDING → ACTIVE; RENEWAL_PENDING is derived on read (an ACTIVE permit with
a renewal application lodged); SUSPENDED, REVOKED, SURRENDERED, EXPIRED, WITHDRAWN (abandoned) are stored
(`internal/domain/permit.go:39-60`, `migrations/000008`).

### 2.1 Named commands

| Spec command | Status | Evidence |
|---|---|---|
| CreatePermitRecord | IMPLEMENTED | `POST /v1/permits` `handler/permits.go:119` → `store.CreatePermit` `store/permits.go:141`. Entity, type, title, authority, jurisdiction, scope text, applied_on. Emits `permit.applied`. |
| SubmitApplication | IMPLEMENTED | `POST /{id}/submit` → `SubmitPermitApplication` `store/permits.go:385`. APPLIED → PENDING; the authority's `submission_ref` is required (CHECK `ck_permit_submitted`, 000008). |
| RecordGrant | IMPLEMENTED | `POST /{id}/issue` → `RecordPermitIssue` `store/permits.go:295`. From APPLIED or PENDING. Requires permit_no, issued_on and `evidence_ref`; links the permit document as evidence (unverified). CHECK `ck_permit_granted`. |
| RecordCondition | IMPLEMENTED | `POST /{id}/conditions` → `AddPermitCondition` `store/permits.go:534`; refuses a final permit. |
| Renew | PARTIAL | Two steps exist: `renewal-application` (`RecordRenewalApplication` :314) and `renew` (`RenewPermit` :330, evidence required, must move expiry later, history keeps the old date). But `permits.expires_on` is overwritten in place, so the original issued term is only recoverable from `permit_events`. Spec 12.1 says a renewal "never edits the original issued term". See Q2. |
| Suspend | PARTIAL | `POST /{id}/suspend` → `SuspendPermit` :372, ACTIVE → SUSPENDED, reason required, expected_version honoured, history row. Evidence is optional, and there is no maker-checker (see 2.3). Reinstate exists (:375). |
| Revoke | PARTIAL | `POST /{id}/revoke` :378, from ACTIVE or SUSPENDED, final, uses the HIGH-risk `PERMIT_TERMINATE` action. Evidence optional, no maker-checker. |
| RecordExpiry | IMPLEMENTED | `POST /{id}/expiry` → `RecordPermitExpiry` :400. Evidence required, `PERMIT_TERMINATE`, final. Date-only expiry is reported (`expiry_basis` DATE_ONLY) but never stored as EXPIRED. |
| Surrender / Withdraw (abandon) | IMPLEMENTED | `surrender` from ACTIVE/SUSPENDED, `withdraw` from APPLIED/PENDING (:418). Not named in the spec but covers "Abandoned". |

### 2.2 Queries / read surfaces

| Spec surface | Status | Evidence |
|---|---|---|
| GetPermit | IMPLEMENTED | `GET /v1/permits/{id}`: open/overdue condition counts, evidence count, `row_version`, `authority_verified:false`. |
| ListActivePermits | IMPLEMENTED | `GET /v1/permits?legal_entity_id=&status=ACTIVE` (also derived EXPIRED/RENEWAL_PENDING, `expiring_within_days`); `GET /v1/permits/summary`. |
| ListConditions | IMPLEMENTED | `GET /{id}/conditions` and register-wide `GET /v1/permit-conditions` (open conditions, overdue first). |
| GetRenewalSchedule | IMPLEMENTED (new) | Before this audit only partial (`expiring_within_days` filter and the sweep). Now `GET /v1/permit-renewal-schedule` (`handler/permit_waiver.go`, `store/permit_waiver.go`): ACTIVE permits by expiry with `notice_from`, `lead_days`, `lead_source`; `date_basis` is always DATE_ONLY. |
| GetAuthorityEvidence | PARTIAL | `GET /{id}/evidence` lists linked document references and `GET /{id}/events` the append-only history. Evidence has no type, so authority-issued artifact, inspection evidence and status acknowledgement cannot be told apart (Q4). References are not checked against document-vault-svc (`link_verified:false`). |

### 2.3 Cross-cutting requirements

| Requirement | Status | Evidence |
|---|---|---|
| Scope | IMPLEMENTED | `permits.scope` text plus structured, append-only `permit_scope_items` (SITE/ACTIVITY/PRODUCT/AREA/OTHER), add/end with reason (000007). Scope is as stated, not verified with the authority. |
| Conditions: record and meet | IMPLEMENTED | `permit_conditions`; meet needs `evidence_ref` (CHECK `ck_pc_met`); wording and date cannot be edited (trigger `permit_guard`); `met_late` is recorded. |
| Conditions: change (PermitConditionChanged) | IMPLEMENTED (new) for waiver/removal; PARTIAL overall | Added: the authority waives or removes a condition, `POST /{id}/conditions/{condition_id}/waive`, evidence and reason required, final, event `permit.condition_waived`. Still missing: amending a condition's wording or due date, or superseding it with a linked replacement (Q3). |
| Reporting duties as recurring obligations | MISSING | A condition is a single item with an optional date; there is no recurrence and no reporting-duty type (Q3). Condition due dates do not feed LEG-12. |
| Suspension/revocation with evidence | PARTIAL → improved | `evidence_ref` is optional on suspend, reinstate, revoke, surrender and withdraw. Changed in this pass: when supplied it is now also linked into `permit_evidence`, so it reads back through GetAuthorityEvidence (before it lived only in the history JSON). Making it mandatory is a policy choice (an entity-initiated suspension has no authority document) so it was not done (Q6). |
| Independent approval / maker-checker | MISSING | The permit routes have no second-approver step. `X-Principal-Id` is checked against access-control-svc (`PERMIT_STATUS_CHANGE`, `PERMIT_TERMINATE`); that is one actor, one decision. Only filings have a SoD check (`hardening_test.go` store SoD on Confirm). Spec: "regulated operations may require maker-checker". Which permit types, which transitions and who approves is a policy decision, not built (Q7). |
| Expiry / lead-time reminders | IMPLEMENTED | `store/permit_sweep.go`: `permit.renewal_due` within the lead time (jurisdiction profile, else entity-wide profile, else a stated 90-day default, lead source recorded) and a DATE_ONLY `permit.expired` notice, once per expiry date. The sweep changes no status. Profiles are append-only versions (000010). The lead times are tenant configuration; none is presented as a legal period. |
| Authority evidence outranks calculated expiry (12.1) | IMPLEMENTED | `Permit.Derive` `domain/permit.go:103`; stored EXPIRED only via RecordExpiry with evidence; `authority_verified` is hard-wired false. |
| Jurisdiction link | PARTIAL | `jurisdiction_id` is required and `jurisdiction_check` records VERIFIED/NOT_CHECKED/etc. from jurisdiction-rules-svc, never refusing the write (`handler/jurisdiction.go:18`, 000011). No jurisdiction-specific content is held. No link to a LEG-12 calendar item. |
| ORG-03 entity / ORG-09 registration identifier | PARTIAL | `legal_entity_id` is required but carried as given, not resolved against ORG-03. There is no field referencing an ORG-09 registration identifier (Q8). |
| Evidence gating on commands | IMPLEMENTED for grant, renew, expiry, condition met, condition waiver; optional for suspend/revoke etc. | `Validate()` in `domain/permit.go` rejects an empty `evidence_ref` for those commands. |
| Optimistic concurrency | IMPLEMENTED | `permits.row_version` (000012) bumped by trigger; `withExpectedVersion` on every permit state command (`handler/permits.go`), `checkExpectedVersion` in `store.change`, 409 `version_conflict`. Conditions, scope and evidence are child rows and are not versioned; condition meet/waive are protected by `FOR UPDATE` plus the final-state trigger. |
| RLS and append-only history | IMPLEMENTED | `ENABLE` + `FORCE ROW LEVEL SECURITY` and `tenant_isolation` policies on all permit tables (000006, 000007, 000010); `permit_guard` trigger forbids DELETE and edits to identity fields, final statuses and met/waived conditions; `permit_events` is insert-only and every command writes it in the same transaction as the outbox event (`permitEmit` `store/permits.go:114`). Sweep scan policy is SELECT-only (000009). |
| Events and catalogue | PARTIAL | 24 permit events are mapped in `internal/events/canonical.go` (`com.zoikosuite.legal.license.*`). Spec event set: PermitGranted → `issued`, PermitConditionChanged → `condition-added`/`-met`/`-waived`, PermitRenewalDue → `expiring`, PermitSuspended, PermitExpired, PermitRevoked: all have a mapping. The new `condition-waived` type is not yet in the central catalogue (the caller registers it). |
| OpenAPI parity | IMPLEMENTED | `TestOpenAPIMatchesRouter` passes, including the two new operations and `x-required-action` on each. |
| Authority status conflict / Pending-Unknown | MISSING | Spec: "Authority status conflicts or unknown external response create Review/Pending-Unknown". There is no INT authority adapter, so no external response exists to conflict with, and there is no Review/Pending-Unknown state (Q9). |
| Permit blocking operations via GOV policy | NOT IN THIS SERVICE | No emitted "permit invalid" signal beyond the events; GOV policy mapping is outside this service. Not verified. |
| Conditions do not directly alter operational configuration (12.1) | IMPLEMENTED | Conditions are records only; nothing in the service writes operational configuration. |

## 3. What is permit coverage and what is not (summary)

* Permit coverage: everything under `/v1/permits`, `/v1/permit-conditions`, `/v1/permit-lead-profiles`, `/v1/permit-renewal-schedule` and the permit date sweep.
* Plain filing tracking, not permit coverage: everything under `/v1/filing-tracker/requirements` and `internal/sweep` (filing due/overdue).
* A permit's renewal does not create or complete a filing, and a filing does not renew a permit.

## 4. Open questions (not built)

* Q1. Ownership: does the permit register stay in filing-tracker-svc, or move? Needs the service owner and architecture.
* Q2. Renewal term history: should a renewal append a separate `permit_terms` row (term start/end, evidence, supersedes) rather than update `expires_on`? It needs a design for what the register of record is for "current term".
* Q3. Condition amendment, supersession and recurring reporting duties: who may amend, whether a condition has a type (REPORTING, INSPECTION, FINANCIAL...), and recurrence rules (those would be jurisdiction/tenant content).
* Q4. Evidence classification: an evidence-kind vocabulary (authority artifact, inspection, status acknowledgement, renewal notice) and whether document-vault-svc ownership is verified on link.
* Q5. Link between a permit and LEG-12 / filing items (renewal filing, reporting duties).
* Q6. Whether suspension/revocation evidence is mandatory, and for which actor (entity-initiated vs authority-ordered).
* Q7. Maker-checker for suspend, revoke, expiry and renewal: per permit type or tenant policy, approver role, expiry of an unapproved request, and where the policy lives (GOV-05/06).
* Q8. ORG-09 registration identifier reference and ORG-03 existence check for `legal_entity_id`.
* Q9. Review/Pending-Unknown state and INT authority adapter semantics.

## 5. Changes made in this pass (additive only)

1. Migration `000013_permit_condition_waiver`: `permit_conditions.status` may be WAIVED, with `waived_on/by`, `waive_reason`, `waive_evidence_ref`, CHECK that a waiver carries all four, and `permit_guard` extended so a waived condition is final. Down migration restores the 000008 guard and refuses (constraint failure) while a WAIVED condition exists.
2. `POST /v1/permits/{id}/conditions/{condition_id}/waive` (action `PERMIT_STATUS_CHANGE`, existing), event `permit.condition_waived`.
3. `GET /v1/permit-renewal-schedule` (action `PERMIT_READ`, existing).
4. Evidence supplied with suspend, reinstate, revoke, surrender and withdraw is now linked into `permit_evidence`.
5. A met-condition request on a WAIVED condition returns 409 instead of reaching the trigger.
6. Tests: `internal/handler/permit_waiver_test.go`, `internal/store/permit_waiver_pg_test.go`.

## 6. Round-2 directive Q1 reconciliation (migration 000015)

Service stays `filing-tracker-svc`; permit records stay separate from filing records. Added only what was missing; the
Q-numbers in section 4 that this closes: Q2 (renewal history is now append-only rows), Q6/Q7 (maker-checker), Q9 (conflict state), Q5 (links).
Authority-specific legal effect is not coded: the register records the authority act as evidence; an internal approval never simulates it.

| Directive requirement | Schema | API | Action (IAM) | Event | Tests |
|---|---|---|---|---|---|
| Rejection | `permits.status` REJECTED (final) | `POST /{id}/reject` | PERMIT_STATUS_CHANGE | permit.rejected | `TestQ1_RejectionIsFinalAndRecordedAgainstEvidence` |
| Suspend / revoke / reinstate maker-checker; variation; authoritative correction | `permit_change_requests` (DB: decider != requester, one pending per kind, decided rows final) | `POST/GET /{id}/change-requests`, `/approve`, `/decline`; direct suspend/revoke/reinstate answer 409 `maker_checker_required` | PERMIT_STATUS_CHANGE / PERMIT_TERMINATE / PERMIT_UPDATE to request by kind; PERMIT_CHANGE_APPROVE to decide (access-control 000089) | permit.change_requested, .change_declined, .suspended, .revoked, .reinstated, .varied, .corrected | `TestQ1_MakerChecker_*`, `TestQ1_AuthoritativeCorrectionAndVariation` |
| Stale revision | request bound to `row_version`; approval refused if the permit moved | 409 `version_conflict` | n/a | n/a | `TestQ1_StaleRevisionIsRefused` |
| AUTHORITY_CONFLICT (separate axis), blocks certification, routes to Legal, originals preserved | `permits.conflict_status`, `permit_authority_facts`, `permit_conflicts` (facts append-only; conflict facts immutable) | `POST/GET /{id}/authority-facts`, `GET /{id}/conflicts`, `POST /{id}/conflicts/{id}/resolve` | PERMIT_UPDATE to record; PERMIT_CONFLICT_RESOLVE to resolve (independent of raiser and both recorders) | permit.authority_fact_recorded, .authority_conflict_raised, .authority_conflict_resolved | `TestQ1_ConflictingRegulatorEvidence` |
| Unverified evidence does not establish validity | `permit_evidence.evidence_digest/evidence_role`, `permit_evidence_verifications` (DB: verifier != linker, VERIFIED needs digest) | `POST /{id}/evidence/{id}/verify`; `GET /{id}` returns `assurance` | PERMIT_EVIDENCE_VERIFY | permit.evidence_reviewed | `TestQ1_UnverifiedEvidenceDoesNotEstablishValidity`, `TestComputeAssurance_*` |
| Renewal never auto-extends; duplicate renewal | `permit_renewals` (append-only APPLIED / GRANTED) | `POST /{id}/renewal-application` now 409 `duplicate_renewal`; `GET /{id}/renewals` | PERMIT_UPDATE / PERMIT_READ | permit.renewal_applied, permit.renewed | `TestQ1_RenewalRequestNeverExtendsAndCannotBeDuplicated` |
| Date precision | `permits.*_precision` (UNSTATED unless stated) | grant and correction bodies | n/a | n/a | `TestQ1_UnverifiedEvidence...`, domain tests |
| Linked filings, same scope, versioned lineage | `permit_filing_links` | `POST /{id}/filing-links`, `/{filing_id}/unlink`, `GET` (`?history=true`) | PERMIT_UPDATE / PERMIT_READ | permit.filing_linked, permit.filing_unlinked | `TestQ1_FilingLinksStayInTheSameEntityAndAreVersioned` |
| Expiry sweep | unchanged (`permit_sweep.go`); notice now carries `authority_conflict` | n/a | system actor | permit.renewal_due, permit.expired (DATE_ONLY) | `TestQ1_ExpirySweepPreservesDeadlinesAndNeverChangesStatus` |

Not built: any UI; any authority adapter or INT integration (so nothing is verified with a real regulator); a per-permit-type policy for which
transitions are protected (protection is on for suspend/revoke/reinstate whenever the lifecycle store is wired); document-vault ownership check of evidence refs;
renewal history before migration 000015 stays only in `permit_events`; the grant-evidence role backfill matches the fixed description text only.
