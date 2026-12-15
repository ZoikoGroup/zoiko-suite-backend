package handler_test

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"zoiko.io/privacy-consent-svc/internal/domain"
	"zoiko.io/privacy-consent-svc/internal/store"
)

func (s *stubStore) ListLedger(_ context.Context, f domain.LedgerFilter) (*domain.LedgerPage, error) {
	page := &domain.LedgerPage{Data: []domain.LedgerEntry{}}
	if f.AfterCreatedAt != nil && f.AfterReceiptID == "bad" {
		return nil, domain.ErrStoreUnavailable
	}
	for _, r := range s.consentReceipts {
		page.Data = append(page.Data, domain.LedgerEntry{ConsentReceiptID: r.ConsentReceiptID, SubjectRef: r.SubjectRef,
			PurposeID: r.PurposeID, Status: domain.ConsentStatus(r.Action), CapturedAction: r.Action, CapturedAt: r.CreatedAt,
			PropagationState: domain.PropagationNotApplicable})
	}
	return page, nil
}

func (s *stubStore) SummariseLedger(_ context.Context, now time.Time) (*domain.LedgerSummary, error) {
	return &domain.LedgerSummary{AsOf: now, ByStatus: map[string]int{}, Total: len(s.consentReceipts)}, nil
}

func TestLedger_ValidationAuthzAndRouting(t *testing.T) {
	r := newTestRouter(newStubStore(), &stubAuthz{}, grantingPurposeRegistry())
	for _, q := range []string{"?status=NOPE", "?limit=0", "?limit=500", "?cursor=junk", "?status=NOT_REQUESTED"} {
		if w := doRequest(r, http.MethodGet, "/privacy/consents/ledger"+q, nil, testTenant); w.Code != http.StatusBadRequest {
			t.Errorf("%s: expected 400, got %d", q, w.Code)
		}
	}
	if w := doRequest(r, http.MethodGet, "/privacy/consents/ledger", nil, ""); w.Code != http.StatusUnauthorized {
		t.Errorf("no tenant: expected 401, got %d", w.Code)
	}
	if w := doRequest(r, http.MethodGet, "/privacy/consents/ledger", nil, testTenant); w.Code != http.StatusOK {
		t.Errorf("ledger: expected 200, got %d: %s", w.Code, w.Body.String())
	}
	var p domain.LedgerPage
	w := doRequest(r, http.MethodGet, "/privacy/consents/ledger/summary", nil, testTenant)
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &p) != nil {
		t.Errorf("summary: %d %s", w.Code, w.Body.String())
	}
	deny := newTestRouter(newStubStore(), &stubAuthz{deny: true}, grantingPurposeRegistry())
	for _, p := range []string{"/privacy/consents/ledger", "/privacy/consents/ledger/summary"} {
		if w := doRequest(deny, http.MethodGet, p, nil, testTenant); w.Code != http.StatusForbidden {
			t.Errorf("%s denied: expected 403, got %d", p, w.Code)
		}
	}
	if c := store.EncodeLedgerCursor(time.Now(), "11111111-1111-1111-1111-111111111111"); c == "" {
		t.Error("cursor")
	}
}

func (s *stubStore) ListNoticeVersions(_ context.Context, f domain.NoticeVersionFilter) (*domain.NoticeVersionPage, error) {
	page := &domain.NoticeVersionPage{Data: []domain.NoticeVersion{}}
	for _, v := range s.noticeVersions {
		if f.Status != "" && v.VersionStatus != f.Status {
			continue
		}
		page.Data = append(page.Data, *v)
	}
	return page, nil
}

func TestNoticeVersions_ValidationAuthzAndRouting(t *testing.T) {
	r := newTestRouter(newStubStore(), &stubAuthz{}, grantingPurposeRegistry())
	for _, q := range []string{"?status=NOPE", "?limit=0", "?cursor=junk"} {
		if w := doRequest(r, http.MethodGet, "/privacy/notices/versions"+q, nil, testTenant); w.Code != http.StatusBadRequest {
			t.Errorf("%s: expected 400, got %d", q, w.Code)
		}
	}
	if w := doRequest(r, http.MethodGet, "/privacy/notices/versions", nil, ""); w.Code != http.StatusUnauthorized {
		t.Errorf("no tenant: expected 401, got %d", w.Code)
	}
	// "versions" must not be read as a notice id (that would be a 404 from GetNotice).
	if w := doRequest(r, http.MethodGet, "/privacy/notices/versions?status=PUBLISHED", nil, testTenant); w.Code != http.StatusOK {
		t.Errorf("list: expected 200, got %d: %s", w.Code, w.Body.String())
	}
	deny := newTestRouter(newStubStore(), &stubAuthz{deny: true}, grantingPurposeRegistry())
	if w := doRequest(deny, http.MethodGet, "/privacy/notices/versions", nil, testTenant); w.Code != http.StatusForbidden {
		t.Errorf("denied: expected 403, got %d", w.Code)
	}
}
