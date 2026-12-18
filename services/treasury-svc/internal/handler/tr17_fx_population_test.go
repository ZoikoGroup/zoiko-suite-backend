package handler_test

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"zoiko.io/treasury-svc/internal/domain"
)

// TR-17 (treasury A31): FX exposure counts the entity's balances in the
// exposure currency, records its source population hash, and returns its
// buckets in a fixed order.

func tr17Store(t *testing.T, balanceAge time.Duration) *mockStore {
	t.Helper()
	s := newMockStore()
	s.fxRates = map[string]*domain.FXRate{"EUR/USD": {RateID: "rate-1", CurrencyPair: "EUR/USD", Rate: "1.10", EffectiveAt: time.Now().UTC()}}
	for id, cur := range map[string]string{"eur-1": "EUR", "eur-2": "EUR", "usd-1": "USD"} {
		s.bankAccounts[id] = &domain.BankAccount{BankAccountID: id, TenantID: "tenant-abc", LegalEntityID: "ent-123", CurrencyCode: cur, AccountStatus: domain.BankAccountActive}
	}
	s.bankAccounts["eur-suspended"] = &domain.BankAccount{BankAccountID: "eur-suspended", TenantID: "tenant-abc", LegalEntityID: "ent-123", CurrencyCode: "EUR", AccountStatus: domain.BankAccountSuspended}
	s.bankAccounts["eur-other-entity"] = &domain.BankAccount{BankAccountID: "eur-other-entity", TenantID: "tenant-abc", LegalEntityID: "ent-999", CurrencyCode: "EUR", AccountStatus: domain.BankAccountActive}
	asOf := time.Now().UTC().Add(-balanceAge)
	for id, amt := range map[string]domain.Decimal{"eur-1": "300", "eur-2": "200.25", "usd-1": "999", "eur-suspended": "5000", "eur-other-entity": "7000"} {
		s.cashBalances[id] = &domain.CashBalance{BalanceID: "bal-" + id, BankAccountID: id, AvailableBalance: amt, AsOfTimestamp: asOf}
	}
	return s
}

func tr17Clients() *mockClients {
	now := time.Now().UTC()
	return &mockClients{
		inflowsData:  []domain.ExpectedCashFlow{{Amount: "1000", DueDate: now.AddDate(0, 0, 200), Category: "RECEIVABLE"}, {Amount: "50", DueDate: now.AddDate(0, 0, 10), Category: "RECEIVABLE"}},
		outflowsData: []domain.ExpectedCashFlow{{Amount: "400", DueDate: now.AddDate(0, 0, 10), Category: "PAYABLE"}},
	}
}

const tr17ExposurePath = "/v1/treasury/fx/exposure?legal_entity_id=ent-123&exposure_currency=EUR&functional_currency=USD"

func TestTR17_ExposureCountsBalancesInTheExposureCurrency(t *testing.T) {
	s := tr17Store(t, time.Hour)
	rr := doTransferJSONRequest(t, newTransferRouterWithClients(s, tr17Clients()), http.MethodGet, tr17ExposurePath, nil, "usr-1")
	if rr.Code != http.StatusOK {
		t.Fatalf("exposure: %d %s", rr.Code, rr.Body.String())
	}
	var resp domain.FXExposureResponse
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	// Only ACTIVE EUR accounts of this entity: 300 + 200.25.
	if len(resp.BankBalances) != 2 {
		t.Fatalf("bank balances %+v: want the two ACTIVE EUR accounts of ent-123", resp.BankBalances)
	}
	var current *domain.FXExposureBucket
	for i, b := range resp.Buckets {
		if b.MaturityBucket == domain.FXBucketCurrent {
			current = &resp.Buckets[i]
		}
	}
	if current == nil || current.Category != domain.FXCategoryBankBalance || current.ExposureCurrencyAmount != "500.25" || current.FunctionalCurrencyAmount != "550.275" {
		t.Fatalf("balance bucket %+v, want 500.25 EUR = 550.275 USD", current)
	}
	// 500.25 + 1000 + 50 - 400
	if resp.TotalExposureAmount != "1150.25" {
		t.Fatalf("total exposure %s, want 1150.25", resp.TotalExposureAmount)
	}
	if resp.SourceIsStale || !strings.HasPrefix(resp.SourcePopulationHash, domain.FXSourcePopulationHashVersion) || resp.SourcePopulationCount != 5 {
		t.Fatalf("stale=%v hash=%q count=%d; want fresh, hashed, 5 items", resp.SourceIsStale, resp.SourcePopulationHash, resp.SourcePopulationCount)
	}
	// Fixed order: CURRENT first, then maturity order, then category.
	var order []string
	for _, b := range resp.Buckets {
		order = append(order, b.MaturityBucket+"/"+b.Category)
	}
	if want := "CURRENT/BANK_BALANCE,0-30D/PAYABLE,0-30D/RECEIVABLE,181-365D/RECEIVABLE"; strings.Join(order, ",") != want {
		t.Fatalf("bucket order %v, want %s", order, want)
	}
}

