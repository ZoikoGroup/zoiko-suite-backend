package envelope

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"
)

// §4 splits every field into caller-supplied and server-resolved, and §5 class S
// is emphatic about which wins: "Client may request context but cannot override
// result." This file implements the server-resolved half for the fields that an
// existing ZoikoSuite service can actually answer today.
//
// WHAT IS RESOLVABLE, AND WHAT IS NOT
//
// Resolvable now, because a service owns the fact and exposes a read:
//
//	jurisdiction_context  <- tenant-entity-registry-svc GET /v1/entities/{id}
//	                         .primary_jurisdiction_id
//	timezone              <- tenant-entity-registry-svc GET /v1/tenants/{id}
//	                         .primary_timezone
//	tenant status         <- the same tenant read (INV-01)
//	entity status         <- the same entity read (INV-02)
//
// NOT resolvable, because the owning service does not exist in services/:
//
//	book_id / reporting_basis  needs REF-06 Accounting Book / Ledger Basis
//	functional_currency        needs REF-02 Currency Registry (§6.1)
//	exchange_rate              needs REF-03 Foreign Exchange Rates (§6.1)
//	fiscal period validity     needs REF-04 Fiscal Calendar — LegalEntity carries
//	                           a fiscal_calendar_id, but nothing resolves it
//
// Those four are reported in the gap table rather than faked here. Filling
// book_id with a default would be the exact failure INV-03 exists to prevent:
// a posting that claims a basis nobody decided.

// ResolvedContext is the server-resolved half of the envelope.
//
// Every field is authoritative — it came from the service that owns the fact,
// not from the request — so a handler may act on these where it must not act on
// the caller's equivalent claims.
type ResolvedContext struct {
	TenantStatus        string
	TenantLifecycle     string
	Timezone            string
	DefaultCurrency     string
	ResidencyPolicyID   string
	LegalEntityStatus   string
	JurisdictionContext string
	FiscalCalendarID    string

	// Conflicts names fields where the caller asserted a value that disagrees
	// with the resolved one. The resolved value always wins (§5 class S); this
	// exists so the disagreement is visible in evidence rather than silently
	// discarded, which is what makes a caller sending the wrong jurisdiction
	// detectable instead of merely ineffective.
	Conflicts []Conflict
}

// Conflict is one caller assertion overridden by an authoritative value.
type Conflict struct {
	Field     string `json:"field"`
	Claimed   string `json:"claimed"`
	Resolved  string `json:"resolved"`
	Authority string `json:"authority"`
}

// ErrResolverUnavailable means the owning service could not be reached, so the
// context could not be resolved.
//
// Callers must treat this as "cannot answer", never as "no". jurisdiction-rules-svc
// already established this contract for the platform — a 503 from a validation
// probe means unknown, and a governed write must fail closed rather than proceed
// with an unvalidated jurisdiction.
var ErrResolverUnavailable = errors.New("context resolver unavailable")

// ErrTenantNotResolvable means the tenant does not exist, is suspended, or is
// otherwise not in a state that permits business operations.
var ErrTenantNotResolvable = errors.New("tenant context not resolvable")

// ErrEntityNotResolvable means the legal entity does not exist under this
// tenant, or is not in an active state.
var ErrEntityNotResolvable = errors.New("legal entity context not resolvable")

// ErrResidencyUnknown means the registry holds no such residency policy, or the
// policy names no region it can state: the tenant's residency posture cannot be
// determined. Distinct from ErrResolverUnavailable, which is "could not ask" —
// this is "asked, and the answer was nothing". A material write treats it as an
// unknown side and fails closed.
var ErrResidencyUnknown = errors.New("residency policy not resolvable")

// ResidencyPolicyView is the subset of the registry's DataResidencyPolicy the
// residency gate needs: how strict the policy is, and which region it pins.
// Declared narrowly for the same reason as tenantView above.
type ResidencyPolicyView struct {
	PolicyID string
	Mode     string
	RegionID string
}

// Resolver reads authoritative context from tenant-entity-registry-svc.
type Resolver struct {
	registryBaseURL string
	http            *http.Client
	// workload is the service these reads are made for, sent as X-Workload-Id
	// (tracker RG-3). Empty sends none.
	workload string
}

