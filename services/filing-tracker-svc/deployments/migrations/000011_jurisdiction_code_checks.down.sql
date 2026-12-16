BEGIN;

ALTER TABLE permits DROP CONSTRAINT IF EXISTS ck_permit_jur_check;
ALTER TABLE permits DROP COLUMN IF EXISTS jurisdiction_check;

-- The profile history is append-only, so rows carrying a newer value cannot be rewritten back: refuse instead.
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM permit_lead_profiles WHERE jurisdiction_check IN ('NOT_APPLICABLE','RETIRED','AMBIGUOUS')) THEN
        RAISE EXCEPTION 'permit_lead_profiles holds jurisdiction_check values that 000010 does not allow; they cannot be rewritten';
    END IF;
END $$;
ALTER TABLE permit_lead_profiles DROP CONSTRAINT IF EXISTS ck_permit_lead_check;
ALTER TABLE permit_lead_profiles ADD CONSTRAINT ck_permit_lead_check CHECK (jurisdiction_check IN
    ('NOT_CHECKED','VERIFIED','UNKNOWN_TO_RULES_SERVICE'));

COMMIT;
