package handler

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"zoiko.io/board-resolutions-svc/internal/authz"
	"zoiko.io/board-resolutions-svc/internal/containment"
	"zoiko.io/board-resolutions-svc/internal/domain"
	"zoiko.io/board-resolutions-svc/internal/events"
	"zoiko.io/board-resolutions-svc/internal/evidencereq"
	"zoiko.io/board-resolutions-svc/internal/middleware"
	"zoiko.io/board-resolutions-svc/internal/store"
)

// AuthZClient is the subset of authz.Client the handler depends on. Defined as an
// interface here so tests can supply a stub.
type AuthZClient interface {
	CheckAllowed(ctx context.Context, principalID, legalEntityID, actionType string) error
}

// EvidenceReqClient verifies evidence sufficiency before a resolution may be
// passed. Implementations must fail closed, same doctrine as AuthZClient.
type EvidenceReqClient interface {
	EvaluateSufficient(ctx context.Context, tenantID, legalEntityID, domainCode, actionType, correlationID, principalID string, artifacts []evidencereq.Artifact) error
}

const (
	actionMeetingCreate       = "MEETING_CREATE"
	actionResolutionCreate    = "RESOLUTION_CREATE"
	actionResolutionOpenVote  = "RESOLUTION_OPEN_VOTING"
	actionResolutionVote      = "RESOLUTION_VOTE"
	actionResolutionClose     = "RESOLUTION_CLOSE_VOTING"
	actionResolutionSupersede = "RESOLUTION_SUPERSEDE"
)

type Handler struct {
	store       store.Store
	publisher   events.Publisher
	authz       AuthZClient
	evidenceReq EvidenceReqClient
	// register reads the voter population from the registers; nil when CORPORATE_ACTIONS_URL is unset.
	register RegisterClient
	logger   *zap.Logger
	// contain and guard are Round 2 Q13 emergency containment; nil guard refuses contained commands (default deny).
	contain *containment.API
	tenantContain *containment.TenantAPI
	guard   containment.Guard
}

func New(st store.Store, pub events.Publisher, az AuthZClient, er EvidenceReqClient, logger *zap.Logger) *Handler {
	return &Handler{store: st, publisher: pub, authz: az, evidenceReq: er, logger: logger}
}

func (h *Handler) requirePrincipal(w http.ResponseWriter, r *http.Request) (string, bool) {
	principalID := r.Header.Get("X-Principal-Id")
	if principalID == "" {
		writeError(w, http.StatusUnauthorized, "principal identity missing")
		return "", false
	}
	return principalID, true
}

// requireTenant refuses a request that carries no tenant scope. The middleware
// used to substitute the literal tenant "default" for a missing header, so an
// unscoped request quietly read and wrote a shared bucket instead of being
// turned away.
func (h *Handler) requireTenant(w http.ResponseWriter, r *http.Request) (string, bool) {
	tenantID := middleware.GetTenantID(r.Context())
	if tenantID == "" {
		writeError(w, http.StatusUnauthorized, "tenant scope missing")
		return "", false
	}
	return tenantID, true
}

// maxRequestBytes bounds a request body. A resolution's content is TEXT, so
// without a cap one request could stream unbounded memory into the decoder
// before any validation ran.
const maxRequestBytes = 1 << 20 // 1 MiB

// decodeJSON reads a JSON request body with a size cap and no tolerance for
// unknown fields — a misspelled "titel" used to be discarded silently, so the
// caller got a 400 for a missing title they believed they had sent, or worse,
// a resolution stored with a field they thought they had set.
func decodeJSON(w http.ResponseWriter, r *http.Request, dst any) bool {
	r.Body = http.MaxBytesReader(w, r.Body, maxRequestBytes)
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeError(w, http.StatusRequestEntityTooLarge, "request body exceeds 1 MiB")
			return false
		}
		writeError(w, http.StatusBadRequest, "invalid request body")
		return false
	}
	return true
}

const (
	defaultLimit = 100
	maxLimit     = 500
)

// parsePaging bounds a register read. A discarded strconv error is the
// platform's recurring shape: limit=abc silently defaulted, and offset=-1
// reached Postgres and answered 500.
func parsePaging(w http.ResponseWriter, r *http.Request) (limit, offset int, ok bool) {
	limit, offset = defaultLimit, 0
	if raw := r.URL.Query().Get("limit"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > maxLimit {
			writeError(w, http.StatusBadRequest,
				"limit must be an integer between 1 and "+strconv.Itoa(maxLimit))
			return 0, 0, false
		}
		limit = n
	}
	if raw := r.URL.Query().Get("offset"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 0 {
			writeError(w, http.StatusBadRequest, "offset must be a non-negative integer")
			return 0, 0, false
		}
		offset = n
	}
	return limit, offset, true
}

