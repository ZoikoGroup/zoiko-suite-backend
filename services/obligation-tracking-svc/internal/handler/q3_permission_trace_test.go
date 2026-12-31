package handler

// Round-2 directive Q3 trace tests for the two dispute commands that carry a candidate name in the directive
// (OBLIGATION_DISPUTE_DEADLINE_OVERRIDE, OBLIGATION_DISPUTE_RECONCILE). Neither candidate name is a real action: the
// handlers enforce OBLIGATION_DISPUTE_RESOLVE and OBLIGATION_DISPUTE_REVIEW (both registered by access-control
// migration 000083). These tests pin exactly which action, for which legal entity, each command asks about.

import (
	"context"
	"net/http"
	"sync"
	"testing"

	"zoiko.io/obligation-tracking-svc/internal/authz"
	"zoiko.io/obligation-tracking-svc/internal/domain"
)

// grantAuthz allows only the exact (principal, legal entity, action) triples it holds and records every question.
type grantAuthz struct {
	mu     sync.Mutex
	grants map[string]bool
	asked  []string
}

func (g *grantAuthz) CheckAllowed(_ context.Context, principal, entity, action string) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	k := principal + "|" + entity + "|" + action
	g.asked = append(g.asked, k)
	if g.grants[k] {
		return nil
	}
	return authz.ErrAuthorizationDenied
}

type countingDisputes struct {
	*fakeDisputes
	overrides, reconciles int
}

func (c *countingDisputes) RecordDeadlineOverride(ctx context.Context, id string, r domain.DeadlineOverrideRequest) (*domain.Dispute, error) {
	c.overrides++
	return c.fakeDisputes.RecordDeadlineOverride(ctx, id, r)
}
func (c *countingDisputes) ReconcileDispute(ctx context.Context, id string, r domain.ReconcileDisputeRequest) (*domain.Dispute, error) {
	c.reconciles++
	return c.fakeDisputes.ReconcileDispute(ctx, id, r)
}

func overrideBody() domain.DeadlineOverrideRequest {
	return domain.DeadlineOverrideRequest{RevisedDueDate: "2027-01-31", AuthorityReference: "board-res-7", EvidenceRefs: []string{"v://doc-1"}}
}
func reconcileBody() domain.ReconcileDisputeRequest {
	return domain.ReconcileDisputeRequest{Note: "n", EvidenceRefs: []string{"v://doc-1"}}
}

func newQ3Handler(g *grantAuthz) (*Handler, *countingDisputes) {
	c := &countingDisputes{fakeDisputes: &fakeDisputes{}}
	h := newTestHandler().WithDisputes(c)
	h.authz = g
	return h, c
}

func TestQ3_DisputeOverrideAndReconcile_EnforceTheRegisteredActionsForTheDisputeEntity(t *testing.T) {
	base := "/v1/obligation-disputes/dsp-1"
	// The fake dispute belongs to legal entity le-1 and the request principal is p1.
	g := &grantAuthz{grants: map[string]bool{
		"p1|le-1|OBLIGATION_DISPUTE_RESOLVE": true,
		"p1|le-1|OBLIGATION_DISPUTE_REVIEW":  true,
	}}
	h, c := newQ3Handler(g)
	if w := do(h, http.MethodPost, base+"/deadline-override", overrideBody()); w.Code != http.StatusOK {
		t.Fatalf("override allowed: %d %s", w.Code, w.Body.String())
	}
	if w := do(h, http.MethodPost, base+"/reconcile", reconcileBody()); w.Code != http.StatusOK {
		t.Fatalf("reconcile allowed: %d %s", w.Code, w.Body.String())
	}
	want := []string{"p1|le-1|OBLIGATION_DISPUTE_RESOLVE", "p1|le-1|OBLIGATION_DISPUTE_REVIEW"}
	if len(g.asked) != 2 || g.asked[0] != want[0] || g.asked[1] != want[1] {
		t.Fatalf("authorization questions = %v, want %v", g.asked, want)
	}
	if c.overrides != 1 || c.reconciles != 1 {
		t.Fatalf("store calls: overrides=%d reconciles=%d", c.overrides, c.reconciles)
	}
}

