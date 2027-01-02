# Secret Vault Integration Service — Progress & Phase Plan

Status: **complete across service and console, audited 83/83 live, 2026-09-21.**
See `RELEASE_CERTIFICATE.md` for that audit and what it covers. The history
below is kept as written; the 2026-09-21 section at the end records what
changed since.
Full spec is in `context.md` (finalized after two rounds of self-review
that caught real design bugs before any code was written — see that
file's §0 and its inline "correction found on review" notes). Building it
surfaced two more real bugs that self-review couldn't have caught,
documented below.

Workflow per the approved task: one branch for the whole service
(`feat/secret-vault-integration-svc`) off `main`, never touch `main`
directly, PR when done. Verify against real Postgres (Docker) before
calling any batch done — same bar as `policy-svc` and
`configuration-feature-flag-svc`.

## Verification actually performed (2026-07-08)

Using the same Docker-based method as the other two services (no host Go
toolchain needed): a `golang:1.25-alpine` container against a real
`postgres:16-alpine` container (network `svi-net`), plus the actual
multi-stage `Dockerfile` image built and run separately.

1. `go mod tidy && go vet ./... && go build ./cmd/server && go build ./cmd/healthcheck`
   → clean on the first pass, no errors — a genuinely large first build
   (4 tables, 11 endpoints, a real crypto backend) compiling clean the
   first time.
2. Migration applied cleanly to a fresh database — 4 tables, 16 indexes,
   including the two partial unique indexes (one-active-per-scope, and
   the ROTATED-only request_id dedup) and the rollout-style CHECK-free
   schema — first real proof the SQL is valid, not just plausible.
3. `go test ./... -v` — **first run found a real bug**:
   `TestPgStore_CreateSecretPolicy_IdempotencyAndConflict` and five other
   store tests failed with `invalid input syntax for type uuid: ""`.
   Root cause: `CreateSecretPolicy` and `CreateSecretPolicyVersion` were
   passing `params.SecretPolicyID`/`params.SecretPolicyVersionID` (empty
   string when not caller-supplied, which is always, in practice) directly
   into an `INSERT` targeting a `UUID PRIMARY KEY DEFAULT
   gen_random_uuid()` column — the empty string was rejected outright by
   Postgres instead of falling back to the column default. **Fixed** by
   removing those columns from the `INSERT` statements entirely, letting
   Postgres's own `DEFAULT` generate the ID (`CreateLease` and
   `RecordAuditEntry` never had this bug — they were written without an
   ID column in their `INSERT`s from the start). Re-ran: **37/37 pass**
   (27 handler unit tests + 10 store integration tests).
4. Live server started (container `svi-app`, port 8087). `/healthz` and
   `/readyz` both `200`.
5. **Full live round trip, including a second real bug found and fixed
   mid-verification**: create policy → create version → activate →
   `POST /v1/secrets/broker` → **`503 vault_backend_unavailable`**. Root
   cause: nothing in the original design exposed any way to call
   `VaultBackend.Put` — `Broker`'s call to `Get` can never succeed for a
   real deployment because no material is ever seeded. The grant path was
   completely unreachable end to end despite every other piece (policy,
   lease, audit) working correctly. **Fixed** by adding
   `POST /v1/secret-policies/{id}/material` (§7.2 addendum in
   `context.md`) — not part of the original spec, found missing only by
   actually trying to use the service, not by re-reading the design.
6. Re-ran the full flow after the fix — all of the following confirmed
   live, not just asserted in tests:
   - `POST /v1/secret-policies/{id}/material` → `200`, material stored
     (confirmed the local vault store file contains only base64
     nonce/ciphertext — the plaintext value is not recoverable by reading
     the file directly, real AES-256-GCM, not a no-op)
   - `POST /v1/secrets/broker` (authorized workload) → `200`, real
     `lease_token` returned
   - Identical retry (same `request_id`) → `200`, **same `lease_id`**,
     fresh `lease_token` (the documented idempotency design choice —
     durable state is idempotent, the token itself is re-minted)
   - Broker for an unauthorized workload → `403 access_denied`
   - Broker for an unregistered `secret_path` → `404 no_applicable_secret_policy`
   - `POST /v1/secret-policies/{id}/rotate` → `200`,
     `revoked_lease_count: 1`
   - The previously-granted lease, re-fetched → `status: "REVOKED"`, not
     still `GRANTED` — the exact fix from `context.md`'s third design
     review pass, now proven against a real database, not just a unit
     test
   - Retried rotate (same `request_id`) → `200`, vault backend's `Rotate`
     **not called a second time** (confirmed via the dev container's
     build, which would have logged a second rotation)
