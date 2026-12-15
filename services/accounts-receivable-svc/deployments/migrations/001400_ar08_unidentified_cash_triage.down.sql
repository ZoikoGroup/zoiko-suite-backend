-- Migration: 001400_ar08_unidentified_cash_triage.down.sql
-- Refused while a case has left OPEN/INVESTIGATING/REVERSED (its resolution data would be lost).
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM ar08_unidentified_cash WHERE status IN ('RESOLVED','REFERRED_TO_TREASURY')) THEN
        RAISE EXCEPTION '001400 down refused: resolved unidentified-cash cases exist';
    END IF;
END $$;
DROP TABLE IF EXISTS ar08_unidentified_cash_events;
ALTER TABLE ar08_unidentified_cash DROP CONSTRAINT IF EXISTS ar08_unidentified_sod;
ALTER TABLE ar08_unidentified_cash DROP CONSTRAINT IF EXISTS ar08_unidentified_shape;
ALTER TABLE ar08_unidentified_cash DROP CONSTRAINT IF EXISTS ar08_unidentified_status;
ALTER TABLE ar08_unidentified_cash ADD CONSTRAINT ar08_unidentified_status CHECK (status IN ('OPEN','INVESTIGATING','RESOLVED','REVERSED'));
ALTER TABLE ar08_unidentified_cash ALTER COLUMN status TYPE VARCHAR(16);
ALTER TABLE ar08_unidentified_cash
    DROP COLUMN IF EXISTS assigned_by, DROP COLUMN IF EXISTS assigned_at, DROP COLUMN IF EXISTS escalated_at,
    DROP COLUMN IF EXISTS escalated_by, DROP COLUMN IF EXISTS escalation_reason, DROP COLUMN IF EXISTS resolution,
    DROP COLUMN IF EXISTS resolved_customer_id, DROP COLUMN IF EXISTS resolution_reason, DROP COLUMN IF EXISTS resolution_evidence_id,
    DROP COLUMN IF EXISTS resolved_by, DROP COLUMN IF EXISTS version;
