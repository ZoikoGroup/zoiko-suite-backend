package store_test

import "zoiko.io/filing-tracker-svc/internal/events"

// The residency region the server takes from EVENT_RESIDENCY_REGION: without one
// no event envelope can be built. An init, because the integration build of this
// package has its own TestMain.
func init() { events.SetResidencyRegion("local") }