7. Built the real `Dockerfile` image (`secret-vault-integration-svc:verify`)
   — both the server and `healthcheck` binaries compiled into the same
   multi-stage build. Ran it as a container: `docker ps` reported
   **`(healthy)`** — the image's own `HEALTHCHECK` instruction, invoking
   the compiled `healthcheck` binary internally, actually works. This is
   the first service in this repo with a functioning Docker-level health
   check, not just an externally-polled `/healthz`.

**One known cosmetic gap, not a correctness bug**: an idempotent replay
of `POST .../rotate` returns `revoked_lease_count: 0` (it returns the
original `ROTATED` audit entry's basics, which don't include a replayed
lease count) even though the real first rotation revoked leases
correctly and permanently. The underlying data is correct either way —
only the replay response's reported count is imprecise. Not fixed in
this pass; flagged for whoever picks this up next.

**Repeat of a lesson from `configuration-feature-flag-svc`'s build, made
again despite being documented**: `TestPgStore_ErrorsWrapErrStoreUnavailable`
intentionally drops all four tables to test the failure path with no
teardown, and is the last test in the file — running the test suite
against the same database used for live verification left it broken
twice during this session, requiring the migration to be reapplied each
time. Worth actually automating a "test DB ≠ demo DB" guard at some point
rather than relying on remembering this a third time.

## Batch 1 — Schema + secret policy administration (mirrors policy-svc's Batch A)

- [x] `go.mod`/`go.sum` — same dependency set as every other Go service
      here (chi, pgx/v5, zap)
- [x] Migration `000001_initial_schema.up.sql`/`.down.sql` — all four
      tables from `context.md` §7.1: `secret_policies`,
      `secret_policy_versions`, `secret_leases`, `secret_access_audit_log`
- [x] `internal/domain/types.go` — `SecretPolicy`, `SecretPolicyVersion`,
      `SecretLease`, `SecretAccessAuditLog`, params structs, error
      sentinels (`ErrSecretPolicyNotFound`, `ErrSecretPolicyVersionNotFound`,
      `ErrLeaseNotFound`, `ErrInvalidTransition`, `ErrConflict`,
      `ErrStoreUnavailable`)
- [x] `internal/store/pg_store.go` — `CreateSecretPolicy`,
      `CreateSecretPolicyVersion`, `ActivateVersion`, `ListVersionHistory`,
      `FindApplicableVersions` — mirrors `policy-svc`'s
      `pg_store.go` method-for-method (dedup on `secret_path`, transition
      with caller-supplied `allowedPriors`, scope-precedence query)
- [x] `internal/handler/handler.go` — `POST /v1/secret-policies`,
      `POST /v1/secret-policies/{id}/versions`,
      `POST /v1/secret-policies/{id}/versions/{version_id}/activate`,
      `GET /v1/secret-policies/{id}/versions`,
      `GET /v1/secret-policies?secret_class=&tenant_id=&legal_entity_id=`
      (`secret_class` required, `400` if missing)
- [x] `internal/config/config.go`, `internal/health/health.go`,
      `cmd/server/main.go` — standard wiring, port **8087** (confirmed
      free, `context.md` §7.9)
- [x] Handler unit tests (stub store) + Postgres integration tests
      (`TEST_DATABASE_URL`-guarded) proving: create idempotency, version
      idempotency, activate supersedes-not-deletes, scope precedence

**Verification:** create a secret policy, create a version, activate it,
create a second version and activate that too, confirm the first is
`SUPERSEDED` not deleted and history shows both — identical proof
structure to `policy-svc`'s own Batch A verification.

## Batch 2 — Vault backend + brokering (the core value)

- [x] `internal/vault/backend.go` — `VaultBackend` interface
      (`Get`/`Put`/`Rotate`, `context.md` §7.6) +
      `LocalFileVaultBackend` (AES-GCM encrypted-at-rest local file,
      key from env var — real, not a fake stub)
- [x] `internal/store/pg_store.go` extended — `CreateLease` (idempotent
      on `request_id`), `FindLeaseByID`, `ListLeases` (5 filters +
      pagination), `RevokeLease` (allowedPriors transition),
      `RecordAuditEntry`
