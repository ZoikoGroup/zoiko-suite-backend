<#
.SYNOPSIS
    Grant the admin console's demo principal every permission the wired services
    need, via authorization-svc's admin API.

.DESCRIPTION
    authorization-svc denies by default: with no role assignment it answers
    DENIED / no_grant, and every service in this platform fails closed on that,
    so writes from the console are refused. That is correct behaviour, not a bug
    -- but it means a fresh stack has a console that can read and write nothing.

    RUN seed-demo-registry.ps1 AS WELL. This script answers "may the demo principal
    act on the demo legal entity"; it does not answer "does that legal entity
    exist". Nothing had ever registered the demo tenant or entity in
    tenant-entity-registry-svc, and no service noticed until
    accounts-receivable-svc started reconciling the legal entity on a write -- at
    which point every invoice is refused with legal_entity_not_in_tenant no matter
    what this script grants. The two are separate scripts because they seed
    different services, and a fresh stack needs both.

    This script creates the grant chain the console's demo identity expects:

        role (CONSOLE_DEMO_OPERATOR)
          -> one permission bundle per service
            -> assignment to the demo principal on the demo legal entity
            -> a second assignment scoped to the TENANT (see below)

    The UUIDs below MUST match DEMO_IDENTITY in the frontend's lib/auth.ts.
    They are UUIDs because the backend stores them in uuid columns -- a
    readable id like "demo-tenant" fails inside the driver and surfaces as a
    503 that reads like an outage rather than a validation error.

    Two assignments, not one. evidence-requirements-svc falls back to the TENANT
    as the authorization scope when a request omits legal_entity_id, so a
    console option like "tenant-wide" is refused by a legal-entity-only
    assignment. Granting both is what makes the tenant-scoped path reachable.

    Idempotent, and safe to re-run after this script gains new actions -- which
    is the failure this version specifically avoids. The old version probed a
    single action and returned early if it was GRANTED, so on any existing
    volume it would see PO_ISSUE already granted and never add the bundles that
    had been appended since. It looked like it had run successfully and had
    granted nothing.

.PARAMETER AuthzUrl
    Base URL of authorization-svc itself. Use this for the gateway-less mode the
    console's .env.local actually runs in (ZOIKO_USE_GATEWAY=false), where
    starting Traefik would drag in eight support containers for a routing layer.

.PARAMETER GatewayUrl
    Base URL of the single-port Traefik gateway, when you ARE running it. The
    service is reached at $GatewayUrl/authorization-svc.

.EXAMPLE
    # Gateway-less -- matches the console's default .env.local.
    ./seed-demo-rbac.ps1 -AuthzUrl http://localhost:8089

.EXAMPLE
    # Through the gateway.
    ./seed-demo-rbac.ps1 -GatewayUrl http://localhost:8000
#>
[CmdletBinding(DefaultParameterSetName = "Direct")]
param(
    [Parameter(ParameterSetName = "Direct")]
    [string] $AuthzUrl = "http://localhost:8089",

    [Parameter(ParameterSetName = "Gateway", Mandatory)]
    [string] $GatewayUrl,

    # The Postgres container the IAM bootstrap writes through (development only).
    [string] $PgContainer = "zoiko-postgres"
)

$ErrorActionPreference = "Stop"

# Must match DEMO_IDENTITY in zoiko-suite-fe/lib/auth.ts.
$TENANT_ID    = "11111111-1111-1111-1111-111111111111"
$LEGAL_ENTITY = "22222222-2222-2222-2222-222222222222"
$PRINCIPAL_ID = "33333333-3333-3333-3333-333333333333"
$APPROVER_ID  = "66666666-6666-6666-6666-666666666666"
$ROLE_ID      = "44444444-4444-4444-4444-444444444444"

# The seed's own IAM administrator. It holds IAM_ADMIN_FULL through a role of
# its own and never holds $ROLE_ID, because authorization-svc refuses a
# principal changing the permissions of a role they hold (self_grant_not_allowed)
# -- and both demo principals hold $ROLE_ID, so neither may write its bundles.
$SEED_ADMIN_ID      = "5eed0000-0000-4000-8000-00000000a001"
$SEED_ADMIN_ROLE_ID = "5eed0000-0000-4000-8000-00000000a002"

# access-control-svc's own identity (ACS_SERVICE_PRINCIPAL_ID). It EXECUTES the
# REVOKE an access reviewer decides (Group 1 audit gap S9-B), and opens the
# EVENT_TRIGGERED reviews HR events trigger (S9-C2), so it holds
# iam.assignment.revoke and iam.assignment.read and nothing else: it can read
# and remove access, never grant it.
$ACS_SERVICE_ID      = "svc-access-control"

# policy-svc's own identity (POLICY_LEDGER_PRINCIPAL_ID). Its evidence relay
# writes every policy evaluation to governance-decision-log-svc as this
# principal (decision D-02), so it holds GOVERNANCE_DECISION_RECORD and nothing
# else: on the platform scope (evaluations no entity scopes) and on the legal
# entity (evaluations scoped to it).
$POLICY_SERVICE_ID      = "svc-policy"

# workflow-svc's own identity (WORKFLOW_LEDGER_PRINCIPAL_ID). Its ledger relay
# writes every workflow decision to governance-decision-log-svc as this
# principal, so it holds GOVERNANCE_DECISION_RECORD and nothing else.
$WORKFLOW_SERVICE_ID      = "svc-workflow"

# The decision log's two service READERS (D2-2.F07). contract-lifecycle-svc
# verifies a contract's approving decision, and decision-support-svc samples
# precedent, as their own principals over mTLS, so each holds
# GOVERNANCE_DECISION_READ and nothing else. The grant is PRODUCTION data now:
# authorization-svc migration 000042 provisions it in every tenant (AC-2), so
# this script only verifies it. evidence-manifest-svc reads as the signed-in
# user, so it needs no grant.
$CONTRACT_LIFECYCLE_SERVICE_ID = "svc-contract-lifecycle"
$DECISION_SUPPORT_SERVICE_ID   = "svc-decision-support"

# identity-context-svc's own identity (IDENTITY_SERVICE_PRINCIPAL_ID).
# Its federation provisioning pipeline (IC-15 / S1-B5) calls access-control-svc
# to create assignments for mapped roles. It acts as svc-identity-context and
# must hold ROLE_MANAGE on the legal entities its mappings name: an operator
# grant, never something federation gives itself. The production grant is
# provisioned by access-control-svc migration 000061 in every tenant; this script
# only verifies it in the demo tenant.
$IDENTITY_SERVICE_ID = "svc-identity-context"

$ROLE_CODE = "CONSOLE_DEMO_OPERATOR"

# Platform-scope records (decisions, config, flags, secret policies, policy
# definitions) authorize against this id -- see the platform-scope assignment
# below and the verification loop at the bottom.
$PLATFORM_SCOPE = "00000000-0000-0000-0000-00000000f001"

# Identity context service URL for getting envelopes.
$IDENTITY_URL = "http://127.0.0.1:8080"

# Cache for identity envelopes (actor -> @{ token; expires }). TTL ≤ 4 min.
$EnvelopeCache = @{}
$EnvelopeCacheTTL = 240  # seconds

