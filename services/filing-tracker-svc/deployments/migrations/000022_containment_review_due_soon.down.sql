-- 000022 down: removes the review-due-soon dedupe indexes only. No switch, audit row or event is changed or deleted, so a
-- rollback can never release a containment; without the indexes the (stopped) due-soon sweep simply cannot run.
BEGIN;
DROP INDEX IF EXISTS uq_containment_audit_review_due_soon;
DROP INDEX IF EXISTS uq_tenant_containment_audit_review_due_soon;
COMMIT;
