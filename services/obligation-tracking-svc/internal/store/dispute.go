package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"zoiko.io/obligation-tracking-svc/internal/domain"
)

// DisputeStore is the persistence of the dispute resolution path (migration 000007). It is separate from Store and
// ExtStore so the existing handlers and their doubles are untouched.
type DisputeStore interface {
	RaiseDispute(ctx context.Context, obligationID string, req domain.RaiseDisputeRequest) (*domain.Dispute, error)
	StartDisputeReview(ctx context.Context, disputeID string, req domain.StartDisputeReviewRequest) (*domain.Dispute, error)
	EscalateDispute(ctx context.Context, disputeID string, req domain.EscalateDisputeRequest) (*domain.Dispute, error)
	ResolveDispute(ctx context.Context, disputeID string, req domain.ResolveDisputeRequest) (*domain.Dispute, error)
	WithdrawDispute(ctx context.Context, disputeID string, req domain.WithdrawDisputeRequest) (*domain.Dispute, error)
	GetDispute(ctx context.Context, disputeID string) (*domain.DisputeDetail, error)
	ListDisputes(ctx context.Context, obligationID string) ([]domain.Dispute, error)
}

var _ DisputeStore = (*PgStore)(nil)

type expectedDisputeVersionKey struct{}

// WithExpectedDisputeVersion makes the next dispute command check, under the dispute's row lock, that the dispute's
// row_version is v before changing anything; a mismatch fails with domain.VersionConflict.
func WithExpectedDisputeVersion(ctx context.Context, v int64) context.Context {
	return context.WithValue(ctx, expectedDisputeVersionKey{}, v)
}

const disputeColumns = `dispute_id, tenant_id, obligation_id, legal_entity_id, status, reason, counterparty_position, evidence_refs,
	raised_by, raised_at, review_started_by, review_started_at, escalated_by, escalated_at, escalation_reason,
	resolved_by, resolved_at, resolution, withdrawn_by, withdrawn_at, withdrawal_reason, updated_at, row_version`

func scanDispute(row pgx.Row) (*domain.Dispute, error) {
	var d domain.Dispute
	var status string
	var refs []byte
	err := row.Scan(&d.DisputeID, &d.TenantID, &d.ObligationID, &d.LegalEntityID, &status, &d.Reason, &d.CounterpartyPosition, &refs,
		&d.RaisedBy, &d.RaisedAt, &d.ReviewStartedBy, &d.ReviewStartedAt, &d.EscalatedBy, &d.EscalatedAt, &d.EscalationReason,
		&d.ResolvedBy, &d.ResolvedAt, &d.Resolution, &d.WithdrawnBy, &d.WithdrawnAt, &d.WithdrawalReason, &d.UpdatedAt, &d.RowVersion)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, domain.ErrDisputeNotFound
		}
		return nil, err
	}
	d.Status = domain.DisputeStatus(status)
	d.EvidenceRefs = []string{}
	if len(refs) > 0 {
		_ = json.Unmarshal(refs, &d.EvidenceRefs)
	}
	return &d, nil
}