# One bundle per service, so a service's grants can be read off in one place and
# a newly wired service is one entry rather than an edit in four places.
#
# Action names are free strings to authorization-svc -- it never validates them
# against a registry -- so a name that does not match what the service checks
# produces a GRANTED probe here and a 403 there. Each set below is copied from
# the `action*` constants in that service's internal/handler.
$BUNDLES = @(
    @{
        Code    = "PO_FULL"
        Service = "purchase-order-svc"
        # PO_ISSUE/PO_AMEND/PO_CLOSE are the original three; the rest gate the
        # governed lifecycle (AP-03 section 6): create, submit, approve (plus the
        # high-value tier), hold/release, cancel, the supplier-hold exception, and
        # the receipt/invoice progress push. Copied from the action* constants in
        # purchase-order-svc/internal/handler. Maker-checker is NOT decided here:
        # authorization-svc's own-object SoD refuses a preparer approving their own
        # order even when they hold PO_APPROVE.
        Actions = @("PO_ISSUE", "PO_AMEND", "PO_CLOSE",
                    "PO_CREATE", "PO_SUBMIT", "PO_APPROVE", "PO_APPROVE_HIGHVALUE",
                    "PO_HOLD", "PO_CANCEL", "PO_SUPPLIER_EXCEPTION", "PO_PROGRESS_RECORD")
    },
    @{
        # audit-event-store-svc: GET /v1/events and POST /v1/events/verify both
        # check AUDIT_EVENT_READ (handler.AuditEventRead). The console's Audit
        # Events page and the Executive Dashboard's Recent activity read it; with
        # no bundle granting it, every console read answered 403 (30 Nov 2026).
        # Read only: AUDIT_ARCHIVE_MANAGE (archives) is deliberately not granted.
        Code    = "AUDIT_EVENT_READ_ONLY"
        Service = "audit-event-store-svc"
        Actions = @("AUDIT_EVENT_READ")
    },
    @{
        # goods-service-receipt-svc (AP-04): the spec's receipt.read/create/confirm/
        # reverse and service.accept, plus the "approved exception" a confirmer
        # needs to pass PO tolerance. Copied from the constants in
        # goods-service-receipt-svc/internal/handler. As with the PO bundle,
        # authorization-svc's own-object SoD still stops a receiver certifying
        # their own receipt where independent acceptance is required.
        Code    = "GOODS_RECEIPT_FULL"
        Service = "goods-service-receipt-svc"
        Actions = @("GOODS_SERVICE_RECEIPT_READ", "GOODS_SERVICE_RECEIPT_CREATE", "GOODS_SERVICE_RECEIPT_CONFIRM",
                    "GOODS_SERVICE_RECEIPT_REVERSE", "SERVICE_ACCEPT", "GOODS_SERVICE_RECEIPT_TOLERANCE_OVERRIDE")
    },
    @{
        Code    = "PR_FULL"
        Service = "purchase-request-svc"
        Actions = @("PR_REQUEST_CREATE", "PR_REQUEST_APPROVE", "PR_REQUEST_REJECT")
    },
    @{
        Code    = "EVIDENCE_FULL"
        Service = "evidence-requirements-svc"
        Actions = @("EVIDENCE_EVALUATE", "EVIDENCE_REQUIREMENT_READ", "EVIDENCE_EVALUATION_READ",
                    "EVIDENCE_REQUIREMENT_CREATE", "EVIDENCE_REQUIREMENT_RETIRE",
                    "EVIDENCE_REQUEST_CREATE", "EVIDENCE_REQUEST_MANAGE",
                    "EVIDENCE_REQUEST_SUBMIT_RESPONSE", "EVIDENCE_REQUEST_EVALUATE",
                    "EVIDENCE_MANIFEST_READ")
    },
    @{
        # accounts-payable-svc gates each lifecycle hop on its own action, so
        # holding one does not imply the next -- that separation is the point,
        # and it means all four are needed to walk an invoice to payment.
        Code    = "AP_FULL"
        Service = "accounts-payable-svc"
        Actions = @("AP_INVOICE_CREATE", "AP_INVOICE_VALIDATE", "AP_INVOICE_APPROVE", "AP_PAYMENT_REQUEST")
    },
    @{
        # general-ledger-svc gates each Tri-Phase Commit hop on its own action,
        # plus reversal. Holding one does not imply the next -- that separation
        # is the point, and it means all four are needed to walk a journal from
        # a draft to the books and back off them again. Its reads are NOT
        # authorized (they are scoped by the verified X-Tenant-Id instead), so
        # unlike spend-controls there is no VIEW action to grant.
        Code    = "GL_FULL"
        Service = "general-ledger-svc"
        Actions = @("GL_JOURNAL_CREATE", "GL_JOURNAL_VALIDATE", "GL_JOURNAL_POST", "GL_JOURNAL_REVERSE")
    },
    @{
        # accounts-receivable-svc had NO bundle at all, so all four of its write
        # routes answered 403 to every principal -- the fourth time this shape
        # has turned up, after jurisdiction-rules-svc, delegated-authority-svc
        # and document-vault-svc. The service has authorized every write since it
        # was written; nothing had ever granted it, which is why the console's
        # invoice form could only ever have appeared to work (and did appear to,
        # because the frontend substituted mock data for the refusal).
        #
        # Each lifecycle hop is its own action, as in AP_FULL and GL_FULL:
        # issuing an invoice, sending it, declaring it late and recording the
        # money against it are four different authorities. Its two READ routes
        # are deliberately not authorized -- they are scoped by the verified
        # X-Tenant-Id instead, the same posture as general-ledger-svc (whose
        # journals this service verifies a payment against) and
        # bank-reconciliation-svc -- so there is no VIEW action to grant.
        Code    = "AR_FULL"
        Service = "accounts-receivable-svc"
        Actions = @("AR_INVOICE_ISSUE", "AR_INVOICE_SEND", "AR_MARK_OVERDUE", "AR_PAYMENT_RECEIVE")
    },
    @{
        # AR-01 Customer Financial Profile (ZS-SVC-C-001). Maintaining a profile
        # and approving an out-of-policy credit-limit increase are separate roles
        # on purpose: the service refuses self-approval (SEGREGATION_OF_DUTIES), and
        # a role holding both would let one person staff both sides in a demo.
        Code    = "AR01_PROFILE_MANAGER"
        Service = "accounts-receivable-svc"
        Actions = @("AR01_PROFILE_MANAGE", "AR01_CREDIT_LIMIT_MANAGE", "AR01_CREDIT_HOLD_MANAGE")
    },
    @{
        Code    = "AR01_CREDIT_APPROVER"
        Service = "accounts-receivable-svc"
        Actions = @("AR01_CREDIT_LIMIT_APPROVE")
    },
    @{
        # AR-02 Quote / Estimate. Preparing, approving and converting are separate
        # roles; the service refuses a discount above 10% approved by its preparer.
        Code    = "AR02_QUOTE_PREPARER"
        Service = "accounts-receivable-svc"
        Actions = @("AR02_QUOTE_MANAGE", "AR02_QUOTE_CONVERT")
    },
    @{
        Code    = "AR02_QUOTE_APPROVER"
        Service = "accounts-receivable-svc"
        Actions = @("AR02_QUOTE_APPROVE", "AR02_QUOTE_DISCOUNT_APPROVE")
    },
    @{
        # AR-03 Sales Order. Managing, approving and the credit-exception authority
        # are separate roles; the service refuses self-approval above thresholds and
        # release of a CREDIT hold by the principal who needs it released.
        Code    = "AR03_ORDER_MANAGER"
        Service = "accounts-receivable-svc"
        Actions = @("AR03_ORDER_MANAGE", "AR03_ORDER_CONFIRM", "AR03_ORDER_HOLD", "AR03_ORDER_CANCEL")
    },
    @{
        Code    = "AR03_ORDER_APPROVER"
        Service = "accounts-receivable-svc"
        Actions = @("AR03_ORDER_APPROVE", "AR03_ORDER_CREDIT_EXCEPTION_APPROVE")
    },
    @{
        # AR-04 Customer Invoice. Drafting/issuing, approval and legal-cancellation
        # decisions are separate roles: the service refuses an approver who is the
        # creator or submitter, and the issuer approving a material invoice.
        Code    = "AR04_INVOICE_BILLER"
        Service = "accounts-receivable-svc"
        Actions = @("AR04_INVOICE_MANAGE", "AR04_INVOICE_ISSUE", "AR04_INVOICE_CANCEL_REQUEST",
                    "AR04_INVOICE_CORRECTION_LINK", "AR04_INVOICE_DELIVERY_RECORD")
    },
    @{
        Code    = "AR04_INVOICE_APPROVER"
        Service = "accounts-receivable-svc"
        Actions = @("AR04_INVOICE_APPROVE", "AR04_INVOICE_CANCEL_APPROVE")
    },
    @{
        # AR-05 Electronic Invoice. Submitting, reconciling against the provider and
        # the manual-evidence admin path are separate: the issuer needs no provider
        # permission, and the principal who started an attempt cannot resolve it by
        # manual evidence.
        Code    = "AR05_EINVOICE_OPERATOR"
        Service = "accounts-receivable-svc"
        Actions = @("AR05_EINVOICE_SUBMIT", "AR05_EINVOICE_RECONCILE")
    },
    @{
        Code    = "AR05_ADAPTER_ADMIN"
        Service = "accounts-receivable-svc"
        Actions = @("AR05_ADAPTER_ADMIN", "AR05_EINVOICE_RECONCILE")
    },
    @{
        # AR-07 Receivables. Disputes/holds are operational; a privileged balance
        # correction is a separate authority. No role can set a balance directly.
        Code    = "AR07_RECEIVABLES_OPERATOR"
        Service = "accounts-receivable-svc"
        Actions = @("AR07_DISPUTE_MANAGE", "AR07_HOLD_MANAGE", "AR07_RECEIVABLE_MANAGE")
    },
    @{
        Code    = "AR07_RECEIVABLES_CORRECTOR"
        Service = "accounts-receivable-svc"
        Actions = @("AR07_RECEIVABLE_ADJUST")
    },
    @{
        # AR-06 Credit / Debit Note. Preparing, approving and issuing are separate
        # roles; the service refuses an approver who is the creator or submitter.
        Code    = "AR06_CORRECTION_PREPARER"
        Service = "accounts-receivable-svc"
        Actions = @("AR06_CORRECTION_MANAGE", "AR06_CORRECTION_ISSUE", "AR06_CORRECTION_LINK")
    },
    @{
        Code    = "AR06_CORRECTION_APPROVER"
        Service = "accounts-receivable-svc"
        Actions = @("AR06_CORRECTION_APPROVE")
    },
    @{
        # AR-08 Cash Application. Registering/applying cash, approving a manual
        # match and unapplying are separate authorities; the service refuses the
        # proposer or registrant as approver and the applier as unapplier.
        Code    = "AR08_CASH_APPLIER"
        Service = "accounts-receivable-svc"
        Actions = @("AR08_RECEIPT_REGISTER", "AR08_APPLICATION_MANAGE")
    },
    @{
        Code    = "AR08_CASH_APPROVER"
        Service = "accounts-receivable-svc"
        Actions = @("AR08_MANUALMATCH_APPROVE", "AR08_UNAPPLY", "AR08_REAPPLY")
    },
    @{
        # AR-10 Refund / Write-Off. Requesting, approving, submitting for payment,
        # tax review and committing are separate authorities; write-off approval is
        # tiered (T1 <= 500, T2 <= 5,000, T3 <= 50,000, T4 unlimited) and the service
        # refuses the requester, dispute resolver or collector as approver.
        Code    = "AR10_REFUND_REQUESTER"
        Service = "accounts-receivable-svc"
        Actions = @("AR10_REFUND_CREATE", "AR10_REFUND_SUBMIT", "AR10_REFUND_RECONCILE", "AR10_WRITEOFF_CREATE")
    },
    @{
        # AR-09 Collections & Dunning. No role here carries any write-off, refund,
        # credit or approval authority: collections never changes a balance.
        Code    = "AR09_COLLECTOR"
        Service = "accounts-receivable-svc"
        Actions = @("AR09_COLLECTIONS_MANAGE", "AR09_DUNNING_SEND", "AR09_HOLD_MANAGE")
    },
    @{
        # AR-to-GL controls. Running a reconciliation and acknowledging its findings
        # are separate: the principal who ran it cannot acknowledge its findings, and
        # an acknowledgement only annotates (it never clears) a finding.
        Code    = "AR_CTL_RECONCILER"
        Service = "accounts-receivable-svc"
        Actions = @("AR_CTL_RUN_RECONCILIATION")
    },
    @{
        Code    = "AR_CTL_REVIEWER"
        Service = "accounts-receivable-svc"
        Actions = @("AR_CTL_ACKNOWLEDGE_FINDING")
    },
    @{
        Code    = "AR09_COLLECTIONS_LEAD"
        Service = "accounts-receivable-svc"
        Actions = @("AR09_COLLECTIONS_ESCALATE", "AR09_POLICY_MANAGE")
    },
    @{
        Code    = "AR10_REFUND_APPROVER"
        Service = "accounts-receivable-svc"
        Actions = @("AR10_REFUND_APPROVE")
    },
    @{
        Code    = "AR10_WRITEOFF_APPROVER_T1"
        Service = "accounts-receivable-svc"
        Actions = @("AR10_WRITEOFF_APPROVE_T1", "AR10_WRITEOFF_COMMIT")
    },
    @{
        Code    = "AR10_WRITEOFF_APPROVER_T4"
        Service = "accounts-receivable-svc"
        Actions = @("AR10_WRITEOFF_APPROVE_T1", "AR10_WRITEOFF_APPROVE_T2", "AR10_WRITEOFF_APPROVE_T3",
                    "AR10_WRITEOFF_APPROVE_T4", "AR10_WRITEOFF_TAX_REVIEW", "AR10_WRITEOFF_COMMIT")
    },
    @{
        # bank-reconciliation-svc gates ingest, match, exception and statement
        # completion separately. Its two READ routes are not authorized at all
        # -- they are scoped by the verified X-Tenant-Id instead, the same
        # posture as general-ledger-svc, whose journals this service
        # reconciles against -- so there is no VIEW action to grant.
        Code    = "BANKREC_FULL"
        Service = "bank-reconciliation-svc"
        Actions = @("BANKREC_STATEMENT_INGEST", "BANKREC_MATCH", "BANKREC_FLAG_EXCEPTION", "BANKREC_COMPLETE_STATEMENT")
    },
    @{
        # financial-close-svc separates registering a period from reading the
        # register and from initiating a close. VIEW is needed for the console's
        # register AND for the readiness check, which is a read: without it the
        # period register answers 403 rather than an empty list.
        Code    = "CLOSE_FULL"
        Service = "financial-close-svc"
        Actions = @("PERIOD_CLOSE_CONFIG", "PERIOD_CLOSE_VIEW", "PERIOD_CLOSE_INITIATE")
    },
    @{
        # general-ledger-svc's journal approval lifecycle and accounting kernel (ACC-01..ACC-16). The approval half of
        # each pair (approve, reject, certify, sign, seal, override) is NOT here: it is on ACC_CHECKER below, held by
        # the SoD approver only, so the maker/checker split is demonstrable. The service's own identity checks
        # (approver != preparer, etc.) remain the real control.
        Code    = "GL_KERNEL_OPERATOR"
        Service = "general-ledger-svc"
        Actions = @(
            "GL_JOURNAL_AMEND", "GL_JOURNAL_SUBMIT", "GL_JOURNAL_CORRECT", "GL_JOURNAL_POST_REQUEST",
            "GL_JOURNAL_WITHDRAW", "GL_RECURRING_MANAGE", "GL_RECURRING_GENERATE", "GL_TRIAL_BALANCE_COMPILE",
            "GL_TRIAL_BALANCE_VIEW", "GL_TRIAL_BALANCE_VALIDATE", "GL_TRIAL_BALANCE_EXPORT", "GL_SHADOW_LEDGER_COMPARE",
            "GL_SHADOW_LEDGER_READ", "GL_LEDGER_QUERY",
            "GL_PERIOD_READ", "GL_CLOSE_EVIDENCE_READ", "GL_CLOSE_REVIEW_POSTING", "GL_BOOK_READ", "GL_BOOK_MANAGE", "GL_DIMENSION_READ", "GL_DIMENSION_MANAGE",
            "GL_EVENT_READ", "GL_EVENT_REGISTER", "GL_RULE_READ", "GL_RULE_MANAGE", "GL_POSTING_VIEW",
            "GL_POSTING_EVALUATE", "GL_POSTING_EXECUTE", "GL_POSTING_REPROCESS", "GL_POSTING_REVERSE",
            "GL_FX_RATE_READ", "GL_FX_RATE_MANAGE", "GL_REVALUATION_READ", "GL_REVALUATION_RUN",
            "GL_ALLOCATION_READ", "GL_ALLOCATION_MANAGE", "GL_ALLOCATION_RUN", "GL_CONSOLIDATION_READ",
            "GL_CONSOLIDATION_MANAGE", "GL_CONSOLIDATION_RUN", "GL_RECON_READ", "GL_RECON_RUN", "GL_RECON_RESOLVE",
            "GL_RECON_TOLERANCE_MANAGE", "GL_SNAPSHOT_READ", "GL_MIGRATION_READ", "GL_MIGRATION_STAGE",
            "GL_MIGRATION_RECONCILE", "GL_LEDGER_REBUILD_BALANCES"
        )
    },
    @{
        # general-ledger-svc chart of accounts and account mapping (ACC-01/ACC-02), maker side.
        Code    = "COA_OPERATOR"
        Service = "general-ledger-svc"
        Actions = @(
            "COA_ACCOUNT_VIEW", "COA_ACCOUNT_CREATE", "COA_ACCOUNT_AMEND", "COA_ACCOUNT_ACTIVATE",
            "COA_ACCOUNT_DEACTIVATE", "COA_ACCOUNT_REPARENT", "COA_MAPPING_VIEW", "COA_MAPPING_CREATE",
            "COA_MAPPING_SET", "COA_MAPPING_SUPERSEDE"
        )
    },
    @{
        # financial-close-svc beyond the period register: reopen requests, accruals, prepayments, allocations, FX
        # revaluation, lineage, snapshots and subledger controls (maker side; approvals are on ACC_CHECKER).
        Code    = "CLOSE_OPERATIONS"
        Service = "financial-close-svc"
        Actions = @(
            "PERIOD_REOPEN", "ACCRUAL_CREATE", "ACCRUAL_AMEND", "ACCRUAL_CANCEL", "ACCRUAL_RECOGNIZE",
            "ACCRUAL_RECOGNITION_REVERSE", "ACCRUAL_VIEW", "PREPAYMENT_CREATE", "PREPAYMENT_MODIFY",
            "PREPAYMENT_RECOGNIZE", "PREPAYMENT_TERMINATE", "PREPAYMENT_VIEW", "ALLOCATION_RULE_CREATE",
            "ALLOCATION_RULE_SUPERSEDE", "ALLOCATION_EXECUTE", "ALLOCATION_VIEW", "FX_REVALUATION_START",
            "FX_REVALUATION_VIEW", "FX_REVALUATION_POST", "LINEAGE_VIEW", "LINEAGE_VERIFY_PATH", "LINEAGE_REBUILD",
            "LINEAGE_QUARANTINE", "SNAPSHOT_CREATE", "SNAPSHOT_VIEW", "SNAPSHOT_VERIFY", "SNAPSHOT_SEAL",
            "SUBLEDGER_CONTROL_RUN", "SUBLEDGER_CONTROL_VIEW", "SUBLEDGER_CONTROL_RESOLVE"
        )
    },
    @{
        # treasury-svc BNK-01/08/09/10, maker side (publishing, verification and transfer approval are on
        # ACC_CHECKER).
        Code    = "TREASURY_OPERATIONS"
        Service = "treasury-svc"
        Actions = @(
            "TREASURY_POSITIONS_VIEW", "TREASURY_ACCOUNT_REGISTER", "BANK_ACCOUNT_MANAGE",
            "BANK_ACCOUNT_VIEW_MASKED", "TREASURY_CASH_POSITION_CALCULATE", "TREASURY_FX_EXPOSURE_CALCULATE",
            "TREASURY_FX_RATE_RECORD", "TREASURY_THRESHOLD_SET", "TREASURY_TRANSFER_INITIATE",
            "TREASURY_TRANSFER_MODIFY", "TREASURY_TRANSFER_RESOLVE"
        )
    },
    @{
        # tenant-entity-registry-svc REF-03 exchange rates: register sources and ingest observations. Approving a rate
        # set is ACC_CHECKER's (REF-03: the rate source operator cannot approve an exceptional rate).
        Code    = "REF03_FX_OPERATOR"
        Service = "tenant-entity-registry-svc"
        Actions = @(
            "FX_SOURCE_MANAGE", "FX_OBSERVATION_INGEST", "FX_OBSERVATION_SUPERSEDE"
        )
    },
    @{
        # financial-control-svc (ZS-CONTROL-001). DEFINE / APPROVE_RULE / EXECUTE / CERTIFY /
        # EXCEPTION_WAIVE / REPERFORM / REVOKE are deliberately separate actions: a real tenant
        # should grant them through separate roles. The service itself also refuses a certifier
        # who created or took part in a run, a waiver from the exception's own owner, and a
        # revoker who certified the run being revoked, whatever is granted here.
        Code    = "FINCTRL_FULL"
        Service = "financial-control-svc"
        Actions = @("FINCTRL_DEFINE", "FINCTRL_APPROVE_RULE", "FINCTRL_POLICY_MANAGE", "FINCTRL_RUN_CREATE",
                    "FINCTRL_READ", "FINCTRL_EXECUTE", "FINCTRL_EXCEPTION_ASSIGN", "FINCTRL_CERTIFY",
                    "FINCTRL_EXCEPTION_RESOLVE", "FINCTRL_EXCEPTION_WAIVE", "FINCTRL_REPERFORM",
                    "FINCTRL_EVIDENCE_EXPORT", "FINCTRL_REVOKE")
    },
    @{
        # The source services authorize the HUMAN caller of a control population (the control service
        # forwards the caller's identity), so whoever executes a control needs the read action of every
        # source that control reads. One action per source service, exactly as their handlers declare.
        Code    = "FINCTRL_POPULATION_READ"
        Service = "financial-control-svc"
        Actions = @("AR_CONTROL_POPULATION_READ", "AP_CONTROL_POPULATION_READ", "GL_CONTROL_POPULATION_READ",
                    "BANKING_CONTROL_POPULATION_READ", "PAYROLL_CONTROL_POPULATION_READ",
                    "INVENTORY_CONTROL_POPULATION_READ", "INTERCOMPANY_CONTROL_POPULATION_READ",
                    "CONSOLIDATION_CONTROL_POPULATION_READ", "FINANCIAL_CLOSE_CONTROL_POPULATION_READ",
                    "PAYEE_BANKING_CONTROL_POPULATION_READ", "TAX_AUTHORITY_CONTROL_POPULATION_READ",
                    "PAYMENT_RUN_CONTROL_POPULATION_READ", "TREASURY_CONTROL_POPULATION_READ",
                    "PAYMENT_INITIATION_CONTROL_POPULATION_READ", "DATA_INGESTION_CONTROL_POPULATION_READ",
                    "ASSET_CONTROL_POPULATION_READ")
    },
    @{
        # reconciliation-engine-svc (DATA-07, ZS-SVC-Z-001 DQC-03). DEFINE/RUN/MATCH stay under
        # MANAGE as preparation steps; CERTIFY, ACCEPT_RISK, APPROVE_RULES and REVOKE are
        # deliberately separate actions, the same posture as FINCTRL_FULL above — a real tenant
        # should grant them through separate roles. The service itself also refuses a certifier
        # who prepared the run, a revoker who certified it, and a self-accepted risk, whatever is
        # granted here. None of these five actions had a permission_definitions row before
        # migration 000008 (MANAGE/READ) and 000018 (the other four) — without that row no role
        # can hold the action at all.
        Code    = "RECONCILIATION_FULL"
        Service = "reconciliation-engine-svc"
        Actions = @("RECONCILIATION_MANAGE", "RECONCILIATION_READ", "RECONCILIATION_CERTIFY",
                    "RECONCILIATION_ACCEPT_RISK", "RECONCILIATION_APPROVE_RULES", "RECONCILIATION_REVOKE")
    },
    @{
        # spend-controls-svc separates setting a limit from spending against it,
        # and checks VIEW on its two read routes as well -- the reads are
        # authorized unconditionally, so without VIEW the console's registers
        # answer 403 rather than an empty list.
        Code    = "SPEND_FULL"
        Service = "spend-controls-svc"
        Actions = @("SPEND_POLICY_MANAGE", "SPEND_POLICY_VIEW", "SPEND_CHECK_SUBMIT")
    },
    @{
        # vendor-due-diligence-svc separates starting a screening from reading the
        # register, and its list route is authorized unconditionally -- it used to
        # skip the check entirely when legal_entity_id was omitted, so without VIEW
        # the console's register would have answered 403 rather than an empty list.
        # VENDOR_DD_VIEW is also needed on the TENANT scope, below, because the
        # unfiltered register falls back to the tenant as its scope.
        Code    = "VENDOR_DD_FULL"
        Service = "vendor-due-diligence-svc"
        Actions = @("VENDOR_DD_INITIATE", "VENDOR_DD_VIEW")
    },
    @{
        # governance-decision-log-svc authorizes a tenant-wide read (an
        # unfiltered register, the summary, the evidence chain) and a seal on
        # authzPlatformScopeID, so this grant is checked on the platform scope
        # below. READ is the Governance Log console's register; REPLAY is the
        # auditors' API replay; GOVERNANCE_EVIDENCE_SEAL the API seal (the
        # ledger also seals itself hourly).
        #
        # No GOVERNANCE_DECISION_RECORD (decision D-DL-2, 25 Nov 2026): people
        # never write the ledger. Every governance engine records its own
        # decisions as its service principal (authorization-svc 000043,
        # 000046); this run REPLACES the bundle's actions, so it also takes
        # RECORD back from every person who held it through this bundle.
        Code    = "GOVERNANCE_FULL"
        Service = "governance-decision-log-svc"
        Actions = @("GOVERNANCE_DECISION_READ", "GOVERNANCE_DECISION_REPLAY", "GOVERNANCE_EVIDENCE_SEAL")
    },
    @{
        # policy-svc checks its actions against the legal entity when the
        # policy is entity-scoped and against authzPlatformScopeID when it is
        # not, so the platform-scope assignment below carries them too. The
        # GOV-05 lifecycle (14 Oct 2026) added review, approval, suspension,
        # retirement, the _GLOBAL variants, reads and evaluation. Both demo
        # principals hold this role; policy-svc itself refuses the author
        # approving or activating, and the suspender reviewing, so the
        # maker-checker paths stay testable with $PRINCIPAL_ID and $APPROVER_ID.
        # workflow-svc: instances, approvals and definitions. WORKFLOW_APPROVE is
        # checked on the instance's legal entity (with the workflow type and
        # approver role as ABAC attributes); definitions, cancel/escalate and
        # the tenant-wide pending list on the platform scope. Both demo
        # principals hold this role; authorization-svc's own-object SoD still
        # refuses the initiator approving their own instance.
        Code    = "WORKFLOW_FULL"
        Service = "workflow-svc"
        # Forms, work items, case opening and the audit engagement / plan /
        # review / workpaper routes (3 Dec 2026) are the rest of the action*
        # constants in workflow-svc/internal/handler; with no grant each of
        # those routes answered 403 to everyone. Sign-offs and plan approval
        # keep their own SoD in the service (preparer != reviewer).
        # CASE_MANAGE (28 Dec 2026, access-control 000086) authorizes case
        # status changes, which used to need only WORKFLOW_READ. It sits in
        # this bundle beside CASE_OPEN, so exactly the people who can open a
        # case can move it, and no new role assignment is needed (admin@'s
        # session cookie is close to the browser's 4096-byte limit).
        Actions = @("WORKFLOW_APPROVE", "WORKFLOW_READ", "WORKFLOW_CANCEL", "WORKFLOW_ESCALATE",
                    "WORKFLOW_ESCALATE_TO", "WORKFLOW_INVALIDATE", "WORKFLOW_ADMINISTER", "WORKFLOW_DEFINE",
                    "WORKFLOW_REQUEST_CHANGES",
                    "FORM_MANAGE", "FORM_APPROVE", "FORM_SUBMIT", "FORM_READ", "CASE_OPEN", "CASE_MANAGE",
                    "WORK_ITEM_MANAGE", "WORK_ITEM_COMPLETE", "WORK_ITEM_READ",
                    "AUDIT_ENGAGEMENT_CREATE", "AUDIT_ENGAGEMENT_ACCEPTANCE_SUBMIT", "AUDIT_ENGAGEMENT_ACCEPTANCE_DECIDE",
                    "AUDIT_ENGAGEMENT_MANAGE", "AUDIT_ENGAGEMENT_READ",
                    "AUDIT_PLAN_MANAGE", "AUDIT_PLAN_APPROVE", "AUDIT_PLAN_READ",
                    "AUDIT_REVIEW_MANAGE", "AUDIT_REVIEW_SIGNOFF", "AUDIT_REVIEW_READ",
                    "AUDIT_WORKPAPER_MANAGE", "AUDIT_WORKPAPER_LOCK", "AUDIT_WORKPAPER_READ")
    },
    @{
        Code    = "POLICY_FULL"
        Service = "policy-svc"
        Actions = @("POLICY_CREATE", "POLICY_CREATE_GLOBAL", "POLICY_READ", "POLICY_EVALUATE",
                    "POLICY_VERSION_CREATE", "POLICY_VERSION_CREATE_GLOBAL",
                    "POLICY_VERSION_APPROVE", "POLICY_VERSION_APPROVE_GLOBAL",
                    "POLICY_VERSION_ACTIVATE", "POLICY_VERSION_ACTIVATE_GLOBAL",
                    "POLICY_VERSION_SUSPEND", "POLICY_VERSION_SUSPEND_GLOBAL",
                    "POLICY_VERSION_RETIRE", "POLICY_VERSION_RETIRE_GLOBAL",
                    # V-001 PDC-05 certification (access-control 000058). This
                    # script REPLACES a bundle's actions, so they belong here:
                    # until 18 Nov only e2e-policy-deps.py added them, by psql,
                    # and every seed run took them away again.
                    "POLICY_TEST_MANAGE", "POLICY_TEST_RUN", "POLICY_WAIVER_REQUEST", "POLICY_WAIVER_APPROVE",
                    "POLICY_SIMULATE", "POLICY_EVIDENCE_REDELIVER",
                    # REF-07 accounting policies (access-control 000039/000040).
                    # The emergency suspension is still honoured only under a live
                    # break-glass session; holding the action alone suspends nothing.
                    "ACCOUNTING_POLICY_DRAFT", "ACCOUNTING_POLICY_APPROVE", "ACCOUNTING_POLICY_ACTIVATE",
                    "ACCOUNTING_POLICY_EMERGENCY_SUSPEND")
    },
    @{
        # policy-svc's control tests and attestations (doc7 E3/E6) authorize
        # against the platform scope.
        Code    = "CONTROL_TESTS_FULL"
        Service = "policy-svc"
        Actions = @("CONTROL_TEST_DEFINITION_CREATE", "CONTROL_TEST_DEFINITION_READ",
                    "CONTROL_TEST_EXECUTION_RECORD", "CONTROL_TEST_EXECUTION_READ",
                    "CONTROL_EFFECTIVENESS_READ", "ATTESTATION_CREATE", "ATTESTATION_READ",
                    "ATTESTATION_REVOKE")
    },
    @{
        # configuration-feature-flag-svc authorizes config and flag writes
        # against authzPlatformScopeID -- a config value or flag shapes
        # platform behaviour, so it is a platform action, not an entity one.
        #
        # FOUR actions, not two. A config entry or flag written with no
        # tenant_id is the environment-wide DEFAULT: it applies to every tenant
        # that has not set its own value. Writing one and writing your own
        # organisation's value are not the same act, and used to be the same
        # grant -- so a principal provisioned to manage one organisation could
        # change what every other organisation reads. RLS cannot catch it
        # either: a global row genuinely belongs to no tenant, so the policy's
        # WITH CHECK admits a NULL tenant_id unconditionally.
        #
        # Both are in this bundle because this seeds a DEVELOPMENT stack,
        # exactly as RETENTION_FULL pairs create and release -- in a real
        # deployment "change my organisation's settings" and "change the
        # default for everyone" are the pair you would want held by different
        # people.
        Code    = "CONFIG_FULL"
        Service = "configuration-feature-flag-svc"
        Actions = @(
            "CONFIGURATION_WRITE", "CONFIGURATION_GLOBAL_WRITE",
            "FEATURE_FLAG_WRITE", "FEATURE_FLAG_GLOBAL_WRITE"
        )
    },
    @{
        # notification-svc authorizes sends against the target legal entity
        # and views against the legal entity being queried, so the console
        # grants these on the legal entity scope.
        #
        # The ZS-SVC-Y-001 control plane (30 Sep 2026) also authorizes intent
        # and template authorship (TEMPLATE_MANAGE), their activation and
        # publication (TEMPLATE_APPROVE), suppression and circuit/stream
        # controls (NOTIFICATION_SUPPRESS) and UNKNOWN reconciliation /
        # operator evidence (NOTIFICATION_RESOLVE_OUTCOME). Without them every
        # NCD authoring or approval call is a 403 on this stack. Maker-checker
        # is enforced by the service (author != approver), not by withholding
        # a grant, so one development bundle can hold both halves.
        Code    = "NOTIFICATION_FULL"
        Service = "notification-svc"
        Actions = @(
            "NOTIFICATION_SEND", "NOTIFICATION_VIEW", "TEMPLATE_MANAGE", "TEMPLATE_APPROVE",
            "NOTIFICATION_SUPPRESS", "NOTIFICATION_RESOLVE_OUTCOME"
        )
    },
    @{
        # board-resolutions-svc authorizes meeting creation against the
        # meeting's legal entity and resolution create / vote / pass against
        # the resolution's own legal entity, so the console grants these on
        # the legal entity scope.
        Code    = "BOARD_FULL"
        Service = "board-resolutions-svc"
        Actions = @("MEETING_CREATE", "RESOLUTION_CREATE", "RESOLUTION_VOTE", "RESOLUTION_PASS")
    },
    @{
        # secret-vault-integration-svc authorizes every mutation against
        # authzPlatformScopeID (its handler falls back to the platform scope
        # when a request carries no legal_entity_id, which is the console's
        # normal posture). Holds the policy, material, lease and rotate grants.
        # The reads and the break-glass actions were added on 3 Dec 2026 (user
        # approved): the service has gated them since September, and without
        # them every vault read answered 403, so the Secret Vault console could
        # list nothing. Emergency retrieval still needs an ACTIVE shared-secret
        # exception approved by a different principal than the retriever.
        Code    = "VAULT_FULL"
        Service = "secret-vault-integration-svc"
        Actions = @(
            "SECRET_POLICY_CREATE", "SECRET_POLICY_VERSION_CREATE", "SECRET_POLICY_VERSION_ACTIVATE",
            "SECRET_MATERIAL_WRITE", "SECRET_LEASE_REVOKE", "SECRET_ROTATE",
            "SECRET_POLICY_LIST", "SECRET_POLICY_VERSION_LIST", "SECRET_LEASE_READ", "SECRET_AUDIT_READ",
            "SECRET_EXCEPTION_CREATE", "SECRET_EXCEPTION_LIST", "SECRET_EXCEPTION_REVOKE",
            "SECRET_EMERGENCY_RETRIEVAL"
        )
    },
    @{
        # contract-lifecycle-svc authorizes each lifecycle transition against
        # the contract's own legal entity: CONTRACT_CREATE on draft, then a
        # distinct grant per transition. The FE comment that once claimed this
        # service skipped authorization was stale -- every mutation goes
        # through authorization-svc and fails closed on a denial.
        Code    = "CONTRACT_FULL"
        Service = "contract-lifecycle-svc"
        Actions = @(
            "CONTRACT_CREATE", "CONTRACT_UPDATE", "CONTRACT_SUBMIT_FOR_APPROVAL",
            "CONTRACT_ACTIVATE", "CONTRACT_TERMINATE"
        )
    },
    @{
        # schema-registry-svc gates every schema registration on SCHEMA_PUBLISH.
        #
        # This bundle was MISSING, and the console's "Register a version" form
        # worked anyway on this machine only by accident: a hand-made bundle
        # (SRB on role SR_1255) had been left in the dev database by some
        # earlier ad-hoc seeding. On a fresh volume, in CI, or on anyone else's
        # machine, nothing granted SCHEMA_PUBLISH and every registration was a
        # 403 -- the whole write path dead, with the page still rendering
        # normally. A grant that exists only in one developer's database is
        # indistinguishable from a working feature right up until someone else
        # tries it.
        #
        # Event contracts are platform-wide reference data with no legal entity
        # of their own, so the service authorizes against
        # AUTHZ_PLATFORM_SCOPE_ID when a request carries no legal entity --
        # the same synthetic scope jurisdiction-rules-svc uses. Both scopes are
        # granted below for that reason.
        Code    = "SCHEMA_FULL"
        Service = "schema-registry-svc"
        Actions = @("SCHEMA_PUBLISH")
    },
    @{
        # jurisdiction-rules-svc gates all five of its admin routes. Like
        # schema-registry-svc's, this bundle was missing entirely, so the whole
        # write surface was 403 for every principal -- and unlike that one there
        # was not even a stray hand-made grant making it appear to work. This
        # was recorded as an open gap when the service was hardened on 5 Aug and
        # is only now closed.
        #
        # Jurisdictions are platform-wide reference data: "GB" is not owned by a
        # legal entity. The service authorizes every mutation against
        # AUTHZ_PLATFORM_SCOPE_ID (it has no per-entity scope at all and
        # requires that variable at startup), so these are verified on the
        # platform scope below.
        #
        # The action strings are derived by the service as
        # upper(resource + "_" + action) -- see internal/authz ActionType -- so
        # they must match the resource/action pairs its handlers pass, not a
        # naming convention invented here.
        # obligations-svc gates its three mutations against the obligation's
        # own LEGAL ENTITY -- the authority to raise or close a statutory
        # obligation is entity-scoped, not platform-wide, so this bundle is
        # verified on the legal entity rather than the platform scope.
        #
        # There was no bundle at all because there was no authorization at all:
        # the service shipped with a documented deferral ("Authorization
        # Service ... doesn't exist") that had gone stale, leaving an open
        # write surface on a compliance register.
        #
        # APPLICABILITY_DECISION_RECORD was added when the applicability write
        # was gated. That route had been the one ungated write left in the
        # service: its file's header still claimed obligations-svc had no authz
        # client, which had been true when it was written and was not true after
        # the other three were gated. Recording whether an obligation APPLIES is
        # the strongest of the four -- filings, evidence and aging are all
        # derived from that answer -- so it is a distinct action, not folded into
        # OBLIGATION_CREATE.
        Code    = "OBLIGATION_FULL"
        Service = "obligations-svc"
        # OBLIGATION_UPDATE (30 Nov 2026): attribute edits (title, owner,
        # due date...) and control links (000018) from the Obligations console.
        # The definitions, entity mappings, clocks and escalation policies
        # (3 Dec 2026) are the rest of internal/authz's Action* constants:
        # without them every clock create / satisfy answered 403 (24 refusals
        # for legal.counsel@ on 30 Nov) and definitions could not be authored.
        Actions = @("OBLIGATION_CREATE", "OBLIGATION_STATUS_UPDATE", "FILING_REQUIREMENT_CREATE",
                    "APPLICABILITY_DECISION_RECORD", "OBLIGATION_READ", "FILING_REQUIREMENT_READ",
                    "APPLICABILITY_DECISION_READ", "OBLIGATION_UPDATE", "FILING_REQUIREMENT_STATUS_UPDATE",
                    "OBLIGATION_DEFINITION_MANAGE", "OBLIGATION_DEFINITION_READ", "OBLIGATION_ENTITY_MAPPING_MANAGE",
                    "OBLIGATION_CLOCK_CREATE", "OBLIGATION_CLOCK_SATISFY", "OBLIGATION_CLOCK_RECALCULATE",
                    "OBLIGATION_CLOCK_WAIVE", "OBLIGATION_CLOCK_NOT_APPLICABLE", "OBLIGATION_ESCALATION_POLICY_MANAGE")
    },
    @{
        # delegated-authority-svc had NO bundle at all, so every one of its
        # four routes answered 403 to every principal -- the same shape as
        # jurisdiction-rules-svc before 17 Aug. The service has enforced
        # authorization since it was written; nothing had ever granted it.
        #
        # DELEGATION_ADMINISTER is deliberately NOT in this bundle. It is the
        # authority to create a delegation naming SOMEONE ELSE as delegator,
        # and handing it to the demo principal alongside DELEGATION_CREATE
        # would restore exactly the escalation this pass closed. It belongs to
        # a delegation administrator, granted separately and deliberately --
        # see BOARD_SMOKE_PASSER for the same "second principal, on purpose"
        # pattern.
        # document-vault-svc had no bundle because it had no authorization: every
        # route, including the download, answered anything that reached the port.
        #
        # DOWNLOAD is granted here alongside READ because the demo console needs
        # to fetch content, but note they are DIFFERENT actions on purpose --
        # knowing a document exists and reading its bytes are different
        # disclosures, and a real deployment should be able to grant one without
        # the other. ACCESS_LOG_READ is likewise separate: it is the record an
        # investigator consults.
        Code    = "DOCUMENT_FULL"
        Service = "document-vault-svc"
        Actions = @("DOCUMENT_CREATE", "DOCUMENT_READ", "DOCUMENT_DOWNLOAD",
            "DOCUMENT_VERSION_CREATE", "DOCUMENT_ACCESS_LOG_READ")
    },
    @{
        Code    = "DELEGATION_FULL"
        Service = "delegated-authority-svc"
        Actions = @("DELEGATION_CREATE", "DELEGATION_VIEW", "DELEGATION_REVOKE")
    },
    @{
        # tenant-entity-registry-svc had NO bundle: the demo principals held only
        # ENTITY_CREATE (from another bundle), so the Tenants & Entities console's
        # change requests, registry duplicates, approvals, ownership, parties,
        # addresses, registrations, workspaces and tenant lifecycle all answered
        # 403 (3 Dec 2026 cross-domain test). The registry builds its action as
        # RESOURCE_ACTION (internal/authz ActionType); this list is the
        # registry's entries in access-control's permission taxonomy plus the
        # code-only ones (addresses, books, dimensions, imports, contacts).
        # Maker-checker is the registry's own: approval_service refuses a maker
        # deciding their own request (ErrSelfApproval), so one development
        # bundle can hold both halves, as IDENTITY_ADMIN_FULL does.
        # Deliberately NOT granted: the sensitive-identifier reveals
        # (ENTITY_SENSITIVE_IDENTIFIER_READ, ENTITY_OWNERSHIP_VIEW_SENSITIVE,
        # PARTY_IDENTIFIER_REVEAL, REGISTRATION_NUMBER_REVEAL -- each a separate,
        # purpose-bound disclosure; lists mask without them) and the CRITICAL
        # catch-alls ENTITY_MANAGE, TENANT_ADMIN and PARTY_MERGE.
        Code    = "TENANT_REGISTRY_FULL"
        Service = "tenant-entity-registry-svc"
        Actions = @(
            "APPROVAL_REQUEST_READ",
            "ENTITY_REGISTRY_CONFLICT_READ", "ENTITY_REGISTRY_CONFLICT_RESOLVE", "ENTITY_REGISTRY_CONFLICT_RESOLVE_APPROVE",
            "ENTITY_CREATE", "ENTITY_UPDATE", "ENTITY_ACTIVATE", "ENTITY_STATUS_TRANSITION",
            "ENTITY_VERIFY", "ENTITY_VERIFY_APPROVE", "ENTITY_PROFILE_AMEND", "ENTITY_PROFILE_AMEND_APPROVE",
            "ENTITY_MERGE", "ENTITY_MERGE_APPROVE", "ENTITY_UNMERGE", "ENTITY_UNMERGE_APPROVE",
            "ENTITY_HIERARCHY_CREATE", "ENTITY_HIERARCHY_END_DATE", "ENTITY_JURISDICTION_ASSIGN", "ENTITY_JURISDICTION_END_DATE",
            "ENTITY_OWNERSHIP_VIEW", "ENTITY_OWNERSHIP_PROPOSE", "ENTITY_OWNERSHIP_APPROVE",
            "ENTITY_OWNERSHIP_SUPERSEDE", "ENTITY_OWNERSHIP_END",
            # The tenant-administration reads (tenant record, defaults, host
            # bindings, lifecycle, workspaces, residency region, registry
            # summary), checked since 9 Dec 2026 (access-control 000073).
            "TENANT_READ",
            # Read gate phase 2 (RG-2, access-control 000075): the entity
            # directory and records, and the reference / master data (FX,
            # units, reference sets, dimensions, books, parties, addresses,
            # registrations, imports, residency).
            "ENTITY_READ", "MASTER_DATA_READ",
            "TENANT_PROVISION", "TENANT_PROVISION_APPROVE", "TENANT_ACTIVATE", "TENANT_ACTIVATE_APPROVE",
            "TENANT_SUSPEND", "TENANT_RESUME", "TENANT_LIFECYCLE_TRANSITION", "TENANT_DEFAULTS_CHANGE",
            "TENANT_HOME_REGION_CHANGE", "TENANT_HOME_REGION_CHANGE_APPROVE", "TENANT_HOST_BINDING_CREATE",
            "TENANT_INITIATE_TERMINATION", "TENANT_INITIATE_TERMINATION_APPROVE",
            "TENANT_COMPLETE_TERMINATION", "TENANT_COMPLETE_TERMINATION_APPROVE",
            "TENANT_PROVISIONING_RETRY", "TENANT_PROVISIONING_ABANDON", "TENANT_PROVISIONING_ABANDON_APPROVE",
            "WORKSPACE_CREATE", "WORKSPACE_UPDATE", "WORKSPACE_STATUS_TRANSITION",
            "ESTABLISHMENT_CREATE", "ADDRESS_CREATE", "ADDRESS_AMEND", "ADDRESS_LINK", "ADDRESS_VERIFY",
            "REGISTRATION_CREATE", "REGISTRATION_IDENTIFIER_VALIDATE", "REGISTRATION_OBLIGATION_RESOLVE",
            "RESIDENCY_POLICY_CREATE", "TAX_IDENTITY_BUNDLE_CREATE", "TAX_IDENTITY_BUNDLE_STATUS_TRANSITION",
            "PARTY_CREATE", "PARTY_AMEND", "PARTY_IDENTIFIER_LINK", "PARTY_IDENTIFIER_VERIFY",
            "PARTY_RESOLUTION_DECIDE", "PARTY_ROLE_MANAGE",
            "PARTY_CONTACT_CREATE", "PARTY_CONTACT_READ", "PARTY_CONTACT_VERIFY", "PARTY_CONTACT_RETIRE",
            "ACCOUNTING_BOOK_CREATE", "DIMENSION_TYPE_CREATE",
            "MASTER_IMPORT_UPLOAD", "MASTER_IMPORT_APPROVE", "MASTER_IMPORT_CANCEL"
        )
    },
    @{
        # exception-escalation-svc had NO bundle: every case read and write
        # answered 403 to every demo principal, so My Work > Exceptions could
        # neither log an exception nor move a case (EXCEPTION_CREATE refused
        # for legal.counsel@ on 30 Nov). Copied from the action* constants in
        # exception-escalation-svc/internal/handler. The service itself refuses
        # the raiser resolving or closing their own case.
        Code    = "EXCEPTION_ESCALATION_FULL"
        Service = "exception-escalation-svc"
        Actions = @("EXCEPTION_CREATE", "EXCEPTION_UPDATE", "EXCEPTION_READ", "ESCALATION_CREATE", "ESCALATION_READ")
    },
    @{
        # SUPERSEDE is separate from CREATE on purpose, and the split is the
        # whole point of the pair. Recording a new precedence rule adds a
        # ranking; ending one CHANGES WHICH SOURCE THE PLATFORM BELIEVES for a
        # field family, silently and everywhere, from the moment it takes
        # effect. Someone who may propose a ranking should not automatically be
        # able to switch the platform's system of record.
        #
        # VIEW is separate from both because the register is the platform's
        # trust topology -- which connected systems are believed over which --
        # and reading it is a disclosure even though the rows belong to no
        # tenant. It ran no authorization at all until this pass.
        #
        # NORMALIZED_FACT_VIEW is separate again: unlike the rules, facts are
        # tenant business data and the route returns raw fact values.
        Code    = "SOURCE_AUTHORITY_FULL"
        Service = "source-authority-svc"
        Actions = @(
            "SOURCE_AUTHORITY_MAP_CREATE", "SOURCE_AUTHORITY_MAP_VIEW",
            "SOURCE_AUTHORITY_MAP_SUPERSEDE",
            "NORMALIZED_FACT_RECORD", "NORMALIZED_FACT_VIEW"
        )
    },
    @{
        Code    = "JURISDICTION_FULL"
        Service = "jurisdiction-rules-svc"
        Actions = @(
            "JURISDICTION_CREATE", "JURISDICTION_DEACTIVATE",
            "JURISDICTION_RULE_CREATE", "JURISDICTION_RULE_TRANSITION",
            "JURISDICTION_RULE_RECORD_DRIFT", "JURISDICTION_RULE_VALIDATE",
            # REF-01 aliases and maker-checker imports, REF-10 payment terms.
            "JURISDICTION_ALIAS_AMEND", "JURISDICTION_ALIAS_END",
            "JURISDICTION_IMPORT_PROPOSE", "JURISDICTION_IMPORT_APPROVE", "JURISDICTION_IMPORT_VIEW",
            "PAYMENT_TERM_CREATE", "PAYMENT_TERM_APPROVE", "PAYMENT_TERM_SUPERSEDE", "PAYMENT_TERM_RETIRE",
            # D2-1 completion (access-control 000052): console summary, J-10
            # backfill, J-16 parked events, API-5 operations.
            "JURISDICTION_SUMMARY_VIEW", "JURISDICTION_ENTITY_BACKFILL",
            "JURISDICTION_OUTBOX_EVENT_VIEW", "JURISDICTION_OUTBOX_EVENT_REQUEUE",
            "JURISDICTION_OPERATION_VIEW", "JURISDICTION_OPERATION_CANCEL"
        )
    },
    @{
        # ZS-JUR-001 Wave 2 runtime resolver: what a CALLING service (tax
        # determination, invoicing, filing) needs. Deliberately separate from
        # the registry/admin bundle: a caller can resolve a rule and read its
        # decision evidence, and cannot author, sign or certify anything.
        Code    = "JURISDICTION_RESOLVER_CALLER"
        Service = "jurisdiction-rules-svc"
        Actions = @(
            "RULE_RESOLUTION_RESOLVE", "RULE_DECISION_VIEW",
            "OBLIGATION_CALCULATION_CALCULATE", "REGULATORY_CALCULATION_EXECUTE", "PAYROLL_PARAMETERS_RESOLVE", "RETENTION_RULE_RESOLVE", "ACCOUNTING_MAPPING_RESOLVE", "SUBMISSION_PROFILE_RESOLVE", "REGULATORY_SUBMISSION_CREATE", "REGULATORY_SUBMISSION_VIEW", "REGULATORY_SUBMISSION_RECORD_EVENT", "JURISDICTION_SUPPORT_VIEW",
            "REGISTRATION_IDENTIFIER_VALIDATE", "LICENCE_EVALUATE", "SCHEME_ELECTION_EVALUATE", "THRESHOLD_MONITOR_EVALUATE", "JURISDICTION_DECISION_RESOLVE", "REGISTRATION_OBLIGATION_RESOLVE"
        )
    },
    @{
        # ZS-JUR-001 Wave 0 registries. The demo bundle grants every action to
        # one role; real tenants must split authoring (create), independent
        # review/approval (REVIEW, APPROVE) and pack submission across roles.
        # The service additionally refuses a reviewer/approver who authored
        # the record, so one demo principal can create but not self-approve.
        Code    = "JURISDICTION_PACK_REGISTRY_FULL"
        Service = "jurisdiction-rules-svc"
        Actions = @(
            "REGULATORY_REGIME_CREATE",
            "REGULATORY_SOURCE_CREATE", "REGULATORY_SOURCE_REVIEW", "REGULATORY_SOURCE_SUPERSEDE",
            "INTERPRETATION_RECORD_CREATE", "INTERPRETATION_RECORD_APPROVE",
            "JURISDICTION_PACK_CREATE",
            "JURISDICTION_PACK_VERSION_CREATE", "JURISDICTION_PACK_VERSION_SUBMIT",
            # Wave 1: compile, sign and verify are separate capabilities, as are
            # registering/retiring/revoking trusted signing keys. Grant them to
            # different roles in real environments.
            "JURISDICTION_PACK_VERSION_COMPILE", "JURISDICTION_PACK_VERSION_SIGN", "JURISDICTION_PACK_VERSION_VERIFY",
            "PACK_SIGNING_KEY_REGISTER", "PACK_SIGNING_KEY_RETIRE", "PACK_SIGNING_KEY_REVOKE",
            # Wave 3: test authoring, test execution, independent review and
            # certification are separate capabilities. The service also refuses
            # a reviewer/certifier who built the version, so even this single
            # demo role cannot certify its own work with one principal.
            "JURISDICTION_PACK_VERSION_AUTHOR_TESTS", "JURISDICTION_PACK_VERSION_EXECUTE_TESTS",
            "JURISDICTION_PACK_VERSION_REVIEW", "JURISDICTION_PACK_VERSION_CERTIFY",
            # Wave 2: dropping the resolver's verified-artifact cache is an
            # operator action (after a key revocation or a withdrawal).
            "RESOLVER_CACHE_INVALIDATE",
            # Wave 7: release and rollout are separate capabilities, as is the
            # emergency stop and hotfix declaration. Grant publish, deploy,
            # rollback and block/unblock to different roles in real
            # environments; the demo bundle gives one role all of them.
            "JURISDICTION_PACK_VERSION_PUBLISH", "JURISDICTION_PACK_VERSION_SUPERSEDE", "REMEDIATION_CASE_OPEN", "REMEDIATION_CASE_VIEW", "REMEDIATION_CASE_DISPOSE", "REMEDIATION_CASE_CLOSE", "JURISDICTION_PACK_VERSION_WITHDRAW",
            "JURISDICTION_PACK_VERSION_BLOCK", "JURISDICTION_PACK_VERSION_UNBLOCK",
            "JURISDICTION_PACK_VERSION_DEPLOY", "JURISDICTION_PACK_VERSION_ROLLBACK",
            "JURISDICTION_PACK_VERSION_DECLARE_HOTFIX", "JURISDICTION_PACK_VERSION_COMPLETE_RETROSPECTIVE",
            "DEPLOYMENT_REGION_CREATE", "DEPLOYMENT_RING_CREATE",
            "SOURCE_CHANGE_NOTICE_CREATE", "SOURCE_CHANGE_NOTICE_REVIEW", "SOURCE_CHANGE_NOTICE_CLOSE",
            "PACK_OPS_METRICS_VIEW",
            # Wave 4 (calendar half): authoring, sourcing and publishing of
            # calendars and obligation rules are separate capabilities, and the
            # service refuses a publisher who authored the same record.
            "REGULATORY_CALENDAR_CREATE", "REGULATORY_CALENDAR_VERSION_CREATE",
            "REGULATORY_CALENDAR_VERSION_SET_SOURCES", "REGULATORY_CALENDAR_VERSION_PUBLISH",
            "OBLIGATION_RULE_CREATE", "OBLIGATION_RULE_SET_PROVENANCE", "OBLIGATION_RULE_PUBLISH",
            # Wave 4 (tax half): typed calculation parameters (rates, bands, rounding).
            "JURISDICTION_RULE_SET_PARAMETERS",
            # Wave 8: jurisdiction rollout governance (portfolio, readiness evidence, expert approval, launch).
            "JURISDICTION_ROLLOUT_CREATE", "JURISDICTION_ROLLOUT_SEED", "JURISDICTION_ROLLOUT_VIEW", "JURISDICTION_ROLLOUT_SET_OWNER", "JURISDICTION_ROLLOUT_LINK_PACKS",
            "JURISDICTION_ROLLOUT_ATTEST", "JURISDICTION_ROLLOUT_EXPERT_APPROVE", "JURISDICTION_ROLLOUT_TRANSITION", "JURISDICTION_SUPPORT_VIEW",
            "JURISDICTION_RULE_SET_PROVENANCE"
        )
    },
    @{
        # access-control-svc is the governed authoring layer in front of
        # authorization-svc's own admin API. Without this grant the /admin/
        # access-control page reads fine and every write 403s, which looks like
        # a broken page rather than an ungranted action.
        #
        # Entity-scoped, not platform: the service authorizes ROLE_MANAGE
        # against the legal_entity_id in the request body.
        Code    = "ACCESS_CONTROL_FULL"
        Service = "access-control-svc"
        Actions = @("ROLE_MANAGE")
    },
    @{
        # authorization-svc admin API. These actions gate the 22 /v1/admin/* routes
        # that create/manage roles, bundles, assignments, SoD rules, ABAC rules,
        # delegations, PAM, break-glass and support sessions. They are
        # PLATFORM-SCOPED: authorization-svc is the platform's authorization
        # engine, so managing its configuration is a platform-wide act.
        #
        # The demo principal gets this on the platform scope assignment below.
        Code    = "IAM_ADMIN_FULL"
        Service = "authorization-svc"
        Actions = @(
            "iam.role.manage",
            "iam.permission_bundle.manage",
            "iam.assignment.grant",
            "iam.assignment.revoke",
            # Reading another principal's grants (entity-scope/validate for
            # someone else) -- the access-control console's audit page.
            "iam.assignment.read",
            # Security approval of a CRITICAL-risk assignment request in
            # access-control-svc (its migration 000013). The demo approver
            # approves the audit's CRITICAL requests, so it holds this.
            "iam.assignment.approve_privileged",
            "iam.sod_rule.manage",
            # Authorization Standard Appendix A, as authorization-svc now gates:
            # the full decision log and its rationale (iam.policy.read), the
            # GOV-03 cache invalidation command (iam.policy.publish), the SoD
            # exception register (iam.sod_rule.read) and approving a GOV-04
            # compensating control (iam.sod_rule.publish).
            "iam.policy.read",
            "iam.policy.publish",
            "iam.sod_rule.read",
            "iam.sod_rule.publish",
            # The admin registers' read permissions (§21 "no broad IAM
            # discovery"): roles and bundles, delegations.
            "iam.role.read",
            "iam.delegation.read",
            # access-control-svc checks these on its reads since 9 Dec 2026
            # (its migration 000072): iam.role.read above covers the catalogue,
            # iam.assignment.read the assignment requests, and this one the
            # access review campaigns.
            "iam.access_review.read",
            "iam.abac_rule.manage",
            "iam.delegation.grant",
            "iam.delegation.revoke",
            "iam.pam.manage",
            "iam.break_glass.manage",
            "iam.support.manage",
            # Session controls (authorization-svc 000030): the SUBJECT of a JIT
            # or break-glass session must be eligible, an independent approver
            # decides a high-impact JIT request, and a reviewer attests a session
            # once it ends. Both demo principals hold this role, so each can be
            # the other's approver; the service still refuses the requester and
            # the subject as their own checker.
            "iam.pam.eligible",
            "iam.pam.approve",
            "iam.break_glass.eligible",
            "iam.session.review",
            # Governed changes (000034-000035): approving a break-glass request,
            # and requesting / deciding an authority limit.
            "iam.break_glass.approve",
            "iam.authority_limit.manage",
            "iam.authority_limit.approve",
            # Workload bindings (§16): the register read and its writes share
            # one action.
            "iam.workload.manage",
            # ORG-06 SuspendAssignment (authorization-svc 000037, access-control
            # 000036): the console's Role grants drawer suspends and resumes a
            # grant. access-control creates no production template for these
            # (a Security role-design decision), so only the demo operators
            # hold them; the service still refuses a holder resuming their own.
            "iam.assignment.suspend",
            "iam.assignment.resume"
        )
    },
    @{
        # identity-context-svc's principal and session administration, which it
        # authorizes against the legal entity in the caller's envelope. Its own
        # seed (scripts/seed-local-verification.sh) granted the retired
        # PRINCIPAL_STATUS_MANAGE until 2 Nov 2026, so every suspend / reactivate
        # from the console answered 403. IDENTITY_PRINCIPAL_STATUS_SET is HIGH
        # (access-control 000021): suspending a principal denies them every
        # action at authorization-svc's layer 0.
        Code    = "IDENTITY_ADMIN_FULL"
        Service = "identity-context-svc"
        # The rest (3 Nov 2026) are what the rebuilt /admin/identity console
        # calls: lifecycle (AU-09), maker-checker resets, sign-in events,
        # support access, MFA reset and merge (ORG-1). The demo principal
        # holds both reset halves; the service itself refuses a self-approval.
        Actions = @("IDENTITY_SESSION_READ", "IDENTITY_SESSION_INVALIDATE",
                    "IDENTITY_PRINCIPAL_READ", "IDENTITY_PRINCIPAL_STATUS_SET",
                    "IDENTITY_PRINCIPAL_CREATE", "IDENTITY_PASSWORD_RESET_REQUEST",
                    "IDENTITY_PASSWORD_RESET_APPROVE", "IDENTITY_AUTH_EVENTS_READ",
                    "IDENTITY_SUBJECT_MERGE", "IDENTITY_MFA_RESET",
                    # 11 Dec 2026 (access-control 000076): a password locked
                    # after too many wrong tries holds until an administrator
                    # unlocks it (POST /v1/principals/{id}/password/unlock).
                    "IDENTITY_PASSWORD_UNLOCK",
                    "IDENTITY_SUPPORT_CONTEXT_ATTACH", "IDENTITY_SUPPORT_CONTEXT_REVIEW",
                    "IDENTITY_SUPPORT_CONTEXT_APPROVE", "IDENTITY_SUPPORT_CONTEXT_REVOKE",
                    "IDENTITY_CONTEXT_EXPLAIN", "IDENTITY_CONTEXT_CACHE_REFRESH",
                    "IDENTITY_CONTEXT_TENANT_INVALIDATE",
                    # Federation (access-control 000027, 3 Nov 2026): the
                    # console's Federation tab reads, and the governed
                    # connection commands when FEDERATION_ENABLED. The demo
                    # principal holds both configure and approve, as it holds
                    # both reset halves; the service refuses an approver who
                    # proposed the version.
                    "FEDERATION_READ", "FEDERATION_CONFIGURE", "FEDERATION_APPROVE",
                    "FEDERATION_SUSPEND", "FEDERATION_LINK", "FEDERATION_PROVISIONING_MANAGE")
    },
    @{
        # identity-context-svc's federation provisioning operator (IC-15 / S1-B5).
        # The provisioning pipeline (internal/federation/provision.go) calls
        # access-control-svc to create assignments for mapped roles. It acts as
        # svc-identity-context and must hold ROLE_MANAGE on the legal entities its
        # mappings name: an operator grant, never something federation gives itself.
        # The production grant is provisioned by access-control-svc migration 000061
        # in every tenant; this bundle is the demo tenant verification.
        Code    = "IDENTITY_PROVISIONING_OPERATOR"
        Service = "identity-context-svc"
        # 14 Dec 2026 (authorization 000050): access-control-svc forwards
        # svc-identity-context to authorization-svc's role-assignment admin
        # API, which needs iam.assignment.grant (and revoke on deprovision).
        Actions = @("ROLE_MANAGE", "iam.assignment.grant", "iam.assignment.revoke")
    },
    @{
        # siem-integration-svc (access-control 000024): configuring where the
        # tenant's security telemetry goes, and reading the stream
        # authorization-svc and the auth plane send it.
        Code    = "SIEM_FULL"
        Service = "siem-integration-svc"
        Actions = @("SIEM_EXPORTER_CREATE", "SIEM_EXPORTER_READ", "SIEM_EVENT_READ")
    },
    @{
        # 15 Dec 2026 (access-control 000078): the console's Gateway
        # Authentication page and its verify tool explain how the edge decides
        # (trusted headers, edge strip, when checks fail open), so they are for
        # platform and security operators only. The console asks for this
        # action before rendering either; gateway-auth-svc's probes stay public.
        Code    = "GATEWAY_DIAGNOSTICS"
        Service = "console (gateway-auth-svc diagnostics)"
        Actions = @("GATEWAY_DIAGNOSTICS_READ")
    },
    @{
        # retention-registry-svc. LEGAL_HOLD_RELEASE is deliberately in the same
        # bundle as LEGAL_HOLD_CREATE for the demo principal only because this
        # seeds a DEVELOPMENT stack -- in a real deployment engaging a freeze and
        # lifting one are exactly the pair you would want held by different
        # people, since releasing a hold unblocks deletion of records an
        # authority ordered frozen.
        #
        # NOTE ON SCOPE. This service passes the request's tenant_id as the
        # authorization scope rather than a legal_entity_id, and falls back to the
        # platform scope when it is absent. The role below is assigned on both the
        # legal entity AND the tenant, so a tenant-scoped hold is covered without
        # anything special here. A PLATFORM-WIDE hold or policy sends no tenant
        # and so authorizes against the platform scope, which is why this bundle
        # is also listed in $PLATFORM_SCOPED_ACTION_CODES -- the console offers
        # that as a checkbox, so both paths are reachable from the UI.
        Code    = "RETENTION_FULL"
        Service = "retention-registry-svc"
        Actions = @("RETENTION_POLICY_CREATE", "LEGAL_HOLD_CREATE", "LEGAL_HOLD_RELEASE", "LEGAL_HOLD_READ")
    },
    @{
        # audit-event-store-svc. The store is one global hash chain shared by every
        # tenant, so every route -- the read, the verify and all four archive
        # routes -- authorizes against the PLATFORM scope (platformScopeID in its
        # handler.go), which is why this bundle is listed in
        # $PLATFORM_SCOPED_ACTION_CODES. Without it the console's Audit Events page
        # reaches the service and is refused 403 "not authorized to perform this
        # action": the grant simply never existed on a fresh volume.
        #
        # ARCHIVE_MANAGE is separate from EVENT_READ on purpose. Reading the chain
        # and sealing a range of it into an archive are different powers; the pair
        # is held together here only because this seeds a DEVELOPMENT stack.
        Code    = "AUDIT_FULL"
        Service = "audit-event-store-svc"
        Actions = @("AUDIT_EVENT_READ", "AUDIT_ARCHIVE_MANAGE")
    },
    @{
        # evidence-manifest-svc. These authorize against the manifest's own legal
        # entity, so a legal-entity assignment covers them. EVIDENCE_MANIFEST_READ
        # was granted nowhere, so listing and downloading a manifest was refused
        # even for the principal who had just generated it. AUDIT_POPULATION_* and
        # sampling share the service (AUD-03/AUD-04).
        Code    = "EVIDENCE_MANIFEST_FULL"
        Service = "evidence-manifest-svc"
        Actions = @("EVIDENCE_MANIFEST_GENERATE", "EVIDENCE_MANIFEST_READ",
                    "AUDIT_POPULATION_WRITE", "AUDIT_POPULATION_READ")
    },
    @{
        # workflow-history-svc is a read-only consumer of workflow events; its two
        # read routes check one action against the legal entity.
        Code    = "WORKFLOW_HISTORY_FULL"
        Service = "workflow-history-svc"
        Actions = @("WORKFLOW_HISTORY_READ")
    },
    @{
        # reporting-orchestration-svc, AUD-10 audit-trail export. Every action
        # authorizes against the caller's legal entity. The service itself refuses
        # an approver who is also the requester (SELF_APPROVAL_FORBIDDEN, and a
        # database CHECK), so one principal holding request AND approve cannot
        # approve its own export -- the second demo principal does that. RECEIVE
        # is checked for the person an export is delivered TO, not the deliverer.
        Code    = "AUDIT_EXPORT_FULL"
        Service = "reporting-orchestration-svc"
        Actions = @("AUDIT_EXPORT_READ", "AUDIT_EXPORT_REQUEST", "AUDIT_EXPORT_APPROVE",
                    "AUDIT_EXPORT_BUILD", "AUDIT_EXPORT_REDACT", "AUDIT_EXPORT_SEAL",
                    "AUDIT_EXPORT_DELIVER", "AUDIT_EXPORT_RECEIVE", "AUDIT_EXPORT_REVOKE")
    },
    @{
        # search-indexer-svc (ZS-SVC-AB-001 ESR-01..ESR-05). Its CONTROL plane
        # -- registering a source, drafting and publishing a contract, building
        # and activating an index generation -- authorizes against the PLATFORM
        # scope, not a legal entity: a search contract describes a shape shared
        # by every tenant, and a generation is one physical index serving all of
        # them, so a tenant-scoped grant must not be able to change what every
        # other tenant can search.
        #
        # SEARCH_GENERATION_ACTIVATE is a separate action from
        # SEARCH_GENERATION_CREATE on purpose. Building a generation is routine
        # and touches nothing anyone is querying; ACTIVATING one changes what
        # every caller sees in a single atomic alias swap. They are in the same
        # bundle here because this seeds a DEVELOPMENT stack, exactly as
        # RETENTION_FULL pairs create and release -- in a real deployment they
        # are the pair you would want held by different people.
        #
        # SEARCH_EXPORT is in this bundle and is NOT implied by the ability to
        # search. INV-29: "search exports/downloads require separate export
        # authorization; search permission does not imply bulk-exfiltration
        # permission." A principal that can search but holds no SEARCH_EXPORT
        # gets a correct ESR-016 from /v1/search-exports.
        #
        # SEARCH_RESTRICTION_APPLY is the erasure/disposition path PRV and DRC
        # call to remove search visibility for a specific record.
        Code    = "SEARCH_FULL"
        Service = "search-indexer-svc"
        Actions = @(
            "SEARCH_SOURCE_REGISTER", "SEARCH_CONTRACT_CREATE", "SEARCH_CONTRACT_TRANSITION",
            "SEARCH_GENERATION_CREATE", "SEARCH_GENERATION_ACTIVATE",
            "SEARCH_RESTRICTION_APPLY", "SEARCH_EXPORT"
        )
    },
    @{
        # commercial-account-svc's COM-01 price book checks every write
        # against AUTHZ_PLATFORM_SCOPE_ID, not a legal entity -- same
        # posture as governance-decision-log-svc etc. above. Propose,
        # approve and publish are separate actions (COM-CTRL-004 maker-
        # checker: the handler itself refuses an approve/publish from the
        # same principal who proposed, regardless of what this bundle
        # grants -- RBAC only answers "is this principal allowed to call
        # this action at all", never "are these two principals distinct").
        Code    = "COMMERCIAL_PRICE_BOOK_FULL"
        Service = "commercial-account-svc"
        Actions = @(
            "COMMERCIAL_PRICE_BOOK_PROPOSE", "COMMERCIAL_PRICE_BOOK_APPROVE",
            "COMMERCIAL_PRICE_BOOK_PUBLISH", "COMMERCIAL_PRICE_BOOK_RETIRE",
            "COMMERCIAL_PRICE_BOOK_READ",
            # Currency registration is a prerequisite seller-authority action
            # for creating any price version at all (pricebook_handler.go's
            # PutCurrency route) -- same platform scope as the price-book
            # actions above.
            "COMMERCIAL_CURRENCY_MANAGE"
        )
    },
    @{
        # banking-connector-svc: create a bank connection and ingest its
        # statements (the BANKING_* constants in internal/handler/handler.go).
        # Needed by the tokenization live check, which creates a connection
        # through the real API.
        Code    = "BANKING_CONNECTOR_FULL"
        Service = "banking-connector-svc"
        Actions = @("BANKING_CONNECTION_CREATE", "BANKING_STATEMENT_INGEST")
    },
    @{
        # payee-banking-identity-svc (ORG-10): propose and approve payee
        # destinations. Maker-checker still holds: authorization-svc's
        # own-object SoD refuses the proposer approving their own destination.
        # PAYEE_MASTER_PRIVILEGED_READ (the FULL account identifier) is
        # deliberately NOT here -- see BANK_DETAIL_READER below.
        Code    = "PAYEE_MASTER_FULL"
        Service = "payee-banking-identity-svc"
        Actions = @("PAYEE_MASTER_ADMIN", "PAYEE_MASTER_APPROVE")
    },
    @{
        # key-management-svc's token vault. TOKEN_CREATE only: with
        # TOKENIZATION_ENFORCED on, every connection the demo principal creates
        # and every payee destination it proposes is tokenized under its own
        # principal, which therefore needs TOKEN_CREATE at its legal entity.
        # Creating a token discloses nothing.
        #
        # TOKEN_DETOKENIZE is deliberately NOT here. Everything in $BUNDLES
        # lands on CONSOLE_DEMO_OPERATOR, assigned to both demo principals on
        # the legal entity AND the tenant -- the broad grant Security Standard
        # SEC-T15 says detokenization must not be. It is granted only by the
        # two narrow roles in $TOKENIZATION_ROLES below.
        Code    = "KMS_TOKENIZE"
        Service = "key-management-svc"
        Actions = @("TOKEN_CREATE")
    },
    @{
        # payroll-run-svc: the run lifecycle the Payroll Console drives. Copied
        # from the action* constants in payroll-run-svc/internal/handler/handler.go.
        Code    = "PAYROLL_RUN_CONSOLE"
        Service = "payroll-run-svc"
        Actions = @("PAYROLL_RUN_VIEW", "PAYROLL_RUN_CREATE", "PAYROLL_RUN_CALCULATE", "PAYROLL_RUN_FINALIZE")
    },
    @{
        # The console's payroll reads (compensation, benefits, tax profile) and
        # payroll-exceptions-svc's triage. Resolve and waive stay maker-checker in
        # the service: the raiser cannot resolve their own exception.
        Code    = "PAYROLL_READ_CONSOLE"
        Service = "payroll-exceptions-svc"
        Actions = @("COMPENSATION_VIEW", "BENEFITS_VIEW", "TAX_PROFILE_VIEW",
                    "EXCEPTION_VIEW", "EXCEPTION_RAISE", "EXCEPTION_RESOLVE", "EXCEPTION_WAIVE")
    },
    @{
        # payroll-run-svc WFP-04/07: promote a run to a result and take its payment
        # instructions to Banking. The service still refuses the preparer, and the
        # principal who received the result, approving an instruction.
        # WFP_RULE_MANIFEST_REGISTER and WFP_SOURCE_TRUST_MANAGE are deliberately
        # NOT here: who may register payroll rules is an owner decision.
        Code    = "WFP_PAYMENT_CONSOLE"
        Service = "payroll-run-svc"
        Actions = @("WFP_VIEW", "WFP_RESULT_VIEW", "WFP_RESULT_SUBMIT", "WFP_RUN_REF_REGISTER",
                    "WFP_PAYMENT_VIEW", "WFP_PAYMENT_CREATE", "WFP_PAYMENT_VALIDATE", "WFP_PAYMENT_APPROVE",
                    "WFP_PAYMENT_APPROVE_HIGHVALUE", "WFP_PAYMENT_SUBMIT", "WFP_BANKING_VIEW", "WFP_CLOSE_GATE_VIEW")
    },
    @{
        # payroll-run-svc WFP reconciliation. Certify stays a second person in the service.
        Code    = "WFP_RECON_CONSOLE"
        Service = "payroll-run-svc"
        Actions = @("WFP_RECON_VIEW", "WFP_RECON_RUN", "WFP_RECON_ASSIGN", "WFP_RECON_CERTIFY", "WFP_RECON_WAIVE")
    },
    @{
        # payment-status-svc: read where a payroll payment stands after hand-off
        # (the console's Settlement column). Read only.
        Code    = "PAYMENT_STATUS_CONSOLE"
        Service = "payment-status-svc"
        Actions = @("PAYMENT_STATUS_READ")
    },
    @{
        # workforce-console-svc (HR & Workforce register, ZS-PP-HR-020-R). Working an
        # action: read, register, assign and move it through IN_PROGRESS, WAITING_REVIEW
        # and BLOCKED. The service refuses a verifier who is the actor that submitted
        # the action for review, whatever either principal holds.
        Code    = "WORKFORCE_CONSOLE_OPERATOR"
        Service = "workforce-console-svc"
        Actions = @("WORKFORCE_ACTION_VIEW", "WORKFORCE_ACTION_REGISTER", "WORKFORCE_ACTION_ASSIGN",
                    "WORKFORCE_ACTION_TRANSITION")
    },
    @{
        # Closing an action is a separate grant from working it: independent completion
        # and cancellation. WORKFORCE_ACTION_VIEW_PRIVILEGED (unredacted PRIVILEGED
        # records) is deliberately NOT here: who may read privileged HR content is an
        # owner decision, so those fields stay redacted until it is granted.
        Code    = "WORKFORCE_CONSOLE_VERIFIER"
        Service = "workforce-console-svc"
        Actions = @("WORKFORCE_ACTION_VERIFY", "WORKFORCE_ACTION_CANCEL")
    },
    @{
        # HR to Payroll handoff (J06, owner decision D01): asking for a handoff of a
        # completed action, seeing it, and retrying a rejected one. Answering it
        # (WORKFORCE_HANDOFF_ACKNOWLEDGE) is deliberately NOT here: it belongs to the
        # consumer's service identity, see $SERVICE_PRINCIPAL_ROLES below.
        Code    = "WORKFORCE_HANDOFF_OPERATOR"
        Service = "workforce-console-svc"
        Actions = @("WORKFORCE_HANDOFF_VIEW", "WORKFORCE_HANDOFF_CREATE")
    }
)

