package store

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"zoiko.io/contract-lifecycle-svc/internal/domain"
	"zoiko.io/contract-lifecycle-svc/internal/events"
	"zoiko.io/contract-lifecycle-svc/internal/middleware"
)

// Legal and commercial, phase 2 (migration 000027): renewal notices, reference checks, the approved digest read.

// RenewalNoticeActor is recorded as the actor of every renewal notice the sweep writes.
const RenewalNoticeActor = "system:contract-renewal-notice"

const eventRenewalNoticeDue = "contract.renewal_notice_due"

// ---- reference checks ----

// RecordReferenceChecks appends what each reference was found to be. It is history: nothing is updated, and the
// latest row of each kind is the current one.
func (s *PgStore) RecordReferenceChecks(ctx context.Context, contractID string, checks []domain.ReferenceCheck, a Audit) error {
	if len(checks) == 0 {
		return nil
	}
	if a.ActorID == "" {
		return fmt.Errorf("record reference checks: actor is required")
	}
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	c, err := s.lockContractShared(ctx, tx, contractID)
	if err != nil {
		return err
	}
	for _, ck := range checks {
		if _, err := tx.Exec(ctx, `
			INSERT INTO contract_reference_checks (check_id, tenant_id, contract_id, legal_entity_id, ref_kind, ref_value, status, reason, checked_by)
			VALUES ($1,$2,$3,$4,$5,$6,$7,NULLIF($8,''),$9)`,
			"crc-"+uuid.NewString(), c.TenantID, contractID, c.LegalEntityID, ck.Kind, ck.Value, ck.Status, ck.Reason, a.ActorID); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

// ListReferenceChecks returns the latest check of each reference kind (current), or every check ever recorded.
func (s *PgStore) ListReferenceChecks(ctx context.Context, contractID string, current bool) ([]domain.ReferenceCheck, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	q := `SELECT check_id, contract_id, ref_kind, ref_value, status, COALESCE(reason,''), checked_by, checked_at
	        FROM contract_reference_checks WHERE tenant_id=$1 AND contract_id=$2 ORDER BY checked_at DESC, check_id`
	if current {
		q = `SELECT check_id, contract_id, ref_kind, ref_value, status, COALESCE(reason,''), checked_by, checked_at FROM (
		       SELECT DISTINCT ON (ref_kind) * FROM contract_reference_checks WHERE tenant_id=$1 AND contract_id=$2
		        ORDER BY ref_kind, checked_at DESC, check_id) latest ORDER BY ref_kind`
	}
	rows, err := tx.Query(ctx, q, middleware.GetTenantID(ctx), contractID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []domain.ReferenceCheck{}
	for rows.Next() {
		var ck domain.ReferenceCheck
		if err := rows.Scan(&ck.CheckID, &ck.ContractID, &ck.Kind, &ck.Value, &ck.Status, &ck.Reason, &ck.CheckedBy, &ck.CheckedAt); err != nil {
			return nil, err
		}
		out = append(out, ck)
	}
	return out, rows.Err()
}

// GetApprovedDigest returns the document digest sealed at approval, or "" when none was sealed.
func (s *PgStore) GetApprovedDigest(ctx context.Context, contractID string) (string, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return "", err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var d *string
	err = tx.QueryRow(ctx, `SELECT approved_document_hash FROM contracts WHERE contract_id=$1 AND tenant_id=$2`,
		contractID, middleware.GetTenantID(ctx)).Scan(&d)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", domain.ErrContractNotFound
	}
	if err != nil {
		return "", err
	}
	if d == nil {
		return "", nil
	}
	return *d, nil
}

// ---- renewal notices ----

type dueNotice struct{ tenantID, contractID string }

// SweepRenewalNotices writes up to limit renewal-notice-due events and returns how many it wrote.
//
// A contract is due a notice when it is EFFECTIVE, has an end date and a renewal_notice_days, and today (UTC) is on
// or after end date minus the notice days and not after the end date. It is announced once per end date: the marker
// row in contract_renewal_notices is written in the same transaction as the event, and a contract renewed to a later
// date is announced again for that date. Whether it auto-renews is carried in the event, not decided here.
//
// This writes events only: it never changes a contract's status, version or row_version. Finding the contracts crosses
// tenants through the SELECT-only scan policies of migrations 000010 and 000027; each notice is written in a
// transaction scoped to the contract's own tenant, which re-checks the row under FOR UPDATE so a renewal or
// termination that landed after the scan wins.
func (s *PgStore) SweepRenewalNotices(ctx context.Context, now time.Time, limit int) (int, error) {
	ctx = events.WithSweepRun(ctx) // one system-originated correlation id for every event of this run
	today := now.UTC().Format("2006-01-02")
	var due []dueNotice
	if err := func() error {
		tx, err := s.pool.Begin(ctx)
		if err != nil {
			return fmt.Errorf("begin renewal notice scan: %w", err)
		}
		defer func() { _ = tx.Rollback(ctx) }()
		if _, err := tx.Exec(ctx, "SELECT set_config('app.contract_expiry', 'true', true)"); err != nil {
			return fmt.Errorf("set renewal notice scan context: %w", err)
		}
		rows, err := tx.Query(ctx, `
			SELECT c.tenant_id, c.contract_id FROM contracts c
			 WHERE c.status = 'EFFECTIVE' AND c.effective_to IS NOT NULL AND c.renewal_notice_days IS NOT NULL
			   AND c.effective_to >= $1::date AND $1::date >= c.effective_to - c.renewal_notice_days
			   AND NOT EXISTS (SELECT 1 FROM contract_renewal_notices n
			                    WHERE n.tenant_id = c.tenant_id AND n.contract_id = c.contract_id AND n.end_date = c.effective_to)
			 ORDER BY c.effective_to, c.contract_id LIMIT $2`, today, limit)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var d dueNotice
			if err := rows.Scan(&d.tenantID, &d.contractID); err != nil {
				return err
			}
			due = append(due, d)
		}
		return rows.Err()
	}(); err != nil {
		return 0, fmt.Errorf("scan contracts due a renewal notice: %w", err)
	}

	written := 0
	for _, d := range due {
		ok, err := s.renewalNoticeOne(middleware.WithTenant(ctx, d.tenantID), d.contractID, today)
		if err != nil {
			return written, fmt.Errorf("renewal notice for contract %s: %w", d.contractID, err)
		}
		if ok {
			written++
		}
	}
	return written, nil
}

func (s *PgStore) renewalNoticeOne(ctx context.Context, contractID, today string) (bool, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	c, err := s.lockContract(ctx, tx, contractID)
	if err != nil {
		if errorsIs(err, domain.ErrContractNotFound) {
			return false, nil
		}
		return false, err
	}
	if c.Status != domain.ContractStatusEffective || c.EffectiveTo == nil || c.RenewalNoticeDays == nil || *c.EffectiveTo < today {
		return false, nil
	}
	end, err := time.Parse("2006-01-02", *c.EffectiveTo)
	if err != nil {
		return false, err
	}
	day, _ := time.Parse("2006-01-02", today)
	if day.Before(end.AddDate(0, 0, -*c.RenewalNoticeDays)) {
		return false, nil // the end date moved out since the scan
	}
	tag, err := tx.Exec(ctx, `
		INSERT INTO contract_renewal_notices (notice_id, tenant_id, contract_id, legal_entity_id, end_date, renewal_notice_days, auto_renew, notified_by)
		VALUES ($1,$2,$3,$4,$5::date,$6,$7,$8)
		ON CONFLICT (tenant_id, contract_id, end_date) DO NOTHING`,
		"crn-"+uuid.NewString(), c.TenantID, c.ContractID, c.LegalEntityID, *c.EffectiveTo, *c.RenewalNoticeDays, c.AutoRenew, RenewalNoticeActor)
	if err != nil {
		return false, err
	}
	if tag.RowsAffected() == 0 {
		return false, nil // already announced for this end date
	}
	payload := map[string]any{
		"contract_id":         c.ContractID,
		"end_date":            *c.EffectiveTo,
		"renewal_notice_days": *c.RenewalNoticeDays,
		"days_to_end":         int(end.Sub(day).Hours() / 24),
		"auto_renew":          c.AutoRenew,
		"notice_date":         today,
	}
	if err := s.emitFact(ctx, tx, eventRenewalNoticeDue, c, Audit{ActorID: RenewalNoticeActor, CorrelationID: events.SweepCorrelationFrom(ctx)}, payload); err != nil {
		return false, err
	}
	if err := tx.Commit(ctx); err != nil {
		return false, err
	}
	return true, nil
}

// hasOpenMatter reports whether a legal matter that names the contract is still live (anything but CLOSED or
// ARCHIVED, so including ON_HOLD and INTAKE). A contract in that position is under dispute or hold and the expiry
// sweep leaves it alone.
func hasOpenMatter(ctx context.Context, tx pgx.Tx, tenantID, contractID string) (bool, error) {
	var open bool
	err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM legal_matters WHERE tenant_id=$1 AND contract_id=$2 AND status NOT IN ('CLOSED','ARCHIVED'))`,
		tenantID, contractID).Scan(&open)
	return open, err
}
