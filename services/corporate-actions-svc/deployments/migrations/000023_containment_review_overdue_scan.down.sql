-- 000023 down: removes the two SELECT-only scan policies. It touches no switch, so it can never release a containment.
-- The REVIEW_OVERDUE audit rows and review-overdue outbox events already written are history and are kept.
BEGIN;
DROP POLICY IF EXISTS legal_containment_switches_overdue_scan ON legal_containment_switches;
DROP POLICY IF EXISTS legal_tenant_containment_overdue_scan ON legal_tenant_containment;
COMMIT;
