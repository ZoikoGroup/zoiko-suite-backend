-- Containment review-overdue scan (directive ZS-LEG-DEC-083 F6, D13).
--
-- Expiry of a containment switch is a REVIEW deadline, never a release. The overdue sweep must find ENGAGED switches past their
-- deadline across every tenant, so it needs to READ the switch tables without a tenant context. That is granted by two
-- SELECT-only policies that apply only while the transaction names itself with app.containment_overdue_scan = 'true'
-- (the same pattern as the scan policies of other Legal services). There is no UPDATE, INSERT or DELETE policy for the scan:
-- the sweep can never change, release or extend a switch. The announcement is deduplicated through the outbox
-- (tenant, event type, dedupe key = switch id) and audited in the existing append-only audit tables (action REVIEW_OVERDUE),
-- each written in a transaction scoped to the switch's own tenant.
BEGIN;

DROP POLICY IF EXISTS legal_containment_switches_overdue_scan ON legal_containment_switches;
CREATE POLICY legal_containment_switches_overdue_scan ON legal_containment_switches FOR SELECT
    USING (COALESCE(NULLIF(current_setting('app.containment_overdue_scan', true), ''), 'false') = 'true');

DROP POLICY IF EXISTS legal_tenant_containment_overdue_scan ON legal_tenant_containment;
CREATE POLICY legal_tenant_containment_overdue_scan ON legal_tenant_containment FOR SELECT
    USING (COALESCE(NULLIF(current_setting('app.containment_overdue_scan', true), ''), 'false') = 'true');

COMMIT;
