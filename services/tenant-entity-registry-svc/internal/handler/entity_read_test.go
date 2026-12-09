package handler_test

// Read gate phase 2 (tracker RG-2, 9 Dec 2026): the entity directory asks
// AuthorizeEntityRead (ENTITY_READ) and the reference / master data asks
// AuthorizeMasterDataRead (MASTER_DATA_READ) before the handler runs. Until
// then any tenant member read them. Writes are unchanged.

import (
	"net/http"
	"testing"

	"github.com/go-chi/chi/v5"
	chimw "github.com/go-chi/chi/v5/middleware"
	"go.uber.org/zap"

	"zoiko.io/tenant-entity-registry-svc/internal/handler"
	"zoiko.io/tenant-entity-registry-svc/internal/registry"
)

// fullStub satisfies every optional service interface, so RegisterRoutes mounts
// the reference and master-data routes too. The embedded interfaces are nil: a
// request the gate admits panics inside the handler, which the Recoverer below
// answers 500, never 403. Only the gate's answer is under test here.
type fullStub struct {
	*stubSvc
	handler.AddressService
	handler.BookService
	handler.DimensionService
	handler.EstablishmentService
	handler.FXService
	handler.PartyService
	handler.PartyResolutionService
	handler.ReferenceService
	handler.RegistrationService
	handler.UnitService
	handler.MasterImportService
	handler.IdentifierVerificationService
}

func newFullRouter(s *stubSvc) chi.Router {
	r := chi.NewRouter()
	r.Use(chimw.Recoverer)
	handler.RegisterRoutes(r, handler.New(fullStub{stubSvc: s}, zap.NewNop()))
	return r
}

const anyID = "44444444-4444-4444-4444-444444444444"

var entityReads = []string{
	"/v1/tenants/" + tenantID + "/entities",
	"/v1/entities/" + entityID,
	"/v1/entities/" + entityID + "/status",
	"/v1/entities/" + entityID + "/hierarchies",
	"/v1/entities/" + entityID + "/jurisdictions",
	"/v1/entities/" + entityID + "/tax-identity-bundles",
	"/v1/tax-identity-bundles/" + anyID,
	"/v1/entities/" + entityID + "/merge-records",
	"/v1/entities/" + entityID + "/versions",
	"/v1/entities/" + entityID + "/as-of?as_of=2026-12-01T00:00:00Z",
	"/v1/entities/by-registry-number?registration_number=1&jurisdiction_id=GB",
	"/v1/establishments/" + anyID,
	"/v1/entities/" + entityID + "/establishments",
	"/v1/entities/" + entityID + "/addresses",
}

var masterDataReads = []string{
	"/v1/residency-policies/" + anyID,
	"/v1/residency-regions",
	"/v1/residency-regions/" + anyID,
	"/v1/addresses",
	"/v1/addresses/" + anyID,
	"/v1/parties/" + anyID + "/addresses",
	"/v1/books",
	"/v1/entities/" + entityID + "/books",
	"/v1/books/" + anyID,
	"/v1/books/" + anyID + "/as-of",
	"/v1/books/" + anyID + "/posting-eligibility",
	"/v1/books/" + anyID + "/basis",
	"/v1/dimension-types",
	"/v1/dimension-types/COST_CENTER/hierarchy",
	"/v1/dimension-types/COST_CENTER/posting-eligible-values",
	"/v1/dimension-values/" + anyID,
	"/v1/dimensions:resolve",
	"/v1/fx/sources",
	"/v1/fx/sources/" + anyID + "/rates",
	"/v1/fx/rate-sets/" + anyID,
	"/v1/fx/rates",
	"/v1/fx/rates:history",
	"/v1/fx/rates:explain",
	"/v1/parties",
	"/v1/parties/" + anyID,
	"/v1/identifiers:find",
	"/v1/resolution-cases/" + anyID,
	"/v1/resolution-cases",
	"/v1/parties/" + anyID + "/merge-history",
	"/v1/identifiers/" + anyID + "/verifications",
	"/v1/reference-sets",
	"/v1/reference-sets/ISO_COUNTRY/releases",
	"/v1/reference/ISO_COUNTRY/GB",
	"/v1/registrations",
	"/v1/registrations:find",
	"/v1/registrations/expiring",
	"/v1/registrations/" + anyID,
	"/v1/registrations/" + anyID + "/history",
	"/v1/quantity-dimensions",
	"/v1/quantity-dimensions/MASS/units",
	"/v1/units:convert",
	"/v1/units/KG",
	"/v1/units/KG/conversions/1",
	"/v1/master-imports/" + anyID,
	"/v1/master-imports/" + anyID + "/rows",
	"/v1/operations/" + anyID,
}

