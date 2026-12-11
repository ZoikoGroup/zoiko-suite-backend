# Runbook: BR-13 (remainder), the certification protected-field fingerprint

Source: CTO decision directive ZS-BNK05-CTO-001 (2026-12-09), D1, proposed and pending the named owners' sign-off
(Architecture engineer, Finance Controls). Requirement: ZS-SVC-E-001 §4 "Approval/finality/certification commands
bind a protected-field fingerprint". Migration `000035`. SPEC_DEVIATIONS B50.

## What it does

A certifier reviews a **certification preview** and certifies with the **fingerprint** of what they reviewed. If the
evidence changed in between, the certification is refused and nothing is written.

1. `GET /v1/reconciliation-runs/{run_id}/certification-preview` returns, from one REPEATABLE READ read-only snapshot
   and with no lock taken: `eligible`, `blockers` (business reasons, when not eligible), the counts and balance result,
   `protected_fingerprint` and `fingerprint_version`. The `ETag` header is the run version.
2. `POST .../certify` with `If-Match` (the ETag), `Idempotency-Key`, and body `{"protected_fingerprint": "<hex>"}`.
3. Under the exclusive account locks the service recomputes the fingerprint from the same code and compares:
   - different: **412 `fingerprint_mismatch`**; no certificate, no run change, no event, key not consumed;
   - absent while `BANKREC_REQUIRE_CERT_FINGERPRINT=true`: **428 `fingerprint_required`**;
   - stale `If-Match`: 412 `stale_version` (unchanged).
   The client value is only compared, never stored or trusted.
4. The recomputed digest is stored on the append-only manifest (`protected_fingerprint`, `fingerprint_version`) and
   inside the hashed manifest text (manifest schema 2). A retry of a certified run returns the original certificate.

## What is bound (fingerprint version 1)

SHA-256 over the RFC 8785 canonical JSON of: tenant, legal entity, bank account, statement date, run id, and the review
evidence: population (ids, versions, source watermarks, line counts, totals, bank and book population hashes, opening
and closing balances), policy (id, version, limits), matching-rule pin (rule set, version, digest, tolerance), matched
bank lines, confirmed groups (members' ids, method, decided/executed by), every book line with its state, every
carried item the balance proof counted (id, amount, status, evidence sequence numbers), the balance proof and the
counts the decision used. Amounts are decimal strings; sets are sorted; no floats. The same code builds the manifest's
evidence, so the fingerprint binds exactly what the manifest later states.

Not in it: the certificate's own id, certifier and time, which do not exist at review. Whether the exact field set
meets Finance Controls' schema is the directive's open confirmation (Finance Controls "confirms exact field schema");
a change is a new `fingerprint_version`, never an edit of version 1.

## Deploying

- Migration `000035` adds two nullable columns and two checks to the manifest table; no rewrite. Manifests written
  before it have no fingerprint column value (append-only; not backfilled).
- `BANKREC_REQUIRE_CERT_FINGERPRINT` defaults to `false`, so existing callers keep working. Turn it on when the console
  and any other caller send the fingerprint. A fingerprint that IS sent is verified in either mode.
- The preview checks the same permission as certify and the same certifier independence.

## Monitoring

Rate of 412 `fingerprint_mismatch` (reviewers racing writers, expected to be small) and 428 `fingerprint_required`
(callers not yet updated).

## Rollback

`000035_certification_fingerprint.down.sql` drops the two columns and checks. Nothing is lost: the fingerprint is also
inside each schema-2 manifest's hashed text. While rolled back the service would fail to insert manifests, so roll
the code back first.

## Not done

| Gap | Note |
|---|---|
| Fingerprint on the run GET itself | The directive says "return protected_fingerprint and strong ETag"; delivered on a dedicated preview endpoint so ordinary run reads do not compute the evidence |
| Child edits invalidating the run version | The fingerprint covers child state, so a child change is caught at certify even though the run row's ETag does not move |
| Attestation actor/time and review evidence | Built 2026-12-11 (migration `000047`, see below) |
| Close authorization at certify (D1.6) | The period check exists; the fenced authorization is D3 |

## Certification attestation (2026-12-11, migration `000047`, B65)

D1.6 asks to "record attestation actor/time and review evidence". Every certification now also writes one append-only row to
`reconciliation_certification_attestations`, in the certification transaction under the same exclusive locks: the certifier of
record, the database time, the **review basis**, the fingerprint and its version, the run version the certifier saw (the ETag) and
the digest of the manifest the certificate was issued on.

- `FINGERPRINT_VERIFIED`: the certifier sent the fingerprint of the preview they reviewed and the locked recomputation matched.
- `NO_FINGERPRINT`: certified without one (possible only while `BANKREC_REQUIRE_CERT_FINGERPRINT` is off). The record says so
  plainly: this certification was not bound to a reviewed snapshot. Count them to see who still needs to move to the preview flow:
  `SELECT attested_by, count(*) FROM reconciliation_certification_attestations WHERE review_basis = 'NO_FINGERPRINT' GROUP BY 1;`
- Read it: `GET /v1/reconciliation-runs/{run_id}/certification-attestation` (404 for a certificate issued before this migration:
  nothing is backfilled, append-only evidence is not invented afterwards).
- The database refuses a row whose attestor is not the certificate's certifier, whose manifest digest or fingerprint is not the
  manifest the certificate was issued on, or that is written without the exclusive account locks; it can never be updated or deleted.

A fingerprint is a hash, not a digital signature or proof of human review by itself (directive D1.5): this records what was bound,
by whom and when. Rollback: `000047_certification_attestations.down.sql` drops the table; the fingerprint stays on the manifest.
