package handler

import (
	"net/http"
	"testing"

	"zoiko.io/filing-tracker-svc/internal/containment"
	"zoiko.io/filing-tracker-svc/internal/domain"
)

// Yash decision Q1, 28 Dec 2026 (not yet ratified by seniors): approving an ENTITY_INITIATED REVOKE is ungated by containment,
// the same as an ENTITY_INITIATED SUSPEND approval. Everything else keeps its gate.

func TestQ1_EntityInitiatedRevokeApproval_SucceedsWhileEngaged_PerEntityAndTenantWide(t *testing.T) {
	for name, g := range map[string]containment.Guard{
		"per-entity switch (change-approval class)": &scopedGuard{entity: "le-1", class: containment.ClassPermitChangeApproval},
		"tenant-wide switch":                        &containEverything{},
		"switch store unavailable":                  &scopedGuard{err: containment.ErrUnavailable},
	} {
		f, _, h := containRig(g)
		f.pending = pcr("REVOKE", "ENTITY_INITIATED")
		w := do(t, h, http.MethodPost, approvePath, "p1", `{}`)
		if w.Code != http.StatusOK {
			t.Errorf("%s: ENTITY_INITIATED REVOKE approval want 200, got %d %s", name, w.Code, w.Body.String())
		}
		if asked := guardAsked(g); len(asked) != 0 {
			t.Errorf("%s: the ungated approval consulted the guard: %v", name, asked)
		}
	}
}

func TestQ1_UnchangedApprovalsStillRefusedWhileEngaged(t *testing.T) {
	for _, c := range []struct {
		name string
		p    []domain.PermitChangeRequest
	}{
		{"AUTHORITY_ORDERED REVOKE", pcr("REVOKE", "AUTHORITY_ORDERED")},
		{"ENTITY_INITIATED REINSTATE", pcr("REINSTATE", "ENTITY_INITIATED")},
		{"AUTHORITY_ORDERED REINSTATE", pcr("REINSTATE", "AUTHORITY_ORDERED")},
		{"AUTHORITY_ORDERED SUSPEND", pcr("SUSPEND", "AUTHORITY_ORDERED")},
	} {
		for gname, g := range map[string]containment.Guard{
			"per-entity": &scopedGuard{entity: "le-1", class: containment.ClassPermitChangeApproval},
			"tenant":     &containEverything{},
		} {
			f, _, h := containRig(g)
			f.pending = c.p
			w := do(t, h, http.MethodPost, approvePath, "p1", `{}`)
			if w.Code != http.StatusLocked || code(t, w) != "containment_active" {
				t.Errorf("%s / %s: want 423 containment_active, got %d %s", c.name, gname, w.Code, w.Body.String())
			}
		}
	}
}

func TestQ1_RenewalStillRefusedWhileEngaged(t *testing.T) {
	for gname, g := range map[string]containment.Guard{
		"per-entity": &scopedGuard{entity: "le-1", class: containment.ClassPermitRenewalAuthorization},
		"tenant":     &containEverything{},
	} {
		_, _, h := containRig(g)
		w := do(t, h, http.MethodPost, "/v1/permits/prm-1/renew", "p1", matrixRenewBody)
		if w.Code != http.StatusLocked || code(t, w) != "containment_active" {
			t.Errorf("renewal / %s: want 423 containment_active, got %d %s", gname, w.Code, w.Body.String())
		}
	}
}

// The ungated approval still meets maker-checker: the store refuses the requester approving their own request.
func TestQ1_EntityInitiatedRevokeApproval_StillMakerChecker(t *testing.T) {
	g := &containEverything{}
	f, _, h := containRig(g)
	f.pending = pcr("REVOKE", "ENTITY_INITIATED")
	f.approveErr = domain.ErrPermitIndependence
	w := do(t, h, http.MethodPost, approvePath, "p1", `{}`)
	if w.Code != http.StatusForbidden || code(t, w) != "independent_actor_required" {
		t.Fatalf("same-person approval: want 403 independent_actor_required, got %d %s", w.Code, w.Body.String())
	}
}

// Authorization still applies to the ungated approval.
func TestQ1_EntityInitiatedRevokeApproval_StillRequiresAuthorization(t *testing.T) {
	f, az, h := containRig(&containEverything{})
	f.pending = pcr("REVOKE", "ENTITY_INITIATED")
	az.err = errDeniedForTest
	if w := do(t, h, http.MethodPost, approvePath, "p1", `{}`); w.Code != http.StatusForbidden {
		t.Fatalf("denied caller: want 403, got %d", w.Code)
	}
}

func TestQ1_ChangeApprovalGated(t *testing.T) {
	for _, c := range []struct {
		kind, action string
		want         bool
	}{
		{"REVOKE", "ENTITY_INITIATED", false},
		{"SUSPEND", "ENTITY_INITIATED", false},
		{"REVOKE", "AUTHORITY_ORDERED", true},
		{"REINSTATE", "ENTITY_INITIATED", true},
		{"REINSTATE", "AUTHORITY_ORDERED", true},
		{"VARIATION", "ENTITY_INITIATED", true},
		{"CORRECTION", "ENTITY_INITIATED", true},
	} {
		if got := domain.ChangeApprovalGated(c.kind, c.action); got != c.want {
			t.Errorf("ChangeApprovalGated(%s,%s)=%v want %v", c.kind, c.action, got, c.want)
		}
	}
}
