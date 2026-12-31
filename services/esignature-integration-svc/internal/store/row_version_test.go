package store_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/require"

	"zoiko.io/esignature-integration-svc/internal/domain"
	"zoiko.io/esignature-integration-svc/internal/store"
)

func conflictOf(t *testing.T, err error) *domain.VersionConflictError {
	t.Helper()
	var vc *domain.VersionConflictError
	require.True(t, errors.As(err, &vc), "expected a version conflict, got %v", err)
	require.True(t, errors.Is(err, domain.ErrVersionConflict))
	return vc
}

func TestRowVersion_EnvelopeStatus_MatchMismatchAbsent(t *testing.T) {
	g := newGov(t)
	ctx := tctx("tenant-a")
	env := createTestEnvelope(t, g.es, ctx, "rv-status") // SENT
	require.EqualValues(t, 1, env.RowVersion)

	got, err := g.es.GetEnvelopeByID(ctx, env.EnvelopeID)
	require.NoError(t, err)
	require.EqualValues(t, 1, got.RowVersion)

	// mismatch: 409 with the current row_version, nothing changed
	_, err = g.es.UpdateEnvelopeStatus(store.WithExpectedVersion(ctx, 7), env.EnvelopeID, &domain.UpdateStatusRequest{Status: domain.EnvelopeDelivered})
	vc := conflictOf(t, err)
	require.EqualValues(t, 1, vc.Current)
	require.EqualValues(t, 7, vc.Expected)
	got, _ = g.es.GetEnvelopeByID(ctx, env.EnvelopeID)
	require.Equal(t, domain.EnvelopeSent, got.Status)
	require.EqualValues(t, 1, got.RowVersion)

	// match: applies and the new row_version is returned
	upd, err := g.es.UpdateEnvelopeStatus(store.WithExpectedVersion(ctx, 1), env.EnvelopeID, &domain.UpdateStatusRequest{Status: domain.EnvelopeDelivered})
	require.NoError(t, err)
	require.Equal(t, domain.EnvelopeDelivered, upd.Status)
	require.EqualValues(t, 2, upd.RowVersion)

	// the old version is now stale
	_, err = g.es.UpdateEnvelopeStatus(store.WithExpectedVersion(ctx, 1), env.EnvelopeID, &domain.UpdateStatusRequest{Status: domain.EnvelopeSigned})
	require.EqualValues(t, 2, conflictOf(t, err).Current)

	// absent: behaves as before
	upd, err = g.es.UpdateEnvelopeStatus(ctx, env.EnvelopeID, &domain.UpdateStatusRequest{Status: domain.EnvelopeSigned})
	require.NoError(t, err)
	require.EqualValues(t, 3, upd.RowVersion)

	// unknown envelope with an expected version is still 404, not a conflict
	_, err = g.es.UpdateEnvelopeStatus(store.WithExpectedVersion(ctx, 1), "00000000-0000-0000-0000-000000000000", &domain.UpdateStatusRequest{Status: domain.EnvelopeSigned})
	require.ErrorIs(t, err, domain.ErrEnvelopeNotFound)
}

func TestRowVersion_Participant_MatchMismatchAbsent(t *testing.T) {
	g := newGov(t)
	ctx := tctx("tenant-a")
	env := g.pendingEnvelope(t, ctx, "rv-part")
	pt, err := g.orch.AddParticipant(ctx, env.EnvelopeID, &domain.AddParticipantRequest{Email: "p@example.com", Name: "P", AddedBy: "adder"})
	require.NoError(t, err)
	require.EqualValues(t, 1, pt.RowVersion)

	_, err = g.orch.MarkParticipantViewed(store.WithExpectedVersion(ctx, 5), pt.ParticipantID)
	require.EqualValues(t, 1, conflictOf(t, err).Current)
	ps, err := g.orch.ListParticipants(ctx, env.EnvelopeID)
	require.NoError(t, err)
	require.Equal(t, domain.ParticipantInvited, ps[0].ParticipantState, "a conflict changes nothing")

	viewed, err := g.orch.MarkParticipantViewed(store.WithExpectedVersion(ctx, 1), pt.ParticipantID)
	require.NoError(t, err)
	require.EqualValues(t, 2, viewed.RowVersion)

	_, err = g.orch.MarkParticipantSigned(store.WithExpectedVersion(ctx, 1), pt.ParticipantID)
	require.EqualValues(t, 2, conflictOf(t, err).Current)
	signed, err := g.orch.MarkParticipantSigned(ctx, pt.ParticipantID) // absent
	require.NoError(t, err)
	require.EqualValues(t, 3, signed.RowVersion)
}