// The same sources give the same buckets and hash on every read.
func TestTR17_ExposureIsReproducible(t *testing.T) {
	s := tr17Store(t, time.Hour)
	r := newTransferRouterWithClients(s, tr17Clients())
	var first string
	for i := 0; i < 20; i++ {
		rr := doTransferJSONRequest(t, r, http.MethodGet, tr17ExposurePath, nil, "usr-1")
		var resp domain.FXExposureResponse
		_ = json.Unmarshal(rr.Body.Bytes(), &resp)
		buckets, _ := json.Marshal(resp.Buckets)
		got := string(buckets) + "|" + resp.SourcePopulationHash
		if i == 0 {
			first = got
		} else if got != first {
			t.Fatalf("read %d differs:\n%s\n%s", i, got, first)
		}
	}
}

// A missing or stale balance marks the exposure stale, and a snapshot
// calculated from it is stale (so it cannot be published).
func TestTR17_AMissingOrStaleBalanceMakesTheExposureStale(t *testing.T) {
	for name, setup := range map[string]func(*mockStore){
		"stale balance":        func(s *mockStore) {},
		"missing balance":      func(s *mockStore) { delete(s.cashBalances, "eur-2") },
		"future-dated balance": func(s *mockStore) {},
	} {
		age := time.Hour
		switch name {
		case "stale balance":
			age = domain.BankBalanceStalenessThreshold + time.Hour
		case "future-dated balance": // ZS-TR-CTO-001 T7: never fresh
			age = -time.Hour
		}
		s := tr17Store(t, age)
		setup(s)
		r := newTransferRouterWithClients(s, tr17Clients())
		rr := doTransferJSONRequest(t, r, http.MethodGet, tr17ExposurePath, nil, "usr-1")
		var resp domain.FXExposureResponse
		_ = json.Unmarshal(rr.Body.Bytes(), &resp)
		if rr.Code != http.StatusOK || !resp.SourceIsStale {
			t.Errorf("%s: %d source_is_stale=%v, want stale", name, rr.Code, resp.SourceIsStale)
		}
		// A missing balance is still a population item: 3 flows, eur-1's
		// balance and eur-2 named as missing.
		if resp.SourcePopulationCount != 5 {
			t.Errorf("%s: population count %d, want 5", name, resp.SourcePopulationCount)
		}
		rr = doTransferJSONRequest(t, r, http.MethodPost, "/v1/treasury/fx/exposure-snapshot/calculate",
			map[string]string{"legal_entity_id": "ent-123", "exposure_currency": "EUR", "functional_currency": "USD", "correlation_id": "c-1"}, "usr-1")
		var snap domain.FXExposureSnapshot
		_ = json.Unmarshal(rr.Body.Bytes(), &snap)
		if rr.Code != http.StatusCreated || !snap.HasStaleComponent {
			t.Errorf("%s: calculate %d has_stale_component=%v, want a stale snapshot", name, rr.Code, snap.HasStaleComponent)
		}
	}
}

