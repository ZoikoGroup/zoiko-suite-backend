BEGIN;

ALTER TABLE ip_assets DROP CONSTRAINT IF EXISTS ck_ip_priority_country_check;
ALTER TABLE ip_assets DROP COLUMN IF EXISTS priority_country_check;

-- The territory and profile rows are history that is not rewritten, so rows carrying a newer value cannot be put
-- back: refuse instead.
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM ip_lead_profiles WHERE jurisdiction_check IN ('NOT_APPLICABLE','RETIRED','AMBIGUOUS'))
       OR EXISTS (SELECT 1 FROM ip_asset_territories WHERE code_check IN ('RETIRED','AMBIGUOUS')) THEN
        RAISE EXCEPTION 'rows hold jurisdiction check values that 000020/000021 do not allow; they cannot be rewritten';
    END IF;
END $$;

ALTER TABLE ip_asset_territories DROP CONSTRAINT IF EXISTS ck_ip_territory_check;
ALTER TABLE ip_asset_territories ADD CONSTRAINT ck_ip_territory_check CHECK (code_check IN
    ('NOT_CHECKED','VERIFIED','UNKNOWN_TO_RULES_SERVICE'));
ALTER TABLE ip_lead_profiles DROP CONSTRAINT IF EXISTS ck_ip_lead_check;
ALTER TABLE ip_lead_profiles ADD CONSTRAINT ck_ip_lead_check CHECK (jurisdiction_check IN
    ('NOT_CHECKED','VERIFIED','UNKNOWN_TO_RULES_SERVICE'));

COMMIT;
