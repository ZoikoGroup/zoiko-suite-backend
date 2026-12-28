package store_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"zoiko.io/banking-connector-svc/internal/domain"
	"zoiko.io/banking-connector-svc/internal/middleware"
	"zoiko.io/banking-connector-svc/internal/store"
)

// TestBNK02_ConnectionLifecycle_CAS_Transitions is the real proof of the
// consent state machine's CAS enforcement: each command only succeeds
// from the states the doc names, and illegal transitions are rejected
// rather than silently applied.
func TestBNK02_ConnectionLifecycle_CAS_Transitions(t *testing.T) {
	admin := openAdminPool(t)
	appPool := appRolePool(t, admin)
	s := store.NewPgStore(appPool, store.WithEventRegion("uk"))

	ctx := middleware.WithTenant(context.Background(), "tenant-bnk02-a")

	conn, created, err := s.InitiateConnection(ctx, domain.InitiateConnectionParams{
		TenantID: "tenant-bnk02-a", LegalEntityID: "le-a", BankAccountID: "acct-1", ProviderRef: "plaid",
		BankName: "Test Bank", Region: "US", RequestedScope: []string{"balances", "transactions"},
		CreatedByPrincipalID: "auditor-1", CorrelationID: "corr-initiate-1",
	})
	if err != nil || !created {
		t.Fatalf("initiate: created=%v err=%v", created, err)
	}
	if conn.Status != domain.ConnStatusRequested {
		t.Fatalf("expected REQUESTED, got %s", conn.Status)
	}

	// Activating before authorization is complete must be rejected.
	if _, err := s.ActivateConnection(ctx, domain.ActivateConnectionParams{ConnectionID: conn.ConnectionID, TenantID: "tenant-bnk02-a", ActorPrincipalID: "ops-1"}); err != domain.ErrInvalidConnectionTransition {
		t.Fatalf("expected ErrInvalidConnectionTransition activating a REQUESTED connection, got %v", err)
	}

	authorized, err := s.CompleteConnectionAuthorization(ctx, domain.CompleteConnectionAuthorizationParams{
		ConnectionID: conn.ConnectionID, TenantID: "tenant-bnk02-a", TokenLeaseRef: "lease-abc123",
		GrantedScope: []string{"balances"}, ActorPrincipalID: "ops-1",
	})
	if err != nil || authorized.Status != domain.ConnStatusAuthorizing {
		t.Fatalf("complete authorization: status=%v err=%v", authorized, err)
	}

	active, err := s.ActivateConnection(ctx, domain.ActivateConnectionParams{ConnectionID: conn.ConnectionID, TenantID: "tenant-bnk02-a", ActorPrincipalID: "ops-1"})
	if err != nil || active.Status != domain.ConnStatusActive {
		t.Fatalf("activate: status=%v err=%v", active, err)
	}

	// Reactivating an already-ACTIVE connection must be rejected — not a
	// silent no-op.
	if _, err := s.ActivateConnection(ctx, domain.ActivateConnectionParams{ConnectionID: conn.ConnectionID, TenantID: "tenant-bnk02-a", ActorPrincipalID: "ops-1"}); err != domain.ErrInvalidConnectionTransition {
		t.Fatalf("expected ErrInvalidConnectionTransition re-activating an ACTIVE connection, got %v", err)
	}

	suspended, err := s.SuspendConnection(ctx, domain.SuspendConnectionParams{ConnectionID: conn.ConnectionID, TenantID: "tenant-bnk02-a", Reason: "suspicious activity", ActorPrincipalID: "ops-1"})
	if err != nil || suspended.Status != domain.ConnStatusSuspended {
		t.Fatalf("suspend: status=%v err=%v", suspended, err)
	}

	reconnected, err := s.ReconnectProvider(ctx, domain.ReconnectProviderParams{ConnectionID: conn.ConnectionID, TenantID: "tenant-bnk02-a", ActorPrincipalID: "ops-1"})
	if err != nil || reconnected.Status != domain.ConnStatusActive {
		t.Fatalf("reconnect: status=%v err=%v", reconnected, err)
	}

	// Full event trail must exist for every transition above.
	history, err := s.ListConnectionEvents(ctx, "tenant-bnk02-a", conn.ConnectionID)
	if err != nil {
		t.Fatalf("list events: %v", err)
	}
	wantEvents := []string{
		domain.EventConnectionRequested, domain.EventConnectionAuthorized, domain.EventConnectionActivated,
		domain.EventConnectionSuspended, domain.EventConnectionReconnected,
	}
	if len(history) != len(wantEvents) {
		t.Fatalf("expected %d events, got %d: %+v", len(wantEvents), len(history), history)
	}
	for i, want := range wantEvents {
		if history[i].EventType != want {
			t.Fatalf("event[%d]: expected %s, got %s", i, want, history[i].EventType)
		}
	}
}

