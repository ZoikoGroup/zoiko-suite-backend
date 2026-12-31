// Package provider is the seam between this service and the external
// e-signature providers it orchestrates (DocuSign, Adobe Sign — see
// domain.ProviderDocuSign / domain.ProviderAdobeSign).
//
// STATUS: a DocuSign adapter (docusign.go: JWT grant + eSignature REST v2.1)
// is compiled in and enabled with ESIGN_PROVIDERS=DOCUSIGN plus its DOCUSIGN_*
// credentials. There is no Adobe Sign client and no signed webhook receiver
// yet. With no provider listed (the default) the registry is empty, and every
// operation that would assert a provider fact (an envelope was SENT, a signer
// VIEWED/SIGNED/DECLINED) is refused with ErrNotConfigured, which handlers map
// to 503 "esignature_provider_not_configured".
//
// Previously CreateEnvelope stored every envelope as SENT and published
// esignature.envelope.sent without contacting anyone — the "signature
// theater" ZS-SVC-S-001 §DRC-05 forbids. Failing closed is the honest answer
// until an adapter exists.
//
// Adding a real adapter: implement Adapter, register its constructor in
// builtin, and list its name in ESIGN_PROVIDERS. A name listed in
// ESIGN_PROVIDERS with no implementation fails startup (see Build), so a
// misconfiguration is loud rather than silently fake.
package provider

import (
	"context"
	"errors"
	"fmt"
	"strings"
)

// ErrNotConfigured means no adapter is configured for the requested provider.
var ErrNotConfigured = errors.New("esignature provider not configured")

// SendRequest is what an adapter needs to create and send an envelope.
type SendRequest struct {
	TenantID      string
	EnvelopeID    string
	DocumentTitle string
	SignerEmail   string
	SignerName    string
}

// SendResult carries the provider's own transaction/envelope id.
type SendResult struct {
	ExternalRef string
}

// Adapter is a real provider integration.
type Adapter interface {
	Name() string
	Send(ctx context.Context, req SendRequest) (SendResult, error)
}

// Registry resolves a provider name to its adapter.
type Registry struct {
	adapters map[string]Adapter
	order    []string
}

// NewRegistry builds a registry from adapters (used by Build and by tests).
func NewRegistry(adapters ...Adapter) *Registry {
	r := &Registry{adapters: map[string]Adapter{}}
	for _, a := range adapters {
		name := strings.ToUpper(a.Name())
		if _, dup := r.adapters[name]; !dup {
			r.order = append(r.order, name)
		}
		r.adapters[name] = a
	}
	return r
}

// builtin lists the adapters compiled into this binary; each adapter file
// registers itself in init (see docusign.go).
var builtin = map[string]func() (Adapter, error){}

// Build returns the registry for the comma-separated ESIGN_PROVIDERS value.
// Empty means no provider (fail closed). A listed name without a compiled-in
// adapter is a configuration error.
func Build(names string) (*Registry, error) {
	var adapters []Adapter
	for _, n := range strings.Split(names, ",") {
		n = strings.ToUpper(strings.TrimSpace(n))
		if n == "" {
			continue
		}
		ctor, ok := builtin[n]
		if !ok {
			return nil, fmt.Errorf("ESIGN_PROVIDERS lists %q but no adapter for it is implemented in this build", n)
		}
		a, err := ctor()
		if err != nil {
			return nil, fmt.Errorf("provider %s: %w", n, err)
		}
		adapters = append(adapters, a)
	}
	return NewRegistry(adapters...), nil
}

// Configured reports whether any provider adapter is available.
func (r *Registry) Configured() bool { return r != nil && len(r.adapters) > 0 }

// Resolve returns the adapter for name; an empty name selects the first
// configured adapter. ErrNotConfigured when there is none.
func (r *Registry) Resolve(name string) (Adapter, error) {
	if !r.Configured() {
		return nil, ErrNotConfigured
	}
	if name == "" {
		return r.adapters[r.order[0]], nil
	}
	a, ok := r.adapters[strings.ToUpper(name)]
	if !ok {
		return nil, ErrNotConfigured
	}
	return a, nil
}

// ErrOutcomeUnknown is what an adapter returns when it cannot tell whether the
// provider acted (timeout, connection dropped after the request left). The caller
// records the attempt UNKNOWN; it is never treated as a failure and never retried.
var ErrOutcomeUnknown = errors.New("esignature provider outcome unknown")

// ErrUnsupported means the adapter does not implement an optional operation.
var ErrUnsupported = errors.New("esignature provider adapter does not support this operation")

// Voider is implemented by adapters that can void an envelope at the provider.
type Voider interface {
	Void(ctx context.Context, req VoidRequest) error
}

// StateReporter is implemented by adapters that can report the provider's own
// state of an envelope, including each signer's progress. It is separate from
// StatusChecker, which answers only the envelope status string.
type StateReporter interface {
	ReportState(ctx context.Context, req StatusRequest) (StatusResult, error)
}

type VoidRequest struct {
	TenantID    string
	EnvelopeID  string
	ExternalRef string
	Reason      string
}

type StatusRequest struct {
	TenantID    string
	EnvelopeID  string
	ExternalRef string
}

// SignerState is one signer's progress as the provider reports it.
type SignerState struct {
	Email string
	State string // VIEWED | SIGNED | DECLINED
}

// StatusResult is the provider's own view. EnvelopeStatus is one of SENT, DELIVERED,
// SIGNED, DECLINED, EXPIRED, VOIDED.
type StatusResult struct {
	EnvelopeStatus string
	Signers        []SignerState
}

// IsUnknownOutcome classifies a provider error as "we cannot know what happened".
func IsUnknownOutcome(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, ErrOutcomeUnknown) || errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var ne interface{ Timeout() bool }
	return errors.As(err, &ne) && ne.Timeout()
}

// StatusChecker is implemented by adapters that can report an envelope's
// current state at the provider. It returns one of the envelope statuses
// (SENT, DELIVERED, SIGNED, VOIDED, or DECLINED), so a caller-supplied
// provider fact can be checked against the provider before it is recorded.
type StatusChecker interface {
	Status(ctx context.Context, externalRef string) (string, error)
}
