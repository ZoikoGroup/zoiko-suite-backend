package handler_test

// CTO directive ZS-FIN-CTO-003 Q1/Q2: the HTTP side of transfer types and the type register.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"zoiko.io/treasury-svc/internal/domain"
	"zoiko.io/treasury-svc/internal/handler"
	svcmiddleware "zoiko.io/treasury-svc/internal/middleware"
)

func r3q1Code(body string) string {
	var e struct {
		Error string `json:"error"`
	}
	_ = json.Unmarshal([]byte(body), &e)
	return e.Error
}

// A transfer may be drafted without a type; a type given must be known, enableable and fit the accounts.
func TestR3Q1_CreateChecksTheType(t *testing.T) {
	for name, c := range map[string]struct {
		typ   any
		cross bool
		code  int
		err   string
	}{
		"none":                    {nil, false, http.StatusCreated, ""},
		"sweep":                   {"sweep", false, http.StatusCreated, ""},
		"unknown":                 {"LOAN", false, http.StatusBadRequest, "invalid_transfer_type"},
		"pooling":                 {"POOLING", false, http.StatusUnprocessableEntity, "transfer_type_disabled"},
		"debt":                    {"DEBT_REPAYMENT", false, http.StatusUnprocessableEntity, "transfer_type_disabled"},
		"funding within entity":   {"INTERCOMPANY_FUNDING", false, http.StatusUnprocessableEntity, "transfer_type_account_mismatch"},
		"sweep across entities":   {"SWEEP", true, http.StatusUnprocessableEntity, "transfer_type_account_mismatch"},
		"funding across entities": {"INTERCOMPANY_FUNDING", true, http.StatusCreated, ""},
	} {
		t.Run(name, func(t *testing.T) {
			s := newMockStore()
			seedTransferAccounts(s)
			if c.cross {
				s.bankAccounts["tgt-dec"].LegalEntityID = "ent-999"
			}
			body := tr15Body(map[string]any{"transfer_type": c.typ})
			rr := doTransferJSONRequest(t, newTransferRouter(s, &mockAuthz{allowed: true}, &mockTransferClients{}), http.MethodPost, "/v1/treasury/transfers", body, "maker-1")
			if rr.Code != c.code || (c.err != "" && r3q1Code(rr.Body.String()) != c.err) {
				t.Fatalf("%d %s, want %d %s", rr.Code, rr.Body.String(), c.code, c.err)
			}
			if c.code == http.StatusCreated {
				var tr domain.TreasuryTransfer
				_ = json.Unmarshal(rr.Body.Bytes(), &tr)
				want := ""
				if c.typ != nil {
					want = strings.ToUpper(c.typ.(string))
				}
				if tr.TransferType != want {
					t.Fatalf("type %q, want %q", tr.TransferType, want)
				}
			} else if len(s.transfers) != 0 {
				t.Fatal("a transfer was created")
			}
		})
	}
}

func r3q1Register(t *testing.T, s *mockStore, az *mockAuthz) func(method, path string, body any, by, key string) (int, string) {
	r := newTransferRouter(s, az, &mockTransferClients{})
	return func(method, path string, body any, by, key string) (int, string) {
		t.Helper()
		req := doTransferJSONRequestKeyed(t, r, method, path, body, by, key)
		return req.Code, req.Body.String()
	}
}

