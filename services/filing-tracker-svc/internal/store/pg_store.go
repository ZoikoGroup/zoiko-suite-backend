package store

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"zoiko.io/filing-tracker-svc/internal/domain"
	"zoiko.io/filing-tracker-svc/internal/events"
	"zoiko.io/filing-tracker-svc/internal/middleware"
	"zoiko.io/filing-tracker-svc/internal/outbox"
)

// EventMeta is the request identity recorded on the event a write emits. The
// event is written to the transactional outbox inside the write's own
// transaction, so it exists if and only if the change committed.
type EventMeta struct {
	ActorID       string
	CorrelationID string
}

// Event types this store emits (topic, type and payload unchanged from the
// former direct publish in the handler).
const (
	EventFilingDue                = "filing.due"
	EventFilingRequirementUpdated = "filing.requirement.updated"
	EventFilingSubmitted          = "filing.submitted"
	EventFilingConfirmed          = "filing.confirmed"
	EventFilingOverdue            = "filing.overdue"
	EventFilingRejected           = "filing.rejected"
)

// requirementCols is the column list every read scans with scanRequirement.
const requirementCols = `filing_id, tenant_id, legal_entity_id, jurisdiction_id, filing_authority,
	       filing_type, period_key, due_date::text, status, submission_reference,
	       submitted_at, submitted_by, confirmation_reference, confirmed_at,
	       rejection_reason, notes, created_by, created_at, updated_at,
	       source_type, source_ref, submission_evidence_ref, confirmed_by,
	       confirmation_evidence_ref, rejected_at, rejected_by, rejection_evidence_ref, row_version`

func scanRequirement(row pgx.Row) (*domain.FilingRequirement, error) {
	var f domain.FilingRequirement
	var statusStr string
	if err := row.Scan(
		&f.FilingID, &f.TenantID, &f.LegalEntityID, &f.JurisdictionID, &f.FilingAuthority,
		&f.FilingType, &f.PeriodKey, &f.DueDate, &statusStr, &f.SubmissionReference,
		&f.SubmittedAt, &f.SubmittedBy, &f.ConfirmationReference, &f.ConfirmedAt,
		&f.RejectionReason, &f.Notes, &f.CreatedBy, &f.CreatedAt, &f.UpdatedAt,
		&f.SourceType, &f.SourceRef, &f.SubmissionEvidenceRef, &f.ConfirmedBy,
		&f.ConfirmationEvidenceRef, &f.RejectedAt, &f.RejectedBy, &f.RejectionEvidenceRef, &f.RowVersion,
	); err != nil {
		return nil, err
	}
	f.Status = domain.FilingStatus(statusStr)
	return &f, nil
}

