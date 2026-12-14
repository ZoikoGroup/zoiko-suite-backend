package handler_test

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"zoiko.io/payroll-run-svc/internal/domain"
	"zoiko.io/payroll-run-svc/internal/store"
)

// The stub's waiver applies the same domain decision the store applies under its row lock,
// and builds the outbox events through the handler's builder, so these tests cover the
// mapping of every refusal and the event the handler asks for.

func (s *stubLiabStore) GetLiabilityException(_ context.Context, id string) (*domain.LiabilityException, error) {
	if s.exception == nil || s.exception.ExceptionID != id {
		return nil, domain.ErrLiabilityExceptionNotFound
	}
	e := *s.exception
	return &e, nil
}

func (s *stubLiabStore) WaiveLiabilityException(_ context.Context, id, actor, reason, evidenceRef string, mk store.LiabilityEventBuilder) (*domain.LiabilityException, error) {
	s.waiveCalls++
	if s.err != nil {
		return nil, s.err
	}
	if s.exception == nil || s.exception.ExceptionID != id {
		return nil, domain.ErrLiabilityExceptionNotFound
	}
	if err := domain.CheckLiabilityExceptionWaiver(s.exception, s.excRaisedBy, s.excReceivedBy, actor); err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	out := *s.exception
	waived, res := domain.ExcWaived, "WAIVED"
	out.State, out.Resolution, out.ResolvedAt = waived, &res, &now
	out.WaivedBy, out.WaivedAt, out.WaiverReason, out.WaiverEvidenceRef = &actor, &now, &reason, &evidenceRef
	evs, err := mk(store.LiabilityChange{Kind: "EXCEPTION_WAIVED", Exception: &out})
	if err != nil {
		return nil, err
	}
	s.waiveEvents = evs
	return &out, nil
}

func waiverFixture(code string) *stubLiabStore {
	st := liabFixture()
	raiser := "p-recognizer"
	st.exception = &domain.LiabilityException{
		ExceptionID: uuid.NewString(), TenantID: "tenant-abc", LegalEntityID: "le-OF-EXCEPTION", ResultID: uuid.NewString(),
		Code: code, SubjectKey: "RESULT", Detail: "d", State: domain.ExcOpen, RaisedBy: &raiser,
	}
	st.excRaisedBy, st.excReceivedBy = raiser, "p-receiver"
	return st
}

func waivePath(st *stubLiabStore) string {
	return liabBase + "/exceptions/" + st.exception.ExceptionID + "/waive"
}

func waiveBody() map[string]any {
	return map[string]any{"reason": "employer liabilities are filed by the bureau", "evidence_ref": "TICKET-123"}
}

func TestWFP06Waiver_SuccessWaivesWithEvidenceAndEmitsTheEvent(t *testing.T) {
	st := waiverFixture(domain.ExcEmployerNotComputed)
	az := &entityAuthZ{}
	r := newLiabRouter(st, az, &stubAuthorities{}, &stubBanking{})

	rr := accDo(r, "POST", waivePath(st), waiveBody(), "p-checker", "X-Legal-Entity-Id", "le-CALLER-CHOSE")
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	var got domain.LiabilityException
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &got))
	assert.Equal(t, domain.ExcWaived, got.State)
	require.NotNil(t, got.WaivedBy)
	assert.Equal(t, "p-checker", *got.WaivedBy)
	require.NotNil(t, got.WaiverEvidenceRef)
	assert.Equal(t, "TICKET-123", *got.WaiverEvidenceRef)
	require.NotNil(t, got.WaiverReason)
	assert.Equal(t, "employer liabilities are filed by the bureau", *got.WaiverReason)

	assert.Equal(t, []string{"le-OF-EXCEPTION"}, az.entities, "authorized against the exception's own entity")
	assert.Equal(t, []string{"WFP_LIABILITY_EXCEPTION_WAIVE"}, az.actions)

	require.Len(t, st.waiveEvents, 1)
	ev := st.waiveEvents[0]
	assert.Equal(t, domain.EventPayrollLiabilityExceptionWaived, ev.EventType)
	assert.True(t, domain.EventCatalogue[ev.EventType])
	assert.Equal(t, st.exception.ResultID, ev.ObjectID)
	var env map[string]any
	require.NoError(t, json.Unmarshal(ev.Payload, &env))
	assert.Equal(t, "p-checker", env["actor_id"])
	payload, _ := env["payload"].(map[string]any)
	require.NotNil(t, payload)
	assert.Equal(t, st.exception.ExceptionID, payload["exception_id"])
	assert.Equal(t, "TICKET-123", payload["waiver_evidence_ref"])
	assert.NotContains(t, payload, "amount", "the waiver event carries no amount")
}

