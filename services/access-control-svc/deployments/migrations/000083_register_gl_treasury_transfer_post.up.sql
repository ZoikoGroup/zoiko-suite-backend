-- Migration 000083: register the workload action enforced by general-ledger-svc for treasury-svc's own identity when
-- it posts a settled cross-entity transfer's journal without a person pressing a button (CTO directive ZS-FIN-CTO-003
-- Q12, tracker TR-05b1). treasury-svc, calling the general ledger's workload port with its own certificate-bound
-- identity envelope for a tenant, may post only that transfer's two lines (a credit to TREASURY_TRANSFER_SOURCE and a
-- debit to TREASURY_TRANSFER_TARGET of the same amount) under the transfer's id, with the transfer's authorization
-- lineage and evidence, and read that posting's execution. It is checked on the paying entity, for the tenant's
-- enrolment of treasury-svc, and is HIGH. Who holds it (the tenant's workload binding and a grant on the entity) is the
-- tenant's decision, so no role template is created here. A person keeps GL_POSTING_EXECUTE.

INSERT INTO permission_definitions (action_name, naming, risk_tier, description) VALUES
    ('GL_TREASURY_TRANSFER_POST', 'LEGACY', 'HIGH', 'Enforced by general-ledger-svc for treasury-svc''s workload identity: post a settled cross-entity treasury transfer''s journal (exactly a credit to TREASURY_TRANSFER_SOURCE and a debit to TREASURY_TRANSFER_TARGET of the same amount, under the transfer''s id, with its authorization lineage and evidence) and read that posting''s execution; never another event, a correction, a manual journal or a soft-close override')
ON CONFLICT (action_name) DO NOTHING;