// TestBNK02_ReconnectFromReconsentRequired_ForcesNewAuthorization proves
// the fix: unlike DEGRADED/SUSPENDED (which recover straight to ACTIVE,
// still proven by TestBNK02_ConnectionLifecycle_CAS_Transitions above),
// reconnecting from RECONSENT_REQUIRED does NOT silently jump back to
// ACTIVE — it re-enters AUTHORIZING and requires a real new
// CompleteConnectionAuthorization + ActivateConnection to get there,
// mirroring the initial connection flow rather than trusting stale
// consent.
func TestBNK02_ReconnectFromReconsentRequired_ForcesNewAuthorization(t *testing.T) {
	admin := openAdminPool(t)
	appPool := appRolePool(t, admin)
	s := store.NewPgStore(appPool, store.WithEventRegion("uk"))

	ctx := middleware.WithTenant(context.Background(), "tenant-bnk02-reconsent")

	conn, _, err := s.InitiateConnection(ctx, domain.InitiateConnectionParams{
		TenantID: "tenant-bnk02-reconsent", LegalEntityID: "le-reconsent", BankAccountID: "acct-reconsent", BankName: "Test Bank",
		CreatedByPrincipalID: "auditor-1", CorrelationID: "corr-reconsent-1",
	})
	if err != nil {
		t.Fatalf("initiate: %v", err)
	}
	if _, err := s.CompleteConnectionAuthorization(ctx, domain.CompleteConnectionAuthorizationParams{
		ConnectionID: conn.ConnectionID, TenantID: "tenant-bnk02-reconsent", TokenLeaseRef: "lease-original",
		GrantedScope: []string{"balances"}, ActorPrincipalID: "ops-1",
	}); err != nil {
		t.Fatalf("complete authorization: %v", err)
	}
	if _, err := s.ActivateConnection(ctx, domain.ActivateConnectionParams{ConnectionID: conn.ConnectionID, TenantID: "tenant-bnk02-reconsent", ActorPrincipalID: "ops-1"}); err != nil {
		t.Fatalf("activate: %v", err)
	}

	reconsent, err := s.TriggerReconsent(ctx, domain.TriggerReconsentParams{ConnectionID: conn.ConnectionID, TenantID: "tenant-bnk02-reconsent", ActorPrincipalID: "provider-webhook"})
	if err != nil || reconsent.Status != domain.ConnStatusReconsentRequired {
		t.Fatalf("trigger reconsent: status=%v err=%v", reconsent, err)
	}

	// The real proof: reconnecting from RECONSENT_REQUIRED lands in
	// AUTHORIZING, not ACTIVE — old consent is never silently trusted again.
	reconnected, err := s.ReconnectProvider(ctx, domain.ReconnectProviderParams{ConnectionID: conn.ConnectionID, TenantID: "tenant-bnk02-reconsent", ActorPrincipalID: "ops-1"})
	if err != nil || reconnected.Status != domain.ConnStatusAuthorizing {
		t.Fatalf("expected reconnect from RECONSENT_REQUIRED to land in AUTHORIZING, got status=%v err=%v", reconnected, err)
	}

	// Activating directly from here (without a real new authorization) must
	// still be rejected — CanActivate only permits AUTHORIZING, and this
	// proves ReconnectProvider didn't quietly skip the real step.
	if _, err := s.ActivateConnection(ctx, domain.ActivateConnectionParams{ConnectionID: conn.ConnectionID, TenantID: "tenant-bnk02-reconsent", ActorPrincipalID: "ops-1"}); err == nil {
		t.Fatal("expected ActivateConnection to require a fresh CompleteConnectionAuthorization first")
	}

	// The real new authorization completes the recovery.
	if _, err := s.CompleteConnectionAuthorization(ctx, domain.CompleteConnectionAuthorizationParams{
		ConnectionID: conn.ConnectionID, TenantID: "tenant-bnk02-reconsent", TokenLeaseRef: "lease-fresh",
		GrantedScope: []string{"balances"}, ActorPrincipalID: "ops-1",
	}); err != nil {
		t.Fatalf("complete fresh authorization: %v", err)
	}
	active, err := s.ActivateConnection(ctx, domain.ActivateConnectionParams{ConnectionID: conn.ConnectionID, TenantID: "tenant-bnk02-reconsent", ActorPrincipalID: "ops-1"})
	if err != nil || active.Status != domain.ConnStatusActive {
		t.Fatalf("expected activation to succeed after a fresh authorization, got status=%v err=%v", active, err)
	}
}

