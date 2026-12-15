# ADR-0001: Logical services are not deployment units

- **Status:** Proposed. Needs Platform Architecture approval; the Engineering Contract (§3) requires architecture approval for any split or merge.
- **Date:** 2026-12-12
- **Author:** Satyaprakash Sahu (AI Backend Engineer)
- **Deciders:** Platform Architecture; the Finance Platform Team for the payments pilot.
- **Scope:** every service under `services/`. The worked example is the procure-to-pay and banking area, AP-01 to AP-12 and BNK-01 to BNK-10.

## Decision requested

Approve three things:

1. **A rule** for when a logical service in the specs gets its own deployable. This is the rule the specs already state.
2. **A freeze on new deployables** unless a new one passes that rule.
3. **A measured pilot**: merge the AP-09, AP-10 and AP-11 payment services into one deployable, then decide on the rest using the results.

Nothing is merged by this ADR alone. Approving it does not commit the team to consolidating anything beyond the pilot.

## Context

### What the specs say

Every original specification separates the *logical service*, which is a contract, from the *deployment unit*, which is a process. The relevant passages:

**ZoikoSuite Detailed Service Requirements Specification: Engineering Contract (ZS-SVC-SPEC-001)**

- **Topology is left open.** "It deliberately does not force one deployment topology per logical service ... regardless of whether the runtime is a modular-monolith component, independently deployed service, worker, batch job, managed platform capability or provider adapter."
- **The mistake it warns against.** §1, "Logical service ≠ microservice": "engineering could still incorrectly translate 200 rows into 200 deployables. This standard explicitly separates contract boundary from deployment topology."
- **A Service ID is not a process.** §3: "A Service ID ... denotes a logical bounded capability and ownership contract. It does not prescribe a network process. Engineering may co-locate multiple logical services where operationally sensible."
- **The decision table in §3:**

  | Option | Rule |
  |---|---|
  | Module | "Preferred where high cohesion exists and independent scaling/deployment does not justify network boundaries." |
  | Microservice | "Use only where independent lifecycle, scaling, isolation, residency, team ownership or failure-domain needs justify the cost." |
  | Provider adapter | "Owns provider protocol translation/attempt evidence, not the business object itself." |
  | Split / merge | "Requires compatibility plan, data ownership migration, event/API version plan, evidence continuity and architecture approval." |

**ZoikoSuite Global Service Requirements Input Contract Catalogue**

- "200 logical bounded services/capabilities are defined in this v2.0 catalogue. This is a requirements taxonomy, not a mandate to deploy 200 independent microservices."

**ZoikoSuite Microservices Specification**

- **§3.1:** "A service exists because it owns a coherent domain truth, not because a function sounds architecturally important."
- **§3.6:** "Some capabilities belong as platform services, internal libraries, or tightly coupled bounded service families. Artificial fragmentation is prohibited."

**Domain packs.** Each pack says the same about its own capabilities:

| Pack | What it says |
|---|---|
| Procurement, Expenses & AP | "not a recommendation to deploy twelve separate microservices. Physical deployment may group capabilities" |
| Banking, Cash & Treasury | the same for ten capabilities; also "A service may share a physical deployment with another capability" |
| Revenue, Billing & AR | the same for ten capabilities |
| Accounting R2R | "does not require 18 separately deployed microservices" |
| Accounting Kernel | "does not make every logical component a separately deployed microservice" |
| Assets / Inventory / Project, Tax | "Physical deployment may be consolidated" |
| Governance Control Plane | "without prescribing that each Service ID must become an independent microservice" |

**The condition every pack keeps.** Each capability's authority must stay separate and independently testable, even when it shares a deployment: its facts, commands, states, events, evidence and certification.

**Who decides.** The Accounting R2R and Governance packs list "Physical deployment grouping" as a *Controlled Open Decision Before Production*. The owner is Platform Architecture, and the evidence required is load, failure and residency evidence.

### What was built

- **Repository.** There are 122 `*-svc` deployables.
- **Procure-to-pay and banking.** This area has 22 deployables:
  - 11 come from the Microservices Specification's catalogue:
    - accounts-payable, purchase-request, purchase-order, procurement-workflow, vendor-due-diligence, invoice-approval and spend-controls;
    - treasury, bank-reconciliation and banking-connector;
    - withholding-tax.
  - 11 were added one per capability: AP-01, -04, -07, -08, -09, -10, -11, -12, BNK-06, BNK-07, and ORG-10 (payee banking identity).

  The build notes record each addition as "new service, AP-xx" (`master-register-findings-2026-08-27.md` §3.7 to §3.21). None of them records which of the §3 microservice criteria justified a separate deployable.

- **Inconsistent with accounting.** The accounting domain went the other way: it co-located ACC capabilities inside `general-ledger-svc`, citing the same "does not require separately deployed microservices" sentence (`master-register-findings-2026-08-27.md`, around line 735). The repository therefore applies two different rules to the same spec text.