// optional maps an empty string to SQL NULL.
func optional(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

type Store interface {
	Create(ctx context.Context, f *domain.FilingRequirement, meta EventMeta) error
	GetByID(ctx context.Context, id string) (*domain.FilingRequirement, error)
	List(ctx context.Context, filter domain.ListFilter) ([]domain.FilingRequirement, error)
	Update(ctx context.Context, f *domain.FilingRequirement, meta EventMeta) error
	Submit(ctx context.Context, id string, req *domain.SubmitFilingRequest, meta EventMeta) (*domain.FilingRequirement, error)
	// Confirm records the authority acknowledgement. meta.ActorID is the
	// confirming principal; it must differ from the submitter
	// (domain.ErrSegregationOfDuties), checked under the row lock.
	Confirm(ctx context.Context, id string, req *domain.ConfirmFilingRequest, meta EventMeta) (*domain.FilingRequirement, error)
	// Reject records that the authority rejected a submission. Like Confirm,
	// it needs a SUBMITTED filing and a principal other than the submitter.
	Reject(ctx context.Context, id string, req *domain.RejectFilingRequest, meta EventMeta) (*domain.FilingRequirement, error)
	MarkOverdue(ctx context.Context, id, todayStr string, meta EventMeta) (*domain.FilingRequirement, error)
}

type PgStore struct {
	pool *pgxpool.Pool
	// verifier fetches the vault object behind evidence and recomputes its digest. Nil means NOT_CONNECTED: evidence
	// can then never be marked VERIFIED (ZS-LEG-DEC-055 S8).
	verifier domain.ObjectVerifier
}

func NewPgStore(pool *pgxpool.Pool) *PgStore {
	return &PgStore{pool: pool}
}

// WithObjectVerifier wires the vault object verifier. Only a real vault client belongs here.
func (s *PgStore) WithObjectVerifier(v domain.ObjectVerifier) *PgStore {
	s.verifier = v
	return s
}

func (s *PgStore) setRLS(ctx context.Context, tx pgx.Tx) error {
	tenantID := middleware.GetTenantID(ctx)
	if tenantID == "" {
		return domain.ErrTenantMissing
	}
	_, err := tx.Exec(ctx, "SELECT set_config('app.tenant_id', $1, true)", tenantID)
	return err
}

// enqueue writes the event describing f's new state to the outbox using the
// caller's transaction.
func enqueue(ctx context.Context, tx pgx.Tx, eventType string, f *domain.FilingRequirement, meta EventMeta) error {
	id := uuid.NewString()
	// A10: the version is read back inside the transaction, after the write, so it is the one this event describes.
	var rv *int64
	var v int64
	if err := tx.QueryRow(ctx, `SELECT row_version FROM filing_requirements WHERE filing_id=$1`, f.FilingID).Scan(&v); err == nil {
		rv = &v
	}
	var evidence string
	switch {
	case f.RejectionEvidenceRef != nil && *f.RejectionEvidenceRef != "" && eventType == "filing.rejected":
		evidence = *f.RejectionEvidenceRef
	case f.ConfirmationEvidenceRef != nil && *f.ConfirmationEvidenceRef != "" && eventType == "filing.confirmed":
		evidence = *f.ConfirmationEvidenceRef
	case f.SubmissionEvidenceRef != nil && *f.SubmissionEvidenceRef != "" && eventType == "filing.submitted":
		evidence = *f.SubmissionEvidenceRef
	}
	envelope := events.BuildEvent(events.PublishParams{
		EventType: eventType, FilingID: f.FilingID, TenantID: f.TenantID,
		LegalEntityID: f.LegalEntityID, Jurisdiction: f.JurisdictionID, ActorID: meta.ActorID,
		CorrelationID: meta.CorrelationID, Payload: f,
	}, id, time.Now()).WithLegal(events.NewLegalFacts(rv, evidence))
	return outbox.Insert(ctx, tx, outbox.Event{
		OutboxEventID: id, AggregateType: "filing_requirement", AggregateID: f.FilingID,
		EventType: eventType, TenantID: f.TenantID, LegalEntityID: f.LegalEntityID,
		ActorID: meta.ActorID, CorrelationID: meta.CorrelationID, Payload: events.Canonical(envelope),
	})
}

func (s *PgStore) Create(ctx context.Context, f *domain.FilingRequirement, meta EventMeta) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := s.setRLS(ctx, tx); err != nil {
		return err
	}

	if f.FilingID == "" {
		f.FilingID = "ftrk-" + uuid.New().String()
	}
	f.TenantID = middleware.GetTenantID(ctx)
	now := time.Now().UTC()
	f.CreatedAt = now
	f.UpdatedAt = now
	if f.Status == "" {
		f.Status = domain.StatusScheduled
	}
	if f.FilingType == "" {
		f.FilingType = "VAT"
	}

	_, err = tx.Exec(ctx, `
		INSERT INTO filing_requirements
			(filing_id, tenant_id, legal_entity_id, jurisdiction_id, filing_authority,
			 filing_type, period_key, due_date, status, rejection_reason,
			 notes, created_by, created_at, updated_at, source_type, source_ref)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16)`,
		f.FilingID, f.TenantID, f.LegalEntityID, f.JurisdictionID, f.FilingAuthority,
		f.FilingType, f.PeriodKey, f.DueDate, string(f.Status), f.RejectionReason,
		f.Notes, f.CreatedBy, f.CreatedAt, f.UpdatedAt, f.SourceType, f.SourceRef,
	)
	if err != nil {
		if isUniqueViolation(err) {
			return domain.ErrDuplicateRequirement
		}
		return fmt.Errorf("insert filing requirement: %w", err)
	}
	if err := enqueue(ctx, tx, EventFilingDue, f, meta); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func (s *PgStore) GetByID(ctx context.Context, id string) (*domain.FilingRequirement, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := s.setRLS(ctx, tx); err != nil {
		return nil, err
	}

	f, err := scanRequirement(tx.QueryRow(ctx, `SELECT `+requirementCols+` FROM filing_requirements WHERE filing_id = $1`, id))
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, domain.ErrRequirementNotFound
		}
		return nil, err
	}
	_ = tx.Commit(ctx)
	return f, nil
}

