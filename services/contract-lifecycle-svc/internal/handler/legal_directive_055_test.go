package handler

// ZS-LEG-DEC-055 handler tests: S10 pack lookup, L9 canonical human retirement, L23 import by source reference,
// S1 jurisdiction certify, L17 historical evidence.

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"zoiko.io/contract-lifecycle-svc/internal/domain"
	"zoiko.io/contract-lifecycle-svc/internal/packregistry"
	"zoiko.io/contract-lifecycle-svc/internal/store"
	"zoiko.io/contract-lifecycle-svc/internal/vault"
)

const certifyPath = "/v1/ip-review-pack-constraints/irpc-1/certify?legal_entity_id=le-1"

func TestS10_CertifyRefusesWithoutAVerifiedPackLookup(t *testing.T) {
	body := map[string]interface{}{"expected_version": 1}
	// The default verifier (nothing wired) is NOT_CONFIGURED and refuses; the store is never reached.
	fs := &fakeReviewStore{}
	if w := call(reviewRigWithPacks(fs, nil, nil), "certifier", http.MethodPost, certifyPath, body); w.Code != http.StatusServiceUnavailable ||
		!strings.Contains(w.Body.String(), "pack_lookup_not_configured") || fs.packCertified != 0 {
		t.Fatalf("not configured: %d %s certified=%d", w.Code, w.Body, fs.packCertified)
	}
	for _, c := range []struct {
		st     packregistry.Status
		status int
		code   string
	}{
		{packregistry.Unavailable, 503, "pack_lookup_unavailable"},
		{packregistry.NotFound, 422, "pack_not_verified"},
		{packregistry.NotApproved, 422, "pack_not_verified"},
		{packregistry.NotApplicable, 422, "pack_not_verified"},
		{packregistry.NotEffective, 422, "pack_not_verified"},
		{packregistry.VersionMismatch, 422, "pack_not_verified"},
	} {
		fs := &fakeReviewStore{}
		v := &stubPacks{res: packregistry.Result{Status: c.st, Reason: "x"}}
		w := call(reviewRigWithPacks(fs, nil, v), "certifier", http.MethodPost, certifyPath, body)
		if w.Code != c.status || !strings.Contains(w.Body.String(), c.code) || fs.packCertified != 0 || v.calls != 1 {
			t.Errorf("%s: %d %s certified=%d", c.st, w.Code, w.Body, fs.packCertified)
		}
	}
	// A verified lookup certifies, carries the typed claims to the lookup, and hands its result to the store.
	fs = &fakeReviewStore{}
	v := &stubPacks{res: packregistry.Result{Status: packregistry.Verified}}
	if w := call(reviewRigWithPacks(fs, nil, v), "certifier", http.MethodPost, certifyPath, body); w.Code != http.StatusOK || fs.packCertified != 1 {
		t.Fatalf("verified: %d %s", w.Code, w.Body)
	}
	if v.last.PackID != "P" || v.last.PackVersion != "1" || v.last.Jurisdiction != "GB" || v.last.EffectiveFrom != "2026-01-01" || v.last.PrincipalID != "certifier" {
		t.Fatalf("lookup request %+v", v.last)
	}
	if lk, ok := store.PackLookupOf(fs.certCtx); !ok || !lk.OK() {
		t.Fatalf("the store did not receive the lookup: %+v %v", lk, ok)
	}
}

