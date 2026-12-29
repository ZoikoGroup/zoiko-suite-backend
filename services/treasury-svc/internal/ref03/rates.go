// Package ref03 reads exchange rates from REF-03 (tenant-entity-registry-svc) for BNK-10 FX exposure.
//
// BNK-10 resolves "approved spot/forward/reference rates" as server-resolved context and depends on "REF FX"; REF-03
// owns exchange rates. With FX_RATE_SOURCE_MODE=registry, treasury's exposure translation takes the approved REF-03
// SPOT rate instead of the untyped, unsourced rates recorded through POST /v1/treasury/fx/rates. See
// SPEC_DEVIATIONS.md (BNK-10 exchange rates).
package ref03

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"zoiko.io/treasury-svc/internal/domain"
)

// RateType is the REF-03 rate type treasury translates exposure at: a position's current value, i.e. SPOT.
const RateType = "SPOT"

// treasuryScale is fx_rates.rate / fx_exposure_snapshots.rate_used: NUMERIC(20,8).
const treasuryScale = 8

// ErrUnavailable means REF-03 could not be asked (never "no rate").
var ErrUnavailable = errors.New("REF-03 exchange rates could not be read")

// Rates reads the latest approved REF-03 SPOT rate of a pair within MaxAgeDays.
type Rates struct {
	base       string
	http       *http.Client
	MaxAgeDays int
	now        func() time.Time

	mu        sync.Mutex
	fails     int
	openUntil time.Time
}

const (
	breakerThreshold = 5
	breakerCooldown  = 10 * time.Second
)

// New builds a reader. httpClient carries treasury's mTLS identity where provisioned; its Timeout bounds one read.
func New(baseURL string, httpClient *http.Client, maxAgeDays int) *Rates {
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 2 * time.Second}
	}
	return &Rates{base: strings.TrimRight(baseURL, "/"), http: httpClient, MaxAgeDays: maxAgeDays, now: time.Now}
}

type latest struct {
	rate          *big.Rat
	raw           string // the rate exactly as REF-03 stated it
	marketDate    time.Time
	observationID string
}

var errMissing = errors.New("missing")

// Latest returns base/quote as a treasury FXRate: the direct pair, else the opposite pair inverted, rounded half away
// from zero to treasury's 8 decimals. RateID names the exact REF-03 observation (an observation never changes);
// EffectiveAt is the rate's market date, so treasury's staleness flag reads REF-03's date. domain.ErrFXRateNotFound
// when REF-03 has no approved rate in the window; ErrUnavailable when it could not be asked.
func (r *Rates) Latest(ctx context.Context, tenantID, base, quote string) (*domain.FXRate, error) {
	day := r.now().UTC().Format("2006-01-02")
	l, err := r.read(ctx, tenantID, base, quote, day)
	inverse := false
	if errors.Is(err, errMissing) {
		l, err = r.read(ctx, tenantID, quote, base, day)
		inverse = true
	}
	if errors.Is(err, errMissing) {
		return nil, fmt.Errorf("%w: REF-03 has no approved %s rate for %s/%s dated %s or up to %d day(s) before", domain.ErrFXRateNotFound, RateType, base, quote, day, r.MaxAgeDays)
	}
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	v := l.rate
	ref := "ref03:" + l.observationID
	if inverse {
		v, ref = new(big.Rat).Inv(v), ref+":inverse"
	}
	rounded := v.FloatString(treasuryScale)
	if rr, _ := new(big.Rat).SetString(rounded); rr == nil || rr.Sign() <= 0 {
		return nil, fmt.Errorf("%w: REF-03 rate for %s/%s is below treasury's %d-decimal precision", domain.ErrFXRateNotFound, base, quote, treasuryScale)
	}
	return &domain.FXRate{RateID: ref, TenantID: tenantID, CurrencyPair: base + "/" + quote, Rate: domain.Decimal(rounded),
		EffectiveAt: l.marketDate, RecordedByPrincipalID: "REF-03", CreatedAt: l.marketDate}, nil
}

