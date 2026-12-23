package handler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"zoiko.io/intercompany-accounting-svc/internal/domain"
	"zoiko.io/intercompany-accounting-svc/internal/ledger"
	svcmiddleware "zoiko.io/intercompany-accounting-svc/internal/middleware"
)

// TR-05d2 (CTO directive ZS-FIN-CTO-003 Q10, SPEC_DEVIATIONS B17): paired
// intercompany corrections. See internal/domain/tr05d2_correction.go.

// CorrectionStore is the corrections part of the store (migration 000012).
type CorrectionStore interface {
	OpenCorrection(ctx context.Context, c *domain.IntercompanyCorrection, actorID, correlationID string) (*domain.IntercompanyCorrection, bool, error)
	RecordCorrectionLeg(ctx context.Context, correctionID string, leg *domain.CorrectionLeg, actorID, correlationID string) (*domain.IntercompanyCorrection, bool, error)
	GetCorrection(ctx context.Context, id string) (*domain.IntercompanyCorrection, error)
	ListEntryCorrections(ctx context.Context, entryID string) (*domain.EntryCorrections, error)
	ListCorrections(ctx context.Context, legalEntityID, status string) ([]domain.IntercompanyCorrection, bool, error)
}

// actionCorrectEntry opens a correction (checked on the pair's source
// entity) and records a leg (checked on that leg's entity) for a person.
// Registered by access-control-svc migration 000079; who holds it is a role
// design decision. treasury-svc's own workload identity is checked under
// actionTreasuryReturnCorrect instead (TR-05d4b, tr05d4_workload.go).
const actionCorrectEntry = "INTERCOMPANY_ENTRY_CORRECT"

// WithCorrections sets the corrections store. Left nil, the corrections
// endpoints answer 503; cmd/server always sets it.
func (h *Handler) WithCorrections(c CorrectionStore) *Handler {
	h.corrections = c
	return h
}

func (h *Handler) correctionsReady(w http.ResponseWriter) bool {
	if h.corrections == nil {
		writeError(w, http.StatusServiceUnavailable, "corrections_unavailable", "intercompany corrections are not configured")
		return false
	}
	return true
}

// ── POST /v1/intercompany/entries/{id}/corrections ──────────────────────────

// OpenCorrection records a correction of a pair: how much principal it
// corrects on each side, why, and the evidence. It books nothing; each
// entity's correction journal is recorded afterwards as a leg.
func (h *Handler) OpenCorrection(w http.ResponseWriter, r *http.Request) {
	if !h.correctionsReady(w) {
		return
	}
	id := chi.URLParam(r, "id")
	var req domain.OpenCorrectionRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_json", err.Error())
		return
	}
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	if _, err := uuid.Parse(id); err != nil {
		writeError(w, http.StatusNotFound, "entry_not_found", "")
		return
	}
	entry, ok := h.fetchEntry(w, r, id)
	if !ok {
		return
	}
	if !h.authorizeCorrection(w, r, principalID, entry.SourceLegalEntityID, req.CorrectionRef, req.AccountableActorID) {
		return
	}
	c, err := domain.ValidateOpenCorrection(entry, req)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_correction", err.Error())
		return
	}
	c.AccountableActorID, c.CreatedByWorkload = accountableActor(principalID, req.AccountableActorID), callerWorkload(r.Context())
	out, created, err := h.corrections.OpenCorrection(r.Context(), c, principalID, getCorrelationID(r))
	if err != nil {
		h.writeCorrectionErr(w, "failed to open intercompany correction", err)
		return
	}
	status := http.StatusOK
	if created {
		status = http.StatusCreated
	}
	writeJSON(w, status, out)
}

// ── POST /v1/intercompany/corrections/{correction_id}/legs ──────────────────

