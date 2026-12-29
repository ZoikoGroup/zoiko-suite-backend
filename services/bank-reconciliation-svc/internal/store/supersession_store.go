package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"go.uber.org/zap"

	"zoiko.io/bank-reconciliation-svc/internal/domain"
)

// BR-17h, CTO directive ZS-BNK05-CTO-001 D3 (owner sign-off pending). Governed supersession of a CERTIFIED run:
//
//	RequestSupersession -> DecideSupersession (a different principal) -> [period authorization, handler] ->
//	ExecuteSupersession (supersedes the run and creates the successor in ONE transaction).
//
// Migration 000037 enforces the lifecycle and the separation of duties in the database as well, so these checks are
// the friendly front of a constraint, not the only guard. Every step appends an event row and an outbox fact.

// supersessionApprovalWindow is how long an approval stays executable. Past it the period may have moved on, so a
// new request (and a new approval) is needed.
const supersessionApprovalWindow = 24 * time.Hour

const supersessionColumns = `request_id, tenant_id, legal_entity_id, run_id, original_certifier, requested_by, reason,
	status, decided_by, decided_at, decision_note, approval_expires_at, executed_by, executed_at, successor_run_id,
	period_authorization_ref, correlation_id, version, created_at, updated_at,
	old_certificate_id::text, old_fingerprint, old_manifest_sha256, expected_fingerprint_verified, evidence_id`

func scanSupersession(row interface{ Scan(...any) error }, q *domain.SupersessionRequest) error {
	var status string
	if err := row.Scan(&q.RequestID, &q.TenantID, &q.LegalEntityID, &q.RunID, &q.OriginalCertifier, &q.RequestedBy,
		&q.Reason, &status, &q.DecidedBy, &q.DecidedAt, &q.DecisionNote, &q.ApprovalExpiresAt, &q.ExecutedBy,
		&q.ExecutedAt, &q.SuccessorRunID, &q.PeriodAuthorizationRef, &q.CorrelationID, &q.Version, &q.CreatedAt,
		&q.UpdatedAt, &q.OldCertificateID, &q.OldFingerprint, &q.OldManifestSHA256, &q.ExpectedFingerprintVerified, &q.EvidenceID); err != nil {
		return err
	}
	q.Status = domain.SupersessionStatus(status)
	return nil
}

// appendSupersessionEvent writes one append-only history fact. BR-17j: when the handler captured the PDP decision
// for this action, it is revalidated here (obligations understood, still live at this instant, in the same
// transaction as the state change) and recorded with the event; a decision lapsed in between aborts the change.
func (s *PgStore) appendSupersessionEvent(ctx context.Context, tx pgx.Tx, q *domain.SupersessionRequest, eventType, actor string, detail string) error {
	decision := []byte("null")
	if dec, ok := domain.AuthorityDecisionFrom(ctx); ok {
		if err := dec.CheckObligations(); err != nil {
			return err
		}
		if err := dec.CheckLive(time.Now().UTC()); err != nil {
			return err
		}
		b, err := json.Marshal(dec)
		if err != nil {
			return err
		}
		decision = b
	}
	_, err := tx.Exec(ctx, `
		INSERT INTO run_supersession_events (tenant_id, request_id, event_type, actor, detail)
		VALUES ($1, $2, $3, $4, jsonb_build_object('run_id', $5::text, 'note', $6::text, 'authority_decision', $7::jsonb))
	`, q.TenantID, q.RequestID, eventType, actor, q.RunID, detail, string(decision))
	return err
}

func (s *PgStore) supersessionFact(ctx context.Context, tx pgx.Tx, fact string, q *domain.SupersessionRequest, actor, correlationID string, extra map[string]any) error {
	data := map[string]any{
		"request_id":         q.RequestID,
		"run_id":             q.RunID,
		"tenant_id":          q.TenantID,
		"status":             string(q.Status),
		"requested_by":       q.RequestedBy,
		"original_certifier": q.OriginalCertifier,
	}
	for k, v := range extra {
		data[k] = v
	}
	return s.enqueueReconciliationEvent(ctx, tx, "run.supersession."+fact, "reconciliation.run.supersession."+fact,
		q.TenantID, q.LegalEntityID, q.RunID, actor, correlationID, data)
}

