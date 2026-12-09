package idenv

import "testing"

func TestClassifyReader(t *testing.T) {
	const person, service = "33333333-3333-3333-3333-333333333333", "identity-context-svc"
	cases := []struct {
		name                       string
		basis, principal, workload string
		want                       ReaderKind
	}{
		{"console with a verified envelope is a person", string(BasisEnvelope), person, "", ReaderPerson},
		{"an envelope that also names a workload is still a person", string(BasisEnvelope), person, service, ReaderPerson},
		{"an envelope with no principal identifies nobody", string(BasisEnvelope), "", "", ReaderNone},
		{"a verified mTLS peer is a service", string(BasisPeer), "", service, ReaderService},
		{"a peer acting for a user is still the service reading", string(BasisPeer), person, service, ReaderService},
		{"warn mode: an asserted principal is checked as a person", string(BasisAsserted), person, "", ReaderPerson},
		{"warn mode: a workload with no principal is a service", string(BasisAsserted), "", service, ReaderService},
		{"gate off: a principal is checked as a person", "", person, service, ReaderPerson},
		{"gate off: a bare workload is a service", "", "", service, ReaderService},
		{"nothing at all identifies nobody", "", "", "", ReaderNone},
		{"an unknown basis falls back to the headers", "forged", person, "", ReaderPerson},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := ClassifyReader(c.basis, c.principal, c.workload); got != c.want {
				t.Fatalf("ClassifyReader(%q, %q, %q) = %d, want %d", c.basis, c.principal, c.workload, got, c.want)
			}
		})
	}
}
