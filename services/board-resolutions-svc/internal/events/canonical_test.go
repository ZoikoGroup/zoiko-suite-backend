package events_test

import (
	"testing"

	"zoiko.io/board-resolutions-svc/internal/events"
	"zoiko.io/eventing/mappingtest"
)

// Every event name found in this service's source has a canonical type that is
// valid, catalogued and owned by this service.
func TestEveryEmittedEventHasACataloguedCanonicalType(t *testing.T) {
	mappingtest.Assert(t, mappingtest.Producer{
		Root:     "../..",
		Service:  "board-resolutions-svc",
		Prefixes: []string{"meeting", "resolution", "voting_policy", "identity_binding"},
		Lookup:   events.CanonicalType,
	})
}
