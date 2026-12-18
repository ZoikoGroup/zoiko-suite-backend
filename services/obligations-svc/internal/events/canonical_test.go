package events_test

import (
	"os"
	"regexp"
	"strings"
	"testing"

	"zoiko.io/eventing/mappingtest"
	"zoiko.io/obligations-svc/internal/events"
)

// Every event name found in this service's source has a canonical type that is
// valid, catalogued and owned by this service.
func TestEveryEmittedEventHasACataloguedCanonicalType(t *testing.T) {
	mappingtest.Assert(t, mappingtest.Producer{
		Root:      "../..",
		Service:   "obligations-svc",
		Prefixes:  []string{"obligation"},
		NotEvents: []string{"obligation.obligation_definition_id", "obligation.due_date"},
		// "obligation.clock." + state: every clock state a transition can reach.
		Dynamic: map[string][]string{"obligation.clock.": clockStateEvents()},
		Lookup:  events.CanonicalType,
	})
}

// clockStateEvents returns the names stateEvent builds at run time: one for any
// clock state it has no case for. Such a name has no mapping, so a state added
// to the domain without one fails. PLANNED is only a clock's initial state: no
// transition reaches it, so it names no event.
func clockStateEvents() []string {
	read := func(path string) string {
		src, err := os.ReadFile(path)
		if err != nil {
			panic(err)
		}
		return string(src)
	}
	store := read("../store/clock_store.go")
	var out []string
	for _, m := range regexp.MustCompile(`(ClockState[A-Za-z]+)\s+ClockState\s*=\s*"([A-Z_]+)"`).FindAllStringSubmatch(read("../domain/clock.go"), -1) {
		if m[2] != "PLANNED" && !strings.Contains(store, "case domain."+m[1]+":") {
			out = append(out, "obligation.clock."+strings.ToLower(m[2]))
		}
	}
	return out
}
