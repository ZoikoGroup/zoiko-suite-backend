package main

import (
	"os"
	"testing"

	"gopkg.in/yaml.v3"
)

func TestConfigBodyIgnoresProvenanceAndLineEndings(t *testing.T) {
	body := "http:\n  routers:\n    r1:\n      rule: Host(`a.example`)\n"
	withHeaderLF := "# generated_at: 2026-10-19T00:00:00Z\n# commit: abc\n\n" + body
	withHeaderCRLF := "# generated_at: 2026-10-19T00:00:00Z\r\n# commit: def\r\n\r\n" +
		"http:\r\n  routers:\r\n    r1:\r\n      rule: Host(`a.example`)\r\n"

	if got, want := configBody(withHeaderCRLF), configBody(withHeaderLF); got != want {
		t.Fatalf("CRLF checkout changed the drift body:\n got %q\nwant %q", got, want)
	}
	if got, want := configBody(withHeaderLF), body; got != want {
		t.Fatalf("provenance header not stripped:\n got %q\nwant %q", got, want)
	}
	if configBody(withHeaderLF) == configBody(body+"# hand edit\n") {
		t.Fatal("a real content change must still be detected as drift")
	}
}

// The committed artefact is what Traefik enforces, so it must be exactly what
// the compiler makes of the committed map. GW-5 added X-Identity-Envelope to
// the compiler on 4 Nov and nobody recompiled: the edge ran the 13 Oct lists
// for six weeks and let a client's copy through. The --check flag existed but
// nothing ran it; this test does, on every go test.
func TestCompiledArtefactMatchesTheMap(t *testing.T) {
	cat, err := loadRegions("../regions.yaml")
	if err != nil {
		t.Fatalf("load regions: %v", err)
	}
	m, err := loadRoutingMap("../routing-map.yaml")
	if err != nil {
		t.Fatalf("load routing map: %v", err)
	}
	body, err := yaml.Marshal(Emit(m, cat))
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	existing, err := os.ReadFile("../compiled-traefik.yml")
	if err != nil {
		t.Fatalf("read artefact: %v", err)
	}
	if configBody(string(existing)) != string(body) {
		t.Fatal("deployments/gtrm/compiled-traefik.yml is stale: recompile with " +
			"`go run . --map ../routing-map.yaml --regions ../regions.yaml --out ../compiled-traefik.yml --commit <sha>`")
	}
}
