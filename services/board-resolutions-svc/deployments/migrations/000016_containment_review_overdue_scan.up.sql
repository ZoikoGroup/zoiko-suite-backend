-- Directive ZS-LEG-DEC-083 item F6 (board-resolutions-svc): review-overdue scan of ENGAGED containment switches.
--
-- A switch's expires_at is a review deadline, never a release (D13). The overdue sweep must find ENGAGED switches past it
-- across every tenant, so it needs a cross-tenant read. This migration adds SELECT-only policies that open only when the
-- transaction names itself with app.containment_overdue_scan = 'true'. They grant no INSERT, UPDATE or DELETE: the sweep can
-- never change a switch. Without the setting (or with a pooled connection's '' leftover) the policies match nothing.
-- Deploy this migration BEFORE the code that reads it.
BEGIN;

DROP POLICY IF EXISTS legal_containment_switches_overdue_scan ON legal_containment_switches;
CREATE POLICY legal_containment_switches_overdue_scan ON legal_containment_switches FOR SELECT
    USING (COALESCE(NULLIF(current_setting('app.containment_overdue_scan', true), ''), 'false') = 'true');

DROP POLICY IF EXISTS legal_tenant_containment_overdue_scan ON legal_tenant_containment;
CREATE POLICY legal_tenant_containment_overdue_scan ON legal_tenant_containment FOR SELECT
    USING (COALESCE(NULLIF(current_setting('app.containment_overdue_scan', true), ''), 'false') = 'true');

COMMIT;
