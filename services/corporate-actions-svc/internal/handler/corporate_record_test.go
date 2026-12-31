package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"zoiko.io/corporate-actions-svc/internal/boardresolutions"
	"zoiko.io/corporate-actions-svc/internal/domain"
	"zoiko.io/corporate-actions-svc/internal/store"
)

type fakeRecords struct {
	store.CorporateRecordStore
	rec      *domain.CorporateRecord
	created  *domain.CorporateRecord
	stepErr  error
	asOfArgs []string
	checks   []domain.RecordCheck
	steps    []string // the mutating calls that reached the store
}

func (f *fakeRecords) RecordCheck(_ context.Context, c *domain.RecordCheck) error {
	c.CheckID = "chk-1"
	f.checks = append(f.checks, *c)
	return nil
}
func (f *fakeRecords) WithdrawRecord(_ context.Context, _, _, _ string) (*domain.CorporateRecord, error) {
	f.steps = append(f.steps, "withdraw")
	return f.rec, f.stepErr
}
func (f *fakeRecords) ArchiveRecord(_ context.Context, _, _ string) (*domain.CorporateRecord, error) {
	f.steps = append(f.steps, "archive")
	return f.rec, f.stepErr
}

func (f *fakeRecords) CreateRecord(_ context.Context, c *domain.CorporateRecord) error {
	c.Mark()
	c.RecordID = "crec-1"
	f.created = c
	return nil
}
func (f *fakeRecords) GetRecord(_ context.Context, _ string) (*domain.CorporateRecord, error) {
	if f.rec == nil {
		return nil, domain.ErrRecordNotFound
	}
	return f.rec, nil
}
func (f *fakeRecords) ApproveRecord(_ context.Context, _, _ string) (*domain.CorporateRecord, error) {
	return f.rec, f.stepErr
}
func (f *fakeRecords) MakeEffective(_ context.Context, _, _, _ string) (*domain.CorporateRecord, error) {
	return f.rec, f.stepErr
}
func (f *fakeRecords) SupersedeRecord(_ context.Context, _, _ string, _ domain.SupersedeRecordRequest) (*domain.CorporateRecord, error) {
	f.steps = append(f.steps, "supersede")
	return f.rec, f.stepErr
}
func (f *fakeRecords) GetAsOfRecord(_ context.Context, _, _, _, asOf, basis string) ([]domain.CorporateRecord, error) {
	f.asOfArgs = []string{asOf, basis}
	return []domain.CorporateRecord{}, nil
}

func recordRouter(fr *fakeRecords, az *recordingAuthz, rv ResolutionVerifier) http.Handler {
	base := New(newStubStore(), az, &stubEvidenceReq{}, rv, zap.NewNop())
	r := chi.NewRouter()
	RegisterCorporateRecordRoutes(r, NewCorporateRecordHandler(base, fr))
	return r
}

func TestCorporateRecord_CreateRequiresEvidenceAndAuthorisation(t *testing.T) {
	fr := &fakeRecords{}
	az := &recordingAuthz{}
	h := recordRouter(fr, az, &stubResolutions{})
	body := map[string]interface{}{"legal_entity_id": "le-1", "record_type": "CONSTITUTIONAL_DOCUMENT", "series_key": "articles",
		"title": "Articles", "document_ref": "vault://a", "resolution_id": "res-1"}
	if rr := do(h, "POST", "/v1/corporate-records", body); rr.Code != http.StatusCreated {
		t.Fatalf("valid: %d %s", rr.Code, rr.Body)
	}
	if fr.created.CreatedBy != "principal-test-01" || az.asked[0] != "CORPORATE_RECORD_CREATE" {
		t.Fatalf("created_by=%q actions=%v", fr.created.CreatedBy, az.asked)
	}
	body["document_ref"] = ""
	if rr := do(h, "POST", "/v1/corporate-records", body); rr.Code != http.StatusBadRequest {
		t.Fatalf("no evidence: %d", rr.Code)
	}
	body["document_ref"] = "vault://a"
	h2 := recordRouter(&fakeRecords{}, &recordingAuthz{}, &stubResolutions{err: boardresolutions.ErrResolutionNotPassed})
	if rr := do(h2, "POST", "/v1/corporate-records", body); rr.Code != http.StatusUnprocessableEntity {
		t.Fatalf("unpassed resolution: %d", rr.Code)
	}
	h3 := recordRouter(&fakeRecords{}, &recordingAuthz{deny: map[string]bool{"CORPORATE_RECORD_CREATE": true}}, &stubResolutions{})
	if rr := do(h3, "POST", "/v1/corporate-records", body); rr.Code != http.StatusForbidden {
		t.Fatalf("denied: %d", rr.Code)
	}
}

