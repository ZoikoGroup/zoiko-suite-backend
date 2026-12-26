package store

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"zoiko.io/corporate-actions-svc/internal/domain"
	"zoiko.io/corporate-actions-svc/internal/middleware"
)

// CTO directive Q5: independent attestation of share register filings. The independence rule is applied here under
// the register change's row lock (the handler applies it first so a refusal costs no vault call), and the database
// repeats it in share_filing_independence_guard.

// isIndependenceViolation recognises the database guard's refusal.
func isIndependenceViolation(err error) bool {
	var pe *pgconn.PgError
	return errors.As(err, &pe) && pe.Code == "23514" && strings.HasPrefix(pe.Message, "independent_attestation_required")
}

func mapAttestationInsertErr(err error, what string) error {
	switch {
	case isUniqueViolation(err, "uq_share_filing_answer"):
		return domain.ErrShareFilingAnswered
	case isIndependenceViolation(err):
		return domain.ErrAttestationNotIndependent
	}
	return fmt.Errorf("%s: %w", what, err)
}

// loadSubmission reads the submission a command is about, within the change it must belong to.
func loadSubmission(ctx context.Context, tx pgx.Tx, subject domain.ShareFilingSubject, id, filingID string) (*domain.ShareFiling, error) {
	sub, err := scanShareFiling(tx.QueryRow(ctx, `SELECT `+shareFilingColumns+` FROM share_register_filings
		WHERE filing_id = $1 AND tenant_id = $2 AND subject_type = $3 AND subject_id = $4`,
		filingID, middleware.GetTenantID(ctx), string(subject), id))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, domain.ErrShareFilingNotFound
	}
	if err != nil {
		return nil, err
	}
	if sub.Kind != domain.FilingKindSubmission {
		return nil, domain.ErrShareFilingNotASubmit
	}
	return sub, nil
}

func callbackWorkloads(ctx context.Context, tx pgx.Tx, filingID string) ([]string, error) {
	rows, err := tx.Query(ctx, `SELECT DISTINCT source_workload FROM share_filing_transport_events
		WHERE tenant_id = $1 AND filing_id = $2`, middleware.GetTenantID(ctx), filingID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var w string
		if err := rows.Scan(&w); err != nil {
			return nil, err
		}
		out = append(out, w)
	}
	return out, rows.Err()
}

func loadFilingContext(ctx context.Context, tx pgx.Tx, sub *domain.ShareFiling, preparedBy string) (*domain.FilingContext, error) {
	w, err := callbackWorkloads(ctx, tx, sub.FilingID)
	if err != nil {
		return nil, err
	}
	return &domain.FilingContext{Submission: *sub, SubjectPreparedBy: preparedBy, CallbackWorkloads: w}, nil
}

// FilingAttestationContext reads the people on a submission, for the handler's independence check.
func (s *PgStore) FilingAttestationContext(ctx context.Context, subject domain.ShareFilingSubject, id, filingID string) (*domain.FilingContext, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	ref, err := loadSubject(ctx, tx, evidenceSubjectOf(subject), id, false)
	if err != nil {
		return nil, err
	}
	sub, err := loadSubmission(ctx, tx, subject, id, filingID)
	if err != nil {
		return nil, err
	}
	return loadFilingContext(ctx, tx, sub, ref.PreparedBy)
}

const reviewColumns = `review_id, tenant_id, legal_entity_id, filing_id, subject_type, subject_id, submission_id, scope,
	authority_reference, received_at, document_hash, source_artifact_ref, document_check, reviewed_by, COALESCE(on_behalf_of,''), recorded_at`

