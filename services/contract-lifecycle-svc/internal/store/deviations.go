package store

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"zoiko.io/contract-lifecycle-svc/internal/domain"
	"zoiko.io/contract-lifecycle-svc/internal/events"
	"zoiko.io/contract-lifecycle-svc/internal/middleware"
	"zoiko.io/contract-lifecycle-svc/internal/outbox"
)

const deviationColumns = `deviation_id, contract_id, tenant_id, legal_entity_id, clause_id, deviation_rule_id,
	description, risk_level, status, raised_by, raised_at, decided_by, decided_at, decision_note`

func scanDeviation(row pgx.Row) (*domain.Deviation, error) {
	var d domain.Deviation
	var risk, status string
	if err := row.Scan(
		&d.DeviationID, &d.ContractID, &d.TenantID, &d.LegalEntityID, &d.ClauseID, &d.DeviationRuleID,
		&d.Description, &risk, &status, &d.RaisedBy, &d.RaisedAt, &d.DecidedBy, &d.DecidedAt, &d.DecisionNote,
	); err != nil {
		return nil, err
	}
	d.RiskLevel = domain.DeviationRisk(risk)
	d.Status = domain.DeviationStatus(status)
	return &d, nil
}

// emitDeviation writes a deviation event into the outbox in the caller's
// transaction. The payload is the deviation, not the contract.
func (s *PgStore) emitDeviation(ctx context.Context, tx pgx.Tx, eventType string, d *domain.Deviation, a Audit) error {
	if a.ActorID == "" {
		return fmt.Errorf("emit %s: actor is required", eventType)
	}
	id := uuid.NewString()
	rv, rvErr := eventRowVersion(ctx, tx, "contracts", "contract_id", d.ContractID, d.TenantID)
	if rvErr != nil {
		return fmt.Errorf("emit event row version: %w", rvErr)
	}
	_, err := outbox.Insert(ctx, tx, outbox.Event{
		OutboxEventID: id,
		AggregateType: "contract",
		AggregateID:   d.ContractID,
		EventType:     eventType,
		TenantID:      d.TenantID,
		LegalEntityID: d.LegalEntityID,
		ActorID:       a.ActorID,
		CorrelationID: a.CorrelationID,
		Payload: events.Canonical(events.NewEvent(id, events.PublishParams{
			AggregateRowVersion: rv, EventType: eventType, ContractID: d.ContractID, TenantID: d.TenantID,
			LegalEntityID: d.LegalEntityID, ActorID: a.ActorID, CorrelationID: a.CorrelationID,
			Payload: d,
		})),
	})
	if err != nil {
		return fmt.Errorf("emit %s: %w", eventType, err)
	}
	return nil
}

// CreateDeviation records a deviation against a contract that has not yet been
// executed. The contract row is locked, so a deviation cannot slip in between
// RecordExecution's check and its write. d.RaisedBy is the authenticated
// principal (a.ActorID).
func (s *PgStore) CreateDeviation(ctx context.Context, d *domain.Deviation, a Audit) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := s.setRLS(ctx, tx); err != nil {
		return err
	}

	c, err := s.lockContract(ctx, tx, d.ContractID)
	if err != nil {
		return err
	}
	switch c.Status {
	case domain.ContractStatusDraft, domain.ContractStatusReview, domain.ContractStatusApproved:
	default:
		return domain.ErrDeviationContractStatus
	}

	d.DeviationID = "dev-" + uuid.NewString()
	d.TenantID = middleware.GetTenantID(ctx)
	d.LegalEntityID = c.LegalEntityID
	d.Status = domain.DeviationStatusOpen
	d.RaisedBy = a.ActorID
	d.RaisedAt = time.Now().UTC()

	if _, err := tx.Exec(ctx, `
		INSERT INTO contract_deviations
			(deviation_id, contract_id, tenant_id, legal_entity_id, clause_id, deviation_rule_id,
			 description, risk_level, status, raised_by, raised_at)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11)`,
		d.DeviationID, d.ContractID, d.TenantID, d.LegalEntityID, d.ClauseID, d.DeviationRuleID,
		d.Description, string(d.RiskLevel), string(d.Status), d.RaisedBy, d.RaisedAt,
	); err != nil {
		return err
	}
	if err := s.emitDeviation(ctx, tx, "contract.deviation.raised", d, a); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// DecideDeviation clears, rejects or withdraws a deviation.
