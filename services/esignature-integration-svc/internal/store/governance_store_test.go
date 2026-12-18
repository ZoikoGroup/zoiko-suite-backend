package store_test

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"zoiko.io/esignature-integration-svc/internal/domain"
	"zoiko.io/esignature-integration-svc/internal/middleware"
	"zoiko.io/esignature-integration-svc/internal/store"
)

// LEG-08 spec closure, against real Postgres as the FORCE-RLS app role.

type govEnv struct {
	gov   *store.PgGovernanceStore
	orch  *store.PgOrchestrationStore
	es    store.Store
	admin *pgxpool.Pool
}

func newGov(t *testing.T) govEnv {
	t.Helper()
	admin := openAdminPool(t)
	app := appRolePool(t, admin)
	return govEnv{gov: store.NewPgGovernanceStore(app), orch: store.NewPgOrchestrationStore(app), es: store.NewPgStore(app), admin: admin}
}

func tctx(tenant string) context.Context { return middleware.WithTenant(context.Background(), tenant) }

// pendingEnvelope is a draft: PENDING, bound to a document digest.
func (g govEnv) pendingEnvelope(t *testing.T, ctx context.Context, title string) *domain.SignatureEnvelope {
	t.Helper()
	env := &domain.SignatureEnvelope{
		LegalEntityID: "le-a", Provider: "DOCUSIGN", DocumentTitle: title, SignerEmail: "primary@example.com",
		SignerName: "Primary", Status: domain.EnvelopePending, ContractID: "ctr-1", DocumentVaultID: "dv-1",
		DocumentHash: sha256Hex("doc-" + title),
	}
	require.NoError(t, g.es.CreateEnvelope(ctx, env))
	return env
}

// clearSigners gives every signer validated authority, the primary signer included, as a send requires. It is
// safe to repeat: the primary is added once and only undecided signers are validated.
func (g govEnv) clearSigners(t *testing.T, ctx context.Context, env *domain.SignatureEnvelope) {
	t.Helper()
	parts, err := g.orch.ListParticipants(ctx, env.EnvelopeID)
	require.NoError(t, err)
	hasPrimary := false
	for i := range parts {
		hasPrimary = hasPrimary || parts[i].Email == env.SignerEmail
		if parts[i].Role == domain.RoleSigner && parts[i].AuthorityStatus == domain.AuthorityNotChecked {
			g.validate(t, ctx, &parts[i])
		}
	}
	if !hasPrimary {
		primary, err := g.orch.AddParticipant(ctx, env.EnvelopeID, &domain.AddParticipantRequest{Email: env.SignerEmail, Name: env.SignerName, AddedBy: "adder"})
		require.NoError(t, err)
		g.validate(t, ctx, primary)
	}
}

// primaryOf is the participant row of the envelope's primary signer.
func (g govEnv) primaryOf(t *testing.T, ctx context.Context, env *domain.SignatureEnvelope) string {
	t.Helper()
	parts, err := g.orch.ListParticipants(ctx, env.EnvelopeID)
	require.NoError(t, err)
	for _, p := range parts {
		if p.Email == env.SignerEmail {
			return p.ParticipantID
		}
	}
	t.Fatal("no primary participant")
	return ""
}

func (g govEnv) validate(t *testing.T, ctx context.Context, pts ...*domain.Participant) {
	t.Helper()
	for _, pt := range pts {
		_, err := g.gov.ValidateAuthority(ctx, pt.ParticipantID, &domain.ValidateAuthorityRequest{Outcome: "VALIDATED", EvidenceRef: "mandate"}, "validator")
		require.NoError(t, err)
	}
}

func (g govEnv) sendOK(t *testing.T, ctx context.Context, env *domain.SignatureEnvelope) *domain.SendPlan {
	t.Helper()
	g.clearSigners(t, ctx, env)
	plan, err := g.gov.BeginAttempt(ctx, env.EnvelopeID, domain.AttemptActionSend, "operator", nil)
	require.NoError(t, err)
	_, err = g.gov.FinishAttempt(ctx, plan, domain.AttemptResult{Outcome: domain.AttemptSucceeded, ExternalRef: "ext-1"}, "operator")
	require.NoError(t, err)
	return plan
}