// SpotRate is a cash position's translation rate (tracker TR-08, directive T11): the approved direct base/quote
// SPOT observation within MaxAgeDays of today, exactly as REF-03 stated it (no rounding). Never the opposite pair
// inverted, and never a cross through a third currency: the directive forbids either without an approved rule.
// domain.ErrFXRateNotFound when REF-03 has no such rate, domain.ErrTranslationRateInvalid when its rate is not a
// positive terminating decimal, ErrUnavailable when it could not be asked.
func (r *Rates) SpotRate(ctx context.Context, tenantID, base, quote string) (*domain.TranslationRate, error) {
	day := r.now().UTC().Format("2006-01-02")
	l, err := r.read(ctx, tenantID, base, quote, day)
	if errors.Is(err, errMissing) {
		return nil, fmt.Errorf("%w: REF-03 has no approved direct %s rate for %s/%s dated %s or up to %d day(s) before", domain.ErrFXRateNotFound, RateType, base, quote, day, r.MaxAgeDays)
	}
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	exact, perr := domain.ParseAmount(l.raw)
	if perr != nil || exact.Sign() <= 0 {
		return nil, fmt.Errorf("%w: REF-03 rate %q for %s/%s", domain.ErrTranslationRateInvalid, l.raw, base, quote)
	}
	return &domain.TranslationRate{RateID: "ref03:" + l.observationID, Source: "REF-03", RateType: RateType, Base: base, Quote: quote,
		Rate: domain.Decimal(domain.CanonicalAmount(exact)), MarketDate: l.marketDate}, nil
}

func (r *Rates) read(ctx context.Context, tenantID, base, quote, day string) (*latest, error) {
	if r.breakerOpen() {
		return nil, errors.New("circuit open after repeated failures")
	}
	l, err := r.do(ctx, tenantID, base, quote, day)
	r.record(err == nil || errors.Is(err, errMissing))
	return l, err
}

func (r *Rates) do(ctx context.Context, tenantID, base, quote, day string) (*latest, error) {
	q := url.Values{}
	q.Set("base", base)
	q.Set("quote", quote)
	q.Set("rate_type", RateType)
	q.Set("market_date", day)
	q.Set("max_age_days", fmt.Sprint(r.MaxAgeDays))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, r.base+"/v1/fx/rates:latest?"+q.Encode(), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("X-Tenant-Id", tenantID)
	req.Header.Set("X-Workload-Id", "treasury-svc")
	req.Header.Set("X-Request-Id", uuid.NewString())
	req.Header.Set("Accept", "application/json")
	resp, err := r.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("unreachable: %w", err)
	}
	defer resp.Body.Close()
	var body struct {
		Rate       string `json:"rate"`
		MarketDate string `json:"market_date"`
		Code       string `json:"code"`
		Components []struct {
			ObservationID string `json:"observation_id"`
		} `json:"components"`
	}
	decodeErr := json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&body)
	switch {
	case resp.StatusCode == http.StatusOK:
		v, ok := new(big.Rat).SetString(body.Rate)
		md, derr := time.Parse("2006-01-02", body.MarketDate)
		if decodeErr != nil || !ok || v.Sign() <= 0 || derr != nil || len(body.Components) != 1 || body.Components[0].ObservationID == "" {
			return nil, errors.New("unusable answer")
		}
		return &latest{rate: v, raw: body.Rate, marketDate: md.UTC(), observationID: body.Components[0].ObservationID}, nil
	case resp.StatusCode == http.StatusNotFound && decodeErr == nil && body.Code == "FX_RATE_MISSING":
		return nil, errMissing
	default:
		return nil, fmt.Errorf("answered %d %s", resp.StatusCode, body.Code)
	}
}

func (r *Rates) breakerOpen() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.fails >= breakerThreshold && r.now().Before(r.openUntil)
}

func (r *Rates) record(ok bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if ok {
		r.fails = 0
		return
	}
	r.fails++
	if r.fails >= breakerThreshold {
		r.openUntil = r.now().Add(breakerCooldown)
	}
}