// RecordCorrectionLeg records one entity's correction journal as its leg,
// after verifying it in general-ledger-svc: it exists, belongs to the leg's
// entity, is FINALIZED, is in the leg's currency, is a linked correction of
// the leg's original journal (TR-05d1), and moves the original's
// intercompany position back by exactly the leg's principal.
func (h *Handler) RecordCorrectionLeg(w http.ResponseWriter, r *http.Request) {
	if !h.correctionsReady(w) {
		return
	}
	correctionID := chi.URLParam(r, "correction_id")
	var req domain.RecordCorrectionLegRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_json", err.Error())
		return
	}
	if err := domain.ValidateLegRequest(req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_correction_leg", err.Error())
		return
	}
	journalUUID, err := uuid.Parse(req.CorrectionJournalID)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_correction_leg", "correction_journal_id must be a UUID")
		return
	}
	journalID := journalUUID.String()
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}

	c, err := h.corrections.GetCorrection(r.Context(), correctionID)
	if err != nil {
		h.writeCorrectionErr(w, "failed to read intercompany correction", err)
		return
	}
	entry, ok := h.fetchEntry(w, r, c.IntercompanyEntryID)
	if !ok {
		return
	}
	legEntity := entry.SourceLegalEntityID
	if req.Leg == domain.LegTarget {
		legEntity = entry.TargetLegalEntityID
	}
	if !h.authorizeCorrection(w, r, principalID, legEntity, c.CorrectionRef, req.AccountableActorID) {
		return
	}

	// A replay is answered before general-ledger-svc is consulted, so a
	// retried leg survives a GL outage.
	if prior := c.Leg(req.Leg); prior != nil {
		if prior.CorrectionJournalID != journalID || prior.EvidenceRef != req.EvidenceRef {
			writeError(w, http.StatusConflict, "correction_leg_conflict", domain.ErrCorrectionLegConflict.Error())
			return
		}
		writeJSON(w, http.StatusOK, c)
		return
	}

	expected, err := c.ExpectedLeg(entry, req.Leg)
	if err != nil {
		h.writeCorrectionErr(w, "failed to resolve correction leg", err)
		return
	}
	if msg, err := h.verifyCorrectionJournal(r.Context(), svcmiddleware.TenantFromContext(r.Context()), journalID, expected); err != nil {
		h.log.Error("general-ledger-svc unavailable for correction leg", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "gl_unavailable", err.Error())
		return
	} else if msg != "" {
		writeError(w, http.StatusUnprocessableEntity, "correction_journal_invalid", msg)
		return
	}

	expected.CorrectionJournalID = journalID
	expected.EvidenceRef = req.EvidenceRef
	expected.AccountableActorID, expected.RecordedByWorkload = accountableActor(principalID, req.AccountableActorID), callerWorkload(r.Context())
	out, created, err := h.corrections.RecordCorrectionLeg(r.Context(), c.CorrectionID, expected, principalID, getCorrelationID(r))
	if err != nil {
		h.writeCorrectionErr(w, "failed to record intercompany correction leg", err)
		return
	}
	status := http.StatusOK
	if created {
		status = http.StatusCreated
	}
	writeJSON(w, status, out)
}

// verifyCorrectionJournal checks journalID in general-ledger-svc as the
// correction of expected's leg. It returns a non-empty message for a journal
// that is not a valid correction, and err only when general-ledger-svc could
// not answer.
func (h *Handler) verifyCorrectionJournal(ctx context.Context, tenantID, journalID string, expected *domain.CorrectionLeg) (string, error) {
	journal, failure, err := h.checkJournal(ctx, tenantID, journalID, journalCheck{
		side:                  expected.Leg + " correction",
		expectedEntityID:      expected.LegalEntityID,
		expectedCurrency:      expected.CurrencyCode,
		expectedCurrencyLabel: expected.Leg + " leg",
		missingMessage:        "correction journal does not exist in general-ledger-svc",
	})
	if err != nil {
		return "", err
	}
	if failure != nil {
		return failure.message, nil
	}
	if journal.CorrectionOfJournalID == nil || !strings.EqualFold(*journal.CorrectionOfJournalID, expected.OriginalJournalID) {
		return fmt.Sprintf("correction_journal_not_linked: journal %s is not a general-ledger correction of the %s leg's original journal %s",
			journalID, expected.Leg, expected.OriginalJournalID), nil
	}
	original, err := h.ledger.GetJournal(ctx, tenantID, expected.OriginalJournalID)
	if errors.Is(err, domain.ErrEntryNotFound) {
		return fmt.Sprintf("original_journal_missing: the %s leg's original journal %s does not exist in general-ledger-svc", expected.Leg, expected.OriginalJournalID), nil
	}
	if err != nil {
		return "", err
	}
	originalNet, _, err := intercompanyNet(original)
	if err != nil {
		return fmt.Sprintf("original_journal_unreadable: %v", err), nil
	}
	correctionNet, found, err := intercompanyNet(journal)
	if err != nil {
		return fmt.Sprintf("correction_journal_unreadable: %v", err), nil
	}
	if !found {
		return "correction_journal_no_intercompany_lines: " + domain.ErrNoIntercompanyLines.Error(), nil
	}
	amount, err := expected.Amount.Rat()
	if err != nil {
		return "", err
	}
	if err := domain.CheckCorrectionMovement(originalNet, correctionNet, amount); err != nil {
		return err.Error(), nil
	}
	return "", nil
}

func intercompanyNet(j *ledger.JournalDetail) (*big.Rat, bool, error) {
	lines := make([]domain.NetLine, 0, len(j.Lines))
	for _, l := range j.Lines {
		lines = append(lines, domain.NetLine{Debit: l.DebitAmount, Credit: l.CreditAmount, Intercompany: l.IsIntercompanyAccount})
	}
	return domain.IntercompanyNet(lines)
}