- [x] `internal/handler/handler.go` extended —
      `POST /v1/secrets/broker` (full flow: audit `REQUESTED` → resolve
      policy by `secret_path` → `404`/`403`/grant → audit + vault call →
      `secret.access.requested`/`secret.access.granted` events),
      `GET /v1/secrets/leases/{lease_id}`,
      `GET /v1/secrets/leases?...` (paginated),
      `POST /v1/secrets/leases/{lease_id}/revoke`
- [x] `POST /v1/secret-policies/{id}/material` — **not in the original
      spec, added during live verification** when it became clear
      `Broker` could never reach a grant without any way to seed material
      into the vault backend first. Administrative-only, never called
      from the broker request path.
- [x] Handler unit tests + Postgres integration tests proving: deny when
      no policy exists, deny when principal not in `allowed_workload_ids`,
      grant + idempotent-replay-returns-same-lease, revoke transition,
      audit entries recorded for every outcome (requested/granted/denied/
      revoked)

**Verification:** activate a policy for a `secret_path` with one allowed
workload, broker for that workload (expect grant), broker for a
different workload (expect `403`), broker for an unregistered path
(expect `404`), confirm all three produce audit log rows.

## Batch 3 — Rotation + audit query

- [x] `internal/handler/handler.go` extended —
      `POST /v1/secret-policies/{id}/rotate` (calls `VaultBackend.Rotate`,
      records `ROTATED` audit entry, **mass-revokes every currently
      `GRANTED` lease for that `secret_path` in the same transaction**
      — the fix found in `context.md`'s third review pass — publishes
      `secret.rotation.completed`), `GET /v1/secrets/audit?...`
      (paginated, same 5-ish filter shape as the leases list but against
      the audit table, surfaces `DENIED`/`REQUESTED`/`ROTATED` too)
- [x] Rotate idempotency: partial unique index on
      `secret_access_audit_log (request_id) WHERE event_type = 'ROTATED'`
- [x] Tests proving: rotate revokes existing leases (not just records an
      event), rotate is idempotent on `request_id`, audit query surfaces
      all five event types

**Verification:** grant a lease, rotate the policy's secret, confirm the
lease now reads `REVOKED` (not still `GRANTED`), confirm a `ROTATED`
audit entry exists, confirm retrying the same rotate `request_id` doesn't
rotate twice.

## Batch 4 — Events, `cmd/healthcheck`, CI, Dockerfile, README

- [x] `internal/events/publisher.go` — mirrors
      `governance-decision-log-svc`'s exactly; publishes
      `secret.access.requested`, `secret.access.granted`,
      `secret.rotation.completed`
- [x] `cmd/healthcheck/main.go` — **new pattern for this repo** (verified
      in `context.md` §7.8 that no other service has this yet): a minimal
      binary doing `http.Get("http://localhost:$PORT/healthz")`, exit `0`
      on `200`, exit `1` otherwise, for use in the Dockerfile's
      `HEALTHCHECK` instruction (distroless has no shell/curl/wget)
- [x] Dockerfile — mirrors `governance-decision-log-svc/Dockerfile`'s
      two-stage build, plus a `HEALTHCHECK` instruction invoking the
      compiled `healthcheck` binary (also new — no other Dockerfile here
      has one yet); `EXPOSE 8087`
- [x] `.dockerignore`
- [x] CI — add `secret-vault-integration-svc` to `matrix.service` and the
      `TEST_DATABASE_URL` conditional in `.github/workflows/ci.yml`
- [x] `services/README.md` — add the service row (port 8087)

**Verification:** build the real Dockerfile image, run it against real
Postgres, confirm the container's own `HEALTHCHECK` reports healthy, full
create-policy → activate → broker → rotate round trip from inside the
container.

## Explicit non-goals (see `context.md` §7.10 for full reasoning)

- No real Vault/KMS backend (local-file only)
- No Authorization Service integration for admin writes
- No `identity-context-svc` wiring (documented as the concrete future
  consumer, not connected in this build)
- No caching, ever — permanent stance, not a v1 shortcut
- No §9.6 "Sensitive Key Separation" (tenant/document/evidence/payment
  key-scope separation) — v2+ concern

## Post-verification corrections (2026-07-09)

