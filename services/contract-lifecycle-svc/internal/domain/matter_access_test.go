package domain

import (
	"testing"
	"time"
)

func restricted() Matter {
	return Matter{MatterID: "m1", OpenedBy: "gc", PrivilegeClass: PrivilegePrivileged}
}

func TestAccessGrant_LetsAPrincipalInOnlyWhileActive(t *testing.T) {
	m := restricted()
	now := time.Now()
	view := AccessGrant{PrincipalID: "audit", Role: AccessView, AccessFrom: "2026-03-01", AccessUntil: "2026-03-31"}
	if m.OnAccessList("audit", nil, "2026-02-28", view) {
		t.Error("a grant that has not started lets nobody in")
	}
	if !m.OnAccessList("audit", nil, "2026-03-15", view) {
		t.Error("an active grant lets its principal in")
	}
	if m.OnAccessList("audit", nil, "2026-04-01", view) {
		t.Error("an expired grant lets nobody in")
	}
	revoked := view
	revoked.RevokedAt = &now
	if m.OnAccessList("audit", nil, "2026-03-15", revoked) {
		t.Error("a revoked grant lets nobody in")
	}
	if m.OnAccessList("someone-else", nil, "2026-03-15", view) {
		t.Error("a grant names one principal")
	}
	if m.CanSee("stranger", nil, "2026-03-15", view) {
		t.Error("another principal's grant does not open the matter")
	}
}

func TestAccessGrant_ViewCannotEditButEditCan(t *testing.T) {
	m := restricted()
	view := AccessGrant{PrincipalID: "v", Role: AccessView, AccessFrom: "2026-01-01"}
	edit := AccessGrant{PrincipalID: "e", Role: AccessEdit, AccessFrom: "2026-01-01"}
	if m.CanEdit("v", nil, "2026-06-01", view, edit) {
		t.Error("a VIEW grant must not allow changes")
	}
	if !m.CanEdit("e", nil, "2026-06-01", view, edit) {
		t.Error("an EDIT grant allows changes")
	}
	if !m.CanEdit("gc", nil, "2026-06-01") {
		t.Error("the opener can always change the matter")
	}
	counsel := []Counsel{{PrincipalID: "ext", AccessFrom: "2026-01-01", AccessUntil: "2026-12-31"}}
	if !m.CanEdit("ext", counsel, "2026-06-01") || m.CanEdit("ext", counsel, "2027-01-01") {
		t.Error("counsel may change the matter only inside their window")
	}
}

func TestGrantAccessValidation(t *testing.T) {
	ok := GrantAccessRequest{PrincipalID: "audit", Role: AccessView, Reason: "annual audit"}
	if err := ok.Validate("2026-06-01"); err != nil || ok.AccessFrom != "2026-06-01" {
		t.Fatalf("valid grant: %v %+v", err, ok)
	}
	for name, mut := range map[string]func(*GrantAccessRequest){
		"no principal":   func(r *GrantAccessRequest) { r.PrincipalID = "" },
		"no reason":      func(r *GrantAccessRequest) { r.Reason = " " },
		"unknown role":   func(r *GrantAccessRequest) { r.Role = "ADMIN" },
		"ends before it": func(r *GrantAccessRequest) { r.AccessFrom, r.AccessUntil = "2026-06-10", "2026-06-01" },
		"bad date":       func(r *GrantAccessRequest) { r.AccessUntil = "June" },
	} {
		r := GrantAccessRequest{PrincipalID: "p", Role: AccessEdit, Reason: "r"}
		mut(&r)
		if r.Validate("2026-06-01") == nil {
			t.Errorf("%s must be refused", name)
		}
	}
}

func TestDeadlineOnAPausedMatterIsNotOverdue(t *testing.T) {
	d := MatterDeadline{Status: "OPEN", DueDate: "2026-05-01"}
	d.DeriveFor("2026-06-01", false)
	if d.EffectiveStatus != "OVERDUE" {
		t.Fatalf("an open past-due deadline is overdue: %s", d.EffectiveStatus)
	}
	d.DeriveFor("2026-06-01", true)
	if d.EffectiveStatus != "ON_HOLD" || d.DueDate != "2026-05-01" {
		t.Fatalf("on a paused matter it shows ON_HOLD and the date is untouched: %+v", d)
	}
	done := MatterDeadline{Status: "COMPLETED", DueDate: "2026-05-01"}
	done.DeriveFor("2026-06-01", true)
	if done.EffectiveStatus != "COMPLETED" {
		t.Fatalf("a completed deadline stays completed: %s", done.EffectiveStatus)
	}
}

func TestMatterStatusClosed(t *testing.T) {
	for s, want := range map[MatterStatus]bool{MatterOpen: false, MatterActive: false, MatterSettling: false, MatterOnHold: false, MatterClosed: true, MatterArchived: true} {
		if s.Closed() != want {
			t.Errorf("%s.Closed() = %v, want %v", s, s.Closed(), want)
		}
	}
}