// ── reads ────────────────────────────────────────────────────────────────────

// ListEntryCorrections answers GET /v1/intercompany/entries/{id}/corrections:
// every correction of the pair, its legs, and the corrected and uncorrected
// principal. Readable by a principal who may view either side of the pair.
func (h *Handler) ListEntryCorrections(w http.ResponseWriter, r *http.Request) {
	if !h.correctionsReady(w) {
		return
	}
	id := chi.URLParam(r, "id")
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	if _, err := uuid.Parse(id); err != nil {
		writeError(w, http.StatusNotFound, "entry_not_found", "")
		return
	}
	entry, ok := h.fetchEntry(w, r, id)
	if !ok {
		return
	}
	if err := h.allowedOnEither(r.Context(), principalID, entry.SourceLegalEntityID, entry.TargetLegalEntityID); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	out, err := h.corrections.ListEntryCorrections(r.Context(), id)
	if err != nil {
		h.writeCorrectionErr(w, "failed to list intercompany corrections", err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// GetCorrection answers GET /v1/intercompany/corrections/{correction_id}.
func (h *Handler) GetCorrection(w http.ResponseWriter, r *http.Request) {
	if !h.correctionsReady(w) {
		return
	}
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	c, err := h.corrections.GetCorrection(r.Context(), chi.URLParam(r, "correction_id"))
	if err != nil {
		h.writeCorrectionErr(w, "failed to read intercompany correction", err)
		return
	}
	if err := h.allowedOnEither(r.Context(), principalID, c.SourceLegalEntityID, c.TargetLegalEntityID); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, c)
}

// ListCorrections answers GET /v1/intercompany/corrections?legal_entity_id=
// &status=INCOMPLETE — the recovery queue of one legal entity: corrections
// of pairs it is either side of, oldest first.
func (h *Handler) ListCorrections(w http.ResponseWriter, r *http.Request) {
	if !h.correctionsReady(w) {
		return
	}
	entity := r.URL.Query().Get("legal_entity_id")
	status := r.URL.Query().Get("status")
	if entity == "" {
		writeError(w, http.StatusBadRequest, "missing_fields", "legal_entity_id is required")
		return
	}
	if status != "" && status != domain.CorrectionStatusIncomplete && status != domain.CorrectionStatusComplete {
		writeError(w, http.StatusBadRequest, "invalid_status", "status must be INCOMPLETE or COMPLETE")
		return
	}
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, entity, actionViewEntry); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	list, truncated, err := h.corrections.ListCorrections(r.Context(), entity, status)
	if err != nil {
		h.writeCorrectionErr(w, "failed to list intercompany corrections", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"corrections": list, "truncated": truncated})
}

// allowedOnEither allows a read when the principal may view either entity;
// an authorization-svc outage is returned as it is (fail closed).
func (h *Handler) allowedOnEither(ctx context.Context, principalID, a, b string) error {
	err := h.authz.CheckAllowed(ctx, principalID, a, actionViewEntry)
	if err == nil || !errors.Is(err, domain.ErrAuthorizationDenied) {
		return err
	}
	return h.authz.CheckAllowed(ctx, principalID, b, actionViewEntry)
}

func (h *Handler) writeCorrectionErr(w http.ResponseWriter, logMsg string, err error) {
	switch {
	case errors.Is(err, domain.ErrEntryNotFound):
		writeError(w, http.StatusNotFound, "entry_not_found", "")
	case errors.Is(err, domain.ErrCorrectionNotFound):
		writeError(w, http.StatusNotFound, "correction_not_found", "")
	case errors.Is(err, domain.ErrCorrectionInvalid):
		writeError(w, http.StatusBadRequest, "invalid_correction", err.Error())
	case errors.Is(err, domain.ErrCorrectionExceedsPrincipal):
		writeError(w, http.StatusUnprocessableEntity, "correction_exceeds_principal", err.Error())
	case errors.Is(err, domain.ErrCorrectionRefConflict):
		writeError(w, http.StatusConflict, "correction_ref_conflict", err.Error())
	case errors.Is(err, domain.ErrCorrectionLegConflict):
		writeError(w, http.StatusConflict, "correction_leg_conflict", err.Error())
	case errors.Is(err, domain.ErrCorrectionJournalInUse):
		writeError(w, http.StatusConflict, "correction_journal_in_use", err.Error())
	case errors.Is(err, domain.ErrCorrectionTargetNotBooked):
		writeError(w, http.StatusConflict, "target_not_booked", err.Error())
	case errors.Is(err, domain.ErrCorrectionPairChanged):
		writeError(w, http.StatusConflict, "pair_changed", err.Error())
	default:
		h.log.Error(logMsg, zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "store_unavailable", err.Error())
	}
}
