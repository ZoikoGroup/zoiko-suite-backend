-- Jurisdiction code checks: a code is now asked of jurisdiction-rules-svc when it is recorded, and the answer is
-- stored next to it. NOT_CHECKED still means "not asked, or no usable answer"; nothing here says a code is valid
-- unless the rules service said so. History rows are not rewritten: rows written before this migration keep
-- NOT_CHECKED.
BEGIN;

ALTER TABLE permit_lead_profiles DROP CONSTRAINT IF EXISTS ck_permit_lead_check;
ALTER TABLE permit_lead_profiles ADD CONSTRAINT ck_permit_lead_check CHECK (jurisdiction_check IN
    ('NOT_CHECKED','NOT_APPLICABLE','VERIFIED','UNKNOWN_TO_RULES_SERVICE','RETIRED','AMBIGUOUS'));

ALTER TABLE permits ADD COLUMN IF NOT EXISTS jurisdiction_check TEXT NOT NULL DEFAULT 'NOT_CHECKED';
ALTER TABLE permits ADD CONSTRAINT ck_permit_jur_check CHECK (jurisdiction_check IN
    ('NOT_CHECKED','VERIFIED','UNKNOWN_TO_RULES_SERVICE','RETIRED','AMBIGUOUS'));

COMMIT;
