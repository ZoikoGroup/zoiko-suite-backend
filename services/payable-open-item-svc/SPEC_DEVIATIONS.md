# Spec deviations — payable-open-item-svc (AP-08)

Governing document: AP-08 "Payables" in the Procurement / Expenses / Accounts Payable detailed service specifications
(ZS-SVC-D-001). The service as first built is described in `docs/architecture/master-register-findings-2026-08-27.md`.
This register starts with the idempotency work from the Phase 3 tracker
(`docs/architecture/phase3-financial-engine-tracker.md`).

## B. Behaviour changes

- **B1. A repeated CreatePayableFromApprovedSource replays only when it is the same request (tracker ID-06).**
  - **What was wrong.**
    - **Silent "success" on mismatch.** The create already deduplicated on `(source_type, source_reference)`. But a
      repeat was answered with whatever payable held that source, whatever the request said. A resend with a
      different amount, payee, currency, due date or legal entity got 200, so the caller believed its own figures
      were recorded.
    - **The lookup could return another tenant's payable.** It was a second, separate `FindBySource`, filtered by
      source only. The runtime connects as a superuser, so RLS did not stop it, and per-tenant source uniqueness
      (migration `000004`) means two tenants can share an invoice number.
  - **Now.**
    - **One transaction.** The insert uses `ON CONFLICT DO NOTHING`. On a collision, the same transaction reads this
      tenant's payable for the source, with an explicit `tenant_id` filter. A concurrent first attempt waits on the
      unique index and then reads the winner's committed row.
    - **The handler compares the request.** A repeat matches when the legal entity, payee, currency, amount and due
      date are the same:
      - the amount is compared to the cent, because the column is `NUMERIC(18,2)`;
      - the due date is compared to the microsecond, because Postgres stores microseconds.
    - **Answers.**
      - A match answers **200** with `Idempotent-Replay: true`. `PAYABLE_CREATED` is not published again.
      - Anything else answers **409**. The 409 does not echo the existing payable, which may sit under a legal entity
        the caller was not authorized for.
    - **`GET /ap08/payables/by-source` (`FindBySource`)** now filters on the caller's tenant as the RLS policy does.
      It returns the caller's own row, else a legacy NULL-tenant one, and never another tenant's.
  - **Behaviour change: no verified tenant (or a non-UUID one) is now 401.** Before, the create stored
    `tenant_id NULL`, which the RLS policy shows to every tenant.
  - **Callers.** accounts-payable-svc (`ApproveInvoice`) and expense-claim-svc (payable relay) both resend the same
    values from their own stored record, so a genuine retry still gets 200. Both treat any other status as a
    failure: AP logs it and the approval stands; the relay records the failure. A mismatch, which is a real data
    problem, now surfaces there instead of passing silently.
  - **Existing test change.** `TestCreatePayableFromApprovedSource_DuplicateSource_Idempotent` used to resend with a
    freshly computed `time.Now()` due date. It now resends the original due date, as a real retry does.
  - **Tests.**
    - `internal/handler/create_payable_replay_test.go`:
      - two retries replay with 1 payable and 1 publish;
      - each changed field (amount by one cent, payee, currency, due date, legal entity) is 409, and the body does not
        contain the existing id;
      - a sub-cent difference is the same request;
      - tenant scope;
      - no tenant gives 401.
    - `internal/store/create_payable_replay_test.go` (real Postgres):
      - a repeat returns the existing payable, and it matches the request after the DB round trip (cent amount,
        microsecond due date);
      - eight concurrent first attempts give 1 payable;
      - a repeat and `FindBySource` in tenant B return B's payable, never A's, and tenant C gets not-found;
      - empty and non-UUID tenants are refused.
  - **Mutations caught.** Each was introduced, failed a test, and was reverted:
    - the comparison always true;
    - an exact float amount comparison;
    - an untruncated due-date comparison;
    - the `FindBySource` tenant filter dropped;
    - the replay lookup's tenant filter dropped.
