-- 000023 down: restores the one-announcement-per-switch unique indexes of 000021.
--
-- It REFUSES (raises, changes nothing) if any repeat row (bucket >= 1) exists: the audit trail is append-only and a repeat row
-- is evidence of an alert that was sent, so it is never collapsed or deleted here. To roll back after repeats were written,
-- stop the sweep's repeat (unset CONTAINMENT_REVIEW_OVERDUE_REPEAT_INTERVAL) and have the audit owner archive the repeat rows
-- first. No switch is ever changed, so a rollback can never release a containment.
BEGIN;

DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM legal_containment_audit WHERE action = 'REVIEW_OVERDUE' AND COALESCE((detail->>'bucket')::int, 0) >= 1)
       OR EXISTS (SELECT 1 FROM legal_tenant_containment_audit WHERE action = 'REVIEW_OVERDUE' AND COALESCE((detail->>'bucket')::int, 0) >= 1) THEN
        RAISE EXCEPTION '000023 down refused: repeat REVIEW_OVERDUE audit rows (bucket >= 1) exist; they are append-only evidence and are not collapsed';
    END IF;
END $$;

DROP INDEX IF EXISTS uq_containment_audit_review_overdue;
DROP INDEX IF EXISTS uq_tenant_containment_audit_review_overdue;

CREATE UNIQUE INDEX IF NOT EXISTS uq_containment_audit_review_overdue ON legal_containment_audit (tenant_id, switch_id)
    WHERE action = 'REVIEW_OVERDUE';
CREATE UNIQUE INDEX IF NOT EXISTS uq_tenant_containment_audit_review_overdue ON legal_tenant_containment_audit (tenant_id, tenant_switch_id)
    WHERE action = 'REVIEW_OVERDUE';

COMMIT;