func TestLEG08_Send_BindsSignerSet_AndLocksIt(t *testing.T) {
	g := newGov(t)
	ctx := tctx("tenant-a")
	env := g.pendingEnvelope(t, ctx, "send-lock")
	_, err := g.orch.AddParticipant(ctx, env.EnvelopeID, &domain.AddParticipantRequest{Email: "w@example.com", Name: "W", Role: "WITNESS", AddedBy: "adder"})
	require.NoError(t, err)

	g.clearSigners(t, ctx, env)
	plan := g.sendOK(t, ctx, env)
	require.Len(t, plan.SignerSetDigest, 64)
	require.Equal(t, 0, plan.AuthorityUnchecked, "only SIGNER participants count; the primary signer is the envelope's own")

	gv, err := g.gov.GetGovernance(ctx, env.EnvelopeID)
	require.NoError(t, err)
	require.Equal(t, plan.SignerSetDigest, gv.SignerSetDigest)
	require.Equal(t, domain.ApprovalNotChecked, gv.ApprovalCheck)
	require.Equal(t, domain.EnvelopeSent, gv.Status)

	_, err = g.orch.AddParticipant(ctx, env.EnvelopeID, &domain.AddParticipantRequest{Email: "late@example.com", Name: "Late"})
	require.ErrorIs(t, err, domain.ErrSignerSetLocked)

	// A second send of a SENT envelope is refused.
	g.clearSigners(t, ctx, env)
	_, err = g.gov.BeginAttempt(ctx, env.EnvelopeID, domain.AttemptActionSend, "operator", nil)
	require.ErrorIs(t, err, domain.ErrEnvelopeNotSendable)

	trail, err := g.gov.ListAudit(ctx, env.EnvelopeID)
	require.NoError(t, err)
	require.GreaterOrEqual(t, len(trail), 2)
	kinds := make([]string, 0, len(trail))
	for _, e := range trail {
		kinds = append(kinds, e.EventType)
	}
	require.Contains(t, kinds, "ATTEMPT_STARTED")
}

func TestLEG08_ProviderTimeout_IsPendingUnknown_AndBlocksResendUntilResolved(t *testing.T) {
	g := newGov(t)
	ctx := tctx("tenant-a")
	env := g.pendingEnvelope(t, ctx, "timeout")

	g.clearSigners(t, ctx, env)
	plan, err := g.gov.BeginAttempt(ctx, env.EnvelopeID, domain.AttemptActionSend, "operator", nil)
	require.NoError(t, err)
	out, err := g.gov.FinishAttempt(ctx, plan, domain.AttemptResult{Outcome: domain.AttemptUnknown, ErrorDetail: "timeout"}, "operator")
	require.NoError(t, err)
	require.Equal(t, domain.EnvelopePendingUnknown, out.Status)

	// No re-send, no void, no replacement while the outcome is unknown.
	g.clearSigners(t, ctx, env)
	_, err = g.gov.BeginAttempt(ctx, env.EnvelopeID, domain.AttemptActionSend, "operator", nil)
	require.ErrorIs(t, err, domain.ErrUnresolvedUnknownOutcome)
	_, err = g.gov.BeginAttempt(ctx, env.EnvelopeID, domain.AttemptActionVoid, "operator", nil)
	require.ErrorIs(t, err, domain.ErrUnresolvedUnknownOutcome)
	_, err = g.gov.BeginAttempt(ctx, env.EnvelopeID, domain.AttemptActionCheckStatus, "operator", nil)
	require.ErrorIs(t, err, domain.ErrEnvelopeNotRefreshable, "no provider reference to ask about")

	// Resolution needs evidence, and a SEND resolved as sent needs the provider reference.
	_, _, err = g.gov.ResolveUnknown(ctx, env.EnvelopeID, &domain.ResolveUnknownRequest{Outcome: "SUCCEEDED"}, "resolver")
	require.ErrorIs(t, err, domain.ErrEvidenceRefRequired)
	_, _, err = g.gov.ResolveUnknown(ctx, env.EnvelopeID, &domain.ResolveUnknownRequest{Outcome: "SUCCEEDED", ProviderResponseRef: "ticket-9"}, "resolver")
	require.ErrorIs(t, err, domain.ErrExternalRefRequired)

	resolved, att, err := g.gov.ResolveUnknown(ctx, env.EnvelopeID,
		&domain.ResolveUnknownRequest{Outcome: "SUCCEEDED", ProviderResponseRef: "ticket-9", ExternalRef: "ext-77"}, "resolver")
	require.NoError(t, err)
	require.Equal(t, domain.EnvelopeSent, resolved.Status, "resolved on the original envelope")
	require.Equal(t, env.EnvelopeID, resolved.EnvelopeID)
	require.Equal(t, "ext-77", resolved.ExternalRef)
	require.Equal(t, domain.AttemptSucceeded, att.Outcome)

	_, _, err = g.gov.ResolveUnknown(ctx, env.EnvelopeID, &domain.ResolveUnknownRequest{Outcome: "FAILED", ProviderResponseRef: "x"}, "resolver")
	require.ErrorIs(t, err, domain.ErrNoUnknownOutcome)
}

