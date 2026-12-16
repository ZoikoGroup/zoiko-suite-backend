package handler

import (
	"context"
	"errors"
	"net/http"

	"github.com/go-chi/chi/v5"

	"zoiko.io/bank-reconciliation-svc/internal/bookpop"
	"zoiko.io/bank-reconciliation-svc/internal/domain"
	"zoiko.io/bank-reconciliation-svc/internal/identity"
)

// BR-04e: freezing the identity snapshot the STABLE_IDENTITY pass reads (D4.1/D4.2). The ledger origins come from
// general-ledger-svc, the settlement aliases from payment-status-svc; both are read-only and stored beside the run's
// populations as evidence.

// IdentityStore is what the BR-04e routes need from persistence.
type IdentityStore interface {
	IdentitySpec(ctx context.Context, tenantID, runID string) (*domain.IdentitySpec, error)
	GetIdentitySnapshot(ctx context.Context, tenantID, runID string) (*domain.IdentitySnapshotSummary, error)
	FreezeIdentitySnapshot(ctx context.Context, tenantID, runID, principal string, in domain.IdentityFreeze) (*domain.IdentitySnapshotSummary, bool, error)
}

// WithIdentity enables the identity routes (BANKREC_MATCHING_ENGINE).
func (h *Handler) WithIdentity(s IdentityStore, aliases identity.Source) *Handler {
	h.identity, h.aliases = s, aliases
	return h
}

func (h *Handler) identityEnabled(w http.ResponseWriter) bool {
	if h.identity == nil || h.aliases == nil {
		writeError(w, http.StatusNotFound, "matching_engine_not_enabled", "the matching engine is not enabled")
		return false
	}
	return true
}

func (h *Handler) writeIdentityErr(w http.ResponseWriter, op string, err error) {
	switch {
	case errors.Is(err, domain.ErrIdentityNotNeeded):
		writeError(w, http.StatusConflict, "identity_not_needed", err.Error())
	case errors.Is(err, domain.ErrIdentitySnapshotNotFrozen):
		writeError(w, http.StatusNotFound, "identity_snapshot_not_frozen", err.Error())
	case errors.Is(err, domain.ErrIdentitySourceMissing):
		writeError(w, http.StatusServiceUnavailable, "identity_source_unavailable", err.Error())
	case errors.Is(err, domain.ErrIdentityTooLarge):
		writeError(w, http.StatusUnprocessableEntity, "identity_too_large", err.Error())
	case errors.Is(err, domain.ErrIdentityForbidden):
		writeError(w, http.StatusForbidden, "identity_source_forbidden", err.Error())
	case errors.Is(err, domain.ErrIdentityInconsistent):
		h.log.Error(op + ": payment-status answer inconsistent; failing closed")
		writeError(w, http.StatusBadGateway, "identity_source_inconsistent", err.Error())
	case errors.Is(err, domain.ErrIdentityUnavailable):
		writeError(w, http.StatusServiceUnavailable, "identity_source_unavailable", err.Error())
	case errors.Is(err, domain.ErrIdentityIntegrity):
		h.log.Error(op + ": stored identity snapshot failed its hash check")
		writeError(w, http.StatusInternalServerError, "identity_integrity", "")
	case errors.Is(err, domain.ErrRunInvalidTransition):
		writeError(w, http.StatusConflict, "run_invalid_transition", err.Error())
	case errors.Is(err, domain.ErrRunPopulationNotFrozen):
		writeError(w, http.StatusConflict, "population_not_frozen", err.Error())
	case errors.Is(err, domain.ErrRunMatchingRulesNotPinned):
		writeError(w, http.StatusNotFound, "matching_rules_not_pinned", err.Error())
	default:
		if bookpop.IsSourceError(err) {
			h.writeFreezeErr(w, err)
			return
		}
		h.writeRulesErr(w, op, err)
	}
}