func TestTR17_SnapshotAndLineageCarryThePopulation(t *testing.T) {
	s := tr17Store(t, time.Hour)
	r := newTransferRouterWithClients(s, tr17Clients())
	rr := doTransferJSONRequest(t, r, http.MethodPost, "/v1/treasury/fx/exposure-snapshot/calculate",
		map[string]string{"legal_entity_id": "ent-123", "exposure_currency": "EUR", "functional_currency": "USD", "correlation_id": "c-1"}, "usr-1")
	var snap domain.FXExposureSnapshot
	if err := json.Unmarshal(rr.Body.Bytes(), &snap); err != nil || rr.Code != http.StatusCreated {
		t.Fatalf("calculate: %d %s", rr.Code, rr.Body.String())
	}
	if snap.HasStaleComponent || snap.SourcePopulationCount != 5 || !strings.HasPrefix(snap.SourcePopulationHash, "v1:") || len(snap.BankBalances) != 2 {
		t.Fatalf("snapshot %+v", snap)
	}
	rr = doTransferJSONRequest(t, r, http.MethodGet, "/v1/treasury/fx/exposure-snapshot/"+snap.SnapshotID+"/lineage", nil, "usr-1")
	var lineage map[string]any
	_ = json.Unmarshal(rr.Body.Bytes(), &lineage)
	if lineage["source_population_hash"] != snap.SourcePopulationHash || lineage["source_population_count"] != float64(5) {
		t.Fatalf("lineage %v", lineage)
	}
	if bb, _ := lineage["bank_balances"].([]any); len(bb) != 2 {
		t.Fatalf("lineage bank balances %v", lineage["bank_balances"])
	}
}

// Balances that cannot be read fail the calculation; they are never left out.
func TestTR17_UnreadableBalancesFailClosed(t *testing.T) {
	for name, setup := range map[string]func(*mockStore){
		"accounts": func(s *mockStore) { s.listErr = errors.New("db down") },
		"balances": func(s *mockStore) { s.balErr = errors.New("db down") },
	} {
		s := tr17Store(t, time.Hour)
		setup(s)
		rr := doTransferJSONRequest(t, newTransferRouterWithClients(s, tr17Clients()), http.MethodGet, tr17ExposurePath, nil, "usr-1")
		if rr.Code != http.StatusServiceUnavailable {
			t.Errorf("%s unreadable: %d %s, want 503", name, rr.Code, rr.Body.String())
		}
	}
}

// BNK-10 negative path "Cross-entity exposure netted without policy": a
// calculation covers one legal entity. A caller cannot widen the netting
// scope or add entities, and no other entity's flows or balances are used.
func TestTR17_CrossEntityExposureIsNeverNetted(t *testing.T) {
	s := tr17Store(t, time.Hour)
	c := tr17Clients()
	r := newTransferRouterWithClients(s, c)
	rr := doTransferJSONRequest(t, r, http.MethodPost, "/v1/treasury/fx/exposure-snapshot/calculate", map[string]any{
		"legal_entity_id": "ent-123", "exposure_currency": "EUR", "functional_currency": "USD", "correlation_id": "c-net",
		"netting_scope": "GROUP", "legal_entity_ids": []string{"ent-123", "ent-999"},
	}, "usr-1")
	var snap domain.FXExposureSnapshot
	if err := json.Unmarshal(rr.Body.Bytes(), &snap); err != nil || rr.Code != http.StatusCreated {
		t.Fatalf("calculate: %d %s", rr.Code, rr.Body.String())
	}
	if snap.NettingScope != "SINGLE_ENTITY:ent-123" || snap.LegalEntityID != "ent-123" {
		t.Fatalf("netting scope %q entity %q: the caller widened the scope", snap.NettingScope, snap.LegalEntityID)
	}
	for _, asked := range c.forecastAsked {
		if asked != "ent-123|EUR" {
			t.Fatalf("flows were read for %q; only ent-123's EUR flows may be used", asked)
		}
	}
	for _, b := range snap.BankBalances {
		if b.BankAccountID == "eur-other-entity" {
			t.Fatal("another entity's balance was netted into ent-123's exposure")
		}
	}
	// ent-999's 7000 EUR is not in the net: (500.25 + 1000 + 50 - 400) EUR x 1.10.
	if snap.NetExposureAmount != "1265.275" {
		t.Fatalf("net exposure %s, want 1265.275 USD (1150.25 EUR, ent-123 only)", snap.NetExposureAmount)
	}
}
