// Package registry implements the core business logic for tenant-entity-registry-svc.
//
// Doctrine invariants enforced here:
//   - No service self-authorizes. Every mutation calls AuthorizationClient first.
//   - Every state-changing operation is idempotent.
//   - No soft-delete. Status transitions, effective end-dating only.
//   - jurisdiction_id references validated synchronously (fail-closed) against
//     the Jurisdiction Rules Service via JurisdictionValidator.
//   - entity.status.changed event published on every EntityStatus transition.
//   - ResidencyRegion writes are IaC-only; service exposes read endpoint only.
package registry

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	idenv "zoiko.io/identity-envelope"
	"zoiko.io/tenant-entity-registry-svc/internal/authz"
	"zoiko.io/tenant-entity-registry-svc/internal/classification"
	"zoiko.io/tenant-entity-registry-svc/internal/currency"
	"zoiko.io/tenant-entity-registry-svc/internal/domain"
	"zoiko.io/tenant-entity-registry-svc/internal/entitlement"
	"zoiko.io/tenant-entity-registry-svc/internal/events"
	"zoiko.io/tenant-entity-registry-svc/internal/fiscalcal"
	"zoiko.io/tenant-entity-registry-svc/internal/jurisdiction"
	"zoiko.io/tenant-entity-registry-svc/internal/outbox"
)

// Sentinel errors returned by the service layer.
// Handlers map these to appropriate HTTP status codes.
var (
	ErrNotFound          = errors.New("not found")
	ErrInvalidTransition = errors.New("invalid status transition")
	ErrUnauthorized      = errors.New("unauthorized")
	// ErrUnauthenticated is returned when a mutation arrives with no verified
	// principal. Distinct from ErrUnauthorized: the caller has not been
	// identified at all, so there is nothing to evaluate a grant against.
	// Handlers map this to 401, not 403.
	ErrUnauthenticated    = errors.New("unauthenticated: no verified principal")
	ErrServiceUnavailable = errors.New("upstream service unavailable")
	ErrInvalidInput       = errors.New("invalid input")
	// ErrConflict is returned when a unique constraint is violated (e.g. duplicate
	// tenant_code). Handlers should map this to HTTP 409 Conflict.
	ErrConflict = errors.New("conflict")
	// ErrRegionUnresolved is returned by ResolveTenantRegion when the
	// tenant exists but its active residency policy has no
	// ResidencyRegionID assigned yet — a real, expected state for
	// policies created before that column existed (migration 000003),
	// not a bug. Handlers should map this to HTTP 409 Conflict, distinct
	// from ErrNotFound.
	ErrRegionUnresolved = errors.New("tenant's residency policy has no region assigned")
)

// Service orchestrates all registry operations.
// It owns no HTTP concerns — those belong to internal/handler.
type Service struct {
	store  Store
	authz  AuthorizationClient
	jurisd JurisdictionValidator

	// platformScopeID is the authorization scope used for operations that have
	// no tenant yet — in practice only ProvisionTenant. authorization-svc
	// rejects an empty legal_entity_id, so tenant creation is evaluated
	// against one synthetic platform-scope entity. Role assignments granting
	// TENANT_PROVISION must be made against this same ID.
	platformScopeID string

	// Maker-checker settings — see ConfigureMakerChecker.
	legacyBodyApprover bool
	approvalTTL        time.Duration

	// Dev-only compatibility switches for 000008 — see ConfigureCompatibility.
	legacyEntityCreateActive bool
	onboardingKeyOptional    bool

	// §4.2 provisioning context — see ConfigureProvisioning.
	entitlement              entitlement.Checker
	restrictedJurisdictions  map[string]bool
	legacyProvisioningInputs bool

	// expectedVersionOptional — dev-only, see ConfigureConcurrency.
	expectedVersionOptional bool

	// importAsync runs the work of a master import in the background; see SetImportExecutor.
	importAsync func(func())
	// currencies validates currency codes against currency-registry-svc, read-only (REF-03). Nil fails closed.
	currencies currency.Validator
	// fiscal checks a legal entity's fiscal_calendar_id against fiscal-calendar-svc (ORG-03 s4.3, REF-04). Nil leaves the format check only.
	fiscal fiscalcal.Validator

	log *zap.Logger
}

// NewService constructs a Service with all required dependencies.
func NewService(
	store Store,
	authz AuthorizationClient,
	jurisd JurisdictionValidator,
	platformScopeID string,
	log *zap.Logger,
) *Service {
	return &Service{
		store:           store,
		authz:           authz,
		jurisd:          jurisd,
		platformScopeID: platformScopeID,
		approvalTTL:     DefaultApprovalTTL,
		log:             log,
	}
}

// ---------------------------------------------------------------------------
// Tenant operations
// ---------------------------------------------------------------------------

// ProvisionTenant creates a new tenant in ONBOARDING lifecycle state.
// Idempotent: if the tenant already exists the store returns a duplicate error
// which the caller surfaces as a conflict.
//
// A default DataResidencyPolicy is always generated here, rather than taken
// from the caller — data_residency_policies.tenant_id has a FK to tenants,
// so no policy can exist before this tenant does, meaning a client can never
// legitimately supply a pre-existing policy ID at provisioning time. The
// policy starts with no ResidencyRegionID and ConflictResolutionFailClosed;
// an operator assigns a concrete region afterward via the residency-policies
// API.
func (s *Service) ProvisionTenant(
	ctx context.Context,
	req domain.ProvisionTenantRequest,
	correlationID string,
) (*domain.Tenant, error) {
	// Platform scope explicitly, not the caller's tenant: §4.2 makes this a
	// platform provisioning permission. The envelope always carries an
	// X-Tenant-Id, so authorize() would have evaluated it in the operator's
	// own tenant, and a tenant admin granted TENANT_PROVISION there could
	// create tenants.
	if err := s.authorizeIn(ctx, s.platformScopeID, "tenant", "provision"); err != nil {
		return nil, err
	}

	// ORG-02 §4.2 idempotency: "Create by approved onboarding correlation /
	// external customer key". Without it a retried onboarding created a second
	// tenant.
	req.ExternalCustomerKey = strings.TrimSpace(req.ExternalCustomerKey)
	if req.ExternalCustomerKey == "" && !s.onboardingKeyOptional {
		return nil, ErrOnboardingKeyRequired
	}
	homeRegion, err := s.resolveProvisioningContext(ctx, &req)
	if err != nil {
		return nil, err
	}
	fingerprint := domain.ProvisioningFingerprint(req)

	tenantID := newID()
	policyID := newID()
	now := time.Now().UTC()
	actor := domain.PrincipalFromContext(ctx)

	t := &domain.Tenant{
		TenantID:                     tenantID,
		TenantCode:                   req.TenantCode,
		LegalName:                    req.LegalName,
		TradingName:                  nullableString(req.TradingName),
		Status:                       domain.TenantStatusActive,
		DefaultCurrencyCode:          req.DefaultCurrencyCode,
		PrimaryTimezone:              req.PrimaryTimezone,
		PrimaryLocale:                req.PrimaryLocale,
		DefaultDataResidencyPolicyID: policyID,
		LifecycleState:               domain.TenantLifecycleOnboarding,
		RecordVersion:                1,
		CreatedAt:                    now,
		CreatedByPrincipalID:         actor,
		ExternalCustomerKey:          nullableString(req.ExternalCustomerKey),
		OnboardingRequestRef:         nullableString(strings.TrimSpace(req.OnboardingRequestRef)),
		ProvisioningFingerprint:      fingerprint,
		PrimaryJurisdictionID:        nullableString(req.PrimaryJurisdictionID),
		SubscriptionID:               nullableString(req.SubscriptionID),
	}

	defaultPolicy := &domain.DataResidencyPolicy{
		DataResidencyPolicyID:  policyID,
		TenantID:               tenantID,
		PolicyName:             req.LegalName + " - Default Residency Policy",
		PolicyCode:             req.TenantCode + "-DEFAULT",
		ResidencyMode:          domain.ResidencyModePreferredRegion,
		ConflictResolutionMode: domain.ConflictResolutionFailClosed,
		// The residency preference, resolved against the available regions:
		// the home region from birth (it used to start unassigned).
		ResidencyRegionID:    homeRegion,
		ActiveFlag:           true,
		CreatedAt:            now,
		CreatedByPrincipalID: actor,
	}

	// Scoped to the tenant being created. The store scopes RLS to the
	// request's tenant when there is one, and here that is the caller's
	// (operator/platform) tenant, not the new row's: the tenants WITH CHECK
	// then refused every creation made with a full envelope. The follow-on
	// step and the replay already re-scope; this call did not.
	tctx := domain.WithTenant(ctx, tenantID)
	if err := s.store.CreateTenantWithDefaultResidencyPolicy(tctx, t, defaultPolicy); err != nil {
		if errors.Is(err, ErrOnboardingKeyExists) {
			return s.replayProvisioning(ctx, req, fingerprint)
		}
		s.log.Error("create tenant failed", zap.Error(err), zap.String("correlation_id", correlationID))
		return nil, fmt.Errorf("store.CreateTenantWithDefaultResidencyPolicy: %w", err)
	}

	// The follow-on step — creation approval (§4.2 maker-checker) and the
	// tenant.created event, in one transaction. A failure here is §4.2's
	// "provisioning partial failure": the tenant becomes FAILED_PROVISIONING.
	s.completeProvisioning(ctx, t, correlationID)

	s.log.Info("tenant provisioned",
		zap.String("tenant_id", t.TenantID),
		zap.String("lifecycle_state", string(t.LifecycleState)),
		zap.String("correlation_id", correlationID),
	)
	return t, nil
}

