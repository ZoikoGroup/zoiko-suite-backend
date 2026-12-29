package fxshadow

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"go.uber.org/zap"

	"zoiko.io/general-ledger-svc/internal/kernel"
	"zoiko.io/general-ledger-svc/internal/ref03"
)

// GL-side classification of the kernel's answer.
const (
	GLFound     = "found"      // a rate dated on the conversion date
	GLFoundAged = "found_aged" // an older rate the policy still accepts (e.g. SPOT up to 3 days)
	GLMissing   = "missing"    // RATE_MISSING
	GLStale     = "stale"      // RATE_STALE: a rate exists but is older than the policy allows
)

// Agreement label values.
const (
	AgreeYes         = "true"
	AgreeNo          = "false"
	AgreeShadowError = "shadow_error"
)

// Skip reasons.
const (
	SkipUnmappedType = "rate_type_unmapped" // GL type with no decided REF-03 mapping (internal/ref03); a guard, every kernel type is mapped
	SkipGLError      = "gl_error"           // the kernel failed for a reason that is not about a rate (unknown policy, store down)
	SkipOverload     = "overload"
	SkipCircuitOpen  = "circuit_open"
)

// Metrics are the FX shadow collectors. Label values come from closed enums: 4 gl x 3 registry x 3 agree x
// 3 mapping (internal/ref03 equivalence) = 108 series max, plus 4 skip reasons.
type Metrics struct {
	Comparisons *prometheus.CounterVec
	Skipped     *prometheus.CounterVec
	Seconds     prometheus.Histogram
}

func NewMetrics(reg prometheus.Registerer) *Metrics {
	cl := prometheus.Labels{"service": "general-ledger-svc"}
	m := &Metrics{
		Comparisons: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "gl_fx_rate_shadow_comparisons_total", ConstLabels: cl,
			Help: "Exchange rates resolved by the kernel compared with tenant-entity-registry-svc (REF-03).",
		}, []string{"gl", "registry", "agree", "mapping"}),
		Skipped: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "gl_fx_rate_shadow_skipped_total", ConstLabels: cl,
			Help: "Exchange-rate shadow comparisons not performed, by reason.",
		}, []string{"reason"}),
		Seconds: prometheus.NewHistogram(prometheus.HistogramOpts{
			Name: "gl_fx_rate_shadow_seconds", ConstLabels: cl,
			Help:    "Latency of the shadow REF-03 lookup (direct, then the inverted opposite pair).",
			Buckets: []float64{.005, .01, .025, .05, .1, .2, .3, .5, 1},
		}),
	}
	if reg != nil {
		reg.MustRegister(m.Comparisons, m.Skipped, m.Seconds)
	}
	return m
}

// maxInflight bounds concurrent comparisons; excess is skipped (reason=overload).
const maxInflight = 64

// Shadow compares kernel rate resolutions with REF-03. Safe for concurrent use.
type Shadow struct {
	reg     Registry
	m       *Metrics
	log     *zap.Logger
	timeout time.Duration
	sem     chan struct{}
	wg      sync.WaitGroup
}

func New(reg Registry, m *Metrics, log *zap.Logger, timeout time.Duration) *Shadow {
	return &Shadow{reg: reg, m: m, log: log, timeout: timeout, sem: make(chan struct{}, maxInflight)}
}

// Wrap returns an FXSource that answers exactly as inner does and compares each answer with REF-03 for tenant.
// A nil Shadow or a nil inner returns inner unchanged.
func (s *Shadow) Wrap(tenant string, inner kernel.FXSource) kernel.FXSource {
	if s == nil || inner == nil {
		return inner
	}
	return source{s: s, tenant: tenant, inner: inner}
}

// Drain waits for in-flight comparisons (tests, graceful shutdown).
func (s *Shadow) Drain() { s.wg.Wait() }

type source struct {
	s      *Shadow
	tenant string
	inner  kernel.FXSource
}

func (src source) Basis(ctx context.Context, policyID, from, to string, asOf time.Time) (*kernel.FXBasis, error) {
	b, err := src.inner.Basis(ctx, policyID, from, to, asOf)
	src.s.observe(ctx, src.tenant, policyID, from, to, asOf, b, err)
	return b, err
}

// question is what one comparison asks the registry, decided synchronously so nothing shared is read later.
type question struct {
	tenant, from, to, regType, policy, date string
	glType, mapping                         string
	gl                                      string
	glRate, glRateID, glAsOf                string
	asOf                                    string
}

