package store

import (
	"context"
	"errors"
	"fmt"
	"math/big"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"zoiko.io/payroll-run-svc/internal/domain"
)

type actorKey struct{}

// WithActor records the authenticated principal for the store calls made with the
// returned context, so the run keeps who initiated and who calculated it.
func WithActor(ctx context.Context, principalID string) context.Context {
	return context.WithValue(ctx, actorKey{}, principalID)
}

// ActorFromContext is the principal attached by WithActor, or "".
func ActorFromContext(ctx context.Context) string {
	a, _ := ctx.Value(actorKey{}).(string)
	return a
}

// SetRequiredRunApprovals sets how many independent signers a run's calculation snapshot
// needs before finalize. Zero disables the check.
func (s *PgStore) SetRequiredRunApprovals(n int) {
	if n < 0 {
		n = 0
	}
	s.requiredRunApprovals = n
}

// SetReconTolerance sets the approved reconciliation tolerance; nil or zero is exact.
func (s *PgStore) SetReconTolerance(t *big.Rat) { s.reconTolerance = t }

// RequiredRunApprovals reports the configured signer count.
func (s *PgStore) RequiredRunApprovals() int { return s.requiredRunApprovals }

const receiptCols = `receipt_id, run_id, legal_entity_id, calculation_version, calculation_hash, decision, approver_id,
	reason, amount_basis, amount::text, currency, access_decision_id, decision_basis,
	COALESCE(policy_set_version, ''), COALESCE(policy_version, ''), idempotency_key, request_hash,
	COALESCE(correlation_id, ''), decided_at`

func scanReceipt(row pgx.Row) (*domain.RunApprovalReceipt, error) {
	var r domain.RunApprovalReceipt
	err := row.Scan(&r.ReceiptID, &r.RunID, &r.LegalEntityID, &r.CalculationVersion, &r.CalculationHash, &r.Decision,
		&r.ApproverID, &r.Reason, &r.AmountBasis, &r.Amount, &r.Currency, &r.AccessDecisionID, &r.DecisionBasis,
		&r.PolicySetVersion, &r.PolicyVersion, &r.IdempotencyKey, &r.RequestHash, &r.CorrelationID, &r.DecidedAt)
	if err != nil {
		return nil, err
	}
	return &r, nil
}

func loadApprovalsTx(ctx context.Context, tx pgx.Tx, tenantID, runID string, required int, lock bool) (*domain.RunApprovals, error) {
	q := `SELECT status, calculation_version, COALESCE(calculation_hash, ''), COALESCE(initiated_by, ''), COALESCE(processed_by, '')
		FROM payroll_runs WHERE run_id = $1 AND tenant_id = $2`
	if lock {
		q += ` FOR UPDATE`
	}
	a := &domain.RunApprovals{RunID: runID, Required: required, Receipts: []domain.RunApprovalReceipt{}}
	err := tx.QueryRow(ctx, q, runID, tenantID).Scan(&a.Status, &a.CalculationVersion, &a.CalculationHash, &a.InitiatedBy, &a.CalculatedBy)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, domain.ErrPayrollRunNotFound
	}
	if err != nil {
		return nil, err
	}
	rows, err := tx.Query(ctx, `SELECT `+receiptCols+` FROM payroll_run_approvals
		WHERE tenant_id = $1 AND run_id = $2 ORDER BY decided_at, receipt_id`, tenantID, runID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		rc, err := scanReceipt(rows)
		if err != nil {
			return nil, err
		}
		a.Receipts = append(a.Receipts, *rc)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	a.Summarize()
	return a, nil
}

// GetRunApprovals is the approval state of the run's current calculation snapshot, with
// every receipt ever recorded (receipts on older snapshots are kept and count for nothing).
func (s *PgStore) GetRunApprovals(ctx context.Context, runID string) (*domain.RunApprovals, error) {
	tenantID, err := tenantOf(ctx)
	if err != nil {
		return nil, err
	}
	var out *domain.RunApprovals
	err = s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		var e error
		out, e = loadApprovalsTx(ctx, tx, tenantID, runID, s.requiredRunApprovals, false)
		return e
	})
	return out, err
}

// FindRunApprovalByKey returns the receipt an idempotency key already produced, or nil.
func (s *PgStore) FindRunApprovalByKey(ctx context.Context, runID, key string) (*domain.RunApprovalReceipt, error) {
	tenantID, err := tenantOf(ctx)
	if err != nil {
		return nil, err
	}
	var out *domain.RunApprovalReceipt
	err = s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		r, e := scanReceipt(tx.QueryRow(ctx, `SELECT `+receiptCols+` FROM payroll_run_approvals
			WHERE tenant_id = $1 AND run_id = $2 AND idempotency_key = $3`, tenantID, runID, key))
		if errors.Is(e, pgx.ErrNoRows) {
			return nil
		}
		out = r
		return e
	})
	return out, err
}

