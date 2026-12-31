package handler

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"zoiko.io/obligation-tracking-svc/internal/domain"
)

type recordingAuthz struct{ actions []string }

func (r *recordingAuthz) CheckAllowed(_ context.Context, _, _, action string) error {
	r.actions = append(r.actions, action)
	return nil
}

func successorBody(supersedes int) map[string]any {
	return map[string]any{"supersedes_version": supersedes, "outcome_code": "SETTLED", "reason": "settlement signed", "evidence_refs": []string{"v://s"},
		"policy_version": "dp-2", "decision_date": "2026-12-10", "effective_date": "2026-12-20", "remedy_command_refs": []string{"cmd://settle/1"}}
}

func TestQ8_SuccessorRoute_IsItsOwnProtectedCommand_AndMapsErrors(t *testing.T) {
	f := &fakeDisputes{}
	h := newTestHandler().WithDisputes(f)
	rec := &recordingAuthz{}
	h.authz = rec
	path := "/v1/obligation-disputes/dsp-1/successor-decisions"
	w := do(h, http.MethodPost, path, successorBody(0))
	if w.Code != http.StatusCreated || !strings.Contains(w.Body.String(), `"successor_version":1`) {
		t.Fatalf("successor: %d — %s", w.Code, w.Body.String())
	}
	if len(rec.actions) != 1 || rec.actions[0] != "OBLIGATION_DISPUTE_SUCCESSOR_RECORD" {
		t.Fatalf("authorised against %v, want exactly OBLIGATION_DISPUTE_SUCCESSOR_RECORD (not the resolve action)", rec.actions)
	}
	// deny-by-default: a refused authorisation stops the command
	denied := newTestHandler().WithDisputes(f)
	denied.authz = &stubAuthzClient{deny: true}
	if w := do(denied, http.MethodPost, path, successorBody(0)); w.Code != http.StatusForbidden {
		t.Fatalf("denied: %d, want 403", w.Code)
	}
	// request faults
	for name, body := range map[string]map[string]any{
		"free-text outcome": func() map[string]any { b := successorBody(0); b["outcome_code"] = "mostly upheld"; return b }(),
		"WITHDRAWN":         func() map[string]any { b := successorBody(0); b["outcome_code"] = "WITHDRAWN"; return b }(),
		"no supersedes":     func() map[string]any { b := successorBody(0); delete(b, "supersedes_version"); return b }(),
		"no dates":          func() map[string]any { b := successorBody(0); delete(b, "decision_date"); delete(b, "effective_date"); return b }(),
	} {
		if w := do(h, http.MethodPost, path, body); w.Code != http.StatusBadRequest {
			t.Errorf("%s: %d, want 400 — %s", name, w.Code, w.Body.String())
		}
	}
	noEvidence := successorBody(0)
	delete(noEvidence, "evidence_refs")
	if w := do(h, http.MethodPost, path, noEvidence); w.Code != http.StatusUnprocessableEntity {
		t.Errorf("no evidence: %d, want 422", w.Code)
	}
	for err, want := range map[error]int{
		domain.VersionConflict{Current: 2}:   http.StatusConflict,
		domain.ErrDisputeNotDecided:          http.StatusConflict,
		domain.ErrDisputeSegregationOfDuties: http.StatusForbidden,
		domain.ErrDisputeNotFound:            http.StatusNotFound,
	} {
		f.resolveErr = err
		w := do(h, http.MethodPost, path, successorBody(0))
		if w.Code != want {
			t.Errorf("%v: %d, want %d", err, w.Code, want)
		}
		if _, isVC := err.(domain.VersionConflict); isVC && !strings.Contains(w.Body.String(), "version_conflict") {
			t.Errorf("stale version must answer version_conflict: %s", w.Body.String())
		}
	}
}

func TestQ8_ResolveRoute_RefusesWithdrawnAndFreeTextOutcomesAndIncompleteDecisions(t *testing.T) {
	f := &fakeDisputes{}
	h := newTestHandler().WithDisputes(f)
	path := "/v1/obligation-disputes/dsp-1/resolve"
	mut := func(m func(b map[string]any)) map[string]any {
		b := map[string]any{"resolution": "r", "outcome_code": "UPHELD", "policy_version": "p1", "evidence_refs": []string{"v"},
			"decision_date": "2026-12-01", "effective_date": "2026-12-15", "remedy_command_refs": []string{"c"}}
		m(b)
		return b
	}
	if w := do(h, http.MethodPost, path, mut(func(map[string]any) {})); w.Code != http.StatusOK {
		t.Fatalf("control: %d — %s", w.Code, w.Body.String())
	}
	for name, body := range map[string]map[string]any{
		"WITHDRAWN as merits outcome": mut(func(b map[string]any) { b["outcome_code"] = "WITHDRAWN" }),
		"free text":                   mut(func(b map[string]any) { b["outcome_code"] = "agreed in principle" }),
		"lower case":                  mut(func(b map[string]any) { b["outcome_code"] = "upheld" }),
		"no decision date":            mut(func(b map[string]any) { delete(b, "decision_date") }),
		"no effective date":           mut(func(b map[string]any) { delete(b, "effective_date") }),
		"no remedy refs":              mut(func(b map[string]any) { delete(b, "remedy_command_refs") }),
		"partial without items":       mut(func(b map[string]any) { b["outcome_code"] = "PARTIALLY_UPHELD" }),
	} {
		if w := do(h, http.MethodPost, path, body); w.Code != http.StatusBadRequest {
			t.Errorf("%s: %d, want 400 — %s", name, w.Code, w.Body.String())
		}
	}
	if w := do(h, http.MethodPost, path, mut(func(b map[string]any) {
		b["outcome_code"] = "PARTIALLY_UPHELD"
		b["scope_items"] = []map[string]string{{"issue": "penalty", "reason": "on time"}}
	})); w.Code != http.StatusOK {
		t.Errorf("complete PARTIALLY_UPHELD: %d — %s", w.Code, w.Body.String())
	}
}

// L12: stable reason codes on the resolve route.
func TestL12_ResolveRoute_StableReasonCodes(t *testing.T) {
	h := newTestHandler().WithDisputes(&fakeDisputes{})
	path := "/v1/obligation-disputes/dsp-1/resolve"
	base := func(outcome string) map[string]any {
		return map[string]any{"resolution": "r", "outcome_code": outcome, "policy_version": "p1", "evidence_refs": []string{"v"},
			"decision_date": "2026-12-01", "effective_date": "2026-12-15", "remedy_command_refs": []string{"c"}}
	}
	for _, o := range []string{"UPHELD", "SETTLED"} {
		b := base(o)
		delete(b, "remedy_command_refs")
		if w := do(h, http.MethodPost, path, b); w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "remedy_reference_required") {
			t.Errorf("%s without remedy: %d — %s", o, w.Code, w.Body.String())
		}
	}
	b := base("REJECTED")
	b["resolution"] = " "
	if w := do(h, http.MethodPost, path, b); w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "rejection_reason_required") {
		t.Errorf("REJECTED without reason: %d — %s", w.Code, w.Body.String())
	}
	b = base("REJECTED")
	delete(b, "evidence_refs")
	if w := do(h, http.MethodPost, path, b); w.Code != http.StatusUnprocessableEntity || !strings.Contains(w.Body.String(), "evidence_required") {
		t.Errorf("REJECTED without evidence: %d — %s", w.Code, w.Body.String())
	}
}
