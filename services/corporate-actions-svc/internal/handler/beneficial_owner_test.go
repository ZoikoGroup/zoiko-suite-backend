package handler

import (
	"context"
	"net/http"
	"testing"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"zoiko.io/corporate-actions-svc/internal/domain"
	"zoiko.io/corporate-actions-svc/internal/store"
)

type fakeOwners struct {
	store.BeneficialOwnerStore
	declared *domain.BeneficialOwner
	cur      *domain.BeneficialOwner
	confirmE error
}

func (f *fakeOwners) DeclareBeneficialOwner(_ context.Context, b *domain.BeneficialOwner) error {
	b.UboID, b.Status, b.SanctionsScreeningStatus = "ubo-1", domain.BODeclared, "NOT_CONNECTED"
	f.declared = b
	return nil
}
func (f *fakeOwners) GetBeneficialOwner(_ context.Context, _ string) (*domain.BeneficialOwner, error) {
	if f.cur == nil {
		return nil, domain.ErrBeneficialOwnerNotFound
	}
	return f.cur, nil
}
func (f *fakeOwners) ConfirmBeneficialOwner(_ context.Context, _, _, _ string) (*domain.BeneficialOwner, error) {
	return f.cur, f.confirmE
}

func boRouter(fo *fakeOwners, az *recordingAuthz) http.Handler {
	base := New(newStubStore(), &stubPublisher{}, az, &stubEvidenceReq{}, &stubResolutions{}, zap.NewNop())
	r := chi.NewRouter()
	RegisterBeneficialOwnerRoutes(r, NewBeneficialOwner(NewShareRegister(base, &fakeShares{}), fo))
	return r
}

func validDeclaration() map[string]interface{} {
	return map[string]interface{}{"legal_entity_id": "le-1", "owner_type": "PERSON", "owner_name": "A Person",
		"control_type": "SHARES", "ownership_percentage": 30, "source_holder_id": "alice"}
}

func TestDeclareBeneficialOwner_ValidatesAuthorisesAndStoresUnderThePrincipal(t *testing.T) {
	cases := []struct {
		name string
		mut  func(m map[string]interface{})
		deny bool
		want int
	}{
		{"valid", func(m map[string]interface{}) {}, false, http.StatusCreated},
		{"shares without a percentage", func(m map[string]interface{}) { delete(m, "ownership_percentage") }, false, http.StatusBadRequest},
		{"percentage over 100", func(m map[string]interface{}) { m["ownership_percentage"] = 150 }, false, http.StatusBadRequest},
		{"unknown owner type", func(m map[string]interface{}) { m["owner_type"] = "ROBOT" }, false, http.StatusBadRequest},
		{"not permitted", func(m map[string]interface{}) {}, true, http.StatusForbidden},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fo := &fakeOwners{}
			az := &recordingAuthz{deny: map[string]bool{}}
			if tc.deny {
				az.deny[actionBeneficialOwnerDeclare] = true
			}
			m := validDeclaration()
			tc.mut(m)
			rr := do(boRouter(fo, az), "POST", "/v1/beneficial-owners", m)
			if rr.Code != tc.want {
				t.Fatalf("status %d, want %d: %s", rr.Code, tc.want, rr.Body)
			}
			if tc.want == http.StatusCreated && (fo.declared == nil || fo.declared.DeclaredBy != "principal-test-01") {
				t.Fatalf("not stored under the authenticated principal: %+v", fo.declared)
			}
			if tc.want != http.StatusCreated && fo.declared != nil {
				t.Fatal("a refused declaration was stored")
			}
		})
	}
}

func TestConfirmBeneficialOwner_MapsRefusals(t *testing.T) {
	cur := &domain.BeneficialOwner{UboID: "ubo-1", LegalEntityID: "le-1", Status: domain.BODeclared}
	cases := []struct {
		name string
		err  error
		want int
	}{
		{"ok", nil, http.StatusOK},
		{"self confirmation", domain.ErrSelfApprovalNotAllowed, http.StatusForbidden},
		{"no evidence", domain.ErrBeneficialOwnerEvidence, http.StatusBadRequest},
		{"wrong status", domain.ErrBeneficialOwnerStatus, http.StatusConflict},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fo := &fakeOwners{cur: cur, confirmE: tc.err}
			rr := do(boRouter(fo, &recordingAuthz{}), "POST", "/v1/beneficial-owners/ubo-1/confirm", map[string]string{"evidence_ref": "doc-1"})
			if rr.Code != tc.want {
				t.Fatalf("status %d, want %d: %s", rr.Code, tc.want, rr.Body)
			}
		})
	}
}

func TestBeneficialOwner_ReadsNeedTheReadAction(t *testing.T) {
	az := &recordingAuthz{deny: map[string]bool{actionBeneficialOwnerRead: true}}
	for _, p := range []string{"/v1/beneficial-owners?legal_entity_id=le-1", "/v1/beneficial-owners/review?legal_entity_id=le-1"} {
		if rr := do(boRouter(&fakeOwners{}, az), "GET", p, nil); rr.Code != http.StatusForbidden {
			t.Fatalf("%s: status %d, want 403", p, rr.Code)
		}
	}
	if rr := do(boRouter(&fakeOwners{}, &recordingAuthz{}), "GET", "/v1/beneficial-owners/review?legal_entity_id=le-1&threshold_percent=0", nil); rr.Code != http.StatusBadRequest {
		t.Fatalf("threshold 0 must be refused, got %d", rr.Code)
	}
}

func TestCeaseBeneficialOwner_NeedsDateAndReason(t *testing.T) {
	fo := &fakeOwners{cur: &domain.BeneficialOwner{UboID: "ubo-1", LegalEntityID: "le-1"}}
	for _, body := range []map[string]string{{"ceased_on": "2026-12-01"}, {"reason": "sold"}, {"ceased_on": "01/12/2026", "reason": "x"}} {
		if rr := do(boRouter(fo, &recordingAuthz{}), "POST", "/v1/beneficial-owners/ubo-1/cease", body); rr.Code != http.StatusBadRequest {
			t.Fatalf("%v: status %d, want 400", body, rr.Code)
		}
	}
}