func (s *Shadow) observe(ctx context.Context, tenant, policyID, from, to string, asOf time.Time, b *kernel.FXBasis, err error) {
	defer func() {
		if r := recover(); r != nil { // shadow bookkeeping must never panic a posting
			s.log.Error("fx rate shadow panicked (ignored)", zap.String("panic", fmt.Sprint(r)))
		}
	}()
	pol, ok := kernel.FXPolicyByID(policyID)
	if !ok {
		s.m.Skipped.WithLabelValues(SkipGLError).Inc()
		return
	}
	// TRANSACTION and HISTORICAL are the SPOT rate of a date (IAS 21.21); the date rule is the policy's, which is
	// why the registry is asked for SPOT on the date the kernel used (FX step 3b, internal/ref03).
	mp, mapped := ref03.RateType(pol.RateType)
	if !mapped {
		s.m.Skipped.WithLabelValues(SkipUnmappedType).Inc()
		return
	}
	day := asOf.UTC().Format("2006-01-02")
	q := question{tenant: tenant, from: from, to: to, regType: mp.RegistryType, policy: pol.ID, asOf: day,
		glType: pol.RateType, mapping: string(mp.Equivalence)}
	switch {
	case err == nil && b != nil:
		q.gl, q.date = GLFound, b.AsOf
		if b.AsOf != day {
			q.gl = GLFoundAged
		}
		q.glRate, q.glRateID, q.glAsOf = b.Rate, b.RateID, b.AsOf
	default:
		var ex *kernel.Exception
		if !errors.As(err, &ex) || (ex.Code != "RATE_MISSING" && ex.Code != "RATE_STALE") {
			s.m.Skipped.WithLabelValues(SkipGLError).Inc()
			return
		}
		q.gl, q.date = GLMissing, day
		if ex.Code == "RATE_STALE" {
			q.gl = GLStale
		}
	}
	select {
	case s.sem <- struct{}{}:
	default:
		s.m.Skipped.WithLabelValues(SkipOverload).Inc()
		return
	}
	s.wg.Add(1)
	// Detached from the posting's cancellation (the comparison outlives the request); bounded by s.timeout.
	go s.run(context.WithoutCancel(ctx), q)
}

func (s *Shadow) run(ctx context.Context, q question) {
	defer s.wg.Done()
	defer func() { <-s.sem }()
	defer func() {
		if r := recover(); r != nil {
			s.log.Error("fx rate shadow panicked (ignored)", zap.String("panic", fmt.Sprint(r)))
		}
	}()
	tctx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()
	start := time.Now()
	reg, method := s.lookup(tctx, q)
	if reg.Skipped {
		s.m.Skipped.WithLabelValues(SkipCircuitOpen).Inc()
		return
	}
	s.m.Seconds.Observe(time.Since(start).Seconds())

	regRate := ""
	if reg.Outcome == RegFound {
		regRate = Fixed12(reg.Rate)
	}
	agree := Compare(q.gl, q.glRate, reg.Outcome, regRate)
	s.m.Comparisons.WithLabelValues(q.gl, string(reg.Outcome), agree, q.mapping).Inc()
	if agree == AgreeNo {
		s.log.Warn("fx rate shadow disagreement",
			zap.String("pair", q.from+"/"+q.to),
			zap.String("policy_id", q.policy),
			zap.String("gl_rate_type", q.glType),
			zap.String("registry_rate_type", q.regType),
			zap.String("mapping", q.mapping),
			zap.String("conversion_date", q.asOf),
			zap.String("compared_market_date", q.date),
			zap.String("gl", q.gl),
			zap.String("gl_rate", q.glRate),
			zap.String("gl_rate_id", q.glRateID),
			zap.String("registry", string(reg.Outcome)),
			zap.String("registry_rate", regRate),
			zap.String("registry_method", method),
			zap.String("registry_code", reg.Code))
	}
}

// lookup asks for the direct pair and, when REF-03 has none, the opposite pair inverted: the same two places the
// kernel's own resolver looks. The returned method is "direct" or "inverse".
func (s *Shadow) lookup(ctx context.Context, q question) (Lookup, string) {
	l := s.reg.Rate(ctx, q.tenant, q.from, q.to, q.regType, q.date)
	if l.Outcome != RegMissing {
		return l, "direct"
	}
	inv := s.reg.Rate(ctx, q.tenant, q.to, q.from, q.regType, q.date)
	if inv.Outcome == RegFound {
		inv.Rate = new(big.Rat).Inv(inv.Rate)
	}
	return inv, "inverse"
}

// Compare is the agreement of one comparison. A registry error is never a (dis)agreement.
func Compare(gl, glRate string, reg RegistryOutcome, regRate string) string {
	switch {
	case reg == RegError:
		return AgreeShadowError
	case gl == GLFound || gl == GLFoundAged:
		if reg == RegFound && regRate == glRate {
			return AgreeYes
		}
		return AgreeNo
	default: // GL had no usable rate
		if reg == RegMissing {
			return AgreeYes
		}
		return AgreeNo
	}
}

// Fixed12 renders a rate exactly as the kernel's resolver does (12 decimal places, trailing zeros trimmed), so the
// two are compared on the value a posting would actually use.
func Fixed12(r *big.Rat) string {
	s := r.FloatString(12)
	s = strings.TrimRight(s, "0")
	return strings.TrimSuffix(s, ".")
}