$ALL_ACTIONS = $BUNDLES | ForEach-Object { $_.Actions } | Sort-Object -Unique

# Actions whose services authorize against AUTHZ_PLATFORM_SCOPE_ID rather than
# a legal entity: governance-decision-log, configuration-feature-flag,
# secret-vault, the non-entity-scoped policy paths, and schema-registry (an
# event contract belongs to the platform, not to a legal entity).
#
# Defined here rather than beside the final verification because the "is there
# anything to do" probe below needs it too. That probe used to look only at the
# legal entity, which is the very failure this script's header warns about one
# level down: a platform-scoped action added later could already be granted on
# the legal entity by some earlier seeding, the probe would find nothing
# missing, and the run would skip the bundles entirely -- never granting the
# platform scope. It then reported success and had granted nothing.
$PLATFORM_SCOPED_ACTION_CODES = @(
    "GOVERNANCE_FULL", "CONFIG_FULL", "VAULT_FULL", "POLICY_FULL", "CONTROL_TESTS_FULL", "WORKFLOW_FULL",
    "SCHEMA_FULL", "JURISDICTION_FULL", "JURISDICTION_PACK_REGISTRY_FULL", "JURISDICTION_RESOLVER_CALLER",
    # retention-registry-svc falls back to the platform scope when a hold or
    # policy names no tenant -- the console offers that as a "platform-wide"
    # checkbox, so the grant has to exist on that scope too.
    "RETENTION_FULL",
    # audit-event-store-svc authorizes every route against the platform scope
    # because its hash chain is shared by all tenants.
    "AUDIT_FULL",
    # search-indexer-svc's whole control plane authorizes against the platform
    # scope. A grant made only on the legal entity would be invisible to every
    # one of its checks -- silently, and fail-closed, so it would read as
    # "no_grant" rather than as a scope mismatch.
    "SEARCH_FULL",
    # authorization-svc admin API manages the platform's authorization engine
    "IAM_ADMIN_FULL",
    # commercial-account-svc's COM-01 price book (propose/approve/publish/
    # retire/read) checks every write against platformScopeID -- see
    # handler.go's platformScopeID constant and pricebook_handler.go's
    # h.authz.CheckAllowed(ctx, principal, platformScopeID, action) call.
    "COMMERCIAL_PRICE_BOOK_FULL")
