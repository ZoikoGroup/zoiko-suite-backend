package store

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"zoiko.io/corporate-actions-svc/internal/domain"
	"zoiko.io/corporate-actions-svc/internal/middleware"
)

// BeneficialOwnerStore is the persistence for LEG-03 beneficial-owner declarations.
type BeneficialOwnerStore interface {
	DeclareBeneficialOwner(ctx context.Context, b *domain.BeneficialOwner) error
	GetBeneficialOwner(ctx context.Context, id string) (*domain.BeneficialOwner, error)
	ListBeneficialOwners(ctx context.Context, legalEntityID, status string) ([]domain.BeneficialOwner, error)
	ConfirmBeneficialOwner(ctx context.Context, id, principalID, evidenceRef string) (*domain.BeneficialOwner, error)
	CeaseBeneficialOwner(ctx context.Context, id, principalID, ceasedOn, reason string) (*domain.BeneficialOwner, error)
	ReviewBeneficialOwners(ctx context.Context, legalEntityID, asOf string, thresholdPct float64) (*domain.BeneficialOwnerReview, error)
}

var _ BeneficialOwnerStore = (*PgStore)(nil)

const boColumns = `ubo_id, tenant_id, legal_entity_id, owner_type, owner_name, COALESCE(source_holder_id,''),
	ownership_percentage::float8, control_type, basis, status, COALESCE(evidence_ref,''), sanctions_screening_status,
	declared_by, declared_at, COALESCE(confirmed_by,''), confirmed_at, COALESCE(ceased_by,''), ceased_at,
	COALESCE(TO_CHAR(ceased_on,'YYYY-MM-DD'),''), COALESCE(cease_reason,''), row_version`

func scanBO(r rowScanner) (*domain.BeneficialOwner, error) {
	var b domain.BeneficialOwner
	var ot, ct, st string
	if err := r.Scan(&b.UboID, &b.TenantID, &b.LegalEntityID, &ot, &b.OwnerName, &b.SourceHolderID,
		&b.OwnershipPercentage, &ct, &b.Basis, &st, &b.EvidenceRef, &b.SanctionsScreeningStatus,
		&b.DeclaredBy, &b.DeclaredAt, &b.ConfirmedBy, &b.ConfirmedAt, &b.CeasedBy, &b.CeasedAt,
		&b.CeasedOn, &b.CeaseReason, &b.RowVersion); err != nil {
		return nil, err
	}
	b.OwnerType, b.ControlType, b.Status = domain.OwnerType(ot), domain.ControlType(ct), domain.BeneficialOwnerStatus(st)
	return &b, nil
}

func (s *PgStore) DeclareBeneficialOwner(ctx context.Context, b *domain.BeneficialOwner) error {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	b.UboID = "ubo-" + uuid.New().String()
	b.TenantID = middleware.GetTenantID(ctx)
	err = tx.QueryRow(ctx, `
		INSERT INTO beneficial_owner_declarations (ubo_id, tenant_id, legal_entity_id, owner_type, owner_name,
			source_holder_id, ownership_percentage, control_type, basis, declared_by)
		VALUES ($1,$2,$3,$4,$5,NULLIF($6,''),$7,$8,$9,$10)
		RETURNING status, sanctions_screening_status, declared_at, row_version`,
		b.UboID, b.TenantID, b.LegalEntityID, string(b.OwnerType), b.OwnerName, b.SourceHolderID,
		b.OwnershipPercentage, string(b.ControlType), b.Basis, b.DeclaredBy,
	).Scan(&b.Status, &b.SanctionsScreeningStatus, &b.DeclaredAt, &b.RowVersion)
	if err != nil {
		return fmt.Errorf("insert beneficial owner: %w", err)
	}
	if err := s.flushEvents(ctx, tx, b); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func (s *PgStore) GetBeneficialOwner(ctx context.Context, id string) (*domain.BeneficialOwner, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	b, err := scanBO(tx.QueryRow(ctx, `SELECT `+boColumns+` FROM beneficial_owner_declarations WHERE ubo_id=$1 AND tenant_id=$2`,
		id, middleware.GetTenantID(ctx)))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, domain.ErrBeneficialOwnerNotFound
	}
	return b, err
}

