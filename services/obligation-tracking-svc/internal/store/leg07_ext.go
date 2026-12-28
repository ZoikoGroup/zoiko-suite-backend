package store

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"zoiko.io/obligation-tracking-svc/internal/domain"
	"zoiko.io/obligation-tracking-svc/internal/events"
	"zoiko.io/obligation-tracking-svc/internal/middleware"
)

// DueSweepActor is recorded as the actor of every obligation the sweep announces as due.
const DueSweepActor = "system:obligation-due-sweep"

// ExtStore is the persistence for the LEG-07 completion (migration 000005). It is separate from Store so the
// existing handlers and their doubles are untouched.
type ExtStore interface {
	RecordEvidence(ctx context.Context, obligationID string, r domain.RecordEvidenceRequest) (*domain.ObligationEvidence, error)
	GetEvidence(ctx context.Context, obligationID string) (*domain.EvidenceSummary, error)
	CountEvidence(ctx context.Context, obligationID string, kind domain.EvidenceKind) (int, error)
	GetDueSchedule(ctx context.Context, legalEntityID string, windowDays int, now time.Time) (*domain.DueSchedule, error)
	// GetOverdueCritical lists open obligations past their due date whose risk is HIGH or CRITICAL.
	GetOverdueCritical(ctx context.Context, legalEntityID string, now time.Time) ([]domain.Obligation, error)
	GetContractObligationMap(ctx context.Context, contractID string) (*domain.ContractObligationMap, error)
	// MarkDueSweep announces up to limit ACTIVE obligations whose due date has arrived as DUE and returns how many.
	MarkDueSweep(ctx context.Context, now time.Time, limit int) (int, error)
}

var _ ExtStore = (*PgStore)(nil)

func (s *PgStore) recordScheduleBasis(ctx context.Context, tx pgx.Tx, tenantID string, o *domain.Obligation, b *domain.ScheduleBasis, actor string) error {
	ins := func(kind domain.EvidenceKind, ref, desc string) error {
		_, err := tx.Exec(ctx, `INSERT INTO obligation_evidence (evidence_id, tenant_id, obligation_id, legal_entity_id, kind, reference, description, recorded_by)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8)`, "oev-"+uuid.NewString(), tenantID, o.ObligationID, o.LegalEntityID, string(kind), ref, desc, actor)
		return err
	}
	if span := strings.TrimSpace(b.SourceSpan); span != "" {
		ref := o.SourceID
		if o.SourceClauseID != nil && *o.SourceClauseID != "" {
			ref = *o.SourceClauseID
		}
		desc := span
		if b.SourceContractVersion != nil {
			desc += " (contract version " + strconv.Itoa(*b.SourceContractVersion) + ")"
		}
		if err := ins(domain.EvidenceSourceSpan, ref, desc); err != nil {
			return err
		}
	}
	if b.SourceCheck != "" {
		return ins(domain.EvidenceSourceContractCheck, o.SourceID, b.SourceCheck)
	}
	return nil
}

func (s *PgStore) RecordEvidence(ctx context.Context, obligationID string, r domain.RecordEvidenceRequest) (*domain.ObligationEvidence, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	tenantID, err := s.setRLS(ctx, tx)
	if err != nil {
		return nil, err
	}
	actor, err := actorOf(ctx)
	if err != nil {
		return nil, err
	}
	o, err := s.lockObligation(ctx, tx, obligationID, tenantID)
	if err != nil {
		return nil, err
	}
	e := &domain.ObligationEvidence{EvidenceID: "oev-" + uuid.NewString(), ObligationID: obligationID, Kind: r.Kind,
		Reference: r.Reference, Description: r.Description, RecordedBy: actor}
	if err := tx.QueryRow(ctx, `INSERT INTO obligation_evidence (evidence_id, tenant_id, obligation_id, legal_entity_id, kind, reference, description, recorded_by)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8) RETURNING recorded_at`,
		e.EvidenceID, tenantID, obligationID, o.LegalEntityID, e.Kind, e.Reference, e.Description, actor).Scan(&e.RecordedAt); err != nil {
		return nil, err
	}
	if err := s.emitAt(ctx, tx, tenantID, "obligation.evidence_recorded", obligationID, o.LegalEntityID, e, domain.AggregateRowVersion(o, obligationID)); err != nil {
		return nil, err
	}
	return e, tx.Commit(ctx)
}