func TestRowVersion_Governance_AndOrchestrationRoutes(t *testing.T) {
	g := newGov(t)
	ctx := tctx("tenant-a")
	env := g.pendingEnvelope(t, ctx, "rv-gov")

	// AddParticipant checks the envelope's version
	_, err := g.orch.AddParticipant(store.WithExpectedVersion(ctx, 9), env.EnvelopeID, &domain.AddParticipantRequest{Email: "a@example.com", Name: "A"})
	require.EqualValues(t, 1, conflictOf(t, err).Current)
	pt, err := g.orch.AddParticipant(store.WithExpectedVersion(ctx, 1), env.EnvelopeID, &domain.AddParticipantRequest{Email: "a@example.com", Name: "A", AddedBy: "adder"})
	require.NoError(t, err)

	// ValidateAuthority checks the participant's version
	_, err = g.gov.ValidateAuthority(store.WithExpectedVersion(ctx, 4), pt.ParticipantID, &domain.ValidateAuthorityRequest{Outcome: "VALIDATED", EvidenceRef: "ev-1"}, "validator")
	require.EqualValues(t, 1, conflictOf(t, err).Current)
	ok, err := g.gov.ValidateAuthority(store.WithExpectedVersion(ctx, 1), pt.ParticipantID, &domain.ValidateAuthorityRequest{Outcome: "VALIDATED", EvidenceRef: "ev-1"}, "validator")
	require.NoError(t, err)
	require.EqualValues(t, 2, ok.RowVersion)

	// BindSignatureProfile
	prof := createActiveProfile(t, g.orch, ctx)
	_, err = g.orch.BindSignatureProfile(store.WithExpectedVersion(ctx, 3), env.EnvelopeID, prof.ProfileID)
	require.EqualValues(t, 1, conflictOf(t, err).Current)
	bound, err := g.orch.BindSignatureProfile(store.WithExpectedVersion(ctx, 1), env.EnvelopeID, prof.ProfileID)
	require.NoError(t, err)
	require.EqualValues(t, 2, bound.RowVersion)

	// A send needs every signer validated, the primary signer included.
	g.clearSigners(t, ctx, env)

	// BeginAttempt (send): mismatch changes nothing and records no attempt
	_, err = g.gov.BeginAttempt(store.WithExpectedVersion(ctx, 1), env.EnvelopeID, domain.AttemptActionSend, "operator", nil)
	require.EqualValues(t, 2, conflictOf(t, err).Current)
	gv, err := g.gov.GetGovernance(ctx, env.EnvelopeID)
	require.NoError(t, err)
	require.Empty(t, gv.SignerSetDigest, "a conflicting send must not bind the signer set")
	plan, err := g.gov.BeginAttempt(store.WithExpectedVersion(ctx, 2), env.EnvelopeID, domain.AttemptActionSend, "operator", nil)
	require.NoError(t, err)
	// FinishAttempt in the same request must not trip over the bump BeginAttempt made.
	out, err := g.gov.FinishAttempt(store.WithExpectedVersion(ctx, 2), plan, domain.AttemptResult{Outcome: domain.AttemptSucceeded, ExternalRef: "ext-rv"}, "operator")
	require.NoError(t, err)
	require.Equal(t, domain.EnvelopeSent, out.Status)
	require.Greater(t, out.RowVersion, int64(2))

	// CheckIntegrity and AmendEnvelope
	_, err = g.gov.CheckIntegrity(store.WithExpectedVersion(ctx, 1), env.EnvelopeID, "", "operator")
	conflictOf(t, err)
	res, err := g.gov.CheckIntegrity(store.WithExpectedVersion(ctx, out.RowVersion), env.EnvelopeID, "", "operator")
	require.NoError(t, err)
	require.Equal(t, "INTACT", res.Result)
	_, err = g.orch.AmendEnvelope(store.WithExpectedVersion(ctx, 1), env.EnvelopeID, &domain.CreateEnvelopeRequest{
		LegalEntityID: "le-a", Provider: "DOCUSIGN", DocumentTitle: "amended", SignerEmail: "s@example.com"}, "operator")
	conflictOf(t, err)
	cur, err := g.es.GetEnvelopeByID(ctx, env.EnvelopeID)
	require.NoError(t, err)
	require.Equal(t, domain.EnvelopeSent, cur.Status, "a conflicting amend voids nothing")
	_, err = g.orch.AmendEnvelope(store.WithExpectedVersion(ctx, cur.RowVersion), env.EnvelopeID, &domain.CreateEnvelopeRequest{
		LegalEntityID: "le-a", Provider: "DOCUSIGN", DocumentTitle: "amended", SignerEmail: "s@example.com"}, "operator")
	require.NoError(t, err)
}

