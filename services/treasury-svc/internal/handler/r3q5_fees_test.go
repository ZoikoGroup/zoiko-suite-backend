package handler_test

// CTO directive ZS-FIN-CTO-003 Q5–Q7: the HTTP side of fee policies and charge bearers.

import (
	"encoding/json"
	"net/http"
	"testing"

	"zoiko.io/treasury-svc/internal/domain"
)

func TestR5_CreateChecksTheChargeBearer(t *testing.T) {
	for name, c := range map[string]struct {
		bearer any
		code   int
		err    string
	}{
		"none":    {nil, http.StatusCreated, ""},
		"our":     {"our", http.StatusCreated, ""},
		"sha":     {"SHA", http.StatusCreated, ""},
		"ben":     {"BEN", http.StatusCreated, ""},
		"unknown": {"ALL", http.StatusBadRequest, "invalid_charge_bearer"},
	} {
		t.Run(name, func(t *testing.T) {
			s := newMockStore()
			seedTransferAccounts(s)
			rr := doTransferJSONRequest(t, newTransferRouter(s, &mockAuthz{allowed: true}, &mockTransferClients{}), http.MethodPost, "/v1/treasury/transfers",
				tr15Body(map[string]any{"charge_bearer": c.bearer}), "maker-1")
			if rr.Code != c.code || (c.err != "" && r3q1Code(rr.Body.String()) != c.err) {
				t.Fatalf("%d %s", rr.Code, rr.Body.String())
			}
			if c.code == http.StatusCreated {
				var tr domain.TreasuryTransfer
				_ = json.Unmarshal(rr.Body.Bytes(), &tr)
				if want, _ := c.bearer.(string); tr.ChargeBearer != map[bool]string{true: "", false: map[string]string{"our": "OUR", "SHA": "SHA", "BEN": "BEN"}[want]}[want == ""] {
					t.Fatalf("bearer %q", tr.ChargeBearer)
				}
			} else if len(s.transfers) != 0 {
				t.Fatal("a transfer was created")
			}
		})
	}
}

func r5Body() map[string]any {
	return map[string]any{"legal_entity_id": "ent-123", "source_bank_identifier": "BANK-1", "currency_code": "USD", "fee_currency": "USD",
		"amount_min": "0", "amount_max": "50000", "charge_bearer": "OUR", "fee_method": "CAPPED", "max_fee": "2.50",
		"effective_from": "2026-01-01", "effective_to": "2999-12-31", "evidence_ref": "schedule", "contract_ref": "agreement-1", "reason": "tariff"}
}

func TestR5_TheFeePolicyEndpoints(t *testing.T) {
	s := newMockStore()
	az := &mockAuthz{allowed: true}
	do := r3q1Register(t, s, az)
	url := "/v1/treasury/fee-policies"
	if code, body := do(http.MethodPost, url, r5Body(), "treasurer-1", ""); code != http.StatusBadRequest || r3q1Code(body) != "invalid_fee_policy" {
		t.Fatalf("no Idempotency-Key: %d %s", code, body)
	}
	bad := r5Body()
	bad["fee_method"] = "QUOTED"
	if code, body := do(http.MethodPost, url, bad, "treasurer-1", "k0"); code != http.StatusBadRequest || r3q1Code(body) != "invalid_fee_policy" {
		t.Fatalf("quoted: %d %s", code, body)
	}
	code, body := do(http.MethodPost, url, r5Body(), "treasurer-1", "k1")
	var pol domain.FeePolicy
	_ = json.Unmarshal([]byte(body), &pol)
	if code != http.StatusCreated || pol.Status != domain.FeePolicyPending || pol.MaxFee != "2.5" || az.lastAction != "TREASURY_FEE_POLICY_MANAGE" {
		t.Fatalf("propose: %d %s (%q)", code, body, az.lastAction)
	}
	if code, _ := do(http.MethodPost, url, r5Body(), "treasurer-1", "k1"); code != http.StatusOK {
		t.Fatalf("replay: %d", code)
	}
	base := url + "/" + pol.PolicyID
	if code, _ := do(http.MethodPost, base+"/reject", map[string]any{}, "cfo-1", ""); code != http.StatusBadRequest {
		t.Fatalf("reject without a note: %d", code)
	}
	if code, body := do(http.MethodPost, base+"/approve", map[string]any{}, "treasurer-1", ""); code != http.StatusForbidden || r3q1Code(body) != "self_approval_forbidden" {
		t.Fatalf("self approval: %d %s", code, body)
	}
	if code, body := do(http.MethodPost, base+"/approve", map[string]any{"note": "checked"}, "cfo-1", ""); code != http.StatusOK || az.lastAction != "TREASURY_FEE_POLICY_APPROVE" {
		t.Fatalf("approve: %d %s (%q)", code, body, az.lastAction)
	}
	if code, body := do(http.MethodPost, base+"/approve", map[string]any{}, "cfo-2", ""); code != http.StatusConflict || r3q1Code(body) != "fee_policy_decided" {
		t.Fatalf("approve twice: %d %s", code, body)
	}
	// An overlapping proposal cannot be activated.
	code, body = do(http.MethodPost, url, r5Body(), "treasurer-1", "k2")
	var second domain.FeePolicy
	_ = json.Unmarshal([]byte(body), &second)
	if code != http.StatusCreated {
		t.Fatalf("second: %d %s", code, body)
	}
	if code, body := do(http.MethodPost, url+"/"+second.PolicyID+"/approve", map[string]any{}, "cfo-1", ""); code != http.StatusConflict || r3q1Code(body) != "fee_policy_overlap" {
		t.Fatalf("overlap: %d %s", code, body)
	}
	if code, _ := do(http.MethodPost, base+"/revoke", map[string]any{}, "cfo-1", ""); code != http.StatusBadRequest {
		t.Fatalf("revoke without a reason: %d", code)
	}
	if code, body := do(http.MethodPost, base+"/revoke", map[string]any{"reason": "tariff changed"}, "cfo-1", ""); code != http.StatusOK {
		t.Fatalf("revoke: %d %s", code, body)
	}
	if code, body := do(http.MethodPost, base+"/revoke", map[string]any{"reason": "again"}, "cfo-1", ""); code != http.StatusConflict || r3q1Code(body) != "fee_policy_not_active" {
		t.Fatalf("revoke twice: %d %s", code, body)
	}
	if code, _ := do(http.MethodPost, url+"/nope/approve", map[string]any{}, "cfo-1", ""); code != http.StatusNotFound {
		t.Fatalf("unknown: %d", code)
	}
	code, body = do(http.MethodGet, url+"?legal_entity_id=ent-123", nil, "viewer-1", "")
	var list []domain.FeePolicy
	_ = json.Unmarshal([]byte(body), &list)
	if code != http.StatusOK || len(list) != 2 || az.lastAction != "TREASURY_POSITIONS_VIEW" {
		t.Fatalf("list: %d %s", code, body)
	}
	if code, _ := do(http.MethodGet, url, nil, "viewer-1", ""); code != http.StatusBadRequest {
		t.Fatalf("list without entity: %d", code)
	}
	denied := r3q1Register(t, newMockStore(), &mockAuthz{allowed: false})
	if code, _ := denied(http.MethodPost, url, r5Body(), "treasurer-1", "k9"); code != http.StatusForbidden {
		t.Fatalf("no permission: %d", code)
	}
}
