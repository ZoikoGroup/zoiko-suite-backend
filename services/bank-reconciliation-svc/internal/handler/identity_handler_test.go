package handler_test

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"zoiko.io/bank-reconciliation-svc/internal/bookpop"
	"zoiko.io/bank-reconciliation-svc/internal/domain"
	"zoiko.io/bank-reconciliation-svc/internal/exact"
	"zoiko.io/bank-reconciliation-svc/internal/handler"
	"zoiko.io/bank-reconciliation-svc/internal/identity"
	svcmiddleware "zoiko.io/bank-reconciliation-svc/internal/middleware"
)

type identityStoreStub struct {
	specErr, getErr, freezeErr error
	existing                   *domain.IdentitySnapshotSummary
	refs                       []domain.IdentityReference
	freezes                    int
	last                       domain.IdentityFreeze
}

func (s *identityStoreStub) IdentitySpec(_ context.Context, _, runID string) (*domain.IdentitySpec, error) {
	if s.specErr != nil {
		return nil, s.specErr
	}
	return &domain.IdentitySpec{RunID: runID, LegalEntityID: "e1", CashAccountCode: "1000", StatementDate: "2026-11-30", References: s.refs}, nil
}
func (s *identityStoreStub) GetIdentitySnapshot(_ context.Context, _, _ string) (*domain.IdentitySnapshotSummary, error) {
	if s.getErr != nil {
		return nil, s.getErr
	}
	if s.existing == nil {
		return nil, domain.ErrIdentitySnapshotNotFrozen
	}
	return s.existing, nil
}
func (s *identityStoreStub) FreezeIdentitySnapshot(_ context.Context, _, runID, _ string, in domain.IdentityFreeze) (*domain.IdentitySnapshotSummary, bool, error) {
	s.freezes++
	s.last = in
	if s.freezeErr != nil {
		return nil, false, s.freezeErr
	}
	return &domain.IdentitySnapshotSummary{RunID: runID, OriginsHash: "h"}, true, nil
}

type originBook struct {
	stubBook
	err   error
	calls int
	last  bookpop.Query
}

func (b *originBook) FetchOrigins(_ context.Context, q bookpop.Query) (*bookpop.OriginPopulation, error) {
	b.calls++
	b.last = q
	if b.err != nil {
		return nil, b.err
	}
	return &bookpop.OriginPopulation{Source: "gl/q", Watermark: "w", Records: []bookpop.OriginRecord{
		{Item: domain.BookItem{RecordID: "r1", JournalID: "j1", Amount: exact.Must("100"), Currency: "EUR"}, System: "s", ObjectType: "t", ObjectID: "PI-1"}}}, nil
}

type aliasStub struct {
	err   error
	calls []string
	hd    identity.Headers
	by    map[string][]identity.Alias
}

func (a *aliasStub) Describe() string { return "payment-status/test" }
func (a *aliasStub) Lookup(_ context.Context, h identity.Headers, ref string) ([]identity.Alias, error) {
	a.calls = append(a.calls, ref)
	a.hd = h
	return a.by[ref], a.err
}

func identityRouter(az handler.AuthZClient, is handler.IdentityStore, aliases identity.Source, book bookpop.Source) chi.Router {
	r := chi.NewRouter()
	r.Use(svcmiddleware.TenantContext())
	h := handler.New(newStubStore(), az, &stubLedger{}, nil, &stubClose{}, zap.NewNop()).WithBookSource(book)
	if is != nil {
		h.WithIdentity(is, aliases)
	}
	handler.RegisterRoutes(r, h)
	return r
}

const freezeIdentityPath = "/v1/reconciliation-runs/run-1/freeze-identity-snapshot"
const getIdentityPath = "/v1/reconciliation-runs/run-1/identity-snapshot"

func TestIdentityRoutes_OffUnlessEnabled(t *testing.T) {
	r := identityRouter(&stubAuthZ{}, nil, nil, &originBook{})
	if rr := doRequest(r, http.MethodPost, freezeIdentityPath, nil, "p1"); rr.Code != http.StatusNotFound {
		t.Fatalf("freeze: %d", rr.Code)
	}
	if rr := doRequest(r, http.MethodGet, getIdentityPath, nil, "p1"); rr.Code != http.StatusNotFound {
		t.Fatalf("get: %d", rr.Code)
	}
}

func TestFreezeIdentity_ReadsBothSourcesAsThePrincipalAndStoresThem(t *testing.T) {
	is := &identityStoreStub{refs: []domain.IdentityReference{{Reference: "BANK-1", LineIDs: []string{"l1", "l2"}}, {Reference: "BANK-2", LineIDs: []string{"l3"}}}}
	al := &aliasStub{by: map[string][]identity.Alias{"BANK-1": {{PaymentID: "pay-1", SourceReference: "PI-1", EvidenceID: "ev-1", EvidenceHash: "h", MappingVersion: "m"}}}}
	bk := &originBook{}
	rr := doRequest(identityRouter(&stubAuthZ{}, is, al, bk), http.MethodPost, freezeIdentityPath, nil, "p1")
	if rr.Code != http.StatusCreated {
		t.Fatalf("got %d %s", rr.Code, rr.Body.String())
	}
	if bk.calls != 1 || bk.last.PrincipalID != "p1" || bk.last.CashAccountCode != "1000" || bk.last.StatementDate != "2026-11-30" {
		t.Fatalf("%+v", bk.last)
	}
	if len(al.calls) != 2 || al.hd.PrincipalID != "p1" || al.hd.LegalEntityID != "e1" {
		t.Fatalf("each distinct reference is looked up once, as the principal: %v %+v", al.calls, al.hd)
	}
	// BANK-1 resolved: one alias per line carrying the reference; BANK-2 resolved to nothing.
	if is.freezes != 1 || len(is.last.Aliases) != 2 || is.last.Aliases[0].PaymentID != "pay-1" || is.last.ReferencesChecked != 2 ||
		len(is.last.Origins) != 1 || is.last.Origins[0].ObjectID != "PI-1" || is.last.AliasSource != "payment-status/test" {
		t.Fatalf("%+v", is.last)
	}
}

