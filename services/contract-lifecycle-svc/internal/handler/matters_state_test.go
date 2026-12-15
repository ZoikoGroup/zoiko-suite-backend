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

type fakeStateStore struct {
	store.MatterStateStore
	called    []string
	revokeErr error
}

func (f *fakeStateStore) PauseMatter(_ context.Context, id string, _ domain.ReasonRequest, _ store.Audit) (*domain.Matter, error) {
	f.called = append(f.called, "pause")
	return &domain.Matter{MatterID: id, Status: domain.MatterOnHold}, nil
}
func (f *fakeStateStore) ArchiveMatter(_ context.Context, id string, _ domain.ReasonRequest, _ store.Audit) (*domain.Matter, error) {
	f.called = append(f.called, "archive")
	return &domain.Matter{MatterID: id, Status: domain.MatterArchived}, nil
}
func (f *fakeStateStore) UnarchiveMatter(_ context.Context, id string, _ domain.ReasonRequest, _ store.Audit) (*domain.Matter, error) {
	f.called = append(f.called, "unarchive")
	return &domain.Matter{MatterID: id, Status: domain.MatterClosed}, nil
}
func (f *fakeStateStore) GrantMatterAccess(_ context.Context, id string, r domain.GrantAccessRequest, _ string, _ store.Audit) (*domain.AccessGrant, error) {
	f.called = append(f.called, "grant:"+string(r.Role))
	return &domain.AccessGrant{AccessID: "acc-1", MatterID: id, PrincipalID: r.PrincipalID, Role: r.Role}, nil
}
func (f *fakeStateStore) RevokeMatterAccess(_ context.Context, _, _ string, _ domain.ReasonRequest, _ string, _ store.Audit) (*domain.AccessGrant, error) {
	return nil, f.revokeErr
}

type actionRecorder struct{ actions []string }

func (a *actionRecorder) CheckAllowed(_ context.Context, _, _, action string) error {
	a.actions = append(a.actions, action)
	return nil
}

func stateRig(m *domain.Matter, fs *fakeMatterStore, st *fakeStateStore, az AuthZClient) http.Handler {
	fs.matter = m
	r := chi.NewRouter()
	base := NewMatterHandler(New(newStubStore(), az, &stubGovernanceLogClient{}, zap.NewNop()), fs, nil)
	RegisterMatterRoutes(r, base)
	RegisterMatterStateRoutes(r, NewMatterStateHandler(base, st))
	return r
}

func privilegedFor(grants ...domain.AccessGrant) (*domain.Matter, *fakeMatterStore) {
	return privileged(), &fakeMatterStore{grants: grants}
}

func TestMatterState_GrantedPrincipalSeesAPrivilegedMatterButViewCannotChangeIt(t *testing.T) {
	view := domain.AccessGrant{PrincipalID: "auditor", Role: domain.AccessView, AccessFrom: "2000-01-01"}
	edit := domain.AccessGrant{PrincipalID: "editor", Role: domain.AccessEdit, AccessFrom: "2000-01-01"}
	m, fs := privilegedFor(view, edit)
	st := &fakeStateStore{}
	h := stateRig(m, fs, st, &actionRecorder{})

	if w := call(h, "stranger", http.MethodGet, "/v1/legal-matters/mtr-1", nil); w.Code != http.StatusNotFound {
		t.Errorf("a stranger: %d, want 404", w.Code)
	}
	if w := call(h, "auditor", http.MethodGet, "/v1/legal-matters/mtr-1", nil); w.Code != http.StatusOK {
		t.Errorf("a VIEW grant opens the matter for reading: %d %s", w.Code, w.Body)
	}
	for _, p := range []string{"pause", "archive", "unarchive", "access"} {
		w := call(h, "auditor", http.MethodPost, "/v1/legal-matters/mtr-1/"+p, map[string]string{"reason": "r", "principal_id": "x", "role": "VIEW"})
		if w.Code != http.StatusForbidden {
			t.Errorf("%s as a VIEW grant: %d, want 403", p, w.Code)
		}
	}
	if len(st.called) != 0 {
		t.Fatalf("a view-only principal changed something: %v", st.called)
	}
	if w := call(h, "editor", http.MethodPost, "/v1/legal-matters/mtr-1/pause", map[string]string{"reason": "stay"}); w.Code != http.StatusOK {
		t.Errorf("an EDIT grant may pause: %d %s", w.Code, w.Body)
	}
	if w := call(h, "stranger", http.MethodPost, "/v1/legal-matters/mtr-1/pause", map[string]string{"reason": "stay"}); w.Code != http.StatusNotFound {
		t.Errorf("a stranger pausing a privileged matter: %d, want 404", w.Code)
	}
}

