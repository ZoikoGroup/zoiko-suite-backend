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

const variationColumns = `variation_id, contract_id, tenant_id, legal_entity_id, reason, base_version,
	proposed_title, proposed_description, proposed_counterparty, proposed_total_value::float8, patch_hash,
	status, proposed_by, proposed_at, decided_by, decided_at, decision_note,
	applied_by, applied_at, applied_contract_version`

func scanVariation(row pgx.Row) (*domain.Variation, error) {
	var v domain.Variation
	var status string
	if err := row.Scan(
		&v.VariationID, &v.ContractID, &v.TenantID, &v.LegalEntityID, &v.Reason, &v.BaseVersion,
		&v.ProposedTitle, &v.ProposedDescription, &v.ProposedCounterparty, &v.ProposedTotalValue, &v.PatchHash,
		&status, &v.ProposedBy, &v.ProposedAt, &v.DecidedBy, &v.DecidedAt, &v.DecisionNote,
		&v.AppliedBy, &v.AppliedAt, &v.AppliedContractVersion,
	); err != nil {
		return nil, err
	}
	v.Status = domain.VariationStatus(status)
	return &v, nil
}

func (s *PgStore) emitVariation(ctx context.Context, tx pgx.Tx, eventType string, v *domain.Variation, a Audit) error {
	if a.ActorID == "" {
		return fmt.Errorf("emit %s: actor is required", eventType)
	}
	id := uuid.NewString()
	rv, rvErr := eventRowVersion(ctx, tx, "contracts", "contract_id", v.ContractID, v.TenantID)
	if rvErr != nil {
		return fmt.Errorf("emit event row version: %w", rvErr)
	}
	_, err := outbox.Insert(ctx, tx, outbox.Event{
		OutboxEventID: id,
		AggregateType: "contract",
		AggregateID:   v.ContractID,
		EventType:     eventType,
		TenantID:      v.TenantID,
		LegalEntityID: v.LegalEntityID,
		ActorID:       a.ActorID,
		CorrelationID: a.CorrelationID,
		Payload: events.Canonical(events.NewEvent(id, events.PublishParams{
			AggregateRowVersion: rv, EventType: eventType, ContractID: v.ContractID, TenantID: v.TenantID,
			LegalEntityID: v.LegalEntityID, ActorID: a.ActorID, CorrelationID: a.CorrelationID,
			Payload: v,
		})),
	})
	if err != nil {
		return fmt.Errorf("emit %s: %w", eventType, err)
	}
	return nil
}

