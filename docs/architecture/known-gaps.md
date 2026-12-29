# Known Architecture & Test Coverage Gaps

## Resolved (2026-08-17): no circuit breakers anywhere on the platform (03-microservices.md §17.7)

7 services (10 packages: accounts-payable-svc, accounts-receivable-svc,
bank-reconciliation-svc, financial-close-svc, general-ledger-svc,
purchase-request-svc, treasury-svc) had retry-with-backoff
(`retryTransport`) for their outbound HTTP calls, but retry and circuit
breaking are different mechanisms — retry keeps trying a call that keeps
failing; a breaker stops trying once it's clear the dependency is down.
No service anywhere had the latter, and no other cross-service HTTP
client on the platform had either.

Added a closed/open/half-open state machine to the same `retryTransport`
struct: 5 consecutive failures (any method) trips it open for 10s, during
which every call fails fast without touching the network; the next call
after the cooldown is let through as a probe, closing the breaker on
success or reopening it on failure. Verified with new tests per package
(breaker trips and short-circuits, a successful half-open probe recovers
it) plus a full build/vet/test sweep.

## Resolved (2026-08-17): no dead-letter routing anywhere (03-microservices.md §17.7)

audit-event-store-svc and workflow-history-svc were the only two Kafka
consumers that even acknowledged this in a TODO comment; neither, nor
any other consumer, had it. Both left a failed message uncommitted
forever, on the assumption that "the broker will re-deliver after a
restart" — not actually true, since Kafka consumer group offsets are a
single per-partition watermark: a *later* message succeeding and
committing silently carries the offset past an earlier failed one,
permanently dropping it. Until that happened, the failed message also
head-of-line-blocked every other message on the partition.

Both runners now retry a failed message a few times against the same
handler call, and if it still fails, republish it unchanged to
`<topic>.dlq` (original headers preserved, plus the failure reason,
source offset, and timestamp) and only then commit past it. A failed DLQ
publish falls back to the old uncommitted-and-retry behavior, so this
never makes failure handling worse than before.

## Resolved (2026-08-17): procurement-workflow-svc could strand a real purchase order behind a failed local write

`IssueOrder` called purchase-order-svc, then recorded the resulting
`purchase_order_id` locally; if that second, purely-local write failed,
the case stayed APPROVED with no order_id even though the order now
genuinely existed upstream. 03-microservices.md §17.8's saga-discipline
mandate has no compensating-transaction mechanism anywhere on this
platform to unwind that — and shouldn't gain one here, since
purchase-order-svc keys the order on the case's own ID as an idempotency
key, so a cancel-and-retry compensation would just race a legitimate
retry.

The local write is now retried up to 3 times with a short backoff before
giving up — a transient blip right after a real external side effect is
worth retrying locally rather than surfacing an error for something that
already succeeded elsewhere. If every retry still fails, the system stays
recoverable regardless: a caller retrying the same endpoint re-issues
against the same idempotency key and gets another chance at the local
write.

## Resolved (2026-08-17): accounts-payable-svc's RequestPayment was non-duplicating but not idempotent

03-microservices.md §3.7 requires every state-changing API to be
idempotent. This endpoint had no client-supplied idempotency key (unlike
invoice creation's `correlation_id`) and relied solely on the
status-machine guard on `invoice_id`: a retry against an invoice already
PAYMENT_REQUESTED correctly never published a duplicate event, but it
also never succeeded — it returned 422, which is non-duplicating, not
idempotent. A client retrying a timed-out-but-actually-successful call
had no way to get back the success it already caused.

Now recognizes the retry from the invoice's own state: requesting payment
on an invoice already PAYMENT_REQUESTED returns 200 with the current
invoice and does not publish again, whether it was already in that state
before the call or a concurrent request won the same atomic transition
first. Any other status is still a genuine invalid transition and still
422s.

## Resolved (2026-08-17): every service connected to Postgres as the superuser, which unconditionally bypasses Row-Level Security

This was the single most-cited gap against the original architecture spec
(Doc 01 §11.2, "Row-level authorization enforced at the data access layer"
as a stated minimum; §17.1 "least privilege" as a core security principle;
§18.3 lists the tenant/entity model among "Non-Negotiable Foundations").
55 services define real `CREATE POLICY` tenant-isolation policies — every
one of them was running with that guarantee silently disabled, because a
Postgres superuser bypasses RLS regardless of how correct the policy text
is. This was previously "carried forward" as an accepted, unfixed risk in
this file (see the tenant-entity-registry-svc entry below) on the basis
that it was "a separate, estate-wide change" — it has now been made.

Fix: migrations still run as the superuser (DDL/extensions need that), but
every service now connects at runtime as a new, non-superuser,
non-owner role, `zoiko_app` (`NOSUPERUSER NOCREATEDB NOCREATEROLE
NOBYPASSRLS`). A non-owner, non-superuser role is automatically subject to
`ENABLE ROW LEVEL SECURITY` policies with no further schema change needed
— `FORCE ROW LEVEL SECURITY` was not required because `zoiko_app` was
deliberately never made the table owner. Applied to `deployments/init-db.sh`
and `init-db-phase5/6/7.sh` (so it's automatic for a fresh volume) and to
`deployments/docker-compose*.yml` (`DB_USER`/`DB_PASSWORD` and the
`DATABASE_URL`-style services), across all 63 databases in the main stack
plus the phase5/6/7 stacks.

Live-verified against a running instance, not just reviewed: with
`app.tenant_id` set to tenant A, a query against `tenants` as the
superuser returned **both** tenant A's and tenant B's rows (reproducing
the exact bug); the identical query as `zoiko_app` returned **only**
tenant A's row. Also verified `zoiko_app` retains full INSERT/UPDATE/DELETE
for its own tenant's rows (a write scoped to the wrong `tenant_id` is
correctly rejected by the policy's `WITH CHECK`, not merely its `USING`
clause), and that `tenant-entity-registry-svc` and `general-ledger-svc`
both boot and connect cleanly under the new credentials with no
application-level changes required.

Not in scope for this pass: the ~30 services with tenant-scoped tables
but no `CREATE POLICY` defined at all still have no RLS to make load-
bearing — they rely solely on the application-level `WHERE tenant_id = ...`
filtering that was always the case. Adding real RLS policies to those is a
separate, larger effort (each needs its own policy design, not just a
credential change).

## Resolved: tenant-entity-registry-svc had no ORG-02/ORG-03 command or as-of surface

Closed 2026-09-18. Verified against a running service and a real Postgres;
`services/tenant-entity-registry-svc/scripts/audit.sh` re-runs the proof (37
checks) and `RELEASE_CERTIFICATE.md` records what was NOT done as well as what
was.

The central one was ORG-03's: `UpdateEntity` mutated `legal_entities` in place,
so changing a legal name destroyed the name the financial history had been
booked under. §8 NP6 requires the opposite — a historical read must resolve the
ORIGINAL version — and that is not expressible against a single mutable row.
`legal_entity_profile_versions` is bitemporal (business time and record time
kept apart, because they differ exactly when a change is backdated, which is
the case §9.2 requires as-of retrieval to be verified against).

Also closed: the five named lifecycle commands (a generic "set target state"
route satisfies the state machine but not the DoD gate, because the evidence
record then cannot say which governance command was invoked); durable lifecycle
evidence with actor, reason and approver; `expected_version` on every command;
host→tenant bindings, without which §8 NP3 was not merely untested but
untestable; the §8 NP5 duplicate-registry quarantine; and a transactional
outbox for the command paths.

Four defects in EXISTING code surfaced while doing it, all pre-existing:

1. Both store test files named their migrations inline, so `000006` would have
   been silently skipped and every test would have run against a schema missing
   its tables while still reporting `ok` — the same trap
   backend-completion-tracker.md row 8 records. Both now discover `*.up.sql`
   from the directory and fail if they find none.
2. `openapi.yaml` was missing six live routes (all five workspace routes and
   `/v1/tenants/{id}/residency-region`). Found by a new route/contract parity
   test, not by reading. A consumer generating a client got no workspace methods.
3. An unscoped read returned **500**, not 404: the empty tenant reached the
   query and Postgres refused to cast `''` to uuid. Failed closed, but reported
   as a server fault, so an unauthenticated probe was indistinguishable from an
   outage.
4. `CreateEntity` never checked the body's `tenant_id` against the verified
   tenant, and the lifecycle gate preferred the body value over it. RLS refused
   the insert when they disagreed, so nothing could be written cross-tenant —
   but every check before that point had run against a tenant the caller named.

Carried forward, deliberately: `MergeDuplicateCandidate` is not implemented (a
correct merge must re-point references this service has no inventory of, and §1
prohibits destructive merge, so a merge here would either orphan references or
be one in name only); `Idempotency-Key` is required but not yet used to
deduplicate a retried command; and the pre-existing write paths still publish to
Kafka after commit rather than through the outbox. `asyncapi.yaml` marks which
events take which path, and a test refuses a false claim.

## Resolved: tenant-entity-registry-svc trusted an unsigned JWT for tenant isolation

Three defects that compounded, all closed 2026-08-05 and verified against
running containers (16/16 live assertions).

1. `HTTPAuthZClient.Authorize` was a TODO that logged a warning and returned
   nil, so no mutation was ever authorized. `docker-compose.yml` set
   `AUTHZ_SERVICE_URL` to this service's own address ("mock stub authz points
   back"), and `main.go` treated any URL other than the literal
   `http://authorization-svc` as production wiring — so that value selected
   the no-op client while logging "using HTTP authorization client".

2. `middleware.TenantContext` and `registry.actorFromJWT` both base64-decoded
   the JWT payload **without verifying the signature**, on the stated
   assumption that the Authorization Service had already validated it. Defect
   1 meant nothing had. `tenant_id` from that unsigned payload is what
   `PgStore.withRLS` sets as `app.tenant_id`, so row-level security — this
   service's central guarantee — was being steered by a value any caller could
   forge with base64 and no key. `compose` publishes 8081 on the host, so the
   gateway that does the verifying is bypassable.

3. Row-level security does not run at all. Confirmed against the live
   database: the service connects as the Postgres superuser
   (`pg_user.usesuper = t`), which bypasses RLS unconditionally, and the
   tables are owned by that same user with ENABLE rather than FORCE row level
   security (`pg_class.relforcerowsecurity = f`), so the owner bypasses the
   policies too. The policies are present and correctly written; they simply
   never execute. Verified exploitable before the fix:
   `GET /v1/tenants/{A}/entities` with `X-Tenant-Id: B` returned tenant A's
   entities in full.

Fixes: identity now comes from gateway-verified `X-Principal-Id` /
`X-Tenant-Id` headers (`middleware.Identity`); `actorFromJWT` and
`bearerToken` are deleted so the unsafe path cannot be reintroduced; a
mutation with no verified principal is 401; the authz client is real and
fails closed; and tenant-scoped reads assert the path tenant equals the
caller's verified tenant, returning 404 rather than 403 so a probe cannot
confirm a tenant's existence.

Formerly carried forward, now resolved: the superuser RLS bypass itself
affected every service in the estate that connected as `postgres`. See
"Resolved (2026-08-17)" at the top of this file — every service now
connects at runtime as a non-superuser `zoiko_app` role, making this
service's own RLS policies load-bearing again, not just the explicit
application-level scope check described above (which remains in place as
defense-in-depth).

Also of note: `internal/store/tenant_isolation_test.go` already documented
this exact superuser trap and covers the store methods that take a tenant
filter. What it could not cover is the layer above, where the tenant comes
from the URL rather than the caller's identity — a query filtered by a
caller-supplied path parameter is not an isolation boundary however correct
its WHERE clause.


## Resolved: jurisdiction-rules-svc owns no compliance calendar
Closed by the ZS-JUR-001 Wave 4 (calendar half) work. The service now owns
`regulatory_calendars`, `regulatory_calendar_versions`,
`calendar_version_sources` and `pack_version_calendars`
(`000010_calendars_and_obligations.up.sql`), obligation rules and a publish
lifecycle. `jurisdiction.calendar.changed` is declared in `internal/events`
and emitted by `PublishCalendarVersion` (`internal/handler/calendar.go`);
`calendar_integration_test.go` asserts it fires per published version. All
four §8.2 events are now published (jurisdiction.rule.updated,
jurisdiction.rule.activated, jurisdiction.calendar.changed,
legal.drift.detected). The obligations ownership boundary across
obligations-svc / obligation-tracking-svc / filing-tracker-svc is a separate
Doc 04 §2.1 single-owner issue, tracked at backend-completion-tracker row 78.

## Resolved: authorization scope for platform-wide reference data
Jurisdiction data has no tenant_id and no owning legal entity, but
authorization-svc's POST /v1/authorize rejects an empty legal_entity_id with
400. jurisdiction-rules-svc therefore presented a single synthetic
platform-scope entity (AUTHZ_PLATFORM_SCOPE_ID) on every decision, and role
assignments granting JURISDICTION_* / JURISDICTION_RULE_* actions had to use
that same id. That was a workaround for a missing concept, and any other
platform-wide service hit the same wall.

authorization-svc now has the concept. POST /v1/authorize accepts
legal_entity_id: "PLATFORM" (handler.PlatformScopeSentinel), which resolves to
AUTHZ_PLATFORM_SCOPE_ENTITY_ID — the same id requirePlatformAction already
authorizes that service's own platform-wide acts against. One id, configured in
one place, instead of each caller inventing its own: jurisdiction-rules-svc
carried AUTHZ_PLATFORM_SCOPE_ID, authorization-svc's own main.go hardcodes a
DIFFERENT constant for its mTLS identity, and a grant seeded against one was
invisible to a check made against the other — silently, and fail-closed, so it
read as no_grant rather than as a mismatch.

Deliberately a sentinel rather than accepting an empty legal_entity_id: an
omitted field is far more often a caller bug than a platform-scope request, so
omitting it still answers 400. A deployment with no
AUTHZ_PLATFORM_SCOPE_ENTITY_ID answers 400 platform_scope_not_configured rather
than inventing an id — and that variable was never set in docker-compose.yml,
so on that stack every platform-wide act was refused and a platform-wide SoD
rule could not be authored at all. It is now set to the
00000000-0000-0000-0000-00000000f001 every calling service already carries.

The existing AUTHZ_PLATFORM_SCOPE_ID callers are unaffected and need no change:
they pass a real uuid, which is still evaluated exactly as before. Migrating
one to the sentinel is worth doing only when its synthetic id turns out to
disagree with the platform one.

Also closed: seed-demo-rbac.ps1 now grants a `JURISDICTION_FULL` bundle
(`JURISDICTION_CREATE`, `JURISDICTION_DEACTIVATE`, `JURISDICTION_RULE_CREATE`,
`JURISDICTION_RULE_TRANSITION`, `JURISDICTION_RULE_RECORD_DRIFT`) plus
`JURISDICTION_RESOLVER_CALLER` and `JURISDICTION_PACK_REGISTRY_FULL` bundles
covering the resolver, registry, pack, calendar, rollout and submission
surfaces. The file's inline comment that the service "gates all five of its
admin routes" now understates the surface: the service authorizes its ~57 POST
+ 6 PUT routes through the same shared helper.

## Resolved: jurisdiction-rules-svc authorized nothing
HTTPAuthZClient.Authorize was a TODO that logged a warning and returned nil,
so every admin mutation was permitted without an authorization decision. The
production-startup guard made this worse rather than better: it forced a
non-placeholder AUTHZ_SERVICE_URL in production/staging, which is exactly the
branch that selected the no-op client — the StubAuthZClient it was written to
prevent would at least have been labelled a stub. docker-compose.yml
compounded it by pointing AUTHZ_SERVICE_URL at jurisdiction-svc itself
("mock stub authz points back"). The client now calls
authorization-svc's real contract and fails closed on denial, non-200,
unreadable body, and network error; that URL is rejected as a placeholder;
and internal/authz/client_test.go asserts each failure mode denies.

Related, same service: admin routes took the actor from X-Actor-Principal-ID
— a header nothing in the platform sets, since the gateway's ForwardAuth
middleware publishes X-Principal-Id — and fell back to the literal string
"system" when absent. Every write was therefore attributed to the platform
itself. Admin routes now require a principal (401 without) and record it.

## Test coverage gap: SQL-vs-stub verification
TestFindRules_SupersededRuleReturnedForHistoricalQuery (jurisdiction-
rules-svc) verifies stubStore's Go reimplementation of date-interval
filtering, not the real SQL query in pg_store.go. No integration-test
infrastructure (testcontainers-go, docker-compose, or a CI Postgres
service container) exists anywhere in services/ or ci.yml today.
tenant-entity-registry-svc's pg_store.go previously had ZERO test
coverage of any kind (see "Resolved" section below).


Fix in progress: internal/store/pg_store_test.go (env-guarded via
TEST_DATABASE_URL, skips locally, runs in CI) + Postgres service
container added to ci.yml, scoped initially to jurisdiction-rules-svc.

Closed for jurisdiction-rules-svc (2026-08-05). The stub reimplementation
still exists — it is the handler's fake, and that is the right thing for a
handler test — but the SQL it used to stand in for is now covered directly
against Postgres: half-open interval filtering, DRAFT exclusion, superseded
rules staying visible to historical queries and disappearing from current
ones, ancestor-chain resolution including a deliberately cyclic hierarchy,
rule-pack inheritance and override precedence, overlap rejection, drift
history, pagination ordering, and malformed-UUID handling. Both store test
files now apply every file in deployments/migrations rather than naming two
of them inline, so a migration added later cannot be silently skipped by the
tests the way one was silently skipped by the running dev volume.

## Resolved: identity-context-svc had no database
identity-context-svc's principal/role/delegation store
(internal/principal/repository.go) was a pure stub — every method returned
empty results or a "not implemented" error, with no database behind it.
It has been replaced by internal/store/pg_store.go, a real pgxpool-backed
implementation, with migrations in
deployments/migrations/000001_initial_schema.up.sql and an integration
test suite (internal/store/pg_store_test.go) wired into ci.yml's
TEST_DATABASE_URL matrix alongside jurisdiction-rules-svc. The /health
endpoint's TODO for a DB ping is also now implemented.

Known limitation carried forward: PrincipalStore's methods (other than
FindByIDPSubject) do not carry tenant_id through the interface, so — unlike
tenant-entity-registry-svc — these tables have no Postgres Row-Level
Security policy; FindByIDPSubject enforces tenant scoping via an explicit
WHERE clause instead. Enabling RLS here would require widening
PrincipalStore (and its resolver call sites and test mocks) to carry
tenant_id on every method — a larger, separate change.

