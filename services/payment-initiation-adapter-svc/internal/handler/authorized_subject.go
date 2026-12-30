package handler

import (
	"errors"
	"net/http"
	"strings"

	"go.uber.org/zap"

	"zoiko.io/payment-initiation-adapter-svc/internal/domain"
)

// verifyAuthorizedSubject is BNK-06 invariant 13 ("accepts only an exact, still-valid authorized
// payment instruction; it cannot mutate payer/payee/amount/currency/date/purpose") and §12 test 21
// ("Payment subject changed after authorization"), tracker PY-01. Every attempt names the upstream
// record that authorized it; that record is re-read live, its fingerprint must equal the one sent,
// and the payment it approved (payer, payee, exact amount, currency, and the date where one was
// approved) must equal the request. Any difference is 422 and nothing is prepared; an upstream that
// cannot answer is 503. It writes the response and returns false when the attempt must not proceed.
func (h *Handler) verifyAuthorizedSubject(w http.ResponseWriter, r *http.Request, req domain.PrepareAttemptRequest, tenantID, principalID string) bool {
	if req.AuthorizationSource == "" {
		writeErrorCode(w, http.StatusBadRequest, "authorization_source_required", domain.ErrAuthorizationSourceRequired.Error())
		return false
	}
	if req.AuthorizationFingerprint == "" || req.AuthorizationID == "" {
		switch req.AuthorizationSource {
		case domain.AuthorizationSourcePaymentAuthorization, domain.AuthorizationSourceTreasury,
			domain.AuthorizationSourcePayroll, domain.AuthorizationSourceReceivables:
			writeErrorCode(w, http.StatusBadRequest, "authorization_fingerprint_required", domain.ErrAuthorizationFingerprintRequired.Error())
		default:
			writeErrorCode(w, http.StatusBadRequest, "authorization_source_unrecognized", domain.ErrUnrecognizedAuthorizationSource.Error())
		}
		return false
	}

	ctx := r.Context()
	var (
		subject     *domain.AuthorizedSubject
		err         error
		mismatch    error // the source's own "not this approval" sentinel
		unavailable string
	)
	switch req.AuthorizationSource {
	case domain.AuthorizationSourcePaymentAuthorization:
		subject, err = h.authorization.AuthorizedSubject(ctx, tenantID, principalID, req.AuthorizationID, req.AuthorizationFingerprint, req.PayeeRef)
		mismatch, unavailable = domain.ErrAuthorizationFingerprintMismatch, "authorization service unavailable"
	case domain.AuthorizationSourceTreasury:
		subject, err = h.treasury.AuthorizedTransferSubject(ctx, tenantID, req.AuthorizationID, req.AuthorizationFingerprint)
		mismatch, unavailable = domain.ErrTreasuryFingerprintMismatch, "treasury service unavailable"
	case domain.AuthorizationSourcePayroll:
		if h.payroll == nil {
			writeErrorCode(w, http.StatusBadRequest, "authorization_source_unrecognized", domain.ErrUnrecognizedAuthorizationSource.Error())
			return false
		}
		subject, err = h.payroll.AuthorizedInstructionSubject(ctx, tenantID, req.AuthorizationID, req.AuthorizationFingerprint)
		mismatch, unavailable = domain.ErrPayrollFingerprintMismatch, "payroll service unavailable"
	case domain.AuthorizationSourceReceivables:
		if h.receivables == nil {
			writeErrorCode(w, http.StatusBadRequest, "authorization_source_unrecognized", domain.ErrUnrecognizedAuthorizationSource.Error())
			return false
		}
		subject, err = h.receivables.AuthorizedRefundSubject(ctx, tenantID, principalID, req.AuthorizationID, req.AuthorizationFingerprint)
		mismatch, unavailable = domain.ErrRefundFingerprintMismatch, "accounts receivable service unavailable"
	default:
		writeErrorCode(w, http.StatusBadRequest, "authorization_source_unrecognized", domain.ErrUnrecognizedAuthorizationSource.Error())
		return false
	}
	switch {
	case errors.Is(err, mismatch):
		writeErrorCode(w, http.StatusUnprocessableEntity, "authorization_fingerprint_mismatch", mismatch.Error())
		return false
	case errors.Is(err, domain.ErrAuthorizedSubjectMismatch):
		writeErrorCode(w, http.StatusUnprocessableEntity, "authorized_subject_mismatch", domain.ErrAuthorizedSubjectMismatch.Error())
		return false
	case err != nil || subject == nil:
		h.log.Error("PrepareAttempt: authorized subject could not be verified — failing closed",
			zap.String("authorization_source", req.AuthorizationSource), zap.Error(err))
		writeErrorCode(w, http.StatusServiceUnavailable, "authorization_source_unavailable", unavailable)
		return false
	}
	if diffs := domain.SubjectDifferences(req, *subject); len(diffs) > 0 {
		h.log.Warn("PrepareAttempt: request differs from the authorized payment — refused",
			zap.String("authorization_source", req.AuthorizationSource), zap.String("authorization_id", req.AuthorizationID),
			zap.Strings("differences", diffs))
		writeErrorCode(w, http.StatusUnprocessableEntity, "authorized_subject_mismatch", domain.ErrAuthorizedSubjectMismatch.Error()+": "+strings.Join(diffs, "; "))
		return false
	}
	return true
}
