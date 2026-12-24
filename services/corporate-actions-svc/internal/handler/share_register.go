package handler

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"zoiko.io/corporate-actions-svc/internal/domain"
	"zoiko.io/corporate-actions-svc/internal/store"
)

// LEG-03 Shareholder / Ownership Register.
const (
	actionShareClassCreate      = "SHARE_CLASS_CREATE"
	actionShareTxnPropose       = "SHARE_TRANSACTION_PROPOSE"
	actionShareTxnApprove       = "SHARE_TRANSACTION_APPROVE"
	actionShareTxnEffect        = "SHARE_TRANSACTION_EFFECT"
	actionShareTxnRegister      = "SHARE_TRANSACTION_REGISTER"
	actionShareRegisterRead     = "SHARE_REGISTER_READ"
	actionOwnershipSnapshotCert = "OWNERSHIP_SNAPSHOT_CERTIFY"
)

// ShareRegisterHandler serves the share register. It reuses the corporate-actions handler's authorisation,
// resolution verification and event publishing, and adds only the register's own store.
type ShareRegisterHandler struct {
	*Handler
	shares store.ShareRegisterStore
}

func NewShareRegister(base *Handler, shares store.ShareRegisterStore) *ShareRegisterHandler {
	return &ShareRegisterHandler{Handler: base, shares: shares}
}

func RegisterShareRegisterRoutes(r chi.Router, h *ShareRegisterHandler) {
	r.Route("/v1/share-classes", func(r chi.Router) {
		r.Post("/", h.CreateShareClass)
		r.Get("/", h.ListShareClasses)
		r.Get("/{id}", h.GetShareClass)
	})
	r.Route("/v1/share-transactions", func(r chi.Router) {
		r.Post("/", h.ProposeShareTransaction)
		r.Get("/", h.ListShareTransactions)
		r.Get("/{id}", h.GetShareTransaction)
		r.With(expectVersion).Post("/{id}/approve", h.ApproveShareTransaction)
		r.With(expectVersion).Post("/{id}/effect", h.EffectShareTransaction)
		r.With(expectVersion).Post("/{id}/register", h.RegisterShareTransaction)
		r.With(expectVersion).Post("/{id}/reverse", h.ReverseShareTransaction)
	})
	r.Get("/v1/cap-table", h.GetCapTable)
	r.Get("/v1/holders/{holder_id}/position", h.GetHolderPosition)
	r.Route("/v1/ownership-snapshots", func(r chi.Router) {
		r.Post("/", h.CertifySnapshot)
		r.Get("/", h.ListSnapshots)
		r.Get("/{id}", h.GetSnapshot)
	})
}

// shareErr maps a register error to a response. Anything unrecognised is a 500 whose detail is logged, not shown.
func (h *ShareRegisterHandler) shareErr(w http.ResponseWriter, err error, what string) {
	if writeVersionConflict(w, err) {
		return
	}
	switch {
	case errors.Is(err, domain.ErrShareClassNotFound), errors.Is(err, domain.ErrShareTxnNotFound),
		errors.Is(err, domain.ErrSnapshotNotFound):
		writeError(w, http.StatusNotFound, err.Error())
	case errors.Is(err, domain.ErrShareClassExists), errors.Is(err, domain.ErrShareTxnWrongStatus),
		errors.Is(err, domain.ErrShareTxnReversed), errors.Is(err, domain.ErrShareClassClosed):
		writeError(w, http.StatusConflict, err.Error())
	case errors.Is(err, domain.ErrSelfApprovalNotAllowed):
		writeError(w, http.StatusForbidden, err.Error())
	case errors.Is(err, domain.ErrShareRegisterInvariant), errors.Is(err, domain.ErrShareRegisterUnreconciled):
		writeError(w, http.StatusUnprocessableEntity, err.Error())
	default:
		h.logger.Error(what, zap.Error(err))
		writeError(w, http.StatusInternalServerError, what)
	}
}

