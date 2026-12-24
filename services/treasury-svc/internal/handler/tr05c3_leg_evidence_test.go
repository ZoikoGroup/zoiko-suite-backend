package handler_test

// TR-05c3: the leg evidence endpoints and the journal hold on the legs' bank value date.

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"zoiko.io/treasury-svc/internal/domain"
	"zoiko.io/treasury-svc/internal/handler"
)

type fakeLegs struct {
	legs     *domain.TransferLegs
	replay   bool
	err      error
	linked   []domain.LinkCreditEvidenceParams
	blockers []domain.TreasuryCloseBlocker
	asked    []string // "tenant entity through"
}

func (f *fakeLegs) LinkTransferCreditEvidence(_ context.Context, p domain.LinkCreditEvidenceParams) (*domain.TransferLegs, bool, error) {
	f.linked = append(f.linked, p)
	return f.legs, f.replay, f.err
}

func (f *fakeLegs) TransferLegs(_ context.Context, tenantID, transferID string) (*domain.TransferLegs, error) {
	return f.legs, f.err
}

func (f *fakeLegs) ListTreasuryCloseBlockers(_ context.Context, tenantID, legalEntityID string, through time.Time) ([]domain.TreasuryCloseBlocker, error) {
	f.asked = append(f.asked, tenantID+" "+legalEntityID+" "+through.Format(time.DateOnly))
	return f.blockers, f.err
}

func legsRouter(s *mockStore, authz *mockAuthz, legs handler.TransferLegStore) chi.Router {
	h := handler.New(s, authz, &mockClients{}, &periodRecorder{period: tr16bOpen}, nil, zap.NewNop(), defaultMockCurrency())
	if legs != nil {
		h = h.WithTransferLegs(legs)
	}
	r := chi.NewRouter()
	handler.RegisterRoutes(r, h)
	return r
}

func errCode(t *testing.T, body []byte) string {
	t.Helper()
	var e struct {
		Error string `json:"error"`
	}
	_ = json.Unmarshal(body, &e)
	return e.Error
}

func TestTR05c3_LegEndpointsNeedTheStore(t *testing.T) {
	s := newMockStore()
	tr16bSettled(s)
	r := legsRouter(s, &mockAuthz{allowed: true}, nil)
	for _, c := range []struct{ method, path string }{
		{http.MethodGet, "/v1/treasury/transfers/t1/legs"},
		{http.MethodPost, "/v1/treasury/transfers/t1/legs/credit"},
		{http.MethodGet, "/v1/treasury/close-blockers?legal_entity_id=ent-123&through=2027-03-31"},
	} {
		rr := doTransferJSONRequest(t, r, c.method, c.path, map[string]string{"settlement_id": "s1"}, "ops-1")
		if rr.Code != http.StatusServiceUnavailable || errCode(t, rr.Body.Bytes()) != "transfer_legs_unavailable" {
			t.Errorf("%s %s: %d %s", c.method, c.path, rr.Code, rr.Body.String())
		}
	}
}

func TestTR05c3_GetTransferLegs(t *testing.T) {
	s := newMockStore()
	tr16bSettled(s)
	d := "2027-03-31"
	f := &fakeLegs{legs: &domain.TransferLegs{TransferID: "t1", ValueDate: &d, ReversedCredits: []*domain.TransferLeg{}}}
	rr := doTransferJSONRequest(t, legsRouter(s, &mockAuthz{allowed: true}, f), http.MethodGet, "/v1/treasury/transfers/t1/legs", nil, "viewer-1")
	var got domain.TransferLegs
	if rr.Code != http.StatusOK || json.Unmarshal(rr.Body.Bytes(), &got) != nil || got.ValueDate == nil || *got.ValueDate != d {
		t.Fatalf("legs: %d %s", rr.Code, rr.Body.String())
	}
	authz := &mockAuthz{allowed: false}
	if rr := doTransferJSONRequest(t, legsRouter(s, authz, f), http.MethodGet, "/v1/treasury/transfers/t1/legs", nil, "viewer-1"); rr.Code != http.StatusForbidden {
		t.Fatalf("unauthorized: %d", rr.Code)
	}
}

