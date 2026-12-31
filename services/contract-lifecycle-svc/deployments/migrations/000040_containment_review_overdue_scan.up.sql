-- ZS-LEG-DEC-083 F6: review-overdue sweep for ENGAGED containment switches (per-entity and tenant-wide).
--
-- An ENGAGED switch past its expires_at is announced once (outbox dedupe on the switch id) and audited. The sweep never writes
-- to a switch. To find overdue switches of every tenant it needs a cross-tenant read, granted here as SELECT-only policies that
-- apply only when the transaction names itself with app.containment_overdue_scan = 'true'. Without that setting the tenant
-- isolation policies are the only ones in force; the scan policies grant no INSERT, UPDATE or DELETE.
DROP POLICY IF EXISTS legal_containment_switches_overdue_scan ON legal_containment_switches;
CREATE POLICY legal_containment_switches_overdue_scan ON legal_containment_switches FOR SELECT
    USING (COALESCE(NULLIF(current_setting('app.containment_overdue_scan', true), ''), 'false') = 'true');
DROP POLICY IF EXISTS legal_tenant_containment_overdue_scan ON legal_tenant_containment;
CREATE POLICY legal_tenant_containment_overdue_scan ON legal_tenant_containment FOR SELECT
    USING (COALESCE(NULLIF(current_setting('app.containment_overdue_scan', true), ''), 'false') = 'true');
