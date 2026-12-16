package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"zoiko.io/corporate-actions-svc/internal/domain"
	"zoiko.io/corporate-actions-svc/internal/recordchecks"
)

// fakeChecker answers the checks with whatever a test sets.
type fakeChecker struct {
	doc, hold recordchecks.Result
	asked     []string
}

func (f *fakeChecker) Document(_ context.Context, _ recordchecks.Caller, ref, digest string) recordchecks.Result {
	f.asked = append(f.asked, "document:"+ref+":"+digest)
	return f.doc
}
func (f *fakeChecker) LegalHold(_ context.Context, _ recordchecks.Caller, entity string) recordchecks.Result {
	f.asked = append(f.asked, "hold:"+entity)
	return f.hold
}

func checkRouter(fr *fakeRecords, fc *fakeChecker) http.Handler {
	base := New(newStubStore(), &recordingAuthz{}, &stubEvidenceReq{}, &stubResolutions{}, zap.NewNop())
	r := chi.NewRouter()
	RegisterCorporateRecordRoutes(r, NewCorporateRecordHandler(base, fr).WithChecks(fc))
	return r
}

func plain(kind, result string) recordchecks.Result {
	return recordchecks.Result{Kind: kind, Result: result}
}

const digestA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

const vaultRef = "vault://document-versions/6f1c1c58-6a64-4b0e-9d5c-2f9a3f9c1a11"

var createBody = map[string]interface{}{"legal_entity_id": "le-1", "record_type": "CONSTITUTIONAL_DOCUMENT", "series_key": "articles",
	"title": "Articles", "document_ref": vaultRef, "digest_sha256": digestA}

// A digest the vault contradicts, or a vault version that does not exist, stops the record being created.
func TestCorporateRecord_CreateRefusesADocumentTheVaultContradicts(t *testing.T) {
	for _, res := range []string{domain.CheckMismatch, domain.CheckNotFound} {
		fr := &fakeRecords{}
		h := checkRouter(fr, &fakeChecker{doc: plain(domain.CheckDocument, res)})
		rr := do(h, "POST", "/v1/corporate-records", createBody)
		if rr.Code != http.StatusUnprocessableEntity || fr.created != nil {
			t.Fatalf("%s: %d created=%v %s", res, rr.Code, fr.created, rr.Body)
		}
		var out map[string]interface{}
		_ = json.Unmarshal(rr.Body.Bytes(), &out)
		if out["document_check"] != res {
			t.Fatalf("the refusal must say what the vault said: %v", out)
		}
	}
}

// A verified document is recorded against the new record; one that could not be checked is recorded as NOT_CHECKED
// with its reason and does not stop the record.
func TestCorporateRecord_CreateRecordsTheDocumentCheck(t *testing.T) {
	fr := &fakeRecords{}
	fc := &fakeChecker{doc: recordchecks.Result{Kind: domain.CheckDocument, Result: domain.CheckVerified, Detail: map[string]interface{}{"vault_content_hash": digestA}}}
	rr := do(checkRouter(fr, fc), "POST", "/v1/corporate-records", createBody)
	if rr.Code != http.StatusCreated || len(fr.checks) != 1 {
		t.Fatalf("create: %d checks=%v %s", rr.Code, fr.checks, rr.Body)
	}
	c := fr.checks[0]
	if c.RecordID != "crec-1" || c.Kind != domain.CheckDocument || c.Result != domain.CheckVerified || c.Trigger != domain.TriggerCreate || c.CheckedBy != "principal-test-01" {
		t.Fatalf("recorded check: %+v", c)
	}
	var rec domain.CorporateRecord
	_ = json.Unmarshal(rr.Body.Bytes(), &rec)
	if rec.DocumentCheck != domain.CheckVerified || rec.LegalHold != domain.CheckNotChecked {
		t.Fatalf("markers in the response: doc=%q hold=%q", rec.DocumentCheck, rec.LegalHold)
	}
	if fc.asked[0] != "document:"+vaultRef+":"+digestA {
		t.Fatalf("asked %v", fc.asked)
	}

	fr2 := &fakeRecords{}
	fc2 := &fakeChecker{doc: recordchecks.Result{Kind: domain.CheckDocument, Result: domain.CheckNotChecked, Reason: domain.ReasonUnavailable}}
	rr = do(checkRouter(fr2, fc2), "POST", "/v1/corporate-records", createBody)
	if rr.Code != http.StatusCreated || len(fr2.checks) != 1 || fr2.checks[0].Result != domain.CheckNotChecked || fr2.checks[0].Reason != domain.ReasonUnavailable {
		t.Fatalf("an unavailable vault must not stop the record, and must be recorded as unanswered: %d %v", rr.Code, fr2.checks)
	}
}