// requireSelfAttribution refuses a body field that names a principal other
// than the authenticated caller.
//
// created_by and passed_by were taken verbatim from the request body. The
// segregation-of-duties check compares the resolution's created_by against the
// principal passing it — so a drafter could file their resolution under
// somebody else's name and then pass their own work, and the check would
// compare two different strings and allow it. The one control the doctrine
// rests on was defeated by a field the same caller filled in.
//
// The console already sends its own principal here, so this validates rather
// than ignores: silently rewriting the field would leave a caller believing an
// attribution that never happened.
func requireSelfAttribution(w http.ResponseWriter, field, value, principalID string) bool {
	if value != "" && value != principalID {
		writeError(w, http.StatusBadRequest,
			field+" must be the authenticated principal — attribution is taken from X-Principal-Id, not the request body")
		return false
	}
	return true
}

// writeStoreErr maps a store failure to the status it deserves. Everything
// used to answer 500 "failed to …", which reports a caller's bad date or a
// missing tenant as an outage.
func (h *Handler) writeStoreErr(w http.ResponseWriter, what string, err error) {
	var ce *domain.CodedError
	var vc *domain.VersionConflictError
	switch {
	case errors.As(err, &ce):
		writeCoded(w, ce)
	case errors.Is(err, domain.ErrExternalAdoptionExists):
		writeError(w, http.StatusConflict, err.Error())
	case errors.As(err, &vc):
		writeVersionConflict(w, vc)
	case errors.Is(err, domain.ErrTenantMissing):
		writeError(w, http.StatusUnauthorized, "tenant scope missing")
	case errors.Is(err, domain.ErrInvalidField):
		// A validator in this service wraps the sentinel with the reason it refused (which field and what it may
		// be). That text is authored here, never a database message, so the caller is told it. A bare sentinel is
		// a value Postgres could not accept, and says only that.
		msg := err.Error()
		if msg == domain.ErrInvalidField.Error() {
			msg = "a submitted field is not a valid value"
		}
		writeError(w, http.StatusBadRequest, msg)
	case errors.Is(err, domain.ErrMeetingNotFound):
		writeError(w, http.StatusNotFound, "board meeting not found")
	case errors.Is(err, domain.ErrMeetingClosed):
		writeError(w, http.StatusConflict, domain.ErrMeetingClosed.Error())
	case errors.Is(err, domain.ErrResolutionNotFound):
		writeError(w, http.StatusNotFound, "board resolution not found")
	case errors.Is(err, domain.ErrResolutionAlreadyFinalized):
		writeError(w, http.StatusConflict, "resolution is already finalized")
	case errors.Is(err, domain.ErrSelfApprovalNotAllowed):
		writeSelfApprovalRefused(w)
	case errors.Is(err, domain.ErrResolutionNotOpen):
		writeError(w, http.StatusConflict, domain.ErrResolutionNotOpen.Error())
	case errors.Is(err, domain.ErrNotEligibleVoter):
		writeError(w, http.StatusForbidden, domain.ErrNotEligibleVoter.Error())
	case errors.Is(err, domain.ErrAlreadyVoted):
		writeError(w, http.StatusConflict, domain.ErrAlreadyVoted.Error())
	case errors.Is(err, domain.ErrEmptyRoster):
		writeError(w, http.StatusBadRequest, domain.ErrEmptyRoster.Error())
	case errors.Is(err, domain.ErrInvalidQuorumThreshold):
		writeError(w, http.StatusBadRequest, domain.ErrInvalidQuorumThreshold.Error())
	case errors.Is(err, domain.ErrResolutionNotPassed):
		writeError(w, http.StatusConflict, domain.ErrResolutionNotPassed.Error())
	case errors.Is(err, domain.ErrTextLocked), errors.Is(err, domain.ErrNotDraft), errors.Is(err, domain.ErrWrongMode),
		errors.Is(err, domain.ErrNotDecided), errors.Is(err, domain.ErrNotPassedForExecution),
		errors.Is(err, domain.ErrMinutesAlreadyApproved), errors.Is(err, domain.ErrNotArchivable):
		writeError(w, http.StatusConflict, err.Error())
	case errors.Is(err, domain.ErrRosterSyncNotAllowed):
		writeError(w, http.StatusConflict, err.Error())
	case errors.Is(err, domain.ErrRosterSnapshotNotFound), errors.Is(err, domain.ErrRosterSnapshotUnusable):
		writeError(w, http.StatusUnprocessableEntity, err.Error())
	case errors.Is(err, domain.ErrTextChanged):
		writeError(w, http.StatusUnprocessableEntity, err.Error())
	case errors.Is(err, domain.ErrInvalidSupersession), errors.Is(err, domain.ErrTextUnchanged), errors.Is(err, domain.ErrReasonRequired):
		writeError(w, http.StatusUnprocessableEntity, err.Error())
	default:
		h.logger.Error(what, zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, what)
	}
}

func (h *Handler) writeAuthzErr(w http.ResponseWriter, err error) {
	if errors.Is(err, authz.ErrAuthorizationDenied) {
		writeError(w, http.StatusForbidden, "forbidden")
	} else {
		writeError(w, http.StatusServiceUnavailable, "authorization service unavailable")
	}
}