// NewResolver builds a Resolver against tenant-entity-registry-svc.
//
// A short timeout is deliberate: this call sits in front of every governed
// write, so a slow registry must surface as a fast fail-closed refusal rather
// than as latency absorbed by every service on the platform.
func NewResolver(registryBaseURL string) *Resolver {
	return &Resolver{
		registryBaseURL: registryBaseURL,
		http:            &http.Client{Timeout: 5 * time.Second},
	}
}

// NewResolverWithHTTPClient builds a Resolver with a custom *http.Client
// (e.g. one provisioned for mTLS). The caller owns the client's lifetime.
//
// Use it with the registry's mTLS listener and this service's workload
// certificate. tenant-entity-registry-svc runs its identity gate in require
// mode and checks its tenant and entity reads (TENANT_READ, ENTITY_READ): over
// plain HTTP a read with no envelope is refused 401, and one carrying the
// user's X-Principal-Id would be checked as that user's own read. Over mTLS the
// gate sees a verified peer (mtls_peer) and admits the read as this service's
// (tracker RG-3).
func NewResolverWithHTTPClient(registryBaseURL string, httpClient *http.Client) *Resolver {
	return &Resolver{
		registryBaseURL: registryBaseURL,
		http:            httpClient,
	}
}

// WithWorkload names the service the registry reads are made for: every read
// carries X-Workload-Id: name, so the registry and its logs see the service
// reading on its own account, not the person whose request is being resolved
// (tracker RG-3). The actor is still sent as X-Principal-Id for attribution.
func (rs *Resolver) WithWorkload(name string) *Resolver {
	rs.workload = name
	return rs
}

// tenantView is the subset of tenant-entity-registry-svc's Tenant this package
// reads. Declared narrowly so an unrelated change to that service's response
// cannot break decoding here.
type tenantView struct {
	TenantID                     string `json:"tenant_id"`
	Status                       string `json:"status"`
	LifecycleState               string `json:"lifecycle_state"`
	PrimaryTimezone              string `json:"primary_timezone"`
	DefaultCurrencyCode          string `json:"default_currency_code"`
	DefaultDataResidencyPolicyID string `json:"default_data_residency_policy_id"`
}

type entityView struct {
	LegalEntityID         string `json:"legal_entity_id"`
	TenantID              string `json:"tenant_id"`
	EntityStatus          string `json:"entity_status"`
	PrimaryJurisdictionID string `json:"primary_jurisdiction_id"`
	FiscalCalendarID      string `json:"fiscal_calendar_id"`
	DataResidencyPolicyID string `json:"data_residency_policy_id"`
}

// residencyPolicyView and residencyRegionView mirror the registry's
// DataResidencyPolicy and ResidencyRegion reads. ResidencyRegionID is a
// pointer because a policy may legitimately name no region yet (an
// onboarding-policy placeholder): nil means "the policy pins nothing", which is
// an unknown side for the gate, not an error.
type residencyPolicyView struct {
	DataResidencyPolicyID string  `json:"data_residency_policy_id"`
	ResidencyMode         string  `json:"residency_mode"`
	ResidencyRegionID     *string `json:"residency_region_id"`
}

type residencyRegionView struct {
	ResidencyRegionID string `json:"residency_region_id"`
	RegionCode        string `json:"region_code"`
}

// Resolve fills the server-resolved half of the envelope for e.
//
// The legal-entity read is skipped when the envelope carries no entity, because
// §4 makes legal_entity_id conditional — a tenant-scoped operation such as a
// configuration read legitimately has none, and demanding one here would
// contradict the contract this package implements.
func (rs *Resolver) Resolve(ctx context.Context, e Envelope) (ResolvedContext, error) {
	var out ResolvedContext

	if e.TenantID == "" {
		return out, ErrTenantNotResolvable
	}

	var t tenantView
	if err := rs.get(ctx, e, "/v1/tenants/"+e.TenantID, &t); err != nil {
		if errors.Is(err, errNotFound) {
			return out, ErrTenantNotResolvable
		}
		return out, err
	}

	// INV-01. A suspended or terminated tenant resolves successfully at the HTTP
	// level and must still be refused: the read answering 200 says the tenant
	// exists, not that it may transact.
	if !tenantOperable(t.Status, t.LifecycleState) {
		return out, fmt.Errorf("%w: status=%s lifecycle=%s", ErrTenantNotResolvable, t.Status, t.LifecycleState)
	}

	out.TenantStatus = t.Status
	out.TenantLifecycle = t.LifecycleState
	out.Timezone = t.PrimaryTimezone
	out.DefaultCurrency = t.DefaultCurrencyCode
	out.ResidencyPolicyID = t.DefaultDataResidencyPolicyID

	if e.LegalEntityID != "" {
		var ent entityView
		if err := rs.get(ctx, e, "/v1/entities/"+e.LegalEntityID, &ent); err != nil {
			if errors.Is(err, errNotFound) {
				return out, ErrEntityNotResolvable
			}
			return out, err
		}

		// INV-02 plus INV-01. An entity belonging to another tenant must not be
		// usable just because the caller named it — the registry answers the
		// entity read by ID, so this is the check that keeps a cross-tenant
		// entity reference out of a posting.
		if ent.TenantID != "" && ent.TenantID != e.TenantID {
			return out, fmt.Errorf("%w: entity belongs to a different tenant", ErrEntityNotResolvable)
		}

		out.LegalEntityStatus = ent.EntityStatus
		out.JurisdictionContext = ent.PrimaryJurisdictionID
		out.FiscalCalendarID = ent.FiscalCalendarID
		if ent.DataResidencyPolicyID != "" {
			out.ResidencyPolicyID = ent.DataResidencyPolicyID
		}
	}

	out.Conflicts = conflicts(e, out)
	return out, nil
}

