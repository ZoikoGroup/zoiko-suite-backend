package store

import (
	"context"
	"errors"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"zoiko.io/contract-lifecycle-svc/internal/domain"
	"zoiko.io/contract-lifecycle-svc/internal/middleware"
)

// IPFeeStore is the persistence for LEG-11 fee tracking, separate from IPStore so the IP handlers and their
// doubles are untouched.
type IPFeeStore interface {
	AddIPFee(ctx context.Context, assetID string, r domain.AddIPFeeRequest, today string, au Audit) (*domain.IPFee, error)
	ListIPFees(ctx context.Context, assetID, today string) ([]domain.IPFee, error)
	// ListRegisterFees lists the entity's fees on live assets, soonest first. status is "", DUE, OVERDUE, PAID or WAIVED.
	ListRegisterFees(ctx context.Context, legalEntityID, status, today string) ([]domain.IPFee, error)
	PayIPFee(ctx context.Context, assetID, feeID string, r domain.PayIPFeeRequest, today string, au Audit) (*domain.IPFee, error)
	WaiveIPFee(ctx context.Context, assetID, feeID string, r domain.WaiveIPFeeRequest, today string, au Audit) (*domain.IPFee, error)
}

var _ IPFeeStore = (*PgStore)(nil)

const ipFeeColumns = `fee_id, asset_id, fee_type, description, amount::text, currency, TO_CHAR(due_date,'YYYY-MM-DD'),
	COALESCE(deadline_id,''), status, COALESCE(TO_CHAR(paid_on,'YYYY-MM-DD'),''), COALESCE(paid_by,''), COALESCE(payment_ref,''),
	COALESCE(waived_by,''), COALESCE(waive_reason,''), created_by, created_at`

func scanIPFee(r pgx.Row, today string) (*domain.IPFee, error) {
	var f domain.IPFee
	if err := r.Scan(&f.FeeID, &f.AssetID, &f.FeeType, &f.Description, &f.Amount, &f.Currency, &f.DueDate, &f.DeadlineID,
		&f.Status, &f.PaidOn, &f.PaidBy, &f.PaymentRef, &f.WaivedBy, &f.WaiveReason, &f.CreatedBy, &f.CreatedAt); err != nil {
		return nil, err
	}
	f.Derive(today)
	return &f, nil
}