func TestTR05c3_LinkTheCreditLeg(t *testing.T) {
	s := newMockStore()
	tr16bSettled(s)
	authz := &mockAuthz{allowed: true}
	f := &fakeLegs{legs: &domain.TransferLegs{TransferID: "t1"}}
	r := legsRouter(s, authz, f)
	post := func(body any) (int, string) {
		rr := doTransferJSONRequest(t, r, http.MethodPost, "/v1/treasury/transfers/t1/legs/credit", body, "ops-1")
		return rr.Code, errCode(t, rr.Body.Bytes())
	}
	for _, body := range []any{42, map[string]string{}, map[string]string{"settlement_id": "   "}} {
		if code, e := post(body); code != http.StatusBadRequest || (e != "invalid_json" && e != "missing_field") {
			t.Fatalf("%v: %d %s", body, code, e)
		}
	}
	if len(f.linked) != 0 {
		t.Fatal("a bad request reached the store")
	}
	if code, _ := post(map[string]string{"settlement_id": " set-1 "}); code != http.StatusCreated {
		t.Fatalf("link: %d", code)
	}
	if p := f.linked[0]; p.TenantID != "tenant-abc" || p.TransferID != "t1" || p.SettlementID != "set-1" || p.ActorPrincipalID != "ops-1" {
		t.Fatalf("store got %+v", p)
	}
	if authz.lastAction != "TREASURY_TRANSFER_RESOLVE" {
		t.Fatalf("authorized as %q", authz.lastAction)
	}
	f.replay = true
	if code, _ := post(map[string]string{"settlement_id": "set-1"}); code != http.StatusOK {
		t.Fatalf("replay: %d", code)
	}
	f.replay = false
	for _, c := range []struct {
		err  error
		code int
		e    string
	}{
		{domain.ErrInboundCreditNotFound, http.StatusNotFound, "inbound_credit_not_found"},
		{domain.ErrInboundCreditMismatch, http.StatusUnprocessableEntity, "inbound_credit_mismatch"},
		{domain.ErrInboundCreditLinked, http.StatusConflict, "inbound_credit_linked"},
		{domain.ErrInboundCreditReversed, http.StatusConflict, "inbound_credit_reversed"},
		{domain.ErrLegEvidenceConflict, http.StatusConflict, "leg_evidence_conflict"},
		{domain.ErrCreditLegNotSent, http.StatusConflict, "transfer_not_sent"},
		{domain.ErrCreditLinkerNotIndependent, http.StatusForbidden, "linker_not_independent"},
		{domain.ErrTransferNotFound, http.StatusNotFound, ""},
	} {
		f.err = c.err
		code, e := post(map[string]string{"settlement_id": "set-1"})
		if code != c.code || (c.e != "" && e != c.e) {
			t.Errorf("%v: %d %s, want %d %s", c.err, code, e, c.code, c.e)
		}
	}
}

func TestTR05c3_CloseBlockers(t *testing.T) {
	s := newMockStore()
	authz := &mockAuthz{allowed: true}
	f := &fakeLegs{blockers: []domain.TreasuryCloseBlocker{{Kind: domain.CloseBlockerLegDatesDiffer, TransferID: "t1", AffectsFrom: "2027-03-30"}}}
	r := legsRouter(s, authz, f)
	get := func(q string) (int, string, []byte) {
		rr := doTransferJSONRequest(t, r, http.MethodGet, "/v1/treasury/close-blockers"+q, nil, "controller-1")
		return rr.Code, errCode(t, rr.Body.Bytes()), rr.Body.Bytes()
	}
	for _, q := range []string{"", "?legal_entity_id=ent-123", "?through=2027-03-31", "?legal_entity_id=%20&through=2027-03-31"} {
		if code, e, _ := get(q); code != http.StatusBadRequest || e != "missing_field" {
			t.Errorf("%q: %d %s", q, code, e)
		}
	}
	for _, d := range []string{"2027-02-30", "31/03/2027", "2027-03-31T00:00:00Z"} {
		if code, e, _ := get("?legal_entity_id=ent-123&through=" + d); code != http.StatusBadRequest || e != "invalid_through" {
			t.Errorf("%q: %d %s", d, code, e)
		}
	}
	code, _, body := get("?legal_entity_id=ent-123&through=2027-03-31")
	var got struct {
		LegalEntityID string                        `json:"legal_entity_id"`
		Through       string                        `json:"through"`
		Blockers      []domain.TreasuryCloseBlocker `json:"blockers"`
	}
	if code != http.StatusOK || json.Unmarshal(body, &got) != nil || len(got.Blockers) != 1 || got.Through != "2027-03-31" {
		t.Fatalf("blockers: %d %s", code, body)
	}
	if len(f.asked) != 1 || f.asked[0] != "tenant-abc ent-123 2027-03-31" {
		t.Fatalf("asked %v", f.asked)
	}
	if len(authz.entities) == 0 || authz.entities[len(authz.entities)-1] != "ent-123" {
		t.Fatalf("authorized against %v", authz.entities)
	}
	denied := legsRouter(s, &mockAuthz{allowed: false}, f)
	if rr := doTransferJSONRequest(t, denied, http.MethodGet, "/v1/treasury/close-blockers?legal_entity_id=ent-123&through=2027-03-31", nil, "x"); rr.Code != http.StatusForbidden {
		t.Fatalf("unauthorized: %d", rr.Code)
	}
}

