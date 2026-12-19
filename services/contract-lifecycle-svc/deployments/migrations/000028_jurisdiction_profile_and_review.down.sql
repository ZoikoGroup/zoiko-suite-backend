-- Fails (by design) if a JURISDICTION review or policy row exists: those tables are append-only.
BEGIN;
DROP TABLE IF EXISTS contract_jurisdiction_profiles;
DROP FUNCTION IF EXISTS contract_jurisdiction_profile_guard();
ALTER TABLE contract_review_policies DROP CONSTRAINT IF EXISTS ck_policy_kind;
ALTER TABLE contract_review_policies ADD CONSTRAINT ck_policy_kind CHECK (review_kind IN
    ('COMMERCIAL','FINANCE','TAX','SECURITY','PRIVACY','PROCUREMENT'));
ALTER TABLE contract_reviews DROP CONSTRAINT IF EXISTS ck_review_kind;
ALTER TABLE contract_reviews ADD CONSTRAINT ck_review_kind CHECK (review_kind IN
    ('COMMERCIAL','FINANCE','TAX','SECURITY','PRIVACY','PROCUREMENT'));
COMMIT;