func loadSupersessionForUpdate(ctx context.Context, tx pgx.Tx, tenantID, requestID string, q *domain.SupersessionRequest) error {
	err := scanSupersession(tx.QueryRow(ctx, `SELECT `+supersessionColumns+` FROM run_supersession_requests
		WHERE request_id = $1 AND tenant_id = $2 FOR UPDATE`, requestID, tenantID), q)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.ErrSupersessionNotFound
	}
	return err
}

// RequestSupersession opens a governed request against a CERTIFIED run. The requester can never be the run's
// certifier (the schema checks it too).
func (s *PgStore) RequestSupersession(ctx context.Context, tenantID, runID, principalID, reason, correlationID string) (*domain.SupersessionRequest, error) {
	reason = strings.TrimSpace(reason)
	var q domain.SupersessionRequest
	err := s.withRLSResult(ctx, tenantID, func(tx pgx.Tx) error {
		if err := s.lockRunAccountDay(ctx, tx, tenantID, runID, accountLockExclusive); err != nil {
			return err
		}
		var run domain.ReconciliationRun
		if err := scanRun(tx.QueryRow(ctx, `SELECT `+runSelectColumns+` FROM reconciliation_runs
			WHERE run_id = $1 AND tenant_id = $2 FOR UPDATE`, runID, tenantID), &run); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return domain.ErrRunNotFound
			}
			return err
		}
		if run.Status != domain.RunStatusCertified || run.CertifiedByPrincipalID == nil {
			return domain.ErrSupersessionNotCertified
		}
		if *run.CertifiedByPrincipalID == principalID {
			return domain.ErrSupersessionSeparationOfDuties
		}
		var open int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM run_supersession_requests
			WHERE run_id = $1 AND tenant_id = $2 AND status IN ('REQUESTED','APPROVED')`, runID, tenantID).Scan(&open); err != nil {
			return err
		}
		if open > 0 {
			return domain.ErrSupersessionOpen
		}
		// D3.1: read the certificate and its manifest ourselves; the requester's expected fingerprint is only compared.
		var certID string
		var oldFP, oldSHA *string
		if err := tx.QueryRow(ctx, `SELECT c.certificate_id::text, m.protected_fingerprint, m.manifest_sha256
			FROM reconciliation_certificates c
			LEFT JOIN reconciliation_certificate_manifests m ON m.certificate_id = c.certificate_id AND m.tenant_id = c.tenant_id
			WHERE c.run_id = $1 AND c.tenant_id = $2::uuid`, runID, tenantID).Scan(&certID, &oldFP, &oldSHA); err != nil {
			return err
		}
		basis := domain.SupersessionBasisFrom(ctx)
		verified := false
		if claimed := strings.ToLower(strings.TrimSpace(basis.ExpectedFingerprint)); claimed != "" {
			if oldFP == nil || claimed != *oldFP {
				return domain.ErrSupersessionFingerprintMismatch
			}
			verified = true
		}
		var evidence any
		if e := strings.TrimSpace(basis.EvidenceID); e != "" {
			evidence = e
		}
		if err := scanSupersession(tx.QueryRow(ctx, `
			INSERT INTO run_supersession_requests (tenant_id, legal_entity_id, run_id, original_certifier, requested_by,
				reason, correlation_id, old_certificate_id, old_fingerprint, old_manifest_sha256, expected_fingerprint_verified, evidence_id)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8::uuid, $9, $10, $11, $12) RETURNING `+supersessionColumns,
			tenantID, run.LegalEntityID, runID, *run.CertifiedByPrincipalID, principalID, reason, correlationID,
			certID, oldFP, oldSHA, verified, evidence), &q); err != nil {
			return err
		}
		if err := s.appendSupersessionEvent(ctx, tx, &q, "REQUESTED", principalID, reason); err != nil {
			return err
		}
		return s.supersessionFact(ctx, tx, "requested", &q, principalID, correlationID, map[string]any{
			"reason": reason, "old_certificate_id": certID, "old_fingerprint": oldFP, "old_manifest_sha256": oldSHA,
			"expected_fingerprint_verified": verified, "evidence_id": evidence})
	}, func() (int, any) { return 201, &q })
	if err != nil {
		return nil, mapSupersessionError(err)
	}
	return &q, nil
}

// DecideSupersession approves or rejects a REQUESTED request. The approver must differ from the requester and from
// the original certifier. An approval is executable for supersessionApprovalWindow.
func (s *PgStore) DecideSupersession(ctx context.Context, tenantID, requestID, principalID string, approve bool, note, correlationID string) (*domain.SupersessionRequest, error) {
	var q domain.SupersessionRequest
	err := s.withRLSResult(ctx, tenantID, func(tx pgx.Tx) error {
		if err := loadSupersessionForUpdate(ctx, tx, tenantID, requestID, &q); err != nil {
			return err
		}
		if err := domain.CheckExpectedVersion(ctx, q.Version); err != nil {
			return err
		}
		if q.Status != domain.SupersessionRequested {
			return domain.ErrSupersessionInvalidState
		}
		if principalID == q.RequestedBy || principalID == q.OriginalCertifier {
			return domain.ErrSupersessionSeparationOfDuties
		}
		to, event, fact := domain.SupersessionRejected, "REJECTED", "rejected"
		if approve {
			to, event, fact = domain.SupersessionApproved, "APPROVED", "approved"
		}
		err := scanSupersession(tx.QueryRow(ctx, `
			UPDATE run_supersession_requests
			SET status = $3::varchar, decided_by = $4, decided_at = now(), decision_note = NULLIF($5, ''),
			    approval_expires_at = CASE WHEN $3::text = 'APPROVED' THEN now() + $6::interval END,
			    version = version + 1, updated_at = now()
			WHERE request_id = $1 AND tenant_id = $2 RETURNING `+supersessionColumns,
			requestID, tenantID, string(to), principalID, strings.TrimSpace(note),
			fmt.Sprintf("%d seconds", int(supersessionApprovalWindow.Seconds()))), &q)
		if err != nil {
			return err
		}
		if err := s.appendSupersessionEvent(ctx, tx, &q, event, principalID, strings.TrimSpace(note)); err != nil {
			return err
		}
		return s.supersessionFact(ctx, tx, fact, &q, principalID, correlationID, nil)
	}, func() (int, any) { return 200, &q })
	if err != nil {
		return nil, mapSupersessionError(err)
	}
	return &q, nil
}

// CancelSupersession withdraws an open request (REQUESTED or APPROVED, before execution). Anyone authorised for the
// run's action may cancel; the event records who and why.
func (s *PgStore) CancelSupersession(ctx context.Context, tenantID, requestID, principalID, reason, correlationID string) (*domain.SupersessionRequest, error) {
	var q domain.SupersessionRequest
	err := s.withRLSResult(ctx, tenantID, func(tx pgx.Tx) error {
		if err := loadSupersessionForUpdate(ctx, tx, tenantID, requestID, &q); err != nil {
			return err
		}
		if err := domain.CheckExpectedVersion(ctx, q.Version); err != nil {
			return err
		}
		if q.Status != domain.SupersessionRequested && q.Status != domain.SupersessionApproved {
			return domain.ErrSupersessionInvalidState
		}
		if err := scanSupersession(tx.QueryRow(ctx, `
			UPDATE run_supersession_requests SET status = 'CANCELLED', decision_note = COALESCE(NULLIF($3, ''), decision_note),
			    version = version + 1, updated_at = now()
			WHERE request_id = $1 AND tenant_id = $2 RETURNING `+supersessionColumns,
			requestID, tenantID, strings.TrimSpace(reason)), &q); err != nil {
			return err
		}
		if err := s.appendSupersessionEvent(ctx, tx, &q, "CANCELLED", principalID, strings.TrimSpace(reason)); err != nil {
			return err
		}
		return s.supersessionFact(ctx, tx, "cancelled", &q, principalID, correlationID, nil)
	}, func() (int, any) { return 200, &q })
	if err != nil {
		return nil, mapSupersessionError(err)
	}
	return &q, nil
}

// GovernedSuccessorOf returns the EXECUTED request whose successor is runID, or nil when runID is not a governed
// successor.
func (s *PgStore) GovernedSuccessorOf(ctx context.Context, tenantID, runID string) (*domain.SupersessionRequest, error) {
	var q domain.SupersessionRequest
	found := false
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		err := scanSupersession(tx.QueryRow(ctx, `SELECT `+supersessionColumns+` FROM run_supersession_requests
			WHERE successor_run_id = $1 AND tenant_id = $2 AND status = 'EXECUTED'`, runID, tenantID), &q)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		found = err == nil
		return err
	})
	if err != nil {
		return nil, mapPgError(err)
	}
	if !found {
		return nil, nil
	}
	return &q, nil
}

// GetSupersession returns one request.
func (s *PgStore) GetSupersession(ctx context.Context, tenantID, requestID string) (*domain.SupersessionRequest, error) {
	var q domain.SupersessionRequest
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		err := scanSupersession(tx.QueryRow(ctx, `SELECT `+supersessionColumns+` FROM run_supersession_requests
			WHERE request_id = $1 AND tenant_id = $2`, requestID, tenantID), &q)
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.ErrSupersessionNotFound
		}
		return err
	})
	if err != nil {
		return nil, mapSupersessionError(err)
	}
	return &q, nil
}

// ListSupersessions returns a run's requests, newest first.
func (s *PgStore) ListSupersessions(ctx context.Context, tenantID, runID string) ([]domain.SupersessionRequest, error) {
	out := []domain.SupersessionRequest{}
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT `+supersessionColumns+` FROM run_supersession_requests
			WHERE run_id = $1 AND tenant_id = $2 ORDER BY created_at DESC, request_id`, runID, tenantID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var q domain.SupersessionRequest
			if err := scanSupersession(rows, &q); err != nil {
				return err
			}
			out = append(out, q)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, mapSupersessionError(err)
	}
	return out, nil
}