func (s *PgStore) List(ctx context.Context, filter domain.ListFilter) ([]domain.FilingRequirement, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := s.setRLS(ctx, tx); err != nil {
		return nil, err
	}

	rows, err := tx.Query(ctx, `SELECT `+requirementCols+`
		FROM filing_requirements
		WHERE ($1 = '' OR legal_entity_id = $1)
		  AND ($2 = '' OR jurisdiction_id = $2)
		  AND ($3 = '' OR filing_authority = $3)
		  AND ($4 = '' OR status = $4)
		  AND ($5 = '' OR source_type = $5)
		  AND ($6 = '' OR source_ref = $6)
		ORDER BY due_date ASC, created_at DESC`,
		filter.LegalEntityID, filter.JurisdictionID, filter.FilingAuthority, filter.Status,
		filter.SourceType, filter.SourceRef,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []domain.FilingRequirement
	for rows.Next() {
		f, err := scanRequirement(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *f)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	_ = tx.Commit(ctx)
	return out, nil
}

func (s *PgStore) Update(ctx context.Context, f *domain.FilingRequirement, meta EventMeta) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := s.setRLS(ctx, tx); err != nil {
		return err
	}
	f.UpdatedAt = time.Now().UTC()

	if _, err := lockFilingVersion(ctx, tx, f.FilingID); err != nil {
		return err
	}
	err = tx.QueryRow(ctx, `
		UPDATE filing_requirements
		SET status=$1, notes=$2, updated_at=$3
		WHERE filing_id=$4 RETURNING row_version`,
		string(f.Status), f.Notes, f.UpdatedAt, f.FilingID,
	).Scan(&f.RowVersion)
	if err != nil {
		return fmt.Errorf("update filing requirement: %w", err)
	}
	if err := enqueue(ctx, tx, EventFilingRequirementUpdated, f, meta); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func (s *PgStore) Submit(ctx context.Context, id string, req *domain.SubmitFilingRequest, meta EventMeta) (*domain.FilingRequirement, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := s.setRLS(ctx, tx); err != nil {
		return nil, err
	}

	// The state is read under the row lock, so two concurrent submits cannot
	// both pass the check.
	f, err := scanRequirement(tx.QueryRow(ctx, `SELECT `+requirementCols+` FROM filing_requirements WHERE filing_id = $1 FOR UPDATE`, id))
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, domain.ErrRequirementNotFound
		}
		return nil, err
	}
	if err := checkExpectedVersion(ctx, f.RowVersion); err != nil {
		return nil, err
	}
	if f.Status == domain.StatusSubmitted || f.Status == domain.StatusConfirmed {
		return nil, domain.ErrAlreadySubmitted
	}

	// A resubmission after a rejection starts a fresh authority answer; the
	// rejection itself stays on the filing.rejected event.
	now := time.Now().UTC()
	f.Status = domain.StatusSubmitted
	f.SubmissionReference = &req.SubmissionReference
	f.SubmittedAt = &now
	f.SubmittedBy = &req.SubmittedBy
	f.SubmissionEvidenceRef = optional(req.EvidenceRef)
	f.RejectionReason, f.RejectedAt, f.RejectedBy, f.RejectionEvidenceRef = "", nil, nil, nil
	if req.Notes != "" {
		f.Notes = req.Notes
	}
	f.UpdatedAt = now

	err = tx.QueryRow(ctx, `
		UPDATE filing_requirements
		SET status=$1, submission_reference=$2, submitted_at=$3, submitted_by=$4, notes=$5, updated_at=$6,
		    submission_evidence_ref=$8, rejection_reason='', rejected_at=NULL, rejected_by=NULL, rejection_evidence_ref=NULL
		WHERE filing_id=$7 RETURNING row_version`,
		string(f.Status), f.SubmissionReference, f.SubmittedAt, f.SubmittedBy, f.Notes, f.UpdatedAt, id,
		f.SubmissionEvidenceRef,
	).Scan(&f.RowVersion)
	if err != nil {
		return nil, fmt.Errorf("submit filing requirement: %w", err)
	}
	if err := enqueue(ctx, tx, EventFilingSubmitted, f, meta); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return f, nil
}