func (h *Handler) writeEvidenceErr(w http.ResponseWriter, err error) {
	if errors.Is(err, evidencereq.ErrEvidenceMissing) {
		writeError(w, http.StatusUnprocessableEntity, "required evidence is missing")
	} else {
		writeError(w, http.StatusServiceUnavailable, "evidence-requirements-svc unavailable")
	}
}

func RegisterRoutes(root chi.Router, h *Handler) {
	// Every route carries an event Unit, so an event staged by a handler reaches the outbox in the transaction of the
	// store write it announces (see events/stage.go).
	root.Group(func(r chi.Router) {
		r.Use(withEventUnit)
		registerRoutes(r, h)
	})
}

func withEventUnit(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		next.ServeHTTP(w, r.WithContext(events.WithUnit(r.Context(), &events.Unit{})))
	})
}

func registerRoutes(r chi.Router, h *Handler) {
	registerVotingPolicyRoutes(r, h)
	containment.Routes(r, h.contain)
	containment.TenantRoutes(r, h.tenantContain)
	r.Route("/v1/meetings", func(r chi.Router) {
		r.Post("/", h.CreateMeeting)
		r.Get("/", h.ListMeetings)
		r.Get("/{id}", h.GetMeeting)
		registerMeetingTransitionRoutes(r, h)
	})

	r.Route("/v1/resolutions", func(r chi.Router) {
		r.Post("/", h.CreateResolution)
		r.Get("/", h.ListResolutions)
		r.Get("/{id}", h.GetResolution)
		r.Post("/{id}/open-voting", h.OpenVoting)
		r.Post("/{id}/vote", h.CastVote)
		r.Post("/{id}/close-voting", h.CloseVoting)
		r.Post("/{id}/supersede", h.SupersedeResolution)
		r.Get("/{id}/roster", h.GetVoterRoster)
		r.Get("/{id}/votes", h.GetVoteLedger)
		r.Get("/{id}/quorum", h.GetQuorumEvidence)
		registerLifecycleRoutes(r, h)
		registerRosterRoutes(r, h)
		registerPolicyVotingRoutes(r, h)
	})
}

// --- Meeting Handlers ---

func (h *Handler) CreateMeeting(w http.ResponseWriter, r *http.Request) {
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	tenantID, ok := h.requireTenant(w, r)
	if !ok {
		return
	}

	var req domain.CreateMeetingRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	if req.Title == "" || req.ScheduledAt.IsZero() {
		writeError(w, http.StatusBadRequest, "title and scheduled_at are required")
		return
	}
	// legal_entity_id was never checked. Empty, it went to authorization-svc,
	// which rejects an empty scope — so the refusal read as "authorization
	// service unavailable" rather than as the missing field it was.
	if req.LegalEntityID == "" {
		writeError(w, http.StatusBadRequest, "legal_entity_id is required")
		return
	}
	if req.EffectiveFrom == "" {
		writeError(w, http.StatusBadRequest, "effective_from is required (YYYY-MM-DD)")
		return
	}
	if !requireSelfAttribution(w, "created_by", req.CreatedBy, principalID) {
		return
	}

	if err := h.authz.CheckAllowed(r.Context(), principalID, req.LegalEntityID, actionMeetingCreate); err != nil {
		h.writeAuthzErr(w, err)
		return
	}

	m := &domain.BoardMeeting{
		TenantID:      tenantID,
		LegalEntityID: req.LegalEntityID,
		Title:         req.Title,
		ScheduledAt:   req.ScheduledAt,
		Location:      req.Location,
		EffectiveFrom: req.EffectiveFrom,
		CreatedBy:     principalID,
	}

	// m.MeetingID is minted by the store inside the write, so the staged id is read back from the result.
	h.stage(r.Context(), "meeting.created", "", tenantID, m.LegalEntityID, principalID, r.Header.Get("X-Correlation-ID"), nil)
	if err := h.store.CreateMeeting(r.Context(), m); err != nil {
		h.writeStoreErr(w, "failed to create meeting", err)
		return
	}
	h.settle(r.Context(), m)
	writeJSON(w, http.StatusCreated, m)
}

func (h *Handler) GetMeeting(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	if _, ok := h.requirePrincipal(w, r); !ok {
		return
	}
	if _, ok := h.requireTenant(w, r); !ok {
		return
	}
	m, err := h.store.GetMeeting(r.Context(), id)
	if err != nil {
		h.writeStoreErr(w, "failed to get meeting", err)
		return
	}
	writeJSON(w, http.StatusOK, m)
}

