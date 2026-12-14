package domain

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLiabilityWaiver_AllowListIsExplicitAndConservative(t *testing.T) {
	assert.Equal(t, []string{ExcEmployerNotComputed}, WaivableLiabilityExceptionCodes())
	assert.True(t, LiabilityExceptionWaivable(ExcEmployerNotComputed))
	for _, code := range []string{ExcUnmappedClass, ExcClassConflict, ExcMissingExpected, ExcAuthorityInvalid, ExcGLMismatch, "", "SOMETHING_ELSE"} {
		assert.False(t, LiabilityExceptionWaivable(code), code)
	}
}

// The database CHECK (wfp_exc_waivable) must name exactly the domain allow-list.
func TestLiabilityWaiver_MigrationAllowListMatchesTheDomain(t *testing.T) {
	sql, err := os.ReadFile(filepath.Join("..", "..", "deployments", "migrations", "000016_wfp_liability_exception_waiver.up.sql"))
	require.NoError(t, err)
	var line string
	for _, l := range strings.Split(string(sql), "\n") {
		if strings.Contains(l, "wfp_exc_waivable CHECK") {
			line = l
		}
	}
	require.NotEmpty(t, line)
	for _, code := range WaivableLiabilityExceptionCodes() {
		assert.Contains(t, line, "'"+code+"'")
	}
	assert.Equal(t, len(WaivableLiabilityExceptionCodes()), strings.Count(line, "'")/2-1, "one quoted code per allowed code (plus 'WAIVED')")
}

func TestLiabilityWaiver_DecisionOrderAndSeparationOfDuties(t *testing.T) {
	open := func(code string) *LiabilityException {
		return &LiabilityException{Code: code, State: ExcOpen}
	}
	assert.NoError(t, CheckLiabilityExceptionWaiver(open(ExcEmployerNotComputed), "maker", "receiver", "checker"))

	assert.ErrorIs(t, CheckLiabilityExceptionWaiver(open(ExcEmployerNotComputed), "maker", "receiver", "maker"), ErrLiabilityWaiverSoD)
	assert.ErrorIs(t, CheckLiabilityExceptionWaiver(open(ExcEmployerNotComputed), "maker", "receiver", "receiver"), ErrLiabilityWaiverSoD)
	assert.ErrorIs(t, CheckLiabilityExceptionWaiver(open(ExcEmployerNotComputed), "", "receiver", "checker"), ErrLiabilityWaiverRaiserUnknown)
	assert.ErrorIs(t, CheckLiabilityExceptionWaiver(open(ExcEmployerNotComputed), "maker", " ", "checker"), ErrLiabilityWaiverRaiserUnknown)

	assert.ErrorIs(t, CheckLiabilityExceptionWaiver(open(ExcGLMismatch), "maker", "receiver", "checker"), ErrLiabilityExceptionNotWaivable)
	assert.ErrorIs(t, CheckLiabilityExceptionWaiver(open(ExcMissingExpected), "maker", "receiver", "maker"), ErrLiabilityExceptionNotWaivable,
		"the code is refused before duties are looked at")

	for _, st := range []string{ExcResolved, ExcWaived} {
		e := open(ExcEmployerNotComputed)
		e.State = st
		assert.ErrorIs(t, CheckLiabilityExceptionWaiver(e, "maker", "receiver", "checker"), ErrLiabilityExceptionClosed, st)
	}
}

func TestLiabilityWaiver_RequestNeedsReasonAndEvidence(t *testing.T) {
	assert.NoError(t, WaiveLiabilityExceptionRequest{Reason: "r", EvidenceRef: "e"}.Validate())
	assert.Error(t, WaiveLiabilityExceptionRequest{Reason: " ", EvidenceRef: "e"}.Validate())
	assert.Error(t, WaiveLiabilityExceptionRequest{Reason: "r", EvidenceRef: ""}.Validate())
	assert.Error(t, WaiveLiabilityExceptionRequest{Reason: strings.Repeat("x", 2001), EvidenceRef: "e"}.Validate())
}