// assertTenantScope refuses a request whose path tenant is not the caller's
// own verified tenant.
//
// Row-level security was supposed to make this unnecessary, and it does not.
// Verified live on 2026-08-05: GET /v1/tenants/{A}/entities with
// X-Tenant-Id: B returned tenant A's entities in full. Two independent
// reasons, both confirmed against the running database:
//
//   - The service connects as the Postgres superuser (pg_user.usesuper = t),
//     and superusers bypass RLS unconditionally, whatever the policy says.
//   - The tables are owned by that same user and were created with ENABLE ROW
//     LEVEL SECURITY, not FORCE (pg_class.relforcerowsecurity = f), so the
//     owner bypasses them too.
//
// The policies themselves are present and correctly written — they simply
// never execute. internal/store/tenant_isolation_test.go documents the same
// trap and covers the store methods that take a tenant filter; what it cannot
// cover is this layer, where the tenant comes from the URL rather than from
// the caller's identity. A query filtered by a caller-supplied path parameter
// is not an isolation boundary, however correct its WHERE clause.
//
// ErrNotFound rather than ErrUnauthorized is deliberate: a cross-tenant probe
// must not be able to tell "exists but forbidden" from "does not exist", or
// the 403 itself confirms the tenant.
func (s *Service) assertTenantScope(ctx context.Context, tenantID string) error {
	callerTenant := domain.TenantFromContext(ctx)
	if callerTenant == "" || tenantID == "" {
		// No verified tenant on the request. ProvisionTenant is the only
		// legitimate case and it does not route through here; anything else
		// reaching this point cannot be scoped, so it is refused.
		return ErrNotFound
	}
	if callerTenant != tenantID {
		s.log.Warn("cross-tenant read refused",
			zap.String("caller_tenant", callerTenant),
			zap.String("requested_tenant", tenantID),
		)
		return ErrNotFound
	}
	return nil
}

// GetTenant retrieves a tenant by ID. Returns ErrNotFound if absent, or if the
// caller's verified tenant is not this one.
func (s *Service) GetTenant(ctx context.Context, tenantID string) (*domain.Tenant, error) {
	if err := s.assertTenantScope(ctx, tenantID); err != nil {
		return nil, err
	}
	t, err := s.store.GetTenantByID(ctx, tenantID)
	if err != nil {
		return nil, fmt.Errorf("store.GetTenantByID: %w", err)
	}
	if t == nil {
		return nil, ErrNotFound
	}
	return t, nil
}

// TransitionTenantLifecycle moves a tenant through its lifecycle state machine.
// Invalid transitions are rejected fail-closed.
func (s *Service) TransitionTenantLifecycle(
	ctx context.Context,
	tenantID string,
	req domain.TransitionTenantLifecycleRequest,
) error {
	if err := s.authorize(ctx, "tenant", "lifecycle.transition"); err != nil {
		return err
	}

	t, err := s.GetTenant(ctx, tenantID)
	if err != nil {
		return err
	}

	if !isValidTenantTransition(t.LifecycleState, req.TargetState) {
		return fmt.Errorf("%w: %s → %s", ErrInvalidTransition, t.LifecycleState, req.TargetState)
	}

	// This generic route must not be a way around ORG-02's maker-checker.
	// Before 000007 it moved a tenant to OFFBOARDING or TERMINATED with no
	// approver at all, while the named commands demanded one.
	if !s.legacyBodyApprover {
		switch req.TargetState {
		case domain.TenantLifecycleOffboarding, domain.TenantLifecycleTerminated:
			return fmt.Errorf("%w: termination requires independent approval — use "+
				"POST /v1/tenants/{id}/commands/InitiateTermination or CompleteTermination",
				ErrApprovalRequired)
		case domain.TenantLifecycleActive:
			if t.LifecycleState == domain.TenantLifecycleOnboarding {
				if err := s.requireCreationApproval(ctx, t); err != nil {
					return err
				}
			}
		}
	}

	return s.store.TransitionTenantLifecycle(ctx, tenantID, req.TargetState, domain.PrincipalFromContext(ctx), req.CorrelationID)
}

// ---------------------------------------------------------------------------
// LegalEntity operations
// ---------------------------------------------------------------------------

// CreateEntity creates a new LegalEntity under an existing tenant.
// primary_jurisdiction_id is validated synchronously against the Jurisdiction
// Rules Service before persistence (Q2 resolution — fail-closed).
func (s *Service) CreateEntity(
	ctx context.Context,
	req domain.CreateEntityRequest,
) (*domain.LegalEntity, error) {
	if err := s.authorize(ctx, "entity", "create"); err != nil {
		return nil, err
	}

	// The body's tenant_id must be the caller's own verified tenant.
	//
	// Previously unchecked: row-level security refused the insert when they
	// disagreed (the INSERT names the body tenant while the policy checks the
	// verified one), so nothing could be written cross-tenant -- but the
	// refusal arrived as a policy violation mapped to a 500, and every check
	// before it had been evaluated against the wrong tenant. Refusing here
	// makes the answer a 404 and makes the checks that follow meaningful.
	if err := s.assertTenantScope(ctx, req.TenantID); err != nil {
		return nil, err
	}

	// ORG §8 NP4: a tenant that is suspended, offboarding or terminated may not
	// perform protected writes. Creating a legal entity is as protected as a
	// write gets in this service.
	if err := s.assertTenantMayTransact(ctx, req.TenantID); err != nil {
		return nil, err
	}
	if err := validateFiscalCalendarRef(req.FiscalCalendarID); err != nil {
		return nil, err
	}
	if err := s.checkFiscalCalendar(ctx, req.TenantID, req.FiscalCalendarID); err != nil {
		return nil, err
	}
	profileInputs, err := s.entityProfileInputs(req)
	if err != nil {
		return nil, err
	}

	// Synchronous jurisdiction validation — fail-closed per Q2 resolution.
	if err := s.jurisd.ValidateExists(ctx, req.PrimaryJurisdictionID); err != nil {
		return nil, s.mapJurisdictionErr(err, req.PrimaryJurisdictionID)
	}

	// ORG §8 NP5: refuse and QUARANTINE if an active entity in this
	// jurisdiction already claims this registry identity. Deliberately before
	// the insert: writing the entity and flagging it afterwards would leave two
	// active entities holding one registry identity in the authoritative table,
	// which is the state this negative path exists to prevent.
	lei, leiSource, leiStatus := nullableString(strings.TrimSpace(req.LEI)), nullableString(req.LEISource), nullableString(req.LEIStatus)
	if err := validateLEI(lei, leiSource, leiStatus); err != nil {
		return nil, err
	}

	if err := s.CheckRegistryIdentity(ctx, req.TenantID, req.RegistrationNumber, req.PrimaryJurisdictionID,
		map[string]any{
			"entity_code":         req.EntityCode,
			"legal_name":          req.LegalName,
			"entity_type":         string(req.EntityType),
			"registration_number": req.RegistrationNumber,
			"attempted_by":        "CreateEntity",
		}, req.CorrelationID); err != nil {
		return nil, err
	}

	// ORG-03 §4.3: Draft → Verified → Active. A new entity is a claim until
	// someone other than its creator has verified it.
	status := domain.EntityStatusDraft
	if s.legacyEntityCreateActive {
		status = domain.EntityStatusActive
	}

	now := time.Now().UTC()
	e := &domain.LegalEntity{
		LegalEntityID:         newID(),
		TenantID:              req.TenantID,
		EntityCode:            req.EntityCode,
		LegalName:             req.LegalName,
		TradingName:           nullableString(req.TradingName),
		RegistrationNumber:    nullableString(req.RegistrationNumber),
		IncorporationDate:     req.IncorporationDate,
		EntityType:            req.EntityType,
		DefaultCurrencyCode:   req.DefaultCurrencyCode,
		FiscalCalendarID:      req.FiscalCalendarID,
		PrimaryJurisdictionID: req.PrimaryJurisdictionID,
		EntityStatus:          status,
		DataResidencyPolicyID: req.DataResidencyPolicyID,
		RecordVersion:         1,
		CreatedAt:             now,
		CreatedByPrincipalID:  domain.PrincipalFromContext(ctx),
	}

	// ORG-03 profile version 1, written in the entity's own transaction.
	// It used to be a second write whose failure was only logged, leaving an
	// entity whose as-of reads all answered "no profile".
	e.InitialProfile = &domain.LegalEntityProfileVersion{
		ProfileVersionID:            newID(),
		TenantID:                    e.TenantID,
		LegalEntityID:               e.LegalEntityID,
		VersionNumber:               1,
		LegalName:                   e.LegalName,
		TradingName:                 e.TradingName,
		RegistrationNumber:          e.RegistrationNumber,
		IncorporationJurisdictionID: &e.PrimaryJurisdictionID,
		DefaultCurrencyCode:         &e.DefaultCurrencyCode,
		EffectiveFrom:               now,
		ChangeReason:                domain.ProfileChangeInitial,
		CreatedByPrincipalID:        e.CreatedByPrincipalID,
		LEI:                         lei,
		LEISource:                   leiSource,
		LEIStatus:                   leiStatus,
		LEIVerifiedAt:               req.LEIVerifiedAt,
		LegalFormCode:               profileInputs.legalFormCode,
		LegalFormSource:             profileInputs.legalFormSource,
		LegalFormLocalText:          profileInputs.legalFormLocalText,
		RegistryAuthority:           profileInputs.registryAuthority,
		RegisteredOffice:            profileInputs.registeredOffice,
		SourceEvidenceRef:           profileInputs.sourceEvidenceRef,
	}

	ctx = WithEvent(ctx, func(res any) (*outbox.Record, error) {
		if created, ok := res.(*domain.LegalEntity); ok {
			return events.EntityCreatedRecord(created, req.CorrelationID)
		}
		return nil, nil
	})
	if err := s.store.CreateEntity(ctx, e); err != nil {
		s.log.Error("create entity failed", zap.Error(err), zap.String("correlation_id", req.CorrelationID))
		return nil, fmt.Errorf("store.CreateEntity: %w", err)
	}

	s.log.Info("entity created",
		zap.String("legal_entity_id", e.LegalEntityID),
		zap.String("tenant_id", e.TenantID),
		zap.String("correlation_id", req.CorrelationID),
	)
	return e, nil
}