func TestLEG08_UnknownSend_ResolvedFailed_ReturnsToPending_AndUnbinds(t *testing.T) {
	g := newGov(t)
	ctx := tctx("tenant-a")
	env := g.pendingEnvelope(t, ctx, "unknown-failed")
	g.clearSigners(t, ctx, env)
	plan, err := g.gov.BeginAttempt(ctx, env.EnvelopeID, domain.AttemptActionSend, "operator", nil)
	require.NoError(t, err)
	_, err = g.gov.FinishAttempt(ctx, plan, domain.AttemptResult{Outcome: domain.AttemptUnknown}, "operator")
	require.NoError(t, err)

	out, _, err := g.gov.ResolveUnknown(ctx, env.EnvelopeID, &domain.ResolveUnknownRequest{Outcome: "FAILED", ProviderResponseRef: "provider-confirms-nothing-sent"}, "resolver")
	require.NoError(t, err)
	require.Equal(t, domain.EnvelopePending, out.Status)
	gv, err := g.gov.GetGovernance(ctx, env.EnvelopeID)
	require.NoError(t, err)
	require.Empty(t, gv.SignerSetDigest, "an unsent envelope is unbound again so the signer set may change")
}

func TestLEG08_DefiniteProviderFailure_LeavesPending_AndUnbinds(t *testing.T) {
	g := newGov(t)
	ctx := tctx("tenant-a")
	env := g.pendingEnvelope(t, ctx, "failed")
	g.clearSigners(t, ctx, env)
	plan, err := g.gov.BeginAttempt(ctx, env.EnvelopeID, domain.AttemptActionSend, "operator", nil)
	require.NoError(t, err)
	out, err := g.gov.FinishAttempt(ctx, plan, domain.AttemptResult{Outcome: domain.AttemptFailed, ErrorDetail: "401 from provider"}, "operator")
	require.NoError(t, err)
	require.Equal(t, domain.EnvelopePending, out.Status)
	_, err = g.orch.AddParticipant(ctx, env.EnvelopeID, &domain.AddParticipantRequest{Email: "x@example.com", Name: "X"})
	require.NoError(t, err)
	// A new attempt is allowed: the earlier one is FAILED, not UNKNOWN.
	g.clearSigners(t, ctx, env)
	_, err = g.gov.BeginAttempt(ctx, env.EnvelopeID, domain.AttemptActionSend, "operator", nil)
	require.NoError(t, err)
}

func TestLEG08_SignerAuthority_SeparateValidator_AndRejectionBlocksSend(t *testing.T) {
	g := newGov(t)
	ctx := tctx("tenant-a")
	env := g.pendingEnvelope(t, ctx, "authority")
	pt, err := g.orch.AddParticipant(ctx, env.EnvelopeID, &domain.AddParticipantRequest{Email: "s2@example.com", Name: "S2", AddedBy: "adder"})
	require.NoError(t, err)
	require.Equal(t, domain.AuthorityNotChecked, pt.AuthorityStatus)

	_, err = g.gov.ValidateAuthority(ctx, pt.ParticipantID, &domain.ValidateAuthorityRequest{Outcome: "VALIDATED", EvidenceRef: "board-minute-3"}, "adder")
	require.ErrorIs(t, err, domain.ErrAuthorityValidatorSameAs)
	_, err = g.gov.ValidateAuthority(ctx, pt.ParticipantID, &domain.ValidateAuthorityRequest{Outcome: "VALIDATED"}, "validator")
	require.ErrorIs(t, err, domain.ErrEvidenceRefRequired)

	_, err = g.gov.BeginAttempt(ctx, env.EnvelopeID, domain.AttemptActionSend, "operator", nil)
	require.ErrorIs(t, err, domain.ErrSignerAuthorityNotValidated, "an unvalidated signer is not sent to")

	got, err := g.gov.ValidateAuthority(ctx, pt.ParticipantID, &domain.ValidateAuthorityRequest{Outcome: "REJECTED", EvidenceRef: "no-signing-authority"}, "validator")
	require.NoError(t, err)
	require.Equal(t, domain.AuthorityRejected, got.AuthorityStatus)
	_, err = g.gov.ValidateAuthority(ctx, pt.ParticipantID, &domain.ValidateAuthorityRequest{Outcome: "VALIDATED", EvidenceRef: "again"}, "validator2")
	require.ErrorIs(t, err, domain.ErrAuthorityAlreadyDecided)

	_, err = g.gov.BeginAttempt(ctx, env.EnvelopeID, domain.AttemptActionSend, "operator", nil)
	require.ErrorIs(t, err, domain.ErrSignerAuthorityRejected)
}

