-- Jurisdiction code checks: a code is now asked of jurisdiction-rules-svc when it is recorded, and the answer is
-- stored next to it. NOT_CHECKED still means "not asked, or no usable answer"; nothing here says a code is valid
-- unless the rules service said so. History rows are not rewritten: rows written before this migration keep
-- NOT_CHECKED.
BEGIN;

ALTER TABLE ip_lead_profiles DROP CONSTRAINT IF EXISTS ck_ip_lead_check;
ALTER TABLE ip_lead_profiles ADD CONSTRAINT ck_ip_lead_check CHECK (jurisdiction_check IN
    ('NOT_CHECKED','NOT_APPLICABLE','VERIFIED','UNKNOWN_TO_RULES_SERVICE','RETIRED','AMBIGUOUS'));

ALTER TABLE ip_asset_territories DROP CONSTRAINT IF EXISTS ck_ip_territory_check;
ALTER TABLE ip_asset_territories ADD CONSTRAINT ck_ip_territory_check CHECK (code_check IN
    ('NOT_CHECKED','VERIFIED','UNKNOWN_TO_RULES_SERVICE','RETIRED','AMBIGUOUS'));

-- The country of a priority claim is checked the same way, once, when the claim is recorded.
ALTER TABLE ip_assets ADD COLUMN IF NOT EXISTS priority_country_check TEXT NOT NULL DEFAULT 'NOT_CHECKED';
ALTER TABLE ip_assets ADD CONSTRAINT ck_ip_priority_country_check CHECK (priority_country_check IN
    ('NOT_CHECKED','VERIFIED','UNKNOWN_TO_RULES_SERVICE','RETIRED','AMBIGUOUS'));

COMMIT;