// CreateWorkspace creates a workspace beneath a tenant. BillingClassification
// is mandatory and validated against ValidBillingClassifications — a
// non-billable class (INTERNAL/DEMO/SANDBOX/QA_AUTOMATION/PILOT_NON_BILLABLE)
// is a legitimate workspace, an unrecognized string is not (doc7 §T/§A5:
// "Environment name or workspace age is never enough").
func (s *Service) CreateWorkspace(
	ctx context.Context,
	req domain.CreateWorkspaceRequest,
) (*domain.Workspace, error) {
	// A workspace inside an entity is created at that entity; one with no
	// entity is tenant-level.
	var authzErr error
	if strings.TrimSpace(req.LegalEntityID) != "" {
		authzErr = s.authorizeEntity(ctx, req.LegalEntityID, "workspace", "create")
	} else {
		authzErr = s.authorize(ctx, "workspace", "create")
	}
	if authzErr != nil {
		return nil, authzErr
	}
	// ORG §8 NP4: protected writes are refused while the tenant's lifecycle
	// state forbids transacting. The tenant comes from the verified context,
	// not from the request body.
	if err := s.assertTenantMayTransact(ctx, ""); err != nil {
		return nil, err
	}

	if err := s.assertEntityOperational(ctx, req.LegalEntityID); err != nil {
		return nil, err
	}

	classification := domain.BillingClassification(req.BillingClassification)
	if !domain.ValidBillingClassifications[classification] {
		return nil, fmt.Errorf("%w: unrecognized billing_classification %q", ErrInvalidInput, req.BillingClassification)
	}

	billingSource := domain.BillingSource(req.BillingSource)
	if billingSource == "" {
		billingSource = domain.BillingSourceNone
	}

	w := &domain.Workspace{
		WorkspaceID:           newID(),
		TenantID:              req.TenantID,
		LegalEntityID:         nullableString(req.LegalEntityID),
		Name:                  req.Name,
		BusinessUnit:          nullableString(req.BusinessUnit),
		BillingClassification: classification,
		BillingSource:         billingSource,
		CommercialAccountID:   nullableString(req.CommercialAccountID),
		Status:                domain.WorkspaceStatusActive,
		CreatedAt:             time.Now().UTC(),
		CreatedByPrincipalID:  domain.PrincipalFromContext(ctx),
	}

	ctx = WithEvent(ctx, func(res any) (*outbox.Record, error) {
		if created, ok := res.(*domain.Workspace); ok {
			return events.WorkspaceCreatedRecord(created, req.CorrelationID)
		}
		return nil, nil
	})
	if err := s.store.CreateWorkspace(ctx, w); err != nil {
		s.log.Error("create workspace failed", zap.Error(err), zap.String("correlation_id", req.CorrelationID))
		return nil, fmt.Errorf("store.CreateWorkspace: %w", err)
	}

	s.log.Info("workspace created",
		zap.String("workspace_id", w.WorkspaceID),
		zap.String("tenant_id", w.TenantID),
		zap.String("billing_classification", string(w.BillingClassification)),
		zap.String("correlation_id", req.CorrelationID),
	)
	return w, nil
}

// UpdateWorkspace patches a workspace's descriptive and commercial fields.
//
// billing_classification and billing_source are validated here rather than
// trusted, for the same reason CreateWorkspace validates classification: the
// column is text, so an unrecognised class would otherwise persist and later be
// read back as though it meant something.
func (s *Service) UpdateWorkspace(
	ctx context.Context,
	workspaceID string,
	req domain.UpdateWorkspaceRequest,
) (*domain.Workspace, error) {
	if err := s.authorizeWorkspace(ctx, workspaceID, "update"); err != nil {
		return nil, err
	}
	// ORG §8 NP4: protected writes are refused while the tenant's lifecycle
	// state forbids transacting. The tenant comes from the verified context,
	// not from the request body.
	if err := s.assertTenantMayTransact(ctx, ""); err != nil {
		return nil, err
	}

	if req.BillingClassification != nil {
		if !domain.ValidBillingClassifications[domain.BillingClassification(*req.BillingClassification)] {
			return nil, fmt.Errorf("%w: unrecognized billing_classification %q", ErrInvalidInput, *req.BillingClassification)
		}
	}
	if req.BillingSource != nil {
		if !domain.ValidBillingSources[domain.BillingSource(*req.BillingSource)] {
			return nil, fmt.Errorf("%w: unrecognized billing_source %q", ErrInvalidInput, *req.BillingSource)
		}
	}
	// commercial_account_id is a UUID column. Checked here so a malformed value
	// is a 400 naming the field, rather than reaching the driver and surfacing
	// as an unmapped 500.
	if req.CommercialAccountID != nil && *req.CommercialAccountID != "" {
		if _, err := uuid.Parse(*req.CommercialAccountID); err != nil {
			return nil, fmt.Errorf("%w: commercial_account_id must be a UUID", ErrInvalidInput)
		}
	}

	req.ActorPrincipalID = domain.PrincipalFromContext(ctx)

	ctx = WithEvent(ctx, func(res any) (*outbox.Record, error) {
		if updated, ok := res.(*domain.Workspace); ok {
			return events.WorkspaceUpdatedRecord(updated, req.CorrelationID)
		}
		return nil, nil
	})
	w, err := s.store.UpdateWorkspace(ctx, workspaceID, req)
	if err != nil {
		return nil, fmt.Errorf("store.UpdateWorkspace: %w", err)
	}
	if w == nil {
		return nil, ErrNotFound
	}

	s.log.Info("workspace updated",
		zap.String("workspace_id", w.WorkspaceID),
		zap.String("tenant_id", w.TenantID),
		zap.String("billing_classification", string(w.BillingClassification)),
		zap.String("correlation_id", req.CorrelationID),
	)
	return w, nil
}