func scanReview(r rowScanner) (*domain.ShareFilingReview, error) {
	var v domain.ShareFilingReview
	if err := r.Scan(&v.ReviewID, &v.TenantID, &v.LegalEntityID, &v.FilingID, &v.SubjectType, &v.SubjectID, &v.SubmissionID, &v.Scope,
		&v.AuthorityReference, &v.ReceivedAt, &v.DocumentHash, &v.SourceArtifactRef, &v.DocumentCheck, &v.ReviewedBy, &v.OnBehalfOf,
		&v.RecordedAt); err != nil {
		return nil, err
	}
	return &v, nil
}

// ReviewShareFiling records a second person's review of the source artifact an acknowledgement will rest on. The
// reviewer must be independent of everyone already on the submission. The handler has already had the vault confirm
// the artifact, so the review is stored as VERIFIED.
func (s *PgStore) ReviewShareFiling(ctx context.Context, subject domain.ShareFilingSubject, id, filingID, principalID string, req domain.ReviewShareFilingRequest) (*domain.ShareFilingReview, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	ref, filingType, err := lockFilingSubject(ctx, tx, subject, id)
	if err != nil {
		return nil, err
	}
	sub, err := loadSubmission(ctx, tx, subject, id, filingID)
	if err != nil {
		return nil, err
	}
	if req.SubmissionID != sub.FilingID || req.Scope != filingType {
		return nil, domain.ErrFilingCorrelation
	}
	var answered bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM share_register_filings WHERE tenant_id = $1 AND answers_filing_id = $2)`,
		middleware.GetTenantID(ctx), sub.FilingID).Scan(&answered); err != nil {
		return nil, err
	}
	if answered {
		return nil, domain.ErrShareFilingAnswered
	}
	fc, err := loadFilingContext(ctx, tx, sub, ref.PreparedBy)
	if err != nil {
		return nil, err
	}
	if err := domain.CheckIndependentAttestation(domain.Identity{Subject: principalID, ActingFor: req.ActingFor}, fc.Involved()); err != nil {
		return nil, err
	}
	rv, err := scanReview(tx.QueryRow(ctx, `INSERT INTO share_filing_reviews (review_id, tenant_id, legal_entity_id, filing_id, subject_type,
		subject_id, submission_id, scope, authority_reference, received_at, document_hash, source_artifact_ref, document_check, reviewed_by, on_behalf_of)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,'VERIFIED',$13,NULLIF($14,'')) RETURNING `+reviewColumns,
		"srv-"+uuid.New().String(), middleware.GetTenantID(ctx), ref.LegalEntityID, sub.FilingID, string(subject), id, req.SubmissionID,
		req.Scope, req.AuthorityReference, req.ReceivedTime(), req.DocumentHash, req.SourceArtifactRef, principalID, req.ActingFor))
	if err != nil {
		return nil, fmt.Errorf("insert share filing review: %w", err)
	}
	if err := s.flushEvents(ctx, tx, rv); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return rv, nil
}

// AcknowledgeShareFiling records the registry's answer to one submission as a manual attestation. The submission
// must be the one of this change and is answered once; the answer must state the filing it answers and its scope,
// cite a second-person review of the source artifact and repeat exactly what that review verified; and the person
// attesting must be independent of the submitter, the preparers, any registry callback identity and the reviewer.
func (s *PgStore) AcknowledgeShareFiling(ctx context.Context, subject domain.ShareFilingSubject, id, filingID, principalID string, req domain.AcknowledgeShareFilingRequest) (*domain.ShareFiling, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	ref, filingType, err := lockFilingSubject(ctx, tx, subject, id)
	if err != nil {
		return nil, err
	}
	tenant := middleware.GetTenantID(ctx)
	sub, err := loadSubmission(ctx, tx, subject, id, filingID)
	if err != nil {
		return nil, err
	}
	if req.SubmissionID != sub.FilingID || req.Scope != filingType {
		return nil, domain.ErrFilingCorrelation
	}
	rv, err := scanReview(tx.QueryRow(ctx, `SELECT `+reviewColumns+` FROM share_filing_reviews
		WHERE review_id = $1 AND tenant_id = $2 AND filing_id = $3`, req.ReviewID, tenant, sub.FilingID))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, domain.ErrAckReviewRequired
	}
	if err != nil {
		return nil, err
	}
	if !rv.Matches(req) {
		return nil, domain.ErrAckReviewMismatch
	}
	fc, err := loadFilingContext(ctx, tx, sub, ref.PreparedBy)
	if err != nil {
		return nil, err
	}
	involved := append(fc.Involved(), domain.InvolvedParty{Stage: "reviewer", Identity: domain.Identity{Subject: rv.ReviewedBy, ActingFor: rv.OnBehalfOf}})
	if err := domain.CheckIndependentAttestation(domain.Identity{Subject: principalID, ActingFor: req.ActingFor}, involved); err != nil {
		return nil, err
	}
	f, err := scanShareFiling(tx.QueryRow(ctx, `INSERT INTO share_register_filings (filing_id, tenant_id, legal_entity_id, subject_type,
		subject_id, filing_type, kind, outcome, registry_ref, occurred_on, reason, answers_filing_id, recorded_by, on_behalf_of,
		review_id, reviewed_by, authority_reference, received_at, document_hash, source_artifact_ref)
		VALUES ($1,$2,$3,$4,$5,$6,'ACKNOWLEDGEMENT',$7,$8,$9::date,NULLIF($10,''),$11,$12,NULLIF($13,''),$14,$15,$16,$17,$18,$19)
		RETURNING `+shareFilingColumns,
		"sfl-"+uuid.New().String(), tenant, ref.LegalEntityID, string(subject), id, filingType, req.Outcome, req.RegistryRef,
		req.DecidedOn, req.Reason, filingID, principalID, req.ActingFor, rv.ReviewID, rv.ReviewedBy, rv.AuthorityReference,
		rv.ReceivedAt, rv.DocumentHash, rv.SourceArtifactRef))
	if err != nil {
		return nil, mapAttestationInsertErr(err, "insert share filing acknowledgement")
	}
	if f.Outcome == domain.FilingRejected {
		if err := invalidateOnRegistryRejection(ctx, tx, subject, id, ref.LegalEntityID, f.FilingID, principalID); err != nil {
			return nil, err
		}
	}
	if err := s.flushEvents(ctx, tx, f); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return f, nil
}

// ResolveShareFiling closes a submission whose outcome is unknown (PENDING) as never received by the registry. It is
// the only thing besides the registry's answer that lets the change be filed again, and it needs the same
// independent person: the one who recorded the timeout cannot declare it resolved.
func (s *PgStore) ResolveShareFiling(ctx context.Context, subject domain.ShareFilingSubject, id, filingID, principalID string, req domain.ResolveShareFilingRequest) (*domain.ShareFiling, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	ref, filingType, err := lockFilingSubject(ctx, tx, subject, id)
	if err != nil {
		return nil, err
	}
	tenant := middleware.GetTenantID(ctx)
	sub, err := loadSubmission(ctx, tx, subject, id, filingID)
	if err != nil {
		return nil, err
	}
	if sub.Outcome != domain.FilingPending {
		return nil, domain.ErrShareFilingNotPending
	}
	fc, err := loadFilingContext(ctx, tx, sub, ref.PreparedBy)
	if err != nil {
		return nil, err
	}
	if err := domain.CheckIndependentAttestation(domain.Identity{Subject: principalID, ActingFor: req.ActingFor}, fc.Involved()); err != nil {
		return nil, err
	}
	f, err := scanShareFiling(tx.QueryRow(ctx, `INSERT INTO share_register_filings (filing_id, tenant_id, legal_entity_id, subject_type,
		subject_id, filing_type, kind, outcome, registry_ref, occurred_on, reason, answers_filing_id, recorded_by, on_behalf_of)
		VALUES ($1,$2,$3,$4,$5,$6,'RESOLUTION','NOT_RECEIVED',NULLIF($7,''),$8::date,$9,$10,$11,NULLIF($12,'')) RETURNING `+shareFilingColumns,
		"sfl-"+uuid.New().String(), tenant, ref.LegalEntityID, string(subject), id, filingType, req.RegistryRef, req.ResolvedOn,
		req.Reason, filingID, principalID, req.ActingFor))
	if err != nil {
		return nil, mapAttestationInsertErr(err, "insert share filing resolution")
	}
	if err := s.flushEvents(ctx, tx, f); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return f, nil
}

const transportColumns = `t.transport_event_id, t.tenant_id, t.legal_entity_id, t.filing_id, t.callback_id, COALESCE(t.registry_ref,''),
	t.transport_status, COALESCE(t.reported_outcome,''), t.occurred_at, t.payload_digest, t.source_workload, COALESCE(t.correlation_id,''), t.recorded_at`

func scanTransport(r rowScanner) (*domain.TransportEvent, error) {
	var e domain.TransportEvent
	if err := r.Scan(&e.TransportEventID, &e.TenantID, &e.LegalEntityID, &e.FilingID, &e.CallbackID, &e.RegistryRef, &e.TransportStatus,
		&e.ReportedOutcome, &e.OccurredAt, &e.PayloadDigest, &e.SourceWorkload, &e.CorrelationID, &e.RecordedAt); err != nil {
		return nil, err
	}
	return &e, nil
}

// RecordRegistryCallback records transport evidence from an authenticated registry callback. It writes one
// append-only transport row and nothing else: no acknowledgement, no acceptance, no change to the register change.
// The callback must name a submission of this tenant, the same change the submission was for, and (when both have
// one) the same registry reference; otherwise it is refused. The same callback_id again records nothing and is
// reported as a duplicate.
func (s *PgStore) RecordRegistryCallback(ctx context.Context, cb domain.RegistryCallback, workloadID, payloadDigest, correlationID string) (*domain.TransportEvent, bool, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	tenant := middleware.GetTenantID(ctx)
	sub, err := scanShareFiling(tx.QueryRow(ctx, `SELECT `+shareFilingColumns+` FROM share_register_filings
		WHERE filing_id = $1 AND tenant_id = $2 FOR SHARE`, cb.FilingID, tenant))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, false, domain.ErrShareFilingNotFound
	}
	if err != nil {
		return nil, false, err
	}
	if sub.Kind != domain.FilingKindSubmission || sub.SubjectID != cb.SubjectID ||
		(sub.RegistryRef != "" && cb.RegistryRef != "" && !strings.EqualFold(sub.RegistryRef, cb.RegistryRef)) {
		return nil, false, domain.ErrCallbackCorrelation
	}
	ev, err := scanTransport(tx.QueryRow(ctx, `INSERT INTO share_filing_transport_events (transport_event_id, tenant_id, legal_entity_id, filing_id,
		callback_id, registry_ref, transport_status, reported_outcome, occurred_at, payload_digest, source_workload, correlation_id)
		VALUES ($1,$2,$3,$4,$5,NULLIF($6,''),$7,NULLIF($8,''),$9::timestamptz,$10,$11,NULLIF($12,''))
		ON CONFLICT ON CONSTRAINT uq_share_filing_transport_callback DO NOTHING
		RETURNING `+strings.ReplaceAll(transportColumns, "t.", ""),
		"stp-"+uuid.New().String(), tenant, sub.LegalEntityID, sub.FilingID, cb.CallbackID, cb.RegistryRef, cb.TransportStatus,
		cb.ReportedOutcome, cb.OccurredAt, payloadDigest, workloadID, correlationID))
	if errors.Is(err, pgx.ErrNoRows) {
		// Already recorded: report it, write nothing, announce nothing.
		ev, err = scanTransport(tx.QueryRow(ctx, `SELECT `+transportColumns+` FROM share_filing_transport_events t
			WHERE t.tenant_id = $1 AND t.filing_id = $2 AND t.callback_id = $3`, tenant, sub.FilingID, cb.CallbackID))
		if err != nil {
			return nil, false, err
		}
		return ev, true, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("insert share filing transport event: %w", err)
	}
	if err := s.flushEvents(ctx, tx, ev); err != nil {
		return nil, false, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, false, err
	}
	return ev, false, nil
}

func (s *PgStore) ListFilingTransportEvents(ctx context.Context, subject domain.ShareFilingSubject, id string) ([]domain.TransportEvent, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := loadSubject(ctx, tx, evidenceSubjectOf(subject), id, false); err != nil {
		return nil, err
	}
	rows, err := tx.Query(ctx, `SELECT `+transportColumns+` FROM share_filing_transport_events t
		JOIN share_register_filings f ON f.filing_id = t.filing_id AND f.tenant_id = t.tenant_id
		WHERE t.tenant_id = $1 AND f.subject_type = $2 AND f.subject_id = $3 ORDER BY t.recorded_at, t.transport_event_id`,
		middleware.GetTenantID(ctx), string(subject), id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []domain.TransportEvent{}
	for rows.Next() {
		e, err := scanTransport(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *e)
	}
	return out, rows.Err()
}

// ListShareFilingReviews lists the second-person reviews recorded against the submissions of one register change,
// oldest first. filingID narrows it to one submission ("" lists them all). A review is a recorded fact about a source
// artifact: it is not an acknowledgement, and an acknowledgement that cites it is a separate filing.
func (s *PgStore) ListShareFilingReviews(ctx context.Context, subject domain.ShareFilingSubject, id, filingID string) ([]domain.ShareFilingReview, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := loadSubject(ctx, tx, evidenceSubjectOf(subject), id, false); err != nil {
		return nil, err
	}
	rows, err := tx.Query(ctx, `SELECT `+reviewColumns+` FROM share_filing_reviews
		WHERE tenant_id = $1 AND subject_type = $2 AND subject_id = $3 AND ($4 = '' OR submission_id = $4)
		ORDER BY recorded_at, review_id`, middleware.GetTenantID(ctx), string(subject), id, filingID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []domain.ShareFilingReview{}
	for rows.Next() {
		v, err := scanReview(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *v)
	}
	return out, rows.Err()
}

// ConsumeCallbackNonce records that a signed registry callback used (tenant, keyID, nonce) at now, remembered until
// expiresAt, and reports whether it was fresh. A nonce already recorded and not yet expired is a replay (false).
// An expired row of the same triple is re-claimed in place. Expired rows of this tenant are pruned, at most 100 per call.
func (s *PgStore) ConsumeCallbackNonce(ctx context.Context, keyID, nonce string, now, expiresAt time.Time) (bool, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	tenant := middleware.GetTenantID(ctx)
	if _, err := tx.Exec(ctx, `DELETE FROM registry_callback_nonces WHERE ctid IN
		(SELECT ctid FROM registry_callback_nonces WHERE tenant_id = $1 AND expires_at <= $2 LIMIT 100)`, tenant, now); err != nil {
		return false, fmt.Errorf("prune callback nonces: %w", err)
	}
	var one int
	err = tx.QueryRow(ctx, `INSERT INTO registry_callback_nonces (tenant_id, key_id, nonce, first_seen_at, expires_at)
		VALUES ($1,$2,$3,$4,$5)
		ON CONFLICT (tenant_id, key_id, nonce) DO UPDATE SET first_seen_at = EXCLUDED.first_seen_at, expires_at = EXCLUDED.expires_at
		WHERE registry_callback_nonces.expires_at <= EXCLUDED.first_seen_at
		RETURNING 1`, tenant, keyID, nonce, now, expiresAt).Scan(&one)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("record callback nonce: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return false, err
	}
	return true, nil
}