func TestMatterState_RoutesNeedTheRightAction(t *testing.T) {
	m := privileged()
	ar := &actionRecorder{}
	h := stateRig(m, &fakeMatterStore{}, &fakeStateStore{}, ar)
	call(h, "gc", http.MethodPost, "/v1/legal-matters/mtr-1/pause", map[string]string{"reason": "r"})
	call(h, "gc", http.MethodPost, "/v1/legal-matters/mtr-1/archive", map[string]string{"reason": "r"})
	call(h, "gc", http.MethodPost, "/v1/legal-matters/mtr-1/unarchive", map[string]string{"reason": "r"})
	call(h, "gc", http.MethodPost, "/v1/legal-matters/mtr-1/access", map[string]string{"principal_id": "p", "role": "VIEW", "reason": "r"})
	want := []string{actionMatterUpdate, actionMatterClose, actionMatterReopen, actionMatterClassify}
	for i, a := range want {
		if i >= len(ar.actions) || ar.actions[i] != a {
			t.Fatalf("actions %v, want %v: unarchive is the HIGH-risk reopen action and access changes need classify", ar.actions, want)
		}
	}
	denied := stateRig(m, &fakeMatterStore{}, &fakeStateStore{}, &stubAuthzClient{deny: true})
	if w := call(denied, "gc", http.MethodPost, "/v1/legal-matters/mtr-1/access", map[string]string{"principal_id": "p", "role": "VIEW", "reason": "r"}); w.Code != http.StatusForbidden {
		t.Errorf("a list owner without the classify grant: %d, want 403", w.Code)
	}
}

func TestMatterState_ValidationAndErrorMapping(t *testing.T) {
	m := privileged()
	st := &fakeStateStore{revokeErr: domain.ErrMatterAccessRevoked}
	h := stateRig(m, &fakeMatterStore{}, st, &actionRecorder{})
	if w := call(h, "gc", http.MethodPost, "/v1/legal-matters/mtr-1/pause", map[string]string{}); w.Code != http.StatusBadRequest {
		t.Errorf("pause without a reason: %d, want 400", w.Code)
	}
	if w := call(h, "gc", http.MethodPost, "/v1/legal-matters/mtr-1/access", map[string]string{"principal_id": "p", "role": "ADMIN", "reason": "r"}); w.Code != http.StatusBadRequest {
		t.Errorf("an unknown role: %d, want 400", w.Code)
	}
	if w := call(h, "gc", http.MethodPost, "/v1/legal-matters/mtr-1/access/acc-1/revoke", map[string]string{"reason": "r"}); w.Code != http.StatusConflict {
		t.Errorf("revoking twice: %d, want 409", w.Code)
	}
	st.revokeErr = domain.ErrMatterAccessNotFound
	if w := call(h, "gc", http.MethodPost, "/v1/legal-matters/mtr-1/access/nope/revoke", map[string]string{"reason": "r"}); w.Code != http.StatusNotFound {
		t.Errorf("unknown grant: %d, want 404", w.Code)
	}
	if w := call(h, "stranger", http.MethodGet, "/v1/legal-matters/mtr-1/access", nil); w.Code != http.StatusNotFound {
		t.Errorf("listing the access list as a stranger: %d, want 404", w.Code)
	}
}

func TestMatterState_IntakeRoutesNeedTheOpenAndCloseActions(t *testing.T) {
	ar := &actionRecorder{}
	h := stateRig(privileged(), &fakeMatterStore{}, &fakeStateStore{}, ar)
	call(h, "gc", http.MethodPost, "/v1/legal-matters/mtr-1/accept-intake", map[string]string{"reason": "in scope"})
	call(h, "gc", http.MethodPost, "/v1/legal-matters/mtr-1/decline-intake", map[string]string{"reason": "out of scope"})
	want := []string{actionMatterOpen, actionMatterClose}
	for i, a := range want {
		if i >= len(ar.actions) || ar.actions[i] != a {
			t.Fatalf("actions %v, want %v", ar.actions, want)
		}
	}
	if w := call(h, "gc", http.MethodPost, "/v1/legal-matters/mtr-1/decline-intake", map[string]string{}); w.Code != http.StatusBadRequest {
		t.Errorf("declining without a reason: %d, want 400", w.Code)
	}
}

func (f *fakeStateStore) AcceptIntake(_ context.Context, id string, _ domain.ReasonRequest, _ store.Audit) (*domain.Matter, error) {
	f.called = append(f.called, "accept-intake")
	return &domain.Matter{MatterID: id, Status: domain.MatterOpen}, nil
}
func (f *fakeStateStore) DeclineIntake(_ context.Context, id string, _ domain.ReasonRequest, _ store.Audit) (*domain.Matter, error) {
	f.called = append(f.called, "decline-intake")
	return &domain.Matter{MatterID: id, Status: domain.MatterClosed}, nil
}