// tenantOperable reports whether a tenant may transact.
//
// The values are tenant-entity-registry-svc's TenantStatus and
// TenantLifecycleState enums verbatim (internal/domain/enums.go). They are the
// only two vocabularies that exist for these fields, so anything outside them
// is a registry the caller does not understand.
//
// ONBOARDING is operable, and that is not a concession. ProvisionTenant creates
// every tenant as status=ACTIVE + lifecycle=ONBOARDING, and the registry's own
// enum documents the pair as legitimate: "a tenant can be ACTIVE in status while
// still in ONBOARDING lifecycle". The only transition out of ONBOARDING is
// POST /v1/tenants/{id}/lifecycle — a write on this same registry — so refusing
// ONBOARDING would refuse the one call that could end it, and no tenant
// provisioned by this platform could ever transact.
//
// The check is allow-listed rather than deny-listed: an unrecognised status —
// one added to the registry after this file was written — reads as not
// operable. A deny-list would admit exactly the states nobody has considered yet.
func tenantOperable(status, lifecycle string) bool {
	// TenantStatus: ACTIVE | SUSPENDED | ARCHIVED.
	if status != "ACTIVE" {
		return false
	}
	// TenantLifecycleState: ONBOARDING | ACTIVE | SUSPENDED | OFFBOARDING.
	switch lifecycle {
	case "ACTIVE", "ONBOARDING":
		return true
	default:
		// SUSPENDED and OFFBOARDING both mean "not transacting", and
		// OFFBOARDING is terminal in ValidTenantLifecycleTransitions.
		return false
	}
}

func conflicts(e Envelope, r ResolvedContext) []Conflict {
	var out []Conflict
	if e.JurisdictionContext != "" && r.JurisdictionContext != "" && e.JurisdictionContext != r.JurisdictionContext {
		out = append(out, Conflict{
			Field:     "jurisdiction_context",
			Claimed:   e.JurisdictionContext,
			Resolved:  r.JurisdictionContext,
			Authority: "tenant-entity-registry-svc",
		})
	}
	if e.Timezone != "" && r.Timezone != "" && e.Timezone != r.Timezone {
		// Not a conflict in the same sense: §4 sources timezone from "tenant/user/
		// entity context", so a user in a different timezone from the tenant's
		// primary one is ordinary. Recorded because interpreting a local
		// timestamp under the wrong zone is a period-assignment bug, and this is
		// the only place the two values are ever seen together.
		out = append(out, Conflict{
			Field:     "timezone",
			Claimed:   e.Timezone,
			Resolved:  r.Timezone,
			Authority: "tenant-entity-registry-svc",
		})
	}
	return out
}

// ResolveResidencyPolicy reads one residency policy by id, so the gateway's
// residency gate can compare the edge-resolved region against the policy the
// GOV-01 context named. A 404 is ErrResidencyUnknown — asked, and the answer
// was nothing; everything else that is not 200 is ErrResolverUnavailable.
func (rs *Resolver) ResolveResidencyPolicy(ctx context.Context, tenantID, policyID string) (ResidencyPolicyView, error) {
	if policyID == "" {
		return ResidencyPolicyView{}, ErrResidencyUnknown
	}
	var v residencyPolicyView
	if err := rs.fetch(ctx, tenantID, "/v1/residency-policies/"+policyID, &v, nil); err != nil {
		if errors.Is(err, errNotFound) {
			return ResidencyPolicyView{}, ErrResidencyUnknown
		}
		return ResidencyPolicyView{}, err
	}
	out := ResidencyPolicyView{PolicyID: v.DataResidencyPolicyID, Mode: v.ResidencyMode}
	if v.ResidencyRegionID != nil {
		out.RegionID = *v.ResidencyRegionID
	}
	return out, nil
}

