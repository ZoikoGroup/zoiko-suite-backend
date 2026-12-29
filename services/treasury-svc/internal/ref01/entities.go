// Package ref01 reads a legal entity's functional currency from REF-01 (tenant-entity-registry-svc) for BNK-10 FX
// exposure (tracker TR-17b1, treasury SPEC_DEVIATIONS B56).
//
// ZS-SVC-E-001 BNK-10 lists "functional currency" as server-resolved context; the Service Requirements catalogue, class
// S: "Client may request context but cannot override result". The Canonical Data Model gives the legal entity
// functional_currency_code, "Default functional currency; book may define reporting currency separately"; the registry
// keeps it as legal_entities.default_currency_code and serves it on GET /v1/entities/{id}. Decision request T15a: the
// treasury view follows the entity default, also where a parallel book's functional currency differs.
package ref01

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"zoiko.io/treasury-svc/internal/domain"
)

// ErrUnavailable means REF-01 could not be asked, or answered something unusable (never "no such entity").
var ErrUnavailable = errors.New("REF-01 legal entity could not be read")

// Entities reads legal entities from tenant-entity-registry-svc. Nothing is cached: an exposure is measured against the
// functional currency the registry states at that moment, and the entity record's version names it.
type Entities struct {
	base string
	http *http.Client
	now  func() time.Time

	mu        sync.Mutex
	fails     int
	openUntil time.Time
}

const (
	breakerThreshold = 5
	breakerCooldown  = 10 * time.Second
	maxBody          = 64 << 10
)

// New builds a reader. httpClient carries treasury's mTLS identity where provisioned (the registry's identity gate
// admits a verified peer as a service reading on its own account); its Timeout bounds one read.
func New(baseURL string, httpClient *http.Client) *Entities {
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 2 * time.Second}
	}
	return &Entities{base: strings.TrimRight(baseURL, "/"), http: httpClient, now: time.Now}
}

// FunctionalCurrency returns the legal entity's functional currency and the version of the entity record it was read
// from. domain.ErrLegalEntityNotInRegistry when the registry has no such entity in the tenant (or answers with another
// tenant's or another entity's record); ErrUnavailable when it could not be asked or its answer is unusable.
func (e *Entities) FunctionalCurrency(ctx context.Context, tenantID, legalEntityID string) (*domain.EntityFunctionalCurrency, error) {
	if tenantID == "" || legalEntityID == "" {
		return nil, domain.ErrLegalEntityNotInRegistry
	}
	if e.breakerOpen() {
		return nil, fmt.Errorf("%w: circuit open after repeated failures", ErrUnavailable)
	}
	fc, err := e.do(ctx, tenantID, legalEntityID)
	e.record(err == nil || errors.Is(err, domain.ErrLegalEntityNotInRegistry))
	return fc, err
}

func (e *Entities) do(ctx context.Context, tenantID, legalEntityID string) (*domain.EntityFunctionalCurrency, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, e.base+"/v1/entities/"+url.PathEscape(legalEntityID), nil)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	req.Header.Set("X-Tenant-Id", tenantID)
	req.Header.Set("X-Workload-Id", "treasury-svc")
	req.Header.Set("X-Request-Id", uuid.NewString())
	req.Header.Set("Accept", "application/json")
	resp, err := e.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("%w: unreachable: %v", ErrUnavailable, err)
	}
	defer resp.Body.Close()
	var body struct {
		LegalEntityID       string `json:"legal_entity_id"`
		TenantID            string `json:"tenant_id"`
		DefaultCurrencyCode string `json:"default_currency_code"`
		RecordVersion       *int64 `json:"record_version"`
		Code                string `json:"code"`
	}
	decodeErr := json.NewDecoder(io.LimitReader(resp.Body, maxBody)).Decode(&body)
	switch {
	case resp.StatusCode == http.StatusOK:
		if decodeErr != nil || body.RecordVersion == nil || *body.RecordVersion < 0 {
			return nil, fmt.Errorf("%w: unusable answer", ErrUnavailable)
		}
		// The registry scopes the read to the tenant; a record of another tenant or entity is never used. Both are UUIDs,
		// which the registry writes in lower case and a caller may not.
		if !strings.EqualFold(body.TenantID, tenantID) || !strings.EqualFold(body.LegalEntityID, legalEntityID) {
			return nil, domain.ErrLegalEntityNotInRegistry
		}
		if !domain.ValidCurrencyCode(body.DefaultCurrencyCode) {
			return nil, fmt.Errorf("%w: the entity's default currency %q is not a currency code", ErrUnavailable, body.DefaultCurrencyCode)
		}
		return &domain.EntityFunctionalCurrency{Currency: body.DefaultCurrencyCode, EntityVersion: *body.RecordVersion}, nil
	case resp.StatusCode == http.StatusNotFound && decodeErr == nil && body.Code == "NOT_FOUND":
		return nil, domain.ErrLegalEntityNotInRegistry
	default:
		return nil, fmt.Errorf("%w: answered %d %s", ErrUnavailable, resp.StatusCode, body.Code)
	}
}

func (e *Entities) breakerOpen() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.fails >= breakerThreshold && e.now().Before(e.openUntil)
}

func (e *Entities) record(ok bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if ok {
		e.fails = 0
		return
	}
	e.fails++
	if e.fails >= breakerThreshold {
		e.openUntil = e.now().Add(breakerCooldown)
	}
}