func TestR3Q1_TheRegisterEndpoints(t *testing.T) {
	s := newMockStore()
	az := &mockAuthz{allowed: true}
	do := r3q1Register(t, s, az)
	propose := map[string]any{"legal_entity_id": "ent-123", "transfer_type": "sweep", "evidence_ref": "board-res-7", "reason": "own-account sweeps"}

	if code, body := do(http.MethodPost, "/v1/treasury/transfer-types/enablements", propose, "treasurer-1", ""); code != http.StatusBadRequest || r3q1Code(body) != "invalid_type_enablement" {
		t.Fatalf("no Idempotency-Key: %d %s", code, body)
	}
	code, body := do(http.MethodPost, "/v1/treasury/transfer-types/enablements", propose, "treasurer-1", "k1")
	var e domain.TransferTypeEnablement
	_ = json.Unmarshal([]byte(body), &e)
	if code != http.StatusCreated || e.TransferType != domain.TransferTypeSweep || e.Status != domain.TypeEnablementPending || az.lastAction != "TREASURY_TRANSFER_TYPE_MANAGE" {
		t.Fatalf("propose: %d %s (action %q)", code, body, az.lastAction)
	}
	if code, _ := do(http.MethodPost, "/v1/treasury/transfer-types/enablements", propose, "treasurer-1", "k1"); code != http.StatusOK {
		t.Fatalf("replay: %d", code)
	}
	for name, b := range map[string]map[string]any{
		"pooling":     {"legal_entity_id": "ent-123", "transfer_type": "POOLING", "evidence_ref": "x", "reason": "y"},
		"no evidence": {"legal_entity_id": "ent-123", "transfer_type": "SWEEP", "reason": "y"},
		"no entity":   {"transfer_type": "SWEEP", "evidence_ref": "x", "reason": "y"},
	} {
		if code, body := do(http.MethodPost, "/v1/treasury/transfer-types/enablements", b, "treasurer-1", "k-"+name); code < 400 || code >= 500 {
			t.Fatalf("%s: %d %s", name, code, body)
		}
	}
	base := "/v1/treasury/transfer-types/enablements/" + e.EnablementID
	if code, body := do(http.MethodPost, base+"/reject", map[string]any{}, "cfo-1", ""); code != http.StatusBadRequest {
		t.Fatalf("reject without a note: %d %s", code, body)
	}
	if code, body := do(http.MethodPost, base+"/approve", map[string]any{}, "treasurer-1", ""); code != http.StatusForbidden || r3q1Code(body) != "self_approval_forbidden" {
		t.Fatalf("self approval: %d %s", code, body)
	}
	if code, body := do(http.MethodPost, base+"/approve", map[string]any{"note": "evidence checked"}, "cfo-1", ""); code != http.StatusOK || az.lastAction != "TREASURY_TRANSFER_TYPE_APPROVE" {
		t.Fatalf("approve: %d %s (action %q)", code, body, az.lastAction)
	}
	if code, body := do(http.MethodPost, base+"/approve", map[string]any{}, "cfo-2", ""); code != http.StatusConflict || r3q1Code(body) != "type_enablement_decided" {
		t.Fatalf("approve twice: %d %s", code, body)
	}
	if code, _ := do(http.MethodPost, base+"/revoke", map[string]any{}, "cfo-1", ""); code != http.StatusBadRequest {
		t.Fatalf("revoke without a reason: %d", code)
	}
	if code, body := do(http.MethodPost, base+"/revoke", map[string]any{"reason": "mandate withdrawn"}, "cfo-1", ""); code != http.StatusOK || az.lastAction != "TREASURY_TRANSFER_TYPE_APPROVE" {
		t.Fatalf("revoke: %d %s", code, body)
	}
	if code, body := do(http.MethodPost, base+"/revoke", map[string]any{"reason": "again"}, "cfo-1", ""); code != http.StatusConflict || r3q1Code(body) != "type_enablement_not_active" {
		t.Fatalf("revoke twice: %d %s", code, body)
	}
	if code, _ := do(http.MethodPost, "/v1/treasury/transfer-types/enablements/nope/approve", map[string]any{}, "cfo-1", ""); code != http.StatusNotFound {
		t.Fatalf("unknown: %d", code)
	}
	code, body = do(http.MethodGet, "/v1/treasury/transfer-types/enablements?legal_entity_id=ent-123", nil, "viewer-1", "")
	var list []domain.TransferTypeEnablement
	_ = json.Unmarshal([]byte(body), &list)
	if code != http.StatusOK || len(list) != 1 || list[0].Status != domain.TypeEnablementRevoked || az.lastAction != "TREASURY_POSITIONS_VIEW" {
		t.Fatalf("list: %d %s", code, body)
	}
	if code, _ := do(http.MethodGet, "/v1/treasury/transfer-types/enablements", nil, "viewer-1", ""); code != http.StatusBadRequest {
		t.Fatalf("list without entity: %d", code)
	}
	// Without the permission, nothing is proposed.
	denied := r3q1Register(t, newMockStore(), &mockAuthz{allowed: false})
	if code, _ := denied(http.MethodPost, "/v1/treasury/transfer-types/enablements", propose, "treasurer-1", "k9"); code != http.StatusForbidden {
		t.Fatalf("no permission: %d", code)
	}
}

