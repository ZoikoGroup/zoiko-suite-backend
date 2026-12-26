package handler

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"zoiko.io/contract-lifecycle-svc/internal/authz"
	"zoiko.io/contract-lifecycle-svc/internal/clauses"
	"zoiko.io/contract-lifecycle-svc/internal/containment"
	"zoiko.io/contract-lifecycle-svc/internal/boardresolutions"
	"zoiko.io/contract-lifecycle-svc/internal/domain"
	"zoiko.io/contract-lifecycle-svc/internal/evidencemanifest"
	"zoiko.io/contract-lifecycle-svc/internal/governancelog"
	"zoiko.io/contract-lifecycle-svc/internal/jurisdictions"
	"zoiko.io/contract-lifecycle-svc/internal/middleware"
	"zoiko.io/contract-lifecycle-svc/internal/store"
)

// GovernanceLogClient verifies a governance decision was GRANTED before an
// action authorized by it is allowed to proceed. Implementations must fail
// closed, same doctrine as AuthZClient.
type GovernanceLogClient interface {
	VerifyGranted(ctx context.Context, tenantID, decisionID, legalEntityID, actionType string) error
}

// AuthZClient checks whether a principal is permitted to perform an action
// against authorization-svc. Implementations must fail closed: any error
// returned means the caller must refuse the write.
type AuthZClient interface {
	CheckAllowed(ctx context.Context, principalID, legalEntityID, actionType string) error
}

// Action types passed to authorization-svc for each write route.
const (
	actionContractCreate       = "CONTRACT_CREATE"
	actionContractUpdate       = "CONTRACT_UPDATE"
	actionContractSubmitReview = "CONTRACT_SUBMIT_REVIEW"
	actionContractApprove      = "CONTRACT_APPROVE"
	actionContractSendForSig   = "CONTRACT_SEND_FOR_SIGNATURE"
	actionContractRecordExec   = "CONTRACT_RECORD_EXECUTION"
	actionContractAmend        = "CONTRACT_AMEND"
	actionContractRenew        = "CONTRACT_RENEW"
	actionContractTerminate    = "CONTRACT_TERMINATE"
)

// Handler holds all dependencies for the HTTP layer.
type Handler struct {
	store         store.Store
	authz         AuthZClient
	governanceLog GovernanceLogClient
	logger        *zap.Logger

	// contain and guard are Round 2 Q13 emergency containment; a nil guard refuses contained commands (default deny).
	contain *containment.API
	tenantContain *containment.TenantAPI
	guard   containment.Guard

	// signer is the execution gate's signatory-authority check; see
	// WithSignerAuthority. Nil means the gate cannot pass.
	signer             SignerAuthorityClient
	signerRequireLimit bool
	// esign reads whether a signing envelope bound to the contract completed;
	// esignRequired makes that check block execution rather than only report.
	esign         SignatureEvidenceClient
	esignRequired bool
	// obligations reads each contract's obligation position for the commercial
	// register's delivery axis. Nil means not configured.
	obligations ObligationReader
	// purchaseOrders reads the supplier axis of the commercial register. Nil means
	// not configured.
	purchaseOrders PurchaseOrderReader
	// requireVariation refuses direct amendment; see WithRequireApprovedVariation.
	requireVariation bool
	// importScanner is the (unimplemented, unwired) malware scanner for imported instruments. Nil means no scanner is
	// configured: an import reads NOT_CONFIGURED. Either way an import is quarantined and never verified.
	importScanner domain.Scanner
	// jurisdictions answers jurisdiction code checks; nil leaves codes NOT_CHECKED.
	jurisdictions jurisdictions.Checker
	// ext serves the LEG-05 completion routes; nil leaves them unregistered.
	ext store.LifecycleExtStore
	// clauses answers clause checks when a contract is linked to a clause; nil leaves links NOT_CHECKED.
	clauses clauses.Checker
	// manifest answers the sealed-evidence-manifest gate checks (T49 contract execution, T50 matter archive); nil
	// means NOT_CONFIGURED. The required flags make the check block instead of only report.
	manifest                 evidencemanifest.Checker
	manifestRequiredContract bool
	manifestRequiredMatter   bool
	// refs verify template_id, document_vault_id and jurisdiction against the services that own them.
	refs *referenceVerifiers
	// jprofiles reads contract jurisdiction profiles (separate jurisdiction fields and review state); nil means none.
	jprofiles store.JurisdictionProfileStore
	// exec serves execution policies and external execution evidence (Q11); nil leaves the gate NOT_CONFIGURED (blocking).
	exec store.ExecutionStore
	// Q7: signing authority profiles and whether a contract with no covering profile may be executed.
	authority               store.AuthorityStore
	requireAuthorityProfile bool
	hist                    store.HistoricalEvidenceStore
	// D11: board resolutions are verified through board-resolutions-svc; nil = NOT_CONFIGURED. requireVerifiedBoardRes
	// false is shadow mode (recorded, stated reference still accepted).
	boardRes                boardresolutions.Checker
	requireVerifiedBoardRes bool
}

