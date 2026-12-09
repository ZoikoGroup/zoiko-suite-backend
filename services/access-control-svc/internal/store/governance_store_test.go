//go:build integration

package store_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"zoiko.io/access-control-svc/internal/domain"
	svcmiddleware "zoiko.io/access-control-svc/internal/middleware"
	"zoiko.io/access-control-svc/internal/store"
)

// Migrations 000008-000012 and the governance store, through the NOBYPASSRLS
// app pool so the policies actually apply.
//
// A tenant of their own: the isolation suite counts tenant A's outbox rows, and
// these tests enqueue events.
const tenantGov = "tenant-gov"

// Fingerprints are SHA-256 hex in production; the column is CHAR(64).
var fp1, fp2 = strings.Repeat("a", 64), strings.Repeat("b", 64)

func TestTaxonomyLookupIsExactAndRated(t *testing.T) {
	cat := store.NewPermissionCatalogue(store.New(appPool))
	got, err := cat.Lookup(svcmiddleware.WithTenant(context.Background(), tenantGov),
		[]string{"payment.release", "Payment.Release", "ROLE_MANAGE", "payment.relase"})
	require.NoError(t, err)
	require.Contains(t, got, "payment.release")
	require.Equal(t, domain.RiskCritical, got["payment.release"].RiskTier)
	require.NotContains(t, got, "Payment.Release", "matching is exact: a near miss grants nothing")
	require.NotContains(t, got, "payment.relase")
	require.True(t, got["ROLE_MANAGE"].Protected, "legacy protected names are flagged")
}

// List reads the same columns as Lookup (permissionColumns, which ends with
// alias_for). It once scanned one destination fewer, and every
// GET /v1/permission-definitions answered 503 taxonomy_unavailable: "number of
// field descriptions must equal number of destinations, got 6 and 5".
func TestTaxonomyListReadsEveryColumn(t *testing.T) {
	cat := store.NewPermissionCatalogue(store.New(appPool))
	ctx := svcmiddleware.WithTenant(context.Background(), tenantGov)

	all, err := cat.List(ctx, "", "")
	require.NoError(t, err)
	require.NotEmpty(t, all)
	byName := map[string]domain.PermissionDefinition{}
	for _, d := range all {
		byName[d.ActionName] = d
	}
	require.Equal(t, domain.RiskCritical, byName["payment.release"].RiskTier)
	require.True(t, byName["ROLE_MANAGE"].Protected, "protected flag survives the list")

	taxonomy, err := cat.List(ctx, "TAXONOMY", "payment.")
	require.NoError(t, err)
	require.NotEmpty(t, taxonomy)
	for _, d := range taxonomy {
		require.Equal(t, "TAXONOMY", d.Naming)
		require.Contains(t, d.ActionName, "payment.")
	}
}

func TestPlatformCataloguesAreNotWritableByTheApp(t *testing.T) {
	ctx := context.Background()
	for _, stmt := range []string{
		`INSERT INTO permission_definitions (action_name, naming) VALUES ('x.y', 'TAXONOMY')`,
		`INSERT INTO role_templates (template_code, template_name, default_intent, role_scope_type) VALUES ('X', 'x', 'x', 'TENANT')`,
	} {
		err := pgx.BeginFunc(ctx, appPool, func(tx pgx.Tx) error {
			_, err := tx.Exec(ctx, stmt)
			return err
		})
		require.Error(t, err, stmt)
	}
}

func TestTemplateVersionsAreImmutableEvenForTheOwner(t *testing.T) {
	_, err := ownerPool.Exec(context.Background(), `UPDATE role_template_versions SET permitted_actions = '{payment.release}' WHERE template_code = 'TREASURY_PREPARER'`)
	require.ErrorContains(t, err, "append-only")
	_, err = ownerPool.Exec(context.Background(), `DELETE FROM role_template_versions WHERE template_code = 'TREASURY_PREPARER'`)
	require.ErrorContains(t, err, "append-only")
}

