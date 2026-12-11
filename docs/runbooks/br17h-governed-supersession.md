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
3. **Execute** `POST .../{request_id}/execute` `{"period_grant_id": "..."}` (action `BANKREC_RUN`). Order: authorise the caller, check the approval is
   live, obtain the close service's period grant, then supersede the run and create the successor DRAFT run in ONE transaction.
4. **Certify the successor** `POST /v1/reconciliation-runs/{successor_run_id}/certify` takes `{"period_grant_id": "...", "protected_fingerprint": "..."}`.
   CTO directive D3.2 asks for a FRESH authorization here: the period authority issues a second single-use grant scoped to the
   SUCCESSOR run id (the grant used at execute is scoped to the old run and is refused). The service consumes it (consumer request
   id `<supersession request id>:certify`, so a retry after a stale fingerprint or a transient failure replays the same
   consumption instead of needing a new grant), records its reference in `certificate_authority_evidence.period_authorization_ref`,
   and fails closed: 400 `period_grant_id_required`, 403 `period_authorization_denied` (including the period's revision having
   moved or the period no longer open), 503 `period_authorization_unavailable`. The store refuses a governed successor
   certified without one (backstop for any other caller). An already certified run replays without a grant; an ordinary run is
   untouched. Migration `000039` adds the column.
5. **Cancel** `POST .../{request_id}/cancel` withdraws a REQUESTED or APPROVED request.

The successor run is certified by someone who is not the requester, the approver or the executor (it joins the run-level
preparer set in `evaluateCertification`).

Every step appends a row to `run_supersession_events` and an outbox fact
(`reconciliation.run.supersession.{requested,approved,rejected,cancelled,executed}`; schemas in `contracts/events/`).
`run_supersession_requests` and its events are never deleted; the database rejects raw-SQL self-approval, skipped steps,
changed request facts and deletes.

With the flag on, the plain `POST /{run_id}/reperform` answers 409 `supersession_requires_governed_request` for a CERTIFIED
run. It still works for runs that are not certified.

## Effective pointer (CTO directive D3.3, migration `000043`)

`effective_run_certificates` names, per account-day, the certificate that proves it. After execution the pointer is
`AMENDMENT_PENDING`: it still names the prior certificate as issued, plus the successor run and request; the day is NOT proven. The
successor's certification (with its fresh grant) promotes the pointer in the same transaction; `effective_run_certificate_history`
records CERTIFIED / AMENDMENT_STARTED / PROMOTED. `period-status` returns `effective_certificates` and `amendment_pending`.
Check: `SELECT * FROM effective_run_certificates WHERE state = 'AMENDMENT_PENDING'` (stuck amendments: a successor that was never
certified; certify it, or let a later run of the day certify, which promotes the pointer).

## Downstream impact and close blockers (CTO directive D3.3/D3.4, migration `000041`)