### What the current layout costs (measured in the repository)

- **Database connections.**
  - Every service in the payments area opens a Postgres pool of 20 connections (`poolCfg.MaxConns = 20`).
  - 22 services × 20 = 440 connections for this area alone, per replica. Across the platform, 122 × 20 = 2,440.
  - Local Postgres had to be raised to `max_connections=600`. The comment in `deployments/docker-compose.yml` says the default of 100 "is exhausted by roughly 60 of them". Production replicas multiply this further.
- **Cross-service hops in one payment.** These are the client packages each service holds:

  | Service | Calls |
  |---|---|
  | payment-run | payment-authorization, payment-proposal, payment-initiation-adapter, payment-status, payable-open-item, accounting |
  | payment-authorization | payment-proposal, payee-banking-identity, supplier-financial-profile, policy |
  | payment-proposal | payable-open-item, supplier-financial-profile, tax |

  Every hop needs a timeout, a retry policy, an idempotency contract, and a way to resolve an "unknown" outcome.
- **Engineering effort spent on the boundaries themselves.** Tracker rows ID-05 and ID-06 (December 2026) needed the following, all to make retries across these boundaries safe:
  - a separate claim table per service;
  - replay lookups that run *before* calling other services;
  - natural-key replay rules.

  Inside one deployable, the proposal → authorization → run steps would be local transactions.
- **Per-deployable baseline.** Every deployable also carries the same fixed overhead, whatever its traffic:
  - an image, a CI matrix entry and a migration set;
  - health checks, dashboards and alerts;
  - an on-call runbook;
  - Kubernetes manifests (`deployments/kubernetes/manifests`, currently one replica each);
  - mTLS identity and secrets.

## Decision

### 1. The rule

A logical service from the catalogue becomes its **own deployable only when at least one of these holds**, and the reason is written down:

| # | Reason (from Engineering Contract §3) | Typical evidence |
|---|---|---|
| R1 | Independent lifecycle or team ownership | A different owning team or release cadence (Microservices Specification §24 ownership model) |
| R2 | Independent scaling | A load profile that differs materially (batch vs request/response, or orders of magnitude in volume) |
| R3 | Isolation / security | Holds credentials or secrets others must not reach; external network egress; a separate audit boundary |
| R4 | Residency | Data must run in a different region or jurisdiction |
| R5 | Failure domain | Its failure or latency must not degrade the others (for example, slow external providers) |

Otherwise the capability is a **module** inside an existing deployable. A module keeps everything the specs require of a logical service:

- its own Go package (`internal/<capability>/`);
- its own tables and migrations, which no other module writes;
- its own commands, states, events and evidence;
- its own tests;
- an in-process interface for other modules to call, instead of HTTP.

The doctrine is unchanged. Authorization through authorization-svc, segregation of duties, RLS plus explicit tenant filters, idempotency and the transactional outbox all apply to modules exactly as to services. Segregation of duties (for example, maker versus checker on AP-09 and AP-10) is enforced by authorization, not by network boundaries.

### 2. A freeze on new deployables

From approval:

- A new logical service goes into an existing deployable by default.
- Creating a new deployable needs a short note in this ADR's register (section *Deployable register* below) naming the reason (R1 to R5).

### 3. Target layout for procure-to-pay and banking (proposal, subject to the pilot)

