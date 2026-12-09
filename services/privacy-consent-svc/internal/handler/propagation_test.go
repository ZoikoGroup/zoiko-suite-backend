package handler_test

import (
	"context"
	"encoding/json"
	"net/http"
	"sort"
	"testing"
	"time"

	"zoiko.io/privacy-consent-svc/internal/domain"
)

// --- stub store: same rules as the real store ---

func (s *stubStore) propKey(r, sys string) string { return r + "|" + sys }

func (s *stubStore) withdrawalFor(receiptID string) (*domain.WithdrawalReceipt, error) {
	if _, ok := s.consentReceipts[receiptID]; !ok {
		return nil, domain.ErrConsentReceiptNotFound
	}
	w, ok := s.withdrawalReceipts[receiptID]
	if !ok {
		return nil, domain.ErrNotWithdrawn
	}
	return w, nil
}

func (s *stubStore) AddPropagationTarget(_ context.Context, receiptID, systemID, principalID string) (*domain.PropagationTarget, error) {
	w, err := s.withdrawalFor(receiptID)
	if err != nil {
		return nil, err
	}
	if s.propagation == nil {
		s.propagation = map[string]*domain.PropagationTarget{}
	}
	if _, dup := s.propagation[s.propKey(receiptID, systemID)]; dup {
		return nil, domain.ErrPropagationTargetExists
	}
	t := &domain.PropagationTarget{TargetID: "t-" + systemID, ConsentReceiptID: receiptID, WithdrawalReceiptID: w.WithdrawalReceiptID,
		TargetSystemID: systemID, Status: domain.TargetPending, RequestedAt: time.Now().UTC(), RequestedByPrincipal: principalID}
	s.propagation[s.propKey(receiptID, systemID)] = t
	cp := *t
	return &cp, nil
}

func (s *stubStore) RecordPropagationConfirmation(_ context.Context, receiptID, systemID string, req domain.PropagationConfirmationRequest, principalID string) (*domain.PropagationTarget, error) {
	w, err := s.withdrawalFor(receiptID)
	if err != nil {
		return nil, err
	}
	if req.ConsentReceiptID != receiptID {
		return nil, domain.ErrConfirmationStale
	}
	t, ok := s.propagation[s.propKey(receiptID, systemID)]
	if !ok {
		return nil, domain.ErrPropagationTargetNotFound
	}
	now := time.Now().UTC()
	switch req.Outcome {
	case domain.ConfirmAck:
		if t.Status == domain.TargetAcknowledged {
			cp := *t
			return &cp, nil
		}
		obs := now
		if req.ObservedEffectAt != nil {
			obs = req.ObservedEffectAt.UTC()
		}
		if obs.Before(w.CreatedAt) {
			return nil, domain.ErrConfirmationStale
		}
		t.Status, t.AckAt, t.ObservedEffectAt, t.ErrorReason = domain.TargetAcknowledged, &now, &obs, nil
	case domain.ConfirmFailed:
		if t.Status == domain.TargetAcknowledged {
			return nil, domain.ErrAlreadyAcknowledged
		}
		r := req.ErrorReason
		t.Status, t.RetryCount, t.ErrorReason = domain.TargetFailed, t.RetryCount+1, &r
	}
	cp := *t
	return &cp, nil
}

func (s *stubStore) GetPropagation(_ context.Context, receiptID string) (*domain.PropagationView, error) {
	w, err := s.withdrawalFor(receiptID)
	if err != nil {
		return nil, err
	}
	var ts []domain.PropagationTarget
	for k, t := range s.propagation {
		if t.ConsentReceiptID == receiptID {
			_ = k
			ts = append(ts, *t)
		}
	}
	sort.Slice(ts, func(i, j int) bool { return ts[i].TargetSystemID < ts[j].TargetSystemID })
	v := domain.BuildPropagationView(receiptID, w.WithdrawalReceiptID, w.PropagationCorrelationID, ts)
	return &v, nil
}

// --- tests ---

func withdrawnReceipt(t *testing.T, r http.Handler) string {
	t.Helper()
	w := doRequest(r, http.MethodPost, "/privacy/consents", domain.RecordConsentRequest{
		SubjectRef: "subject-1", PurposeID: testPurpose, Action: "GRANTED", CaptureChannel: "WEB_SIGNUP",
		NoticeVersionID: testPublishedNoticeVersionID,
	}, testTenant)
	var rc domain.ConsentReceipt
	_ = json.Unmarshal(w.Body.Bytes(), &rc)
	if wd := doRequest(r, http.MethodPost, "/privacy/consents/"+rc.ConsentReceiptID+"/withdraw", domain.WithdrawConsentRequest{Channel: "ACCOUNT"}, testTenant); wd.Code != http.StatusOK {
		t.Fatalf("withdraw: %d %s", wd.Code, wd.Body.String())
	}
	return rc.ConsentReceiptID
}