// TestBNK02_RevokedConnection_IsTerminal is the real, negative-controlled
// proof of the spec's own named negative path "revoked bank consent
// still used": REVOKED cannot be reversed by any command, and a raw
// UPDATE attempt is refused at the DB layer, not just the application
// layer.
func TestBNK02_RevokedConnection_IsTerminal(t *testing.T) {
	admin := openAdminPool(t)
	appPool := appRolePool(t, admin)
	s := store.NewPgStore(appPool, store.WithEventRegion("uk"))

	ctx := middleware.WithTenant(context.Background(), "tenant-bnk02-b")
	conn, _, err := s.InitiateConnection(ctx, domain.InitiateConnectionParams{
		TenantID: "tenant-bnk02-b", LegalEntityID: "le-b", BankAccountID: "acct-2", BankName: "Test Bank",
		CreatedByPrincipalID: "auditor-1", CorrelationID: "corr-revoke-1",
	})
	if err != nil {
		t.Fatalf("initiate: %v", err)
	}

	revoked, err := s.RevokeConnection(ctx, domain.RevokeConnectionParams{ConnectionID: conn.ConnectionID, TenantID: "tenant-bnk02-b", Reason: "compromised", ActorPrincipalID: "sec-1"})
	if err != nil || revoked.Status != domain.ConnStatusRevoked {
		t.Fatalf("revoke: status=%v err=%v", revoked, err)
	}

	// Application-layer: no command can move a REVOKED connection anywhere.
	if _, err := s.ReconnectProvider(ctx, domain.ReconnectProviderParams{ConnectionID: conn.ConnectionID, TenantID: "tenant-bnk02-b", ActorPrincipalID: "ops-1"}); err != domain.ErrConnectionRevoked || !errors.Is(err, domain.ErrInvalidConnectionTransition) {
		// TR-18b2b (B18): the store says why — the connection is REVOKED — and it is still an invalid transition.
		t.Fatalf("expected ErrConnectionRevoked reconnecting a REVOKED connection, got %v", err)
	}
	if _, err := s.RevokeConnection(ctx, domain.RevokeConnectionParams{ConnectionID: conn.ConnectionID, TenantID: "tenant-bnk02-b", Reason: "again", ActorPrincipalID: "ops-1"}); err != domain.ErrConnectionRevoked || !errors.Is(err, domain.ErrInvalidConnectionTransition) {
		t.Fatalf("expected ErrConnectionRevoked re-revoking, got %v", err)
	}

	// DB-layer negative control: a raw UPDATE attempting to reactivate a
	// REVOKED row must be refused by migration 003's own trigger. Run over
	// the admin (superuser) pool deliberately — a BEFORE trigger fires
	// regardless of role, unlike RLS, which a superuser bypasses; using
	// appPool here would test RLS visibility, not the trigger.
	if _, err := admin.Exec(ctx, `UPDATE bank_connections SET status = 'ACTIVE' WHERE connection_id = $1`, conn.ConnectionID); err == nil {
		t.Fatal("expected the trigger to refuse reactivating a REVOKED connection via a raw UPDATE")
	}

	// Disable the trigger, confirm the same UPDATE now succeeds (proving
	// the trigger — not something else — was refusing it), then re-enable
	// and confirm refusal returns.
	if _, err := admin.Exec(ctx, `ALTER TABLE bank_connections DISABLE TRIGGER trg_reject_revoked_connection_mutation`); err != nil {
		t.Fatalf("disable trigger: %v", err)
	}
	if _, err := admin.Exec(ctx, `UPDATE bank_connections SET status = 'ACTIVE' WHERE connection_id = $1`, conn.ConnectionID); err != nil {
		t.Fatalf("expected the UPDATE to succeed with the trigger disabled, proving it was the real mechanism: %v", err)
	}
	if _, err := admin.Exec(ctx, `ALTER TABLE bank_connections ENABLE TRIGGER trg_reject_revoked_connection_mutation`); err != nil {
		t.Fatalf("re-enable trigger: %v", err)
	}
	// Restore REVOKED for the assertion below. The row is currently ACTIVE
	// (from the disabled-trigger write above), so this ACTIVE->REVOKED
	// update needs no bypass — the trigger only blocks writes where
	// OLD.status is already REVOKED.
	if _, err := admin.Exec(ctx, `UPDATE bank_connections SET status = 'REVOKED' WHERE connection_id = $1`, conn.ConnectionID); err != nil {
		t.Fatalf("restore revoked state: %v", err)
	}
	if _, err := admin.Exec(ctx, `UPDATE bank_connections SET status = 'ACTIVE' WHERE connection_id = $1`, conn.ConnectionID); err == nil {
		t.Fatal("expected re-enabling the trigger to restore the refusal")
	}
}