func (s *PgStore) AddIPFee(ctx context.Context, assetID string, r domain.AddIPFeeRequest, today string, au Audit) (*domain.IPFee, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	a, err := lockIPAsset(ctx, tx, assetID, today)
	if err != nil {
		return nil, err
	}
	if a.Status.Final() {
		return nil, domain.ErrIPAssetWrongStatus
	}
	if r.DeadlineID != "" {
		var n int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM ip_asset_deadlines WHERE deadline_id = $1 AND asset_id = $2 AND tenant_id = $3`,
			r.DeadlineID, assetID, a.TenantID).Scan(&n); err != nil {
			return nil, err
		}
		if n == 0 {
			return nil, domain.ErrIPDeadlineNotFound
		}
	}
	fid := "ipf-" + uuid.NewString()
	if _, err := tx.Exec(ctx, `INSERT INTO ip_asset_fees (fee_id, tenant_id, asset_id, fee_type, description, amount, currency, due_date, deadline_id, created_by)
		VALUES ($1,$2,$3,$4,$5,$6::numeric,$7,$8::date,NULLIF($9,''),$10)`,
		fid, a.TenantID, assetID, r.FeeType, r.Description, r.Amount, r.Currency, r.DueDate, r.DeadlineID, au.ActorID); err != nil {
		return nil, err
	}
	f, err := scanIPFee(tx.QueryRow(ctx, `SELECT `+ipFeeColumns+` FROM ip_asset_fees WHERE fee_id = $1 AND tenant_id = $2`, fid, a.TenantID), today)
	if err != nil {
		return nil, err
	}
	if err := ipEmit(ctx, tx, a, "ip.fee_added", au, map[string]interface{}{"fee_id": fid, "fee_type": r.FeeType,
		"amount": r.Amount, "currency": r.Currency, "due_date": r.DueDate, "deadline_id": r.DeadlineID}); err != nil {
		return nil, err
	}
	return f, tx.Commit(ctx)
}

func (s *PgStore) ListIPFees(ctx context.Context, assetID, today string) ([]domain.IPFee, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	rows, err := tx.Query(ctx, `SELECT `+ipFeeColumns+` FROM ip_asset_fees WHERE asset_id = $1 AND tenant_id = $2 ORDER BY due_date, fee_id`,
		assetID, middleware.GetTenantID(ctx))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []domain.IPFee{}
	for rows.Next() {
		f, err := scanIPFee(rows, today)
		if err != nil {
			return nil, err
		}
		out = append(out, *f)
	}
	return out, rows.Err()
}

func (s *PgStore) ListRegisterFees(ctx context.Context, legalEntityID, status, today string) ([]domain.IPFee, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	rows, err := tx.Query(ctx, `SELECT f.fee_id, f.asset_id, f.fee_type, f.description, f.amount::text, f.currency, TO_CHAR(f.due_date,'YYYY-MM-DD'),
		COALESCE(f.deadline_id,''), f.status, COALESCE(TO_CHAR(f.paid_on,'YYYY-MM-DD'),''), COALESCE(f.paid_by,''), COALESCE(f.payment_ref,''),
		COALESCE(f.waived_by,''), COALESCE(f.waive_reason,''), f.created_by, f.created_at, a.title
		FROM ip_asset_fees f JOIN ip_assets a ON a.asset_id = f.asset_id AND a.tenant_id = f.tenant_id
		WHERE f.tenant_id = $1 AND a.legal_entity_id = $2 AND a.status NOT IN ('ABANDONED','ASSIGNED_OUT','EXPIRED','CANCELLED')
		  AND ($3 = '' OR CASE $3
		        WHEN 'OVERDUE' THEN f.status = 'DUE' AND f.due_date < $4::date
		        WHEN 'DUE' THEN f.status = 'DUE' AND f.due_date >= $4::date
		        ELSE f.status = $3 END)
		ORDER BY f.due_date, f.fee_id`, middleware.GetTenantID(ctx), legalEntityID, status, today)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []domain.IPFee{}
	for rows.Next() {
		var f domain.IPFee
		if err := rows.Scan(&f.FeeID, &f.AssetID, &f.FeeType, &f.Description, &f.Amount, &f.Currency, &f.DueDate, &f.DeadlineID,
			&f.Status, &f.PaidOn, &f.PaidBy, &f.PaymentRef, &f.WaivedBy, &f.WaiveReason, &f.CreatedBy, &f.CreatedAt, &f.AssetTitle); err != nil {
			return nil, err
		}
		f.Derive(today)
		out = append(out, f)
	}
	return out, rows.Err()
}

// settleIPFee locks a DUE fee of the asset, applies update, and records the event.
func (s *PgStore) settleIPFee(ctx context.Context, assetID, feeID, today string, au Audit, eventType string, detail map[string]interface{},
	update string, args ...interface{}) (*domain.IPFee, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	a, err := lockIPAsset(ctx, tx, assetID, today)
	if err != nil {
		return nil, err
	}
	cur, err := scanIPFee(tx.QueryRow(ctx, `SELECT `+ipFeeColumns+` FROM ip_asset_fees WHERE fee_id = $1 AND asset_id = $2 AND tenant_id = $3 FOR UPDATE`,
		feeID, assetID, a.TenantID), today)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, domain.ErrIPFeeNotFound
	}
	if err != nil {
		return nil, err
	}
	if cur.Status != "DUE" {
		return nil, domain.ErrIPFeeSettled
	}
	if _, err := tx.Exec(ctx, update, append([]interface{}{feeID, assetID, a.TenantID}, args...)...); err != nil {
		return nil, err
	}
	out, err := scanIPFee(tx.QueryRow(ctx, `SELECT `+ipFeeColumns+` FROM ip_asset_fees WHERE fee_id = $1 AND tenant_id = $2`, feeID, a.TenantID), today)
	if err != nil {
		return nil, err
	}
	detail["fee_id"], detail["amount"], detail["currency"] = feeID, cur.Amount, cur.Currency
	if err := ipEmit(ctx, tx, a, eventType, au, detail); err != nil {
		return nil, err
	}
	return out, tx.Commit(ctx)
}

// PayIPFee records a payment against its reference. It is allowed on an asset that has since been abandoned or
// assigned out: the money was owed and paid whatever became of the asset.
func (s *PgStore) PayIPFee(ctx context.Context, assetID, feeID string, r domain.PayIPFeeRequest, today string, au Audit) (*domain.IPFee, error) {
	return s.settleIPFee(ctx, assetID, feeID, today, au, "ip.fee_paid", map[string]interface{}{"paid_on": r.PaidOn, "payment_ref": r.PaymentRef},
		`UPDATE ip_asset_fees SET status = 'PAID', paid_on = $4::date, paid_by = $5, payment_ref = $6 WHERE fee_id = $1 AND asset_id = $2 AND tenant_id = $3`,
		r.PaidOn, au.ActorID, r.PaymentRef)
}

func (s *PgStore) WaiveIPFee(ctx context.Context, assetID, feeID string, r domain.WaiveIPFeeRequest, today string, au Audit) (*domain.IPFee, error) {
	return s.settleIPFee(ctx, assetID, feeID, today, au, "ip.fee_waived", map[string]interface{}{"reason": r.Reason},
		`UPDATE ip_asset_fees SET status = 'WAIVED', waived_by = $4, waived_at = now(), waive_reason = $5 WHERE fee_id = $1 AND asset_id = $2 AND tenant_id = $3`,
		au.ActorID, r.Reason)
}