A line-by-line spec-alignment audit (`context.md` vs. actual code, not
just re-reading this file's own claims) found four gaps this file's
"feature-complete" status didn't mention. All four fixed and verified the
same way as every other batch — real Postgres via Docker, plus a fresh
Docker Desktop start since it wasn't running:

1. **Real correctness gap, now fixed**: `context.md` §7.1 defines lease
   `status` as `GRANTED | EXPIRED | REVOKED`, with `EXPIRED` an explicitly
   designed *computed read* (`status = 'GRANTED' AND expires_at < NOW()`),
   never a background job. No query actually computed this — every read
   returned the raw stored column, which was only ever `GRANTED` or
   `REVOKED`, so an expired lease reported `status: "GRANTED"` forever.
   Fixed in `internal/store/pg_store.go`: added `secretLeaseReadColumns`
   (same as `secretLeaseColumns` but with a `CASE WHEN status = 'GRANTED'
   AND expires_at < NOW() THEN 'EXPIRED' ELSE status END`), used by
   `FindLeaseByID`, `findLeaseByRequestID`, and `ListLeases`. Raw
   `secretLeaseColumns` stays on the INSERT/UPDATE `RETURNING` paths
   (`CreateLease`, `RevokeLease`, `RevokeLeasesBySecretPath`), where the
   row was just written and its stored status is current by definition.
   `RevokeLease`'s existing `current.Status != "GRANTED" →
   ErrInvalidTransition` check now actually rejects revoking an expired
   lease, which its own doc comment already claimed it did. New test:
   `TestPgStore_LeaseStatus_ExpiredIsComputedNotStored` (creates a lease
   with `expires_at` in the past, confirms the stored column is still
   `GRANTED`, confirms `FindLeaseByID`/`ListLeases` report `EXPIRED`,
   confirms `RevokeLease` returns `ErrInvalidTransition`). All 11 store
   tests pass against real Postgres (Docker), this one included.
2. `POST /v1/secrets/broker`'s body per `context.md` §7.2 should include
   `correlation_id`; the handler only read `X-Correlation-ID`. Fixed:
   `brokerRequest` now has a `CorrelationID` field, used when the header
   is absent (header still wins when both are present, matching every
   other endpoint's precedent). New test:
   `TestBroker_CorrelationIDFromBody_UsedWhenHeaderAbsent`.
3. `DENIED` audit entries on the 403 (unauthorized-workload) path never
   populated `secret_class`, even though it's known at that point
   (`applicable.SecretClass`) — an evidence-completeness gap relative to
   §5's "every denial must produce retrievable audit evidence." Fixed:
   `recordDenial` now takes a `secretClass` parameter, populated from
   `applicable.SecretClass` on the 403 path and left empty on the 404
   (no-policy-at-all) path, where it's genuinely unknown. Extended
   `TestBroker_NotAuthorized` to assert this.
4. **Documentation fix, not a code change**: `context.md` §7.2's
   documented `rotate` body was `{request_id}` only, but the handler has
   always also required `rotated_by_principal_id` (needed because
   `secret_access_audit_log.requested_by_principal_id` is `NOT NULL`).
   Updated §7.2 to document both fields instead of changing working code
   to match an incomplete spec.

Verified: `go vet ./... && go build ./cmd/server && go build
./cmd/healthcheck` clean; all 27 handler unit tests pass; all 11 store
integration tests pass against real Postgres (`postgres:16-alpine` in
Docker). Not re-run against the built Docker image this time — no
runtime-shape change, only query text and struct fields.

## Endpoint reference (brief, 2026-07-09)

All 14 routes, manually verified via Postman against a real running
stack (see "How to run the full local stack" below) — 24 request
variations covering every success and denial/error path documented
per-endpoint in `context.md` §7.2.

**Health**
- `GET /healthz` — liveness, no dependencies checked.
- `GET /readyz` — readiness, checks DB connectivity.

**Policy administration**
- `POST /v1/secret-policies` — create a policy container; idempotent on
  `secret_path`, `409` on same path with a different `secret_class`.
- `GET /v1/secret-policies?secret_class=&tenant_id=&legal_entity_id=` —
  applicable versions for a class/scope, most-specific-scope first;
  `secret_class` required (`400` if missing).
- `POST /v1/secret-policies/{id}/versions` — create a `DRAFT` version.
- `POST /v1/secret-policies/{id}/versions/{version_id}/activate` —
  `DRAFT`→`ACTIVE`, atomically supersedes whatever was previously
  `ACTIVE` in that scope.
- `GET /v1/secret-policies/{id}/versions` — full version history, newest
  first.
- `POST /v1/secret-policies/{id}/material` — admin-only seeding of the
  vault backend (`material_base64`); never called from the broker path.
- `POST /v1/secret-policies/{id}/rotate` — rotates the vault material,
  mass-revokes every `GRANTED` lease for that `secret_path`, idempotent
  on `request_id`; requires `rotated_by_principal_id` too (§7.2
  addendum).

**Brokering (the core value)**
- `POST /v1/secrets/broker` — resolve policy by `secret_path` → grant
  (`200`, real `lease_token`) / unauthorized (`403 access_denied`) /
  no policy or none `ACTIVE` for scope (`404 no_applicable_secret_policy`);
  idempotent on `request_id`. Deny-by-absence posture — see the still-open
  404-vs-403 question below.
- `GET /v1/secrets/leases/{lease_id}` — one lease; `status` reflects the
  computed `EXPIRED` read (fixed 2026-07-09), not just the stored column.
- `GET /v1/secrets/leases?principal=&secret_class=&tenant_id=&from=&to=&limit=&offset=`
  — paginated lease list, all filters optional.
- `POST /v1/secrets/leases/{lease_id}/revoke` — `GRANTED`→`REVOKED`,
  idempotent no-op if already `REVOKED`, `409` on any other status
  (including a lease that's actually `EXPIRED`).

**Audit**
- `GET /v1/secrets/audit?principal=&secret_path=&event_type=&from=&to=&limit=&offset=`
  — paginated audit log surfacing all five event types (`REQUESTED`,
  `GRANTED`, `DENIED`, `REVOKED`, `ROTATED`).

## How to run the full local stack (verified 2026-07-09)

Requires Docker Desktop running. No host Go toolchain needed — this runs
the actual built `Dockerfile` image, not `go run`. A ready-to-import
Postman collection covering every endpoint above (with auto-chained IDs
between requests) is generated the same way; ask for it to be regenerated
if it's not already at hand.

1. **Network + Postgres:**
   ```
   docker network create svi-run-net
   docker run -d --name svi-run-pg --network svi-run-net \
     -e POSTGRES_PASSWORD=postgres -e POSTGRES_DB=secret_vault_integration \
     -p 55432:5432 postgres:16-alpine
   ```
2. **Apply the schema** (from the service directory):
   ```
   Get-Content deployments/migrations/000001_initial_schema.up.sql | `
     docker exec -i svi-run-pg psql -U postgres -d secret_vault_integration
   ```
3. **Build the real image:**
   ```
   docker build -t secret-vault-integration-svc:local services/secret-vault-integration-svc
   ```
4. **Generate a `VAULT_MASTER_KEY_HEX`** — 32 random bytes, hex-encoded
   (AES-256 key; the backend refuses to start without one, no default):
   ```powershell
   $bytes = New-Object byte[] 32
   [System.Security.Cryptography.RandomNumberGenerator]::Create().GetBytes($bytes)
   ($bytes | ForEach-Object { $_.ToString("x2") }) -join ""
   ```
5. **Run the app container**, same network, port 8087 mapped to host:
   ```
   docker run -d --name svi-run-app --network svi-run-net -p 8087:8087 `
     -e DB_HOST=svi-run-pg -e DB_PORT=5432 -e DB_NAME=secret_vault_integration `
     -e DB_USER=postgres -e DB_PASSWORD=postgres -e DB_SSLMODE=disable `
     -e VAULT_MASTER_KEY_HEX=<the hex key from step 4> `
     -e VAULT_LOCAL_STORE_PATH=/tmp/secret_store.local `
     -e PORT=8087 -e ENV=local `
     secret-vault-integration-svc:local
   ```
6. **Confirm it's actually up:**
   - `docker ps` shows `svi-run-app` as `(healthy)` — the image's own
     `HEALTHCHECK` instruction, not just an externally-polled probe.
   - `GET http://localhost:8087/healthz` and `/readyz` both return
     `{"status":"ok"}`.
7. **Tear down when done** (this stack is disposable, not meant to
   persist): `docker rm -f svi-run-app svi-run-pg && docker network rm svi-run-net`.

This exact stack is what the 24-request Postman pass above was run
against — every endpoint in the "Endpoint reference" section was
exercised live, not just asserted in `go test`.

## Open item — resolved 2026-09-21

`context.md`'s final section asked whether `404` (no policy for this
`secret_path`) and `403` (policy exists, caller not authorized) should
collapse into one response, so a caller could not enumerate which
`secret_path` values exist by probing the broker.