Also carried forward: principal_role_assignments and delegated_authorities
have no write path in this service by design — Access Control Service and
Delegated Authority Service own those objects per
docs/architecture/03-microservices.md §9.3–§9.4, and neither exists yet —
so those tables will read back empty until internal/events/consumer.go is
wired to populate them from upstream events (tracked separately as the
event-backbone gap).



## Resolved: tenant-entity-registry-svc had zero test coverage
internal/store/pg_store.go had no tests of any kind — including no
verification that its Postgres Row-Level Security policies actually
isolate tenants, despite that being this service's central architectural
guarantee. Added internal/store/pg_store_test.go (env-guarded via
TEST_DATABASE_URL, same convention as jurisdiction-rules-svc and
identity-context-svc), covering CreateTenant/GetTenantByID,
CreateEntity/GetEntityByID, and — the important one —
TestPgStore_RLS_TenantIsolation, which creates two tenants each with
their own entity and proves a query scoped to tenant A cannot see
tenant B's data. Wired into ci.yml's TEST_DATABASE_URL matrix alongside
the other three services.

Follow-up (separate, not yet filed): the tests above cover Tenant and
LegalEntity only. EntityHierarchy, EntityJurisdictionAssignment,
DataResidencyPolicy, and TaxIdentityBundle still have no integration
test coverage.


## Resolved: vendor-due-diligence-svc could conclude a check without its evidence
internal/handler/handler.go recorded the screening outcome and the evidence
supporting it in two separate transactions, and the evidence write's failure
was logged and swallowed — then the response returned the evidence record
anyway. A caller could therefore be handed a COMPLETED/CLEAR check together
with the evidence for it while the store held the check and no evidence at
all, and a later GET returned the clean outcome with an empty evidence list.
For a service whose stated purpose is due-diligence evidence, that is an
unevidenced compliance pass which reads exactly like an evidenced one.

Replaced AddEvidence + CompleteCheck with a single store.ConcludeCheck: one
transaction, guarded on the check still being STARTED so a second conclusion
cannot overwrite a terminal one (the unguarded UPDATE allowed FLAGGED to be
replaced with CLEAR). Proved with internal/store/pg_store_test.go —
TestConcludeCheck_EvidenceFailureRollsBackTheConclusion forces an unusable
evidence row and asserts the check stays STARTED, and
TestConcludeCheck_ConcurrentConclusionsExactlyOneWins races eight
conclusions and asserts exactly one succeeds with exactly one evidence row.
The service previously had no store tests, which is why this survived: the
handler stub is a map and cannot fail one write while the other succeeds.

## Resolved: CLEAR was indistinguishable from a real sanctions clearance
The only screening this service performs is an exact, case-insensitive match
against a hardcoded list of two vendor names. There is no sanctions or
watchlist feed anywhere on this platform to call — external-data-feed-svc
carries MARKET_DATA, CREDIT_SCORE, COMPANY_INFO, FX_RATE and ESG_DATA only —
so the stub stands in for an integration that does not exist rather than
shortcutting one that does. Because the match is exact, "Acme Sanctioned
Holdings Ltd" screens CLEAR while "Acme Sanctioned Holdings" is flagged.

Nothing on the wire said so. risk_outcome was CLEAR and screening_basis was
free-text prose, which is not a contract, so any consumer reading CLEAR as
"this vendor is clear" would report an effectively unscreened counterparty as
a screened one that passed. Added vendor_dd_checks.screening_source
(migration 000002), written STUB_DENYLIST, returned on the read API AND
published on vendor.dd.completed — putting it on the read API alone would
have fixed the defect for whoever looks at the console and left it in place
for every automated consumer, which is the more dangerous half.

## Resolved: FAILED was unwritable and vendor.dd.failed unemittable
FAILED was a status no code path could set and vendor.dd.failed was an event
declared in 03-microservices.md §12.10 with nothing able to publish it. A
check whose conclusion failed was abandoned in STARTED, where it stayed
forever — indistinguishable in the register from any other row, with no route
to retry it and nothing downstream told a screening had been attempted and
lost. Added store.MarkFailed and the handler failure path, and migration
000002 adds a CHECK constraint making a partially-applied conclusion
unrepresentable (an outcome requires a conclusion, and a conclusion requires
its timestamp).

Note on that constraint: `risk_outcome IN ('CLEAR','FLAGGED')` alone did NOT
enforce it. A CHECK rejects a row only when its expression evaluates to
FALSE, and `NULL IN (...)` evaluates to NULL — so the COMPLETED branch went
NULL, the disjunction went `FALSE OR FALSE OR NULL` = NULL, and a COMPLETED
check carrying no outcome at all was accepted: precisely the state the
constraint existed to forbid. It needs an explicit IS NOT NULL beside the IN.

## Resolved: a blank vendor name was screened rather than refused
`vendor_name: "   "` passed the `!= ""` check, then screenVendorName trimmed
it to "" , matched nothing, and the check concluded COMPLETED/CLEAR — a clean
due-diligence result for a vendor with no name. Inputs are now trimmed before
the emptiness test. Screening also collapses internal whitespace, so a stray
double space cannot defeat the only screening there is.

## Resolved: a malformed authorization scope read as an outage
authorization-svc stores legal_entity_id in a uuid column and answers 503
`store_unavailable` for a non-UUID one — its own instance of the platform-wide
habit of reporting a driver error as an outage. From a calling service that
503 is indistinguishable from authorization-svc genuinely being down, so a
caller who mistyped a legal_entity_id filter was told the authorization plane
had failed. Callers must therefore validate the scope themselves before
asking: handler.validScope answers 400 `invalid_scope`.

**Corrected 2026-09-10 — the remedy above was in the wrong place, and the
service half was never done.** "Callers must validate the scope themselves"
means the workaround is written 111 times, each copy has to know which of
authorization-svc's columns are uuid, and any caller that forgets reports an
outage instead of a typo. authorization-svc now refuses a malformed scope
itself, with `400 invalid_scope` naming the field, in the three places that
between them cover every route taking one: `resolvePlatformScope` (the four
evaluate/validate routes), `resolveTenantScope` (the /v1/authorize header and
body-fallback paths) and `requireTenant` (every admin read).

The TENANT half was missed entirely by the note above and is the worse of the
two. `withRLS` installs the raw value into `app.tenant_id` and the POLICY does
the `::uuid` cast, so a malformed tenant does not fail in a query the service
wrote — it fails inside row security, on a plain SELECT, on every table.
Reproduced as the service's own role (`rolsuper=f rolbypassrls=f`):

    SELECT set_config('app.tenant_id','acme',false);
    SELECT count(*) FROM roles;
      ERROR: invalid input syntax for type uuid: "acme"

`principal_id` is deliberately NOT validated: it is TEXT in every table and
compared as text, so a malformed one is a valid comparison that matches
nothing, and refusing it would break every service account — those ids are not
UUIDs. A MISSING tenant is still 401, not 400: "you did not identify your
organisation" and "the organisation you named is not a reference" are different
facts. Callers that already validate the scope themselves are unaffected and
need no change.

Worth noting for other services: it is specifically the value used as the
AUTHORIZATION SCOPE that must be a UUID, not necessarily the column. In this
service legal_entity_id and counterparty_id are VARCHAR(255) (only check_id
is uuid), so a malformed counterparty filter is a valid comparison that
matches nothing and must NOT be reported as invalid.

Still open for this service: the screening itself. Replace
stubSanctionsDenylist with a real sanctions/watchlist integration when one
exists on the platform; screening_source is the field that will distinguish
its results from the stub's, and every historical row stays honest about
having been screened by the stub.