// Withdraw, archive and supersede ask the registry first; an active hold refuses the step before the store is reached.
func TestCorporateRecord_AnActiveHoldBlocksWithdrawArchiveAndSupersede(t *testing.T) {
	rec := &domain.CorporateRecord{RecordID: "crec-1", LegalEntityID: "le-1", RecordType: domain.RecordConstitutional}
	blocked := recordchecks.Result{Kind: domain.CheckLegalHold, Result: domain.CheckBlocked,
		Detail: map[string]interface{}{"legal_hold_id": "hold-9", "authority": "High Court"}}
	steps := map[string]struct {
		path string
		body map[string]string
	}{
		"withdraw":  {"/v1/corporate-records/crec-1/withdraw", map[string]string{"reason": "filed in error"}},
		"archive":   {"/v1/corporate-records/crec-1/archive", nil},
		"supersede": {"/v1/corporate-records/crec-1/supersede", map[string]string{"successor_record_id": "crec-2", "effective_from": "2026-02-01"}},
	}
	for name, s := range steps {
		fr := &fakeRecords{rec: rec}
		rr := do(checkRouter(fr, &fakeChecker{hold: blocked}), "POST", s.path, s.body)
		if rr.Code != http.StatusConflict || len(fr.steps) != 0 {
			t.Fatalf("%s under a hold: %d steps=%v %s", name, rr.Code, fr.steps, rr.Body)
		}
		var out map[string]interface{}
		_ = json.Unmarshal(rr.Body.Bytes(), &out)
		if out["legal_hold_id"] != "hold-9" || out["authority"] != "High Court" {
			t.Fatalf("%s: the refusal must name the hold: %v", name, out)
		}
		if len(fr.checks) != 1 || fr.checks[0].Result != domain.CheckBlocked || fr.checks[0].Kind != domain.CheckLegalHold {
			t.Fatalf("%s: the blocked check must be recorded: %+v", name, fr.checks)
		}
	}
}

// A clear answer lets the step through; an unanswered one lets it through too, recorded as NOT_CHECKED with the reason.
func TestCorporateRecord_ClearOrUnansweredHoldCheckLetsTheStepThroughAndIsRecorded(t *testing.T) {
	rec := &domain.CorporateRecord{RecordID: "crec-1", LegalEntityID: "le-1", RecordType: domain.RecordConstitutional}
	for name, res := range map[string]recordchecks.Result{
		"clear":      plain(domain.CheckLegalHold, domain.CheckClear),
		"unanswered": {Kind: domain.CheckLegalHold, Result: domain.CheckNotChecked, Reason: domain.ReasonNotConfigured},
	} {
		fr := &fakeRecords{rec: rec}
		rr := do(checkRouter(fr, &fakeChecker{hold: res}), "POST", "/v1/corporate-records/crec-1/withdraw", map[string]string{"reason": "filed in error"})
		if rr.Code != http.StatusOK || len(fr.steps) != 1 || len(fr.checks) != 1 || fr.checks[0].Result != res.Result || fr.checks[0].Reason != res.Reason ||
			fr.checks[0].Trigger != domain.TriggerWithdraw {
			t.Fatalf("%s: %d steps=%v checks=%+v", name, rr.Code, fr.steps, fr.checks)
		}
	}
}

// verify-digest reports the live vault comparison beside the stored-digest one.
func TestCorporateRecord_VerifyDigestReportsTheVaultComparison(t *testing.T) {
	rec := &domain.CorporateRecord{RecordID: "crec-1", LegalEntityID: "le-1", DocumentRef: vaultRef, DigestSHA256: "aa"}
	fc := &fakeChecker{doc: recordchecks.Result{Kind: domain.CheckDocument, Result: domain.CheckMismatch, Detail: map[string]interface{}{"vault_content_hash": "cc"}}}
	rr := do(checkRouter(&fakeRecords{rec: rec}, fc), "GET", "/v1/corporate-records/crec-1/verify-digest?digest=bb", nil)
	var res domain.DigestCheck
	_ = json.Unmarshal(rr.Body.Bytes(), &res)
	if rr.Code != http.StatusOK || res.Result != "MISMATCH" || res.DocumentCheck != domain.CheckMismatch || res.VaultContentHash != "cc" {
		t.Fatalf("verify digest: %d %+v", rr.Code, res)
	}
	if fc.asked[0] != "document:"+vaultRef+":bb" {
		t.Fatalf("the supplied digest is what is compared with the vault: %v", fc.asked)
	}
}
