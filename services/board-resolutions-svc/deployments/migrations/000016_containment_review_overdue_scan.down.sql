-- 000016 down: removes the cross-tenant overdue-scan policies only. No data is touched; REVIEW_OVERDUE audit rows and
-- review-overdue events already written stay (they are append-only history). Idempotent.
BEGIN;
DROP POLICY IF EXISTS legal_containment_switches_overdue_scan ON legal_containment_switches;
DROP POLICY IF EXISTS legal_tenant_containment_overdue_scan ON legal_tenant_containment;
COMMIT;