func TestLEG08_WitnessRequiredByProfile(t *testing.T) {
	g := newGov(t)
	ctx := tctx("tenant-a")
	pr, err := g.orch.CreateSignatureProfile(ctx, &domain.CreateSignatureProfileRequest{
		LegalEntityID: "le-a", AssuranceLevel: "QES", Jurisdiction: "EU", IdentityRequirement: "GOV_ID", WitnessRequired: true,
	}, "creator")
	require.NoError(t, err)
	_, err = g.orch.ActivateSignatureProfile(ctx, pr.ProfileID)
	require.NoError(t, err)
	env := g.pendingEnvelope(t, ctx, "witness")
	_, err = g.orch.BindSignatureProfile(ctx, env.EnvelopeID, pr.ProfileID)
	require.NoError(t, err)

	g.clearSigners(t, ctx, env)
	_, err = g.gov.BeginAttempt(ctx, env.EnvelopeID, domain.AttemptActionSend, "operator", nil)
	require.ErrorIs(t, err, domain.ErrWitnessRequired)

	_, err = g.orch.AddParticipant(ctx, env.EnvelopeID, &domain.AddParticipantRequest{Email: "wit@example.com", Name: "Wit", Role: "WITNESS"})
	require.NoError(t, err)
	g.clearSigners(t, ctx, env)
	_, err = g.gov.BeginAttempt(ctx, env.EnvelopeID, domain.AttemptActionSend, "operator", nil)
	require.NoError(t, err)
}

func TestLEG08_Integrity_ChangedSignerSetOrDigest_InvalidatesEnvelope(t *testing.T) {
	g := newGov(t)
	ctx := tctx("tenant-a")

	// Signer set changed behind the API's back (direct write).
	env := g.pendingEnvelope(t, ctx, "integrity-signers")
	g.clearSigners(t, ctx, env)
	g.sendOK(t, ctx, env)
	res, err := g.gov.CheckIntegrity(ctx, env.EnvelopeID, "", "auditor")
	require.NoError(t, err)
	require.Equal(t, "INTACT", res.Result)

	_, err = g.admin.Exec(context.Background(), `INSERT INTO participants (participant_id, tenant_id, envelope_id, email, name, role)
		VALUES ('p-sneak', 'tenant-a', $1, 'substitute@example.com', 'Sub', 'SIGNER')`, env.EnvelopeID)
	require.NoError(t, err)
	res, err = g.gov.CheckIntegrity(ctx, env.EnvelopeID, "", "auditor")
	require.NoError(t, err)
	require.Equal(t, "INVALIDATED", res.Result)
	require.Equal(t, domain.EnvelopeVoided, res.Status)
	require.True(t, res.ProviderVoidRequired, "the provider still holds it; this service does not claim it was voided there")
	gv, err := g.gov.GetGovernance(ctx, env.EnvelopeID)
	require.NoError(t, err)
	require.NotNil(t, gv.InvalidatedAt)
	require.Contains(t, gv.InvalidationReason, "signer set")

	// Document digest changed.
	env2 := g.pendingEnvelope(t, ctx, "integrity-doc")
	g.clearSigners(t, ctx, env2)
	g.sendOK(t, ctx, env2)
	res, err = g.gov.CheckIntegrity(ctx, env2.EnvelopeID, sha256Hex("a different document"), "auditor")
	require.NoError(t, err)
	require.Equal(t, "INVALIDATED", res.Result)
	require.Contains(t, res.Reasons[0], "document digest")

	// Not bound yet: nothing to compare.
	env3 := g.pendingEnvelope(t, ctx, "integrity-unbound")
	res, err = g.gov.CheckIntegrity(ctx, env3.EnvelopeID, "", "auditor")
	require.NoError(t, err)
	require.Equal(t, "NOT_BOUND", res.Result)
}