Executing a supersession marks the later runs of the account that relied on the superseded run's items with an OPEN review
requirement (`GET /v1/reconciliation-runs/{run_id}/review-requirements`). A requirement is resolved with
`POST .../review-requirements/{id}/resolve {"note": "what was reviewed"}` (action `BANKREC_CERTIFY`; the resolver must not be the
request's requester or executor; 403 `separation_of_duties`, 409 `review_requirement_resolved`, 400 `resolution_note_required`).
`period-status` reports `amendment_pending` and `review_required_run_ids` per account; period close should treat either as "not
reconciled". Check: `SELECT * FROM run_review_requirements WHERE status = 'OPEN'`.

## What is NOT built, and why (read before enabling)

- **The period grant is built but not enabled anywhere.** financial-close-svc now has the single-use, scope-bound reperform
  grant (migration `000027`, runbook `docs/runbooks/acc14-reperform-grants.md`, B19, flag `FINCLOSE_REPERFORM_GRANTS`). With
  `BANKREC_RUN_SUPERSEDE_GOVERNED` on, execute takes `{"period_grant_id": "..."}` (400 `period_grant_id_required` otherwise),
  consumes the grant through `close.GrantClient` (identity `BANKREC_SERVICE_PRINCIPAL_ID`, default `bank-reconciliation-svc`)
  and stores the grant reference on the request. It fails closed: a refusal by the close service (expired, consumed, revoked,
  wrong scope, period changed, issuer not independent, no permission) is 403 `period_authorization_denied`; a transport error,
  a 5xx, an unreadable answer, or the close routes being off is 503 `period_authorization_unavailable`. Nothing is written in
  either case, and a retry of the same execute replays the same grant. A grant must be issued by the period authority first.
- The prior certificate is NOT effective while an amendment is pending: execution sets the old run SUPERSEDED immediately (as
  `SupersedeRun` always did) and the pointer says AMENDMENT_PENDING. The effective pointer, its atomic promotion and the downstream
  review requirements ARE built (sections above, migrations `000043` and `000041`); only the directive's literal "prior certificate
  stays effective during the amendment" is not, because it needs per-run line state (SPEC_DEVIATIONS B59). The successor's
  certification consumes a fresh grant (step 4 above); the existing `CheckPeriodOpen` call still runs as well.
- The actions `BANKREC_RUN_SUPERSEDE_REQUEST` and `BANKREC_RUN_SUPERSEDE_APPROVE` are registered by access-control-svc migration
  `000067` (no roles are created: who holds them is the owners' decision).

## Operating it

| Symptom | Meaning | Action |
|---|---|---|
| 404 `governed_supersession_not_enabled` | flag off | none, by design |
| 403 `separation_of_duties` | requester, approver and original certifier are not three different principals | another principal acts |
| 409 `supersession_request_open` | the run already has a REQUESTED or APPROVED request | decide or cancel it |
| 409 `supersession_approval_expired` | more than 24 hours since approval | cancel and request again |
| 400 `period_grant_id_required` | execute named no grant | the period authority issues one; send its id |
| 503 `period_authorization_unavailable` | close service down, grant routes off, or an unreadable answer | nothing was written; retry later |
| 403 `period_authorization_denied` | the close service refused (see its error code in the message) | e.g. the period needs reopening through financial-close, or a fresh grant |

Retrying execute is safe: the grant is idempotent per request, and an already EXECUTED request with the same grant returns
its successor.

## Rollback

`000037.down` keeps both tables and their data, drops only the request lifecycle guard, and leaves the event table
append-only. Turn the flag off first; the plain route then behaves as before.

## Old-certificate record and reperform period check (2026-12-11, migration `000048`, B66)

- **Request records the certificate it amends (D3.1).** `POST .../supersession-requests` accepts optional
  `expected_certificate_fingerprint` (the fingerprint from the certificate manifest the requester reviewed) and `evidence_id`. The
  service reads the run's certificate and manifest itself and records `old_certificate_id`, `old_fingerprint`,
  `old_manifest_sha256`, `expected_fingerprint_verified` and `evidence_id` on the request (and in its `requested` event). A wrong
  expected fingerprint is 412 `certificate_fingerprint_mismatch` and no request is created. Omitting it is allowed and recorded as
  `expected_fingerprint_verified = false`. The database refuses a request naming another run's certificate or a fingerprint that is
  not the manifest's own, and the recorded facts cannot be changed. Requests made before the migration have NULLs.
- **Reperform needs an open period (D3.5).** With `BANKREC_RUN_SUPERSEDE_GOVERNED` on, `POST .../reperform` of a run that is not
  CERTIFIED first validates the period with financial-close-svc exactly as certification does: 409 `period_locked`, or 503
  `close_service_unavailable` (fail closed). A CERTIFIED run still goes through the governed request. With the flag off nothing changes.
- Not done: making the expected fingerprint mandatory (a policy decision), and the literal "prior certificate stays effective".
