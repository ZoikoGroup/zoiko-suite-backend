# Runbook: BR-17h, governed supersession of a certified run

Source: CTO decision directive ZS-BNK05-CTO-001 D3 (proposed 2026-12-09; Finance Controls, Accounting and the
financial-close owner have not signed). Migration `000037`. SPEC_DEVIATIONS B53. Flag `BANKREC_RUN_SUPERSEDE_GOVERNED`
(default off).

## What it does

A CERTIFIED run is corrected through four recorded steps instead of one call:

1. **Request** `POST /v1/reconciliation-runs/{run_id}/supersession-requests` `{"reason": "..."}` (action
   `BANKREC_RUN_SUPERSEDE_REQUEST`). The run must be CERTIFIED; the requester may not be the run's certifier. One open
   request per run.
2. **Decision** `POST .../{request_id}/decision` `{"decision": "APPROVE"|"REJECT", "note": "..."}` (action
   `BANKREC_RUN_SUPERSEDE_APPROVE`, `If-Match` required). The approver must differ from the requester and from the original
   certifier. A rejection needs a note. An approval is executable for 24 hours.
3. **Execute** `POST .../{request_id}/execute` (action `BANKREC_RUN`). Order: authorise the caller, check the approval is
   live, obtain the close service's period grant, then supersede the run and create the successor DRAFT run in ONE transaction.
4. **Cancel** `POST .../{request_id}/cancel` withdraws a REQUESTED or APPROVED request.

The successor run is certified by someone who is not the requester, the approver or the executor (it joins the run-level
preparer set in `evaluateCertification`).

Every step appends a row to `run_supersession_events` and an outbox fact
(`reconciliation.run.supersession.{requested,approved,rejected,cancelled,executed}`; schemas in `contracts/events/`).
`run_supersession_requests` and its events are never deleted; the database rejects raw-SQL self-approval, skipped steps,
changed request facts and deletes.

With the flag on, the plain `POST /{run_id}/reperform` answers 409 `supersession_requires_governed_request` for a CERTIFIED
run. It still works for runs that are not certified.

## What is NOT built, and why (read before enabling)

- **The period grant does not exist.** The directive requires a short-lived, single-use grant from financial-close, scoped to
  tenant, entity, book, period, account, action, run, certificate and period revision, consumed atomically, failing closed.
  financial-close-svc has period status, a reopen-request/approval flow and period events, and no such grant or period
  revision. A read-only status call is not an authorization, so none is wired: with the flag on, **execute answers 503
  `period_authorization_unavailable`**. Requests and approvals work. The port is `domain.PeriodAuthorizer`
  (`Consume(ctx, scope)`, idempotent per request id, fail closed). When financial-close defines the grant, implement that
  interface and pass it to `Handler.WithGovernedSupersession`.
- The prior certificate is not kept "effective with an amendment-pending flag" until a successor certifies: execution sets
  the old run SUPERSEDED immediately (as `SupersedeRun` always did), so the period has no CERTIFIED run for the account and
  close sign-off is blocked by absence. No atomic effective-pointer promotion, no downstream-impact marking (the
  `supersession.executed` event is the signal), no period re-check at the successor's certification (it needs the grant).
- The actions `BANKREC_RUN_SUPERSEDE_REQUEST` and `BANKREC_RUN_SUPERSEDE_APPROVE` must be registered in authorization-svc
  before anyone can use the routes.

## Operating it

| Symptom | Meaning | Action |
|---|---|---|
| 404 `governed_supersession_not_enabled` | flag off | none, by design |
| 403 `separation_of_duties` | requester, approver and original certifier are not three different principals | another principal acts |
| 409 `supersession_request_open` | the run already has a REQUESTED or APPROVED request | decide or cancel it |
| 409 `supersession_approval_expired` | more than 24 hours since approval | cancel and request again |
| 503 `period_authorization_unavailable` | no grant (contract missing, or close service down/changed period revision) | nothing was written; retry later |
| 403 `period_authorization_denied` | the close service refused | the period needs reopening through financial-close |

Retrying execute is safe: the grant is idempotent per request, and an already EXECUTED request with the same grant returns
its successor.

## Rollback

`000037.down` keeps both tables and their data, drops only the request lifecycle guard, and leaves the event table
append-only. Turn the flag off first; the plain route then behaves as before.
