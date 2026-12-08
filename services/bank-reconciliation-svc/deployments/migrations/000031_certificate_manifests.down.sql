-- Migration: 000031_certificate_manifests.down.sql
-- Rolls back BR-17e. DESTRUCTIVE for the new evidence: the manifests and the evidence-sequence stamps are
-- dropped with their tables and columns. Certificates, groups and items themselves are untouched. Take a backup
-- of reconciliation_certificate_manifests first if any certificate has been issued since the up migration.

BEGIN;

SET LOCAL lock_timeout = '10s';

DROP TRIGGER IF EXISTS trg_certificate_requires_manifest ON reconciliation_certificates;
DROP TRIGGER IF EXISTS trg_stamp_certificate ON reconciliation_certificates;
DROP TRIGGER IF EXISTS trg_stamp_item_evidence ON reconciling_items;
DROP TRIGGER IF EXISTS trg_stamp_group_evidence ON bank_match_groups;
DROP TABLE IF EXISTS reconciliation_certificate_manifests;
ALTER TABLE reconciliation_certificates DROP CONSTRAINT IF EXISTS certificates_cutoff_required;
ALTER TABLE reconciliation_certificates DROP COLUMN IF EXISTS evidence_cutoff_seq;
ALTER TABLE reconciling_items DROP COLUMN IF EXISTS cleared_seq;
ALTER TABLE reconciling_items DROP COLUMN IF EXISTS decided_seq;
ALTER TABLE bank_match_groups DROP COLUMN IF EXISTS reversed_seq;
ALTER TABLE bank_match_groups DROP COLUMN IF EXISTS decided_seq;
DROP FUNCTION IF EXISTS guard_certificate_has_manifest();
DROP FUNCTION IF EXISTS guard_certificate_manifest();
DROP FUNCTION IF EXISTS bankrec_stamp_certificate();
DROP FUNCTION IF EXISTS bankrec_stamp_item_evidence();
DROP FUNCTION IF EXISTS bankrec_stamp_group_evidence();
DROP SEQUENCE IF EXISTS bankrec_evidence_seq;

COMMIT;
