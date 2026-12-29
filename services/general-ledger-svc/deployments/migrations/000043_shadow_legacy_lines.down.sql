-- Migration: 000043_shadow_legacy_lines.down.sql — drops the recorded legacy extracts of the Shadow Ledger equivalence
-- reports. They are evidence: this is refused while any exists.

BEGIN;

DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM shadow_equivalence_legacy_lines) THEN
        RAISE EXCEPTION '000043 down refused: recorded legacy extracts exist and are evidence';
    END IF;
END
$$;

DROP TABLE IF EXISTS shadow_equivalence_legacy_lines;

COMMIT;