func (h *Handler) ListMeetings(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.requirePrincipal(w, r); !ok {
		return
	}
	if _, ok := h.requireTenant(w, r); !ok {
		return
	}
	limit, offset, ok := parsePaging(w, r)
	if !ok {
		return
	}
	meetings, err := h.store.ListMeetings(r.Context(), domain.MeetingFilter{
		LegalEntityID: r.URL.Query().Get("legal_entity_id"),
		Limit:         limit,
		Offset:        offset,
	})
	if err != nil {
		h.writeStoreErr(w, "failed to list meetings", err)
		return
	}
	if meetings == nil {
		meetings = []domain.BoardMeeting{}
	}
	// "total" is the size of THIS page, which is all this response can honestly
	// claim — it is not a count of the register. Named accordingly now that the
	// read is paged, so a console cannot read a page size as a total.
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"meetings": meetings, "total": len(meetings), "limit": limit, "offset": offset,
	})
}

// --- Resolution Handlers ---

func (h *Handler) CreateResolution(w http.ResponseWriter, r *http.Request) {
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	tenantID, ok := h.requireTenant(w, r)
	if !ok {
		return
	}

	var req domain.CreateResolutionRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	if req.Title == "" || req.Content == "" || req.Category == "" {
		writeError(w, http.StatusBadRequest, "title, content, and category are required")
		return
	}
	if !req.Category.IsValid() {
		writeError(w, http.StatusBadRequest,
			"category must be one of GOVERNANCE, FINANCIAL, OPERATIONAL, EXECUTIVE, STATUTORY")
		return
	}
	if req.LegalEntityID == "" {
		writeError(w, http.StatusBadRequest, "legal_entity_id is required")
		return
	}
	if req.EffectiveFrom == "" {
		writeError(w, http.StatusBadRequest, "effective_from is required (YYYY-MM-DD)")
		return
	}
	if !requireSelfAttribution(w, "created_by", req.CreatedBy, principalID) {
		return
	}

	if err := h.authz.CheckAllowed(r.Context(), principalID, req.LegalEntityID, actionResolutionCreate); err != nil {
		h.writeAuthzErr(w, err)
		return
	}

	mode := req.Mode
	if mode == "" {
		mode = domain.ModeMeeting
	}
	if mode != domain.ModeMeeting && mode != domain.ModeWrittenConsent {
		writeError(w, http.StatusBadRequest, "mode must be MEETING or WRITTEN_CONSENT")
		return
	}

	res := &domain.BoardResolution{
		MeetingID:        req.MeetingID,
		TenantID:         tenantID,
		LegalEntityID:    req.LegalEntityID,
		ResolutionNumber: req.ResolutionNumber,
		Title:            req.Title,
		Content:          req.Content,
		Category:         req.Category,
		EffectiveFrom:    req.EffectiveFrom,
		EffectiveTo:      req.EffectiveTo,
		CreatedBy:        principalID,
	}
	res.Lifecycle.Mode = mode
	if req.Draft {
		res.Status = domain.ResolutionStatusDraft
	}

	h.stage(r.Context(), "resolution.created", "", tenantID, res.LegalEntityID, principalID, r.Header.Get("X-Correlation-ID"), nil)
	h.stage(r.Context(), "resolution.proposed", "", tenantID, res.LegalEntityID, principalID, r.Header.Get("X-Correlation-ID"),
		func(v any) (any, bool) { return v, v.(*domain.BoardResolution).Status == domain.ResolutionStatusProposed })
	if err := h.store.CreateResolution(r.Context(), res); err != nil {
		h.writeStoreErr(w, "failed to create resolution", err)
		return
	}
	h.settle(r.Context(), res)
	writeJSON(w, http.StatusCreated, res)
}

