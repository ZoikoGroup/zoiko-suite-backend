-- Containment command matrix (directive ZS-LEG-DEC-083, item H6): two more command classes join the per-entity switch table.
--   PERMIT_CHANGE_APPROVAL        the checker's approval that executes a permit change request (revocation, reinstatement,
--                                 variation, correction, or an approved AUTHORITY_ORDERED suspension)
--   PERMIT_RENEWAL_AUTHORIZATION  the renewal of a permit (POST /v1/permits/{id}/renew)
-- A tenant-wide switch (legal_tenant_containment, 000019) has no class column and already blocks every class.
-- Additive only: no row changes, no guard relaxed.
BEGIN;
ALTER TABLE legal_containment_switches DROP CONSTRAINT IF EXISTS ck_containment_class;
ALTER TABLE legal_containment_switches ADD CONSTRAINT ck_containment_class CHECK (command_class IN (
    'PERMIT_EVIDENCE_VERIFICATION','PERMIT_CONFLICT_RESOLUTION','PERMIT_CHANGE_APPROVAL','PERMIT_RENEWAL_AUTHORIZATION'));
COMMIT;