func TestCorporateRecord_StepErrorMappingAndReads(t *testing.T) {
	rec := &domain.CorporateRecord{RecordID: "crec-1", LegalEntityID: "le-1", RecordType: domain.RecordConstitutional, DigestSHA256: "aa"}
	fr := &fakeRecords{rec: rec}
	az := &recordingAuthz{}
	h := recordRouter(fr, az, &stubResolutions{})

	for err, want := range map[error]int{
		domain.ErrSelfApprovalNotAllowed: http.StatusForbidden,
		domain.ErrRecordWrongStatus:      http.StatusConflict,
		domain.ErrRecordSeriesBusy:       http.StatusConflict,
		domain.ErrRecordSeries:           http.StatusUnprocessableEntity,
		domain.ErrRecordDate:             http.StatusUnprocessableEntity,
	} {
		fr.stepErr = err
		if rr := do(h, "POST", "/v1/corporate-records/crec-1/effective", map[string]string{"effective_from": "2026-01-01"}); rr.Code != want {
			t.Fatalf("%v -> %d, want %d", err, rr.Code, want)
		}
	}
	fr.stepErr = nil
	if rr := do(h, "POST", "/v1/corporate-records/crec-1/effective", map[string]string{}); rr.Code != http.StatusBadRequest {
		t.Fatalf("effective without a date: %d", rr.Code)
	}
	if rr := do(h, "POST", "/v1/corporate-records/crec-1/acknowledge", map[string]string{"outcome": "REJECTED", "registry_ref": "r", "decided_on": "2026-01-01"}); rr.Code != http.StatusBadRequest {
		t.Fatalf("rejection without a reason: %d", rr.Code)
	}
	if rr := do(h, "POST", "/v1/corporate-records/crec-1/withdraw", map[string]string{}); rr.Code != http.StatusBadRequest {
		t.Fatalf("withdraw without a reason: %d", rr.Code)
	}
	// verify-digest compares only; the document itself is never read.
	var res domain.DigestCheck
	rr := do(h, "GET", "/v1/corporate-records/crec-1/verify-digest?digest=bb", nil)
	_ = json.Unmarshal(rr.Body.Bytes(), &res)
	if rr.Code != http.StatusOK || res.Result != "MISMATCH" || res.DocumentCheck != "NOT_CHECKED" || res.DocumentCheckReason != "NOT_A_VAULT_REFERENCE" {
		t.Fatalf("verify digest: %d %+v", rr.Code, res)
	}
	if rr := do(h, "GET", "/v1/corporate-records/crec-1/verify-digest", nil); rr.Code != http.StatusBadRequest {
		t.Fatalf("no digest: %d", rr.Code)
	}
	// As-of reads need an entity and a valid basis, and are authorised against the entity.
	if rr := do(h, "GET", "/v1/corporate-records/as-of?as_of=2025-01-01", nil); rr.Code != http.StatusBadRequest {
		t.Fatalf("as-of without entity: %d", rr.Code)
	}
	if rr := do(h, "GET", "/v1/corporate-records/as-of?legal_entity_id=le-1&as_of=2025-01-01&basis=guess", nil); rr.Code != http.StatusBadRequest {
		t.Fatalf("bad basis: %d", rr.Code)
	}
	if rr := do(h, "GET", "/v1/corporate-records/as-of?legal_entity_id=le-1&as_of=2025-01-01&basis=recorded", nil); rr.Code != http.StatusOK ||
		len(fr.asOfArgs) != 2 || fr.asOfArgs[1] != "recorded" {
		t.Fatalf("as-of: %d %v", rr.Code, fr.asOfArgs)
	}
	fr.rec = nil
	if rr := do(h, "GET", "/v1/corporate-records/missing", nil); rr.Code != http.StatusNotFound {
		t.Fatalf("unknown record: %d", rr.Code)
	}
}