func propState(t *testing.T, r http.Handler, id string) domain.PropagationView {
	t.Helper()
	w := doRequest(r, http.MethodGet, "/privacy/consents/"+id+"/propagation", nil, testTenant)
	if w.Code != http.StatusOK {
		t.Fatalf("propagation: %d %s", w.Code, w.Body.String())
	}
	var v domain.PropagationView
	_ = json.Unmarshal(w.Body.Bytes(), &v)
	return v
}

func confirm(r http.Handler, id, sys string, body map[string]any) int {
	return doRequest(r, http.MethodPost, "/privacy/consents/"+id+"/propagation-targets/"+sys+"/confirmation", body, testTenant).Code
}

func TestPropagation_ConfirmedOnlyWhenEveryDeclaredTargetAcknowledged(t *testing.T) {
	r := newTestRouter(newStubStore(), &stubAuthz{}, grantingPurposeRegistry())
	id := withdrawnReceipt(t, r)
	if v := propState(t, r, id); v.State != domain.PropagationUnconfirmed {
		t.Fatalf("no targets declared must be UNCONFIRMED, got %q", v.State)
	}
	for _, sys := range []string{"crm", "email"} {
		if w := doRequest(r, http.MethodPost, "/privacy/consents/"+id+"/propagation-targets", map[string]string{"target_system_id": sys}, testTenant); w.Code != http.StatusCreated {
			t.Fatalf("declare %s: %d %s", sys, w.Code, w.Body.String())
		}
	}
	if v := propState(t, r, id); v.State != domain.PropagationPending || v.Pending != 2 {
		t.Fatalf("declared but silent: %+v", v)
	}
	if c := confirm(r, id, "crm", map[string]any{"consent_receipt_id": id, "outcome": "ACK"}); c != http.StatusOK {
		t.Fatalf("ack crm: %d", c)
	}
	if v := propState(t, r, id); v.State != domain.PropagationPending || len(v.Unresolved) != 1 {
		t.Fatalf("one of two acknowledged must stay PENDING and name the other: %+v", v)
	}
	if c := confirm(r, id, "email", map[string]any{"consent_receipt_id": id, "outcome": "FAILED", "error_reason": "timeout"}); c != http.StatusOK {
		t.Fatalf("fail email: %d", c)
	}
	v := propState(t, r, id)
	if v.State != domain.PropagationException || v.Targets[1].RetryCount != 1 {
		t.Fatalf("a failure is an EXCEPTION and counts a retry: %+v", v)
	}
	if c := confirm(r, id, "email", map[string]any{"consent_receipt_id": id, "outcome": "ACK"}); c != http.StatusOK {
		t.Fatalf("retry ack: %d", c)
	}
	if v := propState(t, r, id); v.State != domain.PropagationConfirmed {
		t.Fatalf("all acknowledged: %+v", v)
	}
	if c := confirm(r, id, "crm", map[string]any{"consent_receipt_id": id, "outcome": "FAILED", "error_reason": "late"}); c != http.StatusConflict {
		t.Errorf("an acknowledgement must not be downgraded: got %d", c)
	}
}

