// Package workload admits a platform workload, acting in a tenant under its own identity, to the routes this service
// registers for it (tracker TR-05d4b; CTO directive ZS-FIN-CTO-003 Q12: "dedicated treasury-svc short-lived workload
// credentials, audience and scope restricted to treasury-specific posting and intercompany commands; no human token
// forwarding, interactive login or role impersonation. GL/intercompany independently validate identity, permitted
// entity/book, source event, evidence and policy").
//
// The workload port is a second listener in front of the same router, and every request on it passes, in order:
//
//  1. internal/mtlslistener: mutual TLS with a certificate mtls-management-svc issued, whose name is in
//     WORKLOAD_CLIENTS (otherwise 403 workload_not_registered);
//  2. the identity gate built by NewGate (identity-envelope, require mode): the envelope's signature and issuer, this
//     service's own audience and no other, its binding to the certificate presented (cnf x5t#S256), and its session
//     status at identity-context (a disabled enrolment ends it); X-Principal-Id and X-Tenant-Id are then the envelope's
//     and nothing else, and a request naming another tenant is refused;
//  3. Scope: a workload's own envelope (a SERVICE_ACCOUNT, issued to the certificate's workload, for a tenant), on a
//     route registered for that workload. A person's envelope is refused here: nobody's token is forwarded.
//
// What the workload may then do is the handlers' business: they read the Caller from the context, check the workload
// action on the entity in that tenant (authorization-svc evaluates the tenant's workload binding and grants), and
// apply their own source and evidence rules. The plaintext listener is unchanged and never carries a Caller.
//
// The same file is used verbatim by general-ledger-svc and intercompany-accounting-svc.
package workload

import (
	"context"
	"net/http"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"go.uber.org/zap"

	idenv "zoiko.io/identity-envelope"
	"zoiko.io/identity-envelope/apicontract"
)

// principalTypeServiceAccount is identity-context's principal type for a workload's own envelope.
const principalTypeServiceAccount = "SERVICE_ACCOUNT"

// Caller is the verified workload a request on the workload port comes from.
type Caller struct {
	// Workload is the service name on the certificate (and the envelope's azp).
	Workload string
	// PrincipalID is the tenant's enrolment subject the envelope names: the principal authorization sees.
	PrincipalID string
	// TenantID is the tenant the envelope was issued for.
	TenantID string
}

type ctxKey struct{}

// FromContext returns the request's verified workload; false on the plaintext listener.
func FromContext(ctx context.Context) (Caller, bool) {
	c, ok := ctx.Value(ctxKey{}).(Caller)
	return c, ok && c.Workload != ""
}

// WithCaller returns ctx carrying c (Scope, and tests).
func WithCaller(ctx context.Context, c Caller) context.Context {
	return context.WithValue(ctx, ctxKey{}, c)
}

// Route is a method and a path pattern a workload may call.
type Route struct {
	Method string
	Path   *regexp.Regexp
}

// R builds a Route; pattern is anchored at both ends.
func R(method, pattern string) Route {
	return Route{Method: method, Path: regexp.MustCompile("^" + pattern + "$")}
}

func allowed(routes []Route, r *http.Request) bool {
	for _, rt := range routes {
		if rt.Method == r.Method && rt.Path.MatchString(r.URL.Path) {
			return true
		}
	}
	return false
}

