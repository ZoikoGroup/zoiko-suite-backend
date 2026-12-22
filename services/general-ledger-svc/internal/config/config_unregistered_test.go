package config

import (
	"testing"
	"time"
)

// CTO directive ZS-FIN-CTO-003 Q16: the cut-over is set explicitly; unset is off and an unreadable value stops the service.
func TestRejectUnregisteredAccountsCutover(t *testing.T) {
	t.Setenv("EVENT_RESIDENCY_REGION", "uk")
	t.Setenv("GL_REJECT_UNREGISTERED_ACCOUNTS_FROM", "")
	if c, err := Load(); err != nil || !c.RejectUnregisteredAccountsFrom.IsZero() {
		t.Fatalf("unset: %+v %v", c, err)
	}
	t.Setenv("GL_REJECT_UNREGISTERED_ACCOUNTS_FROM", " 2027-01-15 ")
	if c, err := Load(); err != nil || !c.RejectUnregisteredAccountsFrom.Equal(time.Date(2027, 1, 15, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("set: %+v %v", c, err)
	}
	for _, bad := range []string{"15/01/2027", "2027-13-01", "soon", "true"} {
		t.Setenv("GL_REJECT_UNREGISTERED_ACCOUNTS_FROM", bad)
		if _, err := Load(); err == nil {
			t.Fatalf("%q accepted", bad)
		}
	}
}