func TestRowVersion_MigrationRoundTrip_AndRLS(t *testing.T) {
	admin := openAdminPool(t) // applies every migration, including 007
	ctx := context.Background()
	_, thisFile, _, _ := runtime.Caller(0)
	dir := filepath.Join(filepath.Dir(thisFile), "../../deployments/migrations")
	read := func(name string) string {
		b, err := os.ReadFile(filepath.Join(dir, name))
		require.NoError(t, err)
		return string(b)
	}
	hasCol := func(table string) bool {
		var n int
		require.NoError(t, admin.QueryRow(ctx, `SELECT count(*) FROM information_schema.columns WHERE table_name = $1 AND column_name = 'row_version'`, table).Scan(&n))
		return n == 1
	}
	require.True(t, hasCol("signature_envelopes"))
	require.True(t, hasCol("participants"))

	_, err := admin.Exec(ctx, read("007_row_version.down.sql"))
	require.NoError(t, err)
	require.False(t, hasCol("signature_envelopes"))
	require.False(t, hasCol("participants"))
	var trg int
	require.NoError(t, admin.QueryRow(ctx, `SELECT count(*) FROM pg_trigger WHERE tgname LIKE 'trg_%_row_version'`).Scan(&trg))
	require.Equal(t, 0, trg)
	// the state-machine triggers survive the down
	require.NoError(t, admin.QueryRow(ctx, `SELECT count(*) FROM pg_trigger WHERE tgname IN ('trg_reject_signature_envelope_invalid_transition','trg_reject_participant_invalid_transition')`).Scan(&trg))
	require.Equal(t, 2, trg)

	_, err = admin.Exec(ctx, read("007_row_version.up.sql"))
	require.NoError(t, err)
	require.True(t, hasCol("signature_envelopes"))
	require.True(t, hasCol("participants"))

	// RLS still isolates tenants, and the app role still bumps row_version
	app := appRolePool(t, admin)
	es := store.NewPgStore(app)
	a, b := tctx("tenant-a"), tctx("tenant-b")
	env := createTestEnvelope(t, es, a, "rls-rv")
	_, err = es.GetEnvelopeByID(b, env.EnvelopeID)
	require.ErrorIs(t, err, domain.ErrEnvelopeNotFound)
	_, err = es.UpdateEnvelopeStatus(store.WithExpectedVersion(b, 1), env.EnvelopeID, &domain.UpdateStatusRequest{Status: domain.EnvelopeDelivered})
	require.ErrorIs(t, err, domain.ErrEnvelopeNotFound, "another tenant sees 404, never a version_conflict that would leak the row")
	upd, err := es.UpdateEnvelopeStatus(a, env.EnvelopeID, &domain.UpdateStatusRequest{Status: domain.EnvelopeDelivered})
	require.NoError(t, err)
	require.EqualValues(t, 2, upd.RowVersion)
}
