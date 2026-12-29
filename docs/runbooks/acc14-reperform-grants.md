# Runbook: ACC-14 period reperform grants (for BNK-05 BR-17h)

Source: CTO decision directive ZS-BNK05-CTO-001 D3 (proposed 2026-12-09; Finance Controls, Accounting and the financial-close
owner have not signed). financial-close-svc migration `000027`, SPEC_DEVIATIONS B19. Flag `FINCLOSE_REPERFORM_GRANTS` (default
off; every grant route answers 404 `reperform_grants_not_enabled`). Counterpart: `docs/runbooks/br17h-governed-supersession.md`.

## What a grant is

Permission, from the period authority, to supersede and reperform ONE certified bank reconciliation run in a period that
currently accepts ordinary activity. A read-only period status is not an authorization; this is.

- **Scope:** tenant, legal entity, period, bank account, action (`BANKREC_RUN_REPERFORM`) and run. A run has exactly one
  certificate, so the run id names it.
- **Short-lived:** 15 minutes by default, one hour at most (a CHECK in the table).
- **Single use:** consumed once. The same consumer request id replays its own consumption (200); any other request is refused.
- **Bound to the period's revision:** the count of rows in `period_state_transitions`, which only grows. Any state change after
  issue kills the grant. A reopen window that lapses writes no transition, so consumption also re-checks that the period
  accepts ordinary activity now.
- **Issuer independent of the amendment:** consumption is refused when the issuer is the amendment's requester or approver
  (bank-reconciliation-svc sends both).
- **Append-only:** never deleted. The migration's trigger refuses, against raw SQL, an extended expiry, a changed scope, a
  grant that carries a stale revision, and spending an expired grant or one whose period moved.

## Routes

| Route | Action | Notes |
|---|---|---|
| `POST /v1/close/periods/{id}/reperform-grants` `{bank_account_id, run_id, reason, ttl_seconds?}` | `PERIOD_REPERFORM_GRANT_ISSUE` | 409 `period_not_open_for_reperform` unless the period is OPEN, or reopened inside an approved window. SOFT_CLOSE and CLOSE_REVIEW refuse (stricter than the directive needs: a reperform mid-close would invalidate what is being reviewed). One live grant per run (409 `grant_already_issued`); an expired unused one is retired automatically |
| `GET /v1/close/reperform-grants/{grant_id}` | `PERIOD_REPERFORM_GRANT_ISSUE` | |
| `POST .../{grant_id}/revoke` `{reason}` | `PERIOD_REPERFORM_GRANT_ISSUE` | refused once consumed |
| `POST .../{grant_id}/consume` | `PERIOD_REPERFORM_GRANT_CONSUME` | service to service; 201 first time, 200 replay |

Refusals on consume: 409 `grant_expired`, `grant_consumed`, `grant_revoked`, `grant_scope_mismatch`, `grant_period_changed`;
403 `grant_issuer_not_independent`; 404 `grant_not_found`. Events (outbox): `accounting.period.reperform-grant-{issued,revoked,consumed}`.

## Using it with bank-reconciliation-svc

1. The period authority issues a grant for the run (after the period is open or reopened through the existing approved reopen
   request flow).
2. The amendment is requested and approved in bank-reconciliation-svc.
3. `POST .../supersession-requests/{id}/execute {"period_grant_id": "<grant id>"}`. bank-reconciliation-svc consumes the grant
   with the request id as the consumer identity, stores the reference on the request, and supersedes the run in one transaction.
   If the transaction fails after the grant was consumed, retry the same execute: the grant replays.

## Before turning it on

- Register the actions: access-control-svc migrations `000067` (BANKREC_RUN_SUPERSEDE_REQUEST/APPROVE) and `000068`
  (PERIOD_REPERFORM_GRANT_ISSUE/CONSUME, all HIGH). Create the roles: who may issue (the period authority) is a governance
  decision, and the issuer must not be someone who can request or approve a supersession.
- Grant `PERIOD_REPERFORM_GRANT_CONSUME` to the identity in `BANKREC_SERVICE_PRINCIPAL_ID` (default `bank-reconciliation-svc`).

## Known limits

- While accounting-period-svc is the period authority (REF-05 phase 3), this service's period state follows it. The grant reads
  this service's state; if the two ever disagree the grant is only as current as the mirror.
- No grant is needed to supersede a run that is not CERTIFIED (the plain reperform route).

## Rollback

Turn the flag off. `000027.down` keeps the table and its rows and drops only the lifecycle guard.
