-- 000021 down: removes the review-overdue scan policies and the dedupe indexes only. No switch, audit row or event is changed or
-- deleted, so a rollback can never release a containment; without the indexes the (stopped) sweep simply cannot run.
BEGIN;
DROP POLICY IF EXISTS legal_containment_switches_overdue_scan ON legal_containment_switches;
DROP POLICY IF EXISTS legal_tenant_containment_overdue_scan ON legal_tenant_containment;
DROP POLICY IF EXISTS legal_containment_audit_overdue_scan ON legal_containment_audit;
DROP POLICY IF EXISTS legal_tenant_containment_audit_overdue_scan ON legal_tenant_containment_audit;
DROP INDEX IF EXISTS uq_containment_audit_review_overdue;
DROP INDEX IF EXISTS uq_tenant_containment_audit_review_overdue;
COMMIT;
