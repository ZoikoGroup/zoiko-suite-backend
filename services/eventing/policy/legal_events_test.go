package policy

import (
	"os"
	"path/filepath"
	"regexp"
	"testing"

	"zoiko.io/eventing/catalogue"
	"zoiko.io/eventing/envelope"
)

// legalProducers are the services that emit legacy events with the canonical
// attributes beside them (internal/events/canonical.go in each).
var legalProducers = []string{
	"corporate-actions-svc", "board-resolutions-svc", "contract-lifecycle-svc", "clause-template-svc",
	"obligation-tracking-svc", "esignature-integration-svc", "filing-tracker-svc", "obligations-svc",
}

var canonicalLiteral = regexp.MustCompile(`"(com\.zoikosuite\.[a-z0-9-]+\.[a-z0-9-]+\.[a-z0-9-]+)"`)

// Every canonical type a legal service stamps on the wire must be a valid
// type, be in the catalogue, and (when the catalogue names this service as the
// producer) be one this service may publish. This is what a publish-time
// catalogue/ACL check would decide for them.
func TestLegalServiceTypesPassCataloguePolicy(t *testing.T) {
	root := filepath.Join("..", "..")
	acl, err := CatalogueACL()
	if err != nil {
		t.Fatal(err)
	}
	strict, err := func() (*ProducerACL, error) {
		g, err := catalogue.ServiceGrants()
		if err != nil {
			return nil, err
		}
		return NewProducerACL(g, true)
	}()
	if err != nil {
		t.Fatal(err)
	}
	total := 0
	var strictRefused []string
	for _, svc := range legalProducers {
		b, err := os.ReadFile(filepath.Join(root, svc, "internal", "events", "canonical.go"))
		if err != nil {
			t.Skipf("service sources not next to eventing: %v", err)
		}
		seen := map[string]bool{}
		for _, m := range canonicalLiteral.FindAllSubmatch(b, -1) {
			typ := string(m[1])
			if seen[typ] {
				continue
			}
			seen[typ] = true
			total++
			if !envelope.ValidType(typ) {
				t.Errorf("%s: %s is not a valid ZS-EVENT-001 type", svc, typ)
				continue
			}
			if _, ok := catalogue.Lookup(typ); !ok {
				t.Errorf("%s: %s is not in the catalogue", svc, typ)
				continue
			}
			if err := acl.Check(svc, typ); err != nil {
				t.Errorf("%s: lenient catalogue ACL refuses %s: %v", svc, typ, err)
			}
			if err := strict.Check(svc, typ); err != nil {
				strictRefused = append(strictRefused, svc+" "+typ)
			}
		}
	}
	t.Logf("checked %d (service, type) pairs; strict ACL (catalogue producer is not a deployed service) would refuse %d: %v", total, len(strictRefused), strictRefused)
}