// New creates a new Handler. Events are not published from here: each store
// write emits its event into the transactional outbox in the same
// transaction, and the outbox relay (cmd/server) delivers it.
func New(st store.Store, az AuthZClient, gl GovernanceLogClient, logger *zap.Logger) *Handler {
	return &Handler{store: st, authz: az, governanceLog: gl, logger: logger}
}

// RegisterRoutes mounts all contract lifecycle routes onto the given router.
func RegisterRoutes(r chi.Router, h *Handler) {
	r.Route("/v1/contracts", func(r chi.Router) {
		r.Post("/", h.CreateContract)
		r.Get("/", h.ListContracts)
		r.Get("/summary", h.ContractSummary)
		r.Get("/commercial", h.ListCommercial)
		r.Get("/{id}", h.GetContract)
		r.Get("/{id}/jurisdiction-gate", h.JurisdictionGate)
		r.Put("/{id}", withExpectedVersion(h.UpdateContract))
		r.Post("/{id}/submit-review", withExpectedVersion(h.SubmitReview))
		r.Post("/{id}/approve", withExpectedVersion(h.ApproveContract))
		r.Post("/{id}/send-for-signature", withExpectedVersion(h.SendForSignature))
		r.Post("/{id}/record-execution", withExpectedVersion(h.RecordExecution))
		r.Post("/{id}/amend", withExpectedVersion(h.AmendContract))
		r.Post("/{id}/renew", withExpectedVersion(h.RenewContract))
		r.Post("/{id}/terminate", withExpectedVersion(h.TerminateContract))
		r.Get("/{id}/versions", h.ListContractVersions)

		// Execution gate and the deviations that feed it.
		r.Get("/{id}/execution-readiness", h.ExecutionReadiness)
		r.Post("/{id}/deviations", h.RaiseDeviation)
		r.Get("/{id}/deviations", h.ListDeviations)
		r.Post("/{id}/deviations/{deviation_id}/clear", h.decideDeviation(domain.DeviationDecisionClear))
		r.Post("/{id}/deviations/{deviation_id}/reject", h.decideDeviation(domain.DeviationDecisionReject))
		r.Post("/{id}/deviations/{deviation_id}/withdraw", h.decideDeviation(domain.DeviationDecisionWithdraw))

		// Variations to an effective contract: propose, decide, then apply.
		r.Post("/{id}/variations", h.ProposeVariation)
		r.Get("/{id}/variations", h.ListVariations)
		r.Post("/{id}/variations/{variation_id}/approve", h.decideVariation(domain.VariationDecisionApprove))
		r.Post("/{id}/variations/{variation_id}/reject", h.decideVariation(domain.VariationDecisionReject))
		r.Post("/{id}/variations/{variation_id}/withdraw", h.decideVariation(domain.VariationDecisionWithdraw))
		r.Post("/{id}/variations/{variation_id}/apply", withExpectedVersion(h.ApplyVariation))

		if h.ext != nil {
			registerLifecycleExt(r, h)
		}
		if h.exec != nil {
			registerExecution(r, h)
		}
		if h.hist != nil {
			registerHistoricalEvidence(r, h)
		}
	})
}

