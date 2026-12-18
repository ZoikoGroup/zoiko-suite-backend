package events_test

import (
	"testing"

	"zoiko.io/corporate-actions-svc/internal/events"
	"zoiko.io/eventing/mappingtest"
)

// Every event name found in this service's source has a canonical type that is
// valid, catalogued and owned by this service.
func TestEveryEmittedEventHasACataloguedCanonicalType(t *testing.T) {
	mappingtest.Assert(t, mappingtest.Producer{
		Root:     "../..",
		Service:  "corporate-actions-svc",
		Prefixes: []string{"corporate_action", "share_class", "share_transaction", "shares", "ownership_snapshot", "beneficial_owner", "corporate_record", "office_appointment", "officer", "office_filing", "register_evidence", "share_filing"},
		Lookup:   events.CanonicalType,
	})
}