func TestTemplatesSeedTheArchetypes(t *testing.T) {
	s := store.New(appPool)
	ctx := svcmiddleware.WithTenant(context.Background(), tenantGov)
	list, err := s.ListTemplates(ctx)
	require.NoError(t, err)
	archetypes := 0
	byCode := map[string][]string{}
	for _, tpl := range list {
		byCode[tpl.TemplateCode] = tpl.LatestActions
		if tpl.IsArchetype {
			archetypes++
			// 000021, 000022 and 000023 published versions 2, 3 and 4 of the
			// read-only archetype (governance-platform, accounting-kernel and
			// migration reads); 000050 published version 2 of the IAM access
			// administrator (adds iam.assignment.read). 000067 published
			// version 3 of it (adds iam.role.read, iam.access_review.read) and
			// version 2 of the security access approver (adds
			// iam.assignment.read, iam.role.read). 000069 published version 5
			// of the read-only archetype (the three IAM reads, RG-5) and 000070
			// version 6 (ENTITY_READ, MASTER_DATA_READ, RG-2). Every other
			// archetype is at 1.
			want := 1
			switch tpl.TemplateCode {
			case "VIEWER_AUDITOR_READ_ONLY":
				want = 6
			case "IAM_ACCESS_ADMINISTRATOR":
				want = 3
			case "SECURITY_ACCESS_APPROVER":
				want = 2
			}
			require.Equal(t, want, tpl.LatestVersion, tpl.TemplateCode)
			require.NotEmpty(t, tpl.LatestActions)
		}
	}
	require.Equal(t, 21, archetypes)
	// Governance holds H-1 / H-2 and identity hold S1-B2 (000021): the
	// actions those services check are carried by a template.
	require.Contains(t, byCode["WORKFLOW_APPROVER"], "WORKFLOW_APPROVE")
	require.Contains(t, byCode["WORKFLOW_REQUESTER"], "WORKFLOW_CANCEL")
	require.Contains(t, byCode["WORKFLOW_ADMINISTRATOR"], "WORKFLOW_ADMINISTER")
	require.Contains(t, byCode["IDENTITY_ADMINISTRATOR"], "IDENTITY_PRINCIPAL_STATUS_SET")
	require.Contains(t, byCode["VIEWER_AUDITOR_READ_ONLY"], "WORKFLOW_READ")
	// Maker-checker on support contexts: the operator attaches, a different
	// role approves.
	require.NotContains(t, byCode["IDENTITY_SUPPORT_OPERATOR"], "IDENTITY_SUPPORT_CONTEXT_APPROVE")
	v, err := s.GetTemplateVersion(ctx, "TREASURY_RELEASER", 0)
	require.NoError(t, err)
	require.Equal(t, []string{"payment.read", "payment.release"}, v.PermittedActions)
	_, err = s.GetTemplateVersion(ctx, "TREASURY_RELEASER", 9)
	require.ErrorIs(t, err, domain.ErrTemplateVersionNotFound)
}

