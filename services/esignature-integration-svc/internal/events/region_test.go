package events_test

import (
	"os"
	"testing"

	"zoiko.io/esignature-integration-svc/internal/events"
)

// TestMain sets the residency region the server takes from EVENT_RESIDENCY_REGION:
// without one no event envelope can be built.
func TestMain(m *testing.M) {
	events.SetResidencyRegion("local")
	os.Exit(m.Run())
}
