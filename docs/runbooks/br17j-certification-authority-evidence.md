# BR-17j: certification authority and SoD evidence

Every new certificate has one `certificate_authority_evidence` row, written in the certificate's own transaction.

## What is recorded
Certifier, run version, the PDP decision for `BANKREC_CERTIFY` (decision id, basis, policy set version, obligations,
reason codes, expiry, time decided), the SoD result (`PASSED`) and the sorted preparer set the certifier was tested
against. Read it: `GET /v1/reconciliation-runs/{run_id}/certificate-authority` (404 for uncertified runs and for
certificates issued before migration `000038`; those are never back-filled).

## Refusals at certify
| Response | Meaning | Action |
|---|---|---|
| 403 `authorization_denied` | PDP did not grant | normal |
| 503 `authorization_service_unavailable` | no usable decision (outage, bad response, grant without decision id) | retry; nothing is certified without the PDP |
| 403 `unmet_authorization_obligation` | decision carries an obligation this service does not know | IAM/Finance Controls: add it to `knownObligation` (`internal/domain/authority_evidence.go`) only after deciding how it is honoured |
| 403 `authority_decision_expired` | the decision lapsed before the certificate was written | certify again |

## Checks
- Evidence for a run: the endpoint above, or `SELECT * FROM certificate_authority_evidence WHERE run_id = ...`.
- Certificates without evidence (all issued before the migration): `SELECT count(*) FROM reconciliation_certificates c LEFT JOIN certificate_authority_evidence e USING (certificate_id) WHERE e.certificate_id IS NULL;`
- `decision_captured = false` means the certify call came through a client that cannot return a decision; the production client always can, so any such row after rollout is a defect to investigate.

## Rollback
Migration `000038` down keeps the table and rows (still append-only). The previous service version ignores it. Nothing else changes.

## Not covered
`matched_grants` / `negative_controls` (not in `/v1/authorize`), the same evidence for supersession approve/execute, and
the confirmed obligation list. See SPEC_DEVIATIONS B55.
