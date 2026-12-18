package events_test

import (
	"testing"

	"zoiko.io/eventing/mappingtest"
	"zoiko.io/obligation-tracking-svc/internal/events"
)

// Every event name found in this service's source has a canonical type that is
// valid, catalogued and owned by this service.
func TestEveryEmittedEventHasACataloguedCanonicalType(t *testing.T) {
	mappingtest.Assert(t, mappingtest.Producer{
		Root:     "../..",
		Service:  "obligation-tracking-svc",
		Prefixes: []string{"obligation"},
		Lookup:   events.CanonicalType,
	})
}
