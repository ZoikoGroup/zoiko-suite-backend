package store

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"zoiko.io/corporate-actions-svc/internal/domain"
	"zoiko.io/corporate-actions-svc/internal/middleware"
)

type Store interface {
	CreateAction(ctx context.Context, a *domain.CorporateAction) error
	GetAction(ctx context.Context, id string) (*domain.CorporateAction, error)
	ListActions(ctx context.Context, legalEntityID, actionType, status string) ([]domain.CorporateAction, error)
	UpdateAction(ctx context.Context, a *domain.CorporateAction) error
	ExecuteAction(ctx context.Context, id string, req *domain.ExecuteCorporateActionRequest) (*domain.CorporateAction, error)
}

// dateColumns is the SELECT fragment for the three DATE columns, which MUST
// be read as text.
//
// effective_date/effective_from/effective_to are DATE columns, but
// domain.CorporateAction declares them as string / *string because the API
// contract is a plain "YYYY-MM-DD", not an RFC3339 timestamp. pgx happily
// ENCODEs a Go string into a DATE parameter on write (INSERT worked), but
// cannot DECODE a DATE into a *string on a plain SELECT — every read here
// failed with a scan error, surfaced generically as "failed to fetch
// corporate action" with no logged detail (same asymmetric read/write bug
// already fixed in contract-lifecycle-svc's and board-resolutions-svc's
// stores).
//
// TO_CHAR rather than ::TEXT so the format does not depend on the session's
// DateStyle. NULL effective_to passes through as NULL.
const effectiveDateColumn = `TO_CHAR(effective_date, 'YYYY-MM-DD')`
const effectiveDateColumns = `TO_CHAR(effective_from, 'YYYY-MM-DD'), TO_CHAR(effective_to, 'YYYY-MM-DD')`

type PgStore struct {
	pool *pgxpool.Pool
}

func NewPgStore(pool *pgxpool.Pool) *PgStore {
	return &PgStore{pool: pool}
}

func (s *PgStore) setRLS(ctx context.Context, tx pgx.Tx) error {
	tenantID := middleware.GetTenantID(ctx)
	if tenantID == "" {
		return domain.ErrTenantMissing
	}
	_, err := tx.Exec(ctx, "SELECT set_config('app.tenant_id', $1, true)", tenantID)
	return err
}

func (s *PgStore) CreateAction(ctx context.Context, a *domain.CorporateAction) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := s.setRLS(ctx, tx); err != nil {
		return err
	}

	if a.ActionID == "" {
		a.ActionID = "act-" + uuid.New().String()
	}
	a.TenantID = middleware.GetTenantID(ctx)
	now := time.Now().UTC()
	a.CreatedAt = now
	a.UpdatedAt = now
	a.RowVersion = 1
	if a.Status == "" {
		a.Status = domain.ActionStatusProposed
	}
	if a.EffectiveDate == "" {
		a.EffectiveDate = now.Format("2006-01-02")
	}
	if a.EffectiveFrom == "" {
		a.EffectiveFrom = a.EffectiveDate
	}
	var effectiveTo *string = a.EffectiveTo
	if effectiveTo != nil && *effectiveTo == "" {
		effectiveTo = nil
	}

	_, err = tx.Exec(ctx, `
		INSERT INTO corporate_actions
			(action_id, tenant_id, legal_entity_id, title, action_type, description, resolution_id,
			 effective_date, status, valuation_amount, currency, effective_from, effective_to,
			 created_by, created_at, updated_at)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16)`,
		a.ActionID, a.TenantID, a.LegalEntityID, a.Title, string(a.ActionType), a.Description, a.ResolutionID,
		a.EffectiveDate, string(a.Status), a.ValuationAmount, a.Currency, a.EffectiveFrom, effectiveTo,
		a.CreatedBy, a.CreatedAt, a.UpdatedAt,
	)
	if err != nil {
		return fmt.Errorf("insert corporate action: %w", err)
	}

	if err := s.flushEvents(ctx, tx, a); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func (s *PgStore) GetAction(ctx context.Context, id string) (*domain.CorporateAction, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := s.setRLS(ctx, tx); err != nil {
		return nil, err
	}

	var a domain.CorporateAction
	var atype, status string
	err = tx.QueryRow(ctx, `
		SELECT action_id, tenant_id, legal_entity_id, title, action_type, COALESCE(description,''), COALESCE(resolution_id,''),
		       `+effectiveDateColumn+`, status, valuation_amount, currency, executed_at, executed_by, document_vault_id,
		       `+effectiveDateColumns+`, created_by, created_at, updated_at, row_version
		FROM corporate_actions WHERE action_id = $1 AND tenant_id = $2`, id, middleware.GetTenantID(ctx),
	).Scan(
		&a.ActionID, &a.TenantID, &a.LegalEntityID, &a.Title, &atype, &a.Description, &a.ResolutionID,
		&a.EffectiveDate, &status, &a.ValuationAmount, &a.Currency, &a.ExecutedAt, &a.ExecutedBy, &a.DocumentVaultID,
		&a.EffectiveFrom, &a.EffectiveTo, &a.CreatedBy, &a.CreatedAt, &a.UpdatedAt, &a.RowVersion,
	)
	if err != nil {
		if errorsIs(err, pgx.ErrNoRows) {
			return nil, domain.ErrCorporateActionNotFound
		}
		return nil, err
	}
	a.ActionType = domain.ActionType(atype)
	a.Status = domain.ActionStatus(status)
	_ = tx.Commit(ctx)
	return &a, nil
}