type differingLegs struct{}

func (differingLegs) BankValueDate(context.Context, *domain.TreasuryTransfer) (time.Time, bool, error) {
	return time.Time{}, false, domain.ErrLegValueDatesDiffer
}

type brokenLegs struct{}

func (brokenLegs) BankValueDate(context.Context, *domain.TreasuryTransfer) (time.Time, bool, error) {
	return time.Time{}, false, errors.New("database unavailable")
}

func executeWith(t *testing.T, s *mockStore, tc *periodRecorder, src handler.BankValueDates) (int, string) {
	t.Helper()
	h := handler.New(s, &mockAuthz{allowed: true}, &mockClients{}, tc, nil, zap.NewNop(), defaultMockCurrency()).
		WithDispatchPolicy(allowDispatch{}).WithBankValueDates(src)
	r := chi.NewRouter()
	handler.RegisterRoutes(r, h)
	code, e, _ := r3Execute(t, r)
	return code, e
}

// Legs on different dates hold the journal as the accounting exception; a journal general-ledger-svc already committed
// is still recorded, whatever holds it.
func TestTR05c3_LegsOnDifferentDatesHoldTheJournal(t *testing.T) {
	s := newMockStore()
	tr16bSettled(s)
	tc := &periodRecorder{period: tr16bOpen}
	if code, e := executeWith(t, s, tc, differingLegs{}); code != http.StatusConflict || e != "leg_value_dates_differ" {
		t.Fatalf("execute: %d %s", code, e)
	}
	if len(tc.postedWith) != 0 || tc.resolveCall != 0 || tc.lookups != 1 {
		t.Fatalf("posted %v resolved %d lookups %d", tc.postedWith, tc.resolveCall, tc.lookups)
	}
	tc.found = "journal-earlier"
	if code, e := executeWith(t, s, tc, differingLegs{}); code != http.StatusOK || s.transfers["t1"].SourceJournalID != "journal-earlier" {
		t.Fatalf("recovery: %d %s %q", code, e, s.transfers["t1"].SourceJournalID)
	}

	s2 := newMockStore()
	tr16bSettled(s2)
	tc2 := &periodRecorder{period: tr16bOpen, found: "journal-earlier"}
	if code, e := executeWith(t, s2, tc2, noValueDate{}); code != http.StatusOK || s2.transfers["t1"].SourceJournalID != "journal-earlier" {
		t.Fatalf("held, but already committed in GL: %d %s", code, e)
	}

	s3 := newMockStore()
	tr16bSettled(s3)
	tc3 := &periodRecorder{period: tr16bOpen}
	if code, _ := executeWith(t, s3, tc3, brokenLegs{}); code != http.StatusInternalServerError || tc3.lookups != 0 || len(tc3.postedWith) != 0 {
		t.Fatalf("the evidence unreadable is not a hold: %d lookups %d", code, tc3.lookups)
	}
}