// TransitionWorkspaceStatus archives or restores a workspace.
//
// Prior states are derived by inverting ValidWorkspaceStatusTransitions. The
// target is deliberately NOT added to the allowed priors: ACTIVE -> ACTIVE is
// not a declared transition, so re-archiving an archived workspace is refused
// as an invalid transition rather than silently re-stamping
// updated_by_principal_id with a no-op.
func (s *Service) TransitionWorkspaceStatus(
	ctx context.Context,
	workspaceID string,
	req domain.TransitionWorkspaceStatusRequest,
) error {
	if err := s.authorizeWorkspace(ctx, workspaceID, "status.transition"); err != nil {
		return err
	}
	// ORG §8 NP4: protected writes are refused while the tenant's lifecycle
	// state forbids transacting. The tenant comes from the verified context,
	// not from the request body.
	if err := s.assertTenantMayTransact(ctx, ""); err != nil {
		return err
	}

	if _, ok := domain.ValidWorkspaceStatusTransitions[req.NewStatus]; !ok {
		return fmt.Errorf("%w: unrecognized workspace status %q", ErrInvalidInput, req.NewStatus)
	}

	var allowedPriors []domain.WorkspaceStatus
	for fromState, targets := range domain.ValidWorkspaceStatusTransitions {
		for _, t := range targets {
			if t == req.NewStatus {
				allowedPriors = append(allowedPriors, fromState)
				break
			}
		}
	}

	actor := domain.PrincipalFromContext(ctx)
	ctx = WithEvent(ctx, func(res any) (*outbox.Record, error) {
		if c, ok := res.(events.StatusChange); ok {
			return events.WorkspaceStatusChangedRecord(c, req.CorrelationID)
		}
		return nil, nil
	})
	affected, previous, err := s.store.TransitionWorkspaceStatus(
		ctx, workspaceID, req.NewStatus, allowedPriors, actor, req.CorrelationID,
	)
	if err != nil {
		return fmt.Errorf("store.TransitionWorkspaceStatus: %w", err)
	}
	if affected == 0 {
		return fmt.Errorf("%w: workspace %s cannot transition to %s from its current state",
			ErrInvalidTransition, workspaceID, req.NewStatus)
	}

	s.log.Info("workspace status transitioned",
		zap.String("workspace_id", workspaceID),
		zap.String("previous_status", string(previous)),
		zap.String("new_status", string(req.NewStatus)),
		zap.String("correlation_id", req.CorrelationID),
	)
	return nil
}

// GetWorkspace retrieves a workspace by ID. Returns ErrNotFound if absent.
func (s *Service) GetWorkspace(ctx context.Context, workspaceID string) (*domain.Workspace, error) {
	w, err := s.store.GetWorkspaceByID(ctx, workspaceID)
	if err != nil {
		return nil, fmt.Errorf("store.GetWorkspaceByID: %w", err)
	}
	if w == nil {
		return nil, ErrNotFound
	}
	return w, nil
}

// ListWorkspaces returns all workspaces for a tenant.
func (s *Service) ListWorkspaces(ctx context.Context, tenantID string, limit int, cursor string) ([]*domain.Workspace, string, error) {
	if err := s.assertTenantScope(ctx, tenantID); err != nil {
		return nil, "", err
	}
	if limit < 1 || limit > 200 {
		limit = 50
	}
	workspaces, next, err := s.store.ListWorkspacesByTenant(ctx, tenantID, limit, cursor)
	if err != nil {
		return nil, "", err
	}
	if workspaces == nil {
		workspaces = []*domain.Workspace{}
	}
	return workspaces, next, nil
}

// GetEntity retrieves a legal entity by ID. Returns ErrNotFound if absent.
func (s *Service) GetEntity(ctx context.Context, legalEntityID string) (*domain.LegalEntity, error) {
	e, err := s.store.GetEntityByID(ctx, legalEntityID)
	if err != nil {
		return nil, fmt.Errorf("store.GetEntityByID: %w", err)
	}
	if e == nil {
		return nil, ErrNotFound
	}
	return e, nil
}

// ListEntities returns all legal entities for a tenant.
func (s *Service) ListEntities(ctx context.Context, tenantID string, limit int, cursor string) ([]*domain.LegalEntity, string, error) {
	if err := s.assertTenantScope(ctx, tenantID); err != nil {
		return nil, "", err
	}
	if limit < 1 || limit > 200 {
		limit = 50
	}
	entities, next, err := s.store.ListEntitiesByTenant(ctx, tenantID, limit, cursor)
	if err != nil {
		return nil, "", err
	}
	// Never null — a caller iterating the JSON array must not get a null
	// where an empty list is meant. Verified live: this endpoint returned
	// `null` rather than `[]` for a tenant with no entities.
	if entities == nil {
		entities = []*domain.LegalEntity{}
	}
	return entities, next, nil
}

// UpdateEntity applies a partial update to a legal entity.
// Only mutable non-governance fields may be patched (legal_name, trading_name, currency).
func (s *Service) UpdateEntity(
	ctx context.Context,
	legalEntityID string,
	req domain.UpdateEntityRequest,
) (*domain.LegalEntity, error) {
	if err := s.authorizeEntity(ctx, legalEntityID, "entity", "update"); err != nil {
		return nil, err
	}
	// ORG §8 NP4: protected writes are refused while the tenant's lifecycle
	// state forbids transacting. The tenant comes from the verified context,
	// not from the request body.
	if err := s.assertTenantMayTransact(ctx, ""); err != nil {
		return nil, err
	}

	// legal_name is under ORG-03 SoD ("maker cannot approve legal-name
	// change") and effective-dating. This PATCH overwrote it in place with
	// neither, which made it a bypass of both.
	if req.LegalName != nil && !s.legacyBodyApprover {
		return nil, fmt.Errorf("%w: legal_name cannot be patched — use "+
			"POST /v1/entities/{id}/legal-name, which requires independent approval",
			ErrApprovalRequired)
	}

	// Populate audit actor from the verified envelope JWT.
	// actorFromJWT performs payload-only decoding — signature is already
	// verified by the Authorization Service before this service is called.
	req.ActorPrincipalID = domain.PrincipalFromContext(ctx)

	ctx = WithEvent(ctx, func(res any) (*outbox.Record, error) {
		if updated, ok := res.(*domain.LegalEntity); ok {
			return events.EntityUpdatedRecord(updated, req.CorrelationID)
		}
		return nil, nil
	})
	e, err := s.store.UpdateEntity(ctx, legalEntityID, req)
	if err != nil {
		return nil, fmt.Errorf("store.UpdateEntity: %w", err)
	}
	return e, nil
}

// GetEntityStatus is the lightweight status probe endpoint.
// GET /v1/entities/{entityID}/status — renamed per approved answers.
// Consumers that need live status without a full entity fetch call this endpoint.
func (s *Service) GetEntityStatus(ctx context.Context, legalEntityID string) (*domain.EntityStatusResponse, error) {
	resp, err := s.store.GetEntityStatus(ctx, legalEntityID)
	if err != nil {
		return nil, fmt.Errorf("store.GetEntityStatus: %w", err)
	}
	if resp == nil {
		return nil, ErrNotFound
	}
	return resp, nil
}

