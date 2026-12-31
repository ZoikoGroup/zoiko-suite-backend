package handler

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"zoiko.io/contract-lifecycle-svc/internal/domain"
)

func createReq(j string, notice *int) domain.CreateContractRequest {
	return domain.CreateContractRequest{
		LegalEntityID: "le-001", ContractType: domain.ContractTypeMSA, Title: "T",
		CounterpartyID: "cp-1", EffectiveFrom: "2026-01-01", Currency: "USD",
		CreatedBy: "user-test-01", Jurisdiction: j, RenewalNoticeDays: notice,
		TemplateID: "tpl-1", AutoRenew: true,
	}
}

func TestCreateContract_StoresNormalisedMetadata(t *testing.T) {
	h := newTestHandler()
	n := 60
	w := httptest.NewRecorder()
	h.CreateContract(w, buildRequest(http.MethodPost, "/v1/contracts", createReq(" gb ", &n)))
	if w.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", w.Code, w.Body.String())
	}
	var c domain.Contract
	_ = json.NewDecoder(w.Body).Decode(&c)
	if c.Jurisdiction != "GB" || c.TemplateID != "tpl-1" || !c.AutoRenew || c.RenewalNoticeDays == nil || *c.RenewalNoticeDays != 60 {
		t.Errorf("metadata not carried: %+v", c)
	}
}

func TestCreateContract_RejectsBadMetadata(t *testing.T) {
	h := newTestHandler()
	bad := 9999
	// A malformed jurisdiction identifier is 422 (CTO directive Q9); a bad notice period stays 400.
	for name, tc := range map[string]struct {
		req  domain.CreateContractRequest
		want int
	}{
		"jurisdiction": {createReq("not valid!", nil), http.StatusUnprocessableEntity},
		"notice":       {createReq("GB", &bad), http.StatusBadRequest},
	} {
		w := httptest.NewRecorder()
		h.CreateContract(w, buildRequest(http.MethodPost, "/v1/contracts", tc.req))
		if w.Code != tc.want {
			t.Errorf("%s: expected %d, got %d", name, tc.want, w.Code)
		}
	}
}

func TestListContracts_JurisdictionFilter(t *testing.T) {
	w, st := listWith(t, "jurisdiction=us-de")
	if w.Code != http.StatusOK || st.lastFilter.Jurisdiction != "US-DE" {
		t.Fatalf("got %d, filter %+v", w.Code, st.lastFilter)
	}
	w, _ = listWith(t, "jurisdiction=bad%20one")
	if w.Code != http.StatusBadRequest {
		t.Errorf("expected 400, got %d", w.Code)
	}
}

func TestRecordExecution_DocumentHash(t *testing.T) {
	vault := "vault-1"
	good := strings.Repeat("0f", 32)

	_, router := gateFixture(t, &stubSigner{})
	body := execBody()
	body.DocumentVaultID, body.DocumentHash = &vault, "SHA256:"+strings.ToUpper(good)
	w := do(router, http.MethodPost, "/v1/contracts/ctr-001/record-execution", body, "")
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
	}
	var c domain.Contract
	_ = json.Unmarshal(w.Body.Bytes(), &c)
	if c.DocumentHash == nil || *c.DocumentHash != good {
		t.Errorf("hash not normalised/stored: %v", c.DocumentHash)
	}

	_, router = gateFixture(t, &stubSigner{})
	body = execBody()
	body.DocumentHash = good // no vault id
	w = do(router, http.MethodPost, "/v1/contracts/ctr-001/record-execution", body, "")
	if w.Code != http.StatusBadRequest {
		t.Errorf("hash without vault id: expected 400, got %d", w.Code)
	}
	body.DocumentVaultID, body.DocumentHash = &vault, "xyz"
	w = do(router, http.MethodPost, "/v1/contracts/ctr-001/record-execution", body, "")
	if w.Code != http.StatusBadRequest {
		t.Errorf("malformed hash: expected 400, got %d", w.Code)
	}
}
