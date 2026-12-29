# Runbook: BR-17e, certificate manifests, the evidence sequence and the database clock

**Service:** bank-reconciliation-svc (BNK-05)
**When:** once, when migration `000031_certificate_manifests` and the BR-17e build are deployed. Needs BR-17c and BR-17d (`000029`, `000030`).
**Changes data:** adds columns and a table; rewrites no row. **The down migration is destructive** (see Rollback).

## What changed

1. **Every run-based certificate is stored with a manifest** (`reconciliation_certificate_manifests`), written by
   `CertifyRun` in the same transaction under the exclusive account locks. It is the evidence the certificate was
   issued on, as **canonical JSON (RFC 8785)** with its **SHA-256**, and the database re-verifies the digest over
   the stored text, so a manifest that does not hash to its own digest cannot be stored. A certificate cannot
   commit without it (a deferred constraint), and a manifest cannot be updated or deleted. Money is always a
   decimal string, never a number.
   It records: the certificate's identity and the database time it was certified; the population (hashes, line
   counts, totals, sources, watermarks, statement balances); the policy it was judged against; the matching rules in
   force (rule version, digest, tolerance), if any; the ids of the matched bank lines; the confirmed match groups
   that matched them (method, who decided, evidence sequence); every book line with its state (MATCHED,
   APPROVED_ITEM, UNRESOLVED) and the item that explained it; the carried-forward reconciling items the balance
   proof counted (amount, status when counted, the run that declared them, evidence sequence); the items this
   certification cleared; the balance proof's figures; the counts the certification used; and who prepared the run.
2. **An evidence sequence** (`bankrec_evidence_seq`) orders decisions with no application clock involved:
   `decided_seq` on a match group (confirmed or rejected) and on a reconciling item (approved or rejected),
   `reversed_seq` on a group, `cleared_seq` on an item, and `evidence_cutoff_seq` on a certificate (taken under the
   exclusive locks: every decision with a smaller number had already committed). Triggers stamp them, so no caller
   can supply or forge one. Rows that existed before this migration have NULL: they predate every cutoff.
3. **The database clock.** `decided_at`, `reversed_at`, `cleared_at` and (for a run-based certificate)
   `certified_at` are overwritten by `clock_timestamp()`; any value a caller supplies is discarded.
4. **A read API:** `GET /v1/reconciliation-runs/{run_id}/certificate-manifest` returns `manifest_text` (the exact
   text that was hashed), `manifest_sha256`, `schema_version` and `evidence_cutoff_seq`. 404
   `certificate_manifest_not_found` for a run that was never certified or was certified before this migration.
   To verify, hash `manifest_text` as UTF-8 and compare with `manifest_sha256`.

## Before deploying

- **The runtime role needs USAGE on `bankrec_evidence_seq`.** The triggers call `nextval()` as the invoking role.
  The migration grants it to `app_bank_reconciliation` when that role exists, and `create-app-roles.sh` sets default
  privileges for sequences the owner creates. If the service uses another role, grant it:
  `GRANT USAGE, SELECT ON SEQUENCE bankrec_evidence_seq TO <role>;`. Without it every group confirm, item decision
  and certification fails with "permission denied for sequence".
- **Certificates issued before this migration have no manifest** and none can be reconstructed. Their runs answer
  404 on the new endpoint. This is by design, not a fault.
- Anything other than this service that inserts into `reconciliation_certificates` for a run (a data-fix script)
  will now be refused at commit unless it also writes the manifest.

## After deploying

- A **certification** now writes one more row (a few KB for a typical day; it grows with the number of lines and
  book items, because every matched line id and every book line is listed). Watch certification latency on the
  largest accounts. The manifest query count is eight reads and one insert, all inside the existing transaction.
- `certificate_manifest_required` or `evidence_insert_guard` in the store logs is a bug or an unapproved writer.
- `certificate_manifest_corrupt` (500) means the stored text no longer matches its digest. The database refuses to
  store such a row, so this means the table was changed outside the service. Treat it as a security event.

## Rollback

`000031_certificate_manifests.down.sql` keeps the evidence: the manifests are renamed
`reconciliation_certificate_manifests_retained` and stay append-only (a trigger refuses UPDATE and DELETE); the
evidence-sequence columns and the sequence stay. It removes behaviour only (the stamping triggers, the deferred
"certificate needs its manifest" check, the manifest guards). Applying `000031` again renames the table back, so a down
then up loses nothing. While rolled back, decisions are no longer numbered or clocked by the database and a certificate
can be written without a manifest.

## Limits (tracked, not hidden)

| Limit | Note |
|---|---|
| The manifest lists every matched line id and every book line | Size grows with the day. A 50,000-line day is a few MB of text; if that proves too large, a manifest schema version 2 can store digests of the lists, never an edit of version 1 |
| The manifest content (what it holds, the hash, the retention) needs approval from Evidence, Finance Controls and Platform Architecture | Built as specified in the tracker; the content is versioned precisely so it can change |
| Retention: no purge exists, and the manifests are append-only | Decide the policy before data grows |
| Period authorisation (BR-17h) is not in the manifest yet | It will be added as schema version 2 when BR-17h exists |
| `Item cleared by an earlier-dated run` (BR-17f) is recorded, not prevented | The manifest shows what the certificate counted; the rule itself waits for Accounting |
