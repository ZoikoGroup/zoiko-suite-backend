-- 000020 down: refused while any certification has ever been recorded (its history would be lost) or an
-- OWNERSHIP_SNAPSHOT_CERTIFICATION containment switch exists (the narrower class constraint could not be re-applied, and a
-- rollback must never silently release a containment).
DO $$
BEGIN
    IF to_regclass('cap_table_certifications') IS NOT NULL
       AND EXISTS (SELECT 1 FROM cap_table_certifications) THEN
        RAISE EXCEPTION '000020 down refused: cap_table_certifications holds rows; their history must not be dropped silently';
    END IF;
    IF to_regclass('legal_containment_switches') IS NOT NULL
       AND EXISTS (SELECT 1 FROM legal_containment_switches WHERE command_class = 'OWNERSHIP_SNAPSHOT_CERTIFICATION') THEN
        RAISE EXCEPTION '000020 down refused: OWNERSHIP_SNAPSHOT_CERTIFICATION containment switches exist; they cannot be dropped silently';
    END IF;
END
$$;
BEGIN;
ALTER TABLE legal_containment_switches DROP CONSTRAINT IF EXISTS ck_containment_class;
ALTER TABLE legal_containment_switches ADD CONSTRAINT ck_containment_class CHECK (command_class IN ('SHARE_FILING_CERTIFICATION'));
DROP TABLE IF EXISTS cap_table_certification_evidence;
DROP TABLE IF EXISTS cap_table_certification_history;
DROP TABLE IF EXISTS cap_table_certifications;
DROP FUNCTION IF EXISTS cap_table_certification_append_only();
DROP FUNCTION IF EXISTS cap_table_certification_guard();
COMMIT;