func (h *Handler) GetResolution(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	if _, ok := h.requirePrincipal(w, r); !ok {
		return
	}
	if _, ok := h.requireTenant(w, r); !ok {
		return
	}
	res, err := h.store.GetResolution(r.Context(), id)
	if err != nil {
		h.writeStoreErr(w, "failed to get resolution", err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (h *Handler) ListResolutions(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.requirePrincipal(w, r); !ok {
		return
	}
	if _, ok := h.requireTenant(w, r); !ok {
		return
	}
	limit, offset, ok := parsePaging(w, r)
	if !ok {
		return
	}
	resolutions, err := h.store.ListResolutions(r.Context(), domain.ResolutionFilter{
		LegalEntityID: r.URL.Query().Get("legal_entity_id"),
		MeetingID:     r.URL.Query().Get("meeting_id"),
		Status:        r.URL.Query().Get("status"),
		Limit:         limit,
		Offset:        offset,
	})
	if err != nil {
		h.writeStoreErr(w, "failed to list resolutions", err)
		return
	}
	if resolutions == nil {
		resolutions = []domain.BoardResolution{}
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"resolutions": resolutions, "total": len(resolutions), "limit": limit, "offset": offset,
	})
}

// OpenVoting freezes the voter roster and quorum threshold (LEG-04 §6.1:
// "Quorum and voter eligibility are evaluated against a frozen as-of
// entitlement population") and moves the resolution PROPOSED -> OPEN. The
// roster is caller-asserted — see migration 000003's doc comment for why
// this is not yet sourced from a director/shareholder register.
func (h *Handler) OpenVoting(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")

	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	tenantID, ok := h.requireTenant(w, r)
	if !ok {
		return
	}

	var req domain.OpenVotingRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	ctx, ok := expectedVersion(w, r, req.ExpectedVersion)
	if !ok {
		return
	}

	existing, err := h.store.GetResolution(r.Context(), id)
	if err != nil {
		h.writeStoreErr(w, "failed to get resolution", err)
		return
	}

	if err := h.authz.CheckAllowed(r.Context(), principalID, existing.LegalEntityID, actionResolutionOpenVote); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	if h.contained(w, r, existing.LegalEntityID, containment.ClassVotingInitiation) {
		return
	}

	// Q10: voting opens only under an APPROVED voting policy and a frozen entitlement snapshot. The legacy asserted
	// roster (voter_principal_ids / roster_snapshot_id: one vote per principal) is no longer a way to open voting; it
	// survives as draft and roster preview only, so a request that names no policy is refused, closed.
	if req.VotingPolicyID == "" {
		writeCoded(w, domain.ErrVotingPolicyRequired)
		return
	}
	if len(req.VoterPrincipalIDs) > 0 || req.RosterSnapshotID != "" || req.AsOf != "" || req.QuorumThreshold != 0 {
		writeError(w, http.StatusBadRequest, "voter_principal_ids, roster_snapshot_id, as_of and quorum_threshold cannot be combined with voting_policy_id: the policy and the entitlement snapshot define the population, quorum and threshold")
		return
	}
	if req.EntitlementSnapshotID == "" {
		writeCoded(w, domain.ErrEntitlementSnapshotRequired)
		return
	}
	h.stage(ctx, "resolution.voting_opened", id, tenantID, existing.LegalEntityID, principalID, r.Header.Get("X-Correlation-ID"), nil)
	res, err := h.store.OpenPolicyVoting(ctx, id, principalID, req.VotingPolicyID, req.EntitlementSnapshotID)
	if err != nil {
		h.writeStoreErr(w, "failed to open voting", err)
		return
	}
	h.settle(ctx, res)
	writeJSON(w, http.StatusOK, res)
}

// CastVote records one roster member's vote. Only an OPEN resolution accepts
// votes, only a roster member may cast one, and a voter may cast at most one.
func (h *Handler) CastVote(w http.ResponseWriter, r *http.Request) {
	h.castVote(w, r, false)
}

// RecordConsent is CastVote for a written-consent resolution: same ledger, same eligibility and one-answer rules.
func (h *Handler) RecordConsent(w http.ResponseWriter, r *http.Request) {
	h.castVote(w, r, true)
}

func (h *Handler) castVote(w http.ResponseWriter, r *http.Request, viaConsent bool) {
	id := chi.URLParam(r, "id")

	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	tenantID, ok := h.requireTenant(w, r)
	if !ok {
		return
	}

	var req domain.CastVoteRequest
	if viaConsent {
		var creq domain.RecordConsentRequest
		if !decodeJSON(w, r, &creq) {
			return
		}
		v, ok := creq.ToVote()
		if !ok {
			writeError(w, http.StatusBadRequest, "consent must be one of GIVEN, DECLINED, ABSTAIN")
			return
		}
		req.Vote = v
		req.EntitlementID, req.ProxyDelegationID = creq.EntitlementID, creq.ProxyDelegationID
	} else {
		if !decodeJSON(w, r, &req) {
			return
		}
		if !req.Vote.IsValid() {
			writeError(w, http.StatusBadRequest, "vote must be one of FOR, AGAINST, ABSTAIN")
			return
		}
	}

	existing, err := h.store.GetResolution(r.Context(), id)
	if err != nil {
		h.writeStoreErr(w, "failed to get resolution", err)
		return
	}

	if err := h.authz.CheckAllowed(r.Context(), principalID, existing.LegalEntityID, actionResolutionVote); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	if h.contained(w, r, existing.LegalEntityID, containment.ClassVoteCast) {
		return
	}

	// Q10: a resolution opened under a voting policy is decided by entitlement, not by user. One human may hold
	// several legally distinct entitlements; each gets its own ballot, and the same entitlement is never counted twice.
	if existing.Lifecycle.VotingPolicyID != nil {
		h.stage(r.Context(), "resolution.ballot_cast", id, tenantID, existing.LegalEntityID, principalID, r.Header.Get("X-Correlation-ID"), nil)
		b, err := h.store.CastBallot(r.Context(), id, principalID, domain.CastBallotRequest{
			EntitlementID: req.EntitlementID, Vote: req.Vote, ProxyDelegationID: req.ProxyDelegationID,
		}, viaConsent)
		if err != nil {
			h.writeStoreErr(w, "failed to cast ballot", err)
			return
		}
		h.settle(r.Context(), b)
		writeJSON(w, http.StatusOK, b)
		return
	}
	if req.EntitlementID != "" || req.ProxyDelegationID != "" {
		writeCoded(w, domain.ErrVotingPolicyRequired)
		return
	}

	// The voter is the authenticated caller — CastVote does not accept a
	// voter_principal_id in the body a caller could cast on someone else's
	// behalf. LEG-04 §Authorization/SoD: "secretary may administer but
	// cannot fabricate vote/consent" — administering means operating this
	// endpoint on the roster member's own instruction, not submitting a
	// vote attributed to a principal who never called it.
	eventType := "resolution.vote_cast"
	if viaConsent {
		eventType = "resolution.consent_recorded"
	}
	h.stage(r.Context(), eventType, id, tenantID, existing.LegalEntityID, principalID, r.Header.Get("X-Correlation-ID"), nil)
	h.stage(r.Context(), "resolution.quorum_satisfied", id, tenantID, existing.LegalEntityID, principalID, r.Header.Get("X-Correlation-ID"),
		func(v any) (any, bool) { return v, v.(*domain.CastVoteRecord).QuorumReachedByThisVote })
	rec, err := h.store.CastVote(r.Context(), id, principalID, req.Vote, principalID, viaConsent)
	if err != nil {
		h.writeStoreErr(w, "failed to cast vote", err)
		return
	}
	h.settle(r.Context(), rec)
	writeJSON(w, http.StatusOK, rec)
}

// CloseVoting tallies the vote ledger against the frozen roster/threshold and
// resolves the resolution PASSED or FAILED.
func (h *Handler) CloseVoting(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")

	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	tenantID, ok := h.requireTenant(w, r)
	if !ok {
		return
	}

	var req domain.CloseVotingRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	ctx, ok := expectedVersion(w, r, req.ExpectedVersion)
	if !ok {
		return
	}

	existing, err := h.store.GetResolution(r.Context(), id)
	if err != nil {
		h.writeStoreErr(w, "failed to get resolution", err)
		return
	}

	if err := h.authz.CheckAllowed(r.Context(), principalID, existing.LegalEntityID, actionResolutionClose); err != nil {
		h.writeAuthzErr(w, err)
		return
	}

	// L20: closing voting is certification, which a RESOLUTION_CERTIFICATION containment switch stops. Read-only
	// snapshots (tally, certification, quorum, ledger, roster) are not commands and stay available.
	if h.contained(w, r, existing.LegalEntityID, containment.ClassResolutionCertification) {
		return
	}

	// Q10: closing voting is certification, and certification needs the approved policy voting opened under. An OPEN
	// resolution with none (legacy, asserted roster) cannot be certified: fail closed.
	if existing.Status == domain.ResolutionStatusOpen && existing.Lifecycle.VotingPolicyID == nil {
		writeCoded(w, domain.ErrVotingPolicyRequired)
		return
	}

	// Segregation of Duties (docs/original_doc/zoiko_suite_doc1.txt §12.3):
	// closing voting is the action that finalizes a resolution into force —
	// the resolution's drafter/creator may not be the principal who closes
	// it. Checked here (pre-evidence-check) and again inside the store
	// against the locked row, same two-layer pattern PassResolution used.
	if existing.CreatedBy == principalID {
		writeSelfApprovalRefused(w)
		return
	}

	// No finalization path may skip required evidence states
	// (03-microservices.md §8.6). domain_code is the resolution's own
	// category (GOVERNANCE/FINANCIAL/OPERATIONAL/EXECUTIVE/STATUTORY) —
	// real data already on the record, not an invented dimension.
	//
	// correlationID must NOT default to the resolution's own ID:
	// evidence-requirements-svc's Evaluate is deliberately idempotent on
	// correlation_id (a genuine retry must replay, not re-evaluate) — falling
	// back to a fixed per-resolution value made every retry-after-attaching-
	// evidence permanently replay the FIRST attempt's result, even after
	// real evidence was attached. Each call without a caller-supplied
	// X-Correlation-ID is a distinct real-world attempt, not a retry —
	// retries are exactly what the header is for.
	// A stale expected version is refused before evidence is evaluated; the store re-checks it under the row lock.
	if err := domain.CheckExpectedVersion(ctx, existing.RowVersion); err != nil {
		h.writeStoreErr(w, "failed to close voting", err)
		return
	}
	correlationID := r.Header.Get("X-Correlation-ID")
	if correlationID == "" {
		correlationID = "resolution-close-" + uuid.New().String()
	}
	var artifacts []evidencereq.Artifact
	if req.DocumentVaultID != nil && *req.DocumentVaultID != "" {
		artifacts = append(artifacts, evidencereq.Artifact{
			EvidenceType: "SUPPORTING_DOCUMENT",
			ReferenceID:  *req.DocumentVaultID,
		})
	}
	// Evidence sufficiency gates the PASSED outcome, not the close action
	// itself — a resolution that fails quorum/majority must still be
	// allowed to resolve to FAILED without supplying passage evidence it
	// will never need.
	if err := h.evidenceReq.EvaluateSufficient(r.Context(), tenantID, existing.LegalEntityID,
		string(existing.Category), actionResolutionClose, correlationID, principalID, artifacts); err != nil {
		h.writeEvidenceErr(w, err)
		return
	}

	if existing.Lifecycle.VotingPolicyID != nil {
		h.stage(ctx, "resolution.certified", id, tenantID, existing.LegalEntityID, principalID, correlationID,
			func(v any) (any, bool) { return v.([]any)[1], true })
		// One staged event per possible outcome; exactly one of them is emitted, as before.
		h.stage(ctx, "resolution.passed", id, tenantID, existing.LegalEntityID, principalID, correlationID,
			func(v any) (any, bool) {
				res := v.([]any)[0].(*domain.BoardResolution)
				return res, res.Status == domain.ResolutionStatusPassed
			})
		h.stage(ctx, "resolution.failed", id, tenantID, existing.LegalEntityID, principalID, correlationID,
			func(v any) (any, bool) {
				res := v.([]any)[0].(*domain.BoardResolution)
				return res, res.Status != domain.ResolutionStatusPassed
			})
		res, cert, err := h.store.CertifyVoting(ctx, id, principalID, &req)
		if err != nil {
			h.writeStoreErr(w, "failed to certify voting", err)
			return
		}
		h.settle(ctx, []any{res, cert})
		writeJSON(w, http.StatusOK, certifiedResponse{BoardResolution: res, Certification: cert, AuthorityEvidenceOnly: true})
		return
	}

	h.stage(ctx, "resolution.passed", id, tenantID, existing.LegalEntityID, principalID, correlationID,
		func(v any) (any, bool) { return v, v.(*domain.BoardResolution).Status == domain.ResolutionStatusPassed })
	h.stage(ctx, "resolution.failed", id, tenantID, existing.LegalEntityID, principalID, correlationID,
		func(v any) (any, bool) { return v, v.(*domain.BoardResolution).Status != domain.ResolutionStatusPassed })
	res, err := h.store.CloseVoting(ctx, id, principalID, &req)
	if err != nil {
		h.writeStoreErr(w, "failed to close voting", err)
		return
	}
	h.settle(ctx, res)
	writeJSON(w, http.StatusOK, res)
}

// SupersedeResolution marks a PASSED resolution SUPERSEDED. LEG-04 names
// SupersedeResolution as a distinct command — this is deliberately a thin
// status transition, not a re-vote: the resolution that supersedes it goes
// through CreateResolution/OpenVoting/CloseVoting on its own.
func (h *Handler) SupersedeResolution(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")

	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	tenantID, ok := h.requireTenant(w, r)
	if !ok {
		return
	}

	var req domain.SupersedeResolutionRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	if req.SupersededBy == "" {
		writeError(w, http.StatusBadRequest, "superseded_by is required")
		return
	}
	ctx, ok := expectedVersion(w, r, req.ExpectedVersion)
	if !ok {
		return
	}

	existing, err := h.store.GetResolution(r.Context(), id)
	if err != nil {
		h.writeStoreErr(w, "failed to get resolution", err)
		return
	}

	if err := h.authz.CheckAllowed(r.Context(), principalID, existing.LegalEntityID, actionResolutionSupersede); err != nil {
		h.writeAuthzErr(w, err)
		return
	}

	h.stage(ctx, "resolution.superseded", id, tenantID, existing.LegalEntityID, principalID, r.Header.Get("X-Correlation-ID"), nil)
	res, err := h.store.SupersedeResolution(ctx, id, &req)
	if err != nil {
		h.writeStoreErr(w, "failed to supersede resolution", err)
		return
	}
	h.settle(ctx, res)
	writeJSON(w, http.StatusOK, res)
}

func (h *Handler) GetVoterRoster(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	if _, ok := h.requirePrincipal(w, r); !ok {
		return
	}
	if _, ok := h.requireTenant(w, r); !ok {
		return
	}
	roster, err := h.store.GetVoterRoster(r.Context(), id)
	if err != nil {
		h.writeStoreErr(w, "failed to get voter roster", err)
		return
	}
	if roster == nil {
		roster = []domain.VoterRosterEntry{}
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"roster": roster})
}

func (h *Handler) GetVoteLedger(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	if _, ok := h.requirePrincipal(w, r); !ok {
		return
	}
	if _, ok := h.requireTenant(w, r); !ok {
		return
	}
	ledger, err := h.store.GetVoteLedger(r.Context(), id)
	if err != nil {
		h.writeStoreErr(w, "failed to get vote ledger", err)
		return
	}
	if ledger == nil {
		ledger = []domain.CastVoteRecord{}
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"votes": ledger})
}

