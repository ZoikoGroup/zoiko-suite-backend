-- 000050 (14 Dec 2026): identity-context-svc's SCIM provisioning operator may
-- grant and revoke the assignments an approved mapping names.
--
--   role                             principal              actions
--   IDENTITY_PROVISIONING_OPERATOR   svc-identity-context   ROLE_MANAGE (000045)
--                                                           + iam.assignment.grant
--                                                           + iam.assignment.revoke
--
-- A SCIM user mapped to a baseline role is provisioned through
-- access-control-svc, which checks ROLE_MANAGE for svc-identity-context and then
-- forwards that caller to this service's POST /v1/admin/role-assignments
-- (iam.assignment.grant) and, on deprovisioning, DELETE (iam.assignment.revoke).
-- 000045 granted ROLE_MANAGE only, so every mapped role was refused with 403 and
-- never applied (found live 14 Dec: the assignment stayed PLANNED and identity
-- opened an ACCESS_CONTROL_UNAVAILABLE sync exception). access-control-svc still
-- limits what a federation mapping obtains to STANDARD-risk baseline roles.
--
-- A tenant provisioned before this migration gets the two actions added to its
-- operator bundle once (a new bundle version, recorded in authz_config_history
-- by the existing trigger); a tenant created later is provisioned with all
-- three by the function below. Re-running changes nothing.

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
        'IDENTITY_PROVISIONING', '["ROLE_MANAGE", "iam.assignment.grant", "iam.assignment.revoke"]'::jsonb, ARRAY['svc-identity-context'], 'migration:000045');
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

COMMENT ON FUNCTION authz_grant_platform_service_identities(UUID) IS
    'Provisions the platform service identities in one tenant, once per role (000043, 000044 svc-obligations, 000045/000050 svc-identity-context, 000046 decision-log writers, 000048 workflow notices).';

SELECT set_config('app.platform_scope', 'true', true);
SELECT set_config('app.actor_id', 'migration:000050', true);
SELECT set_config('app.reason', 'SCIM provisioning: svc-identity-context may grant and revoke mapped baseline assignments', true);
DO $$
DECLARE
    t UUID;
BEGIN
    FOR t IN SELECT DISTINCT tenant_id FROM roles WHERE role_code = 'IDENTITY_PROVISIONING_OPERATOR' ORDER BY tenant_id LOOP
        PERFORM set_config('app.tenant_id', t::text, true);
        UPDATE permission_bundles pb
           SET permitted_actions = (SELECT jsonb_agg(DISTINCT a ORDER BY a)
                                      FROM jsonb_array_elements_text(pb.permitted_actions
                                           || '["iam.assignment.grant", "iam.assignment.revoke"]'::jsonb) AS a),
               version = pb.version + 1
          FROM roles r
         WHERE r.role_id = pb.role_id AND r.tenant_id = t AND r.role_code = 'IDENTITY_PROVISIONING_OPERATOR'
           AND NOT (pb.permitted_actions @> '["iam.assignment.grant", "iam.assignment.revoke"]'::jsonb);
    END LOOP;
END;
$$;

COMMIT;
