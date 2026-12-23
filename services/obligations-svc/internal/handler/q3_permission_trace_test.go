package handler_test

// Round-2 directive Q3 trace tests for LICENCE_DEADLINE_EVALUATE and LICENCE_DEADLINE_PREVIEW. Neither name is an action
// in code or in the access-control registry. Evaluate enforces OBLIGATION_CLOCK_CREATE (registered by migration 000062)
// and preview enforces OBLIGATION_READ, both against the legal entity named in the request, which the handler then
// requires to equal the permit's own entity (422 permit_entity_mismatch). These tests pin that mapping and the deny
// paths; preview never records anything.

import (
	"context"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"zoiko.io/obligations-svc/internal/domain"
	"zoiko.io/obligations-svc/internal/handler"
	svcmiddleware "zoiko.io/obligations-svc/internal/middleware"
)

// q3Authz grants only the exact action names it holds (for any principal) on the entities it lists, and records the
// questions asked.
type q3Authz struct {
	mu     sync.Mutex
	grants map[string]bool // entity|action
	asked  []string
}

func (g *q3Authz) CheckAllowed(_ context.Context, _, entity, _, action, _ string) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	k := entity + "|" + action
	g.asked = append(g.asked, k)
	if g.grants[k] {
		return nil
	}
	return domain.ErrAuthorizationDenied
}

func q3DeadlineRig(t *testing.T, g *q3Authz) *dlRig {
	t.Helper()
	rig := newDeadlineRig(t)
	now := time.Date(2026, 9, 18, 10, 0, 0, 0, time.UTC)
	r := chi.NewRouter()
	r.Use(svcmiddleware.TenantContext())
	h := handler.New(&stubStore{}, &stubValidator{}, g, zap.NewNop())
	h.WithLicenceDeadlines(rig.mem, rig.permits, rig.rules, rig.rules, func() time.Time { return now })
	handler.RegisterRoutes(r, h)
	rig.router = r
	return rig
}

func TestQ3_LicenceDeadline_EvaluateAndPreviewEnforceTheRegisteredActionsForTheRequestEntity(t *testing.T) {
	g := &q3Authz{grants: map[string]bool{licEntity + "|OBLIGATION_CLOCK_CREATE": true, licEntity + "|OBLIGATION_READ": true}}
	rig := q3DeadlineRig(t, g)
	if code, got, body := rig.post(t, "q3-1", dlBody("")); code != http.StatusCreated || !got.Certified {
		t.Fatalf("evaluate allowed: %d %s", code, body)
	}
	if w := rig.do(t, http.MethodPost, "/v1/licence-deadline-evaluations:preview", dlBody(""), nil); w.Code != http.StatusOK {
		t.Fatalf("preview allowed: %d %s", w.Code, w.Body.String())
	}
	if len(g.asked) != 2 || g.asked[0] != licEntity+"|OBLIGATION_CLOCK_CREATE" || g.asked[1] != licEntity+"|OBLIGATION_READ" {
		t.Fatalf("authorization questions = %v", g.asked)
	}
	// Replay: the same idempotency key and body records nothing new.
	before := rig.mem.recs
	if code, _, body := rig.post(t, "q3-1", dlBody("")); code != http.StatusOK && code != http.StatusCreated {
		t.Fatalf("replay: %d %s", code, body)
	}
	if rig.mem.recs != before {
		t.Fatalf("a replayed evaluation recorded a second row (%d -> %d)", before, rig.mem.recs)
	}
}

func TestQ3_LicenceDeadline_DenyPaths(t *testing.T) {
	for name, grants := range map[string]map[string]bool{
		"revoked or never granted": {},
		"wrong entity":             {"eeeeeeee-0000-0000-0000-00000000aaaa|OBLIGATION_CLOCK_CREATE": true, "eeeeeeee-0000-0000-0000-00000000aaaa|OBLIGATION_READ": true},
		"unregistered candidate names only": {licEntity + "|LICENCE_DEADLINE_EVALUATE": true, licEntity + "|LICENCE_DEADLINE_PREVIEW": true},
	} {
		g := &q3Authz{grants: grants}
		rig := q3DeadlineRig(t, g)
		if code, _, body := rig.post(t, "d-"+name, dlBody("")); code != http.StatusForbidden {
			t.Fatalf("%s evaluate: %d %s", name, code, body)
		}
		if w := rig.do(t, http.MethodPost, "/v1/licence-deadline-evaluations:preview", dlBody(""), nil); w.Code != http.StatusForbidden {
			t.Fatalf("%s preview: %d %s", name, w.Code, w.Body.String())
		}
		if rig.mem.recs != 0 || len(rig.rules.calls) != 0 {
			t.Fatalf("%s: a refused request recorded a row or consulted the rule pack", name)
		}
	}
	// Missing scope: read access alone does not allow an evaluation; evaluate access alone does not allow a preview.
	g := &q3Authz{grants: map[string]bool{licEntity + "|OBLIGATION_READ": true}}
	rig := q3DeadlineRig(t, g)
	if code, _, body := rig.post(t, "d-scope", dlBody("")); code != http.StatusForbidden {
		t.Fatalf("read-only evaluate: %d %s", code, body)
	}
	g = &q3Authz{grants: map[string]bool{licEntity + "|OBLIGATION_CLOCK_CREATE": true}}
	rig = q3DeadlineRig(t, g)
	if w := rig.do(t, http.MethodPost, "/v1/licence-deadline-evaluations:preview", dlBody(""), nil); w.Code != http.StatusForbidden {
		t.Fatalf("evaluate-only preview: %d %s", w.Code, w.Body.String())
	}
}

func TestQ3_LicenceDeadline_PermitOfAnotherEntityIsRefusedEvenWhenTheCallerIsGrantedOnTheRequestEntity(t *testing.T) {
	g := &q3Authz{grants: map[string]bool{licEntity + "|OBLIGATION_CLOCK_CREATE": true}}
	rig := q3DeadlineRig(t, g)
	rig.permits.facts.LegalEntityID = "eeeeeeee-0000-0000-0000-0000000000ff"
	if code, _, body := rig.post(t, "q3-x", dlBody("")); code != http.StatusUnprocessableEntity {
		t.Fatalf("cross-entity permit: %d %s", code, body)
	}
	if rig.mem.recs != 0 {
		t.Fatal("a cross-entity evaluation was recorded")
	}
}