func TestLEG08_ParticipantOutcome_DeclinedAndCompleted(t *testing.T) {
	g := newGov(t)
	ctx := tctx("tenant-a")

	env := g.pendingEnvelope(t, ctx, "declined")
	p1, err := g.orch.AddParticipant(ctx, env.EnvelopeID, &domain.AddParticipantRequest{Email: "a@example.com", Name: "A"})
	require.NoError(t, err)
	g.clearSigners(t, ctx, env)
	g.sendOK(t, ctx, env)
	_, err = g.orch.DeclineParticipant(ctx, p1.ParticipantID, "no")
	require.NoError(t, err)
	changed, err := g.gov.ApplyParticipantOutcome(ctx, env.EnvelopeID, "system")
	require.NoError(t, err)
	require.Equal(t, domain.EnvelopeDeclined, changed)

	env2 := g.pendingEnvelope(t, ctx, "completed")
	q1, err := g.orch.AddParticipant(ctx, env2.EnvelopeID, &domain.AddParticipantRequest{Email: "b@example.com", Name: "B"})
	require.NoError(t, err)
	q2, err := g.orch.AddParticipant(ctx, env2.EnvelopeID, &domain.AddParticipantRequest{Email: "c@example.com", Name: "C"})
	require.NoError(t, err)
	g.clearSigners(t, ctx, env2)
	g.sendOK(t, ctx, env2)
	q0 := g.primaryOf(t, ctx, env2)
	for _, id := range []string{q0, q1.ParticipantID, q2.ParticipantID} {
		_, err = g.orch.MarkParticipantViewed(ctx, id)
		require.NoError(t, err)
	}
	_, err = g.orch.MarkParticipantSigned(ctx, q0)
	require.NoError(t, err)
	_, err = g.orch.MarkParticipantSigned(ctx, q1.ParticipantID)
	require.NoError(t, err)
	changed, err = g.gov.ApplyParticipantOutcome(ctx, env2.EnvelopeID, "system")
	require.NoError(t, err)
	require.Empty(t, changed, "one signer still outstanding")
	_, err = g.orch.MarkParticipantSigned(ctx, q2.ParticipantID)
	require.NoError(t, err)
	changed, err = g.gov.ApplyParticipantOutcome(ctx, env2.EnvelopeID, "system")
	require.NoError(t, err)
	require.Equal(t, domain.EnvelopeSigned, changed)

	st, err := g.gov.GetSignerStatus(ctx, env2.EnvelopeID)
	require.NoError(t, err)
	require.Equal(t, 3, st.Signed)
	require.Equal(t, domain.EnvelopeSigned, st.EnvelopeStatus)
}

func TestLEG08_RefreshStatus_AppliesProviderViewForwardOnly(t *testing.T) {
	g := newGov(t)
	ctx := tctx("tenant-a")
	env := g.pendingEnvelope(t, ctx, "refresh")
	pt, err := g.orch.AddParticipant(ctx, env.EnvelopeID, &domain.AddParticipantRequest{Email: "R@Example.com", Name: "R"})
	require.NoError(t, err)
	g.clearSigners(t, ctx, env)
	g.sendOK(t, ctx, env)

	plan, err := g.gov.BeginAttempt(ctx, env.EnvelopeID, domain.AttemptActionCheckStatus, "operator", nil)
	require.NoError(t, err)
	out, err := g.gov.FinishAttempt(ctx, plan, domain.AttemptResult{
		Outcome: domain.AttemptSucceeded, ProviderStatus: "SIGNED",
		Signers: []domain.SignerObservation{{Email: "r@example.com", State: "SIGNED"}, {Email: "primary@example.com", State: "SIGNED"}},
	}, "operator")
	require.NoError(t, err)
	require.Equal(t, domain.EnvelopeSigned, out.Status)
	parts, err := g.orch.ListParticipants(ctx, env.EnvelopeID)
	require.NoError(t, err)
	require.Equal(t, pt.ParticipantID, parts[0].ParticipantID)
	require.Equal(t, domain.ParticipantSigned, parts[0].ParticipantState)

	// Terminal: refresh is no longer possible, and a conflicting provider answer never regresses it.
	_, err = g.gov.BeginAttempt(ctx, env.EnvelopeID, domain.AttemptActionCheckStatus, "operator", nil)
	require.ErrorIs(t, err, domain.ErrEnvelopeNotRefreshable)
}