func TestQ3_DisputeOverrideAndReconcile_DenyPaths(t *testing.T) {
	base := "/v1/obligation-disputes/dsp-1"
	for _, tc := range []struct {
		name   string
		grants map[string]bool
		path   string
		body   any
	}{
		{"no role at all (revoked)", map[string]bool{}, "/deadline-override", overrideBody()},
		{"no role at all (revoked)", map[string]bool{}, "/reconcile", reconcileBody()},
		{"wrong entity", map[string]bool{"p1|le-OTHER|OBLIGATION_DISPUTE_RESOLVE": true}, "/deadline-override", overrideBody()},
		{"wrong entity", map[string]bool{"p1|le-OTHER|OBLIGATION_DISPUTE_REVIEW": true}, "/reconcile", reconcileBody()},
		// Missing scope: holding the other dispute action is not enough, and the unregistered candidate names grant nothing.
		{"missing scope", map[string]bool{"p1|le-1|OBLIGATION_DISPUTE_REVIEW": true}, "/deadline-override", overrideBody()},
		{"missing scope", map[string]bool{"p1|le-1|OBLIGATION_DISPUTE_RESOLVE": true}, "/reconcile", reconcileBody()},
		{"candidate name only", map[string]bool{
			"p1|le-1|OBLIGATION_DISPUTE_DEADLINE_OVERRIDE": true,
			"p1|le-1|OBLIGATION_DISPUTE_RECONCILE":         true}, "/deadline-override", overrideBody()},
	} {
		h, c := newQ3Handler(&grantAuthz{grants: tc.grants})
		if w := do(h, http.MethodPost, base+tc.path, tc.body); w.Code != http.StatusForbidden {
			t.Fatalf("%s %s: %d, want 403 — %s", tc.name, tc.path, w.Code, w.Body.String())
		}
		if c.overrides != 0 || c.reconciles != 0 {
			t.Fatalf("%s %s: a refused command reached the store", tc.name, tc.path)
		}
	}
}

func TestQ3_DisputeOverrideAndReconcile_ActorMustBeTheCaller(t *testing.T) {
	base := "/v1/obligation-disputes/dsp-1"
	g := &grantAuthz{grants: map[string]bool{
		"p1|le-1|OBLIGATION_DISPUTE_RESOLVE": true,
		"p1|le-1|OBLIGATION_DISPUTE_REVIEW":  true,
	}}
	h, c := newQ3Handler(g)
	o := overrideBody()
	o.OverriddenBy = "someone-else"
	if w := do(h, http.MethodPost, base+"/deadline-override", o); w.Code != http.StatusForbidden {
		t.Fatalf("override impersonation: %d, want 403", w.Code)
	}
	r := reconcileBody()
	r.ReconciledBy = "someone-else"
	if w := do(h, http.MethodPost, base+"/reconcile", r); w.Code != http.StatusForbidden {
		t.Fatalf("reconcile impersonation: %d, want 403", w.Code)
	}
	if c.overrides != 0 || c.reconciles != 0 {
		t.Fatal("an impersonated command reached the store")
	}
}

// Independence from the dispute raiser, replay of a recorded override and the one-shot rule are enforced under the
// row lock in the store and proved against PostgreSQL in store/dispute_case_pg_test.go
// (ErrDisputeSegregationOfDuties, ErrDisputeOverrideExists, ErrDisputeNotReconcilable).
func TestQ3_DisputeOverride_StoreErrorsMapToStableStatuses(t *testing.T) {
	// Handler-level mapping of those store errors: segregation is 403, a replay/wrong status is 409.
	for err, want := range map[error]int{
		domain.ErrDisputeSegregationOfDuties: http.StatusForbidden,
		domain.ErrDisputeOverrideExists:      http.StatusConflict,
	} {
		g := &grantAuthz{grants: map[string]bool{"p1|le-1|OBLIGATION_DISPUTE_RESOLVE": true}}
		c := &errOverrideDisputes{fakeDisputes: &fakeDisputes{}, err: err}
		h := newTestHandler().WithDisputes(c)
		h.authz = g
		if w := do(h, http.MethodPost, "/v1/obligation-disputes/dsp-1/deadline-override", overrideBody()); w.Code != want {
			t.Fatalf("%v: %d, want %d — %s", err, w.Code, want, w.Body.String())
		}
	}
}

type errOverrideDisputes struct {
	*fakeDisputes
	err error
}

func (e *errOverrideDisputes) RecordDeadlineOverride(context.Context, string, domain.DeadlineOverrideRequest) (*domain.Dispute, error) {
	return nil, e.err
}