// 000022: every action the Global Accounting Kernel checks is registered, the
// maker-checker pairs are split across templates, and the read-only archetype
// reads the kernel.
func TestAccountingKernelActionsAreRegisteredAndSplit(t *testing.T) {
	s := store.New(appPool)
	ctx := svcmiddleware.WithTenant(context.Background(), tenantGov)
	list, err := s.ListTemplates(ctx)
	require.NoError(t, err)
	byCode := map[string][]string{}
	for _, tpl := range list {
		byCode[tpl.TemplateCode] = tpl.LatestActions
	}

	cat := store.NewPermissionCatalogue(store.New(appPool))
	names := []string{"GL_BOOK_MANAGE", "GL_RULE_APPROVE", "GL_PERIOD_SEAL", "GL_PERIOD_REOPEN", "GL_CONSOLIDATION_CERTIFY",
		"GL_ALLOCATION_RUN", "GL_RECON_APPROVE", "GL_SNAPSHOT_SIGN", "GL_RECURRING_GENERATE", "GL_FX_RATE_APPROVE"}
	got, err := cat.Lookup(ctx, names)
	require.NoError(t, err)
	for _, n := range names {
		require.Contains(t, got, n, "registered")
	}
	for _, high := range []string{"GL_RULE_APPROVE", "GL_PERIOD_SEAL", "GL_PERIOD_REOPEN", "GL_CONSOLIDATION_CERTIFY", "GL_RECON_APPROVE", "GL_SNAPSHOT_SIGN"} {
		require.Equal(t, domain.RiskHigh, got[high].RiskTier, high)
	}

	// Maker-checker: the author cannot approve or activate, the preparer cannot
	// certify, the runner cannot accept a difference, the closer cannot reopen.
	for _, pair := range [][2]string{
		{"GL_RULE_AUTHOR", "GL_RULE_APPROVE"}, {"GL_RULE_AUTHOR", "GL_RULE_ACTIVATE"},
		{"GL_CONSOLIDATION_PREPARER", "GL_CONSOLIDATION_CERTIFY"}, {"GL_ALLOCATION_PREPARER", "GL_ALLOCATION_APPROVE"},
		{"GL_RECONCILIATION_ANALYST", "GL_RECON_APPROVE"}, {"GL_PERIOD_CLOSE_OPERATOR", "GL_PERIOD_REOPEN"},
		{"GL_KERNEL_ADMINISTRATOR", "GL_FX_RATE_APPROVE"},
	} {
		require.NotEmpty(t, byCode[pair[0]], pair[0])
		require.NotContains(t, byCode[pair[0]], pair[1], pair[0]+" must not hold "+pair[1])
	}
	require.Contains(t, byCode["GL_RULE_APPROVER"], "GL_RULE_ACTIVATE")
	require.Contains(t, byCode["GL_SUBLEDGER_POSTER"], "GL_EVENT_REGISTER")
	require.Contains(t, byCode["GL_SUBLEDGER_POSTER"], "GL_POSTING_EXECUTE")
	require.Contains(t, byCode["VIEWER_AUDITOR_READ_ONLY"], "GL_CONSOLIDATION_READ")
	require.Contains(t, byCode["VIEWER_AUDITOR_READ_ONLY"], "WORKFLOW_READ", "version 3 keeps what version 2 granted")
	for _, a := range byCode["VIEWER_AUDITOR_READ_ONLY"] {
		require.NotContains(t, a, "MANAGE")
		require.NotContains(t, a, "APPROVE")
	}
}