// authorize requires a principal and the named action for the legal entity.
func (h *ShareRegisterHandler) authorize(w http.ResponseWriter, r *http.Request, entityID, action string) (string, bool) {
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return "", false
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, entityID, action); err != nil {
		h.writeAuthzErr(w, err)
		return "", false
	}
	return principalID, true
}

func decodeBody(w http.ResponseWriter, r *http.Request, v interface{}) bool {
	if err := json.NewDecoder(r.Body).Decode(v); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return false
	}
	return true
}

func (h *ShareRegisterHandler) CreateShareClass(w http.ResponseWriter, r *http.Request) {
	var req domain.CreateShareClassRequest
	if !decodeBody(w, r, &req) {
		return
	}
	if req.LegalEntityID == "" || strings.TrimSpace(req.ClassCode) == "" || strings.TrimSpace(req.Name) == "" {
		writeError(w, http.StatusBadRequest, "legal_entity_id, class_code and name are required")
		return
	}
	if req.AuthorizedQuantity <= 0 {
		writeError(w, http.StatusBadRequest, "authorized_quantity must be greater than zero: it is the constitutional authority to issue")
		return
	}
	principalID, ok := h.authorize(w, r, req.LegalEntityID, actionShareClassCreate)
	if !ok {
		return
	}
	c := &domain.ShareClass{
		LegalEntityID: req.LegalEntityID, ClassCode: strings.TrimSpace(req.ClassCode), Name: strings.TrimSpace(req.Name),
		NominalValue: req.NominalValue, Currency: req.Currency, AuthorizedQuantity: req.AuthorizedQuantity,
		VotingRights: req.VotingRights == nil || *req.VotingRights, CreatedBy: principalID,
	}
	ctx := announce(r.Context(), r, principalID, "share_class.created", pickShareClass)
	if err := h.shares.CreateShareClass(ctx, c); err != nil {
		h.shareErr(w, err, "failed to create share class")
		return
	}
	writeJSON(w, http.StatusCreated, c)
}

func (h *ShareRegisterHandler) GetShareClass(w http.ResponseWriter, r *http.Request) {
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	c, err := h.shares.GetShareClass(r.Context(), chi.URLParam(r, "id"))
	if err != nil {
		h.shareErr(w, err, "failed to get share class")
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, c.LegalEntityID, actionShareRegisterRead); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, c)
}

func (h *ShareRegisterHandler) ListShareClasses(w http.ResponseWriter, r *http.Request) {
	entityID := r.URL.Query().Get("legal_entity_id")
	if entityID == "" {
		writeError(w, http.StatusBadRequest, "legal_entity_id is required")
		return
	}
	if _, ok := h.authorize(w, r, entityID, actionShareRegisterRead); !ok {
		return
	}
	classes, err := h.shares.ListShareClasses(r.Context(), entityID)
	if err != nil {
		h.shareErr(w, err, "failed to list share classes")
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"classes": classes, "total": len(classes)})
}

func (h *ShareRegisterHandler) ProposeShareTransaction(w http.ResponseWriter, r *http.Request) {
	var req domain.ProposeShareTransactionRequest
	if !decodeBody(w, r, &req) {
		return
	}
	if err := req.Validate(); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	principalID, ok := h.authorize(w, r, req.LegalEntityID, actionShareTxnPropose)
	if !ok {
		return
	}
	// A resolution_id is a claim of board or shareholder authority: it must be a PASSED resolution of this entity.
	if req.ResolutionID != "" && !h.verifyResolution(w, r, principalID, req.ResolutionID, req.LegalEntityID) {
		return
	}
	t := &domain.ShareTransaction{
		LegalEntityID: req.LegalEntityID, ShareClassID: req.ShareClassID, TxnType: req.TxnType, Quantity: req.Quantity,
		FromHolderID: req.FromHolderID, ToHolderID: req.ToHolderID, EffectiveDate: req.EffectiveDate,
		ResolutionID: req.ResolutionID, ConsiderationRef: req.ConsiderationRef, InstrumentRef: req.InstrumentRef,
		CreatedBy: principalID,
	}
	ctx := announce(r.Context(), r, principalID, "share_transaction.proposed", pickShareTxn)
	if err := h.shares.CreateShareTransaction(ctx, t); err != nil {
		h.shareErr(w, err, "failed to propose share transaction")
		return
	}
	writeJSON(w, http.StatusCreated, t)
}

