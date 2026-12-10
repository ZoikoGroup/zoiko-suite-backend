# Runbook: BR-17i / BR-06, the legacy statement completion route

Source: CTO decision directive ZS-BNK05-CTO-001 D6.2 (proposed 2026-12-09; the console owner, BNK-05 API owner and
Finance Controls have not signed). SPEC_DEVIATIONS B54. No migration.

## The problem

`POST /v1/bank-accounts/{bank_account_id}/statements/{statement_date}/complete` certifies a statement from a count of
matched lines. It has no frozen population, balance proof, policy or run, so it can issue a certificate the run workflow
would refuse. A day can also carry both a legacy certificate and a run certificate.

## What was added (all default to today's behaviour)

| Setting | Values | Effect |
|---|---|---|
| `BANKREC_LEGACY_COMPLETE_MODE` | `allow` (default) | unchanged |
| | `guarded` | refuse (409 `run_workflow_in_use`) when the account-day has a live reconciliation run (any status except SUPERSEDED or FAILED). Takes the account-day lock first, so it cannot race a run starting. A retry of a completion that already happened still returns its certificate |
| | `block` | refuse every completion (409 `legacy_completion_disabled`, with `Link: </v1/reconciliation-runs>; rel="successor-version"`). Authorization is still checked first |
| `BANKREC_LEGACY_DEPRECATION_AT` | RFC 3339 time, unset by default | adds `Deprecation: @<unix seconds>` (RFC 9745) and the successor-version `Link` to every response of the route, errors included |

An invalid mode or date stops startup. No `Sunset` header is ever sent from this service: the directive says no Sunset date until
one is agreed, and no date is invented. The route is not removed and never answers 410: that needs the console owner's approval,
a client inventory, finished migration, zero legitimate calls over at least a full close cycle (proposed 30 days) and a rollback
rehearsal.

## Operator route

Use the run workflow: `POST /v1/reconciliation-runs` (start), bind policy, freeze, match, review the balance proof and
`GET .../certification-preview`, then `POST .../certify`. A day that already has a legacy certificate is not blocked from
starting a run; reconcile that with Finance Controls before switching a tenant to `block`.

## Before turning on `guarded` or `block`

Find who still calls the route (gateway logs, per tenant, over a full close cycle). Switching `block` on while the console
still uses it stops its Complete button; do it per environment, after the console owner's P0 status and copy fix.

## Rollback

Set `BANKREC_LEGACY_COMPLETE_MODE=allow` and restart. Nothing is stored, so nothing needs undoing.

## Update 2026-12-10: PENDING_CONFIRMATION no longer passes legacy completion (B64)

The legacy `CompleteStatement` counted only `UNMATCHED` lines, so a statement whose lines were `PENDING_CONFIRMATION` (a maker
proposed a match, no checker had confirmed it) could be declared reconciled in every mode. It now counts `UNMATCHED` and
`PENDING_CONFIRMATION` and answers 422 `statement_incomplete` ("... still unmatched or awaiting confirmation"). `EXCEPTION`
lines still do not block the legacy declaration (documented legacy behaviour), but they are not matches; the console now says so.
Callers that were declaring statements with proposals still pending will be refused until the checker confirms or the proposal is
dealt with. Check before relying on it:

```sql
SELECT tenant_id, bank_account_id, statement_date, count(*) FROM statement_lines
WHERE status = 'PENDING_CONFIRMATION' GROUP BY 1,2,3;
```

Console (zoiko-suite-frontend-platform, D6.3 P0): the status model (`lib/api/statement-line-status.ts`) knows all four statuses,
renders an unrecognised status read-only and counts it as undecided, and the completion copy no longer says an exception is
resolved. The run panel (create, bind, freeze, certify, items, groups) is not built: the directive sequences it after D1 to D5
are signed and API-ready.
