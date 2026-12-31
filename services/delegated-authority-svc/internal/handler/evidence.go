package handler

// Evidence reads (29 Dec 2026). This service recorded three kinds of fact it
// never let anyone read: every transition of a grant (delegation_history),
// every refused attempt to grant or widen authority (refused_escalations), and
// the register in figures. Doc 04 §6.3 — "access decisions are evidence and
// must not be ephemeral", "denials are as important as grants" — and §22
// ("history replayable") ask for all three to be readable.
//
// Scope follows GET /v1/delegations exactly: with legal_entity_id the caller
// needs DELEGATION_VIEW on that entity; without it the answer is the caller's
// own involvement, and naming somebody else is refused rather than narrowed.

import (
	"encoding/base64"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"zoiko.io/delegated-authority-svc/internal/domain"
	"zoiko.io/delegated-authority-svc/internal/telemetry"
)

// readScope authorizes an evidence read. It returns the entity (entity scope)
// or the caller (self scope); exactly one is non-empty when ok.
func (h *Handler) readScope(w http.ResponseWriter, r *http.Request, principalID string, named ...string) (entity, self string, ok bool) {
	entity = r.URL.Query().Get("legal_entity_id")
	if entity != "" {
		if err := h.checkAllowed(r.Context(), principalID, entity, actionDelegationView); err != nil {
			h.writeAuthzErr(w, r, err)
			return "", "", false
		}
		h.countRead(telemetry.ReadScopeEntity)
		return entity, "", true
	}
	for _, p := range named {
		if p != "" && p != principalID {
			writeError(w, r, http.StatusForbidden, "forbidden",
				"reading another principal's delegation evidence requires legal_entity_id and DELEGATION_VIEW on it")
			return "", "", false
		}
	}
	h.countRead(telemetry.ReadScopeSelf)
	return "", principalID, true
}

// cursorLimit reads ?limit (1..500, default 100) and refuses ?offset: these
// reads page by cursor only.
func cursorLimit(w http.ResponseWriter, r *http.Request) (int, bool) {
	if r.URL.Query().Get("offset") != "" {
		writeError(w, r, http.StatusBadRequest, "invalid_paging", "this read pages by cursor; offset is not supported")
		return 0, false
	}
	limit, _, ok := parsePaging(w, r)
	return limit, ok
}

// setNext writes X-Next-Cursor and Link rel=next when a page came back full.
func setNext(w http.ResponseWriter, r *http.Request, full bool, next string) {
	if !full || next == "" {
		return
	}
	q := r.URL.Query()
	q.Set("cursor", next)
	w.Header().Set("X-Next-Cursor", next)
	w.Header().Set("Link", "<"+r.URL.Path+"?"+q.Encode()+`>; rel="next"`)
}

func encodeHistoryCursor(id int64) string {
	return base64.RawURLEncoding.EncodeToString([]byte("h:" + strconv.FormatInt(id, 10)))
}