func (s *PgStore) Confirm(ctx context.Context, id string, req *domain.ConfirmFilingRequest, meta EventMeta) (*domain.FilingRequirement, error) {
	f, err := s.GetByID(ctx, id)
	if err != nil {
		return nil, err
	}
	if f.Status == domain.StatusConfirmed {
		return nil, domain.ErrAlreadyConfirmed
	}

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := s.setRLS(ctx, tx); err != nil {
		return nil, err
	}

	// An authority acknowledgement confirms a submission: only a SUBMITTED
	// filing can be confirmed. Re-checked under the row lock, together with
	// segregation of duties: the submitter may not confirm their own filing.
	// Checking here (not only in the handler) closes the race where the same
	// principal submits and confirms concurrently.
	var current string
	var submittedBy *string
	var version int64
	if err := tx.QueryRow(ctx, `SELECT status, submitted_by, row_version FROM filing_requirements WHERE filing_id=$1 FOR UPDATE`, id).Scan(&current, &submittedBy, &version); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, domain.ErrRequirementNotFound
		}
		return nil, err
	}
	if err := checkExpectedVersion(ctx, version); err != nil {
		return nil, err
	}
	switch domain.FilingStatus(current) {
	case domain.StatusSubmitted:
	case domain.StatusConfirmed:
		return nil, domain.ErrAlreadyConfirmed
	default:
		return nil, domain.ErrNotSubmitted
	}
	if meta.ActorID == "" {
		return nil, domain.ErrActorRequired
	}
	if submittedBy != nil && *submittedBy == meta.ActorID {
		return nil, domain.ErrSegregationOfDuties
	}

	now := time.Now().UTC()
	actor := meta.ActorID
	f.Status = domain.StatusConfirmed
	f.ConfirmationReference = &req.ConfirmationReference
	f.ConfirmedAt = &now
	f.ConfirmedBy = &actor
	f.ConfirmationEvidenceRef = optional(req.EvidenceRef)
	if req.Notes != "" {
		f.Notes = req.Notes
	}
	f.UpdatedAt = now

	err = tx.QueryRow(ctx, `
		UPDATE filing_requirements
		SET status=$1, confirmation_reference=$2, confirmed_at=$3, notes=$4, updated_at=$5,
		    confirmed_by=$7, confirmation_evidence_ref=$8
		WHERE filing_id=$6 RETURNING row_version`,
		string(f.Status), f.ConfirmationReference, f.ConfirmedAt, f.Notes, f.UpdatedAt, id,
		f.ConfirmedBy, f.ConfirmationEvidenceRef,
	).Scan(&f.RowVersion)
	if err != nil {
		return nil, fmt.Errorf("confirm filing requirement: %w", err)
	}
	if err := enqueue(ctx, tx, EventFilingConfirmed, f, meta); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return f, nil
}