func TestLEG08_RefreshStatus_ResolvesUnknownSend(t *testing.T) {
	g := newGov(t)
	ctx := tctx("tenant-a")
	env := g.pendingEnvelope(t, ctx, "refresh-unknown")
	// Sent, then a VOID call times out: PENDING_UNKNOWN with a provider reference.
	g.clearSigners(t, ctx, env)
	g.sendOK(t, ctx, env)
	vp, err := g.gov.BeginAttempt(ctx, env.EnvelopeID, domain.AttemptActionVoid, "operator", nil)
	require.NoError(t, err)
	out, err := g.gov.FinishAttempt(ctx, vp, domain.AttemptResult{Outcome: domain.AttemptUnknown}, "operator")
	require.NoError(t, err)
	require.Equal(t, domain.EnvelopePendingUnknown, out.Status)

	cp, err := g.gov.BeginAttempt(ctx, env.EnvelopeID, domain.AttemptActionCheckStatus, "operator", nil)
	require.NoError(t, err)
	out, err = g.gov.FinishAttempt(ctx, cp, domain.AttemptResult{Outcome: domain.AttemptSucceeded, ProviderStatus: "VOIDED"}, "operator")
	require.NoError(t, err)
	require.Equal(t, domain.EnvelopeVoided, out.Status)
	gv, err := g.gov.GetGovernance(ctx, env.EnvelopeID)
	require.NoError(t, err)
	require.Equal(t, 0, gv.UnresolvedUnknownAttempts)
}

func TestLEG08_VoidPending_IsLocalOnly(t *testing.T) {
	g := newGov(t)
	ctx := tctx("tenant-a")
	env := g.pendingEnvelope(t, ctx, "void-local")
	plan, err := g.gov.BeginAttempt(ctx, env.EnvelopeID, domain.AttemptActionVoid, "operator", nil)
	require.NoError(t, err)
	require.True(t, plan.LocalOnly)
	out, err := g.gov.FinishAttempt(ctx, plan, domain.AttemptResult{Reason: "wrong counterparty"}, "operator")
	require.NoError(t, err)
	require.Equal(t, domain.EnvelopeVoided, out.Status)
	attempts, err := g.orch.ListProviderAttempts(ctx, env.EnvelopeID)
	require.NoError(t, err)
	require.Empty(t, attempts, "the provider was never contacted, so no provider attempt exists")
	_, err = g.gov.BeginAttempt(ctx, env.EnvelopeID, domain.AttemptActionVoid, "operator", nil)
	require.ErrorIs(t, err, domain.ErrEnvelopeNotVoidable)
}

// signedEnvelope returns a SIGNED envelope under a profile with the given failure action.
func (g govEnv) signedEnvelope(t *testing.T, ctx context.Context, title, certAction string) *domain.SignatureEnvelope {
	t.Helper()
	pr, err := g.orch.CreateSignatureProfile(ctx, &domain.CreateSignatureProfileRequest{
		LegalEntityID: "le-a", AssuranceLevel: "AES", Jurisdiction: "US", IdentityRequirement: "KBA", CertificateFailureAction: certAction,
	}, "creator")
	require.NoError(t, err)
	_, err = g.orch.ActivateSignatureProfile(ctx, pr.ProfileID)
	require.NoError(t, err)
	env := g.pendingEnvelope(t, ctx, title)
	_, err = g.orch.BindSignatureProfile(ctx, env.EnvelopeID, pr.ProfileID)
	require.NoError(t, err)
	pt, err := g.orch.AddParticipant(ctx, env.EnvelopeID, &domain.AddParticipantRequest{Email: "only@example.com", Name: "Only"})
	require.NoError(t, err)
	g.clearSigners(t, ctx, env)
	g.sendOK(t, ctx, env)
	_, err = g.orch.MarkParticipantViewed(ctx, pt.ParticipantID)
	require.NoError(t, err)
	_, err = g.orch.MarkParticipantSigned(ctx, pt.ParticipantID)
	require.NoError(t, err)
	primary := g.primaryOf(t, ctx, env)
	_, err = g.orch.MarkParticipantViewed(ctx, primary)
	require.NoError(t, err)
	_, err = g.orch.MarkParticipantSigned(ctx, primary)
	require.NoError(t, err)
	_, err = g.gov.ApplyParticipantOutcome(ctx, env.EnvelopeID, "system")
	require.NoError(t, err)
	return env
}