func (h *ShareRegisterHandler) GetShareTransaction(w http.ResponseWriter, r *http.Request) {
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	t, err := h.shares.GetShareTransaction(r.Context(), chi.URLParam(r, "id"))
	if err != nil {
		h.shareErr(w, err, "failed to get share transaction")
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, t.LegalEntityID, actionShareRegisterRead); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, t)
}

func (h *ShareRegisterHandler) ListShareTransactions(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	entityID := q.Get("legal_entity_id")
	if entityID == "" {
		writeError(w, http.StatusBadRequest, "legal_entity_id is required")
		return
	}
	if _, ok := h.authorize(w, r, entityID, actionShareRegisterRead); !ok {
		return
	}
	limit, _ := strconv.Atoi(q.Get("limit"))
	offset, _ := strconv.Atoi(q.Get("offset"))
	txns, err := h.shares.ListShareTransactions(r.Context(), domain.ShareTransactionFilter{
		LegalEntityID: entityID, ShareClassID: q.Get("share_class_id"), HolderID: q.Get("holder_id"),
		Status: q.Get("status"), TxnType: q.Get("txn_type"),
	}, limit, offset)
	if err != nil {
		h.shareErr(w, err, "failed to list share transactions")
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"transactions": txns, "count": len(txns)})
}

// step runs one lifecycle step: load the transaction, authorise against its legal entity, run it, and publish.
func (h *ShareRegisterHandler) step(w http.ResponseWriter, r *http.Request, action, eventType, failMsg string,
	run func(ctx context.Context, id, principalID string) (*domain.ShareTransaction, error)) {
	id := chi.URLParam(r, "id")
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	existing, err := h.shares.GetShareTransaction(r.Context(), id)
	if err != nil {
		h.shareErr(w, err, "failed to get share transaction")
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, existing.LegalEntityID, action); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	ctx := r.Context()
	if eventType != "" {
		ctx = announce(ctx, r, principalID, eventType, pickShareTxn)
	}
	t, err := run(ctx, id, principalID)
	if err != nil {
		h.shareErr(w, err, failMsg)
		return
	}
	writeJSON(w, http.StatusOK, t)
}

func (h *ShareRegisterHandler) ApproveShareTransaction(w http.ResponseWriter, r *http.Request) {
	h.step(w, r, actionShareTxnApprove, "share_transaction.approved", "failed to approve share transaction",
		func(ctx context.Context, id, p string) (*domain.ShareTransaction, error) {
			return h.shares.ApproveShareTransaction(ctx, id, p)
		})
}