func (h *Handler) GetQuorumEvidence(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	if _, ok := h.requirePrincipal(w, r); !ok {
		return
	}
	if _, ok := h.requireTenant(w, r); !ok {
		return
	}
	ev, err := h.store.GetQuorumEvidence(r.Context(), id)
	if err != nil {
		h.writeStoreErr(w, "failed to get quorum evidence", err)
		return
	}
	writeJSON(w, http.StatusOK, ev)
}

// publish emits a domain event and reports a failure rather than discarding
// it. Every call site was `_ = h.publisher.Publish(...)`, and the publisher's
// own Publish returned nil unconditionally — so a dropped event was
// unobservable from both ends.
//
// The context is detached from the request: the event describes a write that
// has already committed, and cancelling it because the caller hung up would
// drop the record of something that definitively happened.
func (h *Handler) publish(ctx context.Context, eventType, entityID, tenantID, legalEntityID, actorID, correlationID string, payload interface{}) {
	pubCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := h.publisher.Publish(pubCtx, events.PublishParams{
		EventType: eventType, EntityID: entityID, TenantID: tenantID,
		LegalEntityID: legalEntityID, ActorID: actorID, CorrelationID: correlationID, Payload: payload,
	}); err != nil {
		h.logger.Error("event publish failed — event dropped",
			zap.String("event_type", eventType),
			zap.String("entity_id", entityID),
			zap.Error(err))
	}
}

