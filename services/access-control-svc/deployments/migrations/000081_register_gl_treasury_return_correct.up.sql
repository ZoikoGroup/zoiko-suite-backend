-- Migration 000081: register the workload action enforced by general-ledger-svc for treasury-svc's own identity (CTO
-- directive ZS-FIN-CTO-003 Q12, tracker TR-05d4b). treasury-svc, calling the general ledger's workload port with its
-- own certificate-bound identity envelope for a tenant, may post only a linked correction under its own source events
-- (treasury-return:<return_id>) of a journal an accounting event posted, naming the person accountable for it, and read
-- that journal and its posting execution. It is checked on the paying entity, for the tenant's enrolment of
-- treasury-svc, and is HIGH. Who holds it (the tenant's workload binding and a grant on the entity) is the tenant's
-- decision, so no role template is created here. A person keeps GL_POSTING_EXECUTE.

INSERT INTO permission_definitions (action_name, naming, risk_tier, description) VALUES
    ('GL_TREASURY_RETURN_CORRECT', 'LEGACY', 'HIGH', 'Enforced by general-ledger-svc for treasury-svc''s workload identity: post the linked general-ledger correction of a verified treasury transfer return (source event treasury-return:<return_id>, a journal an accounting event posted, the accountable person named apart from the workload), and read that journal and its posting execution; never an ordinary event, a manual journal or a soft-close override')
ON CONFLICT (action_name) DO NOTHING;
