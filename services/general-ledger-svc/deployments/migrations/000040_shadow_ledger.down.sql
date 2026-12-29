-- Migration: 000040_shadow_ledger.down.sql — drops the Shadow Ledger equivalence reports. They are evidence: this is
-- refused while any exists.

BEGIN;

DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM shadow_equivalence_reports) THEN
        RAISE EXCEPTION '000040 down refused: shadow equivalence reports exist and are evidence';
    END IF;
END
$$;

DROP TABLE IF EXISTS shadow_equivalence_lines;
DROP TABLE IF EXISTS shadow_equivalence_reports;

COMMIT;
