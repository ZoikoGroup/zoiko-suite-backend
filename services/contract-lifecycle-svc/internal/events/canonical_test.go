package events_test

import (
	"testing"

	"zoiko.io/contract-lifecycle-svc/internal/events"
	"zoiko.io/eventing/mappingtest"
)

// Every event name found in this service's source has a canonical type that is
// valid, catalogued and owned by this service.
func TestEveryEmittedEventHasACataloguedCanonicalType(t *testing.T) {
	mappingtest.Assert(t, mappingtest.Producer{
		Root:      "../..",
		Service:   "contract-lifecycle-svc",
		Prefixes:  []string{"contract", "ip", "matter"},
		NotEvents: []string{"contract.sign"},
		Lookup:    events.CanonicalType,
	})
}