// TransitionEntityStatus atomically applies an entity_status state-machine
// transition and publishes entity.status.changed.
//
// Race-free design: rather than reading current state then writing (two
// transactions, race window), we pass the set of valid prior states to the
// store and perform a single UPDATE WHERE entity_status = ANY($priors).
// If zero rows are affected, either the entity doesn't exist or the current
// state was not in the valid prior set — both map to ErrInvalidTransition.
// No SELECT FOR UPDATE, no serializable isolation needed — the atomicity
// is structural.
//
// Idempotent: newStatus is included in allowedPriorStates only when the
// transition target equals itself (no-op path returns 0 rows; service treats
// 0 rows as a no-op when newStatus == target, see below).
func (s *Service) TransitionEntityStatus(
	ctx context.Context,
	legalEntityID string,
	req domain.TransitionEntityStatusRequest,
) error {
	if err := s.authorizeEntity(ctx, legalEntityID, "entity", "status.transition"); err != nil {
		return err
	}
	// ORG §8 NP4: protected writes are refused while the tenant's lifecycle
	// state forbids transacting. The tenant comes from the verified context,
	// not from the request body.
	if err := s.assertTenantMayTransact(ctx, ""); err != nil {
		return err
	}

	// A merged duplicate leaves DORMANT only through UnmergeEntity, which is
	// independently approved and completes the merge lineage. Reactivating it
	// here would undo a governed merge with an ungoverned write.
	if cur, err := s.GetEntity(ctx, legalEntityID); err == nil && cur.MergedIntoLegalEntityID != nil {
		return fmt.Errorf("%w: entity %s is merged into %s — use POST /v1/entities/{id}/unmerge",
			ErrInvalidTransition, legalEntityID, *cur.MergedIntoLegalEntityID)
	}

	// Compute the set of valid prior states for the requested target transition.
	// ValidEntityStatusTransitions maps FROM → []TO; we need all states that
	// can transition TO req.NewStatus.
	var allowedPriors []domain.EntityStatus
	for fromState, targets := range domain.ValidEntityStatusTransitions {
		for _, t := range targets {
			if t == req.NewStatus {
				allowedPriors = append(allowedPriors, fromState)
				break
			}
		}
	}
	// Include the target status itself so an idempotent re-apply (same → same)
	// succeeds with 0 rows affected and is treated as a no-op below.
	allowedPriors = append(allowedPriors, req.NewStatus)

	ctx = WithEvent(ctx, func(res any) (*outbox.Record, error) {
		if c, ok := res.(events.StatusChange); ok {
			return events.EntityStatusChangedRecord(c, req.CorrelationID)
		}
		return nil, nil
	})
	affected, _, err := s.store.TransitionEntityStatus(
		ctx, legalEntityID, req.NewStatus, allowedPriors,
		domain.PrincipalFromContext(ctx), req.CorrelationID,
	)
	if err != nil {
		return fmt.Errorf("store.TransitionEntityStatus: %w", err)
	}

	if affected == 0 {
		// Could be: entity not found, or current state not in allowedPriors.
		// Both are indistinguishable without a separate read — we surface as
		// ErrInvalidTransition per the contract (callers should pre-check
		// existence via GetEntity before calling this).
		return fmt.Errorf("%w: entity %s cannot transition to %s from its current state",
			ErrInvalidTransition, legalEntityID, req.NewStatus)
	}

	s.log.Info("entity status transitioned",
		zap.String("legal_entity_id", legalEntityID),
		zap.String("to", string(req.NewStatus)),
		zap.String("correlation_id", req.CorrelationID),
	)
	return nil
}

// ---------------------------------------------------------------------------
// EntityHierarchy operations
// ---------------------------------------------------------------------------

// CreateHierarchy establishes an effective-dated parent-child entity relationship.
func (s *Service) CreateHierarchy(
	ctx context.Context,
	req domain.CreateHierarchyRequest,
) (*domain.EntityHierarchy, error) {
	// Both sides change: the parent gains a child, the child a parent.
	if err := s.authorizeEntities(ctx, "entity.hierarchy", "create", req.ChildLegalEntityID, req.ParentLegalEntityID); err != nil {
		return nil, err
	}
	// ORG §8 NP4: protected writes are refused while the tenant's lifecycle
	// state forbids transacting. The tenant comes from the verified context,
	// not from the request body.
	if err := s.assertTenantMayTransact(ctx, ""); err != nil {
		return nil, err
	}

	for _, id := range []string{req.ParentLegalEntityID, req.ChildLegalEntityID} {
		if err := s.assertEntityOperational(ctx, id); err != nil {
			return nil, err
		}
	}

	h := &domain.EntityHierarchy{
		HierarchyID:          newID(),
		TenantID:             req.TenantID,
		ParentLegalEntityID:  req.ParentLegalEntityID,
		ChildLegalEntityID:   req.ChildLegalEntityID,
		RelationshipType:     req.RelationshipType,
		EffectiveFrom:        req.EffectiveFrom,
		CreatedAt:            time.Now().UTC(),
		CreatedByPrincipalID: domain.PrincipalFromContext(ctx),
	}

	ctx = WithEvent(ctx, func(res any) (*outbox.Record, error) {
		if created, ok := res.(*domain.EntityHierarchy); ok {
			return events.HierarchyChangedRecord(created, events.HierarchyChangeCreated, req.CorrelationID)
		}
		return nil, nil
	})
	if err := s.store.CreateHierarchy(ctx, h); err != nil {
		return nil, fmt.Errorf("store.CreateHierarchy: %w", err)
	}
	return h, nil
}

// EndDateHierarchy closes an entity hierarchy relationship by setting effective_to.
// No hard-delete per doctrine.
func (s *Service) EndDateHierarchy(
	ctx context.Context,
	hierarchyID string,
	endDate time.Time,
	correlationID string,
) error {
	if err := s.authorizeHierarchy(ctx, hierarchyID, "end-date"); err != nil {
		return err
	}
	// ORG §8 NP4: protected writes are refused while the tenant's lifecycle
	// state forbids transacting. The tenant comes from the verified context,
	// not from the request body.
	if err := s.assertTenantMayTransact(ctx, ""); err != nil {
		return err
	}

	ctx = WithEvent(ctx, func(res any) (*outbox.Record, error) {
		if ended, ok := res.(*domain.EntityHierarchy); ok {
			return events.HierarchyChangedRecord(ended, events.HierarchyChangeEndDated, correlationID)
		}
		return nil, nil
	})
	if err := s.store.EndDateHierarchy(ctx, hierarchyID, endDate, domain.PrincipalFromContext(ctx), correlationID); err != nil {
		return fmt.Errorf("store.EndDateHierarchy: %w", err)
	}
	return nil
}

// ListHierarchies returns all effective-dated hierarchy records for an entity.
func (s *Service) ListHierarchies(ctx context.Context, legalEntityID string, limit int, cursor string) ([]*domain.EntityHierarchy, string, error) {
	if limit < 1 || limit > 200 {
		limit = 50
	}
	return s.store.ListHierarchiesByEntity(ctx, legalEntityID, limit, cursor)
}

// ---------------------------------------------------------------------------
// EntityJurisdictionAssignment operations
// ---------------------------------------------------------------------------

// AssignJurisdiction creates a new jurisdiction assignment for a legal entity.
// jurisdiction_id is validated synchronously — fail-closed (Q2 resolution).
func (s *Service) AssignJurisdiction(
	ctx context.Context,
	legalEntityID string,
	req domain.AssignJurisdictionRequest,
) (*domain.EntityJurisdictionAssignment, error) {
	if err := s.authorizeEntity(ctx, legalEntityID, "entity.jurisdiction", "assign"); err != nil {
		return nil, err
	}
	// ORG §8 NP4: protected writes are refused while the tenant's lifecycle
	// state forbids transacting. The tenant comes from the verified context,
	// not from the request body.
	if err := s.assertTenantMayTransact(ctx, ""); err != nil {
		return nil, err
	}

	if err := s.assertEntityOperational(ctx, legalEntityID); err != nil {
		return nil, err
	}

	// Synchronous validation — fail-closed.
	if err := s.jurisd.ValidateExists(ctx, req.JurisdictionID); err != nil {
		return nil, s.mapJurisdictionErr(err, req.JurisdictionID)
	}

	a := &domain.EntityJurisdictionAssignment{
		AssignmentID:         newID(),
		TenantID:             domain.TenantFromContext(ctx),
		LegalEntityID:        legalEntityID,
		JurisdictionID:       req.JurisdictionID,
		AssignmentType:       req.AssignmentType,
		EffectiveFrom:        req.EffectiveFrom,
		SourceBasis:          req.SourceBasis,
		CreatedAt:            time.Now().UTC(),
		CreatedByPrincipalID: domain.PrincipalFromContext(ctx),
	}

	ctx = WithEvent(ctx, func(res any) (*outbox.Record, error) {
		if created, ok := res.(*domain.EntityJurisdictionAssignment); ok {
			return events.JurisdictionChangedRecord(created, events.JurisdictionChangeAssigned, req.CorrelationID)
		}
		return nil, nil
	})
	if err := s.store.CreateJurisdictionAssignment(ctx, a); err != nil {
		return nil, fmt.Errorf("store.CreateJurisdictionAssignment: %w", err)
	}
	return a, nil
}

// ListJurisdictions returns all effective-dated jurisdiction assignments for an entity.
func (s *Service) ListJurisdictions(ctx context.Context, legalEntityID string, limit int, cursor string) ([]*domain.EntityJurisdictionAssignment, string, error) {
	if limit < 1 || limit > 200 {
		limit = 50
	}
	return s.store.ListJurisdictionAssignments(ctx, legalEntityID, limit, cursor)
}