func TestFreezeIdentity_AlreadyFrozenReadsNothing(t *testing.T) {
	is := &identityStoreStub{existing: &domain.IdentitySnapshotSummary{RunID: "run-1"}}
	al, bk := &aliasStub{}, &originBook{}
	if rr := doRequest(identityRouter(&stubAuthZ{}, is, al, bk), http.MethodPost, freezeIdentityPath, nil, "p1"); rr.Code != http.StatusOK {
		t.Fatalf("got %d", rr.Code)
	}
	if bk.calls != 0 || len(al.calls) != 0 || is.freezes != 0 {
		t.Fatalf("a repeat must not touch either source: %d %v %d", bk.calls, al.calls, is.freezes)
	}
}

func TestFreezeIdentity_FailsClosed(t *testing.T) {
	refs := []domain.IdentityReference{{Reference: "BANK-1", LineIDs: []string{"l1"}}}
	many := make([]domain.IdentityReference, domain.MaxIdentityReferences+1)
	cases := []struct {
		name string
		is   *identityStoreStub
		al   *aliasStub
		bk   bookpop.Source
		az   handler.AuthZClient
		want int
	}{
		{"no identity pass", &identityStoreStub{specErr: domain.ErrIdentityNotNeeded}, &aliasStub{}, &originBook{}, &stubAuthZ{}, http.StatusConflict},
		{"population not frozen", &identityStoreStub{specErr: domain.ErrRunPopulationNotFrozen}, &aliasStub{}, &originBook{}, &stubAuthZ{}, http.StatusConflict},
		{"not pinned", &identityStoreStub{specErr: domain.ErrRunMatchingRulesNotPinned}, &aliasStub{}, &originBook{}, &stubAuthZ{}, http.StatusNotFound},
		{"too many references", &identityStoreStub{refs: many}, &aliasStub{}, &originBook{}, &stubAuthZ{}, http.StatusUnprocessableEntity},
		{"ledger cannot read origins", &identityStoreStub{refs: refs}, &aliasStub{}, &stubBook{}, &stubAuthZ{}, http.StatusServiceUnavailable},
		{"ledger unavailable", &identityStoreStub{refs: refs}, &aliasStub{}, &originBook{err: domain.ErrBookSourceUnavailable}, &stubAuthZ{}, http.StatusServiceUnavailable},
		{"ledger inconsistent", &identityStoreStub{refs: refs}, &aliasStub{}, &originBook{err: domain.ErrBookSourceInconsistent}, &stubAuthZ{}, http.StatusBadGateway},
		{"payment source unavailable", &identityStoreStub{refs: refs}, &aliasStub{err: domain.ErrIdentityUnavailable}, &originBook{}, &stubAuthZ{}, http.StatusServiceUnavailable},
		{"payment source inconsistent", &identityStoreStub{refs: refs}, &aliasStub{err: domain.ErrIdentityInconsistent}, &originBook{}, &stubAuthZ{}, http.StatusBadGateway},
		{"payment source forbids the principal", &identityStoreStub{refs: refs}, &aliasStub{err: domain.ErrIdentityForbidden}, &originBook{}, &stubAuthZ{}, http.StatusForbidden},
		{"store refuses", &identityStoreStub{refs: refs, freezeErr: domain.ErrRunInvalidTransition}, &aliasStub{}, &originBook{}, &stubAuthZ{}, http.StatusConflict},
		{"not authorised", &identityStoreStub{refs: refs}, &aliasStub{}, &originBook{}, &stubAuthZ{err: errors.New("denied")}, 0},
	}
	for _, c := range cases {
		rr := doRequest(identityRouter(c.az, c.is, c.al, c.bk), http.MethodPost, freezeIdentityPath, nil, "p1")
		if c.want == 0 {
			if rr.Code == http.StatusOK || rr.Code == http.StatusCreated || c.is.freezes != 0 {
				t.Errorf("%s: %d", c.name, rr.Code)
			}
			continue
		}
		if rr.Code != c.want {
			t.Errorf("%s: got %d want %d (%s)", c.name, rr.Code, c.want, rr.Body.String())
		}
		if c.want != http.StatusCreated && c.name != "store refuses" && c.is.freezes != 0 {
			t.Errorf("%s: nothing may be stored after a source failure", c.name)
		}
	}
}

func TestGetIdentity(t *testing.T) {
	r := identityRouter(&stubAuthZ{}, &identityStoreStub{}, &aliasStub{}, &originBook{})
	if rr := doRequest(r, http.MethodGet, getIdentityPath, nil, "p1"); rr.Code != http.StatusNotFound {
		t.Fatalf("not frozen: %d", rr.Code)
	}
	r = identityRouter(&stubAuthZ{}, &identityStoreStub{existing: &domain.IdentitySnapshotSummary{RunID: "run-1"}}, &aliasStub{}, &originBook{})
	if rr := doRequest(r, http.MethodGet, getIdentityPath, nil, "p1"); rr.Code != http.StatusOK {
		t.Fatalf("frozen: %d", rr.Code)
	}
}