**Resolved: they stay distinct.** The reasoning is written up in
`RUNBOOK.md` §3 rather than here, because it is something an on-call
reader needs at the moment they are staring at one of the two codes. In
short: the difference between them is the difference between a
permissions fix and a provisioning fix, and the provisioning case (a
version left `DRAFT`, or material never seeded) is the commonest failure
mode this service has — collapsing the codes would make it undiagnosable
from outside. The exposure is bounded because the broker is reachable
only by a caller that already passed gateway verification and carries a
verified tenant, and every probe writes a `DENIED` audit row naming the
caller.

The same question is answered the *other* way on `/v1/secrets/leases/{id}`,
where a foreign tenant's lease is indistinguishable from one that never
existed — a lease id is a guessable address for a specific row, whereas a
`secret_path` is a name the caller already had to know. Section 8 of
`scripts/audit.sh` pins the lease side.

## 2026-09-21 — completion pass across service and console

Everything below was found by asking what a *complete* service here looks
like — the bar set by `identity-context-svc` and `tenant-entity-registry-svc`,
the two that carry a release certificate — and then checking this one
against it rather than against its own notes.

### Defects found and fixed

1. **The audit log could not say who revoked a lease.** `RevokeLease` read
   the revoking principal from `X-Principal-Id`, authorized it against
   `SECRET_LEASE_REVOKE`, and then discarded it: the `REVOKED` row was
   written with the LEASE HOLDER in `requested_by_principal_id` and
   nothing else identifying anyone. `outcome_detail` was empty on that
   path and `correlation_id` is a trace handle, not an identity — so
   "who ended this lease", the first question asked after a credential
   incident, had no answer anywhere in the four tables. Rotation's
   cascaded `REVOKED` rows had the same hole.

   Fixed by migration `000004`, which adds
   `secret_access_audit_log.acted_by_principal_id` — the ACTOR, distinct
   from `requested_by_principal_id`, which keeps meaning the SUBJECT. All
   five event types populate it, so "everything principal X did" is one
   predicate rather than a per-type special case. Nullable and
   deliberately not backfilled: copying the subject across would be right
   for three event types and wrong for the one the column exists for.
   Surfaced in the console's audit table, which now prints the actor
   beneath the subject when the two differ.