func (s *PgStore) ListActions(ctx context.Context, legalEntityID, actionType, status string) ([]domain.CorporateAction, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := s.setRLS(ctx, tx); err != nil {
		return nil, err
	}

	rows, err := tx.Query(ctx, `
		SELECT action_id, tenant_id, legal_entity_id, title, action_type, COALESCE(description,''), COALESCE(resolution_id,''),
		       `+effectiveDateColumn+`, status, valuation_amount, currency, executed_at, executed_by, document_vault_id,
		       `+effectiveDateColumns+`, created_by, created_at, updated_at, row_version
		FROM corporate_actions
		WHERE tenant_id = $4
		  AND ($1 = '' OR legal_entity_id = $1)
		  AND ($2 = '' OR action_type = $2)
		  AND ($3 = '' OR status = $3)
		ORDER BY created_at DESC`, legalEntityID, actionType, status, middleware.GetTenantID(ctx),
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []domain.CorporateAction
	for rows.Next() {
		var a domain.CorporateAction
		var atype, stat string
		if err := rows.Scan(
			&a.ActionID, &a.TenantID, &a.LegalEntityID, &a.Title, &atype, &a.Description, &a.ResolutionID,
			&a.EffectiveDate, &stat, &a.ValuationAmount, &a.Currency, &a.ExecutedAt, &a.ExecutedBy, &a.DocumentVaultID,
			&a.EffectiveFrom, &a.EffectiveTo, &a.CreatedBy, &a.CreatedAt, &a.UpdatedAt, &a.RowVersion,
		); err != nil {
			return nil, err
		}
		a.ActionType = domain.ActionType(atype)
		a.Status = domain.ActionStatus(stat)
		out = append(out, a)
	}
	_ = tx.Commit(ctx)
	return out, nil
}

func (s *PgStore) UpdateAction(ctx context.Context, a *domain.CorporateAction) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := s.setRLS(ctx, tx); err != nil {
		return err
	}

	a.UpdatedAt = time.Now().UTC()
	var effectiveTo *string = a.EffectiveTo
	if effectiveTo != nil && *effectiveTo == "" {
		effectiveTo = nil
	}

	// A caller that sent expected_version has the row locked and compared before anything changes. One that did not
	// is not locked first, exactly as before.
	if _, ok := ExpectedVersion(ctx); ok {
		var current int64
		if err := tx.QueryRow(ctx, `SELECT row_version FROM corporate_actions WHERE action_id=$1 AND tenant_id=$2 FOR UPDATE`,
			a.ActionID, middleware.GetTenantID(ctx)).Scan(&current); err != nil {
			if errorsIs(err, pgx.ErrNoRows) {
				return domain.ErrCorporateActionNotFound
			}
			return err
		}
		if err := CheckExpectedVersion(ctx, current); err != nil {
			return err
		}
	}

	err = tx.QueryRow(ctx, `
		UPDATE corporate_actions
		SET title=$1, action_type=$2, description=$3, resolution_id=$4, effective_date=$5,
		    status=$6, valuation_amount=$7, currency=$8, effective_to=$9, updated_at=$10
		WHERE action_id=$11 AND tenant_id=$12
		RETURNING row_version`,
		a.Title, string(a.ActionType), a.Description, a.ResolutionID, a.EffectiveDate,
		string(a.Status), a.ValuationAmount, a.Currency, effectiveTo, a.UpdatedAt, a.ActionID, middleware.GetTenantID(ctx),
	).Scan(&a.RowVersion)
	if err != nil {
		if errorsIs(err, pgx.ErrNoRows) {
			return domain.ErrCorporateActionNotFound
		}
		return fmt.Errorf("update corporate action: %w", err)
	}

	if err := s.flushEvents(ctx, tx, a); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// ExecuteAction moves PROPOSED/BOARD_APPROVED -> EXECUTED inside a single
// transaction with a FOR UPDATE row lock, eliminating the TOCTOU race the
// previous two-transaction design allowed (GetAction in txn-1, write in
// txn-2 — another caller could execute between them). The explicit
// tenant_id predicate is the same belt-and-braces already present in
// contract-lifecycle-svc and board-resolutions-svc.
func (s *PgStore) ExecuteAction(ctx context.Context, id string, req *domain.ExecuteCorporateActionRequest) (*domain.CorporateAction, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := s.setRLS(ctx, tx); err != nil {
		return nil, err
	}

	// Lock the row inside this transaction — the status check and the write
	// must be atomic to prevent concurrent double-execution.
	var a domain.CorporateAction
	var atype, status string
	err = tx.QueryRow(ctx, `
		SELECT action_id, tenant_id, legal_entity_id, title, action_type, COALESCE(description,''), COALESCE(resolution_id,''),
		       `+effectiveDateColumn+`, status, valuation_amount, currency, executed_at, executed_by, document_vault_id,
		       `+effectiveDateColumns+`, created_by, created_at, updated_at, row_version
		FROM corporate_actions WHERE action_id = $1 AND tenant_id = $2 FOR UPDATE`,
		id, middleware.GetTenantID(ctx),
	).Scan(
		&a.ActionID, &a.TenantID, &a.LegalEntityID, &a.Title, &atype, &a.Description, &a.ResolutionID,
		&a.EffectiveDate, &status, &a.ValuationAmount, &a.Currency, &a.ExecutedAt, &a.ExecutedBy, &a.DocumentVaultID,
		&a.EffectiveFrom, &a.EffectiveTo, &a.CreatedBy, &a.CreatedAt, &a.UpdatedAt, &a.RowVersion,
	)
	if err != nil {
		if errorsIs(err, pgx.ErrNoRows) {
			return nil, domain.ErrCorporateActionNotFound
		}
		return nil, err
	}
	a.ActionType = domain.ActionType(atype)
	a.Status = domain.ActionStatus(status)
	if err := CheckExpectedVersion(ctx, a.RowVersion); err != nil {
		return nil, err
	}

	if a.Status == domain.ActionStatusExecuted {
		return nil, domain.ErrActionAlreadyExecuted
	}

	// L20 cap-table certification gate (design G1), inside this transaction and under the action row lock so the check and the
	// act cannot be separated by a register change. Not requested (nil) means ungated; shadow mode never refuses.
	if gr := capTableGateFrom(ctx); gr != nil && gr.ActionTypes[atype] {
		if gerr := applyCapTableGate(ctx, tx, gr, a.LegalEntityID, a.EffectiveDate); gerr != nil {
			var ref *CapTableGateRefusal
			if errors.As(gerr, &ref) && ref.Usable.Healed {
				// the stale certification was found out and invalidated: keep that record although the action is refused
				_ = tx.Commit(ctx)
			}
			return nil, gerr
		}
	}

	now := time.Now().UTC()
	a.Status = domain.ActionStatusExecuted
	a.ExecutedBy = &req.ExecutedBy
	a.ExecutedAt = &now
	a.DocumentVaultID = req.DocumentVaultID
	a.UpdatedAt = now

	err = tx.QueryRow(ctx, `
		UPDATE corporate_actions
		SET status=$1, executed_by=$2, executed_at=$3, document_vault_id=$4, updated_at=$5
		WHERE action_id=$6 AND tenant_id=$7
		RETURNING row_version`,
		string(a.Status), a.ExecutedBy, a.ExecutedAt, a.DocumentVaultID, a.UpdatedAt, id, middleware.GetTenantID(ctx),
	).Scan(&a.RowVersion)
	if err != nil {
		return nil, err
	}

	if err := s.flushEvents(ctx, tx, &a); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return &a, nil
}

func errorsIs(err, target error) bool {
	return err == target || (err != nil && err.Error() == target.Error())
}