// FreezeIdentitySnapshot — POST /v1/reconciliation-runs/{run_id}/freeze-identity-snapshot.
// Needs an Idempotency-Key and BANKREC_RUN on the run's entity. 201 when frozen now, 200 with the stored snapshot on a
// repeat (frozen evidence is never replaced). Any source failure refuses the whole freeze: no partial snapshot.
func (h *Handler) FreezeIdentitySnapshot(w http.ResponseWriter, r *http.Request) {
	if !h.identityEnabled(w) {
		return
	}
	tenantID, ok := h.requireTenant(w, r)
	if !ok {
		return
	}
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	runID := chi.URLParam(r, "run_id")
	run, err := h.store.GetRun(r.Context(), tenantID, runID)
	if err != nil {
		h.writeIdentityErr(w, "FreezeIdentitySnapshot/GetRun", err)
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, run.LegalEntityID, actionRun); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	if sum, err := h.identity.GetIdentitySnapshot(r.Context(), tenantID, runID); err == nil {
		writeJSON(w, http.StatusOK, sum)
		return
	} else if !errors.Is(err, domain.ErrIdentitySnapshotNotFrozen) {
		h.writeIdentityErr(w, "FreezeIdentitySnapshot/Get", err)
		return
	}
	spec, err := h.identity.IdentitySpec(r.Context(), tenantID, runID)
	if err != nil {
		h.writeIdentityErr(w, "FreezeIdentitySnapshot/Spec", err)
		return
	}
	if len(spec.References) > domain.MaxIdentityReferences {
		h.writeIdentityErr(w, "FreezeIdentitySnapshot", domain.ErrIdentityTooLarge)
		return
	}
	src, ok := h.book.(bookpop.OriginSource)
	if !ok {
		h.writeIdentityErr(w, "FreezeIdentitySnapshot", domain.ErrIdentitySourceMissing)
		return
	}
	corr := r.Header.Get("X-Correlation-ID")
	pop, err := src.FetchOrigins(r.Context(), bookpop.Query{
		TenantID: tenantID, PrincipalID: principalID, LegalEntityID: spec.LegalEntityID, CashAccountCode: spec.CashAccountCode,
		StatementDate: spec.StatementDate, CorrelationID: corr,
	})
	if err != nil {
		h.writeIdentityErr(w, "FreezeIdentitySnapshot/Origins", err)
		return
	}
	in := domain.IdentityFreeze{OriginSource: pop.Source, AliasSource: h.aliases.Describe(), ReferencesChecked: len(spec.References)}
	for _, o := range pop.Records {
		in.Origins = append(in.Origins, domain.IdentityOriginInput{RecordID: o.Item.RecordID, JournalID: o.Item.JournalID, Amount: o.Item.Amount,
			Currency: o.Item.Currency, System: o.System, ObjectType: o.ObjectType, ObjectID: o.ObjectID})
	}
	hd := identity.Headers{TenantID: tenantID, PrincipalID: principalID, LegalEntityID: spec.LegalEntityID, CorrelationID: corr}
	for _, ref := range spec.References {
		found, err := h.aliases.Lookup(r.Context(), hd, ref.Reference)
		if err != nil {
			h.writeIdentityErr(w, "FreezeIdentitySnapshot/Lookup", err)
			return
		}
		for _, a := range found {
			for _, lineID := range ref.LineIDs {
				in.Aliases = append(in.Aliases, domain.IdentityAlias{LineID: lineID, Reference: ref.Reference, PaymentID: a.PaymentID,
					SourceReference: a.SourceReference, EvidenceID: a.EvidenceID, EvidenceHash: a.EvidenceHash, MappingVersion: a.MappingVersion})
			}
		}
	}
	sum, created, err := h.identity.FreezeIdentitySnapshot(r.Context(), tenantID, runID, principalID, in)
	if err != nil {
		h.writeIdentityErr(w, "FreezeIdentitySnapshot", err)
		return
	}
	status := http.StatusOK
	if created {
		status = http.StatusCreated
	}
	writeJSON(w, status, sum)
}

// GetIdentitySnapshot — GET /v1/reconciliation-runs/{run_id}/identity-snapshot.
func (h *Handler) GetIdentitySnapshot(w http.ResponseWriter, r *http.Request) {
	if !h.identityEnabled(w) {
		return
	}
	tenantID, ok := h.requireTenant(w, r)
	if !ok {
		return
	}
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	runID := chi.URLParam(r, "run_id")
	run, err := h.store.GetRun(r.Context(), tenantID, runID)
	if err != nil {
		h.writeIdentityErr(w, "GetIdentitySnapshot/GetRun", err)
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, run.LegalEntityID, actionRead); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	sum, err := h.identity.GetIdentitySnapshot(r.Context(), tenantID, runID)
	if err != nil {
		h.writeIdentityErr(w, "GetIdentitySnapshot", err)
		return
	}
	writeJSON(w, http.StatusOK, sum)
}
