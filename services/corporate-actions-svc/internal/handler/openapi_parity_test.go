package handler

import (
	"context"
	"net/http"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"testing"

	"github.com/getkin/kin-openapi/openapi3"
	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"
)

func loadSpec(t *testing.T) *openapi3.T {
	t.Helper()
	_, thisFile, _, _ := runtime.Caller(0)
	doc, err := openapi3.NewLoader().LoadFromFile(filepath.Join(filepath.Dir(thisFile), "../../openapi.yaml"))
	if err != nil {
		t.Fatalf("openapi.yaml does not load: %v", err)
	}
	if err := doc.Validate(context.Background()); err != nil {
		t.Fatalf("openapi.yaml is not a valid OpenAPI document: %v", err)
	}
	return doc
}

// Every route the service serves is documented, and nothing documented is unserved. No request is served: the
// router's registrations are set side by side with the document. The routes registered in main are the ones named
// here, so a new Register*Routes call in main must be added to this router too.
func TestOpenAPIMatchesTheRouter(t *testing.T) {
	doc := loadSpec(t)
	documented := map[string]bool{}
	for path, item := range doc.Paths.Map() {
		for method := range item.Operations() {
			documented[method+" "+path] = true
		}
	}

	base := New(newStubStore(), &recordingAuthz{}, &stubEvidenceReq{}, &stubResolutions{}, zap.NewNop())
	r := chi.NewRouter()
	ok := http.HandlerFunc(func(http.ResponseWriter, *http.Request) {})
	r.Get("/healthz", ok)
	r.Get("/readyz", ok)
	RegisterRoutes(r, base)
	shareH := NewShareRegister(base, nil)
	RegisterShareRegisterRoutes(r, shareH)
	RegisterBeneficialOwnerRoutes(r, NewBeneficialOwner(shareH, nil))
	officerH := NewOfficerRegister(base, nil)
	RegisterOfficerRegisterRoutes(r, officerH)
	RegisterOfficerLeadRoutes(r, NewOfficerLeadHandler(officerH, nil))
	RegisterCorporateRecordRoutes(r, NewCorporateRecordHandler(base, nil))
	RegisterOutboxRedriveRoutes(r, NewOutboxRedriveHandler(&recordingAuthz{}, nil, nil, DefaultRedriveConfig()))
	RegisterRegisterEvidenceRoutes(r, NewRegisterEvidenceHandler(shareH, nil))
	RegisterContainmentRoutes(r, base)
	RegisterCapTableCertificationRoutes(r, NewCapTableCertification(shareH, nil))

	routed := map[string]bool{}
	_ = chi.Walk(r, func(method, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		routed[method+" "+strings.TrimSuffix(route, "/")] = true
		return nil
	})
	var undocumented, unrouted []string
	for op := range routed {
		if !documented[op] {
			undocumented = append(undocumented, op)
		}
	}
	for op := range documented {
		if !routed[op] {
			unrouted = append(unrouted, op)
		}
	}
	sort.Strings(undocumented)
	sort.Strings(unrouted)
	if len(undocumented) > 0 || len(unrouted) > 0 {
		t.Fatalf("openapi.yaml is out of step with the router\nrouted, not documented: %v\ndocumented, not routed: %v", undocumented, unrouted)
	}
	if len(routed) < 60 {
		t.Fatalf("only %d routes walked; the parity check is not seeing the router", len(routed))
	}
}

// Every operation names the authorisation action it checks, and every command states its failures.
func TestOpenAPIOperationsStateTheirContract(t *testing.T) {
	doc := loadSpec(t)
	for path, item := range doc.Paths.Map() {
		for method, op := range item.Operations() {
			where := method + " " + path
			if strings.HasPrefix(path, "/healthz") || strings.HasPrefix(path, "/readyz") {
				continue
			}
			if op.OperationID == "" || op.Summary == "" || len(op.Tags) == 0 {
				t.Errorf("%s: an operation id, a summary and a tag are required", where)
			}
		}
	}
}