// --- Handlers ---

func (h *Handler) CreateContract(w http.ResponseWriter, r *http.Request) {
	tenantID := middleware.GetTenantID(r.Context())

	if strings.HasPrefix(strings.ToLower(r.Header.Get("Content-Type")), "multipart/") {
		writeCoded(w, http.StatusUnsupportedMediaType, CodeImportFileUnsupported,
			"file upload is not supported; upload the instrument to the document vault and import it by reference")
		return
	}
	var req domain.CreateContractRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if req.Title == "" || req.CounterpartyID == "" || req.EffectiveFrom == "" {
		writeError(w, http.StatusBadRequest, "title, counterparty_id, and effective_from are required")
		return
	}

	jurisdiction, err := domain.NormalizeJurisdiction(req.Jurisdiction)
	if err != nil {
		writeCoded(w, http.StatusUnprocessableEntity, "invalid_jurisdiction", err.Error())
		return
	}
	req.Jurisdiction = jurisdiction
	profile, perr := profileFromCreate(&req)
	if writeJurisdictionFieldErr(w, perr) {
		return
	}
	if profile.Provenance == domain.ProvenanceImportedUnverified {
		profile.ScanStatus = h.importScanStatus()
	}
	if err := domain.ValidateRenewalNotice(req.RenewalNoticeDays); err != nil {
		writeCoded(w, http.StatusBadRequest, "invalid_renewal_notice_days", err.Error())
		return
	}

	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	if !requireActor(w, principalID, req.CreatedBy) {
		return
	}
	// S1: importing an externally executed instrument is its own permission, CONTRACT_IMPORT, not CONTRACT_CREATE.
	createAction := actionContractCreate
	if req.ImportedExecutedInstrument {
		createAction = actionContractImport
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, req.LegalEntityID, createAction); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	// L23: an import by source reference is authorized against, and verified in, the document vault (never fetched).
	if req.ImportedExecutedInstrument && !h.verifyImportSource(w, r, principalID, &req) {
		return
	}

	// References are checked against the services that own them: a template or jurisdiction that service says does
	// not exist is refused; one it cannot answer for is recorded NOT_CHECKED.
	refChecks := []*domain.ReferenceCheck{
		h.checkTemplateRef(r.Context(), principalID, req.TemplateID),
		h.checkJurisdictionRef(r.Context(), principalID, req.Jurisdiction),
	}
	if refuseMismatch(w, refChecks) {
		return
	}

	c := &domain.Contract{
		TenantID:         tenantID,
		LegalEntityID:    req.LegalEntityID,
		ContractType:     req.ContractType,
		Title:            req.Title,
		Description:      req.Description,
		CounterpartyID:   req.CounterpartyID,
		CounterpartyName: req.CounterpartyName,
		EffectiveFrom:    req.EffectiveFrom,
		EffectiveTo:      req.EffectiveTo,
		Currency:         req.Currency,
		TotalValue:       req.TotalValue,
		CreatedBy:        principalID,

		Jurisdiction:      req.Jurisdiction,
		TemplateID:        req.TemplateID,
		AutoRenew:         req.AutoRenew,
		RenewalNoticeDays: req.RenewalNoticeDays,
		JurisdictionProfile: profile,
	}

	if err := h.store.CreateContract(r.Context(), c, auditOf(r, principalID)); err != nil {
		h.writeLifecycleErr(w, "failed to create contract", err)
		return
	}
	h.recordReferenceChecks(r.Context(), c, refChecks, auditOf(r, principalID))
	c.JurisdictionProfile.WithWarning(c.Jurisdiction)

	writeJSON(w, http.StatusCreated, c)
}

