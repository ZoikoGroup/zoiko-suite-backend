package context_test

// Self-service support (11 Dec 2026): a person asks for help for themselves,
// picks a support agent, any eligible approver approves, and the person (or
// the agent) can end it at any time.

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	identityctx "zoiko.io/identity-context-svc/internal/context"
	"zoiko.io/identity-context-svc/internal/domain"
)

const (
	selfTenant = "tenant-a"
	subjectID  = "priya"
	helperID   = "arjun"
)

func everyoneEligible(string) (bool, error) { return true, nil }

func validSelfRequest() identityctx.SelfSupportRequest {
	return identityctx.SelfSupportRequest{
		SupportPrincipalID: helperID,
		ReasonCode:         domain.SupportReasonCustomerTicket,
		Justification:      "My profile details look wrong and I cannot open the payments page.",
		TTLSeconds:         3600,
		CorrelationID:      "corr-self",
	}
}

func requestForSelf(t *testing.T, svc *identityctx.SupportService) *domain.SupportContext {
	t.Helper()
	sc, err := svc.RequestForSelf(context.Background(), selfTenant, subjectID, validSelfRequest(), everyoneEligible)
	require.NoError(t, err)
	return sc
}

func TestSupport_RequestForSelf_SubjectAndRequesterAreCaller(t *testing.T) {
	f := newSupportFixture()
	sc := requestForSelf(t, f.build())

	require.NotNil(t, sc.SubjectPrincipalID)
	assert.Equal(t, subjectID, *sc.SubjectPrincipalID)
	assert.Equal(t, subjectID, sc.RequestedByPrincipalID)
	assert.Equal(t, helperID, sc.SupportPrincipalID)
	assert.Equal(t, "", sc.ApproverPrincipalID, "nobody is named: any eligible approver may approve")
	assert.Equal(t, domain.SupportPendingApproval, sc.ApprovalStatus)
	assert.Equal(t, 3600, sc.RequestedTTLSeconds)
	assert.Contains(t, f.store.contexts, sc.SupportContextID)
	assert.Empty(t, f.store.events, "nothing is announced before approval")
}

func TestSupport_RequestForSelf_HelperMustBeEligible(t *testing.T) {
	f := newSupportFixture()
	notEligible := func(string) (bool, error) { return false, nil }
	_, err := f.build().RequestForSelf(context.Background(), selfTenant, subjectID, validSelfRequest(), notEligible)
	require.ErrorIs(t, err, domain.ErrSupportHelperNotEligible)
	assert.Empty(t, f.store.contexts)

	down := errors.New("authorization unavailable")
	unknown := func(string) (bool, error) { return false, down }
	_, err = f.build().RequestForSelf(context.Background(), selfTenant, subjectID, validSelfRequest(), unknown)
	require.ErrorIs(t, err, down, "an eligibility check that did not run is not one that passed")
	assert.Empty(t, f.store.contexts)
}

func TestSupport_RequestForSelf_HelperNotSelf(t *testing.T) {
	f := newSupportFixture()
	req := validSelfRequest()
	req.SupportPrincipalID = subjectID
	_, err := f.build().RequestForSelf(context.Background(), selfTenant, subjectID, req, everyoneEligible)
	require.ErrorIs(t, err, domain.ErrSupportHelperIsSelf)
	assert.Empty(t, f.store.contexts)
}

func TestSupport_RequestForSelf_ValidatesLikeAnyRequest(t *testing.T) {
	svc := newSupportFixture().build()
	for name, mutate := range map[string]func(*identityctx.SelfSupportRequest){
		"no helper":          func(r *identityctx.SelfSupportRequest) { r.SupportPrincipalID = "" },
		"unknown reason":     func(r *identityctx.SelfSupportRequest) { r.ReasonCode = "BECAUSE" },
		"short description":  func(r *identityctx.SelfSupportRequest) { r.Justification = "help" },
		"window over 4 hours": func(r *identityctx.SelfSupportRequest) { r.TTLSeconds = 5 * 3600 },
	} {
		req := validSelfRequest()
		mutate(&req)
		_, err := svc.RequestForSelf(context.Background(), selfTenant, subjectID, req, everyoneEligible)
		assert.Error(t, err, name)
	}
}

func TestSupport_RequestForSelf_DefaultTicketSR(t *testing.T) {
	sc := requestForSelf(t, newSupportFixture().build())
	assert.True(t, strings.HasPrefix(sc.TicketRef, "SR-"), sc.TicketRef)

	req := validSelfRequest()
	req.TicketRef = "HELP-77"
	sc, err := newSupportFixture().build().RequestForSelf(context.Background(), selfTenant, subjectID, req, everyoneEligible)
	require.NoError(t, err)
	assert.Equal(t, "HELP-77", sc.TicketRef)
}