func TestWFP06Waiver_IdentityAuthorizationAndNotFound(t *testing.T) {
	st := waiverFixture(domain.ExcEmployerNotComputed)
	r := newLiabRouter(st, &stubAuthZ{}, &stubAuthorities{}, &stubBanking{})
	assert.Equal(t, http.StatusUnauthorized, accDo(r, "POST", waivePath(st), waiveBody(), "").Code)

	denied := newLiabRouter(st, &stubAuthZ{err: domain.ErrAuthorizationDenied}, &stubAuthorities{}, &stubBanking{})
	rr := accDo(denied, "POST", waivePath(st), waiveBody(), "p-checker")
	assert.Equal(t, http.StatusForbidden, rr.Code)
	assert.Equal(t, "forbidden", accCode(t, rr))
	down := newLiabRouter(st, &stubAuthZ{err: domain.ErrAuthzServiceUnavailable}, &stubAuthorities{}, &stubBanking{})
	assert.Equal(t, http.StatusServiceUnavailable, accDo(down, "POST", waivePath(st), waiveBody(), "p-checker").Code, "fail closed")
	assert.Zero(t, st.waiveCalls, "nothing reaches the store without identity and authorization")

	rr = accDo(r, "POST", liabBase+"/exceptions/"+uuid.NewString()+"/waive", waiveBody(), "p-checker")
	assert.Equal(t, http.StatusNotFound, rr.Code)
	assert.Equal(t, "not_found", accCode(t, rr))

	rr = accDo(r, "POST", liabBase+"/exceptions/not-a-uuid/waive", waiveBody(), "p-checker")
	assert.Equal(t, http.StatusBadRequest, rr.Code)
}

func TestWFP06Waiver_SeparationOfDuties(t *testing.T) {
	for name, principal := range map[string]string{"raiser": "p-recognizer", "receiver": "p-receiver"} {
		st := waiverFixture(domain.ExcEmployerNotComputed)
		r := newLiabRouter(st, &stubAuthZ{}, &stubAuthorities{}, &stubBanking{})
		rr := accDo(r, "POST", waivePath(st), waiveBody(), principal)
		assert.Equal(t, http.StatusForbidden, rr.Code, name)
		assert.Equal(t, "SOD_VIOLATION", accCode(t, rr), name)
		assert.Empty(t, st.waiveEvents, name)
	}

	// A raiser that cannot be established is a refusal, not a pass.
	st := waiverFixture(domain.ExcEmployerNotComputed)
	st.excRaisedBy = ""
	rr := accDo(newLiabRouter(st, &stubAuthZ{}, &stubAuthorities{}, &stubBanking{}), "POST", waivePath(st), waiveBody(), "p-checker")
	assert.Equal(t, http.StatusForbidden, rr.Code)
	assert.Equal(t, "SOD_VIOLATION", accCode(t, rr))
}

func TestWFP06Waiver_RefusesNonWaivableCodesAndClosedExceptions(t *testing.T) {
	for _, code := range []string{domain.ExcGLMismatch, domain.ExcUnmappedClass, domain.ExcClassConflict, domain.ExcMissingExpected, domain.ExcAuthorityInvalid} {
		st := waiverFixture(code)
		rr := accDo(newLiabRouter(st, &stubAuthZ{}, &stubAuthorities{}, &stubBanking{}), "POST", waivePath(st), waiveBody(), "p-checker")
		assert.Equal(t, http.StatusUnprocessableEntity, rr.Code, code)
		assert.Equal(t, "NOT_WAIVABLE", accCode(t, rr), code)
	}
	for _, state := range []string{domain.ExcResolved, domain.ExcWaived} {
		st := waiverFixture(domain.ExcEmployerNotComputed)
		st.exception.State = state
		rr := accDo(newLiabRouter(st, &stubAuthZ{}, &stubAuthorities{}, &stubBanking{}), "POST", waivePath(st), waiveBody(), "p-checker")
		assert.Equal(t, http.StatusConflict, rr.Code, state)
		assert.Equal(t, "INVALID_STATE", accCode(t, rr), state)
	}
	// The result behind the exception is no longer ACCEPTED (store refusal).
	st := waiverFixture(domain.ExcEmployerNotComputed)
	st.err = domain.ErrLiabilityResultNotActive
	rr := accDo(newLiabRouter(st, &stubAuthZ{}, &stubAuthorities{}, &stubBanking{}), "POST", waivePath(st), waiveBody(), "p-checker")
	assert.Equal(t, http.StatusConflict, rr.Code)
}

func TestWFP06Waiver_BodyIsStrictAndNeedsReasonAndEvidence(t *testing.T) {
	st := waiverFixture(domain.ExcEmployerNotComputed)
	r := newLiabRouter(st, &stubAuthZ{}, &stubAuthorities{}, &stubBanking{})
	for name, body := range map[string]map[string]any{
		"no reason":      {"evidence_ref": "T-1"},
		"blank reason":   {"reason": "  ", "evidence_ref": "T-1"},
		"no evidence":    {"reason": "r"},
		"blank evidence": {"reason": "r", "evidence_ref": " "},
	} {
		rr := accDo(r, "POST", waivePath(st), body, "p-checker")
		assert.Equal(t, http.StatusBadRequest, rr.Code, name)
		assert.Equal(t, "missing_fields", accCode(t, rr), name)
	}
	forged := waiveBody()
	forged["waived_by"] = "someone-else"
	rr := accDo(r, "POST", waivePath(st), forged, "p-checker")
	assert.Equal(t, http.StatusBadRequest, rr.Code)
	assert.Equal(t, "invalid_json", accCode(t, rr), "unknown fields are rejected")
	assert.Zero(t, st.waiveCalls)
}