func (h *Handler) GetContract(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.requirePrincipal(w, r); !ok {
		return
	}
	id := chi.URLParam(r, "id")
	c, err := h.store.GetContract(r.Context(), id)
	if err != nil {
		h.writeLifecycleErr(w, "failed to get contract", err)
		return
	}
	h.attachReferenceChecks(r.Context(), c)
	h.attachJurisdiction(r.Context(), c)
	h.attachExecution(r, c)
	writeJSON(w, http.StatusOK, c)
}

func (h *Handler) UpdateContract(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")

	existing, err := h.store.GetContract(r.Context(), id)
	if err != nil {
		h.writeLifecycleErr(w, "failed to fetch contract", err)
		return
	}
	if existing.Status != domain.ContractStatusDraft && existing.Status != domain.ContractStatusReview {
		writeError(w, http.StatusConflict, "only DRAFT or REVIEW contracts can be updated")
		return
	}

	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, existing.LegalEntityID, actionContractUpdate); err != nil {
		h.writeAuthzErr(w, err)
		return
	}

	var req domain.UpdateContractRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if !requireActor(w, principalID, req.UpdatedBy) {
		return
	}

	// Only a reference this request changes is checked again.
	var refChecks []*domain.ReferenceCheck
	if req.Title != "" {
		existing.Title = req.Title
	}
	if req.Description != "" {
		existing.Description = req.Description
	}
	if req.CounterpartyName != "" {
		existing.CounterpartyName = req.CounterpartyName
	}
	if req.EffectiveTo != nil {
		existing.EffectiveTo = req.EffectiveTo
	}
	if req.Currency != "" {
		existing.Currency = req.Currency
	}
	if req.TotalValue > 0 {
		existing.TotalValue = req.TotalValue
	}
	if req.Jurisdiction != "" {
		j, err := domain.NormalizeJurisdiction(req.Jurisdiction)
		if err != nil {
			writeCoded(w, http.StatusUnprocessableEntity, "invalid_jurisdiction", err.Error())
			return
		}
		existing.Jurisdiction = j
		refChecks = append(refChecks, h.checkJurisdictionRef(r.Context(), principalID, j))
	}
	if req.TemplateID != "" {
		existing.TemplateID = req.TemplateID
		refChecks = append(refChecks, h.checkTemplateRef(r.Context(), principalID, req.TemplateID))
	}
	if req.AutoRenew != nil {
		existing.AutoRenew = *req.AutoRenew
	}
	if req.RenewalNoticeDays != nil {
		if err := domain.ValidateRenewalNotice(req.RenewalNoticeDays); err != nil {
			writeCoded(w, http.StatusBadRequest, "invalid_renewal_notice_days", err.Error())
			return
		}
		existing.RenewalNoticeDays = req.RenewalNoticeDays
	}

	if refuseMismatch(w, refChecks) {
		return
	}
	if h.jprofiles != nil {
		profile, perr := patchProfile(h.profileOf(r.Context(), existing.ContractID), &req, existing.Jurisdiction)
		if writeJurisdictionFieldErr(w, perr) {
			return
		}
		existing.JurisdictionProfile = profile
	}
	if err := h.store.UpdateContract(r.Context(), existing, req.ChangeSummary, auditOf(r, principalID)); err != nil {
		h.writeLifecycleErr(w, "failed to update contract", err)
		return
	}
	h.recordReferenceChecks(r.Context(), existing, refChecks, auditOf(r, principalID))
	h.attachJurisdiction(r.Context(), existing)

	writeJSON(w, http.StatusOK, existing)
}