// stage registers an event to be written to the transactional outbox, in the SAME transaction as the store write the
// handler is about to make, so the state change and its notice commit or roll back together. payload receives what the
// store returns (nil payload: the store result itself) and may decline the event. Call it before the store write and
// call settle after the write succeeds.
func (h *Handler) stage(ctx context.Context, eventType, entityID, tenantID, legalEntityID, actorID, correlationID string, payload events.PayloadFunc) {
	if u := events.UnitFrom(ctx); u != nil {
		u.Stage(&events.Staged{Params: events.PublishParams{
			EventType: eventType, EntityID: entityID, TenantID: tenantID,
			LegalEntityID: legalEntityID, ActorID: actorID, CorrelationID: correlationID,
		}, Payload: payload})
		return
	}
	// Unreachable through RegisterRoutes, which attaches a Unit to every route. Said loudly rather than ignored.
	h.logger.Error("no event unit on the request context: the event cannot be staged and is NOT recorded",
		zap.String("event_type", eventType), zap.String("entity_id", entityID))
}

// settle runs after a store write succeeded. Whatever the store did not write to the outbox (a store that has no
// transaction to write it in, i.e. a test double) is published directly, after the commit, as this service always did:
// logged at WARN, because in production that path means an event escaped the outbox.
func (h *Handler) settle(ctx context.Context, result any) {
	u := events.UnitFrom(ctx)
	if u == nil || h.publisher == nil {
		return
	}
	for _, st := range u.Pending() {
		u.MarkDone(st)
		payload, emit := st.Resolve(result)
		if !emit {
			continue
		}
		h.logger.Warn("event was not written to the outbox in the store transaction; publishing it directly",
			zap.String("event_type", st.Params.EventType), zap.String("entity_id", st.Params.EntityID))
		p := st.Params
		if p.EntityID == "" {
			p.EntityID = domain.AggregateID(result)
		}
		if p.LegalEntityID == "" {
			p.LegalEntityID = domain.AggregateLegalEntityID(result)
		}
		h.publish(ctx, p.EventType, p.EntityID, p.TenantID, p.LegalEntityID, p.ActorID, p.CorrelationID, payload)
	}
}

