package events_test

import (
	"testing"

	"zoiko.io/clause-template-svc/internal/events"
	"zoiko.io/eventing/mappingtest"
)

// Every event name found in this service's source has a canonical type that is
// valid, catalogued and owned by this service.
func TestEveryEmittedEventHasACataloguedCanonicalType(t *testing.T) {
	mappingtest.Assert(t, mappingtest.Producer{
		Root:     "../..",
		Service:  "clause-template-svc",
		Prefixes: []string{"clause", "template", "deviation_rule"},
		Lookup:   events.CanonicalType,
	})
}