// EndDateJurisdictionAssignment closes a jurisdiction assignment.
// No hard-delete per doctrine.
func (s *Service) EndDateJurisdictionAssignment(
	ctx context.Context,
	assignmentID string,
	endDate time.Time,
	correlationID string,
) error {
	if err := s.authorizeJurisdictionAssignment(ctx, assignmentID, "end-date"); err != nil {
		return err
	}
	// ORG §8 NP4: protected writes are refused while the tenant's lifecycle
	// state forbids transacting. The tenant comes from the verified context,
	// not from the request body.
	if err := s.assertTenantMayTransact(ctx, ""); err != nil {
		return err
	}

	ctx = WithEvent(ctx, func(res any) (*outbox.Record, error) {
		if ended, ok := res.(*domain.EntityJurisdictionAssignment); ok {
			return events.JurisdictionChangedRecord(ended, events.JurisdictionChangeEndDated, correlationID)
		}
		return nil, nil
	})
	if err := s.store.EndDateJurisdictionAssignment(ctx, assignmentID, endDate, domain.PrincipalFromContext(ctx), correlationID); err != nil {
		return fmt.Errorf("store.EndDateJurisdictionAssignment: %w", err)
	}

	return nil
}

// ---------------------------------------------------------------------------
// DataResidencyPolicy operations
// ---------------------------------------------------------------------------

// CreateResidencyPolicy creates a data residency policy for a tenant.
func (s *Service) CreateResidencyPolicy(
	ctx context.Context,
	req domain.CreateResidencyPolicyRequest,
) (*domain.DataResidencyPolicy, error) {
	if err := s.authorize(ctx, "residency.policy", "create"); err != nil {
		return nil, err
	}
	// ORG §8 NP4: protected writes are refused while the tenant's lifecycle
	// state forbids transacting. The tenant comes from the verified context,
	// not from the request body.
	if err := s.assertTenantMayTransact(ctx, ""); err != nil {
		return nil, err
	}

	p := &domain.DataResidencyPolicy{
		DataResidencyPolicyID:  newID(),
		TenantID:               req.TenantID,
		PolicyName:             req.PolicyName,
		PolicyCode:             req.PolicyCode,
		ResidencyMode:          req.ResidencyMode,
		ConflictResolutionMode: req.ConflictResolutionMode,
		ResidencyRegionID:      req.ResidencyRegionID,
		ActiveFlag:             true,
		CreatedAt:              time.Now().UTC(),
		CreatedByPrincipalID:   domain.PrincipalFromContext(ctx),
	}

	if err := s.store.CreateResidencyPolicy(ctx, p); err != nil {
		return nil, fmt.Errorf("store.CreateResidencyPolicy: %w", err)
	}
	return p, nil
}

// GetResidencyPolicy retrieves a policy by ID.
func (s *Service) GetResidencyPolicy(ctx context.Context, policyID string) (*domain.DataResidencyPolicy, error) {
	p, err := s.store.GetResidencyPolicyByID(ctx, policyID)
	if err != nil {
		return nil, fmt.Errorf("store.GetResidencyPolicyByID: %w", err)
	}
	if p == nil {
		return nil, ErrNotFound
	}
	return p, nil
}

// ---------------------------------------------------------------------------
// ResidencyRegion — read-only (IaC-managed, per Q1 resolution)
// ---------------------------------------------------------------------------

// GetResidencyRegion returns a residency region by ID.
// ResidencyRegion records are IaC-provisioned; no write API is exposed.
func (s *Service) GetResidencyRegion(ctx context.Context, regionID string) (*domain.ResidencyRegion, error) {
	r, err := s.store.GetResidencyRegionByID(ctx, regionID)
	if err != nil {
		return nil, fmt.Errorf("store.GetResidencyRegionByID: %w", err)
	}
	if r == nil {
		return nil, ErrNotFound
	}
	return r, nil
}

// ListResidencyRegions returns all active residency regions.
func (s *Service) ListResidencyRegions(ctx context.Context, limit int, cursor string) ([]*domain.ResidencyRegion, string, error) {
	if limit < 1 || limit > 200 {
		limit = 50
	}
	return s.store.ListResidencyRegions(ctx, limit, cursor)
}

// ResolveTenantRegion is the real tenant-to-region lookup for the Global
// Traffic & Residency Manager (docs/architecture/global-traffic-
// residency-manager-design.md, Q2) — replacing the Phase 1 routing demo's
// header stand-in with an actual resolution against this service's own
// data: Tenant.DefaultDataResidencyPolicyID -> DataResidencyPolicy.ResidencyRegionID
// -> ResidencyRegion.RegionCode.
//
// Returns ErrNotFound if the tenant doesn't exist, and the new, distinct
// ErrRegionUnresolved if the tenant exists but its policy has no region
// assigned yet (migration 000003 added the column nullable, unbackfilled
// — this is an expected, real state for existing policies, not a bug).
func (s *Service) ResolveTenantRegion(ctx context.Context, tenantID string) (*domain.ResolvedTenantRegion, error) {
	if err := s.assertTenantScope(ctx, tenantID); err != nil {
		return nil, err
	}
	t, err := s.store.GetTenantByID(ctx, tenantID)
	if err != nil {
		return nil, fmt.Errorf("store.GetTenantByID: %w", err)
	}
	if t == nil {
		return nil, ErrNotFound
	}

	p, err := s.store.GetResidencyPolicyByID(ctx, t.DefaultDataResidencyPolicyID)
	if err != nil {
		return nil, fmt.Errorf("store.GetResidencyPolicyByID: %w", err)
	}
	if p == nil || p.ResidencyRegionID == nil {
		return nil, ErrRegionUnresolved
	}

	r, err := s.store.GetResidencyRegionByID(ctx, *p.ResidencyRegionID)
	if err != nil {
		return nil, fmt.Errorf("store.GetResidencyRegionByID: %w", err)
	}
	if r == nil {
		return nil, ErrRegionUnresolved
	}

	return &domain.ResolvedTenantRegion{
		TenantID:   tenantID,
		RegionCode: r.RegionCode,
		RegionName: r.RegionName,
	}, nil
}

// ---------------------------------------------------------------------------
// TaxIdentityBundle operations
//
// Per Q3 resolution: this service stores the structural header only —
// legal_entity_id, jurisdiction_id, effective dates, and status.
// The actual tax registration number and all evidence artifacts are owned
// by the Tax Service.
// ---------------------------------------------------------------------------

// CreateTaxIdentityBundle creates a new TaxIdentityBundle header.
// jurisdiction_id is validated synchronously — fail-closed.
func (s *Service) CreateTaxIdentityBundle(
	ctx context.Context,
	legalEntityID string,
	req domain.CreateTaxIdentityBundleRequest,
) (*domain.TaxIdentityBundle, error) {
	if err := s.authorizeEntity(ctx, legalEntityID, "tax-identity-bundle", "create"); err != nil {
		return nil, err
	}
	// ORG §8 NP4: protected writes are refused while the tenant's lifecycle
	// state forbids transacting. The tenant comes from the verified context,
	// not from the request body.
	if err := s.assertTenantMayTransact(ctx, ""); err != nil {
		return nil, err
	}

	if err := s.assertEntityOperational(ctx, legalEntityID); err != nil {
		return nil, err
	}

	if req.DataClassification != "" {
		if !classification.Classification(req.DataClassification).Valid() {
			return nil, fmt.Errorf("%w: invalid data classification %q", ErrInvalidInput, req.DataClassification)
		}
	}

	// Validate jurisdiction existence — fail-closed.
	if err := s.jurisd.ValidateExists(ctx, req.JurisdictionID); err != nil {
		return nil, s.mapJurisdictionErr(err, req.JurisdictionID)
	}

	b := &domain.TaxIdentityBundle{
		TaxIdentityBundleID:  newID(),
		TenantID:             domain.TenantFromContext(ctx),
		LegalEntityID:        legalEntityID,
		JurisdictionID:       req.JurisdictionID,
		Status:               domain.TaxIdentityBundlePending,
		EffectiveFrom:        req.EffectiveFrom,
		EffectiveTo:          req.EffectiveTo,
		CreatedAt:            time.Now().UTC(),
		CreatedByPrincipalID: domain.PrincipalFromContext(ctx),
		DataClassification:   req.DataClassification,
	}

	if err := s.store.CreateTaxIdentityBundle(ctx, b); err != nil {
		return nil, fmt.Errorf("store.CreateTaxIdentityBundle: %w", err)
	}
	return b, nil
}