func TestLEG08_Certificate_BlockProfile_RefusesSealing(t *testing.T) {
	g := newGov(t)
	ctx := tctx("tenant-a")
	env := g.signedEnvelope(t, ctx, "cert-block", "BLOCK")

	v, err := g.gov.GetCertificateValidation(ctx, env.EnvelopeID)
	require.NoError(t, err)
	require.Equal(t, domain.CertNotChecked, v.Status)
	require.Equal(t, "NONE", v.Effect)

	_, err = g.gov.RecordCertificateValidation(ctx, env.EnvelopeID, &domain.RecordCertificateValidationRequest{Status: "BOGUS", CertificateRef: "c", EvidenceRef: "e", Source: "s"}, "validator")
	require.ErrorIs(t, err, domain.ErrInvalidCertificateStatus)
	_, err = g.gov.RecordCertificateValidation(ctx, env.EnvelopeID, &domain.RecordCertificateValidationRequest{Status: "REVOKED", CertificateRef: "c"}, "validator")
	require.ErrorIs(t, err, domain.ErrEvidenceRefRequired)
	_, err = g.gov.RecordCertificateValidation(ctx, env.EnvelopeID,
		&domain.RecordCertificateValidationRequest{Status: "REVOKED", CertificateRef: "cert-1", EvidenceRef: "crl-2026-12-16", Source: "TSP-OCSP"}, "validator")
	require.NoError(t, err)

	v, err = g.gov.GetCertificateValidation(ctx, env.EnvelopeID)
	require.NoError(t, err)
	require.Equal(t, "BLOCK", v.Effect)

	_, err = g.orch.SealCompletionEvidence(ctx, env.EnvelopeID,
		&domain.SealCompletionEvidenceRequest{CompletionCertificateRef: "cc-1", CompletedArtifactHash: sha256Hex("signed")}, "sealer")
	require.ErrorIs(t, err, domain.ErrCertificateBlocksEvidence)
}

func TestLEG08_VerifySignedArtifact_OutcomesPerProfile(t *testing.T) {
	g := newGov(t)
	ctx := tctx("tenant-a")
	signedHash := sha256Hex("signed-artifact")

	env := g.signedEnvelope(t, ctx, "verify-review", "REVIEW")
	_, err := g.gov.VerifySignedArtifact(ctx, env.EnvelopeID, signedHash, "verifier")
	require.ErrorIs(t, err, domain.ErrNoCompletionEvidence)
	_, err = g.gov.GetSignedArtifact(ctx, env.EnvelopeID)
	require.ErrorIs(t, err, domain.ErrNoCompletionEvidence)

	_, err = g.orch.SealCompletionEvidence(ctx, env.EnvelopeID, &domain.SealCompletionEvidenceRequest{CompletionCertificateRef: "cc-1", CompletedArtifactHash: signedHash}, "sealer")
	require.NoError(t, err)

	v, err := g.gov.VerifySignedArtifact(ctx, env.EnvelopeID, signedHash, "verifier")
	require.NoError(t, err)
	require.Equal(t, "MATCH", v.HashResult)
	require.Equal(t, domain.VerifyVerified, v.Outcome)
	require.Equal(t, domain.CertNotChecked, v.CertificateStatus, "a matching hash does not claim the certificate was checked")

	v, err = g.gov.VerifySignedArtifact(ctx, env.EnvelopeID, sha256Hex("tampered"), "verifier")
	require.NoError(t, err)
	require.Equal(t, domain.VerifyHashMismatch, v.Outcome)

	_, err = g.gov.RecordCertificateValidation(ctx, env.EnvelopeID,
		&domain.RecordCertificateValidationRequest{Status: "EXPIRED", CertificateRef: "cert-1", EvidenceRef: "ocsp-1", Source: "TSP"}, "validator")
	require.NoError(t, err)
	v, err = g.gov.VerifySignedArtifact(ctx, env.EnvelopeID, signedHash, "verifier")
	require.NoError(t, err)
	require.Equal(t, domain.VerifyReviewRequired, v.Outcome, "REVIEW profile sends an expired certificate to review")

	art, err := g.gov.GetSignedArtifact(ctx, env.EnvelopeID)
	require.NoError(t, err)
	require.Equal(t, signedHash, art.Evidence.CompletedArtifactHash)
	require.NotNil(t, art.LatestVerification)
	require.Equal(t, "REVIEW", art.Certificate.Effect)

	// BLOCK profile: sealing is refused after a failure, so seal first, then fail the certificate.
	env2 := g.signedEnvelope(t, ctx, "verify-block", "BLOCK")
	_, err = g.orch.SealCompletionEvidence(ctx, env2.EnvelopeID, &domain.SealCompletionEvidenceRequest{CompletionCertificateRef: "cc-2", CompletedArtifactHash: signedHash}, "sealer")
	require.NoError(t, err)
	_, err = g.gov.RecordCertificateValidation(ctx, env2.EnvelopeID,
		&domain.RecordCertificateValidationRequest{Status: "REVOKED", CertificateRef: "cert-2", EvidenceRef: "crl-1", Source: "TSP"}, "validator")
	require.NoError(t, err)
	v, err = g.gov.VerifySignedArtifact(ctx, env2.EnvelopeID, signedHash, "verifier")
	require.NoError(t, err)
	require.Equal(t, domain.VerifyBlocked, v.Outcome)
}