func TestTemplateRoleCreateAndUpgradeEnqueueTheirEvents(t *testing.T) {
	s := store.New(appPool)
	ctx := svcmiddleware.WithTenant(context.Background(), tenantGov)
	now := time.Now().UTC()
	roleID, cid := uuid.NewString(), uuid.NewString()
	role := &domain.RoleDefinition{RoleDefinitionID: roleID, TenantID: tenantGov, RoleCode: "TPL_" + roleID[:8], RoleName: "t",
		RoleScopeType: "LEGAL_ENTITY", Status: domain.RoleStatusActive, CreatedByPrincipalID: "p", CorrelationID: cid,
		CreatedAt: now, UpdatedAt: now, TemplateCode: "TREASURY_PREPARER", TemplateVersion: 1}
	bundle := &domain.PermissionBundleDef{BundleID: uuid.NewString(), TenantID: tenantGov, RoleDefinitionID: roleID, BundleCode: "TEMPLATE",
		PermittedActions: []string{"payment.create"}, ActiveFlag: true, CorrelationID: cid, CreatedAt: now, UpdatedAt: now,
		TemplateCode: "TREASURY_PREPARER", TemplateVersion: 1}
	created, err := s.CreateTemplateRole(ctx, role, bundle, "p")
	require.NoError(t, err)
	require.True(t, created)

	again := *role
	againBundle := domain.PermissionBundleDef{}
	again.RoleDefinitionID = uuid.NewString()
	created, err = s.CreateTemplateRole(ctx, &again, &againBundle, "p")
	require.NoError(t, err)
	require.False(t, created, "a replay")
	require.Equal(t, roleID, again.RoleDefinitionID)
	require.Equal(t, bundle.BundleID, againBundle.BundleID)

	got, err := s.GetTemplateBundle(ctx, roleID)
	require.NoError(t, err)
	require.Equal(t, "TREASURY_PREPARER", got.TemplateCode)

	_, err = s.UpgradeTemplateRole(ctx, roleID, 1, []string{"payment.create"}, "p")
	require.ErrorIs(t, err, domain.ErrTemplateVersionNotNewer)
	out, err := s.UpgradeTemplateRole(ctx, roleID, 2, []string{"payment.create", "payment.submit"}, "p")
	require.NoError(t, err)
	require.Equal(t, 2, out.Role.TemplateVersion)
	require.Equal(t, []string{"payment.create", "payment.submit"}, out.Bundle.PermittedActions)

	var published, roleUpdated int
	require.NoError(t, ownerPool.QueryRow(context.Background(),
		`SELECT count(*) FILTER (WHERE event_type='iam.role.published'), count(*) FILTER (WHERE event_type='role.updated')
		   FROM event_outbox WHERE aggregate_key = $1`, roleID).Scan(&published, &roleUpdated))
	require.Equal(t, 2, published, "instantiation and upgrade")
	require.GreaterOrEqual(t, roleUpdated, 2)
}

func TestAssignmentRequestsAreTenantIsolatedAndIndependent(t *testing.T) {
	s := store.New(appPool)
	ctxA := svcmiddleware.WithTenant(context.Background(), tenantGov)
	ctxB := svcmiddleware.WithTenant(context.Background(), tenantB)
	roleID := seedRole(t, tenantGov, "ASG_"+uuid.NewString()[:8])
	now := time.Now().UTC()
	a := &domain.AssignmentRequest{RequestID: uuid.NewString(), TenantID: tenantGov, TargetPrincipalID: "subject",
		RoleDefinitionID: roleID, LegalEntityID: uuid.NewString(), EffectiveFrom: now, Justification: "j",
		RiskTier: domain.RiskCritical, ApprovalRequired: true, Status: domain.AssignmentPendingApproval,
		RequestedByPrincipalID: "requester", CorrelationID: uuid.NewString(), CreatedAt: now, UpdatedAt: now}
	created, err := s.CreateAssignmentRequest(ctxA, a, "requester")
	require.NoError(t, err)
	require.True(t, created)

	_, err = s.GetAssignmentRequest(ctxB, a.RequestID)
	require.ErrorIs(t, err, domain.ErrAssignmentNotFound, "another tenant cannot see it")

	_, err = s.DecideAssignmentRequest(ctxA, a.RequestID, domain.AssignmentProvisioned, "subject", "", a.RequestID)
	require.Error(t, err, "the CHECK refuses a self-approval even if the handler did not")
	_, err = s.DecideAssignmentRequest(ctxA, a.RequestID, domain.AssignmentProvisioned, "requester", "", a.RequestID)
	require.Error(t, err, "nor the requester's own approval")

	out, err := s.DecideAssignmentRequest(ctxA, a.RequestID, domain.AssignmentProvisioned, "approver", "ok", a.RequestID)
	require.NoError(t, err)
	require.Equal(t, domain.AssignmentProvisioned, out.Status)
	_, err = s.DecideAssignmentRequest(ctxA, a.RequestID, domain.AssignmentProvisioned, "approver-2", "ok", a.RequestID)
	require.ErrorIs(t, err, domain.ErrAssignmentState, "a second approval finds it no longer pending")

	rev, err := s.RevokeAssignmentRequest(ctxA, a.RequestID, "admin", "left")
	require.NoError(t, err)
	require.Equal(t, domain.AssignmentRevoked, rev.Status)
	var subject string
	require.NoError(t, ownerPool.QueryRow(context.Background(),
		`SELECT payload->'payload'->>'principal_id' FROM event_outbox WHERE event_type='iam.assignment.revoked' AND aggregate_key=$1`,
		a.RequestID).Scan(&subject))
	require.Equal(t, "subject", subject)
}