func (h *Handler) SubmitReview(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")

	existing, err := h.store.GetContract(r.Context(), id)
	if err != nil {
		h.writeLifecycleErr(w, "failed to fetch contract", err)
		return
	}

	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, existing.LegalEntityID, actionContractSubmitReview); err != nil {
		h.writeAuthzErr(w, err)
		return
	}

	c, err := h.store.SubmitReview(r.Context(), id, auditOf(r, principalID))
	if err != nil {
		h.writeLifecycleErr(w, "failed to submit contract for review", err)
		return
	}
	writeJSON(w, http.StatusOK, c)
}

// ApproveContract moves REVIEW -> APPROVED, the point past which the
// version is immutable (LEG-05 §7.1). Segregation of Duties
// (docs/original_doc/zoiko_suite_doc1.txt §12.3, and LEG-05's own
// "self-approval blocked" requirement): the principal who submitted the
// contract for review may not be the one who approves it.
func (h *Handler) ApproveContract(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	tenantID := middleware.GetTenantID(r.Context())

	var req domain.ApproveContractRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if req.GovernanceDecisionID == "" {
		writeError(w, http.StatusBadRequest, domain.ErrGovernanceDecisionRequired.Error())
		return
	}

	existing, err := h.store.GetContract(r.Context(), id)
	if err != nil {
		h.writeLifecycleErr(w, "failed to fetch contract", err)
		return
	}

	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	if !requireActor(w, principalID, req.ApprovedBy) {
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, existing.LegalEntityID, actionContractApprove); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	if existing.SubmittedBy != nil && *existing.SubmittedBy == principalID {
		writeError(w, http.StatusForbidden, domain.ErrSelfApprovalNotAllowed.Error())
		return
	}
	if h.rulesDependencyDown(w, r, existing, principalID) {
		return
	}

	// A contract must not go APPROVED on reviewer say-so alone — verify the
	// governance decision the caller cites was actually GRANTED for this
	// legal entity and this action, not just that some decision ID exists.
	if err := h.governanceLog.VerifyGranted(r.Context(), tenantID, req.GovernanceDecisionID, existing.LegalEntityID, actionContractApprove); err != nil {
		h.writeGovernanceLogErr(w, err)
		return
	}

	hash, err := domain.NormalizeDocumentHash(req.DocumentHash)
	if err != nil {
		writeCoded(w, http.StatusBadRequest, "invalid_document_hash", err.Error())
		return
	}
	if hash != "" && req.DocumentVaultID == "" {
		writeCoded(w, http.StatusBadRequest, "document_hash_needs_vault", domain.ErrDocumentHashNeedsVault.Error())
		return
	}
	vaultCheck := h.checkVaultRef(r.Context(), principalID, r.Header.Get("X-Correlation-ID"), req.DocumentVaultID, hash)
	if refuseMismatch(w, []*domain.ReferenceCheck{vaultCheck}) {
		return
	}
	var c *domain.Contract
	if h.ext != nil {
		c, err = h.ext.ApproveContractSealed(r.Context(), id, req.GovernanceDecisionID, req.DocumentVaultID, hash, auditOf(r, principalID))
	} else if hash != "" || req.DocumentVaultID != "" {
		writeCoded(w, http.StatusNotImplemented, "sealing_unavailable", "sealing the document digest at approval is not available")
		return
	} else {
		c, err = h.store.ApproveContract(r.Context(), id, req.GovernanceDecisionID, auditOf(r, principalID))
	}
	if err != nil {
		h.writeLifecycleErr(w, "failed to approve contract", err)
		return
	}
	h.recordReferenceChecks(r.Context(), c, []*domain.ReferenceCheck{vaultCheck}, auditOf(r, principalID))
	writeJSON(w, http.StatusOK, c)
}

