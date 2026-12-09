package registry_test

// AuthorizeTenantRead (9 Dec 2026): a person needs TENANT_READ; a service
// reading on its own account is admitted without a grant check; nobody
// identified is refused. See idenv.ClassifyReader for the rule.

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"zoiko.io/tenant-entity-registry-svc/internal/domain"
	"zoiko.io/tenant-entity-registry-svc/internal/registry"
)

func readerCtx(principal, basis, workload string) context.Context {
	ctx := domain.WithTenant(context.Background(), orgTenant)
	if principal != "" {
		ctx = domain.WithPrincipal(ctx, principal)
	}
	return domain.WithReader(ctx, basis, workload)
}

func TestAuthorizeTenantRead(t *testing.T) {
	const person = "01M9D1RYDDRFH8V7AZH2Z986KS"
	refuse := denyActions{"tenant.read": true}

	cases := []struct {
		name  string
		authz denyActions
		ctx   context.Context
		want  error
	}{
		{"a person without TENANT_READ is refused", refuse, readerCtx(person, "verified_envelope", ""), registry.ErrUnauthorized},
		{"a person holding TENANT_READ reads", denyActions{}, readerCtx(person, "verified_envelope", ""), nil},
		{"a verified service reads with no grant check", refuse, readerCtx("", "mtls_peer", "identity-context-svc"), nil},
		{"a peer resolving a user's envelope is still the service reading", refuse, readerCtx(person, "mtls_peer", "general-ledger-svc"), nil},
		{"nobody identified is refused", denyActions{}, readerCtx("", "", ""), registry.ErrUnauthenticated},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			svc := newSvc(t, newMemStore(), c.authz, acceptAllJurisd{})
			err := svc.AuthorizeTenantRead(c.ctx)
			if c.want == nil {
				require.NoError(t, err)
				return
			}
			require.ErrorIs(t, err, c.want)
		})
	}
}

// RG-2: the entity directory and the master data follow the same rule, each on
// its own action (ENTITY_READ, MASTER_DATA_READ).
func TestAuthorizeEntityAndMasterDataRead(t *testing.T) {
	const person = "01M9D1RYDDRFH8V7AZH2Z986KS"
	checks := []struct {
		name   string
		action string
		call   func(*registry.Service, context.Context) error
	}{
		{"entity", "entity.read", (*registry.Service).AuthorizeEntityRead},
		{"master data", "master-data.read", (*registry.Service).AuthorizeMasterDataRead},
	}
	for _, chk := range checks {
		cases := []struct {
			name  string
			authz denyActions
			ctx   context.Context
			want  error
		}{
			{"a person without the action is refused", denyActions{chk.action: true}, readerCtx(person, "verified_envelope", ""), registry.ErrUnauthorized},
			{"a person holding the action reads", denyActions{}, readerCtx(person, "verified_envelope", ""), nil},
			{"a person refused only TENANT_READ still reads", denyActions{"tenant.read": true}, readerCtx(person, "verified_envelope", ""), nil},
			{"a verified service reads with no grant check", denyActions{chk.action: true}, readerCtx("", "mtls_peer", "gateway-auth-svc"), nil},
			{"a peer resolving a user's envelope is still the service reading", denyActions{chk.action: true}, readerCtx(person, "mtls_peer", "authorization-svc"), nil},
			{"nobody identified is refused", denyActions{}, readerCtx("", "", ""), registry.ErrUnauthenticated},
		}
		for _, c := range cases {
			t.Run(chk.name+": "+c.name, func(t *testing.T) {
				svc := newSvc(t, newMemStore(), c.authz, acceptAllJurisd{})
				err := chk.call(svc, c.ctx)
				if c.want == nil {
					require.NoError(t, err)
					return
				}
				require.ErrorIs(t, err, c.want)
			})
		}
	}
}