func (s *PgStore) Reject(ctx context.Context, id string, req *domain.RejectFilingRequest, meta EventMeta) (*domain.FilingRequirement, error) {
	if meta.ActorID == "" {
		return nil, domain.ErrActorRequired
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := s.setRLS(ctx, tx); err != nil {
		return nil, err
	}

	f, err := scanRequirement(tx.QueryRow(ctx, `SELECT `+requirementCols+` FROM filing_requirements WHERE filing_id = $1 FOR UPDATE`, id))
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, domain.ErrRequirementNotFound
		}
		return nil, err
	}
	if err := checkExpectedVersion(ctx, f.RowVersion); err != nil {
		return nil, err
	}
	if f.Status != domain.StatusSubmitted {
		return nil, domain.ErrNotSubmittedForRejection
	}
	if f.SubmittedBy != nil && *f.SubmittedBy == meta.ActorID {
		return nil, domain.ErrSegregationOfDuties
	}

	now := time.Now().UTC()
	actor := meta.ActorID
	f.Status = domain.StatusRejected
	f.RejectionReason = req.RejectionReason
	f.RejectedAt = &now
	f.RejectedBy = &actor
	f.RejectionEvidenceRef = optional(req.EvidenceRef)
	if req.Notes != "" {
		f.Notes = req.Notes
	}
	f.UpdatedAt = now

	err = tx.QueryRow(ctx, `
		UPDATE filing_requirements
		SET status=$1, rejection_reason=$2, rejected_at=$3, rejected_by=$4, rejection_evidence_ref=$5,
		    notes=$6, updated_at=$7
		WHERE filing_id=$8 RETURNING row_version`,
		string(f.Status), f.RejectionReason, f.RejectedAt, f.RejectedBy, f.RejectionEvidenceRef,
		f.Notes, f.UpdatedAt, id,
	).Scan(&f.RowVersion)
	if err != nil {
		return nil, fmt.Errorf("reject filing requirement: %w", err)
	}
	if err := enqueue(ctx, tx, EventFilingRejected, f, meta); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return f, nil
}

func (s *PgStore) MarkOverdue(ctx context.Context, id, todayStr string, meta EventMeta) (*domain.FilingRequirement, error) {
	f, err := s.GetByID(ctx, id)
	if err != nil {
		return nil, err
	}
	if f.Status == domain.StatusOverdue {
		return nil, domain.ErrAlreadyOverdue
	}
	if f.Status == domain.StatusSubmitted || f.Status == domain.StatusConfirmed {
		return f, nil
	}

	f.CheckOverdue(todayStr)
	f.UpdatedAt = time.Now().UTC()

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := s.setRLS(ctx, tx); err != nil {
		return nil, err
	}

	if _, err := lockFilingVersion(ctx, tx, id); err != nil {
		return nil, err
	}
	err = tx.QueryRow(ctx, `
		UPDATE filing_requirements
		SET status=$1, updated_at=$2
		WHERE filing_id=$3 RETURNING row_version`,
		string(f.Status), f.UpdatedAt, id,
	).Scan(&f.RowVersion)
	if err != nil {
		return nil, fmt.Errorf("mark filing overdue: %w", err)
	}
	// Only a transition to OVERDUE is an event (a not-yet-due filing is
	// written back unchanged, as before).
	if f.Status == domain.StatusOverdue {
		if err := enqueue(ctx, tx, EventFilingOverdue, f, meta); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return f, nil
}

// isUniqueViolation reports a Postgres 23505 (unique_violation).
func isUniqueViolation(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23505"
}