2. **An empty outcome banner rendered under the broker form before
   anything was submitted.** `ResultBanner` guarded on `!children`, and a
   caller passing two conditional children hands it `[undefined, false]`
   — an array, which is truthy. With one conditional child the same code
   returned `null` correctly, which is why this survived: it was
   invisible on six of the seven forms and showed only on the one that
   passed two. Fixed with `Children.toArray(...).length`. This is a
   shared component; the fix is not specific to this page.

3. **The console told operators the admin routes were unauthorized.**
   Both `app/admin/secrets/page.tsx` and `app/admin/secrets/actions.ts`
   stated that registering, versioning, activating, seeding and rotating
   were "gated only by this console's session". All six are gated on a
   named `SECRET_*` action checked against authorization-svc — the guard
   was added and neither copy was updated. A reader debugging a 403 was
   being sent to the wrong place. Corrected in both, and the genuine
   exception (the broker route, authorized by `allowed_workload_ids`
   rather than by RBAC) is now stated as the exception it is.

4. **The store suite's migration list was hardcoded**, so adding a
   migration and forgetting to extend it would leave every store test
   running against the previous schema — passing, against a database the
   service would never see. Now reads the migrations directory in
   filename order and fails if it finds none.

5. **Six live alert rules pointed at a runbook that did not exist.**
   Every rule in the `secret-vault-integration` group annotates a section
   of `services/secret-vault-integration-svc/RUNBOOK.md` by number. The
   file was never written. Written now, with §4.1–4.6 matching the six
   alerts one for one; `scripts/audit.sh` §16 checks both directions so
   the pointer cannot dangle again.

### Artifacts added