func TestCampaignCannotCloseOverUnresolvedHighRisk(t *testing.T) {
	s := store.New(appPool)
	ctx := svcmiddleware.WithTenant(context.Background(), tenantGov)
	now := time.Now().UTC()
	c := &domain.ReviewCampaign{CampaignID: uuid.NewString(), TenantID: tenantGov, CampaignName: "c", ReviewType: "PERIODIC",
		LegalEntityID: uuid.NewString(), DefaultReviewerPrincipalID: "rev", Status: domain.CampaignOpen,
		DueAt: now.Add(time.Hour), CreatedByPrincipalID: "admin", CorrelationID: uuid.NewString(), CreatedAt: now, UpdatedAt: now}
	high := domain.ReviewItem{ItemID: uuid.NewString(), AuthzAssignmentID: uuid.NewString(), TargetPrincipalID: "u1",
		RoleDefinitionID: uuid.NewString(), RoleCode: "R", GrantedActions: []string{"payment.release"}, RiskTier: domain.RiskCritical,
		Flags: []string{}, ReviewerPrincipalID: "rev", Status: domain.ReviewItemOpen, CreatedAt: now, UpdatedAt: now}
	std := high
	std.ItemID, std.AuthzAssignmentID, std.RiskTier, std.TargetPrincipalID = uuid.NewString(), uuid.NewString(), domain.RiskStandard, "u2"
	created, err := s.CreateCampaign(ctx, c, []domain.ReviewItem{high, std}, "admin")
	require.NoError(t, err)
	require.True(t, created)

	_, err = s.CompleteCampaign(ctx, c.CampaignID, "admin")
	require.ErrorIs(t, err, domain.ErrUnresolvedHighRisk)

	_, err = s.DecideReviewItem(ctx, c.CampaignID, high.ItemID, domain.DecisionEscalate, "unsure", "rev", false)
	require.NoError(t, err)
	_, err = s.CompleteCampaign(ctx, c.CampaignID, "admin")
	require.ErrorIs(t, err, domain.ErrUnresolvedHighRisk, "an escalated high-risk item still blocks")

	_, err = ownerPool.Exec(context.Background(), `UPDATE access_review_items SET decided_by_principal_id = target_principal_id WHERE item_id = $1`, high.ItemID)
	require.Error(t, err, "the CHECK refuses self-attestation")

	_, err = s.ReassignReviewItem(ctx, c.CampaignID, high.ItemID, "rev2")
	require.NoError(t, err)
	_, err = s.DecideReviewItem(ctx, c.CampaignID, high.ItemID, domain.DecisionKeep, "still needed", "rev2", false)
	require.NoError(t, err)
	done, err := s.CompleteCampaign(ctx, c.CampaignID, "admin")
	require.NoError(t, err)
	require.Equal(t, domain.CampaignCompleted, done.Status)
	require.Equal(t, 1, done.Summary["status_EXPIRED"], "the open STANDARD item is recorded, not dropped")
	_, err = s.DecideReviewItem(ctx, c.CampaignID, std.ItemID, domain.DecisionKeep, "late", "rev", false)
	require.ErrorIs(t, err, domain.ErrCampaignClosed)
}