// ExecuteSupersession supersedes the certified run and creates the successor DRAFT run in one transaction, recording
// the period authorization the close service issued. periodAuthRef is mandatory: the caller obtains it BEFORE this
// call (a cross-service grant cannot join the transaction), and the grant is idempotent per request, so a retry after
// a failure here finds the same reference. A request already EXECUTED with the same reference returns its recorded
// result.
func (s *PgStore) ExecuteSupersession(ctx context.Context, tenantID, requestID, principalID, periodAuthRef, correlationID string) (*domain.ExecuteSupersessionResult, error) {
	if strings.TrimSpace(periodAuthRef) == "" {
		return nil, domain.ErrPeriodAuthorizationUnavailable
	}
	var q domain.SupersessionRequest
	var successor domain.ReconciliationRun
	err := s.withRLSResult(ctx, tenantID, func(tx pgx.Tx) error {
		// Same lock order as every run-level operation: account-day first, then the rows.
		var runID string
		if err := tx.QueryRow(ctx, `SELECT run_id::text FROM run_supersession_requests WHERE request_id = $1 AND tenant_id = $2`,
			requestID, tenantID).Scan(&runID); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return domain.ErrSupersessionNotFound
			}
			return err
		}
		if err := s.lockRunAccountDay(ctx, tx, tenantID, runID, accountLockExclusive); err != nil {
			return err
		}
		if err := loadSupersessionForUpdate(ctx, tx, tenantID, requestID, &q); err != nil {
			return err
		}
		if q.Status == domain.SupersessionExecuted {
			// Idempotent retry of the same execution.
			if q.PeriodAuthorizationRef != nil && *q.PeriodAuthorizationRef == periodAuthRef && q.SuccessorRunID != nil {
				return scanRun(tx.QueryRow(ctx, `SELECT `+runSelectColumns+` FROM reconciliation_runs
					WHERE run_id = $1 AND tenant_id = $2`, *q.SuccessorRunID, tenantID), &successor)
			}
			return domain.ErrSupersessionInvalidState
		}
		if q.Status != domain.SupersessionApproved {
			return domain.ErrSupersessionInvalidState
		}
		if q.ApprovalExpiresAt == nil || !time.Now().Before(*q.ApprovalExpiresAt) {
			return domain.ErrSupersessionExpired
		}
		if err := s.supersedeInTx(ctx, tx, tenantID, runID, principalID, correlationID, true, &successor); err != nil {
			return err
		}
		if err := scanSupersession(tx.QueryRow(ctx, `
			UPDATE run_supersession_requests
			SET status = 'EXECUTED', executed_by = $3, executed_at = now(), successor_run_id = $4,
			    period_authorization_ref = $5, version = version + 1, updated_at = now()
			WHERE request_id = $1 AND tenant_id = $2 RETURNING `+supersessionColumns,
			requestID, tenantID, principalID, successor.RunID, periodAuthRef), &q); err != nil {
			return err
		}
		if err := s.appendSupersessionEvent(ctx, tx, &q, "EXECUTED", principalID, periodAuthRef); err != nil {
			return err
		}
		original, err := s.loadRunInTx(ctx, tx, tenantID, runID)
		if err != nil {
			return err
		}
		if err := attachAmendmentRequest(ctx, tx, tenantID, original, requestID); err != nil {
			return err
		}
		affected, err := markDownstreamReview(ctx, tx, &q, original)
		if err != nil {
			return err
		}
		if affected == nil {
			affected = []string{}
		}
		return s.supersessionFact(ctx, tx, "executed", &q, principalID, correlationID, map[string]any{
			"successor_run_id":         successor.RunID,
			"period_authorization_ref": periodAuthRef,
			// D3.4: later runs that relied on the superseded run's items, now marked for review.
			"review_required_run_ids": affected,
		})
	}, func() (int, any) {
		return 201, &domain.ExecuteSupersessionResult{Request: &q, SuccessorRun: &successor}
	})
	if err != nil {
		return nil, mapSupersessionError(err)
	}
	s.log.Info("governed supersession executed", zap.String("request_id", requestID), zap.String("successor_run_id", successor.RunID))
	return &domain.ExecuteSupersessionResult{Request: &q, SuccessorRun: &successor}, nil
}

func mapSupersessionError(err error) error {
	for _, domainErr := range []error{
		domain.ErrSupersessionNotFound, domain.ErrSupersessionOpen, domain.ErrSupersessionNotCertified,
		domain.ErrSupersessionSeparationOfDuties, domain.ErrSupersessionFingerprintMismatch, domain.ErrSupersessionInvalidState, domain.ErrSupersessionExpired,
		domain.ErrPeriodAuthorizationUnavailable, domain.ErrRunNotFound, domain.ErrRunInvalidTransition,
		domain.ErrRunSuperseded, domain.ErrStaleVersion,
		domain.ErrReviewRequirementNotFound, domain.ErrReviewRequirementResolved, domain.ErrReviewResolverNotIndependent, domain.ErrReviewNoteRequired,
	} {
		if errors.Is(err, domainErr) {
			return err
		}
	}
	var pgErr interface{ SQLState() string }
	if errors.As(err, &pgErr) && pgErr.SQLState() == "23505" {
		// uq_run_supersession_open: a concurrent request got in first.
		return domain.ErrSupersessionOpen
	}
	return mapPgError(err)
}