// The release check: an untyped transfer is not dispatched; a typed one whose enablements are active passes the type
// check and is then refused for the missing calendar; a revoked enablement blocks it.
func TestR3Q1_ReleaseChecksTheTypeRegister(t *testing.T) {
	s := newMockStore()
	s.types.rows = []*domain.TransferTypeEnablement{{EnablementID: "en-a", Status: domain.TypeEnablementActive}, {EnablementID: "en-b", Status: domain.TypeEnablementActive}}
	s.fees.rows = []*domain.FeePolicy{{PolicyID: "fp-a", Status: domain.FeePolicyActive, EffectiveFrom: "2000-01-01", EffectiveTo: "2999-12-31"}}
	p := handler.NewTypeRegisterDispatchPolicy(s, nil)
	now := time.Now()
	for name, tc := range map[string]struct {
		tr   domain.TreasuryTransfer
		edit func()
		want error
	}{
		"untyped":            {domain.TreasuryTransfer{}, nil, domain.ErrTransferTypeRequired},
		"sweep in order":     {domain.TreasuryTransfer{TransferType: domain.TransferTypeSweep, SourceTypeEnablementID: "en-a", FeePolicyID: "fp-a"}, nil, domain.ErrDispatchCutoffUnverified},
		"no fee policy":      {domain.TreasuryTransfer{TransferType: domain.TransferTypeSweep, SourceTypeEnablementID: "en-a"}, nil, domain.ErrFeePolicyNotActive},
		"fee policy revoked": {domain.TreasuryTransfer{TransferType: domain.TransferTypeSweep, SourceTypeEnablementID: "en-a", FeePolicyID: "fp-a"}, func() { s.fees.rows[0].Status = domain.FeePolicyRevoked }, domain.ErrFeePolicyNotActive},
		"fee policy expired": {domain.TreasuryTransfer{TransferType: domain.TransferTypeSweep, SourceTypeEnablementID: "en-a", FeePolicyID: "fp-a"}, func() { s.fees.rows[0].EffectiveTo = "2000-12-31" }, domain.ErrFeePolicyNotActive},
		"no enablement":      {domain.TreasuryTransfer{TransferType: domain.TransferTypeSweep}, nil, domain.ErrTypeEnablementNotActive},
		"funding, one side":  {domain.TreasuryTransfer{TransferType: domain.TransferTypeIntercompanyFund, IsCrossEntity: true, SourceTypeEnablementID: "en-a"}, nil, domain.ErrTypeEnablementNotActive},
		"funding in order":   {domain.TreasuryTransfer{TransferType: domain.TransferTypeIntercompanyFund, IsCrossEntity: true, SourceTypeEnablementID: "en-a", TargetTypeEnablementID: "en-b", FeePolicyID: "fp-a"}, nil, domain.ErrDispatchCutoffUnverified},
		"revoked":            {domain.TreasuryTransfer{TransferType: domain.TransferTypeSweep, SourceTypeEnablementID: "en-a"}, func() { s.types.rows[0].Status = domain.TypeEnablementRevoked }, domain.ErrTypeEnablementNotActive},
		"mismatch":           {domain.TreasuryTransfer{TransferType: domain.TransferTypeSweep, IsCrossEntity: true, SourceTypeEnablementID: "en-b"}, nil, domain.ErrTransferTypeAccountMismatch},
	} {
		s.types.rows[0].Status = domain.TypeEnablementActive
		s.fees.rows[0].Status, s.fees.rows[0].EffectiveTo = domain.FeePolicyActive, "2999-12-31"
		if tc.edit != nil {
			tc.edit()
		}
		if _, err := p.CheckDispatch(context.Background(), &tc.tr, nil, "", now); !errors.Is(err, tc.want) {
			t.Errorf("%s: %v, want %v", name, err, tc.want)
		}
	}
	s.types.err = errors.New("db down")
	if _, err := p.CheckDispatch(context.Background(), &domain.TreasuryTransfer{TransferType: domain.TransferTypeSweep, SourceTypeEnablementID: "en-a"}, nil, "", now); err == nil || errors.Is(err, domain.ErrDispatchCutoffUnverified) {
		t.Fatalf("register unreadable: %v", err)
	}
}

