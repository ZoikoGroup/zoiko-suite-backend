package oidc

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"unicode"

	"go.uber.org/zap"

	"zoiko.io/identity-context-svc/internal/domain"
	"zoiko.io/identity-context-svc/internal/siem"
	idenv "zoiko.io/identity-envelope"
)

// Tenant-scoped workload envelopes (tracker TR-05d4a; CTO directive ZS-FIN-CTO-003 Q12; SPEC_DEVIATIONS "Tenant-scoped
// workload envelopes").
//
// A workload client registered with one tenant_id gets envelopes for that tenant only, and one registered with none
// gets "platform" envelopes. A platform service that acts in every tenant (treasury-svc posting its corrections to the
// general ledger) needs neither: it needs an envelope for the tenant it is acting in, and only for a tenant that has
// enrolled it. A tenant_scoped client asks with tenant_id and gets one when, and only while, that tenant holds an
// ACTIVE SERVICE_ACCOUNT subject whose external_id is "workload:<client_id>": the tenant's own record that the
// workload may act in it, created and disabled by its administrators through the subject lifecycle.
//
// What it guarantees, beyond an ordinary client-credentials envelope:
//   - the client authenticated by its certificate over mTLS, so the envelope is always bound to that certificate
//     (cnf x5t#S256, RFC 8705) and useless to anyone else;
//   - the principal is the tenant's own subject, so authorization in that tenant (bindings, grants, suspension) applies
//     to it as to any other principal, and nothing is evaluated as a shared cross-tenant identity;
//   - the session status relying parties check (AU-01) follows the enrolment: disabling the subject ends every live
//     envelope at the next check, not at expiry;
//   - only client credentials: a tenant-scoped client never exchanges a person's envelope (Q12: no human token
//     forwarding, no impersonation).

// WorkloadExternalIDPrefix prefixes the client_id in the external_id of the subject that enrols a workload in a tenant.
const WorkloadExternalIDPrefix = "workload:"

// maxTenantIDLength is the width of principals.tenant_id.
const maxTenantIDLength = 255

// validTenantScoped checks a tenant_scoped registration: a workload client that authenticates only by its certificate,
// is pinned to no tenant, names its audiences, and uses client credentials alone.
func validTenantScoped(c Client) error {
	switch {
	case c.ClientType != ClientWorkload:
		return fmt.Errorf("client %q: only a workload client can be tenant_scoped", c.ClientID)
	case c.TLSClientAuthSubject == "" || c.SecretSHA256 != "":
		return fmt.Errorf("client %q: a tenant_scoped client authenticates by its certificate only (tls_client_auth_subject, no secret)", c.ClientID)
	case c.TenantID != "":
		return fmt.Errorf("client %q: a tenant_scoped client has no fixed tenant_id", c.ClientID)
	case len(c.GrantTypes) != 1 || !c.Allows(GrantClientCredentials):
		return fmt.Errorf("client %q: a tenant_scoped client uses client_credentials only", c.ClientID)
	case len(c.AllowedAudiences) == 0:
		return fmt.Errorf("client %q: a tenant_scoped client names the audiences it may reach", c.ClientID)
	}
	for _, a := range c.AllowedAudiences {
		if a = strings.TrimSpace(a); a == "" || a == "*" {
			return fmt.Errorf("client %q: a tenant_scoped client names each audience; %q is not one", c.ClientID, a)
		}
	}
	return nil
}

// validTenantID refuses an empty, over-long or non-printable tenant id.
func validTenantID(s string) bool {
	if s == "" || len(s) > maxTenantIDLength {
		return false
	}
	for _, r := range s {
		if unicode.IsSpace(r) || !unicode.IsPrint(r) {
			return false
		}
	}
	return true
}

// workloadSubject decides the tenant and principal of a client-credentials envelope.
func (p *Provider) workloadSubject(r *http.Request, c *Client) (tenant, principalID string, oe *oauthError) {
	requested := strings.TrimSpace(r.PostFormValue("tenant_id"))
	if !c.TenantScoped {
		tenant = c.TenantID
		if tenant == "" {
			tenant = "platform"
		}
		if requested != "" && requested != tenant {
			return "", "", errInvalidRequest("this client's envelopes are issued for its registered tenant only")
		}
		return tenant, WorkloadExternalIDPrefix + c.ClientID, nil
	}
	if !validTenantID(requested) {
		return "", "", errInvalidRequest("tenant_id is required for a tenant-scoped workload")
	}
	peer := p.o.PeerName(r)
	if peer == "" || peer != c.TLSClientAuthSubject || r.TLS == nil || len(r.TLS.PeerCertificates) == 0 {
		return "", "", errUnauthorizedClient("a tenant-scoped workload authenticates with its certificate over mTLS")
	}
	ctx := r.Context()
	enrolled, err := p.o.Store.FindWorkloadEnrollment(ctx, WorkloadExternalIDPrefix+c.ClientID, requested)
	if err != nil {
		p.o.Log.Error("workload enrolment lookup failed", zap.String("client_id", c.ClientID),
			zap.String("tenant_id", requested), zap.Error(err))
		return "", "", errServer("the workload's enrolment could not be checked")
	}
	if !enrolmentActive(enrolled, "") {
		p.o.Log.Warn("tenant-scoped workload envelope refused: not enrolled in the tenant",
			zap.String("client_id", c.ClientID), zap.String("tenant_id", requested), zap.String("correlation_id", p.correlation(r)))
		p.stream(ctx, requested, "security.workload.unenrolled_tenant", siem.SeverityHigh,
			fmt.Sprintf("workload %s asked for an envelope in a tenant that has not enrolled it", c.ClientID))
		return "", "", errUnauthorizedClient("the workload is not enrolled in this tenant")
	}
	return requested, enrolled.PrincipalID, nil
}

// enrolmentActive reports whether pr is a live enrolment: an ACTIVE SERVICE_ACCOUNT subject, and, when principalID is
// given, the same subject an envelope was issued to (a re-created enrolment is a different subject).
func enrolmentActive(pr *domain.Principal, principalID string) bool {
	return pr != nil && pr.PrincipalType == domain.PrincipalTypeServiceAccount && pr.Status == domain.PrincipalStatusActive &&
		(principalID == "" || pr.PrincipalID == principalID)
}

// workloadSessionStatus answers AU-01 for a workload envelope: its client must still be registered, and a
// tenant-scoped client's enrolment must still be live in the envelope's tenant.
func (p *Provider) workloadSessionStatus(ctx context.Context, env *domain.IdentityContextEnvelope, st idenv.SessionStatus) idenv.SessionStatus {
	clientID := strings.SplitN(strings.TrimPrefix(st.SessionContextID, workloadSessionPrefix), ":", 2)[0]
	c, ok := p.o.Clients.Get(clientID)
	if !ok || c.ClientType != ClientWorkload {
		st.Reason = "WORKLOAD_DISABLED"
		return st
	}
	if !c.TenantScoped {
		st.Active = true
		return st
	}
	enrolled, err := p.o.Store.FindWorkloadEnrollment(ctx, WorkloadExternalIDPrefix+c.ClientID, env.TenantID)
	if err != nil {
		p.o.Log.Error("workload enrolment lookup failed", zap.String("client_id", c.ClientID), zap.Error(err))
		st.Reason = "UNAVAILABLE"
		return st
	}
	if !enrolmentActive(enrolled, env.Principal.PrincipalID) {
		st.Reason = "WORKLOAD_NOT_ENROLLED"
		return st
	}
	st.Active = true
	return st
}
