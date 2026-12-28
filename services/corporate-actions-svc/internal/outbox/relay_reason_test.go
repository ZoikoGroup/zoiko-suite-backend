package outbox

import (
	"errors"
	"testing"
)

func TestQuarantineReason(t *testing.T) {
	if got := quarantineReason(Permanent(errors.New("x"))); got != "PERMANENT_DELIVERY_ERROR" {
		t.Errorf("default reason changed: %s", got)
	}
	err := PermanentWithReason(errors.New("x"), "MALFORMED_EVENT")
	if !IsPermanent(err) || quarantineReason(err) != "MALFORMED_EVENT" {
		t.Errorf("reason not carried: %v", err)
	}
	if PermanentWithReason(nil, "R") != nil {
		t.Error("nil must stay nil")
	}
}