func listBOTx(ctx context.Context, tx pgx.Tx, legalEntityID, status string) ([]domain.BeneficialOwner, error) {
	rows, err := tx.Query(ctx, `SELECT `+boColumns+` FROM beneficial_owner_declarations
		WHERE tenant_id=$1 AND legal_entity_id=$2 AND ($3='' OR status=$3) ORDER BY declared_at, ubo_id`,
		middleware.GetTenantID(ctx), legalEntityID, status)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []domain.BeneficialOwner{}
	for rows.Next() {
		b, err := scanBO(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *b)
	}
	return out, rows.Err()
}

func (s *PgStore) ListBeneficialOwners(ctx context.Context, legalEntityID, status string) ([]domain.BeneficialOwner, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	return listBOTx(ctx, tx, legalEntityID, status)
}

// transition locks the declaration, checks its status and applies the update.
func (s *PgStore) boTransition(ctx context.Context, id string, from []domain.BeneficialOwnerStatus,
	check func(b *domain.BeneficialOwner) error, update string, args ...any) (*domain.BeneficialOwner, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	cur, err := scanBO(tx.QueryRow(ctx, `SELECT `+boColumns+` FROM beneficial_owner_declarations
		WHERE ubo_id=$1 AND tenant_id=$2 FOR UPDATE`, id, middleware.GetTenantID(ctx)))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, domain.ErrBeneficialOwnerNotFound
	}
	if err != nil {
		return nil, err
	}
	if err := CheckExpectedVersion(ctx, cur.RowVersion); err != nil {
		return nil, err
	}
	ok := false
	for _, f := range from {
		if cur.Status == f {
			ok = true
		}
	}
	if !ok {
		return nil, domain.ErrBeneficialOwnerStatus
	}
	if check != nil {
		if err := check(cur); err != nil {
			return nil, err
		}
	}
	full := append([]any{id, middleware.GetTenantID(ctx)}, args...)
	if _, err := tx.Exec(ctx, update, full...); err != nil {
		return nil, fmt.Errorf("update beneficial owner: %w", err)
	}
	out, err := scanBO(tx.QueryRow(ctx, `SELECT `+boColumns+` FROM beneficial_owner_declarations WHERE ubo_id=$1 AND tenant_id=$2`,
		id, middleware.GetTenantID(ctx)))
	if err != nil {
		return nil, err
	}
	if err := s.flushEvents(ctx, tx, out); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return out, nil
}

// ConfirmBeneficialOwner needs an evidence reference and a principal other than the one who declared it.
func (s *PgStore) ConfirmBeneficialOwner(ctx context.Context, id, principalID, evidenceRef string) (*domain.BeneficialOwner, error) {
	if evidenceRef == "" {
		return nil, domain.ErrBeneficialOwnerEvidence
	}
	return s.boTransition(ctx, id, []domain.BeneficialOwnerStatus{domain.BODeclared},
		func(b *domain.BeneficialOwner) error {
			if b.DeclaredBy == principalID {
				return domain.ErrSelfApprovalNotAllowed
			}
			return nil
		},
		`UPDATE beneficial_owner_declarations SET status='CONFIRMED', evidence_ref=$3, confirmed_by=$4, confirmed_at=now()
		 WHERE ubo_id=$1 AND tenant_id=$2`, evidenceRef, principalID)
}

func (s *PgStore) CeaseBeneficialOwner(ctx context.Context, id, principalID, ceasedOn, reason string) (*domain.BeneficialOwner, error) {
	return s.boTransition(ctx, id, []domain.BeneficialOwnerStatus{domain.BODeclared, domain.BOConfirmed}, nil,
		`UPDATE beneficial_owner_declarations SET status='CEASED', ceased_by=$3, ceased_at=now(), ceased_on=$4::date, cease_reason=$5
		 WHERE ubo_id=$1 AND tenant_id=$2`, principalID, ceasedOn, reason)
}

func (s *PgStore) ReviewBeneficialOwners(ctx context.Context, legalEntityID, asOf string, thresholdPct float64) (*domain.BeneficialOwnerReview, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	ct, err := capTableTx(ctx, tx, legalEntityID, asOf)
	if err != nil {
		return nil, err
	}
	decls, err := listBOTx(ctx, tx, legalEntityID, "")
	if err != nil {
		return nil, err
	}
	rev := domain.ReviewBeneficialOwners(*ct, decls, thresholdPct)
	return &rev, nil
}
