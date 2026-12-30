# **ZOIKOSUITE**

## **Microservices Specification Pack**

### **Governed Business Operations Intelligence Platform**

**Classification**
 CONFIDENTIAL — INTERNAL STRATEGIC DOCUMENT

**Standard**
Enterprise SaaS · Engineering Specification

**Control Targets**
 ISO 27001 · SOC 2 Type II · GDPR · CCPA-aligned architecture posture

**Architecture Style**
 Governance-First · Event-Driven · API-First · Multi-Entity · Multi-Jurisdiction

**Version**
 1.1 — Sovereign Microservices Specification Pack Refined

**Document**
 03 of 06 in the ZoikoSuite Architecture Series

## **ARCHITECTURE SERIES**

**01** Sovereign Back-End Architecture
 **02** System Architecture Diagram Pack
 **03** Microservices Specification Pack *(this document)*
 **04** Data Model / ERD Pack
 **05** Security Architecture Specification
 **06** Engineering Build Blueprint

# **01 · PURPOSE OF THIS DOCUMENT**

This document defines the **service-level execution architecture** of ZoikoSuite.

It specifies:

- the platform service landscape

- service responsibilities and bounded contexts

- authoritative data ownership

- canonical APIs and interface expectations

- event production and event consumption responsibilities

- governance dependencies

- evidence obligations

- scaling and deployment characteristics

- resilience, idempotency, and failure-handling rules

- commercial extensibility patterns required for enterprise growth

If Document 01 defines the doctrine, and Document 02 defines the topology, this document defines the **service contract model** the platform must be built against.

This is not conceptual guidance.
 It is the **build-grade microservices blueprint** for ZoikoSuite.

# **02 · EXECUTIVE SUMMARY — THE SERVICE MODEL AS THE REVENUE ENGINE**

ZoikoSuite services are not treated as code containers. They are treated as **value-producing platform assets**.

The service model is designed to achieve five strategic outcomes simultaneously:

- **Architectural agility** — new jurisdictions can be introduced without re-platforming core services

- **Revenue integrity** — financial leakage, duplicate execution, and workflow blind spots are structurally minimized

- **Enterprise elasticity** — tenant, entity, and jurisdiction complexity can scale without architectural drift

- **Audit defensibility** — every governed action produces evidential trace

- **Commercial extensibility** — third-party ecosystems can connect without compromising source truth or governance

The architecture therefore treats service design as a commercial instrument, not merely a technical decomposition.

# **03 · MICROSERVICES DESIGN DOCTRINE**

ZoikoSuite does not use microservices for fashion, abstraction theater, or unnecessary complexity.

A service exists only where it creates one or more of the following:

- bounded ownership

- domain isolation

- independent scalability

- controlled blast radius

- governance enforcement

- event-driven decoupling

- deployment flexibility

- revenue-enabling extensibility

## **3.1 Bounded Context Before Technical Separation**

A service exists because it owns a coherent domain truth, not because a function sounds architecturally important.

## **3.2 Governance Is Centralized, Not Reimplemented**

Business domains do not self-authorize material actions. Governance, authorization, obligations, and evidence policies are enforced by shared platform services.

## **3.3 Source Truth Is Singular**

Each material object has one authoritative owning service. All downstream representations are derived.

## **3.4 Events Are Preferred for Business Propagation**

Services publish facts and subscribe to facts. They do not rely on brittle synchronous chaining to maintain platform truth.

## **3.5 APIs Are Contractual**

Every service exposes explicit, versioned interfaces. Hidden coupling is prohibited.

## **3.6 Not Everything Should Be a Microservice**

Some capabilities belong as platform services, internal libraries, or tightly coupled bounded service families. Artificial fragmentation is prohibited.

## **3.7 Idempotency Is a Platform Standard**

Every state-changing API and every event consumer must be idempotent.

This is mandatory for:

- payment initiation

- payroll execution

- journal posting

- filing submission

- contract execution

- approval action handling

Duplicate execution risk is architecturally unacceptable.

## **3.8 Observability Is a Readiness Criterion**

No service is production-ready unless it exposes:

- structured logs

- OpenTelemetry-compatible traces

- health probes

- service-level metrics

- correlation IDs

- alertable failure states

## **3.9 Governance Latency Must Remain Operationally Viable**

Governance enforcement must not become a bottleneck. For latency-sensitive Tier 0 services, policy evaluation should support high-speed execution patterns, including sidecar or local decision-cache strategies where safe and auditable.

## **3.10 Failure Must Be Controlled, Not Improvised**

Each service must define whether it fails:

- closed

- degraded

- asynchronously retried

- compensating via saga

- non-blocking to source execution

Undefined failure behavior is prohibited.

# **04 · SERVICE LANDSCAPE OVERVIEW**

ZoikoSuite services are organized into **six service classes**.

| **Service Class** | **Purpose** | **Strategic Value** |
| --- | --- | --- |
| Governance Platform Services | Shared non-bypassable control services | Core moat |
| Core Domain Services | Finance, payroll, HR, legal, tax, compliance, commercial execution | Core product value |
| Evidence & Audit Services | Audit records, document lineage, workflow history, evidence packaging | Audit-readiness monetization |
| Platform Foundation Services | Identity, tenant/entity context, secrets, configuration, notifications, search | Platform survivability |
| Intelligence & Reporting Services | Risk scoring, anomaly detection, forecasting, reporting | Decision advantage |
| Integration & Extensibility Services | Safe external connectivity to banks, ERPs, HRIS, filing interfaces, e-signature, ecosystems | Onboarding speed, retention, growth |

# **05 · SERVICE CATALOGUE**

## **5.1 Governance Platform Services**

- Policy Service

- Jurisdiction Rules Service

- Authorization Service

- Workflow & Approvals Service

- Obligations Service

- Evidence Requirements Service

- Governance Decision Log Service

## **5.2 Identity, Scope ****&**** Foundation Services**

- Identity Context Service

- Tenant & Entity Registry Service

- Delegated Authority Service

- Access Control Service

- Secret Vault Integration Service

- Configuration & Feature Flag Service

- Notification Service

- Search Index Service

## **5.3 Finance Services**

- General Ledger Service

- Accounts Receivable Service

- Accounts Payable Service

- Treasury & Cash Position Service

- Bank Reconciliation Service

- Intercompany Accounting Service

- Consolidation Service

- Financial Close Service

## **5.4 Payroll ****&**** Workforce Services**

- Payroll Run Service

- Compensation Service

- Benefits Service

- Payroll Tax Service

- Payroll Exceptions Service

- Employee Master Service

- Employment Contracts Service

- Leave & Absence Service

- Org Structure Service

- Performance & Review Service

- Offboarding & Termination Service

- Workforce Compliance Service

## **5.5 Legal, Corporate ****&**** Commercial Services**

- Contract Lifecycle Service

- Clause & Template Service

- Obligation Tracking Service

- Board Resolutions Service

- Corporate Actions Service

- Counterparty Management Service

- Procurement Workflow Service

- Purchase Request Service

- Purchase Order Service

- Vendor Due Diligence Service

- Invoice Approval Service

- Spend Controls Service

## **5.6 Tax ****&**** Compliance Services**

- Tax Rules Service

- Tax Determination Service

- VAT / GST Service

- Corporate Tax Estimation Service

- Withholding Tax Service

- Filing Preparation Service

- Compliance Status Service

- Filing Tracker Service

- Exception & Escalation Service

## **5.7 Evidence, Audit ****&**** Utility Services**

- Audit Event Store Service

- Document Vault Service

- Workflow History Service

- Evidence Manifest Service

## **5.8 Intelligence ****&**** Reporting Services**

- Anomaly Detection Service

- Forecasting Service

- Compliance Risk Scoring Service

- Reconciliation Intelligence Service

