package store

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"zoiko.io/compliance-status-svc/internal/domain"
	"zoiko.io/compliance-status-svc/internal/events"
	"zoiko.io/compliance-status-svc/internal/middleware"
	"zoiko.io/compliance-status-svc/internal/outbox"
)

// Evaluations and the gap register (domain/evaluation.go), in the legacy
// tables compliance_status_records and compliance_gaps. Every read and write
// runs in the caller's tenant under RLS; every write emits its event through
// the transactional outbox in the same transaction.

// EventMeta is the acting principal and correlation of a write.
type EventMeta struct {
	ActorID       string
	CorrelationID string
}

const (
	EventStatusChanged = "compliance.status.changed"
	EventGapDetected   = "compliance.gap.detected"
	EventGapResolved   = "compliance.gap.resolved"
)

// EvaluationStore is the evaluation and gap-register half of the store.
// PgStore implements it beside Store.
type EvaluationStore interface {
	Evaluate(ctx context.Context, c *domain.ComplianceHealth, meta EventMeta) error
	GetEvaluationByID(ctx context.Context, id string) (*domain.ComplianceHealth, error)
	ListEvaluations(ctx context.Context, legalEntityID, jurisdictionID, domainName, status string) ([]domain.ComplianceHealth, error)
	// CreateGap records meta.ActorID as the gap's creator.
	CreateGap(ctx context.Context, g *domain.ComplianceGap, meta EventMeta) error
	ListGaps(ctx context.Context, legalEntityID, domainName, severity, status string) ([]domain.ComplianceGap, error)
	GetGapByID(ctx context.Context, id string) (*domain.ComplianceGap, error)
	// ResolveGap records meta.ActorID as the resolver; it must differ from the
	// gap's creator (domain.ErrSegregationOfDuties), checked under the row lock.
	ResolveGap(ctx context.Context, id string, req *domain.ResolveGapRequest, meta EventMeta) (*domain.ComplianceGap, error)
}

var _ EvaluationStore = (*PgStore)(nil)

// enqueue writes one event to the outbox using the caller's transaction.
func enqueue(ctx context.Context, tx pgx.Tx, eventType, aggregateType, subjectID, tenantID, legalEntityID, jurisdiction string, payload any, meta EventMeta) error {
	id := uuid.NewString()
	envelope := events.BuildEvent(events.PublishParams{
		EventType: eventType, SubjectID: subjectID, TenantID: tenantID,
		LegalEntityID: legalEntityID, Jurisdiction: jurisdiction, ActorID: meta.ActorID,
		CorrelationID: meta.CorrelationID, Payload: payload,
	}, "evt-"+id, time.Now())
	return outbox.Insert(ctx, tx, outbox.Event{
		OutboxEventID: id, AggregateType: aggregateType, AggregateID: subjectID,
		EventType: eventType, TenantID: tenantID, LegalEntityID: legalEntityID,
		ActorID: meta.ActorID, CorrelationID: meta.CorrelationID, Payload: envelope,
	})
}

const evaluationColumns = `status_id, tenant_id, legal_entity_id, jurisdiction_id, domain_name,
	overall_status, health_score, total_obligations, fulfilled_obligations,
	pending_obligations, overdue_obligations, open_exceptions, last_evaluated_at,
	notes, effective_from::text, effective_to::text, created_by, created_at, updated_at`

func scanEvaluation(row pgx.Row) (*domain.ComplianceHealth, error) {
	var c domain.ComplianceHealth
	var status string
	if err := row.Scan(
		&c.StatusID, &c.TenantID, &c.LegalEntityID, &c.JurisdictionID, &c.DomainName,
		&status, &c.HealthScore, &c.TotalObligations, &c.FulfilledObligations,
		&c.PendingObligations, &c.OverdueObligations, &c.OpenExceptions, &c.LastEvaluatedAt,
		&c.Notes, &c.EffectiveFrom, &c.EffectiveTo, &c.CreatedBy, &c.CreatedAt, &c.UpdatedAt,
	); err != nil {
		return nil, err
	}
	c.OverallStatus = domain.EvaluationStatus(status)
	return &c, nil
}

const gapColumns = `gap_id, tenant_id, legal_entity_id, jurisdiction_id, domain_name,
	gap_type, severity, source_reference, description, remediation_plan,
	status, detected_at, resolved_at, created_by, resolved_by, created_at, updated_at`

func scanGap(row pgx.Row) (*domain.ComplianceGap, error) {
	var g domain.ComplianceGap
	var sev, stat string
	if err := row.Scan(
		&g.GapID, &g.TenantID, &g.LegalEntityID, &g.JurisdictionID, &g.DomainName,
		&g.GapType, &sev, &g.SourceReference, &g.Description, &g.RemediationPlan,
		&stat, &g.DetectedAt, &g.ResolvedAt, &g.CreatedBy, &g.ResolvedBy, &g.CreatedAt, &g.UpdatedAt,
	); err != nil {
		return nil, err
	}
	g.Severity = domain.GapSeverity(sev)
	g.Status = domain.GapStatus(stat)
	return &g, nil
}