func TestIdempotencyKeysBindTheFingerprint(t *testing.T) {
	s := store.New(appPool)
	ctx := context.Background()
	key := uuid.NewString()
	rec, err := s.ClaimIdempotencyKey(ctx, tenantGov, "POST /x", key, fp1)
	require.NoError(t, err)
	require.Nil(t, rec)
	require.NoError(t, s.CompleteIdempotencyKey(ctx, tenantGov, "POST /x", key, 201, []byte(`{"a":1}`)))
	rec, err = s.ClaimIdempotencyKey(ctx, tenantGov, "POST /x", key, fp1)
	require.NoError(t, err)
	require.Equal(t, 201, rec.ResponseStatus)
	_, err = s.ClaimIdempotencyKey(ctx, tenantGov, "POST /x", key, fp2)
	require.ErrorIs(t, err, store.ErrIdempotencyFingerprintMismatch)
	rec, err = s.ClaimIdempotencyKey(ctx, tenantB, "POST /x", key, fp2)
	require.NoError(t, err)
	require.Nil(t, rec, "keys are per tenant")
}

// 000023: staging, approving and posting an opening balance are three different people.
func TestMigrationCutoverActionsAreSplitAcrossThreeTemplates(t *testing.T) {
	s := store.New(appPool)
	ctx := svcmiddleware.WithTenant(context.Background(), tenantGov)
	list, err := s.ListTemplates(ctx)
	require.NoError(t, err)
	byCode := map[string][]string{}
	for _, tpl := range list {
		byCode[tpl.TemplateCode] = tpl.LatestActions
	}
	got, err := store.NewPermissionCatalogue(store.New(appPool)).Lookup(ctx, []string{"GL_MIGRATION_APPROVE", "GL_MIGRATION_POST", "GL_MIGRATION_STAGE"})
	require.NoError(t, err)
	require.Equal(t, domain.RiskHigh, got["GL_MIGRATION_APPROVE"].RiskTier)
	require.Equal(t, domain.RiskHigh, got["GL_MIGRATION_POST"].RiskTier)
	require.Contains(t, got, "GL_MIGRATION_STAGE")

	require.Contains(t, byCode["GL_MIGRATION_PREPARER"], "GL_MIGRATION_STAGE")
	require.NotContains(t, byCode["GL_MIGRATION_PREPARER"], "GL_MIGRATION_APPROVE")
	require.NotContains(t, byCode["GL_MIGRATION_PREPARER"], "GL_MIGRATION_POST")
	require.Equal(t, []string{"GL_MIGRATION_APPROVE", "GL_MIGRATION_READ"}, byCode["GL_MIGRATION_AUTHORITY"])
	require.Contains(t, byCode["GL_MIGRATION_POSTER"], "GL_MIGRATION_POST")
	require.NotContains(t, byCode["GL_MIGRATION_POSTER"], "GL_MIGRATION_STAGE")
	require.NotContains(t, byCode["GL_MIGRATION_POSTER"], "GL_MIGRATION_APPROVE")
	require.Contains(t, byCode["VIEWER_AUDITOR_READ_ONLY"], "GL_MIGRATION_READ")
	require.Contains(t, byCode["VIEWER_AUDITOR_READ_ONLY"], "GL_CONSOLIDATION_READ", "version 4 keeps what version 3 granted")
}