func TestSupport_OpenApprover_AnyEligibleApproves(t *testing.T) {
	f := newSupportFixture()
	svc := f.build()
	sc := requestForSelf(t, svc)

	approved, err := svc.Approve(context.Background(), sc.SupportContextID, selfTenant, "admin-1", "corr-approve")
	require.NoError(t, err)
	assert.Equal(t, domain.SupportApproved, approved.ApprovalStatus)
	assert.Equal(t, "admin-1", approved.ApproverPrincipalID, "whoever approved is recorded")
	assert.True(t, approved.Live(approved.GrantedAt))
}

func TestSupport_OpenApprover_RequesterOrHelperRefused(t *testing.T) {
	f := newSupportFixture()
	svc := f.build()
	sc := requestForSelf(t, svc)

	for _, who := range []string{subjectID, helperID} {
		_, err := svc.Approve(context.Background(), sc.SupportContextID, selfTenant, who, "corr")
		require.ErrorIs(t, err, domain.ErrSupportSelfApproval, who)
	}
	assert.Equal(t, domain.SupportPendingApproval, f.store.contexts[sc.SupportContextID].ApprovalStatus)
}

func TestSupport_AttachedPayloadNamesRequester(t *testing.T) {
	f := newSupportFixture()
	svc := f.build()
	sc := requestForSelf(t, svc)
	_, err := svc.Approve(context.Background(), sc.SupportContextID, selfTenant, "admin-1", "corr")
	require.NoError(t, err)

	require.Len(t, f.store.events, 1)
	var env struct {
		Payload map[string]any `json:"payload"`
	}
	require.NoError(t, json.Unmarshal(f.store.events[0].Payload, &env))
	data := env.Payload
	assert.Equal(t, subjectID, data["requested_by_principal_id"])
	assert.Equal(t, subjectID, data["subject_principal_id"])
	assert.Equal(t, helperID, data["support_principal_id"])
	assert.Equal(t, "admin-1", data["approver_principal_id"])
}

func TestSupport_SubjectEndsPendingRequest_NotApprovable(t *testing.T) {
	f := newSupportFixture()
	svc := f.build()
	sc := requestForSelf(t, svc)

	require.NoError(t, svc.End(context.Background(), selfTenant, sc.SupportContextID, subjectID, "corr-end"))
	got := f.store.contexts[sc.SupportContextID]
	require.NotNil(t, got.RevokedAt)
	assert.Equal(t, identityctx.SupportEndedBySubject, *got.RevocationReason)

	_, err := svc.Approve(context.Background(), sc.SupportContextID, selfTenant, "admin-1", "corr")
	require.ErrorIs(t, err, domain.ErrSupportContextNotFound, "an ended request cannot be approved")

	require.NoError(t, svc.End(context.Background(), selfTenant, sc.SupportContextID, subjectID, "corr-end-2"), "ending twice is not an error")
}

func TestSupport_HelperEndsGrant(t *testing.T) {
	f := newSupportFixture()
	svc := f.build()
	sc := requestForSelf(t, svc)
	approved, err := svc.Approve(context.Background(), sc.SupportContextID, selfTenant, "admin-1", "corr")
	require.NoError(t, err)

	require.NoError(t, svc.End(context.Background(), selfTenant, sc.SupportContextID, helperID, "corr-end"))
	got := f.store.contexts[sc.SupportContextID]
	assert.Equal(t, identityctx.SupportEndedByHelper, *got.RevocationReason)
	assert.False(t, got.Live(approved.GrantedAt))
}

func TestSupport_StrangerCannotEnd(t *testing.T) {
	f := newSupportFixture()
	svc := f.build()
	sc := requestForSelf(t, svc)

	err := svc.End(context.Background(), selfTenant, sc.SupportContextID, "bob", "corr")
	require.ErrorIs(t, err, domain.ErrSupportContextNotFound, "a stranger learns nothing about the request")
	assert.Nil(t, f.store.contexts[sc.SupportContextID].RevokedAt)
}

func TestSupport_ListMine(t *testing.T) {
	f := newSupportFixture()
	svc := f.build()
	sc := requestForSelf(t, svc)

	for _, who := range []string{subjectID, helperID} {
		rows, err := svc.ListMine(context.Background(), selfTenant, who)
		require.NoError(t, err)
		require.Len(t, rows, 1, who)
		assert.Equal(t, sc.SupportContextID, rows[0].SupportContextID)
	}
	rows, err := svc.ListMine(context.Background(), selfTenant, "bob")
	require.NoError(t, err)
	assert.Empty(t, rows)
}