// EffectShareTransaction takes the transaction into effect. The canonical event is named for what changed.
func (h *ShareRegisterHandler) EffectShareTransaction(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	existing, err := h.shares.GetShareTransaction(r.Context(), id)
	if err != nil {
		h.shareErr(w, err, "failed to get share transaction")
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, existing.LegalEntityID, actionShareTxnEffect); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	// The event is named for what took effect, which is known only from the committed transaction. The snapshots it
	// made stale are worked out in the same transaction and announced with it.
	corr := r.Header.Get("X-Correlation-ID")
	ctx := store.WithEvents(r.Context(), func(t *domain.ShareTransaction) []store.EventDraft {
		eventType := map[domain.ShareTxnType]string{
			domain.ShareTxnIssue: "shares.issued", domain.ShareTxnTransfer: "shares.transferred", domain.ShareTxnCancel: "shares.cancelled",
		}[t.TxnType]
		if t.ReversesTxnID != "" {
			eventType = "share_transaction.reversed"
		}
		return []store.EventDraft{{EventType: eventType, AggregateID: t.TxnID, LegalEntityID: t.LegalEntityID,
			ActorID: principalID, CorrelationID: corr, Payload: t}}
	})
	ctx = store.WithEvents(ctx, func(st store.StaleSnapshots) []store.EventDraft {
		var drafts []store.EventDraft
		for _, sn := range st.Snapshots {
			drafts = append(drafts, store.EventDraft{EventType: "ownership_snapshot.invalidated", AggregateID: sn.SnapshotID,
				LegalEntityID: sn.LegalEntityID, ActorID: principalID, CorrelationID: corr, Payload: map[string]interface{}{
					"snapshot_id": sn.SnapshotID, "as_of": sn.AsOf, "caused_by_txn_id": st.Txn.TxnID, "drift": sn.Drift,
				}})
		}
		return drafts
	})
	ctx = store.WithCorrelationID(ctx, corr)
	t, err := h.shares.EffectShareTransaction(ctx, id, principalID)
	if err != nil {
		h.shareErr(w, err, "failed to take share transaction into effect")
		return
	}
	writeJSON(w, http.StatusOK, t)
}

func (h *ShareRegisterHandler) RegisterShareTransaction(w http.ResponseWriter, r *http.Request) {
	var req domain.RegisterShareTransactionRequest
	if !decodeBody(w, r, &req) {
		return
	}
	if strings.TrimSpace(req.RegisterRef) == "" {
		writeError(w, http.StatusBadRequest, "register_ref is required (the register entry or certificate reference)")
		return
	}
	h.step(w, r, actionShareTxnRegister, "share_transaction.registered", "failed to register share transaction",
		func(ctx context.Context, id, p string) (*domain.ShareTransaction, error) {
			return h.shares.RegisterShareTransaction(ctx, id, p, strings.TrimSpace(req.RegisterRef))
		})
}

func (h *ShareRegisterHandler) ReverseShareTransaction(w http.ResponseWriter, r *http.Request) {
	var req domain.ReverseShareTransactionRequest
	if !decodeBody(w, r, &req) {
		return
	}
	if strings.TrimSpace(req.Reason) == "" {
		writeError(w, http.StatusBadRequest, "reason is required: a correction is a reversal, and it must say why")
		return
	}
	id := chi.URLParam(r, "id")
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	existing, err := h.shares.GetShareTransaction(r.Context(), id)
	if err != nil {
		h.shareErr(w, err, "failed to get share transaction")
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, existing.LegalEntityID, actionShareTxnPropose); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	ctx := announce(r.Context(), r, principalID, "share_transaction.reversal_proposed", pickShareTxn)
	rev, err := h.shares.ReverseShareTransaction(ctx, id, principalID, strings.TrimSpace(req.Reason))
	if err != nil {
		h.shareErr(w, err, "failed to file the reversal")
		return
	}
	writeJSON(w, http.StatusCreated, rev)
}

// asOfParam reads as_of, defaulting to today (UTC), and refuses anything that is not a date.
func asOfParam(w http.ResponseWriter, r *http.Request) (string, bool) {
	asOf := r.URL.Query().Get("as_of")
	if asOf == "" {
		return time.Now().UTC().Format("2006-01-02"), true
	}
	if _, err := time.Parse("2006-01-02", asOf); err != nil {
		writeError(w, http.StatusBadRequest, "as_of must be a date (YYYY-MM-DD)")
		return "", false
	}
	return asOf, true
}

func (h *ShareRegisterHandler) GetCapTable(w http.ResponseWriter, r *http.Request) {
	entityID := r.URL.Query().Get("legal_entity_id")
	if entityID == "" {
		writeError(w, http.StatusBadRequest, "legal_entity_id is required")
		return
	}
	asOf, ok := asOfParam(w, r)
	if !ok {
		return
	}
	if _, ok := h.authorize(w, r, entityID, actionShareRegisterRead); !ok {
		return
	}
	ct, err := h.shares.CapTable(r.Context(), entityID, asOf)
	if err != nil {
		h.shareErr(w, err, "failed to build the cap table")
		return
	}
	writeJSON(w, http.StatusOK, ct)
}

