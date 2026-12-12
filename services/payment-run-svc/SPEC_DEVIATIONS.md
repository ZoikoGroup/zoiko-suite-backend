# Spec deviations — payment-run-svc (AP-11)

Governing document: AP-11 "Payment Run" in the Procurement / Expenses / Accounts Payable detailed service
specifications (ZS-SVC-D-001). The service as first built is described in
`docs/architecture/master-register-findings-2026-08-27.md`. This register starts with the idempotency work from the
Phase 3 tracker (`docs/architecture/phase3-financial-engine-tracker.md`).

## B. Behaviour changes

- **B1. CreatePaymentRun claims an Idempotency-Key (tracker ID-06; migration `000009`).**
  - **What was wrong.** The create deduplicated only through the unique index on `(authorization_id, payee_ref)`. A
    retry after a lost response was answered 409 "one of these authorizations is already used by another run",
    although the run was the caller's own. The caller could not tell "my create succeeded" from "someone else's run
    holds these authorizations".
  - **The header.** `POST /ap11/runs/` now requires `Idempotency-Key` (1–255 characters after trimming); without it
    the answer is 400. This is separate from the submit command's `idempotency_key` body field, which is unchanged.
  - **The claim table.** Migration `000009` adds `command_idempotency`: one row per `(tenant_id, idempotency_key)`
    holding the command name, the request hash and the run id.
    - The row is written in the same transaction as the run, its instructions, payables, run event and outbox row.
    - It is FORCE row-level-secured and append-only by trigger.
    - Its down migration refuses while claims exist.
  - **What counts as the same request.** The hash is sha256 of the request with the authorization ids sorted and
    de-duplicated. The handler builds the same run from `[a, b]`, `[b, a]` and `[a, a, b]`, so all three are the
    same request.
  - **Replay before the external calls.** The claim is looked up BEFORE payment-authorization-svc and
    payment-proposal-svc are called. A retry is therefore answered even when those services are down, and even
    though the authorization the first attempt used no longer reads as free.
  - **Answers.**
    - A replay answers **200** with `Idempotent-Replay: true` and the run's current state, with its instructions and
      payables. Every one of those queries filters on `tenant_id` explicitly. Nothing is recorded or enqueued again.
    - The same key with a different request answers **409**.
    - A new key over an authorization already in a run is still **409** "already used by another run".
  - **Concurrent first attempts.** These collide on either unique index. Each losing transaction rolls back whole,
    leaving no orphan run, event or outbox row. The loser then looks the claim up again: if it finds one it replays;
    if not, the collision was an authorization used by another run.
  - **Behaviour change: no verified tenant (or a non-UUID one) is now 401.** Before, the run was stored with
    `tenant_id NULL`.
  - **Callers.** No service in this repository and no frontend page calls `POST /ap11/runs/`.
  - **Tests.**
    - `internal/handler/create_run_idempotency_test.go`:
      - missing, blank and 256-character key refused;
      - two retries replay the first run and its instructions, with 1 run and 1 created event;
      - a retry is answered after the authorization and proposal disappear;
      - each changed field conflicts;
      - authorization order and duplicates make the same request;
      - a new key over a used authorization is still 409;
      - tenant scope;
      - no tenant gives 401;
      - an unauthorized replay gives 403.
    - `internal/store/create_run_idempotency_test.go` (real Postgres, migrations 000001–000009):
      - replay through both entry points returns the same instructions and payables, with 1 run, 1
        `PAYMENT_RUN_CREATED` event and 1 outbox row;
      - conflict;
      - eight concurrent first attempts give 1 run, 1 event and 1 outbox row;
      - a new key over a used authorization is refused and leaves no claim;
      - tenant scope;
      - empty key, empty tenant and non-UUID tenant refused;
      - the claim is append-only.
  - **Mutations caught.** Each was introduced, failed a test, and was reverted:
    - hash check removed;
    - pre-computation replay removed;
    - re-lookup after a unique violation removed;
    - tenant filter dropped from the claim lookup.
