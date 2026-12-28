-- 000023: repeat of the containment review-overdue alert (Q7; directive ZS-LEG-DEC-083 F6, with D13: expiry is a review
-- deadline, never a release).
--
-- Migration 000021 allowed ONE REVIEW_OVERDUE audit row per switch. When CONTAINMENT_REVIEW_OVERDUE_REPEAT_INTERVAL is set the
-- sweep re-announces a switch that is still engaged and overdue once per elapsed bucket, so the dedupe key becomes
-- (switch, bucket). The bucket is read from the audit row's detail ("bucket": n, n >= 1); a row with no bucket key (every row
-- 000021 allowed, and every row written while no interval is configured) is bucket 0, so an already-announced switch keeps its
-- key and is not announced again on upgrade. No switch row, gate, policy or existing audit row is touched.
BEGIN;

DROP INDEX IF EXISTS uq_containment_audit_review_overdue;
DROP INDEX IF EXISTS uq_tenant_containment_audit_review_overdue;

CREATE UNIQUE INDEX IF NOT EXISTS uq_containment_audit_review_overdue ON legal_containment_audit
    (tenant_id, switch_id, (COALESCE((detail->>'bucket')::int, 0))) WHERE action = 'REVIEW_OVERDUE';
CREATE UNIQUE INDEX IF NOT EXISTS uq_tenant_containment_audit_review_overdue ON legal_tenant_containment_audit
    (tenant_id, tenant_switch_id, (COALESCE((detail->>'bucket')::int, 0))) WHERE action = 'REVIEW_OVERDUE';

COMMIT;