func (h *Handler) SendForSignature(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")

	existing, err := h.store.GetContract(r.Context(), id)
	if err != nil {
		h.writeLifecycleErr(w, "failed to fetch contract", err)
		return
	}

	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, existing.LegalEntityID, actionContractSendForSig); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	if h.contained(w, r, existing.LegalEntityID, containment.ClassSignatureDispatch) {
		return
	}
	if h.rulesDependencyDown(w, r, existing, principalID) {
		return
	}

	c, err := h.store.SendForSignature(r.Context(), id, auditOf(r, principalID))
	if err != nil {
		h.writeLifecycleErr(w, "failed to send contract for signature", err)
		return
	}
	writeJSON(w, http.StatusOK, c)
}

func (h *Handler) RecordExecution(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")

	var req domain.RecordExecutionRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if req.SignedBy == "" {
		writeError(w, http.StatusBadRequest, "signed_by is required")
		return
	}
	if req.SignatoryPrincipalID == "" {
		writeCoded(w, http.StatusBadRequest, "signatory_required",
			"signatory_principal_id is required: execution is refused without a named signatory whose authority can be checked")
		return
	}

	hash, err := domain.NormalizeDocumentHash(req.DocumentHash)
	if err != nil {
		writeCoded(w, http.StatusBadRequest, "invalid_document_hash", err.Error())
		return
	}
	if hash != "" && (req.DocumentVaultID == nil || *req.DocumentVaultID == "") {
		writeCoded(w, http.StatusBadRequest, "document_hash_needs_vault", domain.ErrDocumentHashNeedsVault.Error())
		return
	}
	req.DocumentHash = hash

	existing, err := h.store.GetContract(r.Context(), id)
	if err != nil {
		h.writeLifecycleErr(w, "failed to fetch contract", err)
		return
	}

	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, existing.LegalEntityID, actionContractRecordExec); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	if h.contained(w, r, existing.LegalEntityID, containment.ClassExecutionCertification) {
		return
	}
	if h.rulesDependencyDown(w, r, existing, principalID) {
		return
	}

	// Wrong status and unsent signature keep their own 409s; the gate then
	// judges deviations and signing authority.
	if existing.Status != domain.ContractStatusApproved {
		h.writeLifecycleErr(w, "failed to record contract execution", domain.ErrWrongLifecycleStatus)
		return
	}
	if existing.SignatureStatus != domain.SignatureStatusSent && existing.SignatureStatus != domain.SignatureStatusPartiallySigned {
		h.writeLifecycleErr(w, "failed to record contract execution", domain.ErrSignatureNotSent)
		return
	}
	if gate := h.evaluateGate(r.Context(), existing, gateInput{
		Signatory: req.SignatoryPrincipalID, DocumentHash: req.DocumentHash, Principal: principalID,
		Correlation: r.Header.Get("X-Correlation-ID"),
	}); !gate.Ready {
		writeGateRefusal(w, gate)
		return
	}

	var vaultRef string
	if req.DocumentVaultID != nil {
		vaultRef = *req.DocumentVaultID
	}
	vaultCheck := h.checkVaultRef(r.Context(), principalID, r.Header.Get("X-Correlation-ID"), vaultRef, req.DocumentHash)
	if refuseMismatch(w, []*domain.ReferenceCheck{vaultCheck}) {
		return
	}

	c, err := h.store.RecordExecution(r.Context(), id, &req, auditOf(r, principalID))
	if err != nil {
		h.writeLifecycleErr(w, "failed to record contract execution", err)
		return
	}
	h.recordReferenceChecks(r.Context(), c, []*domain.ReferenceCheck{vaultCheck}, auditOf(r, principalID))
	writeJSON(w, http.StatusOK, c)
}

func (h *Handler) AmendContract(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")

	var req domain.AmendContractRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}

	existing, err := h.store.GetContract(r.Context(), id)
	if err != nil {
		h.writeLifecycleErr(w, "failed to fetch contract", err)
		return
	}

	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	if !requireActor(w, principalID, req.AmendedBy) {
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, existing.LegalEntityID, actionContractAmend); err != nil {
		h.writeAuthzErr(w, err)
		return
	}

	if h.requireVariation {
		writeCoded(w, http.StatusUnprocessableEntity, "variation_required", domain.ErrDirectAmendRefused.Error())
		return
	}
	req.AmendedBy = principalID
	c, err := h.store.AmendContract(r.Context(), id, &req, auditOf(r, principalID))
	if err != nil {
		h.writeLifecycleErr(w, "failed to amend contract", err)
		return
	}
	writeJSON(w, http.StatusOK, c)
}

