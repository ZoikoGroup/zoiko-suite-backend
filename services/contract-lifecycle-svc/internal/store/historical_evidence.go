package store

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"zoiko.io/contract-lifecycle-svc/internal/domain"
	"zoiko.io/contract-lifecycle-svc/internal/middleware"
)

// HistoricalEvidenceStore is ZS-LEG-DEC-055 L17: restricted intake and independent review of historical execution
// evidence. Nothing here changes a contract's status, execution date or signature state.
type HistoricalEvidenceStore interface {
	IntakeHistoricalEvidence(ctx context.Context, contractID string, r domain.IntakeHistoricalEvidenceRequest, documentCheck string, a Audit) (*domain.HistoricalEvidence, error)
	// ReviewHistoricalEvidence honours the expected_version carried by ctx; the reviewer must not be the intaker.
	ReviewHistoricalEvidence(ctx context.Context, contractID, evidenceID string, r domain.ReviewHistoricalEvidenceRequest, a Audit) (*domain.HistoricalEvidence, error)
	GetHistoricalEvidence(ctx context.Context, contractID, evidenceID string) (*domain.HistoricalEvidence, error)
	ListHistoricalEvidence(ctx context.Context, contractID string) ([]domain.HistoricalEvidence, error)
}

var _ HistoricalEvidenceStore = (*PgStore)(nil)

const heColumns = `evidence_id, tenant_id, contract_id, legal_entity_id, source_reference, COALESCE(document_ref,''), COALESCE(document_sha256,''),
	document_check, COALESCE(executed_on_stated,''), description, provenance, verification_status, claims_valid_execution, quarantine_status,
	intaken_by, intaken_at, reviewed_by, reviewed_at, review_note, row_version`

func scanHE(row pgx.Row) (*domain.HistoricalEvidence, error) {
	var e domain.HistoricalEvidence
	if err := row.Scan(&e.EvidenceID, &e.TenantID, &e.ContractID, &e.LegalEntityID, &e.SourceReference, &e.DocumentRef, &e.DocumentSHA256,
		&e.DocumentCheck, &e.ExecutedOnStated, &e.Description, &e.Provenance, &e.VerificationStatus, &e.ClaimsValidExecution, &e.QuarantineStatus,
		&e.IntakenBy, &e.IntakenAt, &e.ReviewedBy, &e.ReviewedAt, &e.ReviewNote, &e.RowVersion); err != nil {
		return nil, err
	}
	e.Notice = domain.HistoricalNotice
	return &e, nil
}

func (s *PgStore) IntakeHistoricalEvidence(ctx context.Context, contractID string, r domain.IntakeHistoricalEvidenceRequest, documentCheck string, a Audit) (*domain.HistoricalEvidence, error) {
	if a.ActorID == "" {
		return nil, errors.New("historical evidence: actor is required")
	}
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	c, err := s.lockContractShared(ctx, tx, contractID)
	if err != nil {
		return nil, err
	}
	if documentCheck != "VERIFIED" {
		documentCheck = "NOT_CHECKED"
	}
	id := "che-" + uuid.NewString()
	e, err := scanHE(tx.QueryRow(ctx, `INSERT INTO contract_historical_evidence
		(evidence_id, tenant_id, contract_id, legal_entity_id, source_reference, document_ref, document_sha256, document_check, executed_on_stated, description, intaken_by, intaken_at)
		VALUES ($1,$2,$3,$4,$5,NULLIF($6,''),NULLIF($7,''),$8,NULLIF($9,''),$10,$11,$12) RETURNING `+heColumns,
		id, c.TenantID, c.ContractID, c.LegalEntityID, r.SourceReference, r.DocumentRef, r.DocumentSHA256, documentCheck, r.ExecutedOnStated, r.Description, a.ActorID, time.Now().UTC()))
	if err != nil {
		return nil, fmt.Errorf("insert historical evidence: %w", err)
	}
	if err := s.emitFact(ctx, tx, "contract.historical_evidence.intaken", c, a, e); err != nil {
		return nil, err
	}
	return e, tx.Commit(ctx)
}

func (s *PgStore) ReviewHistoricalEvidence(ctx context.Context, contractID, evidenceID string, r domain.ReviewHistoricalEvidenceRequest, a Audit) (*domain.HistoricalEvidence, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	c, err := s.lockContractShared(ctx, tx, contractID)
	if err != nil {
		return nil, err
	}
	cur, err := scanHE(tx.QueryRow(ctx, `SELECT `+heColumns+` FROM contract_historical_evidence WHERE evidence_id=$1 AND contract_id=$2 AND tenant_id=$3 FOR UPDATE`,
		evidenceID, contractID, c.TenantID))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, domain.ErrHistoricalEvidenceNotFound
	}
	if err != nil {
		return nil, err
	}
	if err := checkExpectedVersion(ctx, cur.RowVersion); err != nil {
		return nil, err
	}
	if cur.QuarantineStatus != domain.HistoricalQuarantined {
		return nil, domain.NewHistoricalError(409, domain.CodeHistoricalEvidenceFinal, "this historical evidence has already been reviewed")
	}
	if domain.SameSubject(a.ActorID, cur.IntakenBy) {
		return nil, domain.NewHistoricalError(403, domain.CodeHistoricalEvidenceSelfReview, "the person who recorded historical evidence may not review it")
	}
	next := domain.HistoricalRejected
	if r.Decision == domain.HistoricalDecisionRelease {
		next = domain.HistoricalReleased
	}
	e, err := scanHE(tx.QueryRow(ctx, `UPDATE contract_historical_evidence SET quarantine_status=$1, reviewed_by=$2, reviewed_at=now(), review_note=$3
		WHERE evidence_id=$4 AND tenant_id=$5 RETURNING `+heColumns, next, a.ActorID, strings.TrimSpace(r.Note), evidenceID, c.TenantID))
	if err != nil {
		return nil, err
	}
	if err := s.emitFact(ctx, tx, "contract.historical_evidence.reviewed", c, a, e); err != nil {
		return nil, err
	}
	return e, tx.Commit(ctx)
}

func (s *PgStore) GetHistoricalEvidence(ctx context.Context, contractID, evidenceID string) (*domain.HistoricalEvidence, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	e, err := scanHE(tx.QueryRow(ctx, `SELECT `+heColumns+` FROM contract_historical_evidence WHERE evidence_id=$1 AND contract_id=$2 AND tenant_id=$3`,
		evidenceID, contractID, middleware.GetTenantID(ctx)))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, domain.ErrHistoricalEvidenceNotFound
	}
	return e, err
}

func (s *PgStore) ListHistoricalEvidence(ctx context.Context, contractID string) ([]domain.HistoricalEvidence, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	rows, err := tx.Query(ctx, `SELECT `+heColumns+` FROM contract_historical_evidence WHERE contract_id=$1 AND tenant_id=$2 ORDER BY intaken_at, evidence_id`,
		contractID, middleware.GetTenantID(ctx))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []domain.HistoricalEvidence{}
	for rows.Next() {
		e, err := scanHE(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *e)
	}
	return out, rows.Err()
}