func decodeHistoryCursor(c string) (int64, bool) {
	raw, err := base64.RawURLEncoding.DecodeString(c)
	if err != nil {
		return 0, false
	}
	v, ok := strings.CutPrefix(string(raw), "h:")
	if !ok {
		return 0, false
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil || n <= 0 {
		return 0, false
	}
	return n, true
}

// ── GET /v1/delegations/{delegation_id}/history ──────────────────────────────

// GetDelegationHistory answers every transition of one grant, oldest first:
// proposed / activated / suspended / resumed / extended / revoked / expired,
// each with its version, window, actor and reason. Read like the grant
// itself: a party to it, or DELEGATION_VIEW on its entity; anyone else is
// answered 404, exactly as for an id that does not exist.
func (h *Handler) GetDelegationHistory(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.requireTenant(w, r); !ok {
		return
	}
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	h.sweepExpired(r.Context())
	d, err := h.store.GetDelegation(r.Context(), chi.URLParam(r, "delegation_id"))
	if err != nil {
		h.writeStoreErr(w, r, err)
		return
	}
	if principalID != d.DelegatorPrincipalID && principalID != d.DelegatePrincipalID && principalID != d.CreatedByPrincipalID {
		if err := h.checkAllowed(r.Context(), principalID, d.LegalEntityID, actionDelegationView); err != nil {
			if errors.Is(err, domain.ErrAuthorizationDenied) {
				writeError(w, r, http.StatusNotFound, "not_found", string(domain.ErrDelegationNotFound))
				return
			}
			h.writeAuthzErr(w, r, err)
			return
		}
		h.countRead(telemetry.ReadScopeEntity)
	} else {
		h.countRead(telemetry.ReadScopeSelf)
	}
	list, err := h.store.ListHistory(r.Context(), domain.HistoryFilter{DelegationID: d.DelegationID})
	if err != nil {
		h.writeStoreErr(w, r, err)
		return
	}
	if list == nil {
		list = []domain.HistoryEntry{}
	}
	writeJSONWithETag(w, http.StatusOK, list, d.Version)
}

// ── GET /v1/delegations/history ──────────────────────────────────────────────

// ListHistory is the register's event log, newest first: every transition on
// an entity's grants (DELEGATION_VIEW), or on the caller's own. ?transition
// narrows to one kind; keyset paging by ?cursor.
func (h *Handler) ListHistory(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.requireTenant(w, r); !ok {
		return
	}
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	f := domain.HistoryFilter{Transition: strings.ToUpper(r.URL.Query().Get("transition"))}
	if f.Transition != "" && !slices.Contains(domain.HistoryTransitions, f.Transition) {
		writeError(w, r, http.StatusBadRequest, "unknown_transition",
			"transition must be one of "+strings.Join(domain.HistoryTransitions, ", "))
		return
	}
	limit, ok := cursorLimit(w, r)
	if !ok {
		return
	}
	f.Limit = limit
	if c := r.URL.Query().Get("cursor"); c != "" {
		id, ok := decodeHistoryCursor(c)
		if !ok {
			writeError(w, r, http.StatusBadRequest, "invalid_cursor", "cursor must be a next cursor this endpoint returned")
			return
		}
		f.AfterHistoryID = id
	}
	entity, self, ok := h.readScope(w, r, principalID)
	if !ok {
		return
	}
	f.LegalEntityID, f.SelfPrincipalID = entity, self
	h.sweepExpired(r.Context())
	list, err := h.store.ListHistory(r.Context(), f)
	if err != nil {
		h.writeStoreErr(w, r, err)
		return
	}
	if list == nil {
		list = []domain.HistoryEntry{}
	}
	next := ""
	if len(list) > 0 {
		next = encodeHistoryCursor(list[len(list)-1].HistoryID)
	}
	setNext(w, r, len(list) == f.Limit, next)
	writeJSON(w, http.StatusOK, list)
}

// ── GET /v1/delegations/refusals ─────────────────────────────────────────────

// ListRefusals answers the refused attempts to grant or widen authority:
// self-dealing, delegator mismatch, a delegator who lacks the authority or
// its limit, SoD and overlap conflicts, unsegregated approvals. Entity scope
// needs DELEGATION_VIEW; self scope is the caller's own attempts plus those
// that named the caller as delegator — someone trying to move their authority.
func (h *Handler) ListRefusals(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.requireTenant(w, r); !ok {
		return
	}
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	q := r.URL.Query()
	f := domain.RefusedEscalationFilter{
		RefusalReason:        q.Get("refusal_reason"),
		CallerPrincipalID:    q.Get("caller_principal_id"),
		DelegatorPrincipalID: q.Get("delegator_principal_id"),
		DelegatePrincipalID:  q.Get("delegate_principal_id"),
	}
	if f.RefusalReason != "" && !slices.Contains(domain.RefusalReasons, f.RefusalReason) {
		writeError(w, r, http.StatusBadRequest, "unknown_reason",
			"refusal_reason must be one of "+strings.Join(domain.RefusalReasons, ", "))
		return
	}
	limit, ok := cursorLimit(w, r)
	if !ok {
		return
	}
	f.Limit = limit
	if c := q.Get("cursor"); c != "" {
		at, id, ok := decodeCursor(c)
		if !ok {
			writeError(w, r, http.StatusBadRequest, "invalid_cursor", "cursor must be a next cursor this endpoint returned")
			return
		}
		f.AfterRefusedAt, f.AfterID = &at, id
	}
	entity, self, ok := h.readScope(w, r, principalID, f.CallerPrincipalID, f.DelegatorPrincipalID, f.DelegatePrincipalID)
	if !ok {
		return
	}
	f.LegalEntityID, f.SelfPrincipalID = entity, self
	list, err := h.store.ListRefusals(r.Context(), f)
	if err != nil {
		h.writeStoreErr(w, r, err)
		return
	}
	if list == nil {
		list = []domain.RefusedEscalation{}
	}
	next := ""
	if len(list) > 0 {
		last := list[len(list)-1]
		next = encodeCursor(last.RefusedAt, last.RefusedID)
	}
	setNext(w, r, len(list) == f.Limit, next)
	writeJSON(w, http.StatusOK, list)
}

// ── GET /v1/delegations/summary ──────────────────────────────────────────────

// GetSummary counts the register in scope: by stored status; in force,
// scheduled and expiring soon by window; awaiting approval; live on-behalf
// and capped grants; live grants per action; refusals over 30 days.
// ?expiring_within_days (1..90, default 7) sets the "expiring soon" horizon.
func (h *Handler) GetSummary(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.requireTenant(w, r); !ok {
		return
	}
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	days := 7
	if v := r.URL.Query().Get("expiring_within_days"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > 90 {
			writeError(w, r, http.StatusBadRequest, "invalid_horizon", "expiring_within_days must be between 1 and 90")
			return
		}
		days = n
	}
	entity, self, ok := h.readScope(w, r, principalID)
	if !ok {
		return
	}
	h.sweepExpired(r.Context())
	sum, err := h.store.Summary(r.Context(), domain.SummaryFilter{LegalEntityID: entity, SelfPrincipalID: self,
		ExpiringWithin: time.Duration(days) * 24 * time.Hour})
	if err != nil {
		h.writeStoreErr(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, sum)
}