// Scope admits a workload's own tenant envelope to the routes registered for that workload. It runs after the gate.
func Scope(routes map[string][]Route, log *zap.Logger) func(http.Handler) http.Handler {
	if log == nil {
		log = zap.NewNop()
	}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			id, ok := idenv.FromContext(r.Context())
			if !ok || id.Basis != idenv.BasisEnvelope || id.Claims == nil || id.Workload == "" {
				apicontract.WriteError(w, r, http.StatusUnauthorized, "workload_identity_required",
					"the workload port admits a workload's own identity envelope, over mTLS")
				return
			}
			c := id.Claims
			refuse := func(code, detail string) {
				log.Warn("workload request refused", zap.String("code", code), zap.String("workload", id.Workload),
					zap.String("principal_id", c.PrincipalID()), zap.String("tenant_id", c.TenantID),
					zap.String("method", r.Method), zap.String("path", r.URL.Path))
				apicontract.WriteError(w, r, http.StatusForbidden, code, detail)
			}
			switch {
			case c.Principal.PrincipalType != principalTypeServiceAccount:
				refuse("workload_identity_required", "a person's identity envelope is not accepted on the workload port")
			case c.AuthorizedParty != id.Workload:
				refuse("workload_identity_mismatch", "the identity envelope was issued to another workload")
			case c.Cnf == nil || c.Cnf.X5TS256 == "":
				// The gate checked the binding of a bound envelope; an unbound one would work for whoever holds it.
				refuse("workload_binding_required", "a workload's envelope must be bound to its certificate")
			case c.TenantID == "" || c.TenantID == "platform" || c.PrincipalID() == "":
				refuse("workload_tenant_required", "a workload acts in a tenant under the tenant's enrolment of it")
			case !allowed(routes[id.Workload], r):
				refuse("workload_scope", "this workload may not call "+r.Method+" "+r.URL.Path)
			default:
				next.ServeHTTP(w, r.WithContext(WithCaller(r.Context(),
					Caller{Workload: id.Workload, PrincipalID: c.PrincipalID(), TenantID: c.TenantID})))
			}
		})
	}
}

// Settings locate identity-context for the gate. Read from the identity-envelope environment (IDENTITY_JWKS_URL,
// IDENTITY_ISSUER, IDENTITY_INTROSPECT_URL, IDENTITY_REVOCATION_TTL_SECONDS) with its defaults.
type Settings struct {
	JWKSURL       string
	Issuer        string
	IntrospectURL string
	RevocationTTL time.Duration
}

// SettingsFromEnv reads Settings.
func SettingsFromEnv() Settings {
	s := Settings{
		JWKSURL:       envOr("IDENTITY_JWKS_URL", "http://identity-context-svc:8080/.well-known/jwks.json"),
		Issuer:        envOr("IDENTITY_ISSUER", "identity-context-svc"),
		IntrospectURL: envOr("IDENTITY_INTROSPECT_URL", "http://identity-context-svc:8080/v1/context/session/introspect"),
		RevocationTTL: 5 * time.Second,
	}
	if n, err := strconv.Atoi(os.Getenv("IDENTITY_REVOCATION_TTL_SECONDS")); err == nil && n > 0 && n <= 60 {
		s.RevocationTTL = time.Duration(n) * time.Second
	}
	return s
}

func envOr(k, def string) string {
	if v := strings.TrimSpace(os.Getenv(k)); v != "" {
		return v
	}
	return def
}

// NewGate builds the workload port's identity gate: require mode, this service's own audience only (no legacy shared
// audience), certificate binding enforced, session status checked and refused when it cannot be checked, and no peer
// that may vouch for a principal without an envelope.
func NewGate(service string, s Settings, client *http.Client, log *zap.Logger) (*idenv.Gate, error) {
	return newGate(service, idenv.NewJWKS(s.JWKSURL, 5*time.Minute, client), s.Issuer,
		idenv.NewIntrospector(s.IntrospectURL, client), s.RevocationTTL, log)
}

func newGate(service string, keys idenv.KeySource, issuer string, status idenv.StatusSource, ttl time.Duration, log *zap.Logger) (*idenv.Gate, error) {
	v, err := idenv.NewVerifier(idenv.VerifierOptions{Keys: keys, Issuer: issuer, Audience: service})
	if err != nil {
		return nil, err
	}
	return idenv.NewGate(idenv.GateOptions{
		Service: service, Mode: idenv.ModeRequire, Verifier: v, EnforceBinding: true, Log: log,
		Revocation: idenv.NewRevocation(idenv.RevocationOptions{Source: status, ActiveTTL: ttl, Fail: idenv.FailClosed}),
	})
}

// Handler is the workload port's handler chain in front of router.
func Handler(gate *idenv.Gate, routes map[string][]Route, router http.Handler, log *zap.Logger) http.Handler {
	return gate.Middleware(Scope(routes, log)(router))
}