func TestLEG08_ProfileCertificateAction_ValidatedAndImmutable(t *testing.T) {
	g := newGov(t)
	ctx := tctx("tenant-a")
	_, err := g.orch.CreateSignatureProfile(ctx, &domain.CreateSignatureProfileRequest{
		LegalEntityID: "le-a", AssuranceLevel: "AES", Jurisdiction: "US", IdentityRequirement: "KBA", CertificateFailureAction: "IGNORE",
	}, "creator")
	require.ErrorIs(t, err, domain.ErrInvalidCertificateAction)

	pr, err := g.orch.CreateSignatureProfile(ctx, &domain.CreateSignatureProfileRequest{
		LegalEntityID: "le-a", AssuranceLevel: "AES", Jurisdiction: "US", IdentityRequirement: "KBA",
	}, "creator")
	require.NoError(t, err)
	require.Equal(t, domain.CertActionReview, pr.CertificateFailureAction, "default is REVIEW")
	_, err = g.orch.ActivateSignatureProfile(ctx, pr.ProfileID)
	require.NoError(t, err)
	_, err = g.admin.Exec(context.Background(), `UPDATE signature_profiles SET certificate_failure_action = 'BLOCK' WHERE profile_id = $1`, pr.ProfileID)
	require.Error(t, err, "an ACTIVE profile's failure action is immutable")
}

func TestLEG08_TenantIsolation_AndAppendOnly(t *testing.T) {
	g := newGov(t)
	ctx := tctx("tenant-a")
	env := g.pendingEnvelope(t, ctx, "isolation")
	g.clearSigners(t, ctx, env)
	g.sendOK(t, ctx, env)

	other := tctx("tenant-b")
	_, err := g.gov.ListAudit(other, env.EnvelopeID)
	require.ErrorIs(t, err, domain.ErrEnvelopeNotFound)
	_, err = g.gov.GetGovernance(other, env.EnvelopeID)
	require.ErrorIs(t, err, domain.ErrEnvelopeNotFound)
	_, err = g.gov.BeginAttempt(other, env.EnvelopeID, domain.AttemptActionCheckStatus, "x", nil)
	require.ErrorIs(t, err, domain.ErrEnvelopeNotFound)

	_, err = g.admin.Exec(context.Background(), `UPDATE envelope_audit_events SET actor_id = 'forged' WHERE envelope_id = $1`, env.EnvelopeID)
	require.Error(t, err, "the audit trail is append-only")
	_, err = g.admin.Exec(context.Background(), `DELETE FROM envelope_audit_events WHERE envelope_id = $1`, env.EnvelopeID)
	require.Error(t, err)
}

func TestLEG08_Approval_RecordedOnSend(t *testing.T) {
	g := newGov(t)
	ctx := tctx("tenant-a")
	env := g.pendingEnvelope(t, ctx, "approval")
	ver := 3
	g.clearSigners(t, ctx, env)
	plan, err := g.gov.BeginAttempt(ctx, env.EnvelopeID, domain.AttemptActionSend, "operator",
		&domain.ApprovalCheck{Status: domain.ApprovalVerified, Detail: "contract is APPROVED", Version: &ver})
	require.NoError(t, err)
	_, err = g.gov.FinishAttempt(ctx, plan, domain.AttemptResult{Outcome: domain.AttemptSucceeded, ExternalRef: "ext"}, "operator")
	require.NoError(t, err)
	gv, err := g.gov.GetGovernance(ctx, env.EnvelopeID)
	require.NoError(t, err)
	require.Equal(t, domain.ApprovalVerified, gv.ApprovalCheck)
	require.NotNil(t, gv.ApprovedContractVersion)
	require.Equal(t, 3, *gv.ApprovedContractVersion)
}