- `openapi.yaml` — all 12 v1 routes plus the three probes, the §4 header
  contract, and every error code the handlers emit.
- `asyncapi.yaml` — the three published events and the envelope they
  share.
- `RUNBOOK.md` — first response, the 404-vs-403 decision, one section per
  alert, the configuration that changes behaviour, and what not to do.
- `deployments/migrations/000004_add_acted_by_principal.{up,down}.sql`.
- Console e2e: `e2e/secrets.spec.ts` (9 specs) against
  `e2e/mock/secret-vault-service.mjs`, a hermetic stand-in for this
  service wired into `playwright.config.ts`. The mock is header-strict
  because the console shipped for weeks sending none of the §4 headers
  and nothing caught it — there were no tests on this surface at all.
  Its first draft was stricter than the service (it demanded a principal
  on reads, which the service does not) and reported every read panel as
  `401`; the contract it enforces now was read off the running service,
  not inferred.

### Audit

`scripts/audit.sh` grew three areas and now runs **83 checks, 0 failures**
(it was 67 before this pass):

- §11 extended — the `REVOKED` row names the acting principal, the
  subject is still the holder, the two are genuinely different values,
  and no row written during the run omits its actor.
- §16 new — `openapi.yaml`'s route set compared against the chi router in
  both directions, `asyncapi.yaml`'s event set against the publisher in
  both directions, and every `RUNBOOK section N.N` annotation in the
  alert rules resolved to a heading that exists.
- §17 new — the console e2e suite, skippable with `SKIP_FE=1`.

## 2026-12-03 - every event carries a tenant

Rule: an event carries the tenant of whoever caused it.

- `secret.access.requested`: the caller's verified tenant (`X-Tenant-Id`)
  and the legal entity the request named. It used to carry none, so
  audit-svc filed every request under `platform`.
- `secret.rotation.completed`: the rotating caller's tenant; for an
  automatic rotation, the due version's tenant (`ListDueRotations` now
  returns `v.tenant_id`, and the sweeper passes it, so the ROTATED audit
  row lands in that tenant too). Only an automatic rotation of a global
  secret has no tenant, and the field is then left out, never made up.
- Additive: `tenant_id` was already an optional field of the envelope.
  Event version stays 1.0. The only consumer (audit-svc) reads it as-is.

## 2026-12-28 - the rotation schedule is readable

`GET /v1/secret-policies` (and the broker's by-path lookup) now answer each
ACTIVE version's automated rotation schedule: `rotation_interval_seconds` and
`next_rotation_at`, both absent when the version is not scheduled.

- Why: the schedule lived only in `secret_rotation_schedules`, read by the
  sweeper alone, so the console guessed each secret's next rotation from a
  fixed target per class (90/180/365 days) instead of what the vault will do.
- How: a LEFT JOIN onto the applicable-version query. The schedule table has no
  tenant column, but it is reached only through a version the caller's RLS
  scope already admits, so nothing new becomes visible. Read-only; no route
  writes the schedule except version create and each rotation, as before.
- Additive to the response; no migration. Store test
  `TestPgStore_FindApplicableVersions_CarriesTheRotationSchedule` (scheduled
  version carries both fields, unscheduled carries neither, by-path agrees).

## 2027-01-02 - rotating a path with no stored value is a conflict, not an outage

`POST /v1/secret-policies/{id}/rotate` on a path that never had material stored
used to answer `503 store_unavailable`, which the console showed as "could not
reach its database". It now answers `409 secret_material_not_found` (store a
value first). Any other vault backend failure answers `503
vault_backend_unavailable`, as the openapi already documented; a database
failure stays `503 store_unavailable`.

- How: `PerformRotation` passes `vault.ErrSecretMaterialNotFound` through and
  wraps other backend errors in `errVaultBackendRotate`; the no-material case
  is logged as a warning and not counted as a vault backend error. In every
  failure nothing is rotated, no lease is revoked, no audit row or event is
  written. The sweeper's error handling is unchanged.
- Tests: `TestRotate_NoStoredMaterial_IsAConflictNotAnOutage`,
  `TestRotate_VaultBackendFailure_IsVaultBackendUnavailable`. Also fixed two
  shared-secret exception tests whose fixed `expires_at` (2027-01-01) had
  become a past date.
- Found in the console hand test: the "Needs attention" panel offers Rotate on
  overdue secrets, and the local probe secrets hold no value.