func (s *PgStore) Evaluate(ctx context.Context, c *domain.ComplianceHealth, meta EventMeta) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := s.setRLS(ctx, tx); err != nil {
		return err
	}

	if c.StatusID == "" {
		c.StatusID = "cstat-" + uuid.New().String()
	}
	c.TenantID = middleware.GetTenantID(ctx)
	now := time.Now().UTC()
	c.LastEvaluatedAt = now
	c.CreatedAt = now
	c.UpdatedAt = now
	if c.DomainName == "" {
		c.DomainName = "OVERALL"
	}
	if c.EffectiveFrom == "" {
		c.EffectiveFrom = now.Format("2006-01-02")
	}
	c.CalculateHealthScore()

	// The upsert may land on the existing row for this entity/jurisdiction/
	// domain, so the stored status_id and created_at are read back.
	err = tx.QueryRow(ctx, `
		INSERT INTO compliance_status_records
			(status_id, tenant_id, legal_entity_id, jurisdiction_id, domain_name,
			 overall_status, health_score, total_obligations, fulfilled_obligations,
			 pending_obligations, overdue_obligations, open_exceptions, last_evaluated_at,
			 notes, effective_from, effective_to, created_by, created_at, updated_at)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19)
		ON CONFLICT (tenant_id, legal_entity_id, jurisdiction_id, domain_name)
		DO UPDATE SET
			overall_status = EXCLUDED.overall_status,
			health_score = EXCLUDED.health_score,
			total_obligations = EXCLUDED.total_obligations,
			fulfilled_obligations = EXCLUDED.fulfilled_obligations,
			pending_obligations = EXCLUDED.pending_obligations,
			overdue_obligations = EXCLUDED.overdue_obligations,
			open_exceptions = EXCLUDED.open_exceptions,
			last_evaluated_at = EXCLUDED.last_evaluated_at,
			notes = EXCLUDED.notes,
			updated_at = EXCLUDED.updated_at
		RETURNING status_id, created_at`,
		c.StatusID, c.TenantID, c.LegalEntityID, c.JurisdictionID, c.DomainName,
		string(c.OverallStatus), c.HealthScore, c.TotalObligations, c.FulfilledObligations,
		c.PendingObligations, c.OverdueObligations, c.OpenExceptions, c.LastEvaluatedAt,
		c.Notes, c.EffectiveFrom, c.EffectiveTo, c.CreatedBy, c.CreatedAt, c.UpdatedAt,
	).Scan(&c.StatusID, &c.CreatedAt)
	if err != nil {
		return fmt.Errorf("upsert compliance evaluation: %w", err)
	}
	if err := enqueue(ctx, tx, EventStatusChanged, "compliance_status", c.StatusID, c.TenantID, c.LegalEntityID, c.JurisdictionID, c, meta); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func (s *PgStore) GetEvaluationByID(ctx context.Context, id string) (*domain.ComplianceHealth, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := s.setRLS(ctx, tx); err != nil {
		return nil, err
	}
	c, err := scanEvaluation(tx.QueryRow(ctx, `SELECT `+evaluationColumns+` FROM compliance_status_records WHERE status_id = $1`, id))
	if err != nil {
		if err == pgx.ErrNoRows {
			return nil, domain.ErrStatusRecordNotFound
		}
		return nil, err
	}
	_ = tx.Commit(ctx)
	return c, nil
}