// Execute answers a revoked enablement with its own code.
func TestR3Q1_ExecuteRefusesARevokedType(t *testing.T) {
	s := newMockStore()
	tr15Approved(s, time.Now().UTC().Format(time.DateOnly), "fund payroll")
	tr := s.transfers["t1"]
	tr.TransferType, tr.SourceTypeEnablementID, tr.FeePolicyID = domain.TransferTypeSweep, "en-a", "fp-a"
	s.types.rows = []*domain.TransferTypeEnablement{{EnablementID: "en-a", Status: domain.TypeEnablementRevoked}}
	s.fees.rows = []*domain.FeePolicy{{PolicyID: "fp-a", Status: domain.FeePolicyActive, EffectiveFrom: "2000-01-01", EffectiveTo: "2999-12-31"}}
	r := productionRouterWithPolicy(s, handler.NewTypeRegisterDispatchPolicy(s, nil))
	if code, e, _ := r3Execute(t, r); code != http.StatusConflict || e != "transfer_type_revoked" {
		t.Fatalf("revoked: %d %s", code, e)
	}
	s.types.rows[0].Status = domain.TypeEnablementActive
	if code, e, _ := r3Execute(t, r); code != http.StatusConflict || e != "cutoff_unverified" {
		t.Fatalf("type in order, no calendar: %d %s", code, e)
	}
}

func productionRouterWithPolicy(s *mockStore, p handler.DispatchPolicy) chi.Router {
	h := handler.New(s, &mockAuthz{allowed: true}, &mockClients{}, &capturingTransferClients{}, nil, zap.NewNop(), defaultMockCurrency()).WithDispatchPolicy(p)
	r := chi.NewRouter()
	handler.RegisterRoutes(r, h)
	return r
}

func doTransferJSONRequestKeyed(t *testing.T, r http.Handler, method, path string, body any, principalID, key string) *httptest.ResponseRecorder {
	t.Helper()
	var buf bytes.Buffer
	if body != nil {
		_ = json.NewEncoder(&buf).Encode(body)
	}
	req := httptest.NewRequest(method, path, &buf)
	req.Header.Set("X-Tenant-Id", "tenant-abc")
	req.Header.Set("X-Principal-Id", principalID)
	if key != "" {
		req.Header.Set("Idempotency-Key", key)
	}
	rr := httptest.NewRecorder()
	r.ServeHTTP(rr, req.WithContext(svcmiddleware.WithTenant(req.Context(), "tenant-abc")))
	return rr
}

// Q3: the release is by someone other than the maker, approver and authorizer; refused before anything is sent.
func TestR3Q3_TheExecutorIsIndependent(t *testing.T) {
	for _, who := range []string{"maker-1", "checker-1", "authorizer-1"} {
		s := newMockStore()
		tr15Approved(s, time.Now().UTC().Format(time.DateOnly), "fund payroll")
		s.transfers["t1"].AuthorizerPrincipalID = "authorizer-1"
		clients := &capturingTransferClients{}
		rr := doTransferJSONRequest(t, newTransferRouter(s, &mockAuthz{allowed: true}, clients), http.MethodPost, "/v1/treasury/transfers/t1/execute", nil, who)
		if rr.Code != http.StatusForbidden || r3q1Code(rr.Body.String()) != "executor_not_independent" || clients.lastFingerprint != "" || len(s.liquidityChecks) != 0 {
			t.Fatalf("%s: %d %s", who, rr.Code, rr.Body.String())
		}
	}
}