// hasOpenDispute reports whether an open dispute holds the obligation. Callers hold the obligation lock.
func hasOpenDispute(ctx context.Context, tx pgx.Tx, tenantID, obligationID string) (bool, error) {
	var held bool
	err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM obligation_disputes WHERE tenant_id=$1 AND obligation_id=$2
		AND status IN ('RAISED','UNDER_REVIEW','ESCALATED'))`, tenantID, obligationID).Scan(&held)
	return held, err
}

func (s *PgStore) lockDispute(ctx context.Context, tx pgx.Tx, id, tenantID string) (*domain.Dispute, error) {
	d, err := scanDispute(tx.QueryRow(ctx, `SELECT `+disputeColumns+` FROM obligation_disputes WHERE dispute_id=$1 AND tenant_id=$2 FOR UPDATE`, id, tenantID))
	if err != nil {
		return nil, err
	}
	if exp, ok := ctx.Value(expectedDisputeVersionKey{}).(int64); ok && exp != d.RowVersion {
		return nil, domain.VersionConflict{Current: d.RowVersion}
	}
	return d, nil
}

func refsJSON(refs []string) []byte {
	if refs == nil {
		refs = []string{}
	}
	b, _ := json.Marshal(refs)
	return b
}

// appendDisputeEvent writes the next history row of a dispute.
func appendDisputeEvent(ctx context.Context, tx pgx.Tx, d *domain.Dispute, from, to domain.DisputeStatus, actor, note string, refs []string) error {
	corr := ""
	if a, ok := AuditFrom(ctx); ok {
		corr = a.CorrelationID
	}
	_, err := tx.Exec(ctx, `INSERT INTO obligation_dispute_events
		(tenant_id, dispute_id, seq, obligation_id, from_status, to_status, actor_id, note, evidence_refs, correlation_id)
		SELECT $1, $2, COALESCE(MAX(seq),0)+1, $3, $4, $5, $6, $7, $8, $9 FROM obligation_dispute_events WHERE tenant_id=$1 AND dispute_id=$2`,
		d.TenantID, d.DisputeID, d.ObligationID, string(from), string(to), actor, note, refsJSON(refs), corr)
	return err
}

func insertDisputeEvidence(ctx context.Context, tx pgx.Tx, d *domain.Dispute, refs []string, desc, actor string) error {
	for _, ref := range refs {
		if _, err := tx.Exec(ctx, `INSERT INTO obligation_evidence (evidence_id, tenant_id, obligation_id, legal_entity_id, kind, reference, description, recorded_by)
			VALUES ($1,$2,$3,$4,'DISPUTE',$5,$6,$7)`, "oev-"+uuid.NewString(), d.TenantID, d.ObligationID, d.LegalEntityID, ref, desc, actor); err != nil {
			return err
		}
	}
	return nil
}

func (s *PgStore) RaiseDispute(ctx context.Context, obligationID string, req domain.RaiseDisputeRequest) (*domain.Dispute, error) {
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
	actor, err := actorOf(ctx)
	if err != nil {
		return nil, err
	}
	// The obligation lock serialises this with RecordBreach and with another dispute being raised.
	o, err := s.lockObligation(ctx, tx, obligationID, tenantID)
	if err != nil {
		return nil, err
	}
	switch o.Status {
	case domain.ObligationStatusActive, domain.ObligationStatusDue, domain.ObligationStatusInProgress:
	default:
		return nil, domain.ErrWrongStatus
	}
	if held, err := hasOpenDispute(ctx, tx, tenantID, obligationID); err != nil {
		return nil, err
	} else if held {
		return nil, domain.ErrDisputeOpen
	}
	now := time.Now().UTC()
	d := &domain.Dispute{DisputeID: "dsp-" + uuid.NewString(), TenantID: tenantID, ObligationID: obligationID, LegalEntityID: o.LegalEntityID,
		Status: domain.DisputeRaised, Reason: req.Reason, CounterpartyPosition: req.CounterpartyPosition, EvidenceRefs: req.EvidenceRefs,
		RaisedBy: actor, RaisedAt: now, UpdatedAt: now, RowVersion: 1}
	if _, err := tx.Exec(ctx, `INSERT INTO obligation_disputes
		(dispute_id, tenant_id, obligation_id, legal_entity_id, status, reason, counterparty_position, evidence_refs, raised_by, raised_at, updated_at)
		VALUES ($1,$2,$3,$4,'RAISED',$5,$6,$7,$8,$9,$9)`,
		d.DisputeID, tenantID, obligationID, d.LegalEntityID, d.Reason, d.CounterpartyPosition, refsJSON(d.EvidenceRefs), actor, now); err != nil {
		return nil, fmt.Errorf("insert dispute: %w", err)
	}
	if err := insertDisputeEvidence(ctx, tx, d, d.EvidenceRefs, "dispute "+d.DisputeID+" raised", actor); err != nil {
		return nil, err
	}
	if err := appendDisputeEvent(ctx, tx, d, "", domain.DisputeRaised, actor, d.Reason, d.EvidenceRefs); err != nil {
		return nil, err
	}
	if err := s.emit(ctx, tx, tenantID, "obligation.dispute_raised", obligationID, d.LegalEntityID, d); err != nil {
		return nil, err
	}
	return d, tx.Commit(ctx)
}

// transition is the shared shape of the four dispute commands: lock the dispute, check it is in one of from, apply
// the change, append the history row and emit the event.
func (s *PgStore) transition(ctx context.Context, disputeID string, from []domain.DisputeStatus, to domain.DisputeStatus, eventType, note string, refs []string,
	check func(d *domain.Dispute, actor string) error, apply func(d *domain.Dispute, actor string, now time.Time) error) (*domain.Dispute, error) {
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
	d, err := s.lockDispute(ctx, tx, disputeID, tenantID)
	if err != nil {
		return nil, err
	}
	ok := false
	for _, f := range from {
		ok = ok || d.Status == f
	}
	if !ok {
		return nil, domain.ErrDisputeWrongStatus
	}
	if err := check(d, actor); err != nil {
		return nil, err
	}
	prev := d.Status
	now := time.Now().UTC()
	d.Status, d.UpdatedAt = to, now
	if err := apply(d, actor, now); err != nil {
		return nil, err
	}
	if err := tx.QueryRow(ctx, `UPDATE obligation_disputes SET status=$1, review_started_by=$2, review_started_at=$3, escalated_by=$4, escalated_at=$5,
		escalation_reason=$6, resolved_by=$7, resolved_at=$8, resolution=$9, withdrawn_by=$10, withdrawn_at=$11, withdrawal_reason=$12, updated_at=$13
		WHERE dispute_id=$14 AND tenant_id=$15 RETURNING row_version`,
		string(d.Status), d.ReviewStartedBy, d.ReviewStartedAt, d.EscalatedBy, d.EscalatedAt, d.EscalationReason,
		d.ResolvedBy, d.ResolvedAt, d.Resolution, d.WithdrawnBy, d.WithdrawnAt, d.WithdrawalReason, d.UpdatedAt, disputeID, tenantID).Scan(&d.RowVersion); err != nil {
		return nil, fmt.Errorf("update dispute: %w", err)
	}
	if len(refs) > 0 {
		if err := insertDisputeEvidence(ctx, tx, d, refs, "dispute "+d.DisputeID+" "+string(to), actor); err != nil {
			return nil, err
		}
	}
	if err := appendDisputeEvent(ctx, tx, d, prev, to, actor, note, refs); err != nil {
		return nil, err
	}
	if err := s.emit(ctx, tx, tenantID, eventType, d.ObligationID, d.LegalEntityID, d); err != nil {
		return nil, err
	}
	return d, tx.Commit(ctx)
}

func noCheck(*domain.Dispute, string) error { return nil }

// notRaiser is the maker-checker rule: the deciding principal is not the one who raised the dispute.
func notRaiser(d *domain.Dispute, actor string) error {
	if d.RaisedBy == actor {
		return domain.ErrDisputeSegregationOfDuties
	}
	return nil
}

func (s *PgStore) StartDisputeReview(ctx context.Context, id string, req domain.StartDisputeReviewRequest) (*domain.Dispute, error) {
	return s.transition(ctx, id, []domain.DisputeStatus{domain.DisputeRaised}, domain.DisputeUnderReview, "obligation.dispute_review_started", req.Note, nil,
		notRaiser, func(d *domain.Dispute, actor string, now time.Time) error {
			d.ReviewStartedBy, d.ReviewStartedAt = &actor, &now
			return nil
		})
}

func (s *PgStore) EscalateDispute(ctx context.Context, id string, req domain.EscalateDisputeRequest) (*domain.Dispute, error) {
	if err := req.Validate(); err != nil {
		return nil, err
	}
	return s.transition(ctx, id, []domain.DisputeStatus{domain.DisputeRaised, domain.DisputeUnderReview}, domain.DisputeEscalated, "obligation.dispute_escalated",
		req.EscalationReason, nil, noCheck, func(d *domain.Dispute, actor string, now time.Time) error {
			d.EscalatedBy, d.EscalatedAt, d.EscalationReason = &actor, &now, &req.EscalationReason
			return nil
		})
}

func (s *PgStore) ResolveDispute(ctx context.Context, id string, req domain.ResolveDisputeRequest) (*domain.Dispute, error) {
	if err := req.Validate(); err != nil {
		return nil, err
	}
	return s.transition(ctx, id, []domain.DisputeStatus{domain.DisputeUnderReview, domain.DisputeEscalated}, domain.DisputeResolved, "obligation.dispute_resolved",
		req.Resolution, req.EvidenceRefs, notRaiser, func(d *domain.Dispute, actor string, now time.Time) error {
			d.ResolvedBy, d.ResolvedAt, d.Resolution = &actor, &now, &req.Resolution
			return nil
		})
}

func (s *PgStore) WithdrawDispute(ctx context.Context, id string, req domain.WithdrawDisputeRequest) (*domain.Dispute, error) {
	if err := req.Validate(); err != nil {
		return nil, err
	}
	return s.transition(ctx, id, []domain.DisputeStatus{domain.DisputeRaised, domain.DisputeUnderReview, domain.DisputeEscalated}, domain.DisputeWithdrawn,
		"obligation.dispute_withdrawn", req.WithdrawalReason, nil,
		func(d *domain.Dispute, actor string) error {
			if d.RaisedBy != actor {
				return domain.ErrDisputeWithdrawOnlyRaiser
			}
			return nil
		}, func(d *domain.Dispute, actor string, now time.Time) error {
			d.WithdrawnBy, d.WithdrawnAt, d.WithdrawalReason = &actor, &now, &req.WithdrawalReason
			return nil
		})
}

func (s *PgStore) GetDispute(ctx context.Context, id string) (*domain.DisputeDetail, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	tenantID, err := s.setRLS(ctx, tx)
	if err != nil {
		return nil, err
	}
	d, err := scanDispute(tx.QueryRow(ctx, `SELECT `+disputeColumns+` FROM obligation_disputes WHERE dispute_id=$1 AND tenant_id=$2`, id, tenantID))
	if err != nil {
		return nil, err
	}
	rows, err := tx.Query(ctx, `SELECT seq, from_status, to_status, actor_id, note, evidence_refs, correlation_id, occurred_at
		FROM obligation_dispute_events WHERE dispute_id=$1 AND tenant_id=$2 ORDER BY seq`, id, tenantID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := &domain.DisputeDetail{Dispute: *d, History: []domain.DisputeEvent{}}
	for rows.Next() {
		var e domain.DisputeEvent
		var refs []byte
		if err := rows.Scan(&e.Seq, &e.FromStatus, &e.ToStatus, &e.ActorID, &e.Note, &refs, &e.CorrelationID, &e.OccurredAt); err != nil {
			return nil, err
		}
		e.EvidenceRefs = []string{}
		_ = json.Unmarshal(refs, &e.EvidenceRefs)
		out.History = append(out.History, e)
	}
	return out, rows.Err()
}

func (s *PgStore) ListDisputes(ctx context.Context, obligationID string) ([]domain.Dispute, error) {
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
	rows, err := tx.Query(ctx, `SELECT `+disputeColumns+` FROM obligation_disputes WHERE obligation_id=$1 AND tenant_id=$2 ORDER BY raised_at, dispute_id`, obligationID, tenantID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []domain.Dispute{}
	for rows.Next() {
		d, err := scanDispute(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *d)
	}
	return out, rows.Err()
}
