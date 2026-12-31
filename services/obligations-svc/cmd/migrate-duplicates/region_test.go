package main

import "zoiko.io/obligations-svc/internal/events"

// The residency region the tool takes from EVENT_RESIDENCY_REGION: without one
// no event envelope can be built.
func init() { events.SetResidencyRegion("local") }
