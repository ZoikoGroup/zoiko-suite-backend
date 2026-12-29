# Spec deviations — payment-proposal-svc (AP-09)

Governing document: AP-09 "Payment Proposal" in the Procurement / Expenses / Accounts Payable detailed service
specifications. The service as first built is described in `docs/architecture/master-register-findings-2026-08-27.md`
§3.10. This register starts with the idempotency work from the Phase 3 tracker
(`docs/architecture/phase3-financial-engine-tracker.md`); earlier design notes stay in §3.10.

## B. Behaviour changes

- **B1. CreatePaymentProposal claims an Idempotency-Key (tracker ID-05; migration `000005`).**
  - **Problem.** `POST /ap09/proposals/` had no claim and no natural key. A retry after a lost response created a
    second DRAFT proposal and published `ProposalCreated` a second time. It could not double-pay: one active item
    per payable is a unique index, so the duplicate draft could not take the same payables.
  - **Header.** The command now requires `Idempotency-Key` (1–255 characters after trimming). Without it the
    answer is 400.
  - **Claim table.** Migration `000005` adds `command_idempotency`: one row per `(tenant_id, idempotency_key)`
    holding the command name, the request hash (sha256 of the decoded request) and the proposal id.
    - The row is written in the same transaction as the proposal and its created event.
    - It is FORCE row-level-secured, and append-only by trigger.
    - Its down migration refuses while claims exist, because dropping them would let a retried create run again.
  - **Answers.**
    - The same key with the same request answers **200** with the FIRST proposal and `Idempotent-Replay: true`.
      It does not publish `ProposalCreated` again.
    - The same key with a different request (any field) answers **409**.
    - A first use answers **201**, as before.
  - **Concurrency.** Concurrent first attempts under one key collide on the claim's primary key. Each losing
    transaction rolls back whole: no orphan proposal, no orphan event. The loser retries once and replays the
    winner.
  - **Order of checks.** The key is checked after authorization, so a caller who may not create proposals is
    refused (403) even when replaying a used key. Every claim and replay query also filters on `tenant_id`
    explicitly, not by row-level security alone.
  - **Behaviour change: a request with no verified tenant is now 401.** Before, the create inserted a proposal
    with `tenant_id NULL`. The table's row-level-security policy lets every tenant see such rows. A tenant that
    is not a UUID is also 401, not a misleading 503 "store unavailable".
  - **Callers.** No service in this repository and no frontend page calls `POST /ap09/proposals/`;
    payment-authorization-svc and payment-run-svc only read proposals. Nothing else needed changing.
  - **Tests.**
    - `internal/handler/create_proposal_idempotency_test.go`:
      - missing, blank and 256-character key refused; a 255-character key accepted;
      - two retries replay the first proposal, with one proposal, one publish and one event;
      - each changed field conflicts;
      - the key is scoped to the tenant;
      - no tenant gives 401;
      - an unauthorized replay gives 403.
    - `internal/store/create_proposal_idempotency_test.go` (real Postgres, migrations 000001–000005):
      - replay, with one proposal, one event and one claim;
      - conflict;
      - eight concurrent first attempts give one proposal and one event;
      - tenant scope;
      - empty key, empty tenant and non-UUID tenant refused;
      - the claim cannot be updated or deleted.
  - **Mutations caught.** Each was introduced, failed a test, and was reverted:
    - hash check removed;
    - retry after losing the race removed;
    - tenant filter dropped from the claim lookup;
    - replay republishing the event;
    - key validation skipped.
  - **Not run locally.** `-race` could not run on this machine (it needs cgo); CI runs it.