$PLATFORM_SCOPED_ACTIONS = $BUNDLES |
    Where-Object { $PLATFORM_SCOPED_ACTION_CODES -contains $_.Code } |
    ForEach-Object { $_.Actions }

if ($PSCmdlet.ParameterSetName -eq "Gateway") {
    $AUTHZ = "$($GatewayUrl.TrimEnd('/'))/authorization-svc"
} else {
    $AUTHZ = $AuthzUrl.TrimEnd('/')
}

# section 4 canonical envelope (ZS-ARCH-SVC-001 section 4). Every request to the service has
# carried these headers since envelope enforcement made admin writes fail
# closed with 401 `envelope_incomplete`; this script predates that and was
# seeding a volume that its own writes could never populate. The header set
# here mirrors what the console and access-control-svc actually send.
#
# Non-writes (/v1/authorize probes) omit Idempotency-Key: the service classifies
# that path as non-material, so it requires no idempotency key and the probe stays
# representative of a real read-path call.
function Get-Envelope {
    param(
        [Parameter(Mandatory)] [string] $Actor,
        [Parameter(Mandatory)] [string] $Email,
        [Parameter(Mandatory)] [string] $Password
    )
    # Check cache first.
    if ($EnvelopeCache.ContainsKey($Actor)) {
        $cached = $EnvelopeCache[$Actor]
        if ((Get-Date) -lt $cached.expires) {
            return $cached.token
        }
    }

    # Authenticate with identity-context-svc.
    # The console's confidential client (IDP_CLIENT_AUTH=required since 3 Nov
    # 2026); without it every sign-in was refused and the run fell back to bare
    # headers, which authorization-svc's identity gate now answers 401.
    $authBody = @{
        tenant_id     = "11111111-1111-1111-1111-111111111111"
        email         = $Email
        password      = $Password
        client_id     = "zoiko-console"
        client_secret = "local-dev-console-client-secret"
    } | ConvertTo-Json -Compress

    try {
        $authResp = Invoke-WebRequest -Uri "$IDENTITY_URL/v1/authenticate" -Method POST `
            -ContentType "application/json" -Body $authBody -UseBasicParsing -TimeoutSec 10
        $authResult = $authResp.Content | ConvertFrom-Json
        $accessToken = $authResult.access_token
    } catch {
        Write-Warning "Failed to authenticate $Email with identity-context-svc: $_"
        Write-Warning "Falling back to headers-only mode (works under warn)"
        # Remember the failure for the cache's lifetime: retrying on every call
        # made ~600 sign-ins a run and tripped identity-context-svc's per-IP
        # limit (AUTH_RATE_IP_PER_MINUTE, 429) for every later caller.
        $EnvelopeCache[$Actor] = @{ token = $null; expires = (Get-Date).AddSeconds($EnvelopeCacheTTL) }
        return $null
    }

    # Resolve context for the demo legal entity.
    # /v1/context/resolve takes the bearer token in the body and answers the
    # signed envelope as envelope_jwt (25 Nov 2026: this sent entity_id and read
    # identity_token, which the service never answered).
    $resolveBody = @{
        bearer_token    = $accessToken
        legal_entity_id = "22222222-2222-2222-2222-222222222222"
    } | ConvertTo-Json -Compress

    try {
        $resolveResp = Invoke-WebRequest -Uri "$IDENTITY_URL/v1/context/resolve" -Method POST `
            -ContentType "application/json" -Body $resolveBody `
            -Headers @{
                "X-Tenant-Id"       = "11111111-1111-1111-1111-111111111111"
                "X-Legal-Entity-Id" = "22222222-2222-2222-2222-222222222222"
                "X-Request-Id"      = [guid]::NewGuid().ToString()
                "X-Correlation-ID"  = [guid]::NewGuid().ToString()
                "Idempotency-Key"   = [guid]::NewGuid().ToString()
                "X-Source-Channel"  = "api"
            } `
            -UseBasicParsing -TimeoutSec 10
        $resolveResult = $resolveResp.Content | ConvertFrom-Json
        $identityToken = $resolveResult.envelope_jwt
    } catch {
        Write-Warning "Failed to resolve context for ${Email}: $_"
        Write-Warning "Falling back to headers-only mode (works under warn)"
        $EnvelopeCache[$Actor] = @{ token = $null; expires = (Get-Date).AddSeconds($EnvelopeCacheTTL) }
        return $null
    }

    # Cache the envelope.
    $EnvelopeCache[$Actor] = @{
        token   = $identityToken
        expires = (Get-Date).AddSeconds($EnvelopeCacheTTL)
    }

    return $identityToken
}