func (h *Handler) RenewContract(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")

	var req domain.RenewContractRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if req.NewEffectiveTo == "" {
		writeError(w, http.StatusBadRequest, "new_effective_to is required (YYYY-MM-DD)")
		return
	}

	existing, err := h.store.GetContract(r.Context(), id)
	if err != nil {
		h.writeLifecycleErr(w, "failed to fetch contract", err)
		return
	}

	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	if !requireActor(w, principalID, req.RenewedBy) {
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, existing.LegalEntityID, actionContractRenew); err != nil {
		h.writeAuthzErr(w, err)
		return
	}

	req.RenewedBy = principalID
	c, err := h.store.RenewContract(r.Context(), id, &req, auditOf(r, principalID))
	if err != nil {
		h.writeLifecycleErr(w, "failed to renew contract", err)
		return
	}
	writeJSON(w, http.StatusOK, c)
}

func (h *Handler) TerminateContract(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")

	var req domain.TerminateContractRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}

	existing, err := h.store.GetContract(r.Context(), id)
	if err != nil {
		h.writeLifecycleErr(w, "failed to fetch contract", err)
		return
	}

	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	if !requireActor(w, principalID, req.TerminatedBy) {
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, existing.LegalEntityID, actionContractTerminate); err != nil {
		h.writeAuthzErr(w, err)
		return
	}

	req.TerminatedBy = principalID
	c, err := h.store.TerminateContract(r.Context(), id, &req, auditOf(r, principalID))
	if err != nil {
		h.writeLifecycleErr(w, "failed to terminate contract", err)
		return
	}

	writeJSON(w, http.StatusOK, c)
}

func (h *Handler) ListContractVersions(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.requirePrincipal(w, r); !ok {
		return
	}
	id := chi.URLParam(r, "id")
	versions, err := h.store.ListContractVersions(r.Context(), id)
	if err != nil {
		h.writeLifecycleErr(w, "failed to list contract versions", err)
		return
	}
	if versions == nil {
		versions = []domain.ContractVersion{}
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"versions": versions, "total": len(versions)})
}

// --- Helpers ---

// requirePrincipal extracts the calling principal from the X-Principal-Id
// header. If it is missing, it writes a 401 response and returns ok=false.
func (h *Handler) requirePrincipal(w http.ResponseWriter, r *http.Request) (string, bool) {
	principalID := r.Header.Get("X-Principal-Id")
	if principalID == "" {
		writeError(w, http.StatusUnauthorized, "X-Principal-Id header is required")
		return "", false
	}
	return principalID, true
}

// requireActor applies the platform actor rule to a request-body actor field
// (created_by, amended_by, terminated_by, …): the actor of a write is the
// authenticated X-Principal-Id. An absent body value is filled from the
// principal by the caller; a present value that names someone else is refused
// 403 actor_mismatch rather than silently recorded or silently overridden.
func requireActor(w http.ResponseWriter, principalID, bodyActor string) bool {
	if bodyActor != "" && bodyActor != principalID {
		writeCoded(w, http.StatusForbidden, "actor_mismatch", domain.ErrActorMismatch.Error())
		return false
	}
	return true
}

// auditOf is the write attribution handed to the store: the principal, and
// the request's correlation id for the outbox event.
func auditOf(r *http.Request, principalID string) store.Audit {
	return store.Audit{ActorID: principalID, CorrelationID: r.Header.Get("X-Correlation-ID")}
}