func (s *PgStore) ListEvaluations(ctx context.Context, legalEntityID, jurisdictionID, domainName, status string) ([]domain.ComplianceHealth, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := s.setRLS(ctx, tx); err != nil {
		return nil, err
	}
	rows, err := tx.Query(ctx, `
		SELECT `+evaluationColumns+`
		FROM compliance_status_records
		WHERE ($1 = '' OR legal_entity_id = $1)
		  AND ($2 = '' OR jurisdiction_id = $2)
		  AND ($3 = '' OR domain_name = $3)
		  AND ($4 = '' OR overall_status = $4)
		ORDER BY health_score ASC, last_evaluated_at DESC`,
		legalEntityID, jurisdictionID, domainName, status,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []domain.ComplianceHealth
	for rows.Next() {
		c, err := scanEvaluation(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *c)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	_ = tx.Commit(ctx)
	return out, nil
}

func (s *PgStore) CreateGap(ctx context.Context, g *domain.ComplianceGap, meta EventMeta) error {
	if meta.ActorID == "" {
		return domain.ErrActorRequired
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := s.setRLS(ctx, tx); err != nil {
		return err
	}

	if g.GapID == "" {
		g.GapID = "cgap-" + uuid.New().String()
	}
	g.TenantID = middleware.GetTenantID(ctx)
	now := time.Now().UTC()
	g.DetectedAt = now
	g.CreatedAt = now
	g.UpdatedAt = now
	if g.Status == "" {
		g.Status = domain.GapOpen
	}
	if g.Severity == "" {
		g.Severity = domain.SeverityMedium
	}
	creator := meta.ActorID
	g.CreatedBy = &creator

	_, err = tx.Exec(ctx, `
		INSERT INTO compliance_gaps
			(gap_id, tenant_id, legal_entity_id, jurisdiction_id, domain_name,
			 gap_type, severity, source_reference, description, remediation_plan,
			 status, detected_at, created_by, created_at, updated_at)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15)`,
		g.GapID, g.TenantID, g.LegalEntityID, g.JurisdictionID, g.DomainName,
		g.GapType, string(g.Severity), g.SourceReference, g.Description, g.RemediationPlan,
		string(g.Status), g.DetectedAt, g.CreatedBy, g.CreatedAt, g.UpdatedAt,
	)
	if err != nil {
		return fmt.Errorf("insert compliance gap: %w", err)
	}
	if err := enqueue(ctx, tx, EventGapDetected, "compliance_gap", g.GapID, g.TenantID, g.LegalEntityID, g.JurisdictionID, g, meta); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func (s *PgStore) ListGaps(ctx context.Context, legalEntityID, domainName, severity, status string) ([]domain.ComplianceGap, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := s.setRLS(ctx, tx); err != nil {
		return nil, err
	}
	rows, err := tx.Query(ctx, `
		SELECT `+gapColumns+`
		FROM compliance_gaps
		WHERE ($1 = '' OR legal_entity_id = $1)
		  AND ($2 = '' OR domain_name = $2)
		  AND ($3 = '' OR severity = $3)
		  AND ($4 = '' OR status = $4)
		ORDER BY detected_at DESC`,
		legalEntityID, domainName, severity, status,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []domain.ComplianceGap
	for rows.Next() {
		g, err := scanGap(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *g)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	_ = tx.Commit(ctx)
	return out, nil
}

func (s *PgStore) GetGapByID(ctx context.Context, id string) (*domain.ComplianceGap, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := s.setRLS(ctx, tx); err != nil {
		return nil, err
	}
	g, err := scanGap(tx.QueryRow(ctx, `SELECT `+gapColumns+` FROM compliance_gaps WHERE gap_id = $1`, id))
	if err != nil {
		if err == pgx.ErrNoRows {
			return nil, domain.ErrGapNotFound
		}
		return nil, err
	}
	_ = tx.Commit(ctx)
	return g, nil
}

func (s *PgStore) ResolveGap(ctx context.Context, id string, req *domain.ResolveGapRequest, meta EventMeta) (*domain.ComplianceGap, error) {
	if meta.ActorID == "" {
		return nil, domain.ErrActorRequired
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := s.setRLS(ctx, tx); err != nil {
		return nil, err
	}

	g, err := scanGap(tx.QueryRow(ctx, `SELECT `+gapColumns+` FROM compliance_gaps WHERE gap_id = $1 FOR UPDATE`, id))
	if err != nil {
		if err == pgx.ErrNoRows {
			return nil, domain.ErrGapNotFound
		}
		return nil, err
	}
	if g.Status == domain.GapResolved {
		return nil, domain.ErrGapAlreadyResolved
	}
	// Segregation of duties, under the row lock: the principal who logged the
	// gap may not resolve it. A gap logged before creators were recorded
	// (created_by NULL) has no creator to compare against.
	if g.CreatedBy != nil && *g.CreatedBy == meta.ActorID {
		return nil, domain.ErrSegregationOfDuties
	}

	now := time.Now().UTC()
	g.Status = domain.GapResolved
	g.ResolvedAt = &now
	if req.RemediationNotes != "" {
		g.RemediationPlan = g.RemediationPlan + " | Resolved: " + req.RemediationNotes
	}
	g.UpdatedAt = now
	resolver := meta.ActorID
	g.ResolvedBy = &resolver

	_, err = tx.Exec(ctx, `
		UPDATE compliance_gaps
		SET status=$1, remediation_plan=$2, resolved_at=$3, resolved_by=$4, updated_at=$5
		WHERE gap_id=$6`,
		string(g.Status), g.RemediationPlan, g.ResolvedAt, g.ResolvedBy, g.UpdatedAt, id,
	)
	if err != nil {
		return nil, fmt.Errorf("resolve compliance gap: %w", err)
	}
	if err := enqueue(ctx, tx, EventGapResolved, "compliance_gap", g.GapID, g.TenantID, g.LegalEntityID, g.JurisdictionID, g, meta); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return g, nil
}