//
//	CLEAR, REJECT  from OPEN only, by a principal other than the raiser.
//	WITHDRAW       from OPEN or REJECTED, by the raiser only.
//
// The contract row is locked first, which serialises the decision with
// RecordExecution; the deviation row is then locked and re-checked, so the
// segregation-of-duties rule holds at the write and not only in the handler.
func (s *PgStore) DecideDeviation(ctx context.Context, contractID, deviationID string, decision domain.DeviationDecision, note string, a Audit) (*domain.Deviation, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := s.setRLS(ctx, tx); err != nil {
		return nil, err
	}
	if _, err := s.lockContract(ctx, tx, contractID); err != nil {
		return nil, err
	}

	d, err := scanDeviation(tx.QueryRow(ctx, `
		SELECT `+deviationColumns+`
		FROM contract_deviations
		WHERE deviation_id=$1 AND contract_id=$2 AND tenant_id=$3 FOR UPDATE`,
		deviationID, contractID, middleware.GetTenantID(ctx)))
	if err != nil {
		if errorsIs(err, pgx.ErrNoRows) {
			return nil, domain.ErrDeviationNotFound
		}
		return nil, err
	}

	var next domain.DeviationStatus
	var eventType string
	switch decision {
	case domain.DeviationDecisionClear, domain.DeviationDecisionReject:
		if d.Status != domain.DeviationStatusOpen {
			return nil, domain.ErrDeviationNotDecidable
		}
		if d.RaisedBy == a.ActorID {
			return nil, domain.ErrDeviationSelfDecision
		}
		if decision == domain.DeviationDecisionClear {
			next, eventType = domain.DeviationStatusCleared, "contract.deviation.cleared"
		} else {
			next, eventType = domain.DeviationStatusRejected, "contract.deviation.rejected"
		}
	case domain.DeviationDecisionWithdraw:
		if d.Status != domain.DeviationStatusOpen && d.Status != domain.DeviationStatusRejected {
			return nil, domain.ErrDeviationNotDecidable
		}
		if d.RaisedBy != a.ActorID {
			return nil, domain.ErrDeviationWithdrawNotRaiser
		}
		next, eventType = domain.DeviationStatusWithdrawn, "contract.deviation.withdrawn"
	default:
		return nil, domain.ErrDeviationNotDecidable
	}

	now := time.Now().UTC()
	actor := a.ActorID
	d.Status = next
	d.DecidedBy = &actor
	d.DecidedAt = &now
	if note != "" {
		d.DecisionNote = &note
	}
	if _, err := tx.Exec(ctx, `
		UPDATE contract_deviations
		SET status=$1, decided_by=$2, decided_at=$3, decision_note=$4
		WHERE deviation_id=$5 AND contract_id=$6 AND tenant_id=$7`,
		string(d.Status), d.DecidedBy, d.DecidedAt, d.DecisionNote, deviationID, contractID, middleware.GetTenantID(ctx),
	); err != nil {
		return nil, err
	}
	if err := s.emitDeviation(ctx, tx, eventType, d, a); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return d, nil
}

// ListDeviations returns every deviation raised against the contract, oldest first.
func (s *PgStore) ListDeviations(ctx context.Context, contractID string) ([]domain.Deviation, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := s.setRLS(ctx, tx); err != nil {
		return nil, err
	}

	rows, err := tx.Query(ctx, `
		SELECT `+deviationColumns+`
		FROM contract_deviations
		WHERE contract_id=$1 AND tenant_id=$2
		ORDER BY raised_at ASC, deviation_id ASC`,
		contractID, middleware.GetTenantID(ctx))
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []domain.Deviation
	for rows.Next() {
		d, err := scanDeviation(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *d)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// countBlockingDeviations counts deviations that stop execution: every one that
// is not CLEARED or WITHDRAWN.
func countBlockingDeviations(ctx context.Context, tx pgx.Tx, contractID string) (int, error) {
	var n int
	err := tx.QueryRow(ctx, `
		SELECT count(*) FROM contract_deviations
		WHERE contract_id=$1 AND tenant_id=$2 AND status NOT IN ('CLEARED','WITHDRAWN')`,
		contractID, middleware.GetTenantID(ctx)).Scan(&n)
	return n, err
}