function New-AuthzEnvelope {
    param(
        [Parameter(Mandatory)] [string] $Path,
        [string] $Actor = $PRINCIPAL_ID
    )

    # Map actor to their credentials for envelope retrieval.
    $envelope = $null
    switch ($Actor) {
        $PRINCIPAL_ID    { $envelope = Get-Envelope -Actor $Actor -Email "admin@zoikosuite.com"    -Password "Zoiko@Governance1" }
        $APPROVER_ID     { $envelope = Get-Envelope -Actor $Actor -Email "legal.counsel@zoikosuite.com" -Password "Zoiko@Legal2026!" }
        $SEED_ADMIN_ID   { $envelope = Get-Envelope -Actor $Actor -Email "seed.admin@zoiko.local"   -Password "Seed@Admin2026!" }
        default          { $envelope = $null }
    }

    $headers = @{
        "X-Tenant-Id"       = $TENANT_ID
        "X-Principal-Id"    = $Actor
        "X-Legal-Entity-Id" = $LEGAL_ENTITY
        "X-Correlation-ID"  = [guid]::NewGuid().ToString()
        "X-Request-Id"      = [guid]::NewGuid().ToString()
        "X-Source-System"   = "console-seed"
        "X-Source-Channel"  = "api"
    }

    if ($envelope) {
        $headers["Authorization"] = "Bearer $envelope"
    }

    if ($Path -ne "/v1/authorize") {
        $headers["Idempotency-Key"] = [guid]::NewGuid().ToString()
        $headers["X-Occurred-At"]   = [DateTime]::UtcNow.ToString("o")
        $headers["X-Operation"]     = "admin_seed"
    }
    return $headers
}