## Resolved: authorization-svc role creation reports a duplicate as an outage
Was: re-POSTing an existing role answers 503 `store_unavailable` rather than
200 or 409. Recorded in seed-demo-rbac.ps1, which tolerated it and relied on
its end-of-run verification instead.

By the time this was investigated for a fix (2026-08-18), `CreateRole` in
`internal/store/pg_store.go` already did the right thing: `INSERT ... ON
CONFLICT (tenant_id, role_code) DO NOTHING`, then a fallback `SELECT` on
conflict, returning the existing row (200) when name/scope match or
`domain.ErrConflict` (409) when they don't — never a store-unavailable 503
for this case. `TestPgStore_CreateRole_IdempotencyAnd409` in the same
package proves it. This entry predates that fix; seed-demo-rbac.ps1's
tolerance workaround can be removed the next time that script is touched.

## Resolved: secret-vault-integration-svc's 000002 migration was never applied by init-db.sh
`000002_add_data_classification.up.sql` existed in the repo but init-db.sh
only ever ran `000001_initial_schema.up.sql` for this service — the same
class of gap as the "several databases... do not exist" entry below, but for
a migration rather than a whole database. Found live: `CreateSecretPolicy`
failed with `column "data_classification" of relation "secret_policies" does
not exist`, reported to the caller as a generic `store_unavailable` (yet
another instance of the platform-wide "driver error reported as an outage"
pattern already documented elsewhere in this file). Fixed by adding the
missing line to init-db.sh and applying the migration to the running
container.