// writeAuthzErr writes the appropriate HTTP response for an authz.CheckAllowed
// error. Denials map to 403; anything else (including authz-svc being
// unavailable) fails closed and maps to 503.
func (h *Handler) writeAuthzErr(w http.ResponseWriter, err error) {
	if errors.Is(err, authz.ErrAuthorizationDenied) {
		writeError(w, http.StatusForbidden, "not authorized to perform this action")
		return
	}
	writeError(w, http.StatusServiceUnavailable, "authorization service unavailable")
}

// writeLifecycleErr maps a store lifecycle-transition failure to the status
// it deserves, shared by every command that advances status.
func (h *Handler) writeLifecycleErr(w http.ResponseWriter, what string, err error) {
	if writeVersionConflict(w, err) {
		return
	}
	if writeJurisdictionBlock(w, err) {
		return
	}
	if writeExecutionErr(w, err) {
		return
	}
	switch {
	case errors.Is(err, domain.ErrTenantMissing):
		writeError(w, http.StatusUnauthorized, "tenant scope missing")
	case errors.Is(err, domain.ErrContractNotFound):
		writeError(w, http.StatusNotFound, "contract not found")
	case errors.Is(err, domain.ErrContractTerminated):
		writeError(w, http.StatusConflict, "contract is already terminated")
	case errors.Is(err, domain.ErrWrongLifecycleStatus):
		writeError(w, http.StatusConflict, domain.ErrWrongLifecycleStatus.Error())
	case errors.Is(err, domain.ErrSelfApprovalNotAllowed):
		writeError(w, http.StatusForbidden, domain.ErrSelfApprovalNotAllowed.Error())
	case errors.Is(err, domain.ErrSignatureNotSent):
		writeError(w, http.StatusConflict, domain.ErrSignatureNotSent.Error())
	case errors.Is(err, domain.ErrDeviationsUncleared):
		writeCoded(w, http.StatusUnprocessableEntity, "execution_blocked", domain.ErrDeviationsUncleared.Error())
	case errors.Is(err, domain.ErrDeviationNotFound):
		writeError(w, http.StatusNotFound, domain.ErrDeviationNotFound.Error())
	case errors.Is(err, domain.ErrDeviationNotDecidable), errors.Is(err, domain.ErrDeviationContractStatus):
		writeError(w, http.StatusConflict, err.Error())
	case errors.Is(err, domain.ErrDeviationSelfDecision), errors.Is(err, domain.ErrDeviationWithdrawNotRaiser):
		writeError(w, http.StatusForbidden, err.Error())
	case errors.Is(err, domain.ErrVariationNotFound):
		writeError(w, http.StatusNotFound, domain.ErrVariationNotFound.Error())
	case errors.Is(err, domain.ErrVariationNotDecidable), errors.Is(err, domain.ErrVariationContractStatus), errors.Is(err, domain.ErrVariationStale):
		writeError(w, http.StatusConflict, err.Error())
	case errors.Is(err, domain.ErrVariationSelfDecision), errors.Is(err, domain.ErrVariationWithdrawNotProposer):
		writeError(w, http.StatusForbidden, err.Error())
	default:
		if writeExtErr(w, err) {
			return
		}
		h.logger.Error(what, zap.Error(err))
		writeError(w, http.StatusInternalServerError, what)
	}
}

func (h *Handler) writeGovernanceLogErr(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, governancelog.ErrDecisionNotFound):
		writeError(w, http.StatusBadRequest, "governance_decision_id not found for this tenant")
	case errors.Is(err, governancelog.ErrDecisionNotGranted):
		writeError(w, http.StatusForbidden, "governance decision was not granted for this activation")
	default:
		writeError(w, http.StatusServiceUnavailable, "governance decision log unavailable")
	}
}

func writeJSON(w http.ResponseWriter, status int, v interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

// writeCoded is writeError plus a stable machine-readable code.
func writeCoded(w http.ResponseWriter, status int, code, msg string) {
	writeJSON(w, status, map[string]string{"error": msg, "code": code})
}