// RG-5 (000069): the read-only archetype reads the access catalogue, the
// assignments and the review campaigns, keeps every action of version 4, and
// still holds nothing that writes.
func TestAuditorTemplateReadsTheAccessCatalogue(t *testing.T) {
	s := store.New(appPool)
	ctx := svcmiddleware.WithTenant(context.Background(), tenantGov)
	v5, err := s.GetTemplateVersion(ctx, "VIEWER_AUDITOR_READ_ONLY", 5)
	require.NoError(t, err)
	v4, err := s.GetTemplateVersion(ctx, "VIEWER_AUDITOR_READ_ONLY", 4)
	require.NoError(t, err)
	for _, a := range v4.PermittedActions {
		require.Contains(t, v5.PermittedActions, a, "version 5 keeps what version 4 granted")
	}
	for _, a := range []string{"iam.role.read", "iam.assignment.read", "iam.access_review.read"} {
		require.Contains(t, v5.PermittedActions, a)
		require.NotContains(t, v4.PermittedActions, a, "version 4 is unchanged")
	}
	require.Len(t, v5.PermittedActions, len(v4.PermittedActions)+3)
	for _, a := range v5.PermittedActions {
		for _, w := range []string{"MANAGE", "APPROVE", "grant", "revoke", "approve", "manage", "CREATE", "UPDATE"} {
			require.NotContains(t, a, w, a)
		}
	}
}

// evidenceActions is every action evidence-requirements-svc checks
// (grep -rhoE "EVIDENCE_[A-Z_]+" internal/handler internal/authz there).
var evidenceActions = []string{
	"EVIDENCE_EVALUATE", "EVIDENCE_REQUIREMENT_READ", "EVIDENCE_EVALUATION_READ",
	"EVIDENCE_REQUIREMENT_CREATE", "EVIDENCE_REQUIREMENT_RETIRE",
	"EVIDENCE_REQUEST_CREATE", "EVIDENCE_REQUEST_MANAGE",
	"EVIDENCE_REQUEST_SUBMIT_RESPONSE", "EVIDENCE_REQUEST_EVALUATE",
}

// R5, first half: every action evidence-requirements-svc checks is a
// registered, active permission (000008, 000021), each described as enforced
// by that service (000046 filled the six descriptions 000008 left empty).
func TestR5_EvidenceActionsRegistered(t *testing.T) {
	ctx := svcmiddleware.WithTenant(context.Background(), tenantGov)
	cat := store.NewPermissionCatalogue(store.New(appPool))
	got, err := cat.Lookup(ctx, evidenceActions)
	require.NoError(t, err)
	for _, a := range evidenceActions {
		def, ok := got[a]
		require.True(t, ok, "%s is not registered", a)
		require.Contains(t, def.Description, "evidence-requirements-svc", "%s description", a)
	}
	// 000008 / 000021 registered all nine STANDARD; 000046 changes no tier.
	for _, a := range evidenceActions {
		require.Equal(t, domain.RiskStandard, got[a].RiskTier, a)
	}
}

// R5, second half: every one of those actions is carried by the latest
// version of at least one role template, so a role instantiated from a
// template can grant it.
func TestR5_EvidenceTemplateGrantsEveryAction(t *testing.T) {
	s := store.New(appPool)
	ctx := svcmiddleware.WithTenant(context.Background(), tenantGov)
	list, err := s.ListTemplates(ctx)
	require.NoError(t, err)
	carried := map[string]string{}
	for _, tpl := range list {
		for _, a := range tpl.LatestActions {
			carried[a] = tpl.TemplateCode
		}
	}
	for _, a := range evidenceActions {
		require.NotEmpty(t, carried[a], "%s is in no role template", a)
	}

	byCode := map[string][]string{}
	for _, tpl := range list {
		byCode[tpl.TemplateCode] = tpl.LatestActions
	}
	require.Subset(t, byCode["COMPLIANCE_CATALOGUE_ADMINISTRATOR"],
		[]string{"EVIDENCE_REQUIREMENT_READ", "EVIDENCE_REQUIREMENT_CREATE", "EVIDENCE_REQUIREMENT_RETIRE"})
	require.Subset(t, byCode["EVIDENCE_REQUEST_MANAGER"],
		[]string{"EVIDENCE_REQUEST_CREATE", "EVIDENCE_REQUEST_MANAGE", "EVIDENCE_REQUEST_SUBMIT_RESPONSE",
			"EVIDENCE_REQUEST_EVALUATE", "EVIDENCE_REQUIREMENT_READ", "EVIDENCE_EVALUATION_READ"})
	require.Subset(t, byCode["OBLIGATION_MANAGER"], []string{"EVIDENCE_EVALUATE", "EVIDENCE_REQUEST_EVALUATE"})
	v, err := s.GetTemplateVersion(ctx, "COMPLIANCE_CATALOGUE_ADMINISTRATOR", 2)
	require.NoError(t, err)
	require.Contains(t, v.PermittedActions, "EVIDENCE_REQUIREMENT_RETIRE")
}

