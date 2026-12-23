-- Down refused once historical evidence has been recorded: the records are the audit trail.
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM contract_historical_evidence) THEN
        RAISE EXCEPTION 'down refused: contract_historical_evidence holds audit records';
    END IF;
END
$$;
BEGIN;
DROP TABLE IF EXISTS contract_historical_evidence;
DROP FUNCTION IF EXISTS contract_historical_evidence_guard();
ALTER TABLE contract_jurisdiction_profiles DROP COLUMN IF EXISTS import_source_sha256;
ALTER TABLE ip_review_pack_constraints DROP CONSTRAINT IF EXISTS ck_irpc_pack_lookup;
ALTER TABLE ip_review_pack_constraints DROP COLUMN IF EXISTS pack_lookup_at;
ALTER TABLE ip_review_pack_constraints DROP COLUMN IF EXISTS pack_lookup_detail;
ALTER TABLE ip_review_pack_constraints DROP COLUMN IF EXISTS pack_lookup_status;
ALTER TABLE ip_review_policies DROP COLUMN IF EXISTS retirement_risk_acceptance;
COMMIT;