- Decision Support Service

- Reporting Orchestration Service

## **5.9 Integration ****&**** Extensibility Services**

- Connectivity & API Bridge Service

- Banking Connector Service

- HRIS Connector Service

- Tax Authority Interface Service

- E-Signature Integration Service

- External Data Feed Service

# **06 · PLATFORM-CRITICAL SERVICES (TIER 0)**

The following services are **Tier 0** and must exist before broad functional expansion:

- Identity Context Service

- Tenant & Entity Registry Service

- Secret Vault Integration Service

- Policy Service

- Jurisdiction Rules Service

- Authorization Service

- Workflow & Approvals Service

- Obligations Service

- Governance Decision Log Service

- Audit Event Store Service

- Configuration & Feature Flag Service

Without these, ZoikoSuite may run code, but it will not operate as a governed platform.

# **07 · SERVICE SPECIFICATION TEMPLATE**

Every service specification in ZoikoSuite must include:

- service name

- service class

- business purpose

- owned objects

- authoritative data boundary

- inbound APIs

- outbound APIs

- published events

- consumed events

- governance dependencies

- evidence obligations

- idempotency requirements

- scaling characteristics

- resilience and failure mode expectations

- deployment criticality tier

The sections below apply this structure to the most important services first.

# **08 · GOVERNANCE PLATFORM SERVICE SPECIFICATIONS**

## **8.1 Policy Service**

**Service Class**
 Governance Platform Service

**Purpose**
 Maintains and evaluates business, financial, legal, and internal control policies applicable to material actions.

**Owns**

- policy definitions

- policy versions

- effective dates

- policy scopes

- approval thresholds

- signatory matrices

- SoD rule sets

- spend control rules

**Authoritative Boundary**
 Sole source of truth for platform policy definitions.

**Inbound APIs**

- get applicable policy set

- evaluate policy against action context

- retrieve policy version history

- validate threshold applicability