// RecordRunApproval writes one signer receipt on the run's current snapshot, with its event,
// in one transaction. It re-checks under the run lock that the run is still CALCULATED, the
// snapshot is the one the signer approved, and the signer is neither initiator nor calculator.
// The same idempotency key with the same request returns the original receipt (replayed=true).
func (s *PgStore) RecordRunApproval(ctx context.Context, rc domain.RunApprovalReceipt, ev func(domain.RunApprovalReceipt, *domain.RunApprovals) (domain.OutboxEvent, error)) (*domain.RunApprovalReceipt, *domain.RunApprovals, bool, error) {
	tenantID, err := tenantOf(ctx)
	if err != nil {
		return nil, nil, false, err
	}
	var (
		out      *domain.RunApprovalReceipt
		state    *domain.RunApprovals
		replayed bool
	)
	err = s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		a, err := loadApprovalsTx(ctx, tx, tenantID, rc.RunID, s.requiredRunApprovals, true)
		if err != nil {
			return err
		}
		for i := range a.Receipts {
			if a.Receipts[i].IdempotencyKey == rc.IdempotencyKey {
				if a.Receipts[i].RequestHash != rc.RequestHash {
					return domain.ErrApprovalIdempotencyReuse
				}
				out, state, replayed = &a.Receipts[i], a, true
				return nil
			}
		}
		switch {
		case a.Status != "CALCULATED":
			return domain.ErrApprovalNotAwaiting
		case a.CalculationHash == "":
			return domain.ErrApprovalNoSnapshot
		case a.CalculationHash != rc.CalculationHash:
			return domain.ErrApprovalSnapshotStale
		case rc.ApproverID == a.InitiatedBy || rc.ApproverID == a.CalculatedBy:
			return domain.ErrApprovalMakerChecker
		}
		for _, x := range a.Receipts {
			if x.CalculationVersion == a.CalculationVersion && x.ApproverID == rc.ApproverID {
				return domain.ErrApprovalAlreadySigned
			}
		}
		rc.CalculationVersion = a.CalculationVersion
		row := tx.QueryRow(ctx, `INSERT INTO payroll_run_approvals (
				receipt_id, tenant_id, legal_entity_id, run_id, calculation_version, calculation_hash, decision,
				approver_id, reason, amount_basis, amount, currency, access_decision_id, decision_basis,
				policy_set_version, policy_version, idempotency_key, request_hash, correlation_id)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11::numeric, $12, $13, $14, NULLIF($15, ''), NULLIF($16, ''), $17, $18, NULLIF($19, ''))
			RETURNING `+receiptCols,
			rc.ReceiptID, tenantID, rc.LegalEntityID, rc.RunID, rc.CalculationVersion, rc.CalculationHash, rc.Decision,
			rc.ApproverID, rc.Reason, rc.AmountBasis, rc.Amount, rc.Currency, rc.AccessDecisionID, rc.DecisionBasis,
			rc.PolicySetVersion, rc.PolicyVersion, rc.IdempotencyKey, rc.RequestHash, rc.CorrelationID)
		saved, err := scanReceipt(row)
		if err != nil {
			return mapApprovalGuard(err)
		}
		a.Receipts = append(a.Receipts, *saved)
		a.Summarize()
		if ev != nil {
			e, err := ev(*saved, a)
			if err != nil {
				return fmt.Errorf("build approval event: %w", err)
			}
			if !domain.EventCatalogue[e.EventType] {
				return fmt.Errorf("event type %q is not in the catalogue", e.EventType)
			}
			if _, err := tx.Exec(ctx, `INSERT INTO wfp_outbox (tenant_id, object_id, event_type, payload) VALUES ($1, $2, $3, $4)`,
				tenantID, e.ObjectID, e.EventType, e.Payload); err != nil {
				return fmt.Errorf("enqueue %s: %w", e.EventType, err)
			}
		}
		out, state = saved, a
		return nil
	})
	return out, state, replayed, err
}

// requireRunApprovalsTx refuses to finalize a run whose current snapshot is rejected or lacks
// the required independent signers. Called under the run lock.
func requireRunApprovalsTx(ctx context.Context, tx pgx.Tx, tenantID, runID string, required int) error {
	a, err := loadApprovalsTx(ctx, tx, tenantID, runID, required, false)
	if err != nil {
		return err
	}
	if a.Rejected {
		return domain.ErrApprovalRejected
	}
	if !a.Complete {
		return fmt.Errorf("%w: %d of %d", domain.ErrApprovalsIncomplete, a.Collected, a.Required)
	}
	return nil
}

func mapApprovalGuard(err error) error {
	var pg *pgconn.PgError
	if !errors.As(err, &pg) {
		return err
	}
	switch pg.ConstraintName {
	case "payroll_run_approvals_maker_checker":
		return domain.ErrApprovalMakerChecker
	case "payroll_run_approvals_snapshot":
		return domain.ErrApprovalSnapshotStale
	case "payroll_run_approvals_state":
		return domain.ErrApprovalNotAwaiting
	case "payroll_run_approvals_one_per_signer":
		return domain.ErrApprovalAlreadySigned
	case "payroll_run_approvals_idempotency":
		return domain.ErrApprovalIdempotencyReuse
	}
	return err
}
