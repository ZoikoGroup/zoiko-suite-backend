package handler

import (
	"context"
	"net/http"
	"testing"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"zoiko.io/contract-lifecycle-svc/internal/domain"
	"zoiko.io/contract-lifecycle-svc/internal/store"
)

type fakeWorkStore struct {
	store.MatterWorkStore
	called []string
}

func (f *fakeWorkStore) AddWorkstream(context.Context, string, domain.AddWorkstreamRequest, store.Audit) (*domain.Workstream, error) {
	f.called = append(f.called, "add")
	return &domain.Workstream{WorkstreamID: "wst-1"}, nil
}
func (f *fakeWorkStore) ListWorkstreams(context.Context, string) ([]domain.Workstream, error) {
	return []domain.Workstream{{WorkstreamID: "wst-1", Strategy: "settle early"}}, nil
}
func (f *fakeWorkStore) ListMatterParties(context.Context, string) ([]domain.MatterParty, error) {
	return []domain.MatterParty{}, nil
}

func workRig(m *domain.Matter, fs *fakeMatterStore, ws *fakeWorkStore) http.Handler {
	fs.matter = m
	r := chi.NewRouter()
	base := NewMatterHandler(New(newStubStore(), &stubAuthzClient{}, &stubGovernanceLogClient{}, zap.NewNop()), fs, nil)
	RegisterMatterRoutes(r, base)
	RegisterMatterWorkRoutes(r, NewMatterWorkHandler(base, ws))
	return r
}

// Strategy is judged apart from ordinary membership: the role that reads a STANDARD matter does not read it.
func TestMatterWork_StrategyNeedsTheAccessList(t *testing.T) {
	body := domain.AddWorkstreamRequest{Title: "Defence", OwnerPrincipalID: "gc"}
	for class, offList := range map[domain.PrivilegeClass]int{domain.PrivilegeStandard: http.StatusForbidden, domain.PrivilegePrivileged: http.StatusNotFound} {
		m := privileged()
		m.PrivilegeClass = class
		ws := &fakeWorkStore{}
		h := workRig(m, &fakeMatterStore{grants: []domain.AccessGrant{{PrincipalID: "auditor", Role: domain.AccessView, AccessFrom: "2000-01-01"}}}, ws)
		base := "/v1/legal-matters/mtr-1/workstreams"
		if w := call(h, "stranger", http.MethodGet, base, nil); w.Code != offList {
			t.Errorf("%s read off the list: %d, want %d", class, w.Code, offList)
		}
		if w := call(h, "stranger", http.MethodPost, base, body); w.Code != offList {
			t.Errorf("%s write off the list: %d, want %d", class, w.Code, offList)
		}
		if w := call(h, "auditor", http.MethodGet, base, nil); w.Code != http.StatusOK {
			t.Errorf("%s read with a VIEW grant: %d %s", class, w.Code, w.Body)
		}
		if w := call(h, "auditor", http.MethodPost, base, body); w.Code != http.StatusForbidden {
			t.Errorf("%s write with a VIEW grant: %d, want 403", class, w.Code)
		}
		if len(ws.called) != 0 {
			t.Fatalf("%s: a refused write reached the store", class)
		}
		if w := call(h, "gc", http.MethodPost, base, body); w.Code != http.StatusCreated {
			t.Errorf("%s write by the opener: %d %s", class, w.Code, w.Body)
		}
		// Parties follow the ordinary rule.
		want := http.StatusOK
		if class.Restricted() {
			want = http.StatusNotFound
		}
		if w := call(h, "stranger", http.MethodGet, "/v1/legal-matters/mtr-1/parties", nil); w.Code != want {
			t.Errorf("%s parties off the list: %d, want %d", class, w.Code, want)
		}
	}
}

// Closing must not relax a hold restriction, so no configuration lets an outstanding hold through.
func TestMatterWork_HoldsBlockCloseWhateverIsConfigured(t *testing.T) {
	pending := []domain.HoldRequest{{RequestID: "h1", Status: "PENDING"}}
	for name, blockers := range map[string]domain.CloseBlockers{
		"default":            domain.DefaultCloseBlockers(),
		"holds not listed":   {Deadlines: true},
		"nothing configured": {},
	} {
		fs := &fakeMatterStore{matter: privileged(), holdRequests: pending}
		r := chi.NewRouter()
		RegisterMatterRoutes(r, NewMatterHandler(New(newStubStore(), &stubAuthzClient{}, &stubGovernanceLogClient{}, zap.NewNop()), fs, nil).
			WithCloseBlockers(blockers))
		w := call(r, "gc", http.MethodPost, "/v1/legal-matters/mtr-1/close", domain.CloseMatterRequest{CloseBasis: "x"})
		if w.Code != http.StatusUnprocessableEntity {
			t.Errorf("%s: %d %s, want 422", name, w.Code, w.Body)
		}
	}
}
