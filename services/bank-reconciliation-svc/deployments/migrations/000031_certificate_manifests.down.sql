-- Migration: 000031_certificate_manifests.down.sql
-- Rolls back BR-17e WITHOUT deleting evidence (ZS-QA-001 §18: "No rollback plan may depend on deleting
-- posted/regulated records"; ZS-CONTROL-001 inv 13: no system may silently delete supporting evidence).
--
--   * the manifests are KEPT: the table is renamed reconciliation_certificate_manifests_retained and made
--     append-only again (a trigger refuses UPDATE and DELETE), so nothing a certificate was issued on is lost;
--   * the evidence-sequence columns (decided_seq, reversed_seq, cleared_seq, evidence_cutoff_seq) and the sequence
--     are KEPT: they are recorded facts about when decisions happened;
--   * what is removed is behaviour only: the stamping triggers (decisions are no longer numbered or clocked by the
--     database), the deferred "a certificate needs its manifest" check and the manifest guards.
--
-- The matching up migration finds the retained table and renames it back, so a down then up loses nothing.

BEGIN;

SET LOCAL lock_timeout = '10s';

DROP TRIGGER IF EXISTS trg_certificate_requires_manifest ON reconciliation_certificates;
DROP TRIGGER IF EXISTS trg_stamp_certificate ON reconciliation_certificates;
DROP TRIGGER IF EXISTS trg_stamp_item_evidence ON reconciling_items;
DROP TRIGGER IF EXISTS trg_stamp_group_evidence ON bank_match_groups;
DROP TRIGGER IF EXISTS trg_guard_certificate_manifest ON reconciliation_certificate_manifests;
ALTER TABLE reconciliation_certificates DROP CONSTRAINT IF EXISTS certificates_cutoff_required;

DO $do$
BEGIN
    IF to_regclass('reconciliation_certificate_manifests') IS NOT NULL
       AND to_regclass('reconciliation_certificate_manifests_retained') IS NULL THEN
        ALTER TABLE reconciliation_certificate_manifests RENAME TO reconciliation_certificate_manifests_retained;
    END IF;
END $do$;

CREATE OR REPLACE FUNCTION bankrec_reject_retained_change() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    RAISE EXCEPTION 'retained certificate manifests are append-only evidence and can never be updated or deleted';
END $$;

DROP TRIGGER IF EXISTS trg_retained_manifests_immutable ON reconciliation_certificate_manifests_retained;
CREATE TRIGGER trg_retained_manifests_immutable BEFORE UPDATE OR DELETE ON reconciliation_certificate_manifests_retained
    FOR EACH ROW EXECUTE FUNCTION bankrec_reject_retained_change();

DROP FUNCTION IF EXISTS guard_certificate_has_manifest();
DROP FUNCTION IF EXISTS guard_certificate_manifest();
DROP FUNCTION IF EXISTS bankrec_stamp_certificate();
DROP FUNCTION IF EXISTS bankrec_stamp_item_evidence();
DROP FUNCTION IF EXISTS bankrec_stamp_group_evidence();

COMMIT;
