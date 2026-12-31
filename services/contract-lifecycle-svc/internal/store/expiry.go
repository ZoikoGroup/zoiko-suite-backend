package store

import (
	"context"
	"fmt"
	"time"

	"zoiko.io/contract-lifecycle-svc/internal/domain"
	"zoiko.io/contract-lifecycle-svc/internal/events"
	"zoiko.io/contract-lifecycle-svc/internal/middleware"
)

// ExpirySystemActor is recorded as the actor of every expiry the sweep makes.
const ExpirySystemActor = "system:contract-expiry"

type dueContract struct{ tenantID, contractID string }

// ExpireDueContracts moves up to limit EFFECTIVE contracts to EXPIRED when their
// effective_to is before today (UTC) and they do not auto-renew, and returns how
// many it closed. A contract that auto-renews is never expired here: it stays
// EFFECTIVE and shows as PAST_END on the commercial register until someone
// extends or terminates it.
//
// Finding the rows crosses tenants, through migration 000010's SELECT-only
// policy. Closing each one does not: it runs in a transaction scoped to that
// contract's tenant, re-checks the row under FOR UPDATE (so a renewal or
// termination that landed in between wins), and enqueues contract.expired there.
func (s *PgStore) ExpireDueContracts(ctx context.Context, now time.Time, limit int) (int, error) {
	ctx = events.WithSweepRun(ctx) // one system-originated correlation id for every event of this run
	today := now.UTC().Format("2006-01-02")
	var due []dueContract
	if err := func() error {
		tx, err := s.pool.Begin(ctx)
		if err != nil {
			return fmt.Errorf("begin expiry scan: %w", err)
		}
		defer func() { _ = tx.Rollback(ctx) }()
		if _, err := tx.Exec(ctx, "SELECT set_config('app.contract_expiry', 'true', true)"); err != nil {
			return fmt.Errorf("set expiry scan context: %w", err)
		}
		rows, err := tx.Query(ctx, `
			SELECT tenant_id, contract_id FROM contracts
			 WHERE status = 'EFFECTIVE' AND auto_renew = false
			   AND effective_to IS NOT NULL AND effective_to < $1::date
			   AND NOT EXISTS (SELECT 1 FROM legal_matters m WHERE m.tenant_id = contracts.tenant_id AND m.contract_id = contracts.contract_id
			                    AND m.status NOT IN ('CLOSED','ARCHIVED'))
			 ORDER BY effective_to LIMIT $2`, today, limit)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var d dueContract
			if err := rows.Scan(&d.tenantID, &d.contractID); err != nil {
				return err
			}
			due = append(due, d)
		}
		return rows.Err()
	}(); err != nil {
		return 0, fmt.Errorf("scan due contracts: %w", err)
	}

	closed := 0
	for _, d := range due {
		ok, err := s.expireOne(middleware.WithTenant(ctx, d.tenantID), d.contractID, today)
		if err != nil {
			return closed, fmt.Errorf("expire contract %s: %w", d.contractID, err)
		}
		if ok {
			closed++
		}
	}
	return closed, nil
}

// expireOne closes one contract inside its own tenant's transaction. It returns
// false, with no error, when the contract is no longer due.
func (s *PgStore) expireOne(ctx context.Context, contractID, today string) (bool, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := s.setRLS(ctx, tx); err != nil {
		return false, err
	}
	c, err := s.lockContract(ctx, tx, contractID)
	if err != nil {
		if errorsIs(err, domain.ErrContractNotFound) {
			return false, nil
		}
		return false, err
	}
	if c.Status != domain.ContractStatusEffective || c.AutoRenew || c.EffectiveTo == nil || *c.EffectiveTo >= today {
		return false, nil // renewed, terminated or changed since the scan
	}
	// A contract named by a live legal matter is under dispute or hold: its status is left as it is.
	if open, err := hasOpenMatter(ctx, tx, c.TenantID, contractID); err != nil {
		return false, err
	} else if open {
		return false, nil
	}

	now := time.Now().UTC()
	c.Status = domain.ContractStatusExpired
	c.UpdatedAt = now
	c.Version++
	if _, err := tx.Exec(ctx, `
		UPDATE contracts SET status=$1, version=$2, updated_at=$3
		WHERE contract_id=$4 AND tenant_id=$5`,
		string(c.Status), c.Version, c.UpdatedAt, contractID, c.TenantID,
	); err != nil {
		return false, err
	}
	a := Audit{ActorID: ExpirySystemActor, CorrelationID: events.SweepCorrelationFrom(ctx)}
	if err := s.snapshotVersion(ctx, tx, c, "Contract expired: end date "+*c.EffectiveTo+" passed"); err != nil {
		return false, err
	}
	if err := s.emit(ctx, tx, "contract.expired", c, a); err != nil {
		return false, err
	}
	if err := tx.Commit(ctx); err != nil {
		return false, err
	}
	return true, nil
}
