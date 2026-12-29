package config

import (
	"testing"
	"time"
)

// CTO directive ZS-FIN-CTO-003 Q15: the cut-over from which an EXCEPTION run is reperformed is set explicitly; unset is
// off, and an unreadable value stops the service rather than being ignored.
func TestExceptionReperformCutover(t *testing.T) {
	t.Setenv("CLOSE_SIGNING_KEY", "k")
	t.Setenv("ENV", "local")
	if c, err := Load(); err != nil || !c.ExceptionReperformFrom.IsZero() {
		t.Fatalf("unset: %+v %v", c, err)
	}
	t.Setenv("FINCLOSE_EXCEPTION_REPERFORM_FROM", " 2027-01-15 ")
	if c, err := Load(); err != nil || !c.ExceptionReperformFrom.Equal(time.Date(2027, 1, 15, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("set: %+v %v", c, err)
	}
	for _, bad := range []string{"15/01/2027", "2027-13-01", "soon", "2027-01-15T00:00:00Z"} {
		t.Setenv("FINCLOSE_EXCEPTION_REPERFORM_FROM", bad)
		if _, err := Load(); err == nil {
			t.Fatalf("%q accepted", bad)
		}
	}
}