func writeJSON(w http.ResponseWriter, status int, v interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// expectedVersion resolves the optimistic-concurrency guard (optional unless REQUIRE_EXPECTED_VERSION is on) from the request body value and the
// X-Expected-Version header. Absent: the context is returned unchanged and behaviour is exactly as before. Malformed:
// 400. The store compares it with the row_version under the row lock.
func expectedVersion(w http.ResponseWriter, r *http.Request, body *int64) (context.Context, bool) {
	v, ok, err := domain.ResolveExpectedVersion(body, r.Header.Get("X-Expected-Version"))
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return nil, false
	}
	if !ok {
		if domain.RequireExpectedVersion() {
			writeJSON(w, http.StatusPreconditionRequired, map[string]interface{}{
				"error": "expected_version_required", "code": "expected_version_required",
				"message": "expected_version (body) or X-Expected-Version (header) is required on this command; read the record's row_version first",
			})
			return nil, false
		}
		return r.Context(), true
	}
	return domain.WithExpectedVersion(r.Context(), v), true
}

// writeVersionConflict answers 409 with the stable code and the current row_version.
func writeVersionConflict(w http.ResponseWriter, vc *domain.VersionConflictError) {
	writeJSON(w, http.StatusConflict, map[string]interface{}{
		"error": "version_conflict", "code": "version_conflict", "message": vc.Error(),
		"expected_version": vc.Expected, "row_version": vc.Current,
	})
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

// writeSelfApprovalRefused is the 403 for a principal acting on their own submission. It carries a stable code so a
// client does not have to match the message.
func writeSelfApprovalRefused(w http.ResponseWriter) {
	writeJSON(w, http.StatusForbidden, map[string]string{"error": domain.ErrSelfApprovalNotAllowed.Error(), "code": "self_approval_not_allowed"})
}