*Physical routes (recorded 14 Oct 2026 from the implemented, audited surface; the GOV-05 operation each one realises in brackets — GOV-05's `/internal/v1/gov05/...` paths are its "illustrative contract surface"; route and permission table in `services/policy-svc/progress.md`):*

- `GET /v1/policies?policy_type=` — get applicable policy set (as of a business time and a knowledge time)
- `GET /v1/policies/resolve?policy_type=` — validate threshold applicability (ResolveEffectivePolicy: RESOLVED / NOT_APPLICABLE / CONFLICTED)
- `GET /v1/policies/explain?policy_type=` — ExplainPolicyResolution (every candidate version and why it does or does not govern)
- `POST /v1/policies/evaluate` — evaluate policy against action context (returns `evidence_id`; a repeated `decision_id` returns the original result)
- `POST /v1/policies`, `GET /v1/policies/{policy_id}` — policy families (tenant-owned by default; `scope: GLOBAL` for platform families)
- `POST /v1/policies/{policy_id}/versions`, `GET /v1/policies/{policy_id}/versions` — CreatePolicyDraft; retrieve policy version history
- `POST /v1/policies/{policy_id}/versions/{version_id}/submit-review | approve | activate | schedule | suspend | review-suspension | retire` — SubmitPolicyReview, ApprovePolicy, ActivatePolicy, ScheduleActivation, EmergencySuspendPolicy (and its independent review), retirement; SupersedePolicy is the activation of a successor. Each needs the version's row_version as `If-Match` or `expected_version` (they must agree when both are sent; a wildcard is refused; neither is 428; a stale one is 412)
- `POST /v1/policies/{policy_id}/retire` — retire a policy family (refused while a version is ACTIVE or SCHEDULED; final)
- REF-07 accounting policy (recorded 16 Nov 2026): `POST`/`GET /v1/accounting-policies`, `GET /v1/accounting-policies/resolve | explain`, `GET /v1/accounting-policies/versions/{id}` and `…/{id}/impact`, `POST /v1/accounting-policies/versions/{id}/submit-review | approve | activate | supersede | emergency-suspend | review-suspension` (emergency suspension only under a live break-glass session)
- Registers and KPIs (API-4 paged): `GET /v1/policies/summary`, `GET /v1/policy-families`, `GET /v1/policy-versions`, `GET /v1/policy-evaluations`, `GET /v1/control-test-definitions`, `GET /v1/attestations`; `POST /v1/policy-evaluations/{evidence_id}/redeliver` re-queues evidence the ledger refused
- V-001 PDC-05 (recorded 16 Nov 2026): test cases `POST`/`GET /v1/policies/{policy_id}/test-cases` and `…/{test_case_id}/retire`; runs `POST`/`GET /v1/policy-versions/{version_id}/test-runs`, `GET /v1/policy-test-runs/{id}`; `GET /v1/policy-versions/{version_id}/certification`; waivers `POST`/`GET /v1/policy-versions/{version_id}/waivers`, `POST /v1/policy-waivers/{id}/approve | revoke`; `POST /v1/simulations`, `GET /v1/simulations/{id}` and `…/differences`; `POST /v1/policy-versions/{version_id}/rollback-draft`. Activation and scheduling of an evaluable version require certification (409 `CERTIFICATION_REQUIRED`)
- `GET /v1/policy-versions/{version_id}`, `GET /v1/policy-versions/compare?base=&target=`, `GET /v1/policy-versions/{version_id}/transitions` — GetPolicyVersion, ComparePolicyVersions, lifecycle evidence
- `GET /v1/policy-evaluations/{evidence_id}` — evaluation evidence
- Control tests and attestations (doc7 §E3 / §E6, traceability GOV-02): `POST /v1/control-test-definitions`, `GET /v1/control-test-definitions/{id}`, `POST`/`GET /v1/control-test-definitions/{id}/executions`, `GET /v1/controls/{control_ref}/effectiveness`, `POST /v1/attestations`, `GET /v1/attestations/{id}`, `POST /v1/attestations/{id}/revoke`

Errors carry the GCP §16 stable class in `code`. A conflict between two equally specific policies is `POLICY_CONFLICTED`, V-001 §5's applicability state CONFLICTED, for which §16 has no class.

**Published Events**

- policy.created

- policy.updated

- policy.version.activated

- policy.rule.retired

*Also published (recorded 14 Oct 2026 for the GOV-05 lifecycle, in the same naming pending group decision C3):* `policy.version.submitted`, `policy.version.approved`, `policy.version.scheduled`, `policy.version.suspended`, `policy.version.suspension_reviewed`, `policy.applicability.conflicted`. `policy.rule.retired` covers both supersession and retirement (its payload names which).

*Also published (recorded 16 Nov 2026; the full contract is `services/policy-svc/asyncapi.yaml`):* `policy.retired` (family), `policy.evidence.redelivery_requested`; REF-07 `accounting.policy.approved | activated | superseded | suspended`; doc7 `policy.control_test.defined | executed`, `policy.attestation.signed | revoked`; V-001 PDC-05 `policy.test_case.added | retired`, `policy.test_run.completed`, `policy.version.certified`, `policy.waiver.requested | approved | revoked`, `policy.simulation.completed`.

**Consumed Events**

- entity.created

- role.updated

- authority.delegated

**Evidence Obligations**

- preserve every policy version

- preserve effective-dated activation

- preserve evaluation basis for governed decisions

**Idempotency Requirement**
 Evaluation endpoints must be safely repeatable.

**Scaling Characteristics**

- read-heavy

- cache-accelerated

- low write frequency

- high execution criticality

**Critical Constraint**
 Policy decisions may be cached for performance, but authoritative rule source remains centralized and auditable.

## **8.2 Jurisdiction Rules Service**

**Purpose**
 Maintains jurisdiction-specific payroll, tax, employment, filing, and retention rules used at runtime.

**Owns**

- jurisdiction profiles

- rule libraries

- effective-dated rule sets

- entity-jurisdiction applicability mappings

- compliance calendar logic

- external rule references

- legal drift indicators

**Inbound APIs**

- resolve jurisdiction set

- fetch runtime rule pack

- get effective rule by date

- validate action against jurisdiction requirements

**Published Events**

- jurisdiction.rule.updated

- jurisdiction.rule.activated

- jurisdiction.calendar.changed

- legal.drift.detected

- jurisdiction.created

- jurisdiction.deactivated

**Consumed Events**

- entity.created

- entity.jurisdiction.changed

- external regulatory feed changes

**Evidence Obligations**

- record rule basis used in every governed action

- preserve historical rule state for replay and audit

**Critical Enhancement**
 Supports **Legal Drift Detection** — identifies when external regulatory updates create divergence between stored platform rules and applicable legal reality.

**Critical Constraint**
 Historical actions must always be explainable against the rule set active at time of execution.

- Due-instant rule for daylight-saving changes (recorded 23 Nov 2026, JR-DST-1): `CalculateDueDate` resolves the authority-local cutoff or end of day through `domain.ResolveLocalInstant` (`services/jurisdiction-rules-svc/internal/domain/obligations.go`). A local time that does not exist (clocks go forward) resolves to the first instant after the gap; a local time that occurs twice (clocks go back) resolves to the earlier occurrence. The calculation's explanation names the rule applied (`NONEXISTENT_FIRST_INSTANT_AFTER_GAP` or `AMBIGUOUS_EARLIER_OCCURRENCE`), satisfying R-001 §7.3 and R-INV-18.

## **8.3 Authorization Service**

**Purpose**
 Determines whether a principal may execute a specific action in a given tenant, entity, jurisdiction, and workflow state.

**Owns**

- runtime authorization decisions

- ABAC decision logic

- RBAC mappings

- SoD evaluation results

- action permission rules

**Inbound APIs**

- evaluate action authorization

- validate entity scope

- validate SoD conflicts

- evaluate delegated access

- retrieve authorization rationale

**Published Events**

- authorization.granted

- authorization.denied

- sod.violation.detected

**Consumed Events**

- role.assigned

- authority.delegated

- employment.changed

- entity.scope.updated

**Evidence Obligations**

- every decision logged with actor, action, basis, and outcome

- denials must be evidentially retrievable

**Idempotency Requirement**
 Repeat evaluation must not create conflicting side effects.

**Scaling Characteristics**

- extremely high call volume

- latency-sensitive

- horizontally scalable

- Tier 0 criticality

**Critical Constraint**
 No material action executes without an authorization decision artifact.

*Ledger relay (16 Dec 2026): identical refusals inside one `AUTHZ_LEDGER_DENY_COLLAPSE_WINDOW` bucket (default `5m`) are relayed to the governance ledger as one record with an attempt count; every check stays in `access_decision_log`. See §8.7 "Refusal noise".*

## **8.4 Workflow ****&**** Approvals Service**

**Purpose**
 Orchestrates approval chains for actions requiring one or more approval stages before execution.

**Owns**

- workflow definitions

- approval states

- escalation logic

- delegation paths

- approval deadlines

**Inbound APIs**

- create approval workflow

- resolve next approver

- submit approval action

- escalate pending workflow

- cancel workflow

**Published Events**

- workflow.started

- approval.granted

- approval.rejected

- workflow.escalated

- workflow.completed

- workflow.expired *(added 21 Oct 2026: an open instance passed its deadline)*

- workflow.reopened *(added 21 Oct 2026: changes requested; a new review cycle starts)*

- workflow.approval.invalidated *(the bound subject changed after approval, ZS-STATE-001 §6.1)*

*A cancellation stays workflow.completed with status CANCELLED (decision C3, 21 Oct 2026).*

**Consumed Events**

- authorization.denied

- policy.updated

- authority.delegated

*Behaviour (21 Oct 2026): each flags the PENDING instances whose current approver it concerns (all of the tenant's for a policy change, also policy.version.activated / suspended and authority.revoked / expired / suspended); a timer pass re-authorizes their approvers and escalates an instance whose approver may no longer approve. Physical surface: `services/workflow-svc/openapi.yaml`.*

**Evidence Obligations**

- preserve every workflow transition

- preserve approver identity and outcome

- preserve rationale where required

**Idempotency Requirement**
 Duplicate approval submission must not create double-state transition.

**Critical Constraint**
 Approval workflows extend authorization. They do not replace it.

*My Work → Tasks & Approvals (added 30 Nov 2026, ZS-MW-TA-001): `GET /v1/workflows/mine?view=decide|requested|decided` lists one caller's own workflows with no `WORKFLOW_READ` grant, because the rows are chosen by the caller's part in them: decide = open workflows whose current stage waits on the caller (the escalation owner when one is named, otherwise the stage's named approver or a quorum member who has not voted; role-routed stages are not listed), requested = workflows the caller started, decided = workflows the caller made a decision on and did not start. Each row carries its stages (quorum pools filled in), `last_transition` and, in the decided view, `my_last_action`; the response has `as_of`. The participant read rule now also admits the escalation owner and anyone who already acted on the instance (`HasActedOn`), so a past decider opens what they decided. `POST /v1/workflows/{id}/request-changes` accepts a PENDING instance as well as REJECTED and ESCALATED: the decider the current stage waits on sends it back after the same `WORKFLOW_APPROVE` check an approval asks (anyone else needs `WORKFLOW_ADMINISTER`), the rationale is required, the initiator of an open instance is refused, and the route restarts at stage 1 in a new review cycle (logged PENDING → PENDING with no stage). Migration 000033 adds the four lookup indexes. The console page is read-only: its drawer's Review & decide opens `/admin/workflows/{id}`, where the decision is taken. Spec §7 mapping: `/my-work/summary` is derived in the console; `/my-work/decisions`, `/requested`, `/decision-history` are the three views; `/my-work/decisions/{id}` is `GET /v1/workflows/{id}` plus `/evidence`; `:decide` is the existing `/actions`, `/quorum-votes` and `/request-changes`; `/my-work/deeplink` is `/admin/workflows/{id}`. Physical surface: `services/workflow-svc/internal/handler/my_work.go`, `internal/store/my_work_store.go`, `openapi.yaml`.*

## **8.5 Obligations Service**

**Purpose**
 Maintains active statutory, regulatory, contractual, and internal policy obligations linked to operational actions.

**Owns**

- obligation definitions

- obligation state

- due dates

- obligation-to-entity mappings

- obligation-to-workflow mappings

- source-origin references

**Published Events**

- obligation.created

- obligation.updated

- obligation.overdue

- obligation.closed

- obligation.definition.changed *(added 21 Oct 2026: definition created, versioned or retired)*

- obligation.entity_mapping.changed *(added 21 Oct 2026: a definition bound to, or released from, a legal entity)*

*Physical surface (21 Oct 2026): `services/obligations-svc/openapi.yaml`. obligation.updated also covers attribute edits, workflow link changes and filing-status changes, naming them in `changed_fields`.*

*Deadline clocks (recorded 23 Nov 2026; R-001 WFC-05): obligations-svc owns `obligation_clocks` (classes HARD_LEGAL, REGULATORY, CONTRACTUAL, INTERNAL_SLA, ADVISORY; states PLANNED, ACTIVE, DUE_SOON, DUE, OVERDUE, FULFILLED, WAIVED, NOT_APPLICABLE, SUPERSEDED), `obligation_clock_milestones`, `obligation_clock_transitions` (append-only), `escalation_policies` (versioned) and `escalation_events` (append-only), migration 000016. A due instant is only ever jurisdiction-rules-svc's `POST /v1/obligation-calculations:calculate` answer, stored with its provenance; it never changes in place (recalculation supersedes). The state is computed at read time. Routes: `POST /v1/obligations/evaluate`, `POST /v1/obligations/{id}/satisfy`, `GET /v1/obligations/summary`, `…/clocks[/{cid}[/activate|satisfy|waive|not-applicable|recalculate|transitions|milestones|escalations|available-actions]]`, `/v1/escalation-policies…`. Also published: `obligation.clock.started`, `.activated`, `.due_soon`, `.due`, `.overdue`, `.fulfilled`, `.waived`, `.not_applicable`, `.superseded` and `obligation.escalated` (`services/obligations-svc/asyncapi.yaml`). Consumed: `business-calendar.updated`, `jurisdiction.calendar.changed`. Decision D-OB-1 (user, 23 Nov 2026): ComplianceStatus, ExceptionCase and EscalationRecord are not owned here (§13.7, §13.9, §18); migration 000015 removed them.*

*Console attributes and control links (recorded 30 Nov 2026, migration 000018): obligations carry optional `title`, `description` and `owner_principal_id` (the accountable person; `responsible_function` stays the owning function), edited by `PATCH /v1/obligations/{id}` under If-Match and announced as `obligation.updated` naming them in `changed_fields`; the list takes `owner_principal_id`. obligations-svc owns `obligation_control_links` (which policy-svc control, by `control_ref`, evidences an obligation): `GET/POST /v1/obligations/{id}/controls`, `POST …/controls/{link_id}/end`. The control stays policy-svc's object; the link is confirmed there first by a synchronous policy read with the caller's envelope (unknown 404, outage 503: fail closed), is ended once with a reason and never deleted, and each change is `obligation.updated` with `changed_fields: ["control_links"]` (no new event names). Also `GET /v1/obligation-clocks?legal_entity_id=` (an entity's clocks, each resolved at now) and `obligations_by_entity` in `GET /v1/obligations/summary`. Console: `/admin/obligations` and `/admin/obligations/{id}`.*

**Critical Enhancement**
 Supports **Atomic Linking** — every obligation must be able to point to the originating source, including specific contract clause, filing rule, policy mandate, or jurisdictional rule reference.

**Critical Constraint**
 Every obligation must be entity-bound and jurisdiction-bound.

## **8.6 Evidence Requirements Service**

**Purpose**
 Determines what supporting evidence must exist before an action may be completed.

**Owns**

- evidence preconditions

- document requirements

- signature requirements

- supporting artifact rules

- evidence sufficiency logic

**Published Events**

- evidence.requirement.missing

- evidence.requirement.satisfied

*Physical surface (21 Oct 2026): `services/evidence-requirements-svc/openapi.yaml` — `POST /v1/evidence/evaluate` (outcomes SATISFIED / MISSING / NO_REQUIREMENTS_DEFINED; the last is never reported as satisfied and the caller decides), the requirement catalogue under `/v1/evidence-requirements` and `/v1/admin/evidence-requirements`, and the provided-by-client workflow under `/v1/pbc`.*

**Critical Constraint**
 No finalization path may skip required evidence states.

## **8.7 Governance Decision Log Service**

**Purpose**
 Captures every governance evaluation as immutable evidence.

**Owns**

- decision records

- evaluation context

- outcome records

- rule references

- correlation IDs

**Inbound APIs** *(recorded 12 Oct 2026 from the implemented, audited surface; full contract in `services/governance-decision-log-svc/openapi.yaml`)*

- `POST /v1/decisions` — append a decision (idempotent on `Idempotency-Key` and on `decision_id` within the tenant)
- `GET /v1/decisions` — query by actor, entity, action, rule basis and time range *(15 Dec 2026: `rule_basis` matches any part of the basis, case-insensitive, with `%` and `_` literal; `actor`, `entity` and `action` stay exact. The console turns a person's name into their principal ID and a worded action into its code before it asks)*
- `GET /v1/decisions/{decision_id}` — read one decision (contract activation verifies its grant decision through this)
- `POST /v1/decisions/{decision_id}/replay` — re-evaluate a decision against the exact policy version it used and record a replay manifest (GCP §2 invariant #11)
- `GET /v1/decisions/{decision_id}/replay-manifests` — replay history of one decision

**Published Events**

- governance.decision.recorded
- governance.decision.replayed *(12 Oct 2026: a replay writes a permanent manifest)*

**Critical Constraint**
 Every governance decision must be queryable by audit, actor, entity, action, rule basis, and time range.

*Writers (recorded 25 Nov 2026, DL-0): policy-svc, workflow-svc, authorization-svc (`DENY` / `REQUIRE_APPROVAL` only), jurisdiction-rules-svc, obligations-svc and evidence-requirements-svc append through the :8450 mTLS listener as their service principals (`svc-<name>`, `GOVERNANCE_DECISION_RECORD` by authorization-svc migrations 000043 and 000046), each from a transactional outbox; the person who caused the decision is in `evaluation_context.on_behalf_of`. Only service identities hold `GOVERNANCE_DECISION_RECORD` (D-DL-2); people read, verify and export. Outcome words and domain keywords of the new writers: migration 000020. Catalogue: `services/governance-decision-log-svc/CONTEXT.md` "Writers".*

*Probe checks (15 Dec 2026, walkthrough F1): a ledger read is authorized on the decision's entity first, then on the platform scope. The entity check is now sent to `POST /v1/authorize` with `"probe": true`; authorization-svc records it in `access_decision_log` like any decision but does not relay its `DENY` to this ledger, because on its own it refuses nothing. The platform check, the last alternative, is sent plainly, so a refused read still reaches the ledger once. Before this, every read by a tenant-wide reader wrote a false `DENY`, and every console reload wrote more. authorization-svc honours the flag only from a client certificate the mTLS listener verified and that is listed in `AUTHZ_PROBE_WORKLOADS` (default `governance-decision-log-svc`); from anyone else the flag is ignored and the denial is relayed. Physical surface: `authorizeRequest.Probe` and `RecordAccessDecisionParams.SkipLedgerRelay` (authorization-svc), `authz.Client.ProbeAllowed` and `authorizeReadOf` (governance-decision-log-svc).*

*Refusal noise (16 Dec 2026, walkthrough step 11): one person without access left ~59 ledger records in 15 minutes, one per refused internal call. Three changes keep denials as evidence (05 §6.4) without the noise. (1) authorization-svc relays identical `DENY`s — same tenant, principal, action and legal entity — inside one `AUTHZ_LEDGER_DENY_COLLAPSE_WINDOW` bucket (default `5m`, `0` = off) as ONE ledger record: the first refusal's record, held in `decision_log_outbox` until the bucket ends (+30 s), with `evaluation_context.attempts`, `last_attempt_at`, `last_access_decision_id`, `collapse_window` and the title `Access denied: X (N attempts)`; every individual check stays in `access_decision_log`. `REQUIRE_APPROVAL` and probes are untouched; a refusal reaches the ledger up to one window late. Physical surface: migration 000051 (`decision_log_outbox.collapse_key` + `uq_decision_log_outbox_collapse_key`), `store.PgStore.SetDenyCollapseWindow`, `enqueueCollapsed`. (2) `GET /v1/access?legal_entity_id=` answers what the caller may do here (`read`, `replay`, `seal`), every check a probe, so asking records no refusal; each answer follows its route's rule (read: entity then platform; replay: the decision's own entity only; seal: platform). (3) The console reads the summary first for a reader it has not seen allowed in 5 minutes and, refused, shows one "no access" card with no further reads. The menu keeps the Governance Log link for everyone (user decision, 16 Dec 2026: a person without access sees the page and is told so); `/v1/access` is available for showing or hiding individual actions.*

# **09 · IDENTITY, SCOPE ****&**** FOUNDATION SERVICES**

## **9.1 Identity Context Service**

**Purpose**
 Resolves authenticated principal, session trust state, tenant context, entity scope, and delegated authority for every request.

**Published Events**

- identity.context.resolved

- session.risk.changed

**Critical Constraint**
 No downstream service may infer identity context independently.

## **9.2 Tenant ****&**** Entity Registry Service**

**Purpose**
 Maintains authoritative structure of tenants, legal entities, hierarchies, reporting relationships, jurisdiction associations, fiscal defaults, and currency defaults.

**Published Events**

- tenant.created

- entity.created

- entity.updated

- entity.hierarchy.changed

- entity.jurisdiction.changed

**Critical Constraint**
 Every material domain record must resolve back to an authoritative entity reference from this service.

*Read authorization (added 9 Dec 2026, phase 1): the tenant-administration reads — `GET /v1/tenants/{id}`, `/defaults`, `/host-bindings`, `/lifecycle-history`, `/workspaces`, `/residency-region`, `/v1/workspaces/{id}` and `/v1/registry/summary` — need `TENANT_READ` (resource `tenant`, action `read`; catalogued by access-control-svc 000073). `Service.AuthorizeTenantRead` is called by the read handlers, not inside `GetTenant`, because write paths read the tenant too. Who is reading is decided by `idenv.ClassifyReader` from the gate's `X-Identity-Basis`: `verified_envelope` = a person (checked), `mtls_peer` = a service (admitted; the peer allow-list governs which services connect), `asserted`/none = by header (principal checked, bare workload admitted). Phase 2 (same day, RG-2): `ENTITY_READ` (resource `entity`) guards the entity list, `GET /v1/entities/{id}` and its `/status`, `/versions`, `/as-of`, `/merge-records`, `/hierarchies`, `/jurisdictions`, `/establishments`, `/addresses`, `/tax-identity-bundles`, `/v1/tax-identity-bundles/{id}`, `/v1/establishments/{id}` and `/v1/entities/by-registry-number`; `MASTER_DATA_READ` (resource `master-data`) guards the FX, unit, quantity-dimension, reference-set, dimension, book, party, identifier, resolution-case, address, registration, master-import, operation and residency policy/region reads. Both are route middleware (`Handler.entityReadGate`, `masterDataReadGate`) calling `Service.AuthorizeEntityRead` / `AuthorizeMasterDataRead`; ownership reads keep `ENTITY_OWNERSHIP_VIEW`, contact points `PARTY_CONTACT_READ`, `/v1/resolve-tenant` stays open. Catalogued by access-control-svc 000075 with the companion templates `ENTITY_DIRECTORY_READER` and `MASTER_DATA_READER` (granted beside a working role: the entity list is most console pages' entity picker, and services that forward the caller's envelope read entities as that caller) and `VIEWER_AUDITOR_READ_ONLY` v6. Services read as `mtls_peer`; the vendored envelope resolver sends `X-Workload-Id` when built `WithWorkload` (gateway-auth-svc does, RG-3).*

## **9.3 Delegated Authority Service**

**Purpose**
 Maintains time-bound, scope-bound, approval-bound delegated authority chains.

**Published Events**

- authority.delegated

- authority.revoked

- authority.expired

**Critical Constraint**
 Delegated authority must never exceed the delegator’s own authority.

*Evidence reads (added 29 Dec 2026): delegated-authority-svc serves, at `/v1/delegations` and the ZS-IAM-001 alias `/v1/iam/delegations`, `GET /{id}/history` (every transition of one grant from the append-only `delegation_history`, read like the grant: a party or `DELEGATION_VIEW`, else 404), `GET /history` (the register's event log, keyset cursor), `GET /refusals` (refused attempts from `refused_escalations`, the denial evidence Doc 04 §6.3 asks for) and `GET /summary` (counts by status, in force, expiring, awaiting approval, on-behalf, capped, per action, refusals over 30 days). Scope as the register: `legal_entity_id` + `DELEGATION_VIEW`, else the caller's own; naming another principal without an entity is 403. Live proof `deployments/scripts/e2e-delegated-authority-deps.py` (projection into authorization-svc and session ending in identity-context-svc included).*

*Approval-bound (added 30 Dec 2026): the action types the deployment names in `APPROVAL_BOUND_ACTIONS` (compose: `CONTRACT_ACTIVATE`, `CONTRACT_TERMINATE`, `PAYMENT_RELEASE`, `TREASURY_TRANSFER_AUTHORIZE`, `TREASURY_TRANSFER_EXECUTE`, `BANK_ACCOUNT_CLOSE`) are delegated PROPOSED; `POST /{id}/request-approval` opens a single-stage `DELEGATION_APPROVAL` approval in workflow-svc (subject `delegation_grant`), and activation requires it APPROVED and decided by a person who is not the grant's maker, delegator or delegate and who holds the action in their own right (`WORKFLOW_APPROVAL`, migration 000014; workflow-svc down fails closed). `GET /approval-policy` names the list. On-behalf delegation needs `DELEGATION_ADMINISTER` and a second approver. Compose runs `IDENTITY_VERIFY=require` for this service: no service calls it over HTTP (authorization-svc and identity-context-svc consume its events), so a bare-header call is 401.*

## **9.4 Access Control Service**

**Purpose**
 Maintains role catalogues, permission bundles, and policy-linked access groupings.

**Published Events**

- role.created

- role.updated

- permission.bundle.updated

*Read authorization (added 9 Dec 2026): every read route is gated by `Handler.readGate`, with the same person/service rule as the registry (`idenv.ClassifyReader`). `iam.role.read`: role definitions, permission bundles, the permission catalogue, role templates, groups, federation role eligibility. `iam.assignment.read`: assignment requests, group assignments, subject links. `iam.access_review.read`: review campaigns (catalogued by 000072, which also publishes `IAM_ACCESS_ADMINISTRATOR` v3 and `SECURITY_ACCESS_APPROVER` v2 carrying them). `GET /v1/iam/access-reviews` stays the caller's own items. Since RG-4 (same day) the service runs a second, mTLS listener on :8449 (`MTLS_ENABLED`, `MTLS_ALLOWED_CLIENTS=identity-context-svc`; the gate's peers are that list) and compose runs `IDENTITY_VERIFY=require`: identity-context-svc reads permission bundles during session resolution, and calls federation provisioning, over `ACCESS_CONTROL_MTLS_URL` as a verified peer; a bare header call is 401. `VIEWER_AUDITOR_READ_ONLY` v5 (000074, RG-5) carries the three IAM reads.*

## **9.5 Secret Vault Integration Service**

**Purpose**
 Provides secure brokering and controlled retrieval for sensitive credentials, bank tokens, signing keys, integration secrets, and encryption material references.

**Owns**

- vault integration policy

- secret access brokering

- secret lease metadata

- access audit references

**Published Events**

- secret.access.requested

- secret.access.granted

- secret.rotation.completed

**Critical Constraint**
 No service may store long-lived sensitive credentials in local configuration or source code.

## **9.6 Configuration ****&**** Feature Flag Service**

**Purpose**
 Owns runtime configuration, rollout controls, and environment-aware feature flags.

**Critical Constraint**
 Configuration may tune service behavior, but must never be used to bypass governance doctrine.

## **9.7 Notification Service**

**Purpose**
 Handles governed notifications for workflows, deadlines, escalations, approvals, and status changes.

**Published Events**

- notification.sent

- notification.failed

**Critical Constraint**
 Notification failure must not collapse source operational workflows.

*Workflow notices (added 26 Nov 2026): workflow-svc tells approvers a request waits on them and requesters how it was decided. Each transition writes its notices to workflow-svc's `outbox_events` (destination `notification`) in its own transaction; a relay sends them to `POST /v1/notifications` (IN_APP and EMAIL) as `svc-workflow` (`NOTIFICATION_SEND`, `IDENTITY_PRINCIPAL_READ`, authorization-svc 000048), keyed `workflow-notice:<outbox id>`. A notice that cannot be delivered waits and retries; the decision is never affected. Physical surface: `services/workflow-svc/internal/notify`, `internal/notifyclient`.*

## **9.8 Search Index Service**

**Purpose**
 Provides fast retrieval of documents, obligations, clauses, and evidence metadata.

**Critical Constraint**
 Search is derivative, never authoritative.

# **10 · FINANCE DOMAIN SERVICE SPECIFICATIONS**

## **10.1 General Ledger Service**

**Purpose**
 Authoritative owner of journalized financial postings and ledger state.

**Owns**

- journal headers

- journal lines

- posting state

- fiscal period linkage

- account references

- posting validation lifecycle

**Published Events**

- journal.created

- journal.validated

- journal.posted

- journal.reversed

**Consumed Events**

- payment.initiated

- invoice.approved

- payroll.run.completed

- intercompany.entry.posted

**Evidence Obligations**

- preserve actor

- preserve approval references

- preserve period state

- preserve validation lineage

**Critical Enhancement**
 Supports **Tri-Phase Commit States**:

- Pending

- Validated

- Finalized

This enables real-time control, intelligence checks, and evidential validation before immutable finalization.

**Critical Constraint**
 No finalized journal may be hard-edited. Corrections occur only through reversal or adjustment.

## **10.2 Accounts Receivable Service**

**Purpose**
 Owns customer invoicing, receivable state, collection status, and settlement linkage.

**Published Events**

- invoice.issued

- invoice.sent

- receivable.overdue

- payment.received

**Critical Constraint**
 Receivable state must reconcile to authoritative ledger truth.

## **10.3 Accounts Payable Service**

**Purpose**
 Owns vendor invoice intake, liability-side invoice lifecycle, and payment readiness state.

**Published Events**

- vendor.invoice.received

- vendor.invoice.validated

- vendor.invoice.approved

- payment.requested

**Critical Constraint**
 No payable may proceed to payment initiation without approval-state and evidence-state validation.

## **10.4 Treasury ****&**** Cash Position Service**

**Purpose**
 Provides governed liquidity visibility across entities and bank accounts.

**Published Events**

- cash.position.updated

- liquidity.threshold.breached

- effective.cash.position.updated

**Critical Enhancement**
 Supports **Intra-day Liquidity Forecasting** and computes **Effective Available Cash**, net of:

- pending AP commitments

- payroll obligations

- tax liabilities

- reserved approvals not yet settled

This is critical for high-growth operating resilience.

## **10.5 Bank Reconciliation Service**

**Purpose**
 Owns statement matching, reconciliation state, exception queues, and reconciliation evidence.

**Published Events**

- statement.ingested

- reconciliation.matched

- reconciliation.exception.raised

- reconciliation.completed

**Critical Constraint**
 Suggested matches may be intelligence-assisted, but final reconciliation state remains governed and evidential.

## **10.6 Intercompany Accounting Service**

**Purpose**
 Owns governed intercompany entries, matching logic, and balancing integrity.

**Published Events**

- intercompany.entry.created

- intercompany.entry.posted

- intercompany.mismatch.detected

**Critical Constraint**
 Intercompany activity must never be collapsed into single-entity truth.

## **10.7 Consolidation Service**

**Purpose**
 Produces multi-entity consolidated financial views based on source domain truth.

**Published Events**

- consolidation.run.started

- consolidation.completed

- consolidation.exception.detected

**Critical Constraint**
 Consolidated outputs are derived views, not replacements for source entity truth.

## **10.8 Financial Close Service**

**Purpose**
 Owns period close orchestration, readiness checks, lock state, and close evidence.

**Published Events**

- period.close.started

- period.close.blocked

- period.closed

**Critical Constraint**
 Period close must generate immutable close-state evidence.

# **11 · PAYROLL ****&**** WORKFORCE DOMAIN SERVICE SPECIFICATIONS**

## **11.1 Payroll Run Service**

**Purpose**
 Orchestrates end-to-end payroll execution for a given entity, cycle, and jurisdiction set.

**Published Events**

- payroll.run.initiated

- payroll.run.calculated

- payroll.run.completed

- payroll.run.blocked

**Critical Constraint**
 Payroll runs must be snapshot-based and immutable after finalization.

## **11.2 Compensation Service**

**Purpose**
 Owns salary, bonus, variable pay, and compensation package definitions.

**Published Events**

- compensation.updated

- bonus.approved

- compensation.effective.changed

## **11.3 Benefits Service**

**Purpose**
 Owns benefit enrollments, plan participation, and benefit-linked payroll impacts.

**Published Events**

- benefit.enrolled

- benefit.changed

- benefit.terminated

## **11.4 Payroll Tax Service**

**Purpose**
 Calculates payroll tax obligations using jurisdiction-aware rules.

**Published Events**

- payroll.tax.calculated

- payroll.tax.exception.detected

**Critical Enhancement**
 Implements **Multi-Tax-Engine Abstraction** so local providers, external tax engines, or government interfaces may be plugged in without rewriting payroll core logic.

**Critical Constraint**
 Every calculation must preserve rule basis and provider basis used at execution time.

## **11.5 Payroll Exceptions Service**

**Purpose**
 Captures anomalies, conflicts, insufficient evidence states, and release blockers.

**Published Events**

- payroll.exception.raised

- payroll.exception.resolved

## **11.6 Employee Master Service**

**Purpose**
 Authoritative owner of workforce identity and lifecycle state.

**Published Events**

- employee.created

- employee.hired

- employee.status.changed

- employee.terminated

**Critical Constraint**
 Owns employee core truth, but not all derived workforce artifacts.

## **11.7 Employment Contracts Service**

**Purpose**
 Owns employment contract issuance, amendment, and version lineage.

**Published Events**

- employment.contract.issued

- employment.contract.amended

- employment.contract.terminated

**Critical Constraint**
 No contract amendment may overwrite prior contract state.

## **11.8 Leave ****&**** Absence Service**

**Purpose**
 Owns leave requests, balances, approvals, and jurisdiction-sensitive leave logic.

**Published Events**

- leave.requested

- leave.approved

- leave.rejected

- leave.balance.updated

## **11.9 Org Structure Service**

**Purpose**
 Maintains departments, positions, reporting lines, and organizational placement.

**Published Events**

- position.created

- employee.assigned

- org.structure.changed

## **11.10 Performance ****&**** Review Service**

**Purpose**
 Owns review cycles, review records, and governed performance artifacts.

**Published Events**

- review.created

- review.completed

## **11.11 Offboarding ****&**** Termination Service**

**Purpose**
 Owns governed offboarding and termination workflows.

**Published Events**

- termination.initiated

- termination.approved

- employee.terminated

- offboarding.completed

**Critical Constraint**
 Termination workflows must validate jurisdictional employment law before execution.

## **11.12 Workforce Compliance Service**

**Purpose**
 Monitors employment-law-sensitive obligations and workforce compliance sufficiency.

**Published Events**

- workforce.compliance.gap.detected

- workforce.compliance.resolved

# **12 · LEGAL, CORPORATE ****&**** COMMERCIAL DOMAIN SERVICE SPECIFICATIONS**

## **12.1 Contract Lifecycle Service**

**Purpose**
 Owns contract drafting, negotiation, execution, renewal, and lifecycle status.

**Published Events**

- contract.drafted

- contract.submitted

- contract.executed

- contract.renewal.due

- contract.expired

**Critical Constraint**
 No contract becomes active without governed approval and signatory validation.

## **12.2 Clause ****&**** Template Service**

**Purpose**
 Owns standard clause libraries, approved templates, and clause-governance controls.

**Published Events**

- clause.template.updated

- template.approved

## **12.3 Obligation Tracking Service**

**Purpose**
 Extracts, stores, and manages contract-linked obligations as machine-trackable objects.

**Published Events**

- contract.obligation.created

- contract.obligation.overdue

**Critical Constraint**
 Must support atomic reference back to source contract clause and version.

## **12.4 Board Resolutions Service**

**Purpose**
 Owns board-resolution draft, approval, execution, and archival state.

**Published Events**

- resolution.drafted

- resolution.approved

- resolution.executed

## **12.5 Corporate Actions Service**

**Purpose**
 Owns governed corporate actions such as officer changes, filings, and board-authorized entity events.

**Published Events**

- corporate.action.initiated

- corporate.action.completed

- entity.filing.submitted

## **12.6 Counterparty Management Service**

**Purpose**
 Owns legal counterparties, validation state, and risk metadata.

**Published Events**

- counterparty.created

- counterparty.validated

- counterparty.risk.changed

## **12.7 Procurement Workflow Service**

**Purpose**
 Owns procurement orchestration and governed spend routing.

**Published Events**

- procurement.requested

- procurement.approval.started

- procurement.completed

## **12.8 Purchase Request Service**

**Purpose**
 Owns purchase-request objects and lifecycle before order issuance.

**Published Events**

- purchase.request.created

- purchase.request.approved

- purchase.request.rejected

## **12.9 Purchase Order Service**

**Purpose**
 Owns purchase-order issuance, amendment, and fulfillment-linked state.

**Published Events**

- purchase.order.issued

- purchase.order.amended

- purchase.order.closed

## **12.10 Vendor Due Diligence Service**

**Purpose**
 Owns vendor validation, onboarding checks, sanctions/risk state, and due-diligence evidence.

**Published Events**

- vendor.dd.started

- vendor.dd.completed

- vendor.dd.failed

## **12.11 Invoice Approval Service**

**Purpose**
 Owns governed invoice approval state prior to payable release.

**Published Events**

- invoice.approval.started

- invoice.approved

- invoice.rejected

## **12.12 Spend Controls Service**

**Purpose**
 Owns spend-control enforcement logic and consumption tracking against policy.

**Published Events**

- spend.threshold.breached

- spend.block.applied

# **13 · TAX ****&**** COMPLIANCE SERVICE SPECIFICATIONS**

## **13.1 Tax Rules Service**

**Purpose**
 Maintains structured tax-rule libraries and effective-dated tax logic references.

**Published Events**

- tax.rule.updated

- tax.rule.activated

## **13.2 Tax Determination Service**

**Purpose**
 Determines applicable tax treatment for governed financial or payroll actions.

**Published Events**

- tax.determined

- tax.determination.failed

## **13.3 VAT / GST Service**

**Purpose**
 Calculates and tracks indirect tax obligations for transactional flows.

**Published Events**

- vat.calculated

- gst.calculated

- indirect.tax.exception.detected

## **13.4 Corporate Tax Estimation Service**

**Purpose**
 Produces governed estimated tax positions for entity and group contexts.

**Published Events**

- corporate.tax.estimated

## **13.5 Withholding Tax Service**

**Purpose**
 Calculates and tracks withholding obligations tied to payment flows.

**Published Events**

- withholding.tax.calculated

## **13.6 Filing Preparation Service**

**Purpose**
 Owns pre-submission filing assembly and evidence completeness validation.

**Published Events**

- filing.prepared

- filing.blocked

- filing.ready.for.submission

## **13.7 Compliance Status Service**

**Purpose**
 Produces explainable status for obligations, controls, and compliance readiness.

**Published Events**

- compliance.status.changed

- compliance.gap.detected

## **13.8 Filing Tracker Service**

**Purpose**
 Tracks filing lifecycle from due-date planning through submission and confirmation.

**Published Events**

- filing.due

- filing.submitted

- filing.confirmed

- filing.overdue

## **13.9 Exception ****&**** Escalation Service**

**Purpose**
 Owns governed exception cases and escalation routing.

**Published Events**

- exception.created

- exception.escalated

- exception.closed

# **14 · EVIDENCE, AUDIT ****&**** UTILITY SERVICE SPECIFICATIONS**

## **14.1 Audit Event Store Service**

**Purpose**
 Stores append-only, audit-grade event records correlated to source actions.

**Critical Constraint**
 Records must be immutable and queryable by actor, entity, action, workflow, or time range.

## **14.2 Document Vault Service**

**Purpose**
 Stores critical documents with version lineage, access lineage, integrity controls, and retention policy.

## **14.3 Workflow History Service**

**Purpose**
 Stores complete workflow transition history for approvals, escalations, and action states.

## **14.4 Evidence Manifest Service**

**Purpose**
 Builds structured evidence sets for audit, regulator, legal-discovery, and compliance-review scenarios.

**Published Events**

- evidence.manifest.generated

**Commercial Note**
 This service is strategically monetizable as a premium “Instant Audit” capability.

# **15 · INTELLIGENCE ****&**** REPORTING SERVICE SPECIFICATIONS**

## **15.1 Anomaly Detection Service**

**Purpose**
 Detects unusual patterns across finance, payroll, compliance, and workflow data.

**Commercial Positioning**
 May be externally positioned as **Revenue Integrity** when used to identify missed billables, leakage, overpayments, or abnormal spend patterns.

**Critical Constraint**
 May flag and score. May not mutate operational truth.

## **15.2 Forecasting Service**

**Purpose**
 Produces forward-looking tax, payroll, liability, and operational forecasts.

## **15.3 Compliance Risk Scoring Service**

**Purpose**
 Scores obligations, filings, and control exposures by severity, proximity, and entity impact.

## **15.4 Reconciliation Intelligence Service**

**Purpose**
 Provides recommended matches, exception prioritization, and reconciliation assistance.

## **15.5 Decision Support Service**

**Purpose**
 Provides governed recommendations at approval and oversight points.

## **15.6 Reporting Orchestration Service**

**Purpose**
 Coordinates executive, board, operational, and regulatory reporting jobs from derived stores.

**Critical Constraint**
 Reporting services are read-derived only. They do not own source truth.

# **16 · INTEGRATION ****&**** EXTENSIBILITY SERVICES**

## **16.1 Connectivity ****&**** API Bridge Service**

**Purpose**
 Provides controlled ingestion and normalization of external platform data into governed internal flows.

**Strategic Value**
 Reduces onboarding friction, speeds up enterprise migration, and improves retention.

**Critical Constraint**
 Imported data must preserve provenance and must never bypass governance before operational use.

## **16.2 Banking Connector Service**

**Purpose**
 Handles payment rails, bank statement ingestion, and treasury connectivity.

## **16.3 HRIS Connector Service**

**Purpose**
 Supports coexistence with retained HRIS platforms during phased adoption or hybrid operating models.

## **16.4 Tax Authority Interface Service**

**Purpose**
 Supports filing submission, status confirmation, and external compliance channel integration.

## **16.5 E-Signature Integration Service**

**Purpose**
 Supports governed external execution of contracts, board resolutions, and legal artifacts.

## **16.6 External Data Feed Service**

**Purpose**
 Ingests external regulatory, market, and jurisdictional data sources.

**Critical Enhancement**
 Feeds legal drift detection and rule-change monitoring across jurisdictions.

# **17 · SERVICE-TO-SERVICE INTERACTION RULES**

## **17.1 No Domain Service Self-Authorizes**

Material actions must pass through governance services before execution.

## **17.2 No Cross-Service Source Truth Mutation**

A service may not write directly into another service’s authoritative store.

## **17.3 Events Are Preferred for Business State Propagation**

Inter-service coordination should prefer domain events over brittle synchronous chains.

## **17.4 Synchronous Calls Are Reserved for Narrow Control Paths**

Examples:

- identity-context resolution

- authorization decisions

- policy lookup

- workflow command execution

## **17.5 Every Material Service Must Be Entity-Aware**

No service may operate on material objects without tenant, entity, and jurisdiction context.

## **17.6 Every Material Service Must Be Evidential**

Any service changing important business state must emit events and support evidence generation.

## **17.7 Circuit Breaker Mandate**

All inter-service calls must use circuit breakers, timeouts, retries, and dead-letter routing where applicable.

A Tier 2 failure must not collapse a Tier 0 process.

## **17.8 Saga Discipline for Distributed Workflows**

Long-running multi-service flows must use governed saga patterns with compensating transactions where required.

Example: Hire-to-Pay or Procure-to-Pay flows spanning employee, payroll, tax, ledger, and obligations services.

# **18 · DATA OWNERSHIP RULES**

Each material object must have one authoritative owner.

| **Object** | **Authoritative Service** |
| --- | --- |
| Legal Entity | Tenant & Entity Registry Service |
| Journal Entry | General Ledger Service |
| Employee Profile | Employee Master Service |
| Employment Contract | Employment Contracts Service |
| Payroll Run | Payroll Run Service |
| Contract | Contract Lifecycle Service |
| Tax Rule | Tax Rules Service |
| Filing Status | Filing Tracker Service |
| Obligation | Obligations Service or Obligation Tracking Service by source class |
| Workflow Instance | Workflow & Approvals Service |

No service may claim ownership of an object already owned elsewhere.

# **19 · EVENT CONTRACT RULES**

Every published event must include, at minimum:

- event name

- event version

- event timestamp

- tenant ID

- legal entity ID

- jurisdiction context

- actor ID or system principal

- correlation ID

- source service

- payload schema version

Breaking schema changes require explicit version transition planning.

Event consumers must be replay-safe and idempotent.

# **20 · RESILIENCE, DR ****&**** GLOBAL CONTINUITY RULES**

## **20.1 Disaster Recovery Is Architectural, Not Operational**

The platform must support cross-region recovery for Tier 0 and Tier 1 services.

## **20.2 Global Traffic Management**

Ingress routing must support regional failover and controlled traffic diversion for continuity events.

## **20.3 Cross-Region Replication**

Required for:

- critical event logs

- audit evidence

- tenant/entity registry

- core financial and payroll continuity data
 subject to jurisdictional residency rules.

## **20.4 Recovery Targets**

RTO and RPO targets must be defined by service tier and enforced through deployment architecture.

## **20.5 Replay Safety**

Recovery must never produce duplicate financial, payroll, or filing side effects.

# **21 · SCALING ****&**** DEPLOYMENT CHARACTERISTICS**

## **High-QPS / Low-Latency Services**

- Authorization Service

- Identity Context Service

- Policy Service

- Search Index Service

- Notification Service

## **Throughput-Heavy / Batch-Sensitive Services**

- Payroll Run Service

- Bank Reconciliation Service

- Consolidation Service

- Filing Preparation Service

- Reporting Orchestration Service

## **Storage-Heavy / Retention-Sensitive Services**

- Audit Event Store Service

- Document Vault Service

- Workflow History Service

- Evidence Manifest Service

## **High-Criticality / Strong-Consistency Services**

- General Ledger Service

- Payroll Run Service

- Workflow & Approvals Service

- Authorization Service

- Tenant & Entity Registry Service

Deployment patterns must reflect:

- service criticality tier

- consistency requirements

- failure blast radius

- recovery expectations

- compliance obligations

# **22 · FAILURE MODE EXPECTATIONS**

Every service specification must define:

- what happens if the service is unavailable

- whether requests fail closed or retry asynchronously

- whether events are replay-safe

- whether compensating transactions are required

- whether evidence remains recoverable

Platform rule:

- governance services fail closed

- evidence services fail safe and durable

- reporting services fail degraded, not destructive

- intelligence services fail without mutating source execution unless explicitly control-relevant

# **23 · SERVICE TIERS**

## **Tier 0 — Platform Survival**

Identity, authorization, policy, jurisdiction, tenant/entity, workflow, audit event store, secret vault integration

## **Tier 1 — Core Operational Execution**

Ledger, payroll, employee master, contract lifecycle, obligations, filing tracker

## **Tier 2 — Platform Completeness**

Benefits, reconciliation intelligence, reporting orchestration, search, notifications, connectors

## **Tier 3 — Optimization ****&**** Enhancement**

Forecasting, decision support, advanced anomaly detection, extended integrations

This tiering governs:

- deployment priority

- uptime target

- incident severity

- rollback discipline

- staffing allocation

# **24 · ENGINEERING OWNERSHIP MODEL**

| **Team** | **Service Families** |
| --- | --- |
| Platform Governance Team | Policy, jurisdiction, authorization, workflow, obligations, decision log |
| Identity & Access Team | Identity context, access control, delegated authority, tenant/entity, secret vault |
| Finance Platform Team | Ledger, AR, AP, treasury, reconciliation, close, consolidation |
| Workforce Platform Team | Payroll, employee master, contracts, leave, org, offboarding |
| Legal & Commercial Team | Contract lifecycle, corporate actions, procurement, vendor DD, spend controls |
| Tax & Compliance Team | Tax determination, VAT/GST, filings, compliance status, exceptions |
| Evidence & Audit Platform Team | Audit event store, document vault, workflow history, evidence manifest |
| Intelligence & Reporting Team | Forecasting, risk scoring, anomaly detection, reporting orchestration |
| Integration Platform Team | Banking connectors, HRIS connectors, e-signature, external data feeds |

Shared ownership without explicit accountability is prohibited.

# **25 · BUILD ORDER**

## **Phase 0 — Foundation**

- Identity Context Service

- Tenant & Entity Registry Service

- Secret Vault Integration Service

## **Phase 1 — Governance Spine**

- Policy Service

- Jurisdiction Rules Service

- Authorization Service

- Workflow & Approvals Service

- Governance Decision Log Service

- Audit Event Store Service

## **Phase 2 — Revenue Engine**

- General Ledger Service

- Accounts Payable Service

- Accounts Receivable Service

- Contract Lifecycle Service

## **Phase 3 — Workforce Engine**

- Employee Master Service

- Employment Contracts Service

- Payroll Run Service

- Payroll Tax Service

## **Phase 4 — Compliance ****&**** Intelligence Overlay**

- Obligations Service

- Filing Tracker Service

- Evidence Manifest Service

- Anomaly Detection Service

## **Phase 5 — Platform Maturity**

- Document Vault Service

- Search Index Service

- Notification Service

- Reporting Orchestration Service

- Connector services

This build order protects architectural integrity while accelerating commercial readiness.

# **26 · FINAL MICROSERVICES DOCTRINE**

ZoikoSuite services are separated not merely by function, but by:

- truth ownership

- governance dependency

- event responsibility

- evidential consequence

- scaling profile

- commercial value

Every service must answer four questions clearly:

- What truth do I own?

- What governed actions do I enable?

- What evidence do I create or require?

- What events do I publish for the rest of the platform?

If a service cannot answer those questions cleanly, it is not yet correctly bounded.

# **CTO ASSESSMENT**

This refined Microservices Specification Pack brings ZoikoSuite to a true build-grade Tier 1 standard because it:

- translates doctrine into enforceable service ownership

- integrates commercial growth logic into architecture

- strengthens idempotency, resilience, and DR posture

- protects against revenue leakage and duplicate execution

- preserves governance as the non-bypassable platform spine

- creates a platform extensibility layer that speeds onboarding and reduces churn

This is where ZoikoSuite stops being a concept and becomes a disciplined enterprise system.

.