// HolderClassPosition is one holder's quantity in one class.
type HolderClassPosition struct {
	ShareClassID string  `json:"share_class_id"`
	ClassCode    string  `json:"class_code"`
	Quantity     int64   `json:"quantity"`
	Percent      float64 `json:"percent"`
}

func (h *ShareRegisterHandler) GetHolderPosition(w http.ResponseWriter, r *http.Request) {
	holderID := chi.URLParam(r, "holder_id")
	entityID := r.URL.Query().Get("legal_entity_id")
	if entityID == "" {
		writeError(w, http.StatusBadRequest, "legal_entity_id is required")
		return
	}
	asOf, ok := asOfParam(w, r)
	if !ok {
		return
	}
	if _, ok := h.authorize(w, r, entityID, actionShareRegisterRead); !ok {
		return
	}
	ct, err := h.shares.CapTable(r.Context(), entityID, asOf)
	if err != nil {
		h.shareErr(w, err, "failed to build the cap table")
		return
	}
	positions := []HolderClassPosition{}
	for _, c := range ct.Classes {
		for _, hp := range c.Holders {
			if hp.HolderID == holderID {
				positions = append(positions, HolderClassPosition{ShareClassID: c.ShareClassID, ClassCode: c.ClassCode,
					Quantity: hp.Quantity, Percent: hp.Percent})
			}
		}
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"holder_id": holderID, "legal_entity_id": entityID, "as_of": asOf, "positions": positions,
		"holder_identity": ct.HolderIdentity,
	})
}

func (h *ShareRegisterHandler) CertifySnapshot(w http.ResponseWriter, r *http.Request) {
	var req domain.CertifySnapshotRequest
	if !decodeBody(w, r, &req) {
		return
	}
	if req.LegalEntityID == "" {
		writeError(w, http.StatusBadRequest, "legal_entity_id is required")
		return
	}
	if req.AsOf == "" {
		req.AsOf = time.Now().UTC().Format("2006-01-02")
	} else if _, err := time.Parse("2006-01-02", req.AsOf); err != nil {
		writeError(w, http.StatusBadRequest, "as_of must be a date (YYYY-MM-DD)")
		return
	}
	principalID, ok := h.authorize(w, r, req.LegalEntityID, actionOwnershipSnapshotCert)
	if !ok {
		return
	}
	ctx := announce(r.Context(), r, principalID, "ownership_snapshot.certified", pickSnapshot)
	snap, err := h.shares.CertifySnapshot(ctx, req.LegalEntityID, req.AsOf, principalID)
	if err != nil {
		h.shareErr(w, err, "failed to certify the ownership snapshot")
		return
	}
	writeJSON(w, http.StatusCreated, snap)
}

func (h *ShareRegisterHandler) GetSnapshot(w http.ResponseWriter, r *http.Request) {
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	snap, err := h.shares.GetSnapshot(r.Context(), chi.URLParam(r, "id"))
	if err != nil {
		h.shareErr(w, err, "failed to get the ownership snapshot")
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, snap.LegalEntityID, actionShareRegisterRead); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, snap)
}

func (h *ShareRegisterHandler) ListSnapshots(w http.ResponseWriter, r *http.Request) {
	entityID := r.URL.Query().Get("legal_entity_id")
	if entityID == "" {
		writeError(w, http.StatusBadRequest, "legal_entity_id is required")
		return
	}
	if _, ok := h.authorize(w, r, entityID, actionShareRegisterRead); !ok {
		return
	}
	snaps, err := h.shares.ListSnapshots(r.Context(), entityID)
	if err != nil {
		h.shareErr(w, err, "failed to list ownership snapshots")
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"snapshots": snaps, "total": len(snaps)})
}
