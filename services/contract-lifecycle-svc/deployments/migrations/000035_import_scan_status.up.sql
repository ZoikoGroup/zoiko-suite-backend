-- CONTRACT_IMPORT (Q3): an imported executed instrument is quarantined until a malware-scan result is recorded.
-- scan_status is NOT_APPLICABLE for a NATIVE contract. For IMPORTED_UNVERIFIED it is NOT_SCANNED (a scanner is
-- configured, no result yet) or NOT_CONFIGURED (no scanner endpoint) at creation; CLEAN / INFECTED / ERROR are reserved
-- for a recorded scan result. No scanner integration exists yet, so nothing writes those today. Imports created before
-- this migration were never scanned and are backfilled NOT_SCANNED. This does not make an import verifiable: the
-- provenance gate (unverified_import_not_activatable) is unchanged and still refuses every protected action.
BEGIN;

ALTER TABLE contract_jurisdiction_profiles ADD COLUMN IF NOT EXISTS scan_status TEXT NOT NULL DEFAULT 'NOT_APPLICABLE';

UPDATE contract_jurisdiction_profiles SET scan_status = 'NOT_SCANNED'
 WHERE provenance = 'IMPORTED_UNVERIFIED' AND scan_status = 'NOT_APPLICABLE';

ALTER TABLE contract_jurisdiction_profiles DROP CONSTRAINT IF EXISTS ck_cjp_scan_status;
ALTER TABLE contract_jurisdiction_profiles ADD CONSTRAINT ck_cjp_scan_status CHECK (
    scan_status IN ('NOT_APPLICABLE','NOT_SCANNED','NOT_CONFIGURED','CLEAN','INFECTED','ERROR')
    AND ((provenance = 'NATIVE' AND scan_status = 'NOT_APPLICABLE')
      OR (provenance = 'IMPORTED_UNVERIFIED' AND scan_status <> 'NOT_APPLICABLE')));

COMMIT;