// 000047: evidence-manifest-svc's two actions are grantable from a template,
// and every template whose holders evaluate evidence can also read the
// manifest an evaluation offers (evidence-requirements-svc reads it as the
// evaluating principal). The new versions keep everything the old ones had.
func TestR5_EvidenceManifestActionsAreInTemplates(t *testing.T) {
	s := store.New(appPool)
	ctx := svcmiddleware.WithTenant(context.Background(), tenantGov)
	list, err := s.ListTemplates(ctx)
	require.NoError(t, err)
	byCode := map[string][]string{}
	for _, tpl := range list {
		byCode[tpl.TemplateCode] = tpl.LatestActions
	}
	require.ElementsMatch(t, []string{"EVIDENCE_MANIFEST_GENERATE", "EVIDENCE_MANIFEST_READ"}, byCode["EVIDENCE_MANIFEST_MANAGER"])
	require.Contains(t, byCode["EVIDENCE_REQUEST_MANAGER"], "EVIDENCE_MANIFEST_READ")
	require.Contains(t, byCode["OBLIGATION_MANAGER"], "EVIDENCE_MANIFEST_READ")
	require.NotContains(t, byCode["EVIDENCE_REQUEST_MANAGER"], "EVIDENCE_MANIFEST_GENERATE", "evaluating is not generating")

	for _, prev := range []struct {
		code       string
		old, newer int
	}{{"EVIDENCE_REQUEST_MANAGER", 1, 2}, {"OBLIGATION_MANAGER", 2, 3}} {
		o, err := s.GetTemplateVersion(ctx, prev.code, prev.old)
		require.NoError(t, err)
		n, err := s.GetTemplateVersion(ctx, prev.code, prev.newer)
		require.NoError(t, err)
		require.Subset(t, n.PermittedActions, o.PermittedActions, "%s v%d keeps what v%d granted", prev.code, prev.newer, prev.old)
	}
}

// RG-2 (000070): the entity directory and the master data each have a small
// companion template, and the read-only archetype v6 adds both reads to v5.
func TestEntityAndMasterDataReaderTemplates(t *testing.T) {
	s := store.New(appPool)
	ctx := svcmiddleware.WithTenant(context.Background(), tenantGov)
	dir, err := s.GetTemplateVersion(ctx, "ENTITY_DIRECTORY_READER", 0)
	require.NoError(t, err)
	require.Equal(t, []string{"ENTITY_READ"}, dir.PermittedActions)
	md, err := s.GetTemplateVersion(ctx, "MASTER_DATA_READER", 0)
	require.NoError(t, err)
	require.Equal(t, []string{"MASTER_DATA_READ"}, md.PermittedActions)

	v6, err := s.GetTemplateVersion(ctx, "VIEWER_AUDITOR_READ_ONLY", 6)
	require.NoError(t, err)
	v5, err := s.GetTemplateVersion(ctx, "VIEWER_AUDITOR_READ_ONLY", 5)
	require.NoError(t, err)
	for _, a := range v5.PermittedActions {
		require.Contains(t, v6.PermittedActions, a, "version 6 keeps what version 5 granted")
	}
	require.Contains(t, v6.PermittedActions, "ENTITY_READ")
	require.Contains(t, v6.PermittedActions, "MASTER_DATA_READ")
	require.Len(t, v6.PermittedActions, len(v5.PermittedActions)+2)
}
