package handler

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"zoiko.io/filing-tracker-svc/internal/domain"
	"zoiko.io/filing-tracker-svc/internal/store"
)

type authorityFake struct {
	*fakeLifecycleStore
	verifyErr error
	refErr    error
	refs      []domain.AuthorityReferenceRequest
}

func (f *authorityFake) VerifyPermitEvidence(_ context.Context, _, _ string, r domain.VerifyEvidenceRequest, _ store.EventMeta) (*domain.EvidenceVerification, error) {
	if f.verifyErr != nil {
		return nil, f.verifyErr
	}
	return &domain.EvidenceVerification{VerificationID: "pev-1", Status: r.Status}, nil
}
func (f *authorityFake) AddAuthorityReference(_ context.Context, _ string, r domain.AuthorityReferenceRequest, _ string, _ store.EventMeta) (*domain.AuthorityReference, error) {
	if f.refErr != nil {
		return nil, f.refErr
	}
	f.refs = append(f.refs, r)
	return &domain.AuthorityReference{ReferenceID: "par-1", ReferenceType: r.ReferenceType}, nil
}
func (f *authorityFake) ListAuthorityReferences(context.Context, string) ([]domain.AuthorityReference, error) {
	return []domain.AuthorityReference{{ReferenceID: "par-1"}}, nil
}

func authorityRig() (*authorityFake, *recordingAuthz, http.Handler) {
	f := &authorityFake{fakeLifecycleStore: &fakeLifecycleStore{fakePermitStore: &fakePermitStore{permit: livePermit()}}}
	az := &recordingAuthz{}
	return f, az, permitRigWith(f, az)
}

const refBody = `{"issuing_authority":"City","reference_type":"SUBMISSION_REFERENCE","reference_value":"S-1","jurisdiction_id":"GB","reference_date":"2026-05-01","evidence_ref":"ack"}`

func TestAuthorityReferenceRoutes(t *testing.T) {
	f, az, h := authorityRig()
	w := do(t, h, http.MethodPost, "/v1/permits/prm-1/authority-references", "p1", refBody)
	if w.Code != http.StatusCreated || len(f.refs) != 1 || az.actions[len(az.actions)-1] != ActionPermitUpdate {
		t.Fatalf("record: %d %s %v", w.Code, w.Body.String(), az.actions)
	}
	for _, want := range []string{`"verification_status":"UNVERIFIED"`, `"proves_grant":false`, `"authority_adapter":"NOT_CONNECTED"`} {
		if !strings.Contains(w.Body.String(), want) {
			t.Errorf("response lacks %s: %s", want, w.Body.String())
		}
	}
	// validation: a closed list of three types, OTHER needs a label, evidence is required
	for _, body := range []string{
		`{"issuing_authority":"City","reference_type":"LICENCE_KEY","reference_value":"S","jurisdiction_id":"GB","reference_date":"2026-05-01","evidence_ref":"e"}`,
		`{"issuing_authority":"City","reference_type":"OTHER","reference_value":"S","jurisdiction_id":"GB","reference_date":"2026-05-01","evidence_ref":"e"}`,
		`{"issuing_authority":"City","reference_type":"PERMIT_NUMBER","reference_value":"S","jurisdiction_id":"GB","reference_date":"2026-05-01"}`,
		`{"issuing_authority":"City","reference_type":"PERMIT_NUMBER","reference_value":"S","jurisdiction_id":"GB","reference_date":"2099-05-01","evidence_ref":"e"}`,
	} {
		if w := do(t, h, http.MethodPost, "/v1/permits/prm-1/authority-references", "p1", body); w.Code != http.StatusBadRequest {
			t.Errorf("invalid reference accepted: %d %s", w.Code, body)
		}
	}
	if len(f.refs) != 1 {
		t.Fatalf("an invalid reference reached the store")
	}
	f.refErr = domain.ErrReferenceJurisdiction
	if w := do(t, h, http.MethodPost, "/v1/permits/prm-1/authority-references", "p1", refBody); w.Code != http.StatusUnprocessableEntity || code(t, w) != "reference_jurisdiction_mismatch" {
		t.Errorf("jurisdiction mismatch: %d %s", w.Code, w.Body.String())
	}
	if w := do(t, h, http.MethodGet, "/v1/permits/prm-1/authority-references", "p1", ""); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"verification_status":"UNVERIFIED"`) {
		t.Errorf("list: %d %s", w.Code, w.Body.String())
	}
	if w := do(t, h, http.MethodPost, "/v1/permits/prm-1/authority-references", "", refBody); w.Code != http.StatusUnauthorized {
		t.Errorf("no principal: %d", w.Code)
	}
}

func TestSubmissionReferenceIsNotProofOfGrantReasonCode(t *testing.T) {
	// the stable code surfaces from the store's refusal to take a submission reference as the permit number
	w := httpErr(t, domain.ErrPermitSubmissionRefNotGrant)
	if w.Code != http.StatusUnprocessableEntity || code(t, w) != "submission_ref_not_grant" {
		t.Fatalf("%d %s", w.Code, w.Body.String())
	}
}

func TestVerifyEvidenceVaultReasonCodes(t *testing.T) {
	f, _, h := authorityRig()
	for _, c := range []struct {
		vault  string
		status int
		code   string
	}{
		{domain.CheckNotConnected, http.StatusServiceUnavailable, "vault_not_connected"},
		{domain.CheckVaultError, http.StatusServiceUnavailable, "vault_error"},
		{domain.CheckObjectMissing, http.StatusUnprocessableEntity, "object_missing"},
		{domain.CheckDigestMismatch, http.StatusUnprocessableEntity, "digest_mismatch"},
		{domain.CheckNoVersion, http.StatusUnprocessableEntity, "object_version_missing"},
	} {
		f.verifyErr = &domain.EvidenceCheckError{Code: c.vault}
		w := do(t, h, http.MethodPost, "/v1/permits/prm-1/evidence/pre-1/verify", "p1", `{"status":"VERIFIED"}`)
		if w.Code != c.status || code(t, w) != c.code {
			t.Errorf("%s: %d %s", c.vault, w.Code, w.Body.String())
		}
	}
}