# authorization-svc stores the same grant twice when asked twice: nothing makes a
# role assignment unique, and the "409|23505|duplicate" catches below never fire.
# Every re-run of this script used to add another copy of each demo grant. On
# 18 Nov 2026 the demo admin held CONSOLE_DEMO_OPERATOR 34 times, and the
# identity envelope listing them all pushed the console's session cookie past
# the browser's 4096-byte limit, so the admin could no longer sign in. So a
# grant is made only when the principal does not already hold the role, live
# and approved, on that scope.
function Test-Assigned {
    param(
        [Parameter(Mandatory)] [string] $PrincipalId,
        [Parameter(Mandatory)] [string] $RoleId,
        [Parameter(Mandatory)] [string] $Scope
    )
    $path = "/v1/admin/role-assignments"
    $headers = New-AuthzEnvelope -Path $path -Actor $SEED_ADMIN_ID
    $headers.Remove("Idempotency-Key")
    try {
        $response = Invoke-WebRequest -Uri "$AUTHZ$path`?principal_id=$PrincipalId&role_id=$RoleId" -Method GET `
            -Headers $headers -UseBasicParsing -TimeoutSec 10
    } catch {
        # Unreadable (the IAM bootstrap has not run yet): make the grant, as before.
        return $false
    }
    # Windows PowerShell 5.1 emits a JSON array as ONE object down the pipeline,
    # so assign it first; foreach then walks the elements.
    $rows = ConvertFrom-Json $response.Content
    foreach ($a in $rows) {
        $approved = (-not $a.approval_status) -or ($a.approval_status -eq "APPROVED")
        $live = (-not $a.effective_to) -or ([datetime] $a.effective_to -gt (Get-Date))
        if ($a.role_id -eq $RoleId -and $a.legal_entity_id -eq $Scope -and $approved -and $live -and -not $a.suspended_at) {
            return $true
        }
    }
    return $false
}

function Invoke-Authz {
    param(
        [Parameter(Mandatory)] [string] $Path,
        [Parameter(Mandatory)] $Body,
        # Who makes the call. Role assignments to the demo principal are made by
        # the approver: authorization-svc refuses a principal assigning a role to
        # themselves (self_grant_not_allowed, section 10.1 "no self-grant of protected
        # privilege").
        [string] $Actor = $PRINCIPAL_ID
    )
    if ($Path -eq "/v1/admin/role-assignments" -and
        (Test-Assigned -PrincipalId $Body.principal_id -RoleId $Body.role_id -Scope $Body.legal_entity_id)) {
        return @{ status = 200; body = @{ principal_role_assignment_id = "(already held, not granted again)" } }
    }
    $json = $Body | ConvertTo-Json -Compress -Depth 5
    $headers = New-AuthzEnvelope -Path $Path -Actor $Actor
    # The legal entity mirrors the body's own scope when the call carries one
    # (Get-Decision probes different scopes per call), falling back to the demo
    # legal entity for admin calls that scope themselves some other way.
    if ($Body.legal_entity_id) { $headers["X-Legal-Entity-Id"] = $Body.legal_entity_id }
    try {
        $response = Invoke-WebRequest -Uri "$AUTHZ$Path" -Method POST -Body $json `
            -ContentType "application/json" -Headers $headers `
            -UseBasicParsing -TimeoutSec 10
        return @{ status = [int] $response.StatusCode; body = $response.Content | ConvertFrom-Json }
    } catch {
        $status = if ($_.Exception.Response) { [int] $_.Exception.Response.StatusCode.value__ } else { 0 }
        # ErrorDetails carries the service's JSON body; Exception.Message is all
        # there is when the failure was at the transport layer. Not using `??`
        # here on purpose -- this has to run under Windows PowerShell 5.1.
        $detail = if ($_.ErrorDetails -and $_.ErrorDetails.Message) { $_.ErrorDetails.Message } else { $_.Exception.Message }
        throw "POST $Path failed ($status): $detail"
    }
}

# GET twin of Invoke-Authz, for the admin list endpoints.
function Invoke-AuthzGet {
    param(
        [Parameter(Mandatory)] [string] $Path,
        [string] $Actor = $PRINCIPAL_ID
    )
    $headers = New-AuthzEnvelope -Path $Path -Actor $Actor
    try {
        $response = Invoke-WebRequest -Uri "$AUTHZ$Path" -Method GET -Headers $headers -UseBasicParsing -TimeoutSec 10
        return @{ status = [int] $response.StatusCode; body = $response.Content | ConvertFrom-Json }
    } catch {
        $status = if ($_.Exception.Response) { [int] $_.Exception.Response.StatusCode.value__ } else { 0 }
        $detail = if ($_.ErrorDetails -and $_.ErrorDetails.Message) { $_.ErrorDetails.Message } else { $_.Exception.Message }
        throw "GET $Path failed ($status): $detail"
    }
}

# A role carrying an iam.* action is privileged (IAM_ADMIN_FULL is on CONSOLE_DEMO_OPERATOR), and so is any
# assignment on the platform scope: authorization-svc then records the assignment PENDING_APPROVAL (GOV-12) unless the
# caller holds iam.assignment.approve_privileged AT THE ASSIGNMENT'S SCOPE. Nothing approved those rows, so on a fresh
# volume the demo role's legal-entity assignments stayed pending and the console held 0 of its legal-entity actions.
#
# This approves every pending assignment of the given principals with an independent checker: the first of the seed
# admin, the approver and the demo principal that is neither the maker (assigned_by) nor the target. Idempotent: an
# approved row is skipped, and a re-run on an old volume clears the rows earlier runs left pending.
function Approve-PendingAssignments {
    param([string[]] $Principals)
    foreach ($target in $Principals) {
        $list = Invoke-AuthzGet -Actor $SEED_ADMIN_ID -Path "/v1/admin/role-assignments?principal_id=$target"
        # Test for an array first: on an array, $list.body.items is member enumeration -- an array of $nulls, which is
        # truthy -- so the old "if ($body.items)" form silently turned every row into $null.
        $rows = if ($list.body -is [array]) { $list.body } elseif ($null -ne $list.body.items) { $list.body.items } else { @() }
        foreach ($a in @($rows)) {
            if ($a.approval_status -ne "PENDING_APPROVAL") { continue }
            $checker = @($SEED_ADMIN_ID, $APPROVER_ID, $PRINCIPAL_ID) |
                Where-Object { $_ -ne $a.assigned_by -and $_ -ne $a.principal_id } | Select-Object -First 1
            Write-Host "approve pending assignment $($a.principal_role_assignment_id) ($($a.role_id) to $target on $($a.legal_entity_id)) as $checker" -NoNewline
            $decided = Invoke-Authz -Actor $checker -Path "/v1/admin/role-assignments/$($a.principal_role_assignment_id)/approve" -Body @{
                # A privileged command needs reason_code or purpose (ZS-IAM-001 s16), and the version it decides.
                reason_code      = "DEMO_SEED_BOOTSTRAP"
                purpose          = "independent approval of a development grant made by the demo seed"
                expected_version = $a.version
            }
            Write-Host "  -> $($decided.status) $($decided.body.approval_status)"
        }
    }
}

function Get-Decision {
    param(
        [Parameter(Mandatory)] [string] $Action,
        [Parameter(Mandatory)] [string] $Scope,
        [string] $Principal = $PRINCIPAL_ID
    )
    try {
        $result = Invoke-Authz -Path "/v1/authorize" -Body @{
            principal_id    = $Principal
            legal_entity_id = $Scope
            action_type     = $Action
        }
    } catch {
        # The tenant-scope probes ask /v1/authorize about the TENANT id as if it
        # were a legal entity. Once tenant-entity-registry-svc is up, the service
        # refuses that (tenant_scope_mismatch) because the registry knows no such
        # entity; with the registry down it answers entity_registry_unavailable.
        # Either way the probe cannot tell us the grant is there, so read it as
        # "not granted": the bootstrap it guards is idempotent, and the admin
        # gates themselves check tenant scope against the store, not the registry.
        if ("$_" -match "tenant_scope_mismatch|entity_registry_unavailable") {
            return @{ decision_outcome = "UNVERIFIED" }
        }
        throw
    }
    return $result.body
}

Write-Host "Seeding demo RBAC via $AUTHZ" -ForegroundColor Cyan

# Fail early and clearly if the stack isn't up, rather than mid-chain.
try {
    Invoke-WebRequest -Uri "$AUTHZ/healthz" -UseBasicParsing -TimeoutSec 5 | Out-Null
} catch {
    throw "authorization-svc is not reachable at $AUTHZ.`n" +
          "  Gateway-less:  docker compose -f deployments/docker-compose.yml up -d authorization-svc`n" +
          "  Via gateway:   `$env:GATEWAY_PORT = '8000'; docker compose -f deployments/docker-compose.yml up -d gateway"
}

# Probe EVERY action on EVERY scope it is actually checked on, not just one
# action and not just one scope. A partial grant is the normal state of an
# existing volume once this script gains a service, and it is precisely the case
# the old single-action early return got wrong.
#
# The scope half matters as much as the action half: SCHEMA_PUBLISH was already
# granted on the legal entity by a hand-made bundle left in one developer's
# database, so a legal-entity-only probe found nothing missing, skipped the
# bundles, and never granted the platform scope that schema-registry-svc
# actually authorizes against for an entity-less registration.
# -- D-DL-2 (25 Nov 2026): people never record governance decisions --------
#
# GOVERNANCE_FULL no longer carries GOVERNANCE_DECISION_RECORD. The probe below
# only looks for MISSING actions, so on a volume seeded before 25 Nov it finds
# nothing to do and the bundle would keep RECORD. When the demo principal still
# holds it, the bundle is posted again here: a bundle post replaces the
# bundle's actions, which takes RECORD back from every person holding the role.
# Service identities keep it through their own roles (authorization-svc
# 000043, 000046).
$recordProbe = Get-Decision -Action "GOVERNANCE_DECISION_RECORD" -Scope $PLATFORM_SCOPE
if ($recordProbe.decision_outcome -eq "GRANTED") {
    $governanceFull = $BUNDLES | Where-Object { $_.Code -eq "GOVERNANCE_FULL" }
    Write-Host "D-DL-2  bundle GOVERNANCE_FULL without GOVERNANCE_DECISION_RECORD" -NoNewline
    $result = Invoke-Authz -Actor $SEED_ADMIN_ID -Path "/v1/admin/roles/$ROLE_ID/permission-bundles" -Body @{
        bundle_code       = $governanceFull.Code
        permitted_actions = $governanceFull.Actions
    }
    Write-Host "  -> $($result.status) [$($result.body.permitted_actions -join ', ')]"
    # The grant cache holds the old answer until AUTHZ_CACHE_TTL_SECONDS (5).
    Start-Sleep -Seconds 6
    if ((Get-Decision -Action "GOVERNANCE_DECISION_RECORD" -Scope $PLATFORM_SCOPE).decision_outcome -eq "GRANTED") {
        throw "D-DL-2: $PRINCIPAL_ID still holds GOVERNANCE_DECISION_RECORD after GOVERNANCE_FULL was replaced (another role grants it?)"
    }
}

$missing = @()
foreach ($action in $ALL_ACTIONS) {
    if ((Get-Decision -Action $action -Scope $LEGAL_ENTITY).decision_outcome -ne "GRANTED") {
        $missing += $action
    }
}
foreach ($action in $PLATFORM_SCOPED_ACTIONS) {
    if ((Get-Decision -Action $action -Scope $PLATFORM_SCOPE).decision_outcome -ne "GRANTED") {
        $missing += "$action (platform scope)"
    }
}

if ($missing.Count -eq 0) {
    Write-Host "Already granted -- $PRINCIPAL_ID holds all $($ALL_ACTIONS.Count) actions on $LEGAL_ENTITY and the platform scope." -ForegroundColor Green
} else {
    Write-Host "$($missing.Count) of $($ALL_ACTIONS.Count) actions missing: $($missing -join ', ')" -ForegroundColor Yellow

    # -- Bootstrap: the admin API is gated by the grants this script creates --
    #
    # Since 30 Sep every /v1/admin/* route requires an iam.* action (iam.role.
    # manage, iam.permission_bundle.manage, ...) held through a TENANT-scope
    # assignment. On a database where nobody holds them yet -- any fresh or
    # rebuilt volume -- the first call below is refused 403 and nothing can ever
    # be granted through the API: the grant that opens the gate can only be
    # made through the gate. This writes the minimum directly into
    # authorization_svc (role, the IAM_ADMIN_FULL bundle, the tenant-scope
    # assignment), idempotently, and the API does the rest. DEVELOPMENT ONLY:
    # a real deployment's first IAM administrator is a governed act, not this.
    # The approver is bootstrapped as well: it makes the demo principal's own
    # role assignments below, which the demo principal may not make itself.
    if ((Get-Decision -Action "iam.role.manage" -Scope $TENANT_ID).decision_outcome -ne "GRANTED" -or
        (Get-Decision -Action "iam.assignment.grant" -Scope $TENANT_ID -Principal $APPROVER_ID).decision_outcome -ne "GRANTED" -or
        (Get-Decision -Action "iam.permission_bundle.manage" -Scope $TENANT_ID -Principal $SEED_ADMIN_ID).decision_outcome -ne "GRANTED" -or
        (Get-Decision -Action "iam.assignment.grant" -Scope $PLATFORM_SCOPE -Principal $SEED_ADMIN_ID).decision_outcome -ne "GRANTED" -or
        (Get-Decision -Action "iam.assignment.approve_privileged" -Scope $LEGAL_ENTITY -Principal $SEED_ADMIN_ID).decision_outcome -ne "GRANTED") {
        Write-Host "0  bootstrap the IAM admin grant directly (the admin API refuses everyone until one exists)" -NoNewline
        $iamActions = ($BUNDLES | Where-Object { $_.Code -eq "IAM_ADMIN_FULL" }).Actions | ConvertTo-Json -Compress
        $sql = @"
INSERT INTO roles (role_id, tenant_id, role_code, role_name, role_scope_type, active_flag, created_by_principal_id)
VALUES ('$ROLE_ID', '$TENANT_ID', '$ROLE_CODE', 'Console Demo Operator', 'LEGAL_ENTITY', true, 'seed-bootstrap')
ON CONFLICT DO NOTHING;
INSERT INTO permission_bundles (role_id, bundle_code, permitted_actions, active_flag)
VALUES ('$ROLE_ID', 'IAM_ADMIN_FULL', '$iamActions'::jsonb, true)
ON CONFLICT (role_id, bundle_code) DO UPDATE SET permitted_actions = EXCLUDED.permitted_actions, active_flag = true;
INSERT INTO principal_role_assignments (principal_id, role_id, legal_entity_id, effective_from, assigned_by)
SELECT '$PRINCIPAL_ID', '$ROLE_ID', '$TENANT_ID', now() - interval '1 minute', 'seed-bootstrap'
WHERE NOT EXISTS (SELECT 1 FROM principal_role_assignments
                  WHERE principal_id = '$PRINCIPAL_ID' AND role_id = '$ROLE_ID' AND legal_entity_id = '$TENANT_ID');
INSERT INTO principal_role_assignments (principal_id, role_id, legal_entity_id, effective_from, assigned_by)
SELECT '$APPROVER_ID', '$ROLE_ID', '$TENANT_ID', now() - interval '1 minute', 'seed-bootstrap'
WHERE NOT EXISTS (SELECT 1 FROM principal_role_assignments
                  WHERE principal_id = '$APPROVER_ID' AND role_id = '$ROLE_ID' AND legal_entity_id = '$TENANT_ID');
INSERT INTO roles (role_id, tenant_id, role_code, role_name, role_scope_type, active_flag, created_by_principal_id)
VALUES ('$SEED_ADMIN_ROLE_ID', '$TENANT_ID', 'SEED_IAM_ADMIN', 'Seed IAM Administrator', 'LEGAL_ENTITY', true, 'seed-bootstrap')
ON CONFLICT DO NOTHING;
INSERT INTO permission_bundles (role_id, bundle_code, permitted_actions, active_flag)
VALUES ('$SEED_ADMIN_ROLE_ID', 'IAM_ADMIN_FULL', '$iamActions'::jsonb, true)
ON CONFLICT (role_id, bundle_code) DO UPDATE SET permitted_actions = EXCLUDED.permitted_actions, active_flag = true;
INSERT INTO principal_role_assignments (principal_id, role_id, legal_entity_id, effective_from, assigned_by)
SELECT '$SEED_ADMIN_ID', '$SEED_ADMIN_ROLE_ID', '$TENANT_ID', now() - interval '1 minute', 'seed-bootstrap'
WHERE NOT EXISTS (SELECT 1 FROM principal_role_assignments
                  WHERE principal_id = '$SEED_ADMIN_ID' AND role_id = '$SEED_ADMIN_ROLE_ID' AND legal_entity_id = '$TENANT_ID');
-- The legal entity too: a privileged assignment there is decided by a holder of
-- iam.assignment.approve_privileged AT the legal entity (see Approve-PendingAssignments).
INSERT INTO principal_role_assignments (principal_id, role_id, legal_entity_id, effective_from, assigned_by)
SELECT '$SEED_ADMIN_ID', '$SEED_ADMIN_ROLE_ID', '$LEGAL_ENTITY', now() - interval '1 minute', 'seed-bootstrap'
WHERE NOT EXISTS (SELECT 1 FROM principal_role_assignments
                  WHERE principal_id = '$SEED_ADMIN_ID' AND role_id = '$SEED_ADMIN_ROLE_ID' AND legal_entity_id = '$LEGAL_ENTITY');
-- Platform scope too: an assignment on the platform-scope entity can only be
-- made by a holder of iam.assignment.grant AT platform scope.
INSERT INTO principal_role_assignments (principal_id, role_id, legal_entity_id, effective_from, assigned_by)
SELECT '$SEED_ADMIN_ID', '$SEED_ADMIN_ROLE_ID', '$PLATFORM_SCOPE', now() - interval '1 minute', 'seed-bootstrap'
WHERE NOT EXISTS (SELECT 1 FROM principal_role_assignments
                  WHERE principal_id = '$SEED_ADMIN_ID' AND role_id = '$SEED_ADMIN_ROLE_ID' AND legal_entity_id = '$PLATFORM_SCOPE');
"@
        $sql | docker exec -i $PgContainer psql -U postgres -d authorization_svc -v ON_ERROR_STOP=1 -q | Out-Null
        if ($LASTEXITCODE -ne 0) { throw "IAM bootstrap into authorization_svc failed (container $PgContainer)" }
        # A write made behind the service's back is not seen by its grant cache
        # until the entry expires (AUTHZ_CACHE_TTL_SECONDS, default 5), and the
        # probe above has just cached "nothing granted".
        Start-Sleep -Seconds 6
        Write-Host "  -> done" -ForegroundColor Green
    }

    # Re-creating an existing role is NOT idempotent, despite what this script
    # used to claim: authorization-svc answers 503 `store_unavailable` (its own
    # instance of the platform-wide habit of reporting a constraint violation as
    # an outage). So a failure here is tolerated and the run continues to the
    # bundles -- the end-of-script verification is the real gate, and it fails
    # loudly if the role genuinely is not there.
    Write-Host "1  role $ROLE_CODE" -NoNewline
    try {
        $role = Invoke-Authz -Path "/v1/admin/roles" -Body @{
            role_id                 = $ROLE_ID
            tenant_id               = $TENANT_ID
            role_code               = $ROLE_CODE
            role_name               = "Console Demo Operator"
            role_scope_type         = "LEGAL_ENTITY"
            created_by_principal_id = $PRINCIPAL_ID
        }
        if ($role.status -eq 200) { $roleNote = "(already existed)" } else { $roleNote = "(created)" }
        Write-Host "  -> $($role.status) $roleNote"
    } catch {
        Write-Host "  -> already exists, or could not be created; continuing to the bundles" -ForegroundColor DarkGray
    }

    $step = 2
    foreach ($bundle in $BUNDLES) {
        Write-Host "$step  bundle $($bundle.Code) for $($bundle.Service)" -NoNewline
        $result = Invoke-Authz -Actor $SEED_ADMIN_ID -Path "/v1/admin/roles/$ROLE_ID/permission-bundles" -Body @{
            bundle_code       = $bundle.Code
            permitted_actions = $bundle.Actions
        }
        Write-Host "  -> $($result.status) [$($result.body.permitted_actions -join ', ')]"
        $step++
    }

    # Two scopes. The legal entity is what most services check; the tenant is
    # what evidence-requirements-svc falls back to when legal_entity_id is
    # omitted, and without it the console's tenant-wide option answers 403.
    foreach ($scope in @(@{ Id = $LEGAL_ENTITY; Label = "legal entity" }, @{ Id = $TENANT_ID; Label = "tenant" })) {
        Write-Host "$step  assign role to $PRINCIPAL_ID on the $($scope.Label)" -NoNewline
        try {
            $assignment = Invoke-Authz -Actor $APPROVER_ID -Path "/v1/admin/role-assignments" -Body @{
                principal_id    = $PRINCIPAL_ID
                role_id         = $ROLE_ID
                legal_entity_id = $scope.Id
                effective_from  = "2020-01-01T00:00:00Z"
                assigned_by     = $APPROVER_ID
            }
            Write-Host "  -> $($assignment.status) $($assignment.body.principal_role_assignment_id)"
        } catch {
            # The assignment insert has no upsert, so re-running against a volume
            # that already holds one row fails on the primary key. That is a
            # no-op, not a failure -- the grant it would have created exists.
            if ("$_" -match "409|23505|duplicate|already") {
                Write-Host "  -> already assigned" -ForegroundColor DarkGray
            } else {
                throw
            }
        }
        $step++
    }

    # Third scope: the platform scope. governance-decision-log-svc,
    # configuration-feature-flag-svc, secret-vault-integration-svc and the
    # non-entity-scoped paths of policy-svc all authorize against
    # AUTHZ_PLATFORM_SCOPE_ID (00000000-0000-0000-0000-00000000f001 in
    # deployments/docker-compose.yml) -- decisions, config values, flags and
    # secret policies are platform records, not entity-scoped ones. Without an
    # assignment on that scope the console's Governance Log, Settings and
    # Secret Vault writes answer 403 even though every legal-entity grant above
    # is in place.
    Write-Host "$step  assign role to $PRINCIPAL_ID on the platform scope" -NoNewline
    try {
        # The seed admin, not the approver: an assignment on the platform scope
        # needs iam.assignment.grant held AT platform scope.
        $assignment = Invoke-Authz -Actor $SEED_ADMIN_ID -Path "/v1/admin/role-assignments" -Body @{
            principal_id    = $PRINCIPAL_ID
            role_id         = $ROLE_ID
            legal_entity_id = $PLATFORM_SCOPE
            effective_from  = "2020-01-01T00:00:00Z"
            assigned_by     = $APPROVER_ID
        }
        Write-Host "  -> $($assignment.status) $($assignment.body.principal_role_assignment_id)"
    } catch {
        if ("$_" -match "409|23505|duplicate|already") {
            Write-Host "  -> already assigned" -ForegroundColor DarkGray
        } else {
            throw
        }
    }
    $step++
}

# SoD approver assignment runs even on the already-granted path so the smoke
# tests can exercise reject-the-creator paths (accounts-payable-svc refuses a
# creator approving their own invoice). The role and its bundles exist either
# way by this point.
Write-Host "assign role to $APPROVER_ID on the legal entity (SoD approver)" -NoNewline
try {
    $assignment = Invoke-Authz -Path "/v1/admin/role-assignments" -Body @{
        principal_id    = $APPROVER_ID
        role_id         = $ROLE_ID
        legal_entity_id = $LEGAL_ENTITY
        effective_from  = "2020-01-01T00:00:00Z"
        assigned_by     = $PRINCIPAL_ID
    }
    Write-Host "  -> $($assignment.status) $($assignment.body.principal_role_assignment_id)"
} catch {
    if ("$_" -match "409|23505|duplicate|already") {
        Write-Host "  -> already assigned" -ForegroundColor DarkGray
    } else {
        throw
    }
}

# -- the platform's service identities (AC-2) -----------------------------------------
#
# Verified, not granted: authorization-svc migration 000043 provisions, in every
# tenant from its first role on, GOVERNANCE_DECISION_RECORD for policy-svc's and
# workflow-svc's ledger relays and iam.assignment.revoke / .read for
# access-control-svc's review executor. A missing grant means the migration has
# not run.
foreach ($check in @(
        @{ Principal = $POLICY_SERVICE_ID;   Action = "GOVERNANCE_DECISION_RECORD" },
        @{ Principal = $WORKFLOW_SERVICE_ID; Action = "GOVERNANCE_DECISION_RECORD" })) {
    foreach ($scope in @($PLATFORM_SCOPE, $LEGAL_ENTITY)) {
        if ((Get-Decision -Action $check.Action -Scope $scope -Principal $check.Principal).decision_outcome -ne "GRANTED") {
            throw "$($check.Principal) does not hold $($check.Action) on $scope : run deployments/migrate.py up --db authorization_svc (migration 000043_platform_service_identity_grants)"
        }
    }
}
# svc-access-control's actions are checked by authorization-svc's own admin
# gate on the TENANT as the scope, which /v1/authorize refuses to evaluate
# (tenant_scope_mismatch: a tenant is not one of its legal entities), so the
# grant is read from the store: an active, approved assignment in this tenant
# whose bundle carries both actions.
$acsSql = @"
SELECT count(*) FROM principal_role_assignments a
JOIN roles r ON r.role_id = a.role_id AND r.active_flag
JOIN permission_bundles pb ON pb.role_id = r.role_id AND pb.active_flag
WHERE a.principal_id = '$ACS_SERVICE_ID' AND r.tenant_id = '$TENANT_ID'
  AND a.approval_status = 'APPROVED' AND a.suspended_at IS NULL
  AND (a.legal_entity_id IS NULL OR a.legal_entity_id = '$TENANT_ID')
  AND a.effective_from <= now() AND (a.effective_to IS NULL OR a.effective_to > now())
  AND pb.permitted_actions ? 'iam.assignment.revoke' AND pb.permitted_actions ? 'iam.assignment.read';
"@
$acsHeld = ($acsSql | docker exec -i $PgContainer psql -U postgres -d authorization_svc -tA -q)
if ($LASTEXITCODE -ne 0 -or [int]("$acsHeld".Trim()) -lt 1) {
    throw "$ACS_SERVICE_ID does not hold iam.assignment.revoke + iam.assignment.read in $TENANT_ID : run deployments/migrate.py up --db authorization_svc (migration 000043_platform_service_identity_grants)"
}
Write-Host "service identities hold their grants (authorization-svc 000043)" -ForegroundColor DarkGray

# -- the decision log's service readers (D2-2.F07) -----------------------------------
#
# Verified, not granted: authorization-svc migration 000042 provisions
# GOVERNANCE_DECISION_READ for both principals in every tenant, from the
# tenant's first role on (AC-2). A missing grant means the migration has not run.
foreach ($reader in @($CONTRACT_LIFECYCLE_SERVICE_ID, $DECISION_SUPPORT_SERVICE_ID)) {
    foreach ($scope in @($PLATFORM_SCOPE, $LEGAL_ENTITY)) {
        if ((Get-Decision -Action "GOVERNANCE_DECISION_READ" -Scope $scope -Principal $reader).decision_outcome -ne "GRANTED") {
            throw "$reader does not hold GOVERNANCE_DECISION_READ on $scope : run deployments/migrate.py up --db authorization_svc (migration 000042_decision_log_service_readers)"
        }
    }
}
Write-Host "decision-log readers hold GOVERNANCE_DECISION_READ (authorization-svc 000042)" -ForegroundColor DarkGray

# -- REF-04 / REF-05 maker-checker roles -------------------------------------------
#
# Which action belongs to which service (copied from the `Action*` constants in
# each service's internal/handler/handler.go -- re-grep them before editing):
#
#   currency-registry-svc    CURRENCY_IMPORT, CURRENCY_ACTIVATE, CURRENCY_RESTRICT,
#                            CURRENCY_RETIRE, CURRENCY_TENANT_ENABLE, CURRENCY_TENANT_DISABLE
#   fiscal-calendar-svc      FISCAL_CALENDAR_PROPOSE, FISCAL_CALENDAR_APPROVE,
#                            FISCAL_CALENDAR_ACTIVATE
#                            (transition-plan creation uses PROPOSE and plan
#                            approve/reject uses APPROVE -- there is no separate plan action)
#   accounting-period-svc    PERIOD_STATE_COMMAND, PERIOD_MATERIALIZE
#
# These are deliberately NOT appended to $BUNDLES. $BUNDLES all land on
# CONSOLE_DEMO_OPERATOR, which is assigned to BOTH the demo principal and the
# SoD approver, so adding them there would hand each of them both sides of
# every pair below. Instead there are two roles, one per side:
#
#   REF05_PERIOD_MAKER    -> $PRINCIPAL_ID  proposes, imports, materialises
#   REF05_PERIOD_CHECKER  -> $APPROVER_ID   approves, activates, restricts, retires
#
# SoD pairs the services enforce on a DIFFERENT PRINCIPAL (so they are only
# testable if no one principal holds both actions):
#   FISCAL_CALENDAR_PROPOSE  vs FISCAL_CALENDAR_APPROVE   (proposer may not approve)
#   CURRENCY_IMPORT          vs CURRENCY_ACTIVATE         (importer may not activate)
# PERIOD_STATE_COMMAND is ONE action covering soft close and hard close, and
# accounting-period-svc refuses a hard close by whoever requested the soft
# close. The action cannot be split, so both roles carry it and the service's own
# actor check is the control; the demo principals are still distinct.
#
# Currency actions authorize against the PLATFORM scope when a request names no
# legal entity (currency-registry-svc falls back to it), so both roles are also
# assigned there.
$REF05_ROLES = @(
    @{
        RoleId     = "88888888-8888-8888-8888-888888888881"
        Code       = "REF05_PERIOD_MAKER"
        Name       = "REF-04/05 Period Maker"
        Principal  = $PRINCIPAL_ID
        BundleCode = "REF05_MAKER"
        Actions    = @(
            "CURRENCY_IMPORT", "CURRENCY_TENANT_ENABLE", "CURRENCY_TENANT_DISABLE",
            "FISCAL_CALENDAR_PROPOSE",
            "PERIOD_MATERIALIZE", "PERIOD_STATE_COMMAND"
        )
    },
    @{
        RoleId     = "88888888-8888-8888-8888-888888888882"
        Code       = "REF05_PERIOD_CHECKER"
        Name       = "REF-04/05 Period Checker"
        Principal  = $APPROVER_ID
        BundleCode = "REF05_CHECKER"
        Actions    = @(
            "CURRENCY_ACTIVATE", "CURRENCY_RESTRICT", "CURRENCY_RETIRE",
            "FISCAL_CALENDAR_APPROVE", "FISCAL_CALENDAR_ACTIVATE",
            "PERIOD_STATE_COMMAND"
        )
    }
)
$REF05_SOD_PAIRS = @(
    @("FISCAL_CALENDAR_PROPOSE", "FISCAL_CALENDAR_APPROVE"),
    @("CURRENCY_IMPORT", "CURRENCY_ACTIVATE")
)

function Add-Ref05Assignment {
    param([string] $PrincipalId, [string] $RoleId, [string] $Scope, [string] $Label)
    Write-Host "assign $RoleId to $PrincipalId on the $Label" -NoNewline
    try {
        # The seed admin assigns, not the demo principal: several REF05 roles are
        # FOR the demo principal, and authorization-svc refuses a principal
        # assigning a role to themselves (self_grant_not_allowed). The seed admin
        # holds iam.assignment.grant on the tenant and the platform scope.
        $assignment = Invoke-Authz -Actor $SEED_ADMIN_ID -Path "/v1/admin/role-assignments" -Body @{
            principal_id    = $PrincipalId
            role_id         = $RoleId
            legal_entity_id = $Scope
            effective_from  = "2020-01-01T00:00:00Z"
            assigned_by     = $SEED_ADMIN_ID
        }
        Write-Host "  -> $($assignment.status) $($assignment.body.principal_role_assignment_id)"
    } catch {
        if ("$_" -match "409|23505|duplicate|already") {
            Write-Host "  -> already assigned" -ForegroundColor DarkGray
        } else {
            throw
        }
    }
}

foreach ($r in $REF05_ROLES) {
    # Probe as the principal the role is FOR, on both scopes, so a re-run on a
    # volume that already holds the grant does nothing (bundle posts have no upsert).
    $roleMissing = @()
    foreach ($action in $r.Actions) {
        foreach ($scope in @($LEGAL_ENTITY, $PLATFORM_SCOPE)) {
            $probe = Invoke-Authz -Path "/v1/authorize" -Body @{
                principal_id = $r.Principal; legal_entity_id = $scope; action_type = $action
            }
            if ($probe.body.decision_outcome -ne "GRANTED") { $roleMissing += "$action@$scope" }
        }
    }
    if ($roleMissing.Count -eq 0) {
        Write-Host "$($r.Code): already granted to $($r.Principal)" -ForegroundColor Green
        continue
    }
    Write-Host "$($r.Code): $($roleMissing.Count) grants missing" -ForegroundColor Yellow

    Write-Host "role $($r.Code)" -NoNewline
    try {
        $role = Invoke-Authz -Path "/v1/admin/roles" -Body @{
            role_id                 = $r.RoleId
            tenant_id               = $TENANT_ID
            role_code               = $r.Code
            role_name               = $r.Name
            role_scope_type         = "LEGAL_ENTITY"
            created_by_principal_id = $PRINCIPAL_ID
        }
        Write-Host "  -> $($role.status)"
    } catch {
        Write-Host "  -> already exists, or could not be created; continuing to the bundle" -ForegroundColor DarkGray
    }
    $bundle = Invoke-Authz -Path "/v1/admin/roles/$($r.RoleId)/permission-bundles" -Body @{
        bundle_code       = $r.BundleCode
        permitted_actions = $r.Actions
    }
    Write-Host "bundle $($r.BundleCode)  -> $($bundle.status) [$($bundle.body.permitted_actions -join ', ')]"
    Add-Ref05Assignment -PrincipalId $r.Principal -RoleId $r.RoleId -Scope $LEGAL_ENTITY -Label "legal entity"
    Add-Ref05Assignment -PrincipalId $r.Principal -RoleId $r.RoleId -Scope $PLATFORM_SCOPE -Label "platform scope"
}

# $APPROVER_ID also needs the platform scope: commercial-account-svc's COM-01
# price book (and every other PLATFORM_SCOPED_ACTION_CODES bundle) checks
# against platformScopeID, not the legal entity. Without this, a genuine SoD
# approve/publish test (a second principal distinct from the proposer) has no
# principal to use for any platform-scoped action.
Write-Host "assign role to $APPROVER_ID on the platform scope (SoD approver)" -NoNewline
try {
    $assignment = Invoke-Authz -Path "/v1/admin/role-assignments" -Body @{
        principal_id    = $APPROVER_ID
        role_id         = $ROLE_ID
        legal_entity_id = $PLATFORM_SCOPE
        effective_from  = "2020-01-01T00:00:00Z"
        assigned_by     = $PRINCIPAL_ID
    }
    Write-Host "  -> $($assignment.status) $($assignment.body.principal_role_assignment_id)"
} catch {
    if ("$_" -match "409|23505|duplicate|already") {
        Write-Host "  -> already assigned" -ForegroundColor DarkGray
    } else {
        throw
    }
}

Approve-PendingAssignments -Principals @($PRINCIPAL_ID, $APPROVER_ID)

# Confirm through the same path the services use, rather than trusting that a
# pile of 201s adds up to a working grant.
Write-Host ""
Write-Host "Verifying every action on the legal entity:" -ForegroundColor Cyan
$failed = @()
foreach ($bundle in $BUNDLES) {
    foreach ($action in $bundle.Actions) {
        $decision = Get-Decision -Action $action -Scope $LEGAL_ENTITY
        $outcome  = $decision.decision_outcome
        if ($outcome -eq "GRANTED") { $colour = "Green" } else { $colour = "Red"; $failed += $action }
        Write-Host ("     {0,-28} {1,-30} -> {2} ({3})" -f $bundle.Service, $action, $outcome, $decision.decision_basis) -ForegroundColor $colour
    }
}

# Three console paths submit without a legal entity, and each needs the tenant to
# carry the grant: evidence's "tenant-wide" requirement option, spend-controls'
# unfiltered registers, and vendor-due-diligence's unfiltered screening register.
# All three authorize against the tenant when no entity is named.
#
# retention-registry-svc is the fourth, and it is not a fallback there but the
# normal case: that service passes the request's tenant_id as the authorization
# scope rather than a legal_entity_id, so a tenant-scoped hold or policy is ALWAYS
# checked against the tenant. Verified here rather than assumed from the tenant
# role assignment, because "the role is assigned on the tenant" and "this action
# is granted on the tenant" have come apart before.
$TENANT_SCOPED_ACTIONS = @(
    ($BUNDLES | Where-Object { $_.Code -eq "EVIDENCE_FULL" }).Actions
    "SPEND_POLICY_VIEW"
    "VENDOR_DD_VIEW"
    ($BUNDLES | Where-Object { $_.Code -eq "RETENTION_FULL" }).Actions
) | ForEach-Object { $_ }

Write-Host "Verifying the tenant-scoped fallback:" -ForegroundColor Cyan
foreach ($action in $TENANT_SCOPED_ACTIONS) {
    $decision = Get-Decision -Action $action -Scope $TENANT_ID
    $outcome  = $decision.decision_outcome
    # UNVERIFIED: /v1/authorize will not answer for the tenant id as a legal
    # entity while the registry is up (see Get-Decision). The grant was made
    # above; it just cannot be probed this way, so warn rather than fail.
    if ($outcome -eq "GRANTED") { $colour = "Green" } elseif ($outcome -eq "UNVERIFIED") { $colour = "Yellow" } else { $colour = "Red"; $failed += "$action (tenant scope)" }
    Write-Host ("     {0,-28} {1,-30} -> {2}" -f "tenant-wide", $action, $outcome) -ForegroundColor $colour
}

Write-Host "Verifying the platform-scoped actions:" -ForegroundColor Cyan
# governance-decision-log, configuration-feature-flag, secret-vault and the
# non-entity-scoped policy paths authorize against AUTHZ_PLATFORM_SCOPE_ID, so
# these are probed on that scope, not on the legal entity.
# $PLATFORM_SCOPED_ACTIONS is built near $ALL_ACTIONS, because the
# "is there anything to do" probe at the top of the run needs it too.
foreach ($action in $PLATFORM_SCOPED_ACTIONS) {
    $decision = Get-Decision -Action $action -Scope $PLATFORM_SCOPE
    $outcome  = $decision.decision_outcome
    if ($outcome -eq "GRANTED") { $colour = "Green" } else { $colour = "Red"; $failed += "$action (platform scope)" }
    Write-Host ("     {0,-28} {1,-30} -> {2}" -f "platform", $action, $outcome) -ForegroundColor $colour
}

# REF-04/05: verify each maker/checker role grants what it should, and that no
# principal holds both sides of an SoD pair (otherwise SoD is untestable and a
# hand-made grant has crept in).
Write-Host "Verifying REF-04/05 maker-checker roles:" -ForegroundColor Cyan
foreach ($r in $REF05_ROLES) {
    foreach ($action in $r.Actions) {
        foreach ($scope in @($LEGAL_ENTITY, $PLATFORM_SCOPE)) {
            $probe = Invoke-Authz -Path "/v1/authorize" -Body @{
                principal_id = $r.Principal; legal_entity_id = $scope; action_type = $action
            }
            if ($probe.body.decision_outcome -ne "GRANTED") { $failed += "$action ($($r.Code) on $scope)" }
        }
    }
}
foreach ($principal in @($PRINCIPAL_ID, $APPROVER_ID)) {
    foreach ($pair in $REF05_SOD_PAIRS) {
        $held = @()
        foreach ($action in $pair) {
            $probe = Invoke-Authz -Path "/v1/authorize" -Body @{
                principal_id = $principal; legal_entity_id = $LEGAL_ENTITY; action_type = $action
            }
            if ($probe.body.decision_outcome -eq "GRANTED") { $held += $action }
        }
        if ($held.Count -eq $pair.Count) {
            $failed += "$principal holds BOTH sides of an SoD pair ($($pair -join ' / '))"
            Write-Host "     $principal holds both $($pair -join ' / ')" -ForegroundColor Red
        } else {
            Write-Host ("     {0} holds {1} of [{2}]" -f $principal, $held.Count, ($pair -join ' / ')) -ForegroundColor Green
        }
    }
}

# -- REP-01 financial-statements-svc maker-checker roles --------------------------
#
# Actions (copied from the Action* constants in
# services/financial-statements-svc/internal/service/service.go -- re-grep
# them before editing): FINANCIAL_STATEMENT_SET_CREATE, _VIEW, _REFRESH,
# _VALIDATE, _REVIEW, _APPROVE, _CERTIFY, _PUBLISH.
#
# _REVIEW covers both SubmitForReview (maker side) and RequestChanges
# (checker side) -- one action, like accounting-period-svc's
# PERIOD_STATE_COMMAND above, because the service's own in-code Preparer()
# check is the real control, not an RBAC split. The genuine SoD boundary the
# service enforces is "the preparer may not also Approve or Certify their own
# work" (ZS-SVC-H-001 4.1) -- that is a per-row identity comparison against
# whoever created or last refreshed the set, never just "does this principal
# hold the APPROVE/CERTIFY grant". The two roles below exist so a demo run
# has two DISTINCT principals to prove that with, same purpose as REF05's
# maker/checker pair.
$REF01_ROLES = @(
    @{
        RoleId     = "88888888-8888-8888-8888-888888888883"
        Code       = "REF01_STATEMENT_MAKER"
        Name       = "REP-01 Statement Maker"
        Principal  = $PRINCIPAL_ID
        BundleCode = "REF01_MAKER"
        Actions    = @(
            "FINANCIAL_STATEMENT_SET_CREATE", "FINANCIAL_STATEMENT_SET_VIEW",
            "FINANCIAL_STATEMENT_SET_REFRESH", "FINANCIAL_STATEMENT_SET_VALIDATE",
            "FINANCIAL_STATEMENT_SET_REVIEW"
        )
    },
    @{
        RoleId     = "88888888-8888-8888-8888-888888888884"
        Code       = "REF01_STATEMENT_CHECKER"
        Name       = "REP-01 Statement Checker"
        Principal  = $APPROVER_ID
        BundleCode = "REF01_CHECKER"
        Actions    = @(
            "FINANCIAL_STATEMENT_SET_VIEW", "FINANCIAL_STATEMENT_SET_REVIEW",
            "FINANCIAL_STATEMENT_SET_APPROVE", "FINANCIAL_STATEMENT_SET_CERTIFY",
            "FINANCIAL_STATEMENT_SET_PUBLISH"
        )
    }
)
# Not RBAC-exclusive pairs (both are checked below only to confirm the two
# demo principals are genuinely distinct grants, not to assert the platform
# would refuse one principal holding both -- it would not; the service's own
# Preparer() check is what actually refuses that, and is NOT exercised by
# this seed script).
$REF01_SOD_PAIRS = @(
    @("FINANCIAL_STATEMENT_SET_CREATE", "FINANCIAL_STATEMENT_SET_APPROVE"),
    @("FINANCIAL_STATEMENT_SET_CREATE", "FINANCIAL_STATEMENT_SET_CERTIFY")
)

foreach ($r in $REF01_ROLES) {
    $roleMissing = @()
    foreach ($action in $r.Actions) {
        foreach ($scope in @($LEGAL_ENTITY, $PLATFORM_SCOPE)) {
            $probe = Invoke-Authz -Path "/v1/authorize" -Body @{
                principal_id = $r.Principal; legal_entity_id = $scope; action_type = $action
            }
            if ($probe.body.decision_outcome -ne "GRANTED") { $roleMissing += "$action@$scope" }
        }
    }
    if ($roleMissing.Count -eq 0) {
        Write-Host "$($r.Code): already granted to $($r.Principal)" -ForegroundColor Green
        continue
    }
    Write-Host "$($r.Code): $($roleMissing.Count) grants missing" -ForegroundColor Yellow
    Write-Host "role $($r.Code)" -NoNewline
    try {
        $role = Invoke-Authz -Path "/v1/admin/roles" -Body @{
            role_id                 = $r.RoleId
            tenant_id               = $TENANT_ID
            role_code               = $r.Code
            role_name               = $r.Name
            role_scope_type         = "LEGAL_ENTITY"
            created_by_principal_id = $PRINCIPAL_ID
        }
        Write-Host "  -> $($role.status)"
    } catch {
        Write-Host "  -> already exists, or could not be created; continuing to the bundle" -ForegroundColor DarkGray
    }
    $bundle = Invoke-Authz -Path "/v1/admin/roles/$($r.RoleId)/permission-bundles" -Body @{
        bundle_code       = $r.BundleCode
        permitted_actions = $r.Actions
    }
    Write-Host "bundle $($r.BundleCode)  -> $($bundle.status) [$($bundle.body.permitted_actions -join ', ')]"
    Add-Ref05Assignment -PrincipalId $r.Principal -RoleId $r.RoleId -Scope $LEGAL_ENTITY -Label "legal entity"
    Add-Ref05Assignment -PrincipalId $r.Principal -RoleId $r.RoleId -Scope $PLATFORM_SCOPE -Label "platform scope"
}

Write-Host "Verifying REP-01 maker-checker roles:" -ForegroundColor Cyan
foreach ($r in $REF01_ROLES) {
    foreach ($action in $r.Actions) {
        foreach ($scope in @($LEGAL_ENTITY, $PLATFORM_SCOPE)) {
            $probe = Invoke-Authz -Path "/v1/authorize" -Body @{
                principal_id = $r.Principal; legal_entity_id = $scope; action_type = $action
            }
            if ($probe.body.decision_outcome -ne "GRANTED") { $failed += "$action ($($r.Code) on $scope)" }
        }
    }
}
foreach ($pair in $REF01_SOD_PAIRS) {
    $makerHas = (Invoke-Authz -Path "/v1/authorize" -Body @{
        principal_id = $PRINCIPAL_ID; legal_entity_id = $LEGAL_ENTITY; action_type = $pair[1]
    }).body.decision_outcome -eq "GRANTED"
    if ($makerHas) {
        $failed += "$PRINCIPAL_ID (the REP-01 maker) unexpectedly holds the checker-only action $($pair[1])"
        Write-Host "     maker unexpectedly holds $($pair[1])" -ForegroundColor Red
    } else {
        Write-Host ("     maker/checker split holds for {0}" -f $pair[1]) -ForegroundColor Green
    }
}

# -- Accounting checker: the approval half of GL, close, treasury and REF-03 ------
#
# One role, held by the SoD approver only. Every action here is the decision on
# work someone else prepared (approve, reject, certify, sign, seal, override,
# publish, authorize), and the services refuse it from the preparer anyway; the
# role keeps the demo maker from holding them at all, so a run proves the split
# with two distinct principals, as REF05/REP-01 do. The maker side of each is in
# $BUNDLES (GL_KERNEL_OPERATOR, COA_OPERATOR, CLOSE_OPERATIONS,
# TREASURY_OPERATIONS, REF03_FX_OPERATOR). Actions copied from the action
# constants in those services -- re-grep them before editing.
$ACCOUNTING_CHECKER_ROLES = @(
    @{
        RoleId     = "88888888-8888-8888-8888-888888888885"
        Code       = "ACC_CHECKER"
        Name       = "Accounting Checker"
        Principal  = $APPROVER_ID
        BundleCode = "ACC_CHECKER"
        Actions    = @(
            "GL_JOURNAL_APPROVE", "GL_JOURNAL_REJECT", "GL_RULE_APPROVE", "GL_RULE_ACTIVATE", "GL_FX_RATE_APPROVE",
            "GL_ALLOCATION_APPROVE", "GL_CONSOLIDATION_CERTIFY", "GL_RECON_APPROVE", "GL_SNAPSHOT_SIGN",
            "GL_MIGRATION_APPROVE", "GL_MIGRATION_POST", "GL_PERIOD_SEAL", "GL_PERIOD_REOPEN",
            "GL_SOFT_CLOSE_POSTING_OVERRIDE", "COA_ACCOUNT_CHANGE_APPROVE", "COA_MAPPING_APPROVE",
            "COA_MAPPING_ACTIVATE", "COA_CONTROL_ACCOUNT_POSTING_OVERRIDE", "PERIOD_CLOSE_APPROVE",
            "PERIOD_REOPEN_APPROVE", "PERIOD_CLOSE_EXCLUSION_APPROVE", "ACCRUAL_APPROVE", "PREPAYMENT_APPROVE",
            "ALLOCATION_RULE_APPROVE", "FX_REVALUATION_APPROVE", "SNAPSHOT_CERTIFY", "SNAPSHOT_SUPERSEDE",
            "SUBLEDGER_CONTROL_CERTIFY", "BANK_ACCOUNT_VERIFY", "BANK_ACCOUNT_CLOSE",
            "TREASURY_CASH_POSITION_PUBLISH", "TREASURY_FX_EXPOSURE_PUBLISH", "TREASURY_TRANSFER_APPROVE",
            "TREASURY_TRANSFER_AUTHORIZE", "TREASURY_TRANSFER_EXECUTE", "FX_RATE_SET_APPROVE", "FX_RATE_SET_CLOSE"
        )
    }
)

# Grant-MakerCheckerRoles creates each role, its bundle and its assignments (legal entity and platform scope) where
# a probe finds a grant missing, approves what that leaves pending, then verifies every grant and that the demo
# maker holds none of the checker-only actions. Failures are added to $failed, like the sections above.
function Grant-MakerCheckerRoles {
    param([array] $Roles, [string] $Label, [string[]] $CheckerOnly)
    foreach ($r in $Roles) {
        $roleMissing = @()
        foreach ($action in $r.Actions) {
            foreach ($scope in @($LEGAL_ENTITY, $PLATFORM_SCOPE)) {
                $probe = Invoke-Authz -Path "/v1/authorize" -Body @{
                    principal_id = $r.Principal; legal_entity_id = $scope; action_type = $action
                }
                if ($probe.body.decision_outcome -ne "GRANTED") { $roleMissing += "$action@$scope" }
            }
        }
        if ($roleMissing.Count -eq 0) {
            Write-Host "$($r.Code): already granted to $($r.Principal)" -ForegroundColor Green
            continue
        }
        Write-Host "$($r.Code): $($roleMissing.Count) grants missing" -ForegroundColor Yellow
        Write-Host "role $($r.Code)" -NoNewline
        try {
            $role = Invoke-Authz -Path "/v1/admin/roles" -Body @{
                role_id = $r.RoleId; tenant_id = $TENANT_ID; role_code = $r.Code; role_name = $r.Name
                role_scope_type = "LEGAL_ENTITY"; created_by_principal_id = $PRINCIPAL_ID
            }
            Write-Host "  -> $($role.status)"
        } catch {
            Write-Host "  -> already exists, or could not be created; continuing to the bundle" -ForegroundColor DarkGray
        }
        $bundle = Invoke-Authz -Path "/v1/admin/roles/$($r.RoleId)/permission-bundles" -Body @{
            bundle_code = $r.BundleCode; permitted_actions = $r.Actions
        }
        Write-Host "bundle $($r.BundleCode)  -> $($bundle.status) [$($r.Actions.Count) actions]"
        Add-Ref05Assignment -PrincipalId $r.Principal -RoleId $r.RoleId -Scope $LEGAL_ENTITY -Label "legal entity"
        Add-Ref05Assignment -PrincipalId $r.Principal -RoleId $r.RoleId -Scope $PLATFORM_SCOPE -Label "platform scope"
    }
    Approve-PendingAssignments -Principals @($Roles | ForEach-Object { $_.Principal } | Sort-Object -Unique)

    Write-Host "Verifying $Label roles:" -ForegroundColor Cyan
    $roleFailures = 0
    foreach ($r in $Roles) {
        foreach ($action in $r.Actions) {
            foreach ($scope in @($LEGAL_ENTITY, $PLATFORM_SCOPE)) {
                $probe = Invoke-Authz -Path "/v1/authorize" -Body @{
                    principal_id = $r.Principal; legal_entity_id = $scope; action_type = $action
                }
                if ($probe.body.decision_outcome -ne "GRANTED") {
                    $script:failed += "$action ($($r.Code) on $scope)"; $roleFailures++
                }
            }
        }
    }
    $makerHolds = @()
    foreach ($action in $CheckerOnly) {
        $probe = Invoke-Authz -Path "/v1/authorize" -Body @{
            principal_id = $PRINCIPAL_ID; legal_entity_id = $LEGAL_ENTITY; action_type = $action
        }
        if ($probe.body.decision_outcome -eq "GRANTED") { $makerHolds += $action }
    }
    if ($makerHolds.Count -gt 0) {
        $script:failed += "$PRINCIPAL_ID (the maker) unexpectedly holds checker-only actions: $($makerHolds -join ', ')"
        Write-Host "     maker unexpectedly holds $($makerHolds -join ', ')" -ForegroundColor Red
    }
    if ($roleFailures -eq 0 -and $makerHolds.Count -eq 0) {
        Write-Host ("     {0}: every grant in place; the maker holds none of the {1} checker-only actions" -f $Label, $CheckerOnly.Count) -ForegroundColor Green
    }
}

Grant-MakerCheckerRoles -Roles $ACCOUNTING_CHECKER_ROLES -Label "accounting checker" -CheckerOnly $ACCOUNTING_CHECKER_ROLES[0].Actions

# --- Token vault: who may see raw bank details (TOKEN_DETOKENIZE) -----------
#
# Security Standard SEC-T15: "detokenization requires additional scoped
# approval". So TOKEN_DETOKENIZE is held by exactly two principals, each for a
# stated reason, on the demo LEGAL ENTITY ONLY -- not the tenant, not the
# platform scope, and never the console's demo principals:
#
#   TOKENIZATION_BACKFILL -> svc-tokenization-backfill
#       TOKEN_CREATE + TOKEN_DETOKENIZE. The one-off backfill
#       (cmd/tokenize-backfill in banking-connector-svc and
#       payee-banking-identity-svc) tokenizes each legacy raw value and must
#       detokenize it straight back to prove the round trip before writing
#       anything. It needs both, and nothing else.
#
#   BANK_DETAIL_READER -> $BANK_DETAIL_READER_ID
#       TOKEN_DETOKENIZE + PAYEE_MASTER_PRIVILEGED_READ. The one reader who
#       genuinely needs a full account number: banking-connector-svc's
#       GET .../connections/{id}/account-number checks TOKEN_DETOKENIZE, and
#       payee-banking-identity-svc reveals a tokenized identifier only to a
#       principal holding BOTH its own PAYEE_MASTER_PRIVILEGED_READ and the
#       vault's TOKEN_DETOKENIZE.
#
# The demo principals keep TOKEN_CREATE (KMS_TOKENIZE above) and get masked
# views only; the verification below fails the seed if either of them ever
# ends up holding TOKEN_DETOKENIZE.
$TOKEN_BACKFILL_ID     = "svc-tokenization-backfill"
$BANK_DETAIL_READER_ID = "77777777-7777-4777-8777-777777777777"
$TOKENIZATION_ROLES = @(
    @{
        RoleId     = "5eed0000-0000-4000-8000-00000000a011"
        Code       = "TOKENIZATION_BACKFILL"
        Name       = "Token vault backfill (one-off)"
        Principal  = $TOKEN_BACKFILL_ID
        BundleCode = "TOKEN_BACKFILL"
        Actions    = @("TOKEN_CREATE", "TOKEN_DETOKENIZE")
    },
    @{
        RoleId     = "5eed0000-0000-4000-8000-00000000a012"
        Code       = "BANK_DETAIL_READER"
        Name       = "Bank detail reader (full account numbers)"
        Principal  = $BANK_DETAIL_READER_ID
        BundleCode = "BANK_DETAIL_READ"
        Actions    = @("TOKEN_DETOKENIZE", "PAYEE_MASTER_PRIVILEGED_READ")
    }
)

# Service identities that answer another service's request. Same shape as the token
# roles above: one narrow role per service principal, on the demo legal entity only.
#
#   WORKFORCE_HANDOFF_CONSUMER -> payroll-run-svc
#       WORKFORCE_HANDOFF_ACKNOWLEDGE answers an HR to Payroll handoff (J06, AT-14) as
#       Payroll's own identity; HR staff who request a handoff cannot. And
#       WFP_FINANCIAL_PROFILE_VIEW, which the worker-context check the answer rests on
#       needs at employee-master-svc. Read only: Payroll changes no HR record.
$HANDOFF_CONSUMER_ID = "payroll-run-svc"
$SERVICE_PRINCIPAL_ROLES = $TOKENIZATION_ROLES + @(
    @{
        RoleId     = "5eed0000-0000-4000-8000-00000000a021"
        Code       = "WORKFORCE_HANDOFF_CONSUMER"
        Name       = "Payroll answer to HR workforce handoffs"
        Principal  = $HANDOFF_CONSUMER_ID
        BundleCode = "WORKFORCE_HANDOFF_ACK"
        Actions    = @("WORKFORCE_HANDOFF_ACKNOWLEDGE", "WFP_FINANCIAL_PROFILE_VIEW")
    },
    @{
        # workforce-console-svc's own identity sends the register's in-app notices
        # (a rejected handoff tells whoever requested it; an undecided leave request
        # tells the configured HR contact). It may send, and nothing else.
        RoleId     = "5eed0000-0000-4000-8000-00000000a022"
        Code       = "WORKFORCE_NOTIFIER"
        Name       = "HR register in-app notifications"
        Principal  = "workforce-console-svc"
        BundleCode = "WORKFORCE_NOTIFY"
        Actions    = @("NOTIFICATION_SEND")
    }
)

foreach ($r in $SERVICE_PRINCIPAL_ROLES) {
    $roleMissing = @()
    foreach ($action in $r.Actions) {
        $probe = Invoke-Authz -Path "/v1/authorize" -Body @{
            principal_id = $r.Principal; legal_entity_id = $LEGAL_ENTITY; action_type = $action
        }
        if ($probe.body.decision_outcome -ne "GRANTED") { $roleMissing += $action }
    }
    if ($roleMissing.Count -eq 0) {
        Write-Host "$($r.Code): already granted to $($r.Principal)" -ForegroundColor Green
        continue
    }
    Write-Host "$($r.Code): $($roleMissing.Count) grants missing" -ForegroundColor Yellow
    Write-Host "role $($r.Code)" -NoNewline
    try {
        $role = Invoke-Authz -Actor $SEED_ADMIN_ID -Path "/v1/admin/roles" -Body @{
            role_id                 = $r.RoleId
            tenant_id               = $TENANT_ID
            role_code               = $r.Code
            role_name               = $r.Name
            role_scope_type         = "LEGAL_ENTITY"
            created_by_principal_id = $SEED_ADMIN_ID
        }
        Write-Host "  -> $($role.status)"
    } catch {
        Write-Host "  -> already exists, or could not be created; continuing to the bundle" -ForegroundColor DarkGray
    }
    $bundle = Invoke-Authz -Actor $SEED_ADMIN_ID -Path "/v1/admin/roles/$($r.RoleId)/permission-bundles" -Body @{
        bundle_code       = $r.BundleCode
        permitted_actions = $r.Actions
    }
    Write-Host "bundle $($r.BundleCode)  -> $($bundle.status) [$($bundle.body.permitted_actions -join ', ')]"
    # The legal entity only -- deliberately no tenant or platform-scope
    # assignment, unlike the REF05/REF01 roles.
    Add-Ref05Assignment -PrincipalId $r.Principal -RoleId $r.RoleId -Scope $LEGAL_ENTITY -Label "legal entity"
}

Write-Host "Verifying service-principal grants (token vault, workforce handoff):" -ForegroundColor Cyan
foreach ($r in $SERVICE_PRINCIPAL_ROLES) {
    foreach ($action in $r.Actions) {
        $probe = Invoke-Authz -Path "/v1/authorize" -Body @{
            principal_id = $r.Principal; legal_entity_id = $LEGAL_ENTITY; action_type = $action
        }
        if ($probe.body.decision_outcome -ne "GRANTED") {
            $failed += "$action ($($r.Code) for $($r.Principal))"
            Write-Host ("     {0,-28} {1,-28} -> {2}" -f $r.Principal, $action, $probe.body.decision_outcome) -ForegroundColor Red
        } else {
            Write-Host ("     {0,-28} {1,-28} -> GRANTED" -f $r.Principal, $action) -ForegroundColor Green
        }
    }
}
# The narrowness is the point: neither console demo principal may detokenize.
foreach ($p in @($PRINCIPAL_ID, $APPROVER_ID)) {
    foreach ($scope in @($LEGAL_ENTITY, $TENANT_ID)) {
        try {
            $outcome = (Invoke-Authz -Path "/v1/authorize" -Body @{
                principal_id = $p; legal_entity_id = $scope; action_type = "TOKEN_DETOKENIZE"
            }).body.decision_outcome
        } catch {
            # A tenant-as-entity probe can be refused outright
            # (tenant_scope_mismatch) -- which is not a grant either.
            $outcome = "REFUSED"
        }
        if ($outcome -eq "GRANTED") {
            $failed += "$p unexpectedly holds TOKEN_DETOKENIZE on $scope"
            Write-Host "     $p holds TOKEN_DETOKENIZE on $scope -- too broad" -ForegroundColor Red
        } else {
            Write-Host "     $p does not hold TOKEN_DETOKENIZE on $scope ($outcome)" -ForegroundColor Green
        }
    }
}

# Tenants & Entities console e2e (tests/e2e/console/tenants.spec.ts, tests 4-5).
# tenant-entity-registry-svc authorizes an entity change AT the entity it changes,
# and the approval of a legal-name change there too (profile.amend.approve), so
# the demo grants on the demo entity do not reach the spec's E2E entity. Console
# Demo Operator cannot be granted there: it carries iam.* actions, so the grant
# waits for an approver holding iam.assignment.approve_privileged AT that entity,
# and nobody does. These two roles carry no iam.* action (no approver needed) and
# only what the two steps use, split maker / checker. The user approved them on
# 7 Dec 2026. Scoped to that one entity.
$TENANTS_E2E_ENTITY = "01a1d3c1-c448-7cea-a5fd-c0d38da43dc2"   # E2E Jurisdiction Holdings f671dc70 (tenant 1111...)
$TENANTS_E2E_ROLES = @(
    @{
        RoleId     = "5eed0000-0000-4000-8000-00000000a021"
        Code       = "TENANTS_E2E_ENTITY_MAKER"
        Name       = "Tenants e2e entity maker (one E2E entity)"
        Principal  = $PRINCIPAL_ID
        BundleCode = "TENANTS_E2E_ENTITY_MAKER"
        Actions    = @("ENTITY_UPDATE", "ENTITY_PROFILE_AMEND", "APPROVAL_REQUEST_READ")
    },
    @{
        RoleId     = "5eed0000-0000-4000-8000-00000000a022"
        Code       = "TENANTS_E2E_ENTITY_CHECKER"
        Name       = "Tenants e2e entity checker (one E2E entity)"
        Principal  = $APPROVER_ID
        BundleCode = "TENANTS_E2E_ENTITY_CHECKER"
        Actions    = @("ENTITY_PROFILE_AMEND_APPROVE", "APPROVAL_REQUEST_READ")
    }
)

foreach ($r in $TENANTS_E2E_ROLES) {
    $roleMissing = @()
    foreach ($action in $r.Actions) {
        $probe = Invoke-Authz -Path "/v1/authorize" -Body @{
            principal_id = $r.Principal; legal_entity_id = $TENANTS_E2E_ENTITY; action_type = $action
        }
        if ($probe.body.decision_outcome -ne "GRANTED") { $roleMissing += $action }
    }
    if ($roleMissing.Count -eq 0) {
        Write-Host "$($r.Code): already granted to $($r.Principal)" -ForegroundColor Green
        continue
    }
    Write-Host "$($r.Code): $($roleMissing.Count) grants missing" -ForegroundColor Yellow
    Write-Host "role $($r.Code)" -NoNewline
    try {
        $role = Invoke-Authz -Actor $SEED_ADMIN_ID -Path "/v1/admin/roles" -Body @{
            role_id                 = $r.RoleId
            tenant_id               = $TENANT_ID
            role_code               = $r.Code
            role_name               = $r.Name
            role_scope_type         = "LEGAL_ENTITY"
            created_by_principal_id = $SEED_ADMIN_ID
        }
        Write-Host "  -> $($role.status)"
    } catch {
        Write-Host "  -> already exists, or could not be created; continuing to the bundle" -ForegroundColor DarkGray
    }
    $bundle = Invoke-Authz -Actor $SEED_ADMIN_ID -Path "/v1/admin/roles/$($r.RoleId)/permission-bundles" -Body @{
        bundle_code       = $r.BundleCode
        permitted_actions = $r.Actions
    }
    Write-Host "bundle $($r.BundleCode)  -> $($bundle.status) [$($bundle.body.permitted_actions -join ', ')]"
    Add-Ref05Assignment -PrincipalId $r.Principal -RoleId $r.RoleId -Scope $TENANTS_E2E_ENTITY -Label "tenants e2e entity"
}

Write-Host "Verifying tenants e2e entity grants:" -ForegroundColor Cyan
foreach ($r in $TENANTS_E2E_ROLES) {
    foreach ($action in $r.Actions) {
        $probe = Invoke-Authz -Path "/v1/authorize" -Body @{
            principal_id = $r.Principal; legal_entity_id = $TENANTS_E2E_ENTITY; action_type = $action
        }
        if ($probe.body.decision_outcome -ne "GRANTED") {
            $failed += "$action ($($r.Code) for $($r.Principal) on $TENANTS_E2E_ENTITY)"
            Write-Host ("     {0,-38} {1,-30} -> {2}" -f $r.Principal, $action, $probe.body.decision_outcome) -ForegroundColor Red
        } else {
            Write-Host ("     {0,-38} {1,-30} -> GRANTED" -f $r.Principal, $action) -ForegroundColor Green
        }
    }
}
# Maker-checker stays split: the maker may not approve, the checker may not propose.
foreach ($pair in @(@($PRINCIPAL_ID, "ENTITY_PROFILE_AMEND_APPROVE"), @($APPROVER_ID, "ENTITY_PROFILE_AMEND"))) {
    $outcome = (Invoke-Authz -Path "/v1/authorize" -Body @{
        principal_id = $pair[0]; legal_entity_id = $TENANTS_E2E_ENTITY; action_type = $pair[1]
    }).body.decision_outcome
    if ($outcome -eq "GRANTED") {
        $failed += "$($pair[0]) unexpectedly holds $($pair[1]) on $TENANTS_E2E_ENTITY"
        Write-Host "     $($pair[0]) holds $($pair[1]) on the e2e entity -- too broad" -ForegroundColor Red
    } else {
        Write-Host "     $($pair[0]) does not hold $($pair[1]) on the e2e entity ($outcome)" -ForegroundColor Green
    }
}

# Read gate phase 2 (RG-2, 9 Dec 2026): tenant-entity-registry-svc checks
# ENTITY_READ on the entity list and entity reads. The list is the entity picker
# of twelve console pages, and services that forward the caller's envelope
# (workflow, evidence-requirements, obligations, ...) read an entity as that
# caller, so every demo person needs it, not only those holding Console Demo
# Operator: hr.director@, procurement@ and security.audit@ hold no role at all,
# tax.officer@ and cfo@ hold it on the platform scope only. One narrow role,
# ENTITY_READ alone (no iam.* action, so no approver is needed), assigned to all
# seven on the scopes the console reads at. It mirrors the ENTITY_DIRECTORY_READER
# template (access-control 000075). Requested by the user on 9 Dec 2026.
$ENTITY_READER_ROLE_ID = "5eed0000-0000-4000-8000-00000000a030"
$ENTITY_READER_PRINCIPALS = @(
    "33333333-3333-3333-3333-333333333333",  # admin@
    "44444444-4444-4444-4444-444444444444",  # tax.officer@
    "55555555-5555-5555-5555-555555555555",  # cfo@
    "66666666-6666-6666-6666-666666666666",  # legal.counsel@
    "77777777-7777-7777-7777-777777777777",  # hr.director@
    "88888888-8888-8888-8888-888888888888",  # procurement@
    "99999999-9999-9999-9999-999999999999"   # security.audit@
)
# The demo entity, the platform scope (a registry read naming no entity is
# checked there) and the tenants e2e entity. Not the tenant id: authorization-svc
# answers a decision there 403 tenant_scope_mismatch, it is not a legal entity.
$ENTITY_READER_SCOPES = @($LEGAL_ENTITY, $PLATFORM_SCOPE, $TENANTS_E2E_ENTITY)
$readerMissing = @()
foreach ($p in $ENTITY_READER_PRINCIPALS) {
    foreach ($scope in $ENTITY_READER_SCOPES) {
        $probe = Invoke-Authz -Path "/v1/authorize" -Body @{ principal_id = $p; legal_entity_id = $scope; action_type = "ENTITY_READ" }
        if ($probe.body.decision_outcome -ne "GRANTED") { $readerMissing += "$p@$scope" }
    }
}
if ($readerMissing.Count -eq 0) {
    Write-Host "ENTITY_DIRECTORY_READER: already granted to all seven demo people" -ForegroundColor Green
} else {
    Write-Host "ENTITY_DIRECTORY_READER: $($readerMissing.Count) grants missing" -ForegroundColor Yellow
    Write-Host "role ENTITY_DIRECTORY_READER" -NoNewline
    try {
        $role = Invoke-Authz -Actor $SEED_ADMIN_ID -Path "/v1/admin/roles" -Body @{
            role_id                 = $ENTITY_READER_ROLE_ID
            tenant_id               = $TENANT_ID
            role_code               = "ENTITY_DIRECTORY_READER"
            role_name               = "Entity directory reader (entity picker)"
            role_scope_type         = "LEGAL_ENTITY"
            created_by_principal_id = $SEED_ADMIN_ID
        }
        Write-Host "  -> $($role.status)"
    } catch {
        Write-Host "  -> already exists, or could not be created; continuing to the bundle" -ForegroundColor DarkGray
    }
    try {
        $bundle = Invoke-Authz -Actor $SEED_ADMIN_ID -Path "/v1/admin/roles/$ENTITY_READER_ROLE_ID/permission-bundles" -Body @{
            bundle_code       = "ENTITY_DIRECTORY_READER"
            permitted_actions = @("ENTITY_READ")
        }
        Write-Host "bundle ENTITY_DIRECTORY_READER  -> $($bundle.status) [$($bundle.body.permitted_actions -join ', ')]"
    } catch {
        Write-Host "bundle ENTITY_DIRECTORY_READER  -> already exists" -ForegroundColor DarkGray
    }
    foreach ($p in $ENTITY_READER_PRINCIPALS) {
        foreach ($scope in $ENTITY_READER_SCOPES) {
            if ($readerMissing -contains "$p@$scope") {
                Add-Ref05Assignment -PrincipalId $p -RoleId $ENTITY_READER_ROLE_ID -Scope $scope -Label "entity directory scope $scope"
            }
        }
    }
}
Write-Host "Verifying entity directory reads (RG-2):" -ForegroundColor Cyan
foreach ($p in $ENTITY_READER_PRINCIPALS) {
    foreach ($scope in $ENTITY_READER_SCOPES) {
        $probe = Invoke-Authz -Path "/v1/authorize" -Body @{ principal_id = $p; legal_entity_id = $scope; action_type = "ENTITY_READ" }
        if ($probe.body.decision_outcome -ne "GRANTED") {
            $failed += "ENTITY_READ ($p on $scope)"
            Write-Host ("     {0,-38} {1,-38} -> {2}" -f $p, $scope, $probe.body.decision_outcome) -ForegroundColor Red
        }
    }
}
# The narrow role reads the directory only: no master data, no writes.
$outcome = (Invoke-Authz -Path "/v1/authorize" -Body @{
    principal_id = "77777777-7777-7777-7777-777777777777"; legal_entity_id = $LEGAL_ENTITY; action_type = "MASTER_DATA_READ"
}).body.decision_outcome
if ($outcome -eq "GRANTED") {
    $failed += "hr.director@ unexpectedly holds MASTER_DATA_READ"
    Write-Host "     hr.director@ holds MASTER_DATA_READ -- too broad" -ForegroundColor Red
} else {
    Write-Host "     hr.director@ reads the directory only (MASTER_DATA_READ: $outcome)" -ForegroundColor Green
}

# Support agent (11 Dec 2026, access-control 000077): a holder of
# IDENTITY_SUPPORT_SESSION_WORK can be chosen as the helper on a person's
# self-service support request (identity-context-svc /v1/me/support-requests).
# The role is created here but assigned to nobody: an administrator assigns it
# in the Authorization console, which is part of what the walkthrough tests.
$SUPPORT_AGENT_ROLE_ID = "5eed0000-0000-4000-8000-00000000a040"
Write-Host "role SUPPORT_AGENT" -NoNewline
try {
    $role = Invoke-Authz -Actor $SEED_ADMIN_ID -Path "/v1/admin/roles" -Body @{
        role_id                 = $SUPPORT_AGENT_ROLE_ID
        tenant_id               = $TENANT_ID
        role_code               = "SUPPORT_AGENT"
        role_name               = "Support agent (can be asked for help)"
        role_scope_type         = "LEGAL_ENTITY"
        created_by_principal_id = $SEED_ADMIN_ID
    }
    Write-Host "  -> $($role.status)"
} catch {
    Write-Host "  -> already exists" -ForegroundColor DarkGray
}
try {
    $bundle = Invoke-Authz -Actor $SEED_ADMIN_ID -Path "/v1/admin/roles/$SUPPORT_AGENT_ROLE_ID/permission-bundles" -Body @{
        bundle_code       = "SUPPORT_AGENT"
        permitted_actions = @("IDENTITY_SUPPORT_SESSION_WORK")
    }
    Write-Host "bundle SUPPORT_AGENT  -> $($bundle.status) [$($bundle.body.permitted_actions -join ', ')]"
} catch {
    Write-Host "bundle SUPPORT_AGENT  -> already exists" -ForegroundColor DarkGray
}

# Separate powers: the people who ask for a handoff must not be able to answer it.
foreach ($p in @($PRINCIPAL_ID, $APPROVER_ID)) {
    $outcome = (Invoke-Authz -Path "/v1/authorize" -Body @{
        principal_id = $p; legal_entity_id = $LEGAL_ENTITY; action_type = "WORKFORCE_HANDOFF_ACKNOWLEDGE"
    }).body.decision_outcome
    if ($outcome -eq "GRANTED") {
        $failed += "$p unexpectedly holds WORKFORCE_HANDOFF_ACKNOWLEDGE on $LEGAL_ENTITY"
        Write-Host "     $p holds WORKFORCE_HANDOFF_ACKNOWLEDGE -- HR must not answer its own handoff" -ForegroundColor Red
    } else {
        Write-Host "     $p does not hold WORKFORCE_HANDOFF_ACKNOWLEDGE ($outcome)" -ForegroundColor Green
    }
}

# Delegation administrators (DA-3, 30 Dec 2026; the user's go-ahead to close DA-3).
# DELEGATION_ADMINISTER lets a person PROPOSE a delegation naming someone else as the
# delegator. The grant stays PROPOSED until the delegator, or a second administrator who
# is neither its maker nor its delegate, activates it (delegated-authority-svc
# ADMINISTRATOR_APPROVAL; the database enforces the same rule). Two holders, so the
# maker-checker path can be walked live: admin@ proposes and legal.counsel@ approves, or
# the other way round. Demo legal entity only. It stays OUT of DELEGATION_FULL (see the
# comment there): moving authority between other people is a separate, deliberate role.
$DELEGATION_ADMIN_ROLE_ID = "5eed0000-0000-4000-8000-00000000a050"
$DELEGATION_ADMIN_PRINCIPALS = @($PRINCIPAL_ID, $APPROVER_ID)
$daMissing = @()
foreach ($p in $DELEGATION_ADMIN_PRINCIPALS) {
    $probe = Invoke-Authz -Path "/v1/authorize" -Body @{ principal_id = $p; legal_entity_id = $LEGAL_ENTITY; action_type = "DELEGATION_ADMINISTER" }
    if ($probe.body.decision_outcome -ne "GRANTED") { $daMissing += $p }
}
if ($daMissing.Count -eq 0) {
    Write-Host "DELEGATION_ADMINISTRATOR: already granted to admin@ and legal.counsel@" -ForegroundColor Green
} else {
    Write-Host "DELEGATION_ADMINISTRATOR: $($daMissing.Count) grants missing" -ForegroundColor Yellow
    Write-Host "role DELEGATION_ADMINISTRATOR" -NoNewline
    try {
        $role = Invoke-Authz -Actor $SEED_ADMIN_ID -Path "/v1/admin/roles" -Body @{
            role_id                 = $DELEGATION_ADMIN_ROLE_ID
            tenant_id               = $TENANT_ID
            role_code               = "DELEGATION_ADMINISTRATOR"
            role_name               = "Delegation administrator (proposes delegations between other people)"
            role_scope_type         = "LEGAL_ENTITY"
            created_by_principal_id = $SEED_ADMIN_ID
        }
        Write-Host "  -> $($role.status)"
    } catch {
        Write-Host "  -> already exists, or could not be created; continuing to the bundle" -ForegroundColor DarkGray
    }
    try {
        $bundle = Invoke-Authz -Actor $SEED_ADMIN_ID -Path "/v1/admin/roles/$DELEGATION_ADMIN_ROLE_ID/permission-bundles" -Body @{
            bundle_code       = "DELEGATION_ADMINISTRATOR"
            permitted_actions = @("DELEGATION_ADMINISTER")
        }
        Write-Host "bundle DELEGATION_ADMINISTRATOR  -> $($bundle.status) [$($bundle.body.permitted_actions -join ', ')]"
    } catch {
        Write-Host "bundle DELEGATION_ADMINISTRATOR  -> already exists" -ForegroundColor DarkGray
    }
    foreach ($p in $daMissing) {
        Add-Ref05Assignment -PrincipalId $p -RoleId $DELEGATION_ADMIN_ROLE_ID -Scope $LEGAL_ENTITY -Label "legal entity (delegation administrator)"
    }
    # DELEGATION_ADMINISTER is an iam.* action (iam.delegation.grant), so each assignment waits for a checker.
    Approve-PendingAssignments -Principals $daMissing
}
Write-Host "Verifying delegation administrators (DA-3):" -ForegroundColor Cyan
foreach ($p in $DELEGATION_ADMIN_PRINCIPALS) {
    $outcome = (Invoke-Authz -Path "/v1/authorize" -Body @{ principal_id = $p; legal_entity_id = $LEGAL_ENTITY; action_type = "DELEGATION_ADMINISTER" }).body.decision_outcome
    if ($outcome -ne "GRANTED") {
        $failed += "DELEGATION_ADMINISTER ($p on $LEGAL_ENTITY)"
        Write-Host ("     {0,-38} DELEGATION_ADMINISTER -> {1}" -f $p, $outcome) -ForegroundColor Red
    } else {
        Write-Host ("     {0,-38} DELEGATION_ADMINISTER -> GRANTED" -f $p) -ForegroundColor Green
    }
}
# Nobody else: hr.director@ is the delegate in the e2e and must not administer delegations.
$outcome = (Invoke-Authz -Path "/v1/authorize" -Body @{
    principal_id = "77777777-7777-7777-7777-777777777777"; legal_entity_id = $LEGAL_ENTITY; action_type = "DELEGATION_ADMINISTER"
}).body.decision_outcome
if ($outcome -eq "GRANTED") {
    $failed += "hr.director@ unexpectedly holds DELEGATION_ADMINISTER"
    Write-Host "     hr.director@ holds DELEGATION_ADMINISTER -- too broad" -ForegroundColor Red
} else {
    Write-Host "     hr.director@ does not hold DELEGATION_ADMINISTER ($outcome)" -ForegroundColor Green
}

# Workflow requester (30 Dec 2026; the user's go-ahead). cfo@ is the demo requester
# (e2e-my-work, the console walks) on the demo legal entity, but holds WORKFLOW_FULL on
# the platform scope only, so withdrawing their own request on 2222 was refused
# (workflow-svc: the initiator cancels under WORKFLOW_CANCEL). This narrow role gives
# WORKFLOW_CANCEL alone; workflow-svc still refuses cancelling anyone else's workflow
# without WORKFLOW_ADMINISTER, so cfo@ can withdraw only what cfo@ started.
$WORKFLOW_REQUESTER_ROLE_ID = "5eed0000-0000-4000-8000-00000000a060"
$CFO_ID = "55555555-5555-5555-5555-555555555555"
$probe = Invoke-Authz -Path "/v1/authorize" -Body @{ principal_id = $CFO_ID; legal_entity_id = $LEGAL_ENTITY; action_type = "WORKFLOW_CANCEL" }
if ($probe.body.decision_outcome -eq "GRANTED") {
    Write-Host "WORKFLOW_REQUESTER: cfo@ already holds WORKFLOW_CANCEL on the demo entity" -ForegroundColor Green
} else {
    Write-Host "role WORKFLOW_REQUESTER" -NoNewline
    try {
        $role = Invoke-Authz -Actor $SEED_ADMIN_ID -Path "/v1/admin/roles" -Body @{
            role_id                 = $WORKFLOW_REQUESTER_ROLE_ID
            tenant_id               = $TENANT_ID
            role_code               = "WORKFLOW_REQUESTER"
            role_name               = "Workflow requester (withdraws their own requests)"
            role_scope_type         = "LEGAL_ENTITY"
            created_by_principal_id = $SEED_ADMIN_ID
        }
        Write-Host "  -> $($role.status)"
    } catch {
        Write-Host "  -> already exists, or could not be created; continuing to the bundle" -ForegroundColor DarkGray
    }
    try {
        $bundle = Invoke-Authz -Actor $SEED_ADMIN_ID -Path "/v1/admin/roles/$WORKFLOW_REQUESTER_ROLE_ID/permission-bundles" -Body @{
            bundle_code       = "WORKFLOW_REQUESTER"
            permitted_actions = @("WORKFLOW_CANCEL")
        }
        Write-Host "bundle WORKFLOW_REQUESTER  -> $($bundle.status) [$($bundle.body.permitted_actions -join ', ')]"
    } catch {
        Write-Host "bundle WORKFLOW_REQUESTER  -> already exists" -ForegroundColor DarkGray
    }
    Add-Ref05Assignment -PrincipalId $CFO_ID -RoleId $WORKFLOW_REQUESTER_ROLE_ID -Scope $LEGAL_ENTITY -Label "legal entity (workflow requester)"
    Approve-PendingAssignments -Principals @($CFO_ID)
}
Write-Host "Verifying workflow requester:" -ForegroundColor Cyan
$outcome = (Invoke-Authz -Path "/v1/authorize" -Body @{ principal_id = $CFO_ID; legal_entity_id = $LEGAL_ENTITY; action_type = "WORKFLOW_CANCEL" }).body.decision_outcome
if ($outcome -ne "GRANTED") {
    $failed += "WORKFLOW_CANCEL ($CFO_ID on $LEGAL_ENTITY)"
    Write-Host "     cfo@ WORKFLOW_CANCEL -> $outcome" -ForegroundColor Red
} else {
    Write-Host "     cfo@ WORKFLOW_CANCEL -> GRANTED" -ForegroundColor Green
}
# Narrow: no administrative cancel, no approving.
foreach ($action in @("WORKFLOW_ADMINISTER", "WORKFLOW_APPROVE")) {
    $outcome = (Invoke-Authz -Path "/v1/authorize" -Body @{ principal_id = $CFO_ID; legal_entity_id = $LEGAL_ENTITY; action_type = $action }).body.decision_outcome
    if ($outcome -eq "GRANTED") {
        $failed += "cfo@ unexpectedly holds $action on $LEGAL_ENTITY"
        Write-Host "     cfo@ holds $action -- too broad" -ForegroundColor Red
    } else {
        Write-Host "     cfo@ does not hold $action ($outcome)" -ForegroundColor Green
    }
}

# IC-15: identity-context-svc provisioning operator must hold ROLE_MANAGE on the
# demo legal entity (migration 000061 provisions it in every tenant).
Write-Host "Verifying identity-context-svc provisioning operator (IC-15):" -ForegroundColor Cyan
$probe = Invoke-Authz -Path "/v1/authorize" -Body @{
    principal_id = $IDENTITY_SERVICE_ID; legal_entity_id = $LEGAL_ENTITY; action_type = "ROLE_MANAGE"
}
if ($probe.body.decision_outcome -ne "GRANTED") {
    $failed += "ROLE_MANAGE ($IDENTITY_SERVICE_ID on $LEGAL_ENTITY)"
    Write-Host ("     {0,-28} {1,-28} -> {2}" -f $IDENTITY_SERVICE_ID, "ROLE_MANAGE", $probe.body.decision_outcome) -ForegroundColor Red
} else {
    Write-Host ("     {0,-28} {1,-28} -> GRANTED" -f $IDENTITY_SERVICE_ID, "ROLE_MANAGE") -ForegroundColor Green
}

if ($failed.Count -gt 0) {
    throw "Seed completed but these are still not GRANTED: $($failed -join ', '). The console's writes will be refused."
}

Write-Host ""
Write-Host "Done. The console can write to all $($BUNDLES.Count) wired services." -ForegroundColor Green