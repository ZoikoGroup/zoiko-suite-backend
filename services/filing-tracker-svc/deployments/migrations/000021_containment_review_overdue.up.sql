-- 000021: containment review-overdue sweep (directive ZS-LEG-DEC-083 F6, with D13: expiry is a review deadline, never a release).
--
-- An ENGAGED switch (per-entity or tenant-wide) past expires_at keeps blocking. The sweep announces it ONCE (one overdue-review
-- event, one audit row) and never writes to a switch. Two additions, neither of which touches a switch row or a gate:
--   1. A cross-tenant, SELECT-ONLY scan policy on each switch table (and its audit table), usable only by a transaction that names itself with
--      app.containment_overdue_scan = 'true' (the pattern of the other services' due scans). The scan role can read but never
--      insert, update or delete; the announcement itself is written in a transaction scoped to the switch's own tenant.
--   2. A partial unique index on each audit table: at most one REVIEW_OVERDUE row per switch. It is the dedupe, so every pass
--      of the sweep is idempotent and a switch is announced once (the outbox has no dedupe key in this service).
BEGIN;

DROP POLICY IF EXISTS legal_containment_switches_overdue_scan ON legal_containment_switches;
CREATE POLICY legal_containment_switches_overdue_scan ON legal_containment_switches FOR SELECT
    USING (COALESCE(NULLIF(current_setting('app.containment_overdue_scan', true), ''), 'false') = 'true');

DROP POLICY IF EXISTS legal_tenant_containment_overdue_scan ON legal_tenant_containment;
CREATE POLICY legal_tenant_containment_overdue_scan ON legal_tenant_containment FOR SELECT
    USING (COALESCE(NULLIF(current_setting('app.containment_overdue_scan', true), ''), 'false') = 'true');

-- The same SELECT-only scan reads the audit tables, so the scan can skip switches already announced (otherwise a backlog of
-- announced switches larger than the scan limit would starve new ones).
DROP POLICY IF EXISTS legal_containment_audit_overdue_scan ON legal_containment_audit;
CREATE POLICY legal_containment_audit_overdue_scan ON legal_containment_audit FOR SELECT
    USING (COALESCE(NULLIF(current_setting('app.containment_overdue_scan', true), ''), 'false') = 'true');
DROP POLICY IF EXISTS legal_tenant_containment_audit_overdue_scan ON legal_tenant_containment_audit;
CREATE POLICY legal_tenant_containment_audit_overdue_scan ON legal_tenant_containment_audit FOR SELECT
    USING (COALESCE(NULLIF(current_setting('app.containment_overdue_scan', true), ''), 'false') = 'true');

CREATE UNIQUE INDEX IF NOT EXISTS uq_containment_audit_review_overdue ON legal_containment_audit (tenant_id, switch_id)
    WHERE action = 'REVIEW_OVERDUE';
CREATE UNIQUE INDEX IF NOT EXISTS uq_tenant_containment_audit_review_overdue ON legal_tenant_containment_audit (tenant_id, tenant_switch_id)
    WHERE action = 'REVIEW_OVERDUE';

COMMIT;