// CreateVariation records a proposed change to an EFFECTIVE contract. The
// contract is not changed. base_version is the version the proposal was written
// against; when the caller names one that is no longer current the proposal is
// refused rather than recorded against a contract it does not describe.
func (s *PgStore) CreateVariation(ctx context.Context, req *domain.ProposeVariationRequest, contractID string, a Audit) (*domain.Variation, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := s.setRLS(ctx, tx); err != nil {
		return nil, err
	}
	c, err := s.lockContract(ctx, tx, contractID)
	if err != nil {
		return nil, err
	}
	if c.Status != domain.ContractStatusEffective {
		return nil, domain.ErrVariationContractStatus
	}
	if req.ExpectedContractVers != nil && *req.ExpectedContractVers != c.Version {
		return nil, domain.ErrVariationStale
	}

	v := &domain.Variation{
		VariationID:          "var-" + uuid.NewString(),
		ContractID:           contractID,
		TenantID:             middleware.GetTenantID(ctx),
		LegalEntityID:        c.LegalEntityID,
		Reason:               req.Reason,
		BaseVersion:          c.Version,
		ProposedTitle:        req.Title,
		ProposedDescription:  req.Description,
		ProposedCounterparty: req.CounterpartyName,
		ProposedTotalValue:   req.TotalValue,
		PatchHash:            domain.HashPatch(req.Title, req.Description, req.CounterpartyName, req.TotalValue),
		Status:               domain.VariationStatusProposed,
		ProposedBy:           a.ActorID,
		ProposedAt:           time.Now().UTC(),
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO contract_variations
			(variation_id, contract_id, tenant_id, legal_entity_id, reason, base_version,
			 proposed_title, proposed_description, proposed_counterparty, proposed_total_value,
			 patch_hash, status, proposed_by, proposed_at)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14)`,
		v.VariationID, v.ContractID, v.TenantID, v.LegalEntityID, v.Reason, v.BaseVersion,
		v.ProposedTitle, v.ProposedDescription, v.ProposedCounterparty, v.ProposedTotalValue,
		v.PatchHash, string(v.Status), v.ProposedBy, v.ProposedAt,
	); err != nil {
		return nil, err
	}
	if err := s.emitVariation(ctx, tx, "contract.variation.proposed", v, a); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return v, nil
}

// DecideVariation approves, rejects or withdraws a variation.
//
//	APPROVE, REJECT  from PROPOSED only, by a principal other than the proposer.
//	WITHDRAW         from PROPOSED only, by the proposer.
//
// Approval changes nothing on the contract. The contract row is locked first,
// then the variation row, so segregation of duties holds at the write.
func (s *PgStore) DecideVariation(ctx context.Context, contractID, variationID string, decision domain.VariationDecision, note string, a Audit) (*domain.Variation, error) {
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
	v, err := lockVariation(ctx, tx, contractID, variationID)
	if err != nil {
		return nil, err
	}
	if v.Status != domain.VariationStatusProposed {
		return nil, domain.ErrVariationNotDecidable
	}

	var next domain.VariationStatus
	var eventType string
	switch decision {
	case domain.VariationDecisionApprove, domain.VariationDecisionReject:
		if v.ProposedBy == a.ActorID {
			return nil, domain.ErrVariationSelfDecision
		}
		if decision == domain.VariationDecisionApprove {
			next, eventType = domain.VariationStatusApproved, "contract.variation.approved"
		} else {
			next, eventType = domain.VariationStatusRejected, "contract.variation.rejected"
		}
	case domain.VariationDecisionWithdraw:
		if v.ProposedBy != a.ActorID {
			return nil, domain.ErrVariationWithdrawNotProposer
		}
		next, eventType = domain.VariationStatusWithdrawn, "contract.variation.withdrawn"
	default:
		return nil, domain.ErrVariationNotDecidable
	}

	now := time.Now().UTC()
	actor := a.ActorID
	v.Status, v.DecidedBy, v.DecidedAt = next, &actor, &now
	if note != "" {
		v.DecisionNote = &note
	}
	if _, err := tx.Exec(ctx, `
		UPDATE contract_variations
		SET status=$1, decided_by=$2, decided_at=$3, decision_note=$4
		WHERE variation_id=$5 AND contract_id=$6 AND tenant_id=$7`,
		string(v.Status), v.DecidedBy, v.DecidedAt, v.DecisionNote, variationID, contractID, middleware.GetTenantID(ctx),
	); err != nil {
		return nil, err
	}
	if err := s.emitVariation(ctx, tx, eventType, v, a); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return v, nil
}

// ApplyVariation writes an APPROVED variation to the contract: the same field
// updates as AmendContract, a new immutable version, and the variation marked
// APPLIED, all in one transaction. It refuses when the contract has moved on
// since the proposal (ErrVariationStale), so approval of one set of terms can
// never be used to overwrite another.
func (s *PgStore) ApplyVariation(ctx context.Context, contractID, variationID string, a Audit) (*domain.Contract, *domain.Variation, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := s.setRLS(ctx, tx); err != nil {
		return nil, nil, err
	}
	c, err := s.lockContract(ctx, tx, contractID)
	if err != nil {
		return nil, nil, err
	}
	if c.Status != domain.ContractStatusEffective {
		return nil, nil, domain.ErrVariationContractStatus
	}
	v, err := lockVariation(ctx, tx, contractID, variationID)
	if err != nil {
		return nil, nil, err
	}
	if v.Status != domain.VariationStatusApproved {
		return nil, nil, domain.ErrVariationNotDecidable
	}
	if c.Version != v.BaseVersion {
		return nil, nil, domain.ErrVariationStale
	}

	if v.ProposedTitle != nil {
		c.Title = *v.ProposedTitle
	}
	if v.ProposedDescription != nil {
		c.Description = *v.ProposedDescription
	}
	if v.ProposedCounterparty != nil {
		c.CounterpartyName = *v.ProposedCounterparty
	}
	if v.ProposedTotalValue != nil {
		c.TotalValue = *v.ProposedTotalValue
	}
	now := time.Now().UTC()
	actor := a.ActorID
	c.AmendedBy, c.AmendedAt, c.UpdatedAt = &actor, &now, now
	c.Version++

	if _, err := tx.Exec(ctx, `
		UPDATE contracts
		SET title=$1, description=$2, counterparty_name=$3, total_value=$4,
		    amended_by=$5, amended_at=$6, version=$7, updated_at=$8
		WHERE contract_id=$9 AND tenant_id=$10`,
		c.Title, c.Description, c.CounterpartyName, c.TotalValue,
		c.AmendedBy, c.AmendedAt, c.Version, c.UpdatedAt, contractID, middleware.GetTenantID(ctx),
	); err != nil {
		return nil, nil, err
	}
	ver := c.Version
	v.Status, v.AppliedBy, v.AppliedAt, v.AppliedContractVersion = domain.VariationStatusApplied, &actor, &now, &ver
	if _, err := tx.Exec(ctx, `
		UPDATE contract_variations
		SET status=$1, applied_by=$2, applied_at=$3, applied_contract_version=$4
		WHERE variation_id=$5 AND contract_id=$6 AND tenant_id=$7`,
		string(v.Status), v.AppliedBy, v.AppliedAt, v.AppliedContractVersion, variationID, contractID, middleware.GetTenantID(ctx),
	); err != nil {
		return nil, nil, err
	}
	if err := s.snapshotVersion(ctx, tx, c, "Variation "+v.VariationID+" applied: "+v.Reason); err != nil {
		return nil, nil, err
	}
	if err := s.emit(ctx, tx, "contract.amended", c, a); err != nil {
		return nil, nil, err
	}
	if err := s.emitVariation(ctx, tx, "contract.variation.applied", v, a); err != nil {
		return nil, nil, err
	}
	if err := s.commitContract(ctx, tx, c); err != nil {
		return nil, nil, err
	}
	return c, v, nil
}

func lockVariation(ctx context.Context, tx pgx.Tx, contractID, variationID string) (*domain.Variation, error) {
	v, err := scanVariation(tx.QueryRow(ctx, `
		SELECT `+variationColumns+`
		FROM contract_variations
		WHERE variation_id=$1 AND contract_id=$2 AND tenant_id=$3 FOR UPDATE`,
		variationID, contractID, middleware.GetTenantID(ctx)))
	if err != nil {
		if errorsIs(err, pgx.ErrNoRows) {
			return nil, domain.ErrVariationNotFound
		}
		return nil, err
	}
	return v, nil
}

// ListVariations returns every variation for the contract, oldest first.
func (s *PgStore) ListVariations(ctx context.Context, contractID string) ([]domain.Variation, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := s.setRLS(ctx, tx); err != nil {
		return nil, err
	}
	rows, err := tx.Query(ctx, `
		SELECT `+variationColumns+`
		FROM contract_variations
		WHERE contract_id=$1 AND tenant_id=$2
		ORDER BY proposed_at ASC, variation_id ASC`,
		contractID, middleware.GetTenantID(ctx))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []domain.Variation
	for rows.Next() {
		v, err := scanVariation(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *v)
	}
	return out, rows.Err()
}

// SummariseVariations returns, per contract, how many variations await a
// decision and how many are approved but not yet applied. Contracts with
// neither are absent from the map. One query for the whole page.
func (s *PgStore) SummariseVariations(ctx context.Context, contractIDs []string) (map[string]domain.VariationSummary, error) {
	out := map[string]domain.VariationSummary{}
	if len(contractIDs) == 0 {
		return out, nil
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := s.setRLS(ctx, tx); err != nil {
		return nil, err
	}
	rows, err := tx.Query(ctx, `
		SELECT contract_id,
		       count(*) FILTER (WHERE status='PROPOSED'),
		       count(*) FILTER (WHERE status='APPROVED'),
		       (array_agg(status ORDER BY proposed_at DESC, variation_id DESC))[1]
		FROM contract_variations
		WHERE tenant_id=$1 AND contract_id = ANY($2::text[])
		GROUP BY contract_id`,
		middleware.GetTenantID(ctx), contractIDs)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id, latest string
		var sum domain.VariationSummary
		if err := rows.Scan(&id, &sum.Proposed, &sum.Approved, &latest); err != nil {
			return nil, err
		}
		sum.LatestStatus = domain.VariationStatus(latest)
		out[id] = sum
	}
	return out, rows.Err()
}