// TestBNK02_ConnectionEvents_AreAppendOnly is the negative-controlled
// proof that bank_connection_events cannot be edited or deleted.
func TestBNK02_ConnectionEvents_AreAppendOnly(t *testing.T) {
	admin := openAdminPool(t)
	appPool := appRolePool(t, admin)
	s := store.NewPgStore(appPool, store.WithEventRegion("uk"))

	ctx := middleware.WithTenant(context.Background(), "tenant-bnk02-c")
	conn, _, err := s.InitiateConnection(ctx, domain.InitiateConnectionParams{
		TenantID: "tenant-bnk02-c", LegalEntityID: "le-c", BankAccountID: "acct-3", BankName: "Test Bank",
		CreatedByPrincipalID: "auditor-1", CorrelationID: "corr-events-1",
	})
	if err != nil {
		t.Fatalf("initiate: %v", err)
	}
	history, err := s.ListConnectionEvents(ctx, "tenant-bnk02-c", conn.ConnectionID)
	if err != nil || len(history) != 1 {
		t.Fatalf("expected exactly 1 event after initiate, got %d err=%v", len(history), err)
	}
	eventID := history[0].EventID

	// Run over the admin (superuser) pool deliberately — a BEFORE trigger
	// fires regardless of role, unlike RLS, which a superuser bypasses;
	// using appPool here would test RLS visibility, not the trigger.
	if _, err := admin.Exec(ctx, `UPDATE bank_connection_events SET detail = 'tampered' WHERE event_id = $1`, eventID); err == nil {
		t.Fatal("expected the trigger to refuse mutating a connection event")
	}
	if _, err := admin.Exec(ctx, `DELETE FROM bank_connection_events WHERE event_id = $1`, eventID); err == nil {
		t.Fatal("expected connection events to never be deletable")
	}

	if _, err := admin.Exec(ctx, `ALTER TABLE bank_connection_events DISABLE TRIGGER trg_reject_connection_event_mutation`); err != nil {
		t.Fatalf("disable trigger: %v", err)
	}
	if _, err := admin.Exec(ctx, `UPDATE bank_connection_events SET detail = 'tampered-while-disabled' WHERE event_id = $1`, eventID); err != nil {
		t.Fatalf("expected the UPDATE to succeed with the trigger disabled, proving it was the real mechanism: %v", err)
	}
	if _, err := admin.Exec(ctx, `ALTER TABLE bank_connection_events ENABLE TRIGGER trg_reject_connection_event_mutation`); err != nil {
		t.Fatalf("re-enable trigger: %v", err)
	}
	if _, err := admin.Exec(ctx, `UPDATE bank_connection_events SET detail = 'tampered-again' WHERE event_id = $1`, eventID); err == nil {
		t.Fatal("expected re-enabling the trigger to restore the refusal")
	}
}