| Deployable | Logical services as modules | Reason it is a separate unit |
|---|---|---|
| procurement | AP-02 requisition, AP-03 purchase order, AP-04 receipt, plus procurement workflow, vendor due diligence and spend controls | R1: Legal & Commercial team ownership (Microservices Specification §24) |
| payables | AP-01 supplier profile, AP-05 invoice, AP-06 matching, AP-07 expense claim, AP-08 payable open item, AP-12 supplier recovery | R1: Finance Platform team; the liability ledger, kept apart from execution |
| payments | AP-09 proposal, AP-10 authorization, AP-11 run | R5: the money-movement control chain, isolated from invoice-entry load; proposal → authorization → run become local transactions |
| bank connectivity | BNK-02 connection, BNK-03 statements, BNK-04 normalization, BNK-06 payment initiation (the spec's "provider adapter"), BNK-07 payment status, ORG-10 payee banking identity | R3 and R5: the only unit holding bank credentials and payee bank details, with network egress to banks |
| treasury and reconciliation | BNK-01 bank account, BNK-05 reconciliation, BNK-08 cash position, BNK-09 treasury transfer, BNK-10 FX exposure | R2: batch reconciliation and analytical workloads |

**Two choices in this layout that need the deciders' view:**

- **Where ORG-10 goes.** It belongs to the Organization / Legal Entity pack, but it is placed with bank connectivity for R3. The alternative is to keep it beside the master-data services.
- **Splitting treasury and reconciliation.** This unit may split further if reconciliation's batch load justifies R2 on its own. That should be measured, not assumed.

## Consequences

**Positive**
- Fewer database pools, pods, pipelines and runbooks for the same functionality.
- Payment-chain steps that are now cross-service calls become single transactions, which removes most of the cross-service "unknown outcome" handling.
- The repository follows one rule instead of two.
- Matches the specs' stated preference for modules.

**Negative / risks**
- Merging needs real work. The Engineering Contract requires each of these for a split or merge:
  - a compatibility plan;
  - data-ownership migration;
  - API and event versioning;
  - evidence continuity.
- A module boundary is easier to cross by accident than a network boundary. This needs an enforced rule: a test that fails if one module imports another module's store, or writes another module's tables.
- A merged deployable is a larger blast radius for a bad release. Mitigations are feature flags and per-module kill switches (`kill-switch-registry-svc`).

**Unchanged**
- HTTP routes, event names and wire contracts stay the same, so the gateway, the frontend and other services are not affected.
- Each module's tables keep their RLS policies and their history.

## Pilot: payments (AP-09, AP-10, AP-11)

1. **Before.** Record the current cost in the table under *Evidence required*.
2. **Combine.**
   - Create one deployable with modules `proposal`, `authorization` and `run`.
   - Copy each service's tables into their own schema in one database, with history and evidence intact.
   - Keep every existing route and event unchanged.
3. **Replace the calls.** Swap the internal HTTP clients (`paymentproposal`, `paymentauthorization`) for in-process interfaces. Keep authorization-svc checks and segregation-of-duties rules exactly as they are.
4. **Cut over without a big-bang.** Use the strangler pattern: route one capability at a time to the new deployable while the old service stays available; retire the old service when it receives no traffic.
5. **After.** Record the same measurements and decide whether to continue with the other groups.

**Exit criteria**
- All existing handler, store and contract tests pass unchanged against the merged deployable.
- No change at the gateway or the frontend.
- Idempotency, tenant-isolation and segregation-of-duties tests are green.
- Rollback to the separate services has been rehearsed.

## Evidence required before approval

The Accounting R2R and Governance packs name load, failure and residency evidence as the basis for this decision. Collect it for the pilot area before and after:

| Measure | Before (3 services) | After (1 deployable) |
|---|---|---|
| Pods / replicas in staging | | |
| Memory and CPU requested | | |
| Postgres connections held at idle and at peak | | |
| p95 latency, create run (end to end) | | |
| Cross-service calls per payment | | |
| Failure test: authorization-svc down | | |
| Failure test: payment-initiation-adapter slow | | |
| Residency constraints affecting placement | | |
| CI pipeline minutes per change | | |
| Monthly infrastructure cost (staging, production estimate) | | |

## Alternatives considered

1. **Keep one deployable per capability.**
   - Rejected as the default: it contradicts the Engineering Contract §3 rule and the Microservices Specification §3.6 ("Artificial fragmentation is prohibited").
   - It also costs the most in connections, hops and operations.
   - Still allowed for a specific service when R1 to R5 is shown.
2. **One deployable for all of finance.**
   - Rejected: it loses the R3 isolation of bank credentials and payee bank details.
   - It also loses R2 scaling for reconciliation, and it merges teams' release cycles.
3. **Merge everything at once.**
   - Rejected: the risk is too high without pilot evidence.
   - The Engineering Contract requires a compatibility and evidence-continuity plan for each merge.

## Open items found while preparing this ADR

- **invoice-approval-svc may be unused.** It exposes generic create, get and decide routes. A repository search found no caller; it is only mentioned in `evidence-requirements-svc`. Meanwhile `accounts-payable-svc` performs AP-05 invoice approval itself. This should be confirmed and then retired or merged.
- **Which capabilities live where today is not recorded.** For example, BNK-01 is referenced in both `treasury-svc` and `bank-reconciliation-svc`. The register below should become that record.

## Deployable register (to be completed on approval)

| Deployable | Logical services it hosts | Reason (R1 to R5) | Owner team |
|---|---|---|---|
| | | | |

## References

- Spec: ZoikoSuite Detailed Service Requirements Specification: Engineering Contract, §1 and §3.
- Spec: ZoikoSuite Global Service Requirements Input Contract Catalogue (taxonomy note).
- Spec: ZoikoSuite Microservices Specification, §3.1, §3.6 and §24.
- Spec: the domain packs for Procurement/AP, Banking/Treasury, Revenue/AR, Accounting R2R (§29), Accounting Kernel, Assets, Tax and Governance (§23).
- Repo: `docs/architecture/master-register-findings-2026-08-27.md` §3.7 to §3.22, and around line 735.
- Repo: `docs/architecture/phase3-financial-engine-tracker.md`, rows ID-05 and ID-06.
- Repo: `deployments/docker-compose.yml` (Postgres `max_connections` note) and `deployments/kubernetes/manifests/`.