// GetTaxIdentityBundle retrieves a TaxIdentityBundle header by ID.
func (s *Service) GetTaxIdentityBundle(ctx context.Context, bundleID string) (*domain.TaxIdentityBundle, error) {
	b, err := s.store.GetTaxIdentityBundleByID(ctx, bundleID)
	if err != nil {
		return nil, fmt.Errorf("store.GetTaxIdentityBundleByID: %w", err)
	}
	if b == nil {
		return nil, ErrNotFound
	}
	// ORG-03 "sensitive identifier access scoped".
	if sensitiveClassification(b.DataClassification) {
		if err := s.authorizeSensitiveRead(ctx, b.LegalEntityID); err != nil {
			return nil, err
		}
	}
	return b, nil
}

// ListTaxIdentityBundles returns all TaxIdentityBundle headers for an entity.
//
// Sensitive (RESTRICTED / CONFIDENTIAL) bundles are omitted unless the caller
// passes the scoped-access gate. Omitted rather than failing the whole list:
// a caller entitled to the ordinary bundles should still get them.
func (s *Service) ListTaxIdentityBundles(ctx context.Context, legalEntityID string, limit int, cursor string) ([]*domain.TaxIdentityBundle, string, error) {
	if limit < 1 || limit > 200 {
		limit = 50
	}
	all, next, err := s.store.ListTaxIdentityBundlesByEntity(ctx, legalEntityID, limit, cursor)
	if err != nil {
		return nil, "", err
	}
	var permitted *bool
	out := make([]*domain.TaxIdentityBundle, 0, len(all))
	for _, b := range all {
		if sensitiveClassification(b.DataClassification) {
			if permitted == nil {
				ok := s.authorizeSensitiveRead(ctx, legalEntityID) == nil
				permitted = &ok
			}
			if !*permitted {
				continue
			}
		}
		out = append(out, b)
	}
	return out, next, nil
}

// TransitionTaxIdentityBundleStatus applies a status transition on a bundle header.
func (s *Service) TransitionTaxIdentityBundleStatus(
	ctx context.Context,
	bundleID string,
	req domain.TransitionTaxIdentityBundleStatusRequest,
) error {
	if err := s.authorizeBundle(ctx, bundleID, "tax-identity-bundle", "status.transition"); err != nil {
		return err
	}
	// ORG §8 NP4: protected writes are refused while the tenant's lifecycle
	// state forbids transacting. The tenant comes from the verified context,
	// not from the request body.
	if err := s.assertTenantMayTransact(ctx, ""); err != nil {
		return err
	}
	return s.store.TransitionTaxIdentityBundleStatus(ctx, bundleID, req.NewStatus, domain.PrincipalFromContext(ctx), req.CorrelationID)
}

// GetRegistrySummary returns KPIs for the console header.
func (s *Service) GetRegistrySummary(ctx context.Context, tenantID string) (*domain.RegistrySummary, error) {
	if err := s.assertTenantScope(ctx, tenantID); err != nil {
		return nil, err
	}
	// Purpose limitation: the summary is for the console operator who runs the
	// tenant, so the standard tenant scope check is sufficient.
	return s.store.GetRegistrySummary(ctx, tenantID)
}

// ---------------------------------------------------------------------------
// Internal helpers
// ---------------------------------------------------------------------------

// authorize asks authorization-svc whether the calling principal may perform
// resource/action, and fails closed on anything that is not a clear grant.
//
// Both the principal and the scope come from the request context, populated by
// middleware.Identity from gateway-verified headers. They were previously
// taken from the raw Authorization header, which this service base64-decoded
// itself without checking the signature — so both the subject of the decision
// and the audit identity were caller-chosen. See internal/middleware.
//
// The scope is the legal entity the verified envelope names (X-Legal-Entity-Id).
// The entity is load-bearing: authorization-svc resolves which tenant owns it
// and refuses a question whose entity and tenant disagree. This call passed
// the TENANT id in the entity position — a merge artifact carried over from a
// client whose slot meant "scope" — and once authorization-svc began enforcing
// entity scope every guarded command failed closed as 503: it replied 403
// tenant_scope_mismatch ("legal_entity_id is outside the request's tenant
// scope") and this client fails closed on any non-decision answer.
//
// A caller whose envelope names no entity is evaluated at the configured
// platform scope instead — the same scope ProvisionTenant has always used.
// The question belongs to no single legal entity, so only a platform-scope
// grant can answer it; a tenant-scoped grant cannot match, and the command is
// refused. Fail closed, not fail broken.
func (s *Service) authorize(ctx context.Context, resource, action string) error {
	principalID := domain.PrincipalFromContext(ctx)
	if principalID == "" {
		// No verified identity reached this call. Refusing here rather than
		// substituting a default keeps an unauthenticated request from being
		// recorded as a legitimate one.
		s.log.Warn("mutation attempted with no verified principal — rejecting",
			zap.String("resource", resource),
			zap.String("action", action),
		)
		return ErrUnauthenticated
	}

	scopeID := domain.LegalEntityFromContext(ctx)
	if scopeID == "" {
		scopeID = s.platformScopeID
	}
	return s.authorizeAs(ctx, principalID, scopeID, resource, action)
}

// AuthorizeTenantRead admits a read of the tenant's administration records:
// the tenant record and its defaults, host bindings, lifecycle history,
// workspaces, residency region and the registry summary (doc 05 §3.1).
//
// Until 9 Dec 2026 tenant membership alone was enough, so a person holding no
// role at all read all of them. Checked at the read boundary (the handlers),
// not inside GetTenant: write paths read the tenant too, and a writer must not
// need TENANT_READ to make a change it is already authorized for.
func (s *Service) AuthorizeTenantRead(ctx context.Context) error {
	return s.authorizeRead(ctx, "tenant", "read")
}

// AuthorizeEntityRead admits a read of the entity directory and the entity
// records: the entity list, an entity and its status, versions, as-of view,
// merge records, hierarchies, jurisdictions, establishments, addresses and tax
// identity bundles, and the registry-number lookup (ENTITY_READ; tracker RG-2,
// 9 Dec 2026). Until then tenant membership alone was enough. Ownership reads
// keep their own ENTITY_OWNERSHIP_VIEW check.
func (s *Service) AuthorizeEntityRead(ctx context.Context) error {
	return s.authorizeRead(ctx, "entity", "read")
}

// AuthorizeMasterDataRead admits a read of the reference and master data this
// registry owns: FX sources, rate sets and rates, units and quantity
// dimensions, reference sets, dimensions, accounting books, parties and their
// identifiers and resolution cases, addresses, registrations, master imports
// and their operations, residency policies and regions (MASTER_DATA_READ;
// tracker RG-2, 9 Dec 2026). Party contact points keep PARTY_CONTACT_READ and
// a registration number's reveal keeps REGISTRATION_NUMBER_REVEAL.
func (s *Service) AuthorizeMasterDataRead(ctx context.Context) error {
	return s.authorizeRead(ctx, "master-data", "read")
}

// authorizeRead decides a guarded read by who is reading
// (idenv.ClassifyReader). A service reading on its own account — a verified
// mTLS peer, or a bare workload where the gate only warns — is admitted: the
// peer allow-list already decides which services connect, and the envelope
// resolver other services run forwards the USER's principal on its tenant
// read, which must not turn every governed request into a check of that user.
// A person is authorized like any other request; nobody identified is refused.
func (s *Service) authorizeRead(ctx context.Context, resource, action string) error {
	rd := domain.ReaderFromContext(ctx)
	switch idenv.ClassifyReader(rd.Basis, domain.PrincipalFromContext(ctx), rd.Workload) {
	case idenv.ReaderService:
		return nil
	case idenv.ReaderPerson:
		return s.authorize(ctx, resource, action)
	}
	return ErrUnauthenticated
}

// authorizeIn is authorize evaluated in an explicit scope. Used where the
// decision belongs to the platform rather than the caller's tenant — approving
// a tenant's creation is a platform decision, like provisioning it.
func (s *Service) authorizeIn(ctx context.Context, scopeID, resource, action string) error {
	principalID := domain.PrincipalFromContext(ctx)
	if principalID == "" {
		return ErrUnauthenticated
	}
	if scopeID == "" {
		// A missing scope here can only mean the platform scope: every caller
		// passes one explicitly, and the tenant id is not a legal entity —
		// sending it is refused by authorization-svc with tenant_scope_mismatch.
		scopeID = s.platformScopeID
	}
	return s.authorizeAs(ctx, principalID, scopeID, resource, action)
}