## Open: secret-vault-integration-svc's broker never returns usable secret material
Live-verified the full policy → version → activate → put-material → broker
flow end-to-end for the first time anywhere on this platform. It works
exactly as designed through every step — except the design itself is the
gap: `vault.Backend.Get` (internal/vault/backend.go) deliberately returns an
opaque lease token, never the raw secret value ("this service brokers
access to secrets, it does not become a second copy of them"), and no other
endpoint anywhere in the service exposes the underlying material either.

That means there is currently no functional path — for a service or a
human — to get a secret's actual value back out of this vault once it has
been stored. The broker mechanism is fully real for *authorization and
audit* (who requested what, when, whether they were on the
allowed_workload_ids list, an immutable GRANTED/DENIED trail) but cannot
yet serve its apparent purpose of letting a consuming service bootstrap a
real credential (e.g. its own DB password) at startup.

An initial attempt to wire general-ledger-svc's DB password through this
path was built, live-tested against the real broker response, found to
return `"local-lease:aGqKvDINXRJ8370wYH66VVI6Aau0LIKQ"` instead of the
material that had actually been PUT, and reverted rather than shipped —
setting DB.Password to that value would have broken the DB connection the
moment SECRET_VAULT_SERVICE_URL was ever set to a non-empty value. This is
upstream of what a "wire the existing pieces together" pass can fix: it
needs a real design decision in secret-vault-integration-svc itself (e.g. a
genuine material-exchange path scoped to the exact allowed workload, or the
vault performing operations on the caller's behalf rather than ever handing
back a value) before any consuming service can be wired to it for real.

## Open: several databases in deployments/init-db.sh do not exist on an
## existing postgres volume
init-db.sh only runs on first volume initialisation, so a database added to it
later is absent from any volume created before that. vendor_due_diligence and
counterparty_management both had to be created and migrated by hand.
counterparty-management-svc reported `healthy` throughout — its readiness
probe does not detect that its own database is missing, so a healthy container
is not evidence its schema exists.

## Resolved: board-resolutions-svc interpolated a request header into SQL
`setRLS` built its statement as
`fmt.Sprintf("SET LOCAL app.tenant_id = '%s'", tenantID)`, and tenantID is the
raw `X-Tenant-Id` header. `X-Tenant-Id: x'; ALTER TABLE board_resolutions
DISABLE ROW LEVEL SECURITY; --` ran as written — on the statement whose entire
job is enforcing tenant isolation. Now `set_config('app.tenant_id', $1, true)`,
so no string is assembled at all.

## Resolved: row-level security applied to none of board-resolutions-svc's queries
Worth reading even if you never touch this service, because the shape is
platform-wide. 000001 did `ALTER TABLE ... ENABLE ROW LEVEL SECURITY` and wrote
a tenant isolation policy. Postgres exempts a table's OWNER from row-level
security unless the table is also declared FORCE ROW LEVEL SECURITY, and these
services connect as the owner — so the policy never applied to a single query
the service made. Combined with reads that carried no `tenant_id` predicate of
their own (`WHERE resolution_id = $1`, nothing more), one tenant could read
another's board minutes and resolutions by id.

Both halves are fixed: every statement now carries an explicit tenant
predicate, and 000002 adds FORCE plus an explicit `WITH CHECK`. Check any other
service whose store relies on the policy alone — the schema reads as if the
control is present, and it is not.

## Resolved: notification-svc authorized a list read only if you asked it to
`CheckAllowed` ran only when `legal_entity_id` was supplied. Omitting it — the
easier request to make — returned every notification in the tenant, across every
legal entity, subjects and bodies included, to any principal holding no grant at
all. A read is authorized by who is asking, never by which query parameters they
happened to send. Now: supplying the entity requires NOTIFICATION_VIEW on it;
omitting it means your own inbox, with the recipient filter forced to the caller.

## Resolved: attribution taken from the request body defeated segregation of duties
board-resolutions-svc wrote `created_by` and `passed_by` from the request body.
The SoD check compares a resolution's `created_by` against the principal passing
it, so a drafter could file their resolution under another name and then pass
their own work — the two strings no longer matched, and the one control the
doctrine rests on allowed it. Both are now the authenticated principal, and a
body field naming anyone else answers 400 rather than being silently rewritten.

Grep for other services taking an actor id from a body: any of them whose SoD
or approval check compares two stored actor fields has the same hole.

## Resolved: an evidence gate that failed open on anything it did not recognise
board-resolutions-svc's evidencereq client was `if outcome == "MISSING" {
refuse }; allow`. Everything else passed — including the empty string, which is
what a renamed field or a changed envelope produces, and indistinguishable from
SATISFIED under a deny-list. Now an allow-list of SATISFIED /
NO_REQUIREMENTS_DEFINED; anything else is an unusable answer and the pass is
refused. Both outbound clients in this service now have tests that drive a real
`httptest` server with the dependency's literal response shape — the gap that
let financial-close-svc ship three of these at once.

## Resolved: notification-svc accepted notices it then never sent, and nothing would ever have noticed
PENDING with `next_attempt_at` NULL means "in flight right now" — the state
`ClaimRetry` creates on purpose. Nothing in the service ever moved such a row
again: `FindDueRetries` requires `next_attempt_at IS NOT NULL`, so a send whose
attempt never reported an outcome sat there permanently. Never delivered, never
failed, never re-attempted, and displayed as PENDING, which reads as progress
rather than as a governed notice that silently did not go out.

Four ways in, all real: the process dies between accepting the send and
concluding it; `ScheduleRetry` fails and the handler answers 503; the same for
`CompleteDelivery`; or the request context is cancelled mid-attempt, which it
can be, because the delivery call AND the store write recording its outcome both
ran on `r.Context()` against a 15s WriteTimeout.

`internal/retry`'s own `RunOnce` said a claimed row left "PENDING with nothing
scheduled ... is what the sweep below is for". There was no sweep. The failure
mode was understood, written down, and the remedy never built — and
`attempt`'s error path names it a third time in a log message about a row being
"stalled PENDING with no schedule".

Measured on the dev stack 2026-09-08: five notifications from 2026-09-02, six
days old, `delivery_attempts = 0`, real subjects to a real address.

`Worker.SweepStranded` + `FindStrandedDeliveries` / `ReviveStranded` close it.
The sweep only ever SCHEDULES — delivery still goes through the ordinary due
path, so one code path sends — and reclaimed rows keep their attempt count, so
being stranded does not buy a fresh retry budget. `COALESCE(last_attempt_at,
created_at)` is the in-flight clock, because a row stranded before its first
attempt has no `last_attempt_at` at all, which was the whole of the real case.

The threshold is the safety property and is why it is configurable
(`NOTIFICATION_STRANDED_AFTER`, default 15m, `0` a true off switch and never
"sweep everything now"): a row being attempted right now is indistinguishable
from an abandoned one except by how long it has looked that way, so the window
must exceed the longest possible attempt — SMTP timeout 10s, WriteTimeout 15s,
so ~30s in practice. Reviving risks a duplicate notice; not reviving guarantees
some notices never arrive, and for this service the first is the right way to be
wrong. SENT rows are never touched.

Also fixed, and it is what keeps that duplicate rare rather than routine: the
outcome of an attempt already made is now written on a context that outlives the
request. Once the provider has been called, what happened is a fact about the
outside world and the caller hanging up does not un-send an email.

Verified end to end: rebuilt, restarted, and the first tick reclaimed all five
and delivered all five — six days late, but delivered, and confirmed in the
mail catcher. Zero stranded rows remain.

## Resolved: the pre-channel-fix backlog is clean, so the NOT VALID constraints can be validated
Superseded measurement, recorded because the previous entry told the next
person to go and check. Migration 000002 added its CHECK constraints `NOT VALID`
because the delivery adapter used to record an unrecognised channel as a
delivery FAILURE, leaving rows like `channel: 'PIGEON'` — evidence of an attempt
no provider ever saw — and a migration must not quietly rewrite the record of
what the service actually did.

Counted on the dev database 2026-09-08: **zero** violations across all six
checkable constraints (`channel_known`, `status_known`,
`concluded_has_timestamp`, `failed_has_reason`, `attempts_non_negative`,
`concluded_has_no_retry`). The PIGEON row is gone. The one SMS row that remains
is legitimate history — SMS was genuinely accepted for a period before being
withdrawn — and `channel_known` permits it.

Deliberately NOT turned into a validating migration. `ALTER TABLE ... VALIDATE
CONSTRAINT` scans the table and fails outright if any row violates, so a
migration that validated would hard-fail on deploy against any environment whose
backlog is *not* clean — taking the service down to gain nothing, since NOT VALID
already enforces every new write. It stays an operator step, per environment,
after checking that environment's own counts.

## Open: nothing on the estate sends a notification
The largest gap in notification-svc, and none of it is in notification-svc.

The service is complete and works: six routes, all wired to the console,
templates, retry with backoff, the stranded sweep above, RLS forced, and the two
events §9.7 requires. What it does not have is a single caller. There is no
notification client in any of the other 103 services, and no
`NOTIFICATION_SERVICE_URL` — or any equivalent — in any compose file. Checked by
sweeping every Go file and every deployment manifest for any env var matching
`NOTIF`: the only hits are notification-svc's own config, its DB role, and the
two authz action codes it checks.

Doc 03 §9.7 gives it "workflows, deadlines, escalations, approvals, and status
changes". None of those produce a notification today, so every notice the
platform has ever sent was sent by hand.

Deliberately not fixed here: which service notifies whom, on what event, from
which template is a product decision per workflow, and picking one to wire would
be inventing that decision rather than encoding it. The path is proven end to
end (a seeded `NOTIFICATION_SEND` grant, a real send, a real replay), so
adoption is wiring, not discovery.

## Open: the notifications register grows without bound
One row per notification, forever, carrying the subject and body of every notice
the platform has sent, plus the recipient address it went to. There is no
retention, no partitioning and no archival anywhere in the service — grepped.

Not urgent and recorded rather than fixed: the volume is small (35 rows on the
dev stack) and the rows are the evidence of what was sent to whom, which is the
one thing this register is for, so a purge is a governance decision and not a
cleanup. It is the same shape as authorization-svc's `access_decision_log`
before migration 000009, and the same answer will probably apply — monthly
partitions with DETACH rather than DELETE — when volume justifies it. The
data-minimisation question (how long a governed notice's BODY should be retained)
needs a human before the mechanism does.

## Resolved (2026-11-28): a freshly seeded console held none of its legal-entity grants

Found while running the REF-05 / REF-03 cutovers end to end on a fresh stack,
where every step needed a hand-made fixture in authorization_svc.

**Pending forever.** `CONSOLE_DEMO_OPERATOR` carries the `IAM_ADMIN_FULL`
bundle, so it is a privileged role, and authorization-svc records a privileged
assignment (and any assignment on the platform scope) as `PENDING_APPROVAL`
unless the caller holds `iam.assignment.approve_privileged` *at the assignment's
scope* (GOV-12). `seed-demo-rbac.ps1` made the demo role's legal-entity
assignments as the approver, who held that permission only on the tenant, and
nothing ever approved them. Measured on a fresh volume: **0 of 395** actions
granted on the demo legal entity, while the script's own probes of the tenant
and platform scopes passed. The seed admin now also holds its IAM role on the
legal entity, and `Approve-PendingAssignments` approves every pending
assignment of the demo principals with an independent checker (neither the
maker nor the target), sending the `reason_code` / `expected_version` the
command contract requires. A re-run clears rows earlier runs left pending.
(It also fixes a PowerShell trap: on an array, `$body.items` is member
enumeration — an array of `$null`s, which is truthy.)

**Never granted.** 73 of general-ledger-svc's 78 action constants, 41 of
financial-close-svc's 44 and 18 of treasury-svc's 20 were in no bundle, plus
REF-03's `FX_*`. Maker-side actions are now in `$BUNDLES`
(`GL_KERNEL_OPERATOR`, `COA_OPERATOR`, `CLOSE_OPERATIONS`,
`TREASURY_OPERATIONS`, `REF03_FX_OPERATOR`); the approval half (approve,
reject, certify, sign, seal, override, publish, authorize — 37 actions) is on a
new `ACC_CHECKER` role held only by the SoD approver, and the script verifies
the maker holds none of them. Fresh volume after the change: 697 grants
verified, 0 denied; a second run changes nothing.

## Resolved: schema-registry-svc worked only on one developer's machine
Two independent instances of the same shape, both invisible locally and both
fatal anywhere else.

**The grant.** Registration is gated on SCHEMA_PUBLISH, and
`seed-demo-rbac.ps1` never granted it. It worked on the development machine
because a hand-made bundle (`SRB` on role `SR_1255`) had been left in that
Postgres volume by some earlier ad-hoc seeding. On a fresh volume, in CI, or on
anyone else's machine, every registration was 403 and the console's form was
dead while the page rendered perfectly. A `SCHEMA_FULL` bundle is seeded now.

**The migration.** `deployments/init-db.sh` applied only `000001`. Every SELECT
this service makes names `compatibility_mode` and `owning_service`, which
`000002` adds — so on a volume initialised from that script the column did not
exist and every read and write failed. Applied by hand locally, so again
invisible. Both `000002` and `000003` are listed now.

Worth generalising: a feature that depends on state nobody scripted is
indistinguishable from a working feature until someone else runs it. Grep
`init-db.sh` against each service's migrations directory, and each service's
authorized actions against the seed's bundles.

## Resolved: the seed's own idempotency probe could not see a missing scope
`seed-demo-rbac.ps1` decides whether it has work to do by probing every action
-- but only on the LEGAL ENTITY. SCHEMA_PUBLISH was already granted there by the
stray bundle above, so the probe found nothing missing, skipped every bundle,
and never granted the PLATFORM scope that schema-registry-svc actually
authorizes against for an entity-less registration. It then reported success.

This is the same failure the script's header already describes one level down
(the old single-action early return), recurring one level up in the scope
dimension. The probe now covers both scopes.

## Resolved: json.Valid is not schema validation
schema-registry-svc accepted any well-formed JSON as an event contract, under an
error message that already claimed json_schema "must be a valid JSON object".
`123`, `"a string"`, `null`, `[]` and `{}` all passed.

The consequence is worse than untidiness: a first version stored as `123` can
never be evolved. The next registration runs the compatibility check, the stored
baseline fails to parse into a shape, and every future version of that event
answers 400 forever -- the registry accepted a value that permanently bricked
the contract it was recording. Validation is now one shared parse used by both
the write path and the compatibility checker (they each had their own copy of
the shape struct, which is how the two could ever disagree), with migration
000003 as the schema-level backstop.

## Resolved: the console reported a breaking schema change as a version race
`lib/api/client.ts` folds an error body into one human string from its
`error`/`field`/`message`/`detail` keys. schema-registry-svc answers a breaking
change with `{error, violations: [...]}`, and `violations` -- the strings naming
the exact field that broke -- were dropped before any caller saw them.

The console distinguishes this service's two different 409s by whether
violations are present, so with them gone EVERY breaking change was reported as
the other 409: "another registration claimed this version, re-read and
resubmit". The reader retried, got the same 409, and was told the same thing,
forever. `ApiError` now carries the parsed `body` alongside the folded message,
and callers needing a structured member read it directly rather than scraping it
back out of prose -- the same conclusion financial-close-svc's structured 422
reached.

Check any other service whose error body carries structured findings: the
folding is right for the great majority and destructive for exactly these.

## Resolved: jurisdiction-rules-svc had no grants, so its whole admin surface was dead
Recorded as an open gap when this service was hardened on 5 Aug -- "RBAC seeding
must grant JURISDICTION_* / JURISDICTION_RULE_* against that same [platform] id;
seed-demo-rbac.ps1 does not" -- and it stayed open. All five admin routes
(jurisdiction create/deactivate, rule create/transition/record-drift) were 403
for every principal, so nothing could register a jurisdiction, record a rule, or
mark legal drift through any client.

Unlike schema-registry-svc's identical gap, there was not even a stray hand-made
grant making it appear to work locally. A `JURISDICTION_FULL` bundle is seeded
now, on the platform scope -- jurisdictions are platform-wide reference data with
no legal entity of their own, and the service requires AUTHZ_PLATFORM_SCOPE_ID at
startup for exactly that reason.

That is now three services found with the same shape in one pass
(schema-registry, jurisdiction-rules, and schema-registry's migrations). The two
greps worth running against every remaining service: `init-db.sh` against each
service's `deployments/migrations/` directory, and each service's authorized
action strings against `seed-demo-rbac.ps1`'s bundles. Note that the action
strings are DERIVED for this service -- upper(resource + "_" + action) in
internal/authz -- so they have to be read off the handler's resource/action
pairs, not guessed from a naming convention.

## Clarified: deactivating a jurisdiction makes it stop resolving
Worth writing down because the console asserted the opposite and a live
assertion caught it.

`POST /v1/admin/jurisdictions/{id}/deactivate` clears active_flag and end-dates
the row -- no hard delete, per platform doctrine. But `GET /v1/jurisdictions/{id}`
is an ACTIVE-ONLY lookup and answers 404 afterwards. That is deliberate: the
service's own ErrJurisdictionNotFound is documented as "returned when the
jurisdiction_id does not exist OR IS INACTIVE. Callers (e.g.
tenant-entity-registry-svc) must reject the assignment fail-closed."

So the list endpoint and the lookup endpoint disagree on purpose: a deactivated
jurisdiction is still visible in `GET /v1/jurisdictions` -- which is what lets a
register explain a historical record -- while being unbindable and
unvalidatable everywhere else. Deactivation is therefore consequential rather
than cosmetic, and it affects records ALREADY bound to that jurisdiction, not
just new ones. The console now says so in both places it mentions deactivation;
a stale comment in lib/api/jurisdictions.ts had claimed an obligation "CAN be
bound to an inactive jurisdiction", which is backwards.

## Resolved: a full 17-service audit, and the three shapes it found
Run 17 Aug across every finished service. Recorded because the SHAPES recur and
the checks are cheap enough to repeat.

**1. Migrations in the repo that init-db.sh never applied.** Two more, after
schema-registry-svc's: secret-vault-integration-svc's `000002_add_data_
classification` and bank-reconciliation-svc's `000003_add_gl_cash_account_code`.
Both columns existed on the development volume because someone had applied them
by hand, so both services worked here and would have failed on a fresh volume.
The second is not cosmetic — without gl_cash_account_code, matching compares
magnitudes and a statement line of -500.00 reconciles cleanly against a journal
that moved 500.00 the other way.

**2. Migrations init-db.sh DOES list that this volume never ran.** A different
failure with the same symptom: init-db.sh only executes when the Postgres data
directory is empty, so anything added after the volume was created has silently
never run. governance-decision-log-svc was answering 503 `store_unavailable` on
every decision read — `column "workflow_instance_id" does not exist` — because
000004 had never been applied here. Nine migrations across four services were
missing on this volume. Reconciling is safe to re-run: apply every up migration
without ON_ERROR_STOP and let the already-applied ones fail on duplicate objects.

**3. A stale image is not visible in any test result.** Every service's image
was compared against its source. The heuristic to use is narrower than it first
appears: comparing image-created against last-commit time OVER-reports, because
an image built from a working-tree file before that file was committed is
content-identical and cache-hits to the same image. The authoritative check is a
cached `docker compose build` exiting 0 — if the context changed, it rebuilds.
Timestamps are a smoke alarm, not the answer.

Also confirmed clean in the same pass: every authorized action string across the
17 is granted by a seed bundle, every up migration has a down (financial-close-svc
was missing one), and all 17 are present in the console's service registry.

## Resolved: obligations-svc had no authorization and no tenant dimension
Two structural gaps in one service, both shipped deliberately and both stale by
the time they were found.

**No authorization at all.** Its config carried the comment "No AuthZServiceURL
field: admin writes do not call Authorization Service yet -- it doesn't exist.
Deliberate, documented deferral matching policy-svc's and
governance-decision-log-svc's precedent." Both halves had gone stale:
authorization-svc is live on :8089, fifteen other services call it, and both
services cited as precedent had since been wired to it. What the deferral left
behind was an OPEN WRITE SURFACE on a statutory compliance register -- anything
able to reach the port could raise an obligation, close one, or file against
one. Three actions now gate it (OBLIGATION_CREATE, OBLIGATION_STATUS_UPDATE,
FILING_REQUIREMENT_CREATE), one per route rather than a blanket write
permission, because closing an obligation and raising one are different
authorities.

**No tenant dimension.** Not a missing filter -- a missing concept. There was no
tenant_id column, so every read returned every tenant's obligations. The
sharpest edge was the dedup key: obligation_code carried a GLOBAL unique index
and creation is idempotent on it (`ON CONFLICT DO NOTHING`, then look up and
return the existing row). A second tenant registering an ordinary code --
"VAT-Q1-2026" -- did not create their obligation. They were handed the FIRST
tenant's, with that tenant's legal entity, due date and source reference, as a
200. One tenant's compliance register answering with another's record, through
the documented happy path. Migration 000002 adds tenant_id to both tables, FORCE
row-level security, and re-scopes the unique index to (tenant_id,
obligation_code).

Also closed: created_by_principal_id was written from the request body (the
record of who raised a statutory obligation, self-declared); the status
transition read and wrote in two statements with no lock, so two concurrent
closes could both pass the state-machine check and the second overwrote
closed_at; the register was unbounded; no body size cap or unknown-field
rejection; Kafka BatchTimeout at the 1s default.

## Resolved: obligations-svc does not verify the legal entity belongs to the caller's tenant
Found by the live suite for the pass above, deliberately left open at the time,
and since closed in `01e87756` ("complete Doc 03 §8.5").

Authorization was scoped to the obligation's legal_entity_id, and tenancy was
scoped by X-Tenant-Id, but nothing checked that the two agreed. A principal
holding OBLIGATION_CREATE on legal entity X could therefore write an obligation
referencing X into ANY tenant, simply by changing the header -- the row landed in
the caller's own tenant and was invisible to the entity's real tenant, so this
was a write-side integrity gap rather than a read leak.

Fixed exactly as prescribed: `internal/registry/client.go` validates
legal_entity_id against tenant-entity-registry-svc's `GET
/v1/entities/{id}/status`, mirroring the existing jurisdiction_id validator
(fail-closed on any error; another tenant's entity reads as 404, identical to a
missing one). Wired into both obligation-creation paths via `checkEntity`
(`handler.go`, `completion_handler.go`), returns 422 `legal_entity_not_found`.
`main.go` requires `TENANT_REGISTRY_URL` outside local/dev -- startup fails
rather than silently falling back to the no-op checker. Covered by
`completion_handler_test.go` ("unknown or other tenant's entity" -> 422) and
`registry/client_test.go`.

Still worth checking whether other entity-scoped services have the same
hole -- the pattern of "authorize on the entity, scope rows by the tenant,
never reconcile the two" is not specific to this service.

## Open: applicability_decisions has no tenant dimension
Noticed while merging origin/main, which added the table and its store
independently of the tenant-scoping pass above. Not introduced by that merge and
not changed by it -- redesigning another branch's table is not a merge's job.

applicability_decisions carries no tenant_id, so it is not covered by the
row-level security that migration 000003 installs on obligations and
filing_requirements, and internal/store/applicability_store.go names no tenant in
any of its three statements. The table is reachable only through an
obligation_id, which IS tenant-scoped -- but the applicability queries do not
join back to obligations, so an obligation_id belonging to another tenant
returns that tenant's applicability decisions, including the facts_used payload
and who decided.

Note the store never touches the obligations table itself, so FORCE ROW LEVEL
SECURITY does not break it: the foreign-key check runs as the table owner with
row security off. The feature works; it is the isolation that is missing.

The fix mirrors the obligations pass: add tenant_id, backfill from the parent
obligation, FORCE RLS with a WITH CHECK policy, and route the queries through
withTenantTx.

## Resolved: delegated-authority-svc let a caller delegate someone else's authority to themselves
Closed 18 Aug 2026, with migration 000002 and a caller/delegator binding in the
handler. Found by reading the create path, not by any test -- the service's own
test suite passed throughout, because every test named a delegator the caller
was entitled to name.

CreateDelegation ran two authorization checks and neither was the one that
mattered. It confirmed the CALLER held DELEGATION_CREATE on the legal entity,
then confirmed the DELEGATOR held the action_type being delegated -- the
platform's documented invariant, "delegated authority must never exceed the
delegator's own authority." What it never asked was whether the caller had any
relationship to the delegator at all. delegator_principal_id was a field in the
request body, and it was believed.

So any principal holding DELEGATION_CREATE could post a body naming a colleague
as delegator and themselves as delegate, and receive a 201. Both checks pass:
they may create delegations, and the colleague really does hold the action. The
invariant nobody had written down is that a principal may only give away
authority that is theirs to give. The result was a general-purpose privilege
escalation reachable through the documented happy path -- take any authority
held by anyone on an entity you can create delegations on.

The service's own doc comment made this harder to see rather than easier. It
said the delegator's authority was checked "rather than trusted from the request
body," which is true of the AUTHORITY and false of the IDENTITY, and reads as
though the body had been dealt with.

Closed in three parts:
  - The delegator must be the caller, unless the caller holds the new
    DELEGATION_ADMINISTER action on the entity. A separate action rather than a
    wider reading of DELEGATION_CREATE, because the two are different powers:
    one hands away authority you hold, the other moves authority between other
    people.
  - Even WITH DELEGATION_ADMINISTER, a delegation created for another principal
    may not name its creator as the delegate. Administering delegations between
    other people is legitimate; being the beneficiary of one you created is the
    same escalation by a longer route.
  - delegator and delegate must differ, enforced in the handler and as a NOT
    VALID CHECK.

DELEGATION_ADMINISTER is deliberately NOT in the demo RBAC bundle. Granting it
alongside DELEGATION_CREATE would restore the escalation for the demo principal
and make the fix untestable from the console.

## Resolved: delegated-authority-svc returned the whole tenant's register to an unauthorized reader
Closed in the same pass. Identical in shape to the notification-svc read gap,
and worth grepping for a third time.

ListDelegations authorized DELEGATION_VIEW only when the caller supplied a
legal_entity_id. Omitting it -- the shorter, easier request -- skipped
authorization entirely and returned every delegation in the tenant to a
principal holding no grant at all: who may act for whom, on what action, until
when. On this particular register that map IS the security model, so the
unauthenticated view was strictly more valuable to an attacker than any single
delegation.

A read is now scoped one of two ways and there is no third: with a legal entity
the caller needs DELEGATION_VIEW on it; without one the answer is restricted to
delegations the caller is personally party to. Asking after another principal's
delegations without an entity scope is 403 rather than silently narrowed,
because "you may not ask" and "there are none" are different answers and only
one of them is reassuring.

## Resolved: delegated-authority-svc had never run on this machine
Found while bringing the service up to verify the above, 18 Aug 2026.

The service is in docker-compose.yml and its database is in init-db.sh, and it
still crash-looped on startup with `database "delegated_authority" does not
exist`. init-db.sh runs ONLY when the Postgres volume is initialised empty, and
this database was added to the script after the development volume was created,
so the script had never created it here.

This is the fourth instance of the "works only on this machine" shape and the
first in the opposite direction -- not state applied by hand that was never
scripted, but state scripted that was never applied. It also explains why the
missing RBAC bundle below went unnoticed: the service was never up to return
the 403s.

Worth running against every service that is in compose but has never been
observed running, not just the ones with a console page.

## Resolved: delegated-authority-svc had no RBAC bundle at all
Closed in the same pass by adding DELEGATION_FULL (DELEGATION_CREATE,
DELEGATION_VIEW, DELEGATION_REVOKE) to seed-demo-rbac.ps1.

Nothing had ever granted a DELEGATION_* action, so every one of the service's
four routes would have answered 403 to every principal. The service has enforced
authorization since it was written; the grants simply did not exist. Same shape
as jurisdiction-rules-svc, whose admin surface had been 403 for twelve days for
the same reason -- the third time this has been found, and the reason
seed-demo-rbac.ps1 now reports missing actions before it starts.

## Resolved: delegated-authority-svc's row-level security applied to no query
Closed by migration 000002. 000001 ran ENABLE ROW LEVEL SECURITY and wrote a
tenant isolation policy; Postgres exempts a table's owner from row-level
security unless the table is FORCE, and these services connect as the owner, so
the policy had never applied to a single statement.

Isolation did not rest on it -- pg_store.go carries an explicit tenant_id
predicate on every statement, including the expiry sweep -- but a policy that
silently does nothing reads as a control that is present, and on a register of
who may act for whom that is the control an auditor would point at. 000002 adds
FORCE, an explicit WITH CHECK, and NOT VALID invariants for the status
vocabulary and the terminal-state evidence (a REVOKED row must carry who
revoked it and when; an EXPIRED row must carry expired_at).

## Open: nothing consumes delegation grants
Noticed while wiring the console, 18 Aug 2026. Not a defect introduced by that
pass, and not closed by it.

delegated-authority-svc records delegations and publishes authority.delegated /
authority.revoked / authority.expired. No service reads the register when making
an authorization decision: authorization-svc does not call it, and a grep for
consumers finds only identity-context-svc, which has a DELEGATED_AUTHORITY_URL
in its config and an InvalidationReasonDelegationRevoked enum value -- an
intention, not a call site.

So a delegation is currently a governed, audited RECORD that one principal may
act for another, and not a mechanism that lets them. Every escalation described
above is therefore a write-integrity and audit-integrity problem today rather
than a live privilege bypass -- which is the reason to close it now, before
something starts honouring these rows and turns a forged record into real
authority retroactively.

## Resolved: document-vault-svc authorized nothing, on any route
Closed 18 Aug 2026. Found by reading the service, not by any test — its own
suite of 25 tests passed throughout, because not one of them asked whether a
caller was allowed to do what it was doing.

There was no authorization of any kind: no authz client, no AUTHZ_SERVICE_URL,
no check. Every route answered anything that could reach the port, including
GET /v1/documents/{id}/content, which returns the document bytes — on a service
whose own schema classifies its contents PUBLIC / INTERNAL / CONFIDENTIAL /
RESTRICTED, and which financial-close-svc already uses to store close evidence.

Five actions gate it now, and the splits are deliberate:
  - DOCUMENT_CREATE, DOCUMENT_VERSION_CREATE — filing and amending.
  - DOCUMENT_READ vs DOCUMENT_DOWNLOAD — knowing a document exists and reading
    its bytes are different disclosures. The access log has recorded them as
    different access types (METADATA / DOWNLOAD) since the schema was written;
    authorization now agrees with the audit trail.
  - DOCUMENT_ACCESS_LOG_READ — the log says who read what and when. It is the
    record an investigator consults, and it should not fall out of ordinary read
    access to the document.

## Resolved: document-vault-svc's tenant filter switched itself off when omitted
Closed in the same pass, and this is the more dangerous half of the above.

The store's predicate was `($2::uuid IS NULL OR tenant_id = $2::uuid)`, with the
tenant supplied by a helper that returned nil when the request carried no
X-Tenant-Id. A NULL there makes the first disjunct TRUE for every row, so the
filter did not merely fail to narrow — it disabled itself. Combined with the
absence of authorization, a request with NO headers at all could read and
download any document belonging to any tenant.

It was documented rather than hidden, which is what makes it worth recording.
FindDocumentByID's doc comment read: "An empty tenant in context (e.g. a
not-yet-migrated caller) falls back to unscoped lookup — tightening that further
requires making the header mandatory platform-wide." That is an accurate
description of a cross-tenant read on a vault holding RESTRICTED content,
written as a compatibility note.

A missing tenant is now 401. The store's helper returns an error rather than an
empty string, so "no tenant" can no longer mean "all tenants" anywhere
downstream, and migration 000002 adds the row-level security that had never
existed on any of the three tables — not even the ENABLE-without-FORCE the rest
of the estate had to be corrected for.

## Resolved: document-vault-svc recorded readers as "unknown", and let them pick a name
Closed in the same pass.

actorFromHeader was three defects in nine lines. It read X-Actor-Principal-ID
FIRST — a header nothing in this platform sets and anything may send — taking
precedence over the X-Principal-Id the gateway verifies, so a caller could
attribute their own download to a colleague. Failing both, it returned the
literal string "unknown".

That last one matters most, because the access log is not a convenience: it is
the append-only record that answers "who downloaded this RESTRICTED document".
An unidentified caller was not refused; it was RECORDED, and the log could
answer "unknown" while reading as though it had answered.

The forgeable header is ignored, an unidentified caller is 401 before any access
is recorded, and 000002 adds NOT VALID CHECK constraints refusing '' and
'unknown' as a principal on all three tables. NOT VALID because existing rows
are the true record of what the service did, and a migration must not rewrite an
audit trail to make a constraint pass.

## Resolved: document-vault-svc had no way to list documents
Closed by adding GET /v1/documents. Six routes existed and every one of them
required a document_id the caller already had, so the vault could be written to
and read from but never browsed. That is why it had no console page: there was
nothing to put on one.

legal_entity_id is required on the new route rather than optional, because this
service authorizes per legal entity — a register spanning every entity in the
tenant would have no single scope to authorize against, and defaulting to "all
entities the tenant owns" is exactly how the unscoped reads elsewhere in this
platform came about.

## Open: a register read is not recorded in the access log
Noticed while writing the live suite for the pass above, and deliberately not
changed.

000001's comment states the doctrine: "Every read of a document's metadata or
bytes appends a row here". GET /{id} and /{id}/content honour it. The new
GET /v1/documents does not — it returns metadata for many documents and records
nothing, so the log understates who has seen what.

Recording one row per document per list call would make the log unreadable for
its actual purpose, and a "LIST" access type covering a result set is a schema
decision rather than a bug fix, so it is left open. Worth settling before anyone
relies on the access log being a complete account of metadata disclosure — today
it is a complete account of DOWNLOADS and of single-document reads only.

## Open: retention_policy is a label, not an engine
Pre-existing, recorded while wiring the console. documents.retention_policy is a
named string this service stores and nothing enforces: no purge is scheduled by
it, and no delete is blocked by it — there is no delete route at all.
ErrRetentionActive is defined in the domain and never returned. A document
marked for a seven-year hold is not held by anything in this vault; the label
records an intention that some other system would have to honour.

## Resolved: event_id collision across 21 services' Kafka publishers
Found while standardizing event envelopes to Doc 03 §19 (2026-08-19).
21 services (contract-lifecycle-svc, filing-tracker-svc, plus 19 more:
ai-governance-svc, capability-registry-svc, clause-template-svc,
commercial-account-svc, compliance-status-svc, corporate-actions-svc,
corporate-tax-svc, counterparty-management-svc, exception-escalation-svc,
filing-preparation-svc, kill-switch-registry-svc, metric-registry-svc,
obligation-tracking-svc, retention-registry-svc, source-authority-svc,
tax-determination-svc, tax-rules-svc, vat-gst-svc, withholding-tax-svc) all
copy-pasted the same event-ID pattern from an early scaffold:
`EventID: "evt-" + eventType + "-" + <someID>`. This is deterministic, not
unique — every repeat occurrence of the same event type on the same
aggregate (e.g. a contract updated twice, a filing requirement edited
twice) produces the IDENTICAL event_id. Any consumer deduplicating via
`INSERT ... ON CONFLICT (event_id) DO NOTHING` — the exact pattern this
platform's own evidence/history consumers (audit-event-store-svc,
workflow-history-svc) use — would silently drop the second, real event as
if it were a broker redelivery of the first, not a new fact.

Fixed in all 21 services: `EventID: "evt-" + uuid.New().String()`, a fresh
UUID per publish call. contract-lifecycle-svc and filing-tracker-svc got a
fuller envelope rewrite (event_version, correlation_id, legal_entity_id,
actor_id added, per Doc 03 §19) with regression tests proving two real
events now get distinct IDs; the other 19 got the same event_id fix as a
standalone, minimal, mechanically-verified change (build+vet+test clean
on every one) without the broader envelope rewrite, which still needs
doing per service the same way the six Doc 03 §3.7 mandatory cases were.

## Open: commercial-account-svc's outbox-relayed events carry no actor/correlation
While standardizing this service's event envelope (2026-08-19), the 6
direct handler-published events (commercial_account.created,
membership.created/deactivated, commercial_subscription.plan_changed/
status_changed/billing_source_transferred) all got real actor_id and
correlation_id, sourced from each handler's own requirePrincipal() call
and X-Correlation-ID header.

commercial_subscription.created is different: it's published via the
transactional-outbox Relay (internal/outbox), not a direct handler call,
and `outbox_events` has no actor_id/correlation_id column — only
aggregate_type, aggregate_id, event_type, payload, tenant_id. The relayed
event's envelope genuinely has neither to give, so PublishForOutbox (the
adapter internal/outbox calls) leaves both empty rather than fabricating
them.

The real data exists — domain.CommercialSubscription already carries
CreatedByPrincipalID at the moment outbox.Insert is called inside
CreateSubscription's transaction (internal/store/subscription_store.go) —
it just isn't threaded onto the outbox row. Closing this needs a small
schema change (add actor_id/correlation_id columns to outbox_events) plus
threading them through outbox.Event → the stored row → the Relay's
publish call. Deliberately not done in this pass to keep the outbox
pattern's own correctness (the actual point of today's change) isolated
from a schema migration.

## Resolved (2026-08-25): the ForwardAuth endpoint refused every write on the platform

`gateway-auth-svc`'s router applied the canonical input-contract middleware to
all its own routes, including `/verify` — the endpoint Traefik's ForwardAuth
calls. Traefik replays the client's original method there, so any
POST/PUT/PATCH/DELETE arrived as a material write and was validated against the
envelope in the default `write-strict` mode. Tenant and actor are exactly what
that endpoint *derives from the signed token*, so they were absent by
construction, and every state-changing request on the platform was refused
`401 envelope_incomplete` (`missing=[tenant_id actor_subject_id request_id
correlation_id source_channel]`) before its JWT was ever parsed. Reads passed,
because `write-strict` admits them — which is why nothing looked broken.

The only header set that could have satisfied it was one the client spoofed,
i.e. precisely what the gateway exists to prevent. This also inverted
ZS-API-001 §5's mandated pipeline order: "tenant/residency and authorization
checks occur before... idempotency and concurrency are evaluated before side
effects."

Nothing caught it because every test in `internal/handler` called
`Handler.Verify` directly, bypassing the middleware, and all of them used GET.

Fixed by adding a declared `ExemptPaths` to `Policy` (generated per service from
`EXEMPT_PATHS` in `rollout.sh`, so it survives regeneration) and exempting
`/verify`. The router moved into `internal/router` so the real middleware stack
is testable, and `router_wiring_test.go` covers all five methods. Verified the
test fails without the exemption.

## Resolved (2026-08-25): the tenant registry could not be bootstrapped

`rollout.sh` listed `tenant-entity-registry-svc` as entity-scoped, giving it
`LegalEntityID: RequiredOnWrite`. It was on that list because
`internal/domain` carries `legal_entity_id` — but it carries it as *output*.
This is the service that issues legal entity IDs, so `POST /v1/tenants` (which
creates the tenant an entity would hang from) and `POST /v1/entities` (which
mints the identifier itself) could never name one, and neither could
`/v1/workspaces`, `/v1/residency-policies` or `/v1/entity-hierarchies`.

The entity-scoped routes it does expose all take the entity from the path, where
the handler already validates it against the tenant, so the header added nothing
even where it was satisfiable.

Fixed by removing it from `ENTITY_SCOPED`, with the rule recorded there: a
service is entity-scoped when it *consumes* an entity identifier, never when it
is the authority that issues one. Guarded by
`internal/envelope/contract_test.go`, which fails if it is put back.

This matches the position the deployment already took — `AUTHZ_PLATFORM_SCOPE_ID`
exists in compose precisely because "ProvisionTenant is the one mutation with no
tenant to scope to".

## Resolved (2026-08-25): the context resolver rejected every newly provisioned tenant

`envelope.Resolver.tenantOperable` allow-listed lifecycle values
`ACTIVE`, `PROVISIONED`, `LIVE`. `PROVISIONED` and `LIVE` do not exist anywhere
in the registry. The real enum is
`ONBOARDING | ACTIVE | SUSPENDED | OFFBOARDING`, and `ProvisionTenant` writes
`status=ACTIVE, lifecycle=ONBOARDING` — which was not on the list.

Every tenant this platform provisions would therefore have failed context
resolution, including on `POST /v1/tenants/{id}/lifecycle`, the only call that
could move it out of `ONBOARDING`. A deadlock, latent only because nothing
called the resolver (see below).

Fixed to the registry's actual enum, with `ONBOARDING` operable. See the
divergence recorded below — this is not what the new doc set specifies.

## Resolved (2026-08-25): envelope.Resolver was dead code

`services/_contract/envelope/resolver.go` — 298 lines implementing the
server-resolved half of the input contract, with tenant-operability checks,
cross-tenant entity refusal and conflict recording — was vendored into 86
services and called by none. Every service took the caller's
`X-Jurisdiction-Context` at face value, and nothing anywhere checked whether a
tenant was permitted to transact.

Wired into `gateway-auth-svc` as GOV-01 context resolution
(`internal/tenantctx`), which is where ZS-SVC-A-001 §4 puts it: "resolve the
trusted tenant and operating context for every request... before business
processing begins", owning "TenantContextResolution, TenantRoutingHint cache"
and explicitly not the tenant master.

Implements GOV-01's degradation contract literally — "ambiguous or unresolved
tenant => deny; stale context may be read only within bounded TTL for
non-material reads; no fallback to global/default tenant":

- registry says no (unknown/suspended tenant, cross-tenant entity) -> 403,
  `X-Tenant-Context: denied`, not cached
- registry unreachable on a write -> 503, `X-Tenant-Context: unresolved`
- registry unreachable on a read -> bounded-stale cache entry, or 503 if cold
- resolved -> `X-Jurisdiction-Context`, `X-Timezone`,
  `X-Residency-Policy-Id` forwarded as server-resolved context

Gated on `TENANT_REGISTRY_URL`; unset disables resolution entirely, matching how
carta-svc and siem-integration-svc are already made optional here. The new
headers were added to the ForwardAuth `authResponseHeaders` list — Traefik
silently drops any header not named there.

## Open: tenant lifecycle vocabulary diverges from the new canonical doc set

`internal/domain/enums.go` documents its values as "verbatim from
`docs/architecture/04-data-model.md` §05.1" — the *old* six-document series. The
44-document register uploaded 2026-08-25 renames them. ZS-SVC-I-001 ORG-02
specifies:

    Provisioning -> Active -> Suspended -> Terminating -> Terminated

against the code's:

    ONBOARDING | ACTIVE | SUSPENDED | OFFBOARDING

Also unimplemented from ORG-02: `FailedProvisioning` (its stated degradation
state for partial provisioning), and the named commands `CreateTenant`,
`ActivateTenant`, `SuspendTenant`, `ResumeTenant`, `InitiateTermination`,
`CompleteTermination` — the code has one generic lifecycle-transition endpoint
instead.

Not a code defect on its own; it is an unreconciled rename between doc
generations, and it should be settled before anything else binds to these
values.

## Open: ONBOARDING is treated as operable, which ORG-02 says it should not be

Deliberate divergence, recorded so it is not mistaken for conformance.

ZS-SVC-I-001 ORG-02 states "never expose partially isolated tenant as Active"
and its minimum acceptance includes "partially provisioned tenant not active".
Read strictly, a tenant in `Provisioning`/`ONBOARDING` should not transact.

The doc-aligned design has `ActivateTenant` as a platform-scoped admin command
on a separate privileged surface — ZS-API-001 §3 requires privileged
cross-tenant operations to live under `/admin/v1/` and be "isolated from tenant
public surface" — which would not pass through tenant-context resolution at all.

No such admin surface exists. Every registry route is on the tenant surface, so
refusing `ONBOARDING` at the gateway would refuse the activation call itself and
deadlock every new tenant. `ONBOARDING` is therefore operable today.

To close: build the privileged admin surface, move the lifecycle commands onto
it, then set `ONBOARDING`/`Provisioning` non-operable in
`envelope.tenantOperable`. Both halves have to land together — flipping the
resolver first reintroduces the deadlock.

## Resolved (2026-08-25): tenant-entity-registry-svc's HTTP layer had no tests

`internal/handler` was at 0.0% statement coverage — no test file existed at all,
for any of its 27 routes. The cause was structural rather than neglect:
`handler.New` took the concrete `*registry.Service` while the interface it
actually stored was unexported, so the only way to reach a handler from a test
was to construct a real service over a real store. Nothing about the HTTP layer
was verifiable in isolation.

The interface is now exported as `handler.Service` and `New` takes it.
`*registry.Service` satisfies it unchanged, so production wiring in
`cmd/server/main.go` is untouched.

`internal/handler/handler_test.go` covers the layer at 99.6%, pinning the things
the HTTP layer alone decides:

- the route table — every declared method+path reaches its handler, which is
  what catches a route registered on the wrong verb;
- each route's success status (201 create / 200 read / 204 command), and that
  204 replies carry no body;
- the whole `writeErr` sentinel-to-status map, including the pair most often
  collapsed (`ErrUnauthenticated` 401 vs `ErrUnauthorized` 403) and the two that
  share 409 for different reasons, plus that an unmapped error becomes a generic
  500 rather than leaking driver text;
- the URL parameter each handler extracts. This is the failure a copied handler
  body produces silently: reading `{entityID}` where the route declares
  `{tenantID}` yields an empty string, not an error, so the handler appears to
  work and operates on nothing;
- `end_date` on the two end-dating routes — required, RFC3339 only. Defaulting a
  missing value to "now" would close a record the caller meant to keep;
- correlation-id propagation, including that the transition endpoints take it
  from the header and overwrite whatever the body claimed.

Verified by mutation: pointing `ListEntities` at the wrong chi parameter and
remapping `ErrUnauthenticated` to 403 each fail with the message naming the
defect.

## Resolved (2026-08-25): workspaces were create-only, so a misclassification was permanent

`workspaces` had `CreateWorkspace`, `GetWorkspaceByID` and
`ListWorkspacesByTenant` and nothing else — no update, no status change. The
table has carried `updated_at` and `updated_by_principal_id` since
`000005_add_workspaces.up.sql`, and no write path ever set either, which is what
identified this as an omission rather than deliberate immutability.

The practical consequence was `billing_classification`. It decides whether a
workspace may ever produce a live charge, doc7 §T requires it on every
workspace, and a workspace created under the wrong class stayed wrong for the
rest of its life — the only remedy being to abandon it and create another,
orphaning everything already recorded against it.

Added, mirroring the entity paths rather than inventing a second idiom:

- `PATCH /v1/workspaces/{workspaceID}` — name, business unit, billing
  classification, billing source, commercial account. `tenant_id` and
  `legal_entity_id` are deliberately not patchable: they are the workspace's
  position in the tenant hierarchy, and moving it would silently re-attribute
  everything already booked against it.
- `POST /v1/workspaces/{workspaceID}/status` — archive and restore, applied as
  one CTE-guarded `UPDATE` against the allowed prior states, so the
  state-machine check and the write cannot straddle a concurrent transition.
  Unlike `TransitionEntityStatus` it returns the prior status, which the CTE
  already holds, so `workspace.status.changed` can name what the workspace moved
  away from instead of emitting an empty `previous_status`.
- `ValidWorkspaceStatusTransitions`, with archiving reversible. Archiving hides
  a workspace but deletes nothing, so an accidental archive has to be
  recoverable; making `ARCHIVED` terminal would make a misclick permanent.
  `ARCHIVED -> ARCHIVED` is not declared, so a repeated archive is refused
  rather than silently re-stamping the audit columns with a no-op.
- `workspace.updated` carries the commercial fields, not just the id.
  commercial-account-svc is in a different plane (doc7 §3), so it has to be told
  the new classification rather than having to come back and ask.
- `ValidBillingSources`. The create path defaulted an empty `billing_source` to
  `NONE` but never validated a non-empty one, so an unrecognised value reached
  the `VARCHAR(50)` column and would later read back as though it meant
  something. Now gated on both create and update.
- `commercial_account_id` is validated as a UUID at the service boundary. It is
  a `UUID` column, so a malformed value previously reached the driver and
  surfaced as an unmapped 500 rather than a 400 naming the field.

Store coverage for both statements is in `pg_store_test.go`, including
cross-tenant refusal and the prior-state guard touching nothing when it does not
match. Those run against Postgres in CI; they skip locally, so the two SQL
statements are CI-verified rather than developer-verified.

## Open: tenant-entity-registry-svc still has no admin surface or tenant listing

Recorded together because they are the same missing thing.

There is no `GET /v1/tenants`. A tenant can only be fetched by id, so the
console shows the caller's own tenant and nothing else. Cross-tenant listing is
exactly the privileged operation ZS-API-001 §3 puts under `/admin/v1/`, so
adding it to the tenant surface would be the wrong fix — it belongs on the
admin surface that does not yet exist, alongside the lifecycle commands, per the
`ONBOARDING` entry above.

Also still open for this service:

- `internal/store` is at 0.0% coverage locally by construction — every test
  there is `TEST_DATABASE_URL`-guarded and skips without Postgres. CI supplies
  it (`ci.yml` lists this service, and it has its own store-isolation step), so
  the SQL is covered there and nowhere else. A local `go test ./...` reporting
  `ok` for that package means "skipped", not "verified".
- `internal/middleware`, `internal/authz`, `internal/jurisdiction`,
  `internal/classification` and `internal/config` remain at 0.0%.
  `middleware.Identity` is the component that establishes the verified tenant
  and principal every other guarantee in the service rests on.
- The lifecycle vocabulary divergence and `FailedProvisioning` remain as
  recorded above; nothing here renames an enum value.

## Resolved: authorization-svc's delegated-access layer granted nothing
POST /v1/authorize documents four evaluation layers, and the second —
delegated access — resolved an empty action set on every request, on every
deployment where row security actually binds. PgStore.FindDelegatedActions read
delegated_authorities on the bare pool, outside both withRLS and
withPlatformScope, while migration 000006 had given that table a policy with no
app.platform_scope hatch. A connection that installs neither setting matches no
rows: current_setting returns NULL, the policy's NULLIF of it is NULL, and
tenant_id = NULL is NULL, never true.

It failed CLOSED, which is why nothing surfaced: a delegate was denied with
basis no_grant, indistinguishable from having no delegation at all. Measured on
PostgreSQL 16.15 as a NOSUPERUSER NOBYPASSRLS role with one ACTIVE, in-date,
correctly-tenanted delegation present — 0 rows with neither setting, 1 with
app.tenant_id installed, 0 with platform scope alone.

Two independent fixes, each proven load-bearing by removing it and watching one
specific subtest fail: routing the query through withRLS/withPlatformScope
fixes the tenant-supplied path, and migration 000008's platform-scope hatch
(USING only, never WITH CHECK) fixes the tenantless path. 000006's stated
reason for omitting the hatch, that "FindDelegatedActions is reached from
/v1/authorize which resolves one", was simply false.

Which of the two is load-bearing today, stated exactly: the canonical
input-contract middleware defaults to write-strict and treats tenant_id as
unconditionally mandatory, so a tenantless POST /v1/authorize is refused 401
before the handler runs. The routing fix is therefore the one that restores
delegated access for callers that get through. The hatch covers observe mode —
a documented migration state in which the branch is reachable — and keeps the
store's documented "an empty tenant evaluates across tenants" contract from
being silently false, which is how this defect survived review in the first
place.

Worth generalising, because this is the second time it has bitten this platform
(obligations-svc had nine pool-direct queries): a store method that reaches
s.pool instead of the tenant-scoped helper is not a style problem on a table
with FORCE ROW LEVEL SECURITY. It returns zero rows, and whether that reads as
an outage or as a silent absence of permission depends entirely on what the
caller does with an empty result. Here it read as "correctly denied".

And the reason no test caught it: the store suite connected only as the
migration user, which on the local stack is a superuser, and a superuser
bypasses row security unconditionally. Every isolation assertion in that suite
was vacuous. internal/store/rls_delegation_test.go now runs through a
purpose-created ordinary role and asserts its own non-superuser status before
asserting anything else, so a misconfigured instance fails loudly rather than
passing for the wrong reason.

## Resolved (2026-09-09): /v1/authorize refuses most of its callers on the canonical input contract
Found while verifying the delegation fix end-to-end, and pre-existing rather
than caused by it. Fixed 2026-09-09 — see the resolution at the end of this
entry, which also corrects the reasoning that had ruled the cheap fix out.

authorization-svc mounts the canonical input-contract middleware ahead of every
route. ZS_ENVELOPE_ENFORCEMENT defaults to write-strict and nothing in
deployments/ sets it, so POST /v1/authorize counts as a material state change
and requires X-Tenant-Id, X-Principal-Id, X-Legal-Entity-Id, X-Request-Id,
X-Source-Channel and Idempotency-Key. tenant_id and actor_subject_id are
unconditionally mandatory and deliberately not expressible per service — Policy
covers only the conditional §4 fields.

Measured against the running container, sending exactly what each client sends:

  obligations-svc's authz client        (Content-Type, X-Correlation-ID)  401
  jurisdiction-rules-svc's authz client (Content-Type)                    401
  policy-svc's authz client             (full envelope)                   200

A sweep of every non-test Go file that builds a request to /v1/authorize gives
22 conformant clients and 75 that are not. Those clients fail closed on a
non-200 — which was the right fix when it was made — so the visible effect is
that the writes they guard are denied, and the reason reported is an
authorization failure rather than a missing header.

Two candidate fixes, both decisions rather than cleanups:

  * Relax authorization-svc's own ServicePolicy: a MaterialWrite override so
    /v1/authorize is not classed as a material write, which is the case
    Policy.MaterialWrite's own doc comment describes ("a search or evaluate
    endpoint"). Against it: this endpoint does write the decision artifact, and
    relaxing a control on the platform's authorization path is a contract
    decision.
  * Migrate the 75 clients. Doctrinally correct, and 75 services of edits.

Checked, and the answer is no, on three independent grounds.

  1. Service-to-service authz calls never traverse the gateway. All 99
     AUTHZ_SERVICE_URL values in deployments/ dial authorization-svc:8089 (or
     :80) directly. The gateway-auth ForwardAuth middleware is attached to
     Traefik routers — north-south browser traffic — not to east-west service
     calls.
  2. Even on the gateway path it would cover only 4 of the 6 fields. The
     middleware's authResponseHeaders lists X-Principal-Id, X-Tenant-Id,
     X-Legal-Entity-Id, X-Correlation-Id, X-Jurisdiction-Context, X-Timezone,
     X-Residency-Policy-Id and X-Tenant-Context-Stale. X-Request-Id,
     X-Source-Channel and Idempotency-Key are absent, and gateway-auth-svc's
     /verify sets none of them — those three come from the original client,
     which is the console. A service calling another service has no such
     origin.
  3. The local Traefik config carries no auth middleware at all.
     traefik-dynamic/all-services.yml gives svc-authorization-svc only a
     stripPrefix, and says so itself: "LOCAL DEVELOPMENT ONLY. These routes
     carry NO gateway-auth middleware, so every service is reachable
     unauthenticated through this port."

So the 401s are real and nothing upstream fills the gap. The choice between the
two fixes above is unchanged by the investigation.

Related, and the reason this was found: the tenantless branch of
resolveTenantScope, the store's `$3 = ''` fallbacks and migration 000008's
platform-scope hatch all exist for callers that reach the handler without a
tenant. While this middleware is at write-strict, no such caller reaches the
handler over HTTP. Those paths are not dead — observe mode reaches them, and
the store documents the contract — but they are not the live path, and the
comments that said otherwise have been corrected.

### Resolved — and the argument above contains a mistake

Fixed by the first of the two candidates, a MaterialWrite override, which the
2026-09-08 pass had recorded as measured not to work. That conclusion was an
inference from the violation list — four of the six missing fields are the
unconditional set, so relaxing the two conditional ones "still leaves a 401" —
and it is wrong, because MaterialWrite does not only select which conditional
fields Validate demands. Middleware gates refusal on it too:

    if err := policy.Validate(e, r); err != nil {
        if enforced(mode, policy.materialWrite(r)) { writeViolation(w, err); return }
        ...
    }
    func enforced(mode Mode, isWrite bool) bool {
        switch mode {
        case ModeStrict:      return true
        case ModeWriteStrict: return isWrite     // non-writes are not enforced
        default:              return false
        }
    }

Under write-strict a request classified as a non-write is admitted whatever
Validate found, so the override never had to satisfy the unconditional five.

POST /v1/authorize is the right thing to classify that way. It appends to
access_decision_log, which is what the "it does write the decision artifact"
objection above was about — but that row is the audit record OF the question,
not business state, and replay protection is backwards for it: two identical
questions must produce two rows. Policy.MaterialWrite's own doc comment names
the case ("a search or evaluate endpoint").

Implemented as handler.EnvelopePolicy / handler.MaterialWrite in
services/authorization-svc/internal/handler/envelope_policy.go, wired in that
service's main.go. Deliberately not in internal/envelope/contract.go, which
_contract/rollout.sh regenerates, and not in main.go, so the tests exercise the
policy rather than a copy of it.

The relaxation reaches one route, measured rather than asserted:

  POST /v1/authorize, obligations-svc's exact headers   401 -> 200 GRANTED
  POST /v1/authorize, no headers at all                 401 -> 200 GRANTED
  POST /v1/authorize, full envelope                     200 -> 200, unflagged
  POST /v1/authorize, action not held                   DENIED no_grant
  all 12 /v1/admin/* writes, no envelope                401 -> 401
  GET /v1/admin/roles, tenant + principal               200 -> 200

An admitted violation is not silent: the response carries
X-Envelope-Contract: violated and the reporter logs WARN with the missing
fields, so the remaining migration is a generated list rather than a sweep.

It is also not a permanent exemption, which is why ExemptPaths was not used —
that field is for endpoints that PRODUCE the mandatory fields (gateway-auth-svc's
/verify), and a blanket bypass would have dropped request_id and correlation_id
from the one path where losing the trace costs most. Under ModeStrict the
endpoint is refused again with no code change, confirmed on a second container
from the same image with ZS_ENVELOPE_ENFORCEMENT=strict:

  POST /v1/authorize, no envelope                       401
  POST /v1/authorize, the five unconditional fields     200 GRANTED
  POST /v1/admin/roles, the same five fields            401, missing exactly
                                                        idempotency_key,
                                                        legal_entity_id

That last line is the point of the classification: under strict, an evaluation
requires the five unconditional fields and is no longer asked for an
idempotency key or an entity header it has no use for, while an admin write on
the same service in the same request shape still is.

Consequence for the "related" paragraph above: resolveTenantScope's tenantless
branch, the store's `$3 = ''` fallbacks and migration 000008's platform-scope
hatch are now the live path for the 86 callers that send no tenant, not just
reachable in observe mode. Verified — body-tenant calls wrote decision-log rows
carrying the correct tenant_id and principal_id.

What remains is the migration, now a cleanup rather than an outage: 86 clients
still send no envelope, so their decisions are logged without caller
attribution, and ZS_ENVELOPE_ENFORCEMENT cannot go to strict until they are
moved. services/policy-svc/internal/authz/client.go is the reference — it lifts
the inbound envelope off the request context with svcenvelope.FromContext(ctx)
and forwards it, so no client signature changes.

## Resolved: /v1/authorize paid 850ms per denial for a SIEM service that was absent
Found while trying to reproduce a 1.07s authorize call that had been attributed
to missing caching and a synchronous decision-log insert. It was neither.

internal/siem's package comment promised the streaming was "deliberately
fire-and-forget ... a slow or unreachable siem-integration-svc must never delay
or fail the request that triggered the security event". Stream did the exporter
lookup and the POSTs inline, on the caller's goroutine, on the caller's request
context, with a 2s HTTP timeout. authorization-svc calls it on every DENIED
decision.

And the absent service is the compose default: docker-compose.yml sets
SIEM_SERVICE_URL to siem-integration-svc, which lives in
docker-compose.phase6.yml, so any stack without phase6 up paid it on every
denial. Measured on POST /v1/authorize returning DENIED, n=8 sequential,
everything else held constant:

  SIEM_SERVICE_URL empty (streaming off)                  median  11 ms
  SIEM_SERVICE_URL set, service not running (the default)  median 850 ms
  after the fix, service still not running                 median  12 ms

Stream now enqueues onto a bounded queue and returns. Four workers deliver on
their own goroutines with their own background context — not the request
context, which is cancelled as the response is written and would cancel every
event. A full queue drops and counts the drop rather than blocking or growing
without limit: an unbounded queue turns a SIEM outage into the service's memory
problem, and blocking is the behaviour being removed. Close drains on shutdown
so a SIGTERM does not discard an accepted event.

The general lesson, because this platform has the shape in several places: a
package comment asserting a property is not the property. This one said
"fire-and-forget" and was called synchronously; delegated_authorities' policy
comment said "nothing needs to discover which tenant owns an unknown
delegation_id" and something did; FindDelegatedActions documented an empty
tenant as evaluating across tenants and it returned nothing. In all three cases
the comment was the thing that stopped anyone looking.

Worth checking, NOT done here: four other services vendor a copy of this
internal/siem client — gateway-auth-svc, identity-context-svc,
key-management-svc, mtls-management-svc (the five listed in the item-84d
writeup). The inline shape is presumably identical in each. Only
authorization-svc's copy was changed.

## Resolved: source-authority-svc's normalized facts had no tenant at all
Found 8 Sep 2026 while wiring the console. The service's two tables were given
the same answer to the tenancy question and only one of them deserved it.

source_authority_maps IS platform-wide reference data. "ADP outranks the HR
spreadsheet for PAYROLL_GROSS_PAY" is a statement about which connected SYSTEM
is trusted, and every tenant is legitimately ranked by the same topology.

normalized_facts is not reference data and never was. A row there is one
business fact about one business entity -- an employee's gross pay, a
counterparty's billing contact -- in a JSONB fact_value keyed by a free-text
entity_ref that no registry constrains. It had no tenant column, so one
undivided pool held every tenant's values.

Three things compounded into a read with no control on it whatsoever:

  1. no tenant column, so no query could scope by tenant even in principle;
  2. GET /v1/source-authority/resolve is deliberately ungated on authorization
     -- the cheap hot read every service needs, same posture as
     kill-switch-registry-svc's resolve -- which is defensible for a boolean
     kill switch and not for a route returning raw fact values;
  3. the envelope middleware defaults to write-strict, which ADMITS READS with
     no envelope, so nothing upstream supplied a tenant or a principal either.

Together: a guessed entity_ref was the entire access control, from anything that
could reach the port. internal/events/publisher.go's own comment recorded the
wrong half of the distinction as settled doctrine -- "neither
domain.SourceAuthorityMap nor domain.NormalizedFact has a tenant_id field at
all, same pattern as capability-registry-svc and metric-registry-svc" -- which
is true of the maps and wrong about the facts, and is the reason nobody looked.
The same lesson as the item-84d writeup above: the comment was the thing that
stopped anyone checking.

Closed by migration 000002 (tenant_id, FORCE row-level security with an
explicit WITH CHECK, tenant-leading indexes) plus an explicit tenant_id
predicate on every fact statement -- both, not either, for the reason
delegated-authority-svc's 000002 gives. requireTenant now answers 401 on the
read path specifically, because write-strict means nothing else will.

Pre-existing rows keep tenant_id = '' and are visible to no tenant. That is
deliberate: nothing in a fact row records which tenant reported it and
entity_ref is free text, so there is nothing to infer from, and guessing would
hand one tenant another's fact under the appearance of a fix.

## Resolved: source-authority-svc could never actually change a precedence
Same pass. effective_to existed from the first migration and
ResolveAuthoritativeFact always honoured it -- and nothing in the service could
ever set it. There was no supersede route, no UPDATE, nothing.

So the documented way to change a ranking, "a changed precedence is a new row,
never an UPDATE", left BOTH rows currently effective. The resolver's join
matched both, the same source_system appeared twice at two different ranks, and
the code takes the lowest rank number -- so demoting a source from rank 1 to
rank 3 had no effect and reported none. An operator would read the register,
see their new rank-3 row present and correct, and be wrong about what the
platform believed.

Closed by POST /v1/source-authority-maps/{id}/supersede, which end-dates the
rule and records who ended it and when. The rule's own terms are never
rewritten, so a resolution made while it applied is still explained by the row
that made it. Back-dating is refused: it would rewrite which rule was in force
when an earlier resolution was made. The resolver additionally now picks ONE
rule per (field_family, source_system) -- the most recently effective -- so
overlapping rows cannot double-rank a source even if some other writer creates
them.

## Resolved: source-authority-svc dropped unranked sources from resolution
Same pass. ResolveAuthoritativeFact INNER JOINed facts to source_authority_maps,
so a source system that HAD reported a fact and had no precedence rule in force
did not lose the ranking -- it vanished from it. "Nobody has ranked this source
yet" and "this source lost" were indistinguishable, and the unranked source's
disagreement with the winner never surfaced anywhere.

On a register whose entire purpose is to surface disagreement between sources,
that is the one confusion it cannot afford. Closed with a LEFT JOIN and a new
unmapped_sources field on the resolution, reported alongside the answer rather
than as an error -- the resolution over the ranked sources is still correct, it
is just not the whole picture.

## Resolved: source-authority-svc ignored the correlation_id in its own contract
Same pass. CorrelationID was a field on both CreateSourceAuthorityMapRequest and
RecordFactRequest from the beginning, and the handler read neither. Neither
table had a column for it.

The two consequences are mirror images. On normalized_facts -- append-only, and
the exact account of what each source said -- a retry appended a SECOND
observation that no source ever made, and two rows from the same source at the
same effective_at then raced in the resolver's DISTINCT ON. On
source_authority_maps the unique index on (field_family, source_system,
effective_from) turned a retry into a 409, so an operator who never saw the
first response was told their rule conflicted with the one they had just
successfully created.

Both are now idempotent -- facts on (tenant_id, correlation_id), rules on
correlation_id -- answering 200 on a replay and 201 on a real write, with the
idempotency check ordered ahead of the uniqueness constraint so a replay is
never reported as a conflict with itself.

## Resolved: source-authority-svc's precedence register was readable by anyone
Same pass. GET /v1/source-authority-maps ran no authorization of any kind. The
rows are not tenant data, but they are the platform's trust topology -- which
connected systems are believed over which, for which field families -- and that
is a disclosure whether or not the rows belong to anyone.

Five actions gate the service now, and the splits are deliberate:
SOURCE_AUTHORITY_MAP_VIEW (reading the topology),
SOURCE_AUTHORITY_MAP_CREATE (proposing a ranking),
SOURCE_AUTHORITY_MAP_SUPERSEDE (changing which source the platform believes,
everywhere, silently -- not the same power as proposing one),
NORMALIZED_FACT_RECORD, and NORMALIZED_FACT_VIEW (raw fact values, tenant data,
so separate from the map actions).

Nothing had ever granted a SOURCE_AUTHORITY_* action, so as with
delegated-authority-svc and jurisdiction-rules-svc before it the newly gated
routes would have 403'd every principal. SOURCE_AUTHORITY_FULL added to
seed-demo-rbac.ps1 in the same pass.

Also closed alongside: authority_class was documented as a closed set
(AUTHORITATIVE | DERIVED | CACHED) and enforced neither in Go nor in the schema,
so a misspelling stored a fact in a class no consumer knows how to weigh -- and
because the column carries a DEFAULT, a misspelled JSON KEY stored it silently
under the default instead. Unknown JSON fields are now refused, bodies are
capped, both list routes are paged, and field_family stopped being a required
query parameter so the register can actually be browsed.

## Open: DELEGATION_ADMINISTER is enforced but never granted
Noticed 8 Sep 2026 while adding SOURCE_AUTHORITY_FULL to seed-demo-rbac.ps1.
Not introduced by that pass and not closed by it.

delegated-authority-svc's 18 Aug pass added DELEGATION_ADMINISTER as the grant a
caller needs to create a delegation on someone else's behalf, and the seed
script's DELEGATION_FULL bundle still lists only DELEGATION_CREATE,
DELEGATION_VIEW and DELEGATION_REVOKE. So the administer path is unreachable for
every seeded principal: an administrator setting up a delegation between two
other people gets delegator_mismatch.

This fails CLOSED, which is why it is recorded rather than urgent -- the refusal
is the safe direction, and delegating your own authority (the common path) needs
no administer grant. But it means the "an administrator may arrange delegations
between other people" behaviour that pass deliberately preserved has never been
exercisable in a seeded environment, and the console's explainDelegationError
tells the reader to "ask a delegation administrator" when no such principal can
exist.

## Resolved: authorization-svc could not say what a role permitted, and could not take part of it back
Found 2026-09-08 by asking what the last un-reviewed admin object could do.
`permission_bundles` holds `permitted_actions` -- the actual list of things a
role allows -- and three properties of it composed badly.

**It was write-only.** `GET /v1/admin/roles` returns role_code, role_name,
role_scope_type and active_flag, and no actions. The table's only other reader
is FindGrantedActions, which answers the different question "what may THIS
principal do in THIS entity". So nothing in the service or the console could
list what a role granted: an operator saw that a role existed and was being
enforced, and could not learn whether it permitted one action or forty, or
which. The who-can-do-what map was unreadable from the one page built to show
it. It also meant a bundle_code could not be checked for collision before
writing, which matters because of the next paragraph.

**Its off switch had no writer.** active_flag has been on the table since
000001 and BOTH evaluation reads join through it -- FindGrantedActions and
FindDelegatedActions -- so a false flag genuinely withdraws the set's actions
from direct holders and from anyone who borrowed the role through a delegation.
No route, store method or console control could set it. Third appearance of
this exact shape in this service: roles (fixed in Priority 1 row 5), sod_rules
(fixed 2026-09-08 earlier the same day), and now the granting side. The
workarounds were both wrong: retiring the ROLE withdraws every set at once and
suspends it for everybody assigned it, and reposting the set with a shorter
list destroys the record of what was withdrawn.

**Its write replaced silently and reported a creation.** The upsert on
(role_id, bundle_code) overwrites permitted_actions wholesale, and the handler
answered 201 whichever path ran. A repost that narrowed or emptied what a role
grants -- taking those actions off every principal holding it from the next
decision -- looked exactly like having created something, and with no LIST it
was undiscoverable before or after.

All three closed: GET /v1/admin/roles/{role_id}/permission-bundles,
POST /v1/admin/permission-bundles/{id}/retire|reactivate, and 201-created /
200-replaced discriminated on `(xmax = 0)`. The upsert is deliberately kept --
access-control-svc re-provisions bundles from a declarative catalogue, so DO
NOTHING or a 409 would break replay; what was missing was the caller being
told. Checked before changing the status code: access-control-svc's
AuthzAdminClient.post tests `resp.StatusCode >= 300`, so 200 passes as 201 did,
and no other service calls the route.

Proven at the evaluation layer rather than at the route, because the flag was
always in the query and what was missing was any way to set it: two sets on one
role, retire one, and ACTION_DROP answers DENIED `no_grant` while ACTION_KEEP
stays GRANTED -- the second half being what proves it withdraws ONE set.

**Also found by driving it, and only findable that way:** `decision_basis`
named a role once per bundle, so a role with two bundles produced
`rbac:role=X,X`. No test had a role with more than one bundle. That field is
the audit record of why an action was allowed and the console renders it
verbatim beside its paraphrase so an auditor cites the service rather than the
console -- so the duplicate was noise in the one field that has to be exact,
and it leaked how many bundles matched, which is not what the field reports.

## Recorded: this service's store tests skip silently, and destroy any database they are pointed at
Two halves, both found 2026-09-08, neither a code defect.

`TEST_DATABASE_URL` unset makes every store integration test `t.Skip` while
`go test ./...` still prints `ok`. Several passes' worth of "full go test green"
therefore did not establish that the store suite ran at all. It does pass
against real PostgreSQL 16 -- but the claim and the evidence had drifted apart,
which is the same class of thing as a suite that only uses the migration
connection proving nothing about row security.

And `setupTestDB` DROPs every table this service owns before re-running the
migrations, so pointing that variable at the compose `authorization_svc`
database erases that stack's roles, bundles, assignments, delegations, SoD
rules, attribute conditions and access_decision_log history. Done accidentally
on 2026-09-08. The SCHEMA survives -- migrations re-apply, all seven tables
return to relforcerowsecurity=t, internal/retention re-creates the partition
runway on boot -- so the service keeps answering; the fixtures do not.

The doc comment now states it. Deliberately no heuristic guard on the DSN:
refusing a database named authorization_svc, requiring a name suffix, or
checking the host each either blocks the legitimate throwaway case or gives
false confidence against a URL shaped slightly differently. A stated contract
is more honest than a check that can be satisfied by accident.

## Open: employee.terminated cannot be consumed — no employee-to-principal map
authorization-svc's spec (Doc 03 §8.3) names `employment.changed` as a consumed
event, and five passes of its progress notes recorded that event and two others
as having "no producer anywhere on the estate". **That was wrong, and corrected
2026-09-10:** the conclusion came from grepping the SPEC's event names. The
platform publishes all three concepts under concrete names —
`principal.status.changed` (identity-context-svc, zoiko.identity.events),
`role.created`/`role.updated`/`permission.bundle.updated` (access-control-svc),
and `entity.status.changed`/`entity.hierarchy.changed`/
`entity.jurisdiction.changed` (tenant-entity-registry-svc). All are now consumed
by `internal/events.LifecycleConsumer`.

One candidate genuinely is not consumable, and this is the gap.
`employee.terminated` is published by BOTH employee-master-svc and
offboarding-severance-svc, and its payload names an `employee_id`. There is no
employee-to-principal mapping anywhere on this estate: employee-master-svc's
schema carries no `principal_id` or `user_id` column at all. So the event says
somebody left and authorization-svc cannot tell whose authority that is about.

Consuming it on a guessed join would end the wrong principal's grants, silently,
on the platform's authorization plane — strictly worse than not consuming it. So
this is an IDENTITY-MAPPING gap, not a missing consumer, and it is recorded here
as the former so the next person looks in the right place.

What partially covers it today: identity-context-svc's
`principal.status.changed` IS consumed and gates every action for a principal it
reports as SUSPENDED or DISABLED (layer 0 of `/v1/authorize`). So an offboarding
that suspends the PRINCIPAL is enforced; one that only terminates the EMPLOYEE
record is not. Closing this needs either a `principal_id` on the employee master
record, or offboarding-severance-svc to drive identity-context-svc's status
change as part of its own flow — a cross-service decision, not a change here.

## Open: the kind cluster provisions only the base platform, not the finance services

`deployments/kubernetes/deploy-local.ps1` applies manifests 05–17 and creates
migration ConfigMaps (and so databases) for those services only. Every finance
manifest from 19 up — general-ledger-svc, AP, AR, bank reconciliation, and the
accounting services added on 2026-11-28 (40 currency-registry, 41
fiscal-calendar, 42 accounting-period, 43 treasury, 44 financial-close) — is
applied by hand, and its database is not created in the kind Postgres, so those
pods cannot start there yet.

The 2026-11-28 manifests (and GL's updated 19) carry what each service needs:
in-cluster DNS for every peer (the config defaults are compose short names that
NXDOMAIN in k8s), the cutover flags at their safe defaults (`PERIOD_GATE_MODE`,
`FX_RATE_SOURCE_MODE` off; `KERNEL_PERIOD_SEAL_MODE`, `BANK_RECON_GATE_MODE`
enforce), `/readyz` readiness, and financial-close's legacy signing key from a
Secret. Peers not deployed in the cluster (document-vault, asset, inventory,
project, financial-control) are addressed but absent: calls to them fail closed.
Not yet in the manifests: snapshot/evidence ECDSA keys (`SNAPSHOT_SIGNING_KEYS`,
`CLOSE_SIGNING_KEYS`) and mTLS bootstrap tokens, which need the secret store.

Closing it: add the finance services' migration ConfigMaps, Postgres mounts and
`kubectl apply` lines to deploy-local.ps1 (platform owners), then run the kind
flow. The manifests were checked by parsing (yaml.v3); `kubectl --dry-run=client`
needs a cluster and was not run.