// TestBNK02_InitiateConnection_IdempotentOnCorrelationID proves a retried
// InitiateConnection call with the same correlation_id returns the
// original row (created=false) rather than a second connection.
func TestBNK02_InitiateConnection_IdempotentOnCorrelationID(t *testing.T) {
	admin := openAdminPool(t)
	appPool := appRolePool(t, admin)
	s := store.NewPgStore(appPool, store.WithEventRegion("uk"))

	ctx := middleware.WithTenant(context.Background(), "tenant-bnk02-d")
	params := domain.InitiateConnectionParams{
		TenantID: "tenant-bnk02-d", LegalEntityID: "le-d", BankAccountID: "acct-4", BankName: "Test Bank",
		CreatedByPrincipalID: "auditor-1", CorrelationID: "corr-idempotent-1",
	}

	first, created, err := s.InitiateConnection(ctx, params)
	if err != nil || !created {
		t.Fatalf("first initiate: created=%v err=%v", created, err)
	}

	retryParams := params
	retryParams.BankName = "A Different Bank Name"
	second, created, err := s.InitiateConnection(ctx, retryParams)
	if err != nil {
		t.Fatalf("retried initiate: %v", err)
	}
	if created {
		t.Fatal("expected created=false on the retried call — this is a duplicate-connection bug if true")
	}
	if second.ConnectionID != first.ConnectionID {
		t.Fatalf("expected the retried call to return the ORIGINAL connection id %s, got %s", first.ConnectionID, second.ConnectionID)
	}
	if second.BankName != first.BankName {
		t.Fatalf("expected the original bank_name to be preserved, got %q", second.BankName)
	}
}

// TestBNK02_IsRegionAllowed_NoPolicyConfigured_IsUnrestricted proves
// enforcement is opt-in per legal entity: a legal entity with zero
// bank_region_policies rows has no restriction, so any region — including
// one that was never explicitly allowed — passes.
func TestBNK02_IsRegionAllowed_NoPolicyConfigured_IsUnrestricted(t *testing.T) {
	admin := openAdminPool(t)
	appPool := appRolePool(t, admin)
	s := store.NewPgStore(appPool, store.WithEventRegion("uk"))

	ctx := middleware.WithTenant(context.Background(), "tenant-bnk02-region-a")

	allowed, err := s.IsRegionAllowed(ctx, "tenant-bnk02-region-a", "le-unconfigured", "ANY-REGION")
	if err != nil {
		t.Fatalf("IsRegionAllowed: %v", err)
	}
	if !allowed {
		t.Fatal("expected an unconfigured legal entity to be unrestricted")
	}
}

// TestBNK02_IsRegionAllowed_PolicyConfigured_EnforcesAllowlist is the
// negative control: once a legal entity has at least one allowed region
// configured, only that region (and any others explicitly added) passes
// — everything else, including an empty region, is refused.
func TestBNK02_IsRegionAllowed_PolicyConfigured_EnforcesAllowlist(t *testing.T) {
	admin := openAdminPool(t)
	appPool := appRolePool(t, admin)
	s := store.NewPgStore(appPool, store.WithEventRegion("uk"))

	ctx := middleware.WithTenant(context.Background(), "tenant-bnk02-region-b")

	if _, err := s.CreateRegionPolicy(ctx, domain.CreateRegionPolicyParams{
		TenantID: "tenant-bnk02-region-b", LegalEntityID: "le-restricted", Region: "EU", ActorPrincipalID: "ops-admin",
	}); err != nil {
		t.Fatalf("create region policy: %v", err)
	}

	allowed, err := s.IsRegionAllowed(ctx, "tenant-bnk02-region-b", "le-restricted", "EU")
	if err != nil || !allowed {
		t.Fatalf("expected EU to be allowed, got allowed=%v err=%v", allowed, err)
	}

	disallowed, err := s.IsRegionAllowed(ctx, "tenant-bnk02-region-b", "le-restricted", "US")
	if err != nil {
		t.Fatalf("IsRegionAllowed: %v", err)
	}
	if disallowed {
		t.Fatal("expected US to be refused once EU is the only configured allowed region")
	}

	// A different legal entity in the same tenant, with no policy of its
	// own, must remain unrestricted — the allowlist is per legal entity.
	otherEntityAllowed, err := s.IsRegionAllowed(ctx, "tenant-bnk02-region-b", "le-other-unconfigured", "US")
	if err != nil || !otherEntityAllowed {
		t.Fatalf("expected an unrelated unconfigured legal entity to remain unrestricted, got allowed=%v err=%v", otherEntityAllowed, err)
	}
}