// ResolveResidencyRegion reads one residency region's code by id. Region codes
// are the vocabulary GTRM's regions.yaml serves into X-Zoiko-Resolved-Region
// (eu/us/uk today), so this read is what makes the two sides comparable.
func (rs *Resolver) ResolveResidencyRegion(ctx context.Context, tenantID, regionID string) (string, error) {
	if regionID == "" {
		return "", ErrResidencyUnknown
	}
	var v residencyRegionView
	if err := rs.fetch(ctx, tenantID, "/v1/residency-regions/"+regionID, &v, nil); err != nil {
		if errors.Is(err, errNotFound) {
			return "", ErrResidencyUnknown
		}
		return "", err
	}
	return v.RegionCode, nil
}

var errNotFound = errors.New("not found")

func (rs *Resolver) get(ctx context.Context, e Envelope, path string, into any) error {
	return rs.fetch(ctx, e.TenantID, path, into, func(req *http.Request) {
		// The envelope propagates onto the resolver call itself. Without this the
		// registry's own row-level security has no tenant to scope by, and the
		// resulting read would be attributed to nothing in the audit trail —
		// a governed write whose validation step is invisible.
		if actor := e.Actor(); actor != "" {
			req.Header.Set(HeaderActorSubjectID, actor)
		}
		if e.CorrelationID != "" {
			req.Header.Set(HeaderCorrelationID, e.CorrelationID)
		}
		if e.RequestID != "" {
			req.Header.Set(HeaderRequestID, e.RequestID)
		}
	})
}

// fetch performs one registry read. The residency lookups reuse it with no
// envelope in hand: they are configuration reads addressed by policy/region id,
// stamped with the tenant header alone so any tenant scoping on the registry
// side still applies.
func (rs *Resolver) fetch(ctx context.Context, tenantID, path string, into any, extra func(*http.Request)) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rs.registryBaseURL+path, nil)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrResolverUnavailable, err)
	}

	if tenantID != "" {
		req.Header.Set(HeaderTenantID, tenantID)
	}
	if extra != nil {
		extra(req)
	}
	req.Header.Set(HeaderSourceChannel, string(ChannelSystem))
	if rs.workload != "" {
		req.Header.Set(HeaderWorkloadID, rs.workload)
	}
	req.Header.Set("Accept", "application/json")

	resp, err := rs.http.Do(req)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrResolverUnavailable, err)
	}
	defer func() { _ = resp.Body.Close() }()

	switch {
	case resp.StatusCode == http.StatusNotFound:
		return errNotFound
	case resp.StatusCode >= 500:
		// Explicitly not a denial. See ErrResolverUnavailable.
		return fmt.Errorf("%w: registry returned %d", ErrResolverUnavailable, resp.StatusCode)
	case resp.StatusCode != http.StatusOK:
		return fmt.Errorf("%w: registry returned %d", ErrResolverUnavailable, resp.StatusCode)
	}

	if err := json.NewDecoder(resp.Body).Decode(into); err != nil {
		return fmt.Errorf("%w: malformed registry response: %v", ErrResolverUnavailable, err)
	}
	return nil
}

// Apply overlays the resolved context onto the envelope, so downstream handlers
// read authoritative values through the same struct they already use.
//
// Resolved values overwrite caller-supplied ones rather than filling only the
// blanks — that is what §5 class S requires, and filling-only-blanks would let a
// caller pin a jurisdiction simply by asserting one first.
func (e Envelope) Apply(r ResolvedContext) Envelope {
	if r.JurisdictionContext != "" {
		e.JurisdictionContext = r.JurisdictionContext
	}
	if e.Timezone == "" && r.Timezone != "" {
		// Timezone is the one exception, and deliberately so: §4 sources it from
		// "tenant/user/entity context", which makes a caller-supplied zone a
		// legitimate narrowing of the tenant default rather than an override of
		// an authoritative value.
		e.Timezone = r.Timezone
	}
	return e
}