// authorizeEntity evaluates a command against the legal entity it ACTS ON.
//
// authorize asks about the entity on the caller's envelope, which is right for
// a tenant-level question and wrong for an entity command: with the envelope
// naming E1, UpdateEntity(E2) was evaluated at E1, so a grant at any one
// entity reached every entity in the tenant (Group 1 re-audit F-2, 19 Oct
// 2026). authorization-svc answers a question about E2 from grants at E2 and
// tenant-wide grants, which is what ORG §4's "validated tenant/entity scope"
// asks for.
//
// A malformed id is refused as invalid input before authorization-svc is
// asked. Asked first, its 400 would surface as this client's fail-closed 503.
func (s *Service) authorizeEntity(ctx context.Context, legalEntityID, resource, action string) error {
	if domain.PrincipalFromContext(ctx) == "" {
		// authorize logs and refuses the unauthenticated case.
		return s.authorize(ctx, resource, action)
	}
	id := strings.TrimSpace(legalEntityID)
	if _, err := uuid.Parse(id); err != nil {
		return fmt.Errorf("%w: legal entity id %q is not a UUID", ErrInvalidInput, legalEntityID)
	}
	return s.authorizeIn(ctx, id, resource, action)
}

// authorizeEntities is authorizeEntity over every entity a command changes
// (both sides of a hierarchy, the duplicate and the survivor of a merge).
func (s *Service) authorizeEntities(ctx context.Context, resource, action string, legalEntityIDs ...string) error {
	for _, id := range legalEntityIDs {
		if err := s.authorizeEntity(ctx, id, resource, action); err != nil {
			return err
		}
	}
	return nil
}

// The commands below are named by a record's id, not its entity's, so the
// record is read first to find the entity it belongs to. A record that does not
// exist is evaluated at the caller's scope, exactly as before, and the store
// then answers not-found: an unauthorized caller learns nothing new about which
// ids exist.

func (s *Service) authorizeHierarchy(ctx context.Context, hierarchyID, action string) error {
	h, err := s.store.GetHierarchyByID(ctx, hierarchyID)
	if err != nil {
		return fmt.Errorf("store.GetHierarchyByID: %w", err)
	}
	if h == nil {
		return s.authorize(ctx, "entity.hierarchy", action)
	}
	return s.authorizeEntities(ctx, "entity.hierarchy", action, h.ChildLegalEntityID, h.ParentLegalEntityID)
}

// GetHierarchyByID retrieves a hierarchy by ID for ETag/If-Match support.
func (s *Service) GetHierarchyByID(ctx context.Context, hierarchyID string) (*domain.EntityHierarchy, error) {
	h, err := s.store.GetHierarchyByID(ctx, hierarchyID)
	if err != nil {
		return nil, fmt.Errorf("store.GetHierarchyByID: %w", err)
	}
	if h == nil {
		return nil, ErrNotFound
	}
	return h, nil
}

func (s *Service) authorizeJurisdictionAssignment(ctx context.Context, assignmentID, action string) error {
	a, err := s.store.GetJurisdictionAssignmentByID(ctx, assignmentID)
	if err != nil {
		return fmt.Errorf("store.GetJurisdictionAssignmentByID: %w", err)
	}
	if a == nil {
		return s.authorize(ctx, "entity.jurisdiction", action)
	}
	return s.authorizeEntity(ctx, a.LegalEntityID, "entity.jurisdiction", action)
}

// GetJurisdictionAssignmentByID retrieves a jurisdiction assignment by ID for ETag/If-Match support.
func (s *Service) GetJurisdictionAssignmentByID(ctx context.Context, assignmentID string) (*domain.EntityJurisdictionAssignment, error) {
	a, err := s.store.GetJurisdictionAssignmentByID(ctx, assignmentID)
	if err != nil {
		return nil, fmt.Errorf("store.GetJurisdictionAssignmentByID: %w", err)
	}
	if a == nil {
		return nil, ErrNotFound
	}
	return a, nil
}

func (s *Service) authorizeBundle(ctx context.Context, bundleID, resource, action string) error {
	b, err := s.store.GetTaxIdentityBundleByID(ctx, bundleID)
	if err != nil {
		return fmt.Errorf("store.GetTaxIdentityBundleByID: %w", err)
	}
	if b == nil {
		return s.authorize(ctx, resource, action)
	}
	return s.authorizeEntity(ctx, b.LegalEntityID, resource, action)
}

// authorizeWorkspace checks a workspace command at the workspace's entity. A
// workspace with no entity is tenant-level and stays at the caller's scope.
func (s *Service) authorizeWorkspace(ctx context.Context, workspaceID, action string) error {
	w, err := s.store.GetWorkspaceByID(ctx, workspaceID)
	if err != nil {
		return fmt.Errorf("store.GetWorkspaceByID: %w", err)
	}
	if w == nil || w.LegalEntityID == nil || strings.TrimSpace(*w.LegalEntityID) == "" {
		return s.authorize(ctx, "workspace", action)
	}
	return s.authorizeEntity(ctx, *w.LegalEntityID, "workspace", action)
}

// authorizeConflict checks a registry-conflict command at the entity the
// conflicting registry identity already belongs to.
func (s *Service) authorizeConflict(ctx context.Context, conflictID, action string) error {
	c, err := s.store.GetRegistryConflict(ctx, conflictID)
	if err != nil {
		return fmt.Errorf("store.GetRegistryConflict: %w", err)
	}
	if c == nil || strings.TrimSpace(c.ExistingLegalEntityID) == "" {
		return s.authorize(ctx, "entity.registry-conflict", action)
	}
	return s.authorizeEntity(ctx, c.ExistingLegalEntityID, "entity.registry-conflict", action)
}

func (s *Service) authorizeAs(ctx context.Context, principalID, scopeID, resource, action string) error {
	if err := s.authz.Authorize(ctx, principalID, scopeID, resource, action); err != nil {
		switch {
		case errors.Is(err, authz.ErrUnauthorized):
			return ErrUnauthorized
		case errors.Is(err, authz.ErrAuthZUnavailable):
			s.log.Error("authorization service unavailable — rejecting (fail-closed)",
				zap.String("resource", resource),
				zap.String("action", action),
			)
			return ErrServiceUnavailable
		}
		return fmt.Errorf("authz.Authorize: %w", err)
	}
	return nil
}

func (s *Service) mapJurisdictionErr(err error, jurisdictionID string) error {
	switch {
	case errors.Is(err, jurisdiction.ErrJurisdictionNotFound):
		return fmt.Errorf("%w: jurisdiction_id %s not found in Jurisdiction Rules Service", ErrReferenceInvalid, jurisdictionID)
	case errors.Is(err, jurisdiction.ErrJurisdictionRetired):
		return fmt.Errorf("%w: jurisdiction_id %s is retired or inactive", ErrReferenceInvalid, jurisdictionID)
	case errors.Is(err, jurisdiction.ErrValidatorUnavailable):
		s.log.Error("jurisdiction rules service unavailable — rejecting assignment (fail-closed)",
			zap.String("jurisdiction_id", jurisdictionID),
		)
		return ErrServiceUnavailable
	}
	return err
}

func isValidTenantTransition(from, to domain.TenantLifecycleState) bool {
	allowed, ok := domain.ValidTenantLifecycleTransitions[from]
	if !ok {
		return false
	}
	for _, s := range allowed {
		if s == to {
			return true
		}
	}
	return false
}

func isValidEntityTransition(from, to domain.EntityStatus) bool {
	allowed, ok := domain.ValidEntityStatusTransitions[from]
	if !ok {
		return false
	}
	for _, s := range allowed {
		if s == to {
			return true
		}
	}
	return false
}

func newID() string {
	id, _ := uuid.NewV7()
	return id.String()
}

func nullableString(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// actorFromJWT extracts the principal_id claim from the IdentityContextEnvelope
// JWT. This performs payload-only decoding — signature verification is the
// responsibility of the Authorization Service which the caller has already
// consulted. Returns "system" only as a last resort if the claim is absent,
// which will appear in audit logs as a signal that JWT wiring is incomplete.
// actorFromJWT is deliberately gone.
//
// It base64-decoded the JWT payload from the Authorization header and read
// principal_id out of it, with no signature verification, falling back to the
// literal string "system". Every audit column on every mutation was therefore
// stamped with an identity the caller chose — forging one needed no key, only
// base64 — and an unattributed write was recorded as the platform's own.
//
// The acting principal now comes from domain.PrincipalFromContext, populated
// by middleware.Identity from the gateway-verified X-Principal-Id header, and
// a mutation with no verified principal is refused rather than defaulted.