func TestL9_RetiringAnApprovedPolicyNeedsACanonicalHuman(t *testing.T) {
	path := "/v1/ip-review-policies/irp-1/retire"
	body := map[string]interface{}{"expected_version": 1, "reason": "r", "successor_policy_id": "s", "impact_digest": "d"}
	for name, principal := range map[string]string{"service account": "svc-contract-lifecycle", "workload": "workload:batch", "service prefix": "service:x"} {
		fs := &fakeReviewStore{policy: &domain.IPReviewPolicy{PolicyID: "irp-1", LegalEntityID: "le-1", Status: "APPROVED"}}
		if w := call(reviewRig(fs, nil), principal, http.MethodPost, path, body); w.Code != http.StatusForbidden ||
			!strings.Contains(w.Body.String(), domain.CodeRetirementNotHuman) || fs.retired != 0 {
			t.Errorf("%s: %d %s", name, w.Code, w.Body)
		}
	}
	// A workload header makes any principal a delegated one.
	fs := &fakeReviewStore{policy: &domain.IPReviewPolicy{PolicyID: "irp-1", LegalEntityID: "le-1", Status: "APPROVED"}}
	h := reviewRig(fs, nil)
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{"expected_version":1,"reason":"r","successor_policy_id":"s","impact_digest":"d"}`))
	req.Header.Set("X-Tenant-Id", "t1")
	req.Header.Set("X-Principal-Id", "alice")
	req.Header.Set("X-Workload-Id", "wl-1")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusForbidden || fs.retired != 0 {
		t.Fatalf("workload header: %d %s", w.Code, w.Body)
	}
	if w := call(h, "alice", http.MethodPost, path, body); w.Code != http.StatusOK || fs.retired != 1 {
		t.Fatalf("human: %d %s", w.Code, w.Body)
	}
	// Discarding a DRAFT governs nothing and is not restricted to humans.
	d := &fakeReviewStore{policy: &domain.IPReviewPolicy{PolicyID: "irp-1", LegalEntityID: "le-1", Status: "DRAFT"}}
	if w := call(reviewRig(d, nil), "svc-x", http.MethodPost, path, map[string]interface{}{"expected_version": 1, "reason": "discard"}); w.Code != http.StatusOK {
		t.Fatalf("draft discard: %d %s", w.Code, w.Body)
	}
}

// ---- L23 / S1 import by source reference ----

func TestL23_ImportRefusesAnythingButAVaultReference(t *testing.T) {
	for name, ref := range map[string]string{
		"http":         "http://evil.example/doc.pdf",
		"https":        "https://evil.example/doc.pdf",
		"file":         "file:///etc/passwd",
		"ftp":          "ftp://host/x",
		"s3":           "s3://bucket/key",
		"uppercase":    "HTTPS://evil.example/x",
		"vault nested": "vault://https://evil.example/" + importVID,
		"traversal":    "vault://a/../" + importVID,
		"free text":    "paper original, filing cabinet 3",
		"not a uuid":   "vault://documents/latest",
	} {
		h, st, _ := profileHandler(true)
		w := createWith(h, func(r *domain.CreateContractRequest) { importReq(r); r.ImportSourceReference = ref })
		if w.Code != http.StatusUnprocessableEntity || !strings.Contains(w.Body.String(), CodeImportSourceNotVault) || len(st.contracts) != 0 {
			t.Errorf("%s: %d %s", name, w.Code, w.Body)
		}
	}
	// Both accepted forms resolve.
	for _, ref := range []string{"vault://documents/" + importVID, importVID} {
		h, _, _ := profileHandler(true)
		if w := createWith(h, func(r *domain.CreateContractRequest) { importReq(r); r.ImportSourceReference = ref }); w.Code != http.StatusCreated {
			t.Errorf("%s: %d %s", ref, w.Code, w.Body)
		}
	}
}

func TestL23_ImportVerifiesTheImmutableVersionAndHash(t *testing.T) {
	cases := []struct {
		name   string
		v      *fakeVault
		mutate func(*domain.CreateContractRequest)
		status int
		code   string
	}{
		{"hash mismatch", &fakeVault{configured: true, ver: &vault.Version{ContentHash: strings.Repeat("cd", 32), CommitStatus: "COMMITTED"}}, nil, 422, CodeImportHashMismatch},
		{"hash missing", &fakeVault{configured: true, ver: &vault.Version{ContentHash: importHash}}, func(r *domain.CreateContractRequest) { r.ImportSourceSHA256 = "" }, 422, CodeImportHashRequired},
		{"hash malformed", &fakeVault{configured: true, ver: &vault.Version{ContentHash: importHash}}, func(r *domain.CreateContractRequest) { r.ImportSourceSHA256 = "abc" }, 422, CodeImportHashRequired},
		{"not found", &fakeVault{configured: true, err: vault.ErrNotFound}, nil, 422, CodeImportSourceNotFound},
		{"access denied", &fakeVault{configured: true, err: vault.ErrAccessDenied}, nil, 403, CodeImportSourceDenied},
		{"unavailable", &fakeVault{configured: true, err: vault.ErrUnavailable}, nil, 503, CodeImportSourceUnavailable},
		{"not configured", &fakeVault{configured: false}, nil, 503, CodeImportVaultNotConfigured},
		{"not committed", &fakeVault{configured: true, ver: &vault.Version{ContentHash: importHash, CommitStatus: "QUARANTINED"}}, nil, 422, CodeImportSourceNotFound},
	}
	for _, c := range cases {
		h, st, _ := profileHandler(true)
		h.WithReferenceChecks(nil, c.v)
		w := createWith(h, func(r *domain.CreateContractRequest) {
			importReq(r)
			if c.mutate != nil {
				c.mutate(r)
			}
		})
		if w.Code != c.status || !strings.Contains(w.Body.String(), c.code) || len(st.contracts) != 0 {
			t.Errorf("%s: %d %s", c.name, w.Code, w.Body)
		}
	}
	// The hash is compared case-insensitively and with a sha256: prefix tolerated; the stored profile keeps scan_status.
	h, st, _ := profileHandler(true)
	h.WithReferenceChecks(nil, &fakeVault{configured: true, ver: &vault.Version{ContentHash: "sha256:" + strings.ToUpper(importHash), CommitStatus: "COMMITTED"}})
	w := createWith(h, func(r *domain.CreateContractRequest) { importReq(r); r.ImportSourceSHA256 = "SHA256:" + strings.ToUpper(importHash) })
	b := decodeJSON(t, w)
	if w.Code != http.StatusCreated || b["scan_status"] != "NOT_CONFIGURED" || b["import_source_sha256"] != importHash || b["provenance"] != "IMPORTED_UNVERIFIED" {
		t.Fatalf("verified import: %d %s", w.Code, w.Body)
	}
	for _, c := range st.contracts {
		if c.JurisdictionProfile.ImportSourceSHA256 != importHash {
			t.Fatalf("hash not stored: %+v", c.JurisdictionProfile)
		}
	}
}

func TestL23_FileUploadIsUnsupported(t *testing.T) {
	h, st, _ := profileHandler(true)
	w := createWith(h, func(r *domain.CreateContractRequest) { importReq(r); r.ImportFile = []byte(`{"name":"x.pdf","content":"AAAA"}`) })
	if w.Code != http.StatusUnprocessableEntity || !strings.Contains(w.Body.String(), CodeImportFileUnsupported) || len(st.contracts) != 0 {
		t.Fatalf("json upload: %d %s", w.Code, w.Body)
	}
	req := httptest.NewRequest(http.MethodPost, "/v1/contracts", strings.NewReader("--x"))
	req.Header.Set("Content-Type", "multipart/form-data; boundary=x")
	req.Header.Set("X-Tenant-Id", "t1")
	req.Header.Set("X-Principal-Id", "user-test-01")
	rec := httptest.NewRecorder()
	h.CreateContract(rec, req)
	if rec.Code != http.StatusUnsupportedMediaType || !strings.Contains(rec.Body.String(), CodeImportFileUnsupported) {
		t.Fatalf("multipart: %d %s", rec.Code, rec.Body)
	}
	// The hash without an import is a client error, not a silent no-op.
	w = createWith(h, func(r *domain.CreateContractRequest) { r.ImportSourceSHA256 = importHash })
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("hash without import: %d %s", w.Code, w.Body)
	}
}

// ---- S1 jurisdiction certify ----

type reviewExt struct {
	noExt
	kind    string
	decided int
}

func (r *reviewExt) GetContractReview(_ context.Context, cid, rid string) (*domain.ContractReview, error) {
	if rid != "rv-1" {
		return nil, domain.ErrReviewNotFound
	}
	return &domain.ContractReview{ReviewID: rid, ContractID: cid, ReviewKind: r.kind, Status: "REQUESTED"}, nil
}
func (r *reviewExt) DecideReview(_ context.Context, cid, rid string, req domain.DecideReviewRequest, _ store.Audit) (*domain.ContractReview, error) {
	r.decided++
	return &domain.ContractReview{ReviewID: rid, ContractID: cid, ReviewKind: r.kind, Status: req.Decision}, nil
}

func TestS1_JurisdictionApprovalNeedsCertifyAndOtherReviewsNeedDecide(t *testing.T) {
	path := "/v1/contracts/c-1/reviews/rv-1/decide"
	run := func(kind, decision string, grants map[string]bool) (*httptest.ResponseRecorder, *q3Authz, *reviewExt) {
		h, st, _ := profileHandler(true)
		st.contracts["c-1"] = &domain.Contract{ContractID: "c-1", LegalEntityID: "le-001", Jurisdiction: "GB", Status: domain.ContractStatusReview}
		g := &q3Authz{grants: grants}
		ext := &reviewExt{kind: kind}
		h.WithLifecycleExt(ext)
		h.authz = g
		w := httptest.NewRecorder()
		newChiRouter(h).ServeHTTP(w, buildRequest(http.MethodPost, path, domain.DecideReviewRequest{Decision: decision, Note: "n"}))
		return w, g, ext
	}
	// Approving a JURISDICTION review asks for CONTRACT_JURISDICTION_CERTIFY and nothing broader.
	w, g, ext := run("JURISDICTION", "APPROVED", map[string]bool{"user-test-01|le-001|CONTRACT_JURISDICTION_CERTIFY": true})
	if w.Code != http.StatusOK || ext.decided != 1 || len(g.asked) != 1 || g.asked[0] != "user-test-01|le-001|CONTRACT_JURISDICTION_CERTIFY" {
		t.Fatalf("certify: %d %s asked %v", w.Code, w.Body, g.asked)
	}
	// The broad decide grant does not certify a jurisdiction.
	for name, grants := range map[string]map[string]bool{
		"broad REVIEW_DECIDE only": {"user-test-01|le-001|CONTRACT_REVIEW_DECIDE": true},
		"wrong entity":             {"user-test-01|le-OTHER|CONTRACT_JURISDICTION_CERTIFY": true},
		"nothing":                  {},
	} {
		w, g, ext := run("JURISDICTION", "APPROVED", grants)
		if w.Code != http.StatusForbidden || ext.decided != 0 || len(g.asked) != 1 || g.asked[0] != "user-test-01|le-001|CONTRACT_JURISDICTION_CERTIFY" {
			t.Errorf("%s: %d asked %v", name, w.Code, g.asked)
		}
	}
	// Anything that is not an approval of a JURISDICTION review is a plain review decision.
	for _, c := range []struct{ kind, decision string }{{"JURISDICTION", "CHANGES_REQUIRED"}, {"FINANCE", "APPROVED"}} {
		w, g, _ := run(c.kind, c.decision, map[string]bool{"user-test-01|le-001|CONTRACT_REVIEW_DECIDE": true})
		if w.Code != http.StatusOK || len(g.asked) != 1 || g.asked[0] != "user-test-01|le-001|CONTRACT_REVIEW_DECIDE" {
			t.Errorf("%v: %d asked %v", c, w.Code, g.asked)
		}
	}
	// Certify permission does not decide other kinds of review.
	if w, _, ext := run("FINANCE", "APPROVED", map[string]bool{"user-test-01|le-001|CONTRACT_JURISDICTION_CERTIFY": true}); w.Code != http.StatusForbidden || ext.decided != 0 {
		t.Errorf("certify must not decide a FINANCE review: %d", w.Code)
	}
}

// ---- L17 historical evidence ----

type fakeHist struct {
	intakes, reviews int
	check            string
	lastReq          domain.IntakeHistoricalEvidenceRequest
	ctx              context.Context
}

func (f *fakeHist) IntakeHistoricalEvidence(_ context.Context, cid string, r domain.IntakeHistoricalEvidenceRequest, check string, a store.Audit) (*domain.HistoricalEvidence, error) {
	f.intakes++
	f.lastReq, f.check = r, check
	return &domain.HistoricalEvidence{EvidenceID: "che-1", ContractID: cid, Provenance: domain.HistoricalProvenance, VerificationStatus: domain.HistoricalUnverified,
		QuarantineStatus: domain.HistoricalQuarantined, IntakenBy: a.ActorID, Notice: domain.HistoricalNotice}, nil
}
func (f *fakeHist) ReviewHistoricalEvidence(ctx context.Context, cid, id string, r domain.ReviewHistoricalEvidenceRequest, a store.Audit) (*domain.HistoricalEvidence, error) {
	f.reviews++
	f.ctx = ctx
	return &domain.HistoricalEvidence{EvidenceID: id, ContractID: cid, QuarantineStatus: domain.HistoricalReleased, VerificationStatus: domain.HistoricalUnverified}, nil
}
func (f *fakeHist) GetHistoricalEvidence(context.Context, string, string) (*domain.HistoricalEvidence, error) {
	return nil, domain.ErrHistoricalEvidenceNotFound
}
func (f *fakeHist) ListHistoricalEvidence(context.Context, string) ([]domain.HistoricalEvidence, error) {
	return []domain.HistoricalEvidence{}, nil
}

func histRig(grants map[string]bool, fh *fakeHist) (http.Handler, *q3Authz, *stubStore) {
	h, st, _ := profileHandler(true)
	st.contracts["c-1"] = &domain.Contract{ContractID: "c-1", LegalEntityID: "le-001", Status: domain.ContractStatusApproved}
	g := &q3Authz{grants: grants}
	h.authz = g
	h.WithHistoricalEvidence(fh)
	return newChiRouter(h), g, st
}

func TestL17_HistoricalEvidenceIntakeIsRestrictedAndUnverified(t *testing.T) {
	path := "/v1/contracts/c-1/historical-evidence"
	body := map[string]interface{}{"source_reference": "archive box 4", "description": "scanned signature page", "executed_on_stated": "2019-03-01"}
	fh := &fakeHist{}
	r, g, st := histRig(map[string]bool{"user-test-01|le-001|CONTRACT_HISTORICAL_EVIDENCE_INTAKE": true}, fh)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, buildRequest(http.MethodPost, path, body))
	b := decodeJSON(t, w)
	if w.Code != http.StatusCreated || b["verification_status"] != "UNVERIFIED" || b["quarantine_status"] != "QUARANTINED" || b["provenance"] != "HISTORICAL_UNVERIFIED" || fh.intakes != 1 {
		t.Fatalf("intake: %d %s", w.Code, w.Body)
	}
	if len(g.asked) != 1 || g.asked[0] != "user-test-01|le-001|CONTRACT_HISTORICAL_EVIDENCE_INTAKE" {
		t.Fatalf("asked %v", g.asked)
	}
	if c := st.contracts["c-1"]; c.Status != domain.ContractStatusApproved || c.ExecutedAt != nil {
		t.Fatalf("intake moved the contract: %+v", c)
	}
	// Denials: no grant, the broad execution-evidence grant, and the review grant do not permit intake.
	for name, grants := range map[string]map[string]bool{
		"none":                    {},
		"execution evidence only": {"user-test-01|le-001|CONTRACT_EXECUTION_EVIDENCE_SUBMIT": true},
		"review grant only":       {"user-test-01|le-001|CONTRACT_HISTORICAL_EVIDENCE_REVIEW": true},
	} {
		fh := &fakeHist{}
		r, _, _ := histRig(grants, fh)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, buildRequest(http.MethodPost, path, body))
		if w.Code != http.StatusForbidden || fh.intakes != 0 {
			t.Errorf("%s: %d", name, w.Code)
		}
	}
	// It can never claim valid execution, and needs a source and a description.
	for name, bad := range map[string]map[string]interface{}{
		"claims valid": {"source_reference": "s", "description": "d", "claims_valid_execution": true},
		"no source":    {"description": "d"},
		"no desc":      {"source_reference": "s"},
		"future date":  {"source_reference": "s", "description": "d", "executed_on_stated": "2999-01-01"},
		"bad hash":     {"source_reference": "s", "description": "d", "document_ref": importVID, "document_sha256": "zz"},
	} {
		fh := &fakeHist{}
		r, _, _ := histRig(map[string]bool{"user-test-01|le-001|CONTRACT_HISTORICAL_EVIDENCE_INTAKE": true}, fh)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, buildRequest(http.MethodPost, path, bad))
		if w.Code != http.StatusUnprocessableEntity || !strings.Contains(w.Body.String(), domain.CodeHistoricalEvidenceInvalid) || fh.intakes != 0 {
			t.Errorf("%s: %d %s", name, w.Code, w.Body)
		}
	}
}

func TestL17_HistoricalEvidenceReview(t *testing.T) {
	path := "/v1/contracts/c-1/historical-evidence/che-1/review"
	body := map[string]interface{}{"expected_version": 1, "decision": "RELEASE_UNVERIFIED", "note": "ok"}
	grants := map[string]bool{"user-test-01|le-001|CONTRACT_HISTORICAL_EVIDENCE_REVIEW": true}
	fh := &fakeHist{}
	r, g, _ := histRig(grants, fh)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, buildRequest(http.MethodPost, path, body))
	b := decodeJSON(t, w)
	if w.Code != http.StatusOK || fh.reviews != 1 || b["verification_status"] != "UNVERIFIED" || len(g.asked) != 1 || g.asked[0] != "user-test-01|le-001|CONTRACT_HISTORICAL_EVIDENCE_REVIEW" {
		t.Fatalf("review: %d %s asked %v", w.Code, w.Body, g.asked)
	}
	if v, ok := store.ExpectedVersion(fh.ctx); !ok || v != 1 {
		t.Fatalf("expected version not carried: %v %v", v, ok)
	}
	// Without a version it is 428; the intake grant does not review; a bad decision is 400.
	r, _, _ = histRig(grants, &fakeHist{})
	w = httptest.NewRecorder()
	r.ServeHTTP(w, buildRequest(http.MethodPost, path, map[string]interface{}{"decision": "RELEASE_UNVERIFIED", "note": "n"}))
	if w.Code != http.StatusPreconditionRequired {
		t.Fatalf("no version: %d", w.Code)
	}
	fh = &fakeHist{}
	r, _, _ = histRig(map[string]bool{"user-test-01|le-001|CONTRACT_HISTORICAL_EVIDENCE_INTAKE": true}, fh)
	w = httptest.NewRecorder()
	r.ServeHTTP(w, buildRequest(http.MethodPost, path, body))
	if w.Code != http.StatusForbidden || fh.reviews != 0 {
		t.Fatalf("intake grant must not review: %d", w.Code)
	}
	r, _, _ = histRig(grants, &fakeHist{})
	w = httptest.NewRecorder()
	r.ServeHTTP(w, buildRequest(http.MethodPost, path, map[string]interface{}{"expected_version": 1, "decision": "ACCEPT", "note": "n"}))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("decision: %d %s", w.Code, w.Body)
	}
}

func TestL17_QuarantineListNeedsItsOwnReadAction(t *testing.T) {
	path := "/v1/contracts/c-1/historical-evidence"
	for name, grants := range map[string]map[string]bool{
		"none": {}, "intake only": {"user-test-01|le-001|CONTRACT_HISTORICAL_EVIDENCE_INTAKE": true}, "review only": {"user-test-01|le-001|CONTRACT_HISTORICAL_EVIDENCE_REVIEW": true},
	} {
		r, _, _ := histRig(grants, &fakeHist{})
		w := httptest.NewRecorder()
		r.ServeHTTP(w, buildRequest(http.MethodGet, path, nil))
		if w.Code != http.StatusForbidden {
			t.Errorf("%s: %d", name, w.Code)
		}
	}
	r, g, _ := histRig(map[string]bool{"user-test-01|le-001|CONTRACT_HISTORICAL_EVIDENCE_READ": true}, &fakeHist{})
	w := httptest.NewRecorder()
	r.ServeHTTP(w, buildRequest(http.MethodGet, path, nil))
	if w.Code != http.StatusOK || len(g.asked) != 1 || g.asked[0] != "user-test-01|le-001|CONTRACT_HISTORICAL_EVIDENCE_READ" {
		t.Fatalf("%d %v", w.Code, g.asked)
	}
}

// A contract with no approved signing profile is still refused by the execution commands; historical intake does not
// change that (the refusal itself is pinned by the signing-authority tests: 422 authority_profile_required).
func TestL17_ExecutionCommandsStayRefusedWithoutAProfile(t *testing.T) {
	h := newTestHandler()
	h.WithAuthorityProfiles(nil, true)
	o := h.evaluateExecutionAuthority(context.Background(), &domain.Contract{ContractID: "c-1", LegalEntityID: "le-1"}, nil, "", "2026-01-01")
	if !o.refused() || o.Code != domain.CodeAuthorityProfileRequired || o.Status != http.StatusUnprocessableEntity {
		t.Fatalf("%+v", o)
	}
}