// TestBNK02_CreateRegionPolicy_RejectsDuplicate proves
// idx_bank_region_policies_tenant_entity_region: adding the same region
// twice for the same legal entity is rejected, not silently accepted as
// a no-op.
func TestBNK02_CreateRegionPolicy_RejectsDuplicate(t *testing.T) {
	admin := openAdminPool(t)
	appPool := appRolePool(t, admin)
	s := store.NewPgStore(appPool, store.WithEventRegion("uk"))

	ctx := middleware.WithTenant(context.Background(), "tenant-bnk02-region-c")

	if _, err := s.CreateRegionPolicy(ctx, domain.CreateRegionPolicyParams{
		TenantID: "tenant-bnk02-region-c", LegalEntityID: "le-dup", Region: "APAC", ActorPrincipalID: "ops-admin",
	}); err != nil {
		t.Fatalf("first create: %v", err)
	}
	if _, err := s.CreateRegionPolicy(ctx, domain.CreateRegionPolicyParams{
		TenantID: "tenant-bnk02-region-c", LegalEntityID: "le-dup", Region: "APAC", ActorPrincipalID: "ops-admin",
	}); err != domain.ErrRegionPolicyAlreadyExists {
		t.Fatalf("expected ErrRegionPolicyAlreadyExists, got %v", err)
	}
}

// TestBNK02_ConnectionQueries_ReturnFullProjection proves both the direct
// read and the list read return the BNK-02 lifecycle columns, not just the
// original nine. The lifecycle handlers and treasury-svc's BNK-01
// ListConnectionOptions both depend on these fields; a partial row made
// region enforcement and the vault calls no-ops, and made the BNK-01
// account filter return nothing.
func TestBNK02_ConnectionQueries_ReturnFullProjection(t *testing.T) {
	admin := openAdminPool(t)
	appPool := appRolePool(t, admin)
	s := store.NewPgStore(appPool, store.WithEventRegion("uk"))

	ctx := middleware.WithTenant(context.Background(), "tenant-bnk02-full")
	conn := &domain.BankConnection{
		LegalEntityID: "le-full", BankName: "Full Projection Bank", Status: domain.StatusConnected,
	}
	if err := s.CreateConnection(ctx, conn, "ops-1", "corr-full"); err != nil {
		t.Fatalf("create connection: %v", err)
	}

	expires := time.Now().UTC().Add(time.Hour)
	if _, err := admin.Exec(ctx, `
		UPDATE bank_connections
		SET bank_account_id=$2, provider_ref=$3, consent_scope=$4, token_lease_ref=$5,
		    token_expires_at=$6, health_status=$7, region=$8
		WHERE connection_id=$1`,
		conn.ConnectionID, "acct-full", "provider-full", []string{"balances", "transactions"},
		"lease-full", expires, "HEALTHY", "EU"); err != nil {
		t.Fatalf("seed BNK-02 columns: %v", err)
	}

	got, err := s.GetConnectionByID(ctx, conn.ConnectionID)
	if err != nil {
		t.Fatalf("get connection: %v", err)
	}
	if got.BankAccountID != "acct-full" || got.ProviderRef != "provider-full" || got.TokenLeaseRef != "lease-full" ||
		got.HealthStatus != "HEALTHY" || got.Region != "EU" || len(got.ConsentScope) != 2 {
		t.Fatalf("GetConnectionByID returned a partial BNK-02 row: %+v", got)
	}
	if got.TokenExpiresAt == nil || !got.TokenExpiresAt.After(time.Now()) {
		t.Fatalf("expected token expiry to round-trip, got %+v", got.TokenExpiresAt)
	}

	list, err := s.ListConnections(ctx, "le-full")
	if err != nil {
		t.Fatalf("list connections: %v", err)
	}
	if len(list) != 1 {
		t.Fatalf("expected 1 connection, got %d", len(list))
	}
	if list[0].BankAccountID != "acct-full" || list[0].Region != "EU" || list[0].TokenLeaseRef != "lease-full" {
		t.Fatalf("ListConnections returned a partial BNK-02 row: %+v", list[0])
	}
}