func TestPropagation_RefusesStaleOrMismatchedAndUnwithdrawn(t *testing.T) {
	r := newTestRouter(newStubStore(), &stubAuthz{}, grantingPurposeRegistry())
	id := withdrawnReceipt(t, r)
	doRequest(r, http.MethodPost, "/privacy/consents/"+id+"/propagation-targets", map[string]string{"target_system_id": "crm"}, testTenant)
	if c := confirm(r, id, "crm", map[string]any{"consent_receipt_id": "other-consent", "outcome": "ACK"}); c != http.StatusConflict {
		t.Errorf("confirmation for another consent: expected 409, got %d", c)
	}
	before := time.Now().Add(-48 * time.Hour)
	if c := confirm(r, id, "crm", map[string]any{"consent_receipt_id": id, "outcome": "ACK", "observed_effect_at": before}); c != http.StatusConflict {
		t.Errorf("effect observed before the withdrawal: expected 409, got %d", c)
	}
	future := time.Now().Add(24 * time.Hour)
	if c := confirm(r, id, "crm", map[string]any{"consent_receipt_id": id, "outcome": "ACK", "observed_effect_at": future}); c != http.StatusBadRequest {
		t.Errorf("effect observed in the future: expected 400, got %d", c)
	}
	for name, body := range map[string]map[string]any{
		"no outcome":       {"consent_receipt_id": id},
		"failed no reason": {"consent_receipt_id": id, "outcome": "FAILED"},
		"no consent id":    {"outcome": "ACK"},
	} {
		if c := confirm(r, id, "crm", body); c != http.StatusBadRequest {
			t.Errorf("%s: expected 400, got %d", name, c)
		}
	}
	if c := confirm(r, id, "nope", map[string]any{"consent_receipt_id": id, "outcome": "ACK"}); c != http.StatusNotFound {
		t.Errorf("undeclared target: expected 404, got %d", c)
	}
	if w := doRequest(r, http.MethodPost, "/privacy/consents/"+id+"/propagation-targets", map[string]string{"target_system_id": "crm"}, testTenant); w.Code != http.StatusConflict {
		t.Errorf("duplicate target: expected 409, got %d", w.Code)
	}

	// A consent that was never withdrawn has nothing to propagate.
	g := doRequest(r, http.MethodPost, "/privacy/consents", domain.RecordConsentRequest{
		SubjectRef: "subject-2", PurposeID: testPurpose, Action: "GRANTED", CaptureChannel: "WEB", NoticeVersionID: testPublishedNoticeVersionID}, testTenant)
	var rc domain.ConsentReceipt
	_ = json.Unmarshal(g.Body.Bytes(), &rc)
	if w := doRequest(r, http.MethodPost, "/privacy/consents/"+rc.ConsentReceiptID+"/propagation-targets", map[string]string{"target_system_id": "crm"}, testTenant); w.Code != http.StatusConflict {
		t.Errorf("target on a consent that was not withdrawn: expected 409, got %d", w.Code)
	}
}

func TestPropagation_AuthzTenantAndRouting(t *testing.T) {
	r := newTestRouter(newStubStore(), &stubAuthz{}, grantingPurposeRegistry())
	id := withdrawnReceipt(t, r)
	deny := newTestRouter(newStubStore(), &stubAuthz{deny: true}, grantingPurposeRegistry())
	if w := doRequest(deny, http.MethodPost, "/privacy/consents/"+id+"/propagation-targets", map[string]string{"target_system_id": "x"}, testTenant); w.Code != http.StatusForbidden {
		t.Errorf("denied declare: %d", w.Code)
	}
	if w := doRequest(r, http.MethodGet, "/privacy/consents/"+id+"/propagation", nil, ""); w.Code != http.StatusUnauthorized {
		t.Errorf("no tenant: %d", w.Code)
	}
	if w := doRequest(r, http.MethodGet, "/privacy/consents/"+id+"/propagation", nil, "other-tenant"); w.Code != http.StatusNotFound {
		t.Errorf("another tenant's consent: expected 404, got %d", w.Code)
	}
	if w := doRequest(r, http.MethodPost, "/privacy/consents/"+id+"/propagation-targets", map[string]string{"target_system_id": ""}, testTenant); w.Code != http.StatusBadRequest {
		t.Errorf("blank target: expected 400, got %d", w.Code)
	}
}

func (s *stubStore) GetConsentHistory(_ context.Context, receiptID string) (*domain.ConsentHistory, error) {
	if _, ok := s.consentReceipts[receiptID]; !ok {
		return nil, domain.ErrConsentReceiptNotFound
	}
	return &domain.ConsentHistory{ConsentReceiptID: receiptID, Events: []domain.ConsentHistoryEvent{}}, nil
}

func TestConsentHistory_AuthzTenantAndRouting(t *testing.T) {
	r := newTestRouter(newStubStore(), &stubAuthz{}, grantingPurposeRegistry())
	id := withdrawnReceipt(t, r)
	if w := doRequest(r, http.MethodGet, "/privacy/consents/"+id+"/history", nil, testTenant); w.Code != http.StatusOK {
		t.Errorf("history: %d %s", w.Code, w.Body.String())
	}
	if w := doRequest(r, http.MethodGet, "/privacy/consents/"+id+"/history", nil, "other-tenant"); w.Code != http.StatusNotFound {
		t.Errorf("another tenant: expected 404, got %d", w.Code)
	}
	if w := doRequest(r, http.MethodGet, "/privacy/consents/"+id+"/history", nil, ""); w.Code != http.StatusUnauthorized {
		t.Errorf("no tenant: expected 401, got %d", w.Code)
	}
	deny := newTestRouter(newStubStore(), &stubAuthz{deny: true}, grantingPurposeRegistry())
	if w := doRequest(deny, http.MethodGet, "/privacy/consents/"+id+"/history", nil, testTenant); w.Code != http.StatusForbidden {
		t.Errorf("denied: expected 403, got %d", w.Code)
	}
}
