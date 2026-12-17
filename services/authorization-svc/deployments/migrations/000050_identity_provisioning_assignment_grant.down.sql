-- 000050 down: restore the 000048 provisioning function and take the two
-- assignment actions back out of every operator bundle (a new bundle version).

BEGIN;

CREATE OR REPLACE FUNCTION authz_grant_platform_service_identities(p_tenant UUID) RETURNS VOID
LANGUAGE plpgsql AS $$
BEGIN
    PERFORM authz_provision_service_role(p_tenant, 'SVC_POLICY_LEDGER', 'policy-svc evidence relay',
        'LEDGER_WRITE', '["GOVERNANCE_DECISION_RECORD"]'::jsonb, ARRAY['svc-policy'], 'migration:000043');
    PERFORM authz_provision_service_role(p_tenant, 'SVC_WORKFLOW_LEDGER', 'workflow-svc ledger relay',
        'LEDGER_WRITE', '["GOVERNANCE_DECISION_RECORD"]'::jsonb, ARRAY['svc-workflow'], 'migration:000043');
    PERFORM authz_provision_service_role(p_tenant, 'SVC_ACCESS_CONTROL', 'access-control-svc review executor',
        'REVIEW_REVOKE', '["iam.assignment.revoke", "iam.assignment.read"]'::jsonb, ARRAY['svc-access-control'], 'migration:000043');
    PERFORM authz_provision_service_role(p_tenant, 'SVC_OBLIGATIONS', 'obligations-svc clock worker',
        'CLOCK_WORKER', '["OBLIGATION_CALCULATION_CALCULATE", "CASE_OPEN"]'::jsonb, ARRAY['svc-obligations'], 'migration:000044');
    PERFORM authz_provision_service_role(p_tenant, 'IDENTITY_PROVISIONING_OPERATOR', 'identity-context-svc SCIM provisioning operator',
        'IDENTITY_PROVISIONING', '["ROLE_MANAGE"]'::jsonb, ARRAY['svc-identity-context'], 'migration:000045');
    PERFORM authz_provision_service_role(p_tenant, 'SVC_AUTHORIZATION_LEDGER', 'authorization-svc decision-log relay',
        'LEDGER_WRITE', '["GOVERNANCE_DECISION_RECORD"]'::jsonb, ARRAY['svc-authorization'], 'migration:000046');
    PERFORM authz_provision_service_role(p_tenant, 'SVC_JURISDICTION_LEDGER', 'jurisdiction-rules-svc decision-log relay',
        'LEDGER_WRITE', '["GOVERNANCE_DECISION_RECORD"]'::jsonb, ARRAY['svc-jurisdiction-rules'], 'migration:000046');
    PERFORM authz_provision_service_role(p_tenant, 'SVC_OBLIGATIONS_LEDGER', 'obligations-svc decision-log relay',
        'LEDGER_WRITE', '["GOVERNANCE_DECISION_RECORD"]'::jsonb, ARRAY['svc-obligations'], 'migration:000046');
    PERFORM authz_provision_service_role(p_tenant, 'SVC_EVIDENCE_LEDGER', 'evidence-requirements-svc decision-log relay',
        'LEDGER_WRITE', '["GOVERNANCE_DECISION_RECORD"]'::jsonb, ARRAY['svc-evidence-requirements'], 'migration:000046');
    PERFORM authz_provision_service_role(p_tenant, 'SVC_WORKFLOW_NOTIFIER', 'workflow-svc approver and requester notices',
        'NOTIFY_SEND', '["NOTIFICATION_SEND", "IDENTITY_PRINCIPAL_READ"]'::jsonb, ARRAY['svc-workflow'], 'migration:000048');
END;
$$;

SELECT set_config('app.platform_scope', 'true', true);
SELECT set_config('app.actor_id', 'migration:000050-down', true);
SELECT set_config('app.reason', 'roll back 000050', true);
DO $$
DECLARE
    t UUID;
BEGIN
    FOR t IN SELECT DISTINCT tenant_id FROM roles WHERE role_code = 'IDENTITY_PROVISIONING_OPERATOR' ORDER BY tenant_id LOOP
        PERFORM set_config('app.tenant_id', t::text, true);
        UPDATE permission_bundles pb
           SET permitted_actions = COALESCE((SELECT jsonb_agg(a ORDER BY a)
                                               FROM jsonb_array_elements_text(pb.permitted_actions) AS a
                                              WHERE a NOT IN ('iam.assignment.grant', 'iam.assignment.revoke')), '[]'::jsonb),
               version = pb.version + 1
          FROM roles r
         WHERE r.role_id = pb.role_id AND r.tenant_id = t AND r.role_code = 'IDENTITY_PROVISIONING_OPERATOR'
           AND pb.permitted_actions ?| ARRAY['iam.assignment.grant', 'iam.assignment.revoke'];
    END LOOP;
END;
$$;

COMMIT;
