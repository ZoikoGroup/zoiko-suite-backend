package events_test

import (
	"os"
	"path/filepath"
	"regexp"
	"testing"

	"zoiko.io/esignature-integration-svc/internal/events"
	"zoiko.io/eventing/mappingtest"
)

// Every event name found in this service's source has a canonical type that is
// valid, catalogued and owned by this service.
func TestEveryEmittedEventHasACataloguedCanonicalType(t *testing.T) {
	mappingtest.Assert(t, mappingtest.Producer{
		Root:     "../..",
		Service:  "esignature-integration-svc",
		Prefixes: []string{"esignature"},
		// "esignature.envelope." + status: every envelope status of the domain.
		Dynamic: map[string][]string{"esignature.envelope.": envelopeStatusEvents()},
		Lookup:  events.CanonicalType,
	})
}

// envelopeStatusEvents reads the envelope statuses from the domain source, so a
// status added there without a mapping fails.
func envelopeStatusEvents() []string {
	var out []string
	for _, status := range domainStrings(`(?m)^\s*Envelope[A-Za-z]+\s*=\s*"([A-Z_]+)"`) {
		out = append(out, "esignature.envelope."+status)
	}
	return out
}

func domainStrings(pattern string) []string {
	files, _ := filepath.Glob("../domain/*.go")
	var out []string
	for _, f := range files {
		src, err := os.ReadFile(f)
		if err != nil {
			panic(err)
		}
		for _, m := range regexp.MustCompile(pattern).FindAllStringSubmatch(string(src), -1) {
			out = append(out, m[1])
		}
	}
	return out
}