func TestEntityReads_RefusedWithoutEntityRead(t *testing.T) {
	r := newFullRouter(&stubSvc{entityReadErr: registry.ErrUnauthorized})
	for _, path := range entityReads {
		if rr := do(r, http.MethodGet, path, ""); rr.Code != http.StatusForbidden {
			t.Errorf("GET %s without ENTITY_READ: got %d, want 403: %s", path, rr.Code, rr.Body.String())
		}
	}
}

func TestMasterDataReads_RefusedWithoutMasterDataRead(t *testing.T) {
	r := newFullRouter(&stubSvc{masterReadErr: registry.ErrUnauthorized})
	for _, path := range masterDataReads {
		if rr := do(r, http.MethodGet, path, ""); rr.Code != http.StatusForbidden {
			t.Errorf("GET %s without MASTER_DATA_READ: got %d, want 403: %s", path, rr.Code, rr.Body.String())
		}
	}
}

// Each gate asks for its own action only: refusing one never closes the
// other's routes, and neither asks for TENANT_READ.
func TestReadGates_AreIndependent(t *testing.T) {
	r := newFullRouter(&stubSvc{masterReadErr: registry.ErrUnauthorized, readErr: registry.ErrUnauthorized})
	for _, path := range entityReads {
		if rr := do(r, http.MethodGet, path, ""); rr.Code == http.StatusForbidden {
			t.Errorf("GET %s asked for MASTER_DATA_READ or TENANT_READ: %s", path, rr.Body.String())
		}
	}
	r = newFullRouter(&stubSvc{entityReadErr: registry.ErrUnauthorized, readErr: registry.ErrUnauthorized})
	for _, path := range masterDataReads {
		if rr := do(r, http.MethodGet, path, ""); rr.Code == http.StatusForbidden {
			t.Errorf("GET %s asked for ENTITY_READ or TENANT_READ: %s", path, rr.Body.String())
		}
	}
}

func TestEntityReads_NobodyIdentifiedIs401AndAuthzDownIs503(t *testing.T) {
	r := newFullRouter(&stubSvc{entityReadErr: registry.ErrUnauthenticated, masterReadErr: registry.ErrUnauthenticated})
	for _, path := range []string{entityReads[0], masterDataReads[0]} {
		if rr := do(r, http.MethodGet, path, ""); rr.Code != http.StatusUnauthorized {
			t.Errorf("GET %s with nobody identified: got %d, want 401", path, rr.Code)
		}
	}
	r = newFullRouter(&stubSvc{entityReadErr: registry.ErrServiceUnavailable, masterReadErr: registry.ErrServiceUnavailable})
	for _, path := range []string{entityReads[0], masterDataReads[0]} {
		if rr := do(r, http.MethodGet, path, ""); rr.Code != http.StatusServiceUnavailable {
			t.Errorf("GET %s with authorization down: got %d, want 503 (fail closed)", path, rr.Code)
		}
	}
}

// The tenant-resolution lookup stays open by design (it is how a caller learns
// its tenant), and writes are not read-gated.
func TestReadGates_LeaveHostResolutionAndWritesAlone(t *testing.T) {
	r := newFullRouter(&stubSvc{entityReadErr: registry.ErrUnauthorized, masterReadErr: registry.ErrUnauthorized})
	if rr := do(r, http.MethodGet, "/v1/resolve-tenant?hostname=demo.zoikosuite.com", ""); rr.Code == http.StatusForbidden {
		t.Fatalf("resolve-tenant was read-gated: %s", rr.Body.String())
	}
	if rr := do(r, http.MethodPatch, "/v1/entities/"+entityID, `{"legal_name":"x"}`); rr.Code == http.StatusForbidden {
		t.Fatalf("an entity write asked for a read permission: %s", rr.Body.String())
	}
}