func (s *PgStore) GetEvidence(ctx context.Context, obligationID string) (*domain.EvidenceSummary, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	tenantID, err := s.setRLS(ctx, tx)
	if err != nil {
		return nil, err
	}
	var n int
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM obligations WHERE obligation_id=$1 AND tenant_id=$2`, obligationID, tenantID).Scan(&n); err != nil {
		return nil, err
	}
	if n == 0 {
		return nil, domain.ErrObligationNotFound
	}
	rows, err := tx.Query(ctx, `SELECT evidence_id, obligation_id, kind, reference, description, recorded_by, recorded_at
		FROM obligation_evidence WHERE obligation_id=$1 AND tenant_id=$2 ORDER BY recorded_at, evidence_id`, obligationID, tenantID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := &domain.EvidenceSummary{ObligationID: obligationID, ByKind: map[string]int{}, Evidence: []domain.ObligationEvidence{}, CompletionEvidence: "NOT_PROVIDED"}
	for rows.Next() {
		var e domain.ObligationEvidence
		if err := rows.Scan(&e.EvidenceID, &e.ObligationID, &e.Kind, &e.Reference, &e.Description, &e.RecordedBy, &e.RecordedAt); err != nil {
			return nil, err
		}
		out.Evidence = append(out.Evidence, e)
		out.ByKind[e.Kind]++
		if e.Kind == string(domain.EvidenceCompletion) {
			out.CompletionEvidence = "PRESENT"
		}
	}
	return out, rows.Err()
}

func (s *PgStore) CountEvidence(ctx context.Context, obligationID string, kind domain.EvidenceKind) (int, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	tenantID, err := s.setRLS(ctx, tx)
	if err != nil {
		return 0, err
	}
	var n int
	err = tx.QueryRow(ctx, `SELECT count(*) FROM obligation_evidence WHERE obligation_id=$1 AND tenant_id=$2 AND kind=$3`,
		obligationID, tenantID, string(kind)).Scan(&n)
	return n, err
}

func openObligations(ctx context.Context, tx pgx.Tx, where string, args ...any) ([]domain.Obligation, error) {
	rows, err := tx.Query(ctx, `SELECT `+obligationColumns+` FROM obligations WHERE `+where+` ORDER BY due_date, obligation_id`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []domain.Obligation{}
	for rows.Next() {
		o, err := scanObligation(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *o)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, overlayAll(ctx, tx, out)
}

// overlayAll attaches the dispute overlay (badge) to each listed obligation.
func overlayAll(ctx context.Context, tx pgx.Tx, out []domain.Obligation) error {
	if len(out) == 0 {
		return nil
	}
	ptrs := make([]*domain.Obligation, len(out))
	for i := range out {
		ptrs[i] = &out[i]
	}
	return attachOverlays(ctx, tx, out[0].TenantID, ptrs...)
}

const openStatuses = `status IN ('ACTIVE','DUE','IN_PROGRESS')`

// heldByDispute is true for an obligation with an open dispute case. It only labels (the dispute badge, the
// held_by_dispute count): an open case never removes an obligation from the overdue lists or the due sweep.
const heldByDispute = `EXISTS (SELECT 1 FROM obligation_disputes d WHERE d.tenant_id=obligations.tenant_id AND d.obligation_id=obligations.obligation_id AND d.status IN ('OPEN','IN_REVIEW','ESCALATED'))`

func (s *PgStore) GetDueSchedule(ctx context.Context, legalEntityID string, windowDays int, now time.Time) (*domain.DueSchedule, error) {
	if windowDays <= 0 {
		windowDays = domain.DefaultDueWindowDays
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
	today := now.UTC().Format(domain.DateLayout)
	edge := now.UTC().AddDate(0, 0, windowDays).Format(domain.DateLayout)
	out := &domain.DueSchedule{AsOf: today, WindowDays: windowDays}
	if out.Overdue, err = openObligations(ctx, tx, `tenant_id=$1 AND `+openStatuses+` AND ($2='' OR legal_entity_id=$2) AND due_date < $3::date`, tenantID, legalEntityID, today); err != nil {
		return nil, err
	}
	if out.DueSoon, err = openObligations(ctx, tx, `tenant_id=$1 AND `+openStatuses+` AND ($2='' OR legal_entity_id=$2) AND due_date >= $3::date AND due_date <= $4::date`, tenantID, legalEntityID, today, edge); err != nil {
		return nil, err
	}
	if err = tx.QueryRow(ctx, `SELECT count(*) FROM obligations WHERE tenant_id=$1 AND `+openStatuses+` AND ($2='' OR legal_entity_id=$2) AND due_date > $3::date`,
		tenantID, legalEntityID, edge).Scan(&out.Later); err != nil {
		return nil, err
	}
	err = tx.QueryRow(ctx, `SELECT count(*) FROM obligations WHERE tenant_id=$1 AND `+openStatuses+` AND ($2='' OR legal_entity_id=$2) AND due_date < $3::date AND `+heldByDispute,
		tenantID, legalEntityID, today).Scan(&out.HeldByDispute)
	return out, err
}

func (s *PgStore) GetOverdueCritical(ctx context.Context, legalEntityID string, now time.Time) ([]domain.Obligation, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	tenantID, err := s.setRLS(ctx, tx)
	if err != nil {
		return nil, err
	}
	return openObligations(ctx, tx, `tenant_id=$1 AND `+openStatuses+` AND risk_level IN ('HIGH','CRITICAL')
		AND ($2='' OR legal_entity_id=$2) AND due_date < $3::date`, tenantID, legalEntityID, now.UTC().Format(domain.DateLayout))
}

func (s *PgStore) GetContractObligationMap(ctx context.Context, contractID string) (*domain.ContractObligationMap, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	tenantID, err := s.setRLS(ctx, tx)
	if err != nil {
		return nil, err
	}
	obs, err := openObligations(ctx, tx, `tenant_id=$1 AND source_id=$2`, tenantID, contractID)
	if err != nil {
		return nil, err
	}
	counts := map[string]int{}
	rows, err := tx.Query(ctx, `SELECT obligation_id, count(*) FROM obligation_evidence WHERE tenant_id=$1 AND obligation_id IN
		(SELECT obligation_id FROM obligations WHERE tenant_id=$1 AND source_id=$2) GROUP BY obligation_id`, tenantID, contractID)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var id string
		var n int
		if err := rows.Scan(&id, &n); err != nil {
			rows.Close()
			return nil, err
		}
		counts[id] = n
	}
	rows.Close()
	out := &domain.ContractObligationMap{ContractID: contractID, Total: len(obs), ByStatus: map[domain.ObligationStatus]int{},
		Obligations: []domain.MappedObligation{}}
	for _, o := range obs {
		out.ByStatus[o.Status]++
		out.Obligations = append(out.Obligations, domain.MappedObligation{Obligation: o, EvidenceCount: counts[o.ObligationID]})
	}
	return out, nil
}

type dueRow struct{ tenantID, obligationID string }

// MarkDueSweep announces ACTIVE obligations whose due date has arrived as DUE. The basis is the date alone. Finding
// the rows crosses tenants through migration 000005's SELECT-only policy; each is announced in a transaction scoped
// to its own tenant, re-checked under FOR UPDATE so a completion or waiver that landed first wins.
func (s *PgStore) MarkDueSweep(ctx context.Context, now time.Time, limit int) (int, error) {
	today := now.UTC().Format(domain.DateLayout)
	var due []dueRow
	if err := func() error {
		tx, err := s.pool.Begin(ctx)
		if err != nil {
			return err
		}
		defer func() { _ = tx.Rollback(ctx) }()
		if _, err := tx.Exec(ctx, "SELECT set_config('app.obligation_due', 'true', true)"); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `SELECT tenant_id, obligation_id FROM obligations WHERE status='ACTIVE' AND due_date <= $1::date
			ORDER BY due_date LIMIT $2`, today, limit)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var d dueRow
			if err := rows.Scan(&d.tenantID, &d.obligationID); err != nil {
				return err
			}
			due = append(due, d)
		}
		return rows.Err()
	}(); err != nil {
		return 0, fmt.Errorf("scan due obligations: %w", err)
	}
	// one system-originated correlation id per run, shared by every event the run emits
	runID := events.NewRunCorrelationID()
	closed := 0
	for _, d := range due {
		ok, err := s.markDueOne(d, today, runID)
		if err != nil {
			return closed, fmt.Errorf("mark obligation %s due: %w", d.obligationID, err)
		}
		if ok {
			closed++
		}
	}
	return closed, nil
}

func (s *PgStore) markDueOne(d dueRow, today, runID string) (bool, error) {
	ctx := WithAudit(middleware.WithTenant(context.Background(), d.tenantID), Audit{ActorID: DueSweepActor, CorrelationID: runID})
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	tenantID, err := s.setRLS(ctx, tx)
	if err != nil {
		return false, err
	}
	o, err := s.lockObligation(ctx, tx, d.obligationID, tenantID)
	if err != nil {
		if errors.Is(err, domain.ErrObligationNotFound) {
			return false, nil
		}
		return false, err
	}
	if o.Status != domain.ObligationStatusActive || o.DueDate > today {
		return false, nil
	}
	// An open dispute case does not hold the sweep: automatic due health continues (no automatic tolling).
	now := time.Now().UTC()
	actor := DueSweepActor
	o.Status, o.DueMarkedBy, o.DueMarkedAt, o.UpdatedAt = domain.ObligationStatusDue, &actor, &now, now
	if err := execUpdate(ctx, tx, o, `UPDATE obligations SET status='DUE', due_marked_by=$1, due_marked_at=$2, updated_at=$2
		WHERE obligation_id=$3 AND tenant_id=$4`, actor, now, d.obligationID, tenantID); err != nil {
		return false, err
	}
	payload := map[string]any{"obligation": o, "basis": "DATE_ONLY"}
	if err := s.emit(ctx, tx, tenantID, "obligation.due", o.ObligationID, o.LegalEntityID, payload); err != nil {
		return false, err
	}
	return true, tx.Commit(ctx)
}
