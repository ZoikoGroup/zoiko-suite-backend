package store_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"zoiko.io/esignature-integration-svc/internal/domain"
	"zoiko.io/esignature-integration-svc/internal/middleware"
)

// A contract counts as signed only when an envelope bound to it is SIGNED AND
// its completion evidence is sealed. Needs Postgres (see openAdminPool).
func TestContractSignatureStatus_RequiresSignedAndSealed(t *testing.T) {
	os, es, _ := newOrchestrationStores(t)
	ctx := middleware.WithTenant(context.Background(), "tenant-a")

	env := &domain.SignatureEnvelope{
		LegalEntityID: "le-a", Provider: "DOCUSIGN", DocumentTitle: "MSA",
		SignerEmail: "s@example.com", SignerName: "S", Status: string(domain.EnvelopeSent),
		ContractID: "ctr-1", DocumentVaultID: "vault-1", DocumentHash: sha256Hex("unsigned"),
	}
	require.NoError(t, es.CreateEnvelope(ctx, env))

	st, err := os.ContractSignatureStatus(ctx, "le-a", "ctr-1")
	require.NoError(t, err)
	require.False(t, st.Completed)
	require.Len(t, st.Envelopes, 1)
	require.Equal(t, sha256Hex("unsigned"), st.Envelopes[0].DocumentHash)

	_, err = es.UpdateEnvelopeStatus(ctx, env.EnvelopeID, &domain.UpdateStatusRequest{Status: string(domain.EnvelopeDelivered)})
	require.NoError(t, err)
	_, err = es.UpdateEnvelopeStatus(ctx, env.EnvelopeID, &domain.UpdateStatusRequest{Status: string(domain.EnvelopeSigned)})
	require.NoError(t, err)

	// SIGNED without sealed evidence is not completed.
	st, err = os.ContractSignatureStatus(ctx, "le-a", "ctr-1")
	require.NoError(t, err)
	require.False(t, st.Completed)

	_, err = os.SealCompletionEvidence(ctx, env.EnvelopeID, &domain.SealCompletionEvidenceRequest{
		CompletionCertificateRef: "cert", CompletedArtifactHash: sha256Hex("signed"),
	}, "sealer")
	require.NoError(t, err)
	st, err = os.ContractSignatureStatus(ctx, "le-a", "ctr-1")
	require.NoError(t, err)
	require.True(t, st.Completed)
	require.Equal(t, sha256Hex("signed"), st.Envelopes[0].CompletedArtifactHash)

	// Another tenant, another entity, another contract: nothing.
	other := middleware.WithTenant(context.Background(), "tenant-b")
	st, err = os.ContractSignatureStatus(other, "le-a", "ctr-1")
	require.NoError(t, err)
	require.Empty(t, st.Envelopes)
	st, _ = os.ContractSignatureStatus(ctx, "le-other", "ctr-1")
	require.Empty(t, st.Envelopes)
}
