BEGIN;
DROP TRIGGER IF EXISTS trg_hold_events_append_only ON hold_events;
DROP FUNCTION IF EXISTS hold_events_append_only();
DROP TABLE IF EXISTS hold_events;
DROP INDEX IF EXISTS idx_legal_holds_review;
DROP INDEX IF EXISTS idx_legal_holds_scope;
-- Holds that only exist in the newer statuses cannot satisfy the old constraint:
-- keep them protecting (ACTIVE) or closed (RELEASED) rather than lose them.
UPDATE legal_holds SET hold_status = 'ACTIVE' WHERE hold_status = 'RELEASE_PENDING';
UPDATE legal_holds SET hold_status = 'RELEASED' WHERE hold_status IN ('VOIDED','DRAFT','APPROVAL_PENDING');
ALTER TABLE legal_holds DROP CONSTRAINT IF EXISTS legal_holds_status_check;
ALTER TABLE legal_holds ADD CONSTRAINT legal_holds_status_check CHECK (hold_status IN ('ACTIVE','RELEASED')) NOT VALID;
ALTER TABLE legal_holds DROP CONSTRAINT IF EXISTS legal_holds_review_cadence_check;
CREATE INDEX idx_legal_holds_scope ON legal_holds (record_class, tenant_id, entity_ref) WHERE hold_status = 'ACTIVE';
ALTER TABLE legal_holds
    DROP COLUMN IF EXISTS void_reason, DROP COLUMN IF EXISTS voided_at, DROP COLUMN IF EXISTS voided_by_principal_id,
    DROP COLUMN IF EXISTS release_reason, DROP COLUMN IF EXISTS release_requested_at, DROP COLUMN IF EXISTS release_requested_by_principal_id,
    DROP COLUMN IF EXISTS activated_at, DROP COLUMN IF EXISTS approved_at, DROP COLUMN IF EXISTS approved_by_principal_id,
    DROP COLUMN IF EXISTS submitted_at, DROP COLUMN IF EXISTS submitted_by_principal_id, DROP COLUMN IF EXISTS revision,
    DROP COLUMN IF EXISTS last_reviewed_at, DROP COLUMN IF EXISTS next_review_at, DROP COLUMN IF EXISTS review_cadence_days,
    DROP COLUMN IF EXISTS owner_principal_id, DROP COLUMN IF EXISTS title, DROP COLUMN IF EXISTS matter_ref;
COMMIT;
