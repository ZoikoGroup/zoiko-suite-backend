package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"zoiko.io/obligation-tracking-svc/internal/domain"
)

// RecordSuccessorDecision corrects a finalised decision the only permitted way (CTO round-2 directive Q8): a new,
// versioned, append-only successor row. The case row, the earlier decision and the obligation are not touched; the
// obligation's status, due date and breach facts stay exactly as they were. The correction is also a separate authorised
// command (OBLIGATION_DISPUTE_SUCCESSOR_RECORD) and its adjudicator must be independent of the principal who raised the
// case (checked here on actor and subject identity, and again by the database trigger).
//
// supersedes_version is the optimistic-concurrency token of the decision: 0 for the decision on the case, otherwise the
// latest successor_version. The dispute row lock serialises concurrent corrections, so exactly one wins and the other is
// told version_conflict with the current version.
func (s *PgStore) RecordSuccessorDecision(ctx context.Context, disputeID string, req domain.SuccessorDecisionRequest) (*domain.SuccessorDecision, error) {
	if err := req.Validate(); err != nil {
		return nil, err
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	tenantID, err := s.setRLS(ctx, tx)
	if err != nil {
		return nil, err
	}
	a, ok := AuditFrom(ctx)
	if !ok {
		return nil, ErrAuditMissing
	}
	var obligationID string
	if err := tx.QueryRow(ctx, `SELECT obligation_id FROM obligation_disputes WHERE dispute_id=$1 AND tenant_id=$2`, disputeID, tenantID).Scan(&obligationID); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, domain.ErrDisputeNotFound
		}
		return nil, err
	}
	// Lock order is always obligation, then case. The obligation is only locked, never changed.
	o, err := s.lockObligation(ctx, tx, obligationID, tenantID)
	if err != nil {
		return nil, err
	}
	if exp, ok := ctx.Value(expectedObligationVersionKey{}).(int64); ok && exp != o.RowVersion {
		return nil, domain.VersionConflict{Current: o.RowVersion}
	}
	d, err := s.lockDispute(ctx, tx, disputeID, tenantID)
	if err != nil {
		return nil, err
	}
	if d.Status != domain.DisputeResolved {
		return nil, domain.ErrDisputeNotDecided
	}
	if sameParty(d, a) {
		return nil, domain.ErrDisputeSegregationOfDuties
	}
	if err := checkResolutionScope(d, req.ResolutionScope); err != nil {
		return nil, err
	}
	var latest int
	if err := tx.QueryRow(ctx, `SELECT COALESCE(MAX(successor_version),0) FROM obligation_dispute_successors WHERE tenant_id=$1 AND dispute_id=$2`,
		tenantID, disputeID).Scan(&latest); err != nil {
		return nil, err
	}
	if *req.SupersedesVersion != latest {
		return nil, domain.VersionConflict{Current: int64(latest)}
	}
	scope := req.ResolutionScope
	if scope == "" {
		scope = d.DisputedScope
	}
	now := time.Now().UTC()
	sd := &domain.SuccessorDecision{SuccessorVersion: latest + 1, SupersedesVersion: latest, OutcomeCode: req.OutcomeCode, Reason: req.Reason,
		ResolutionScope: scope, ScopeItems: req.ScopeItems, EvidenceRefs: req.EvidenceRefs, AdjudicatorID: a.ActorID, AdjudicatorSubject: a.Subject(),
		PolicyVersion: req.PolicyVersion, DecisionDate: req.DecisionDate, EffectiveDate: req.EffectiveDate, RemedyCommandRefs: req.RemedyCommandRefs,
		CorrelationID: a.CorrelationID, RecordedAt: now}
	if _, err := tx.Exec(ctx, `INSERT INTO obligation_dispute_successors
		(tenant_id, dispute_id, successor_version, supersedes_version, obligation_id, legal_entity_id, outcome_code, reason, resolution_scope, scope_items,
		 evidence_refs, adjudicator_id, adjudicator_subject, policy_version, decision_date, effective_date, remedy_command_refs, correlation_id, recorded_at)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15::date,$16::date,$17,$18,$19)`,
		tenantID, disputeID, sd.SuccessorVersion, sd.SupersedesVersion, obligationID, d.LegalEntityID, string(sd.OutcomeCode), sd.Reason, string(sd.ResolutionScope),
		itemsJSON(sd.ScopeItems), refsJSON(sd.EvidenceRefs), sd.AdjudicatorID, sd.AdjudicatorSubject, sd.PolicyVersion, sd.DecisionDate, sd.EffectiveDate,
		refsJSON(sd.RemedyCommandRefs), sd.CorrelationID, now); err != nil {
		return nil, fmt.Errorf("insert successor decision: %w", err)
	}
	if err := insertDisputeEvidence(ctx, tx, d, sd.EvidenceRefs, fmt.Sprintf("dispute %s successor decision v%d", d.DisputeID, sd.SuccessorVersion), a.ActorID); err != nil {
		return nil, err
	}
	if err := appendDisputeEvent(ctx, tx, d, domain.DisputeResolved, domain.DisputeResolved, a.ActorID,
		fmt.Sprintf("successor decision v%d (%s) supersedes v%d: %s", sd.SuccessorVersion, sd.OutcomeCode, sd.SupersedesVersion, sd.Reason), sd.EvidenceRefs); err != nil {
		return nil, err
	}
	payload := struct {
		*domain.Dispute
		SuccessorDecision *domain.SuccessorDecision `json:"successor_decision"`
	}{d, sd}
	if err := s.emit(ctx, tx, tenantID, "obligation.dispute_successor_recorded", obligationID, d.LegalEntityID, payload); err != nil {
		return nil, err
	}
	return sd, tx.Commit(ctx)
}

func listSuccessors(ctx context.Context, tx pgx.Tx, tenantID, disputeID string) ([]domain.SuccessorDecision, error) {
	rows, err := tx.Query(ctx, `SELECT successor_version, supersedes_version, outcome_code, reason, resolution_scope, scope_items, evidence_refs,
		adjudicator_id, adjudicator_subject, policy_version, TO_CHAR(decision_date,'YYYY-MM-DD'), TO_CHAR(effective_date,'YYYY-MM-DD'),
		remedy_command_refs, correlation_id, recorded_at
		FROM obligation_dispute_successors WHERE tenant_id=$1 AND dispute_id=$2 ORDER BY successor_version`, tenantID, disputeID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []domain.SuccessorDecision{}
	for rows.Next() {
		var sd domain.SuccessorDecision
		var outcome, scope string
		var items, evidence, remedy []byte
		if err := rows.Scan(&sd.SuccessorVersion, &sd.SupersedesVersion, &outcome, &sd.Reason, &scope, &items, &evidence, &sd.AdjudicatorID,
			&sd.AdjudicatorSubject, &sd.PolicyVersion, &sd.DecisionDate, &sd.EffectiveDate, &remedy, &sd.CorrelationID, &sd.RecordedAt); err != nil {
			return nil, err
		}
		sd.OutcomeCode, sd.ResolutionScope = domain.OutcomeCode(outcome), domain.DisputeScope(scope)
		sd.ScopeItems, sd.EvidenceRefs, sd.RemedyCommandRefs = []domain.ScopeItem{}, []string{}, []string{}
		_ = json.Unmarshal(items, &sd.ScopeItems)
		_ = json.Unmarshal(evidence, &sd.EvidenceRefs)
		_ = json.Unmarshal(remedy, &sd.RemedyCommandRefs)
		out = append(out, sd)
	}
	return out, rows.Err()
}
