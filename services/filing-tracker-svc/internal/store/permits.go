package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"zoiko.io/filing-tracker-svc/internal/domain"
	"zoiko.io/filing-tracker-svc/internal/events"
	"zoiko.io/filing-tracker-svc/internal/middleware"
	"zoiko.io/filing-tracker-svc/internal/outbox"
)

// PermitFilter narrows the register list. Status may be a stored status or a derived one (EXPIRED, RENEWAL_PENDING).
type PermitFilter struct {
	LegalEntityID      string
	PermitType         string
	Status             string
	JurisdictionID     string
	ExpiringWithinDays int // 0 = no filter
	Today              string
	Limit, Offset      int
}

// PermitStore is the persistence for LEG-10, separate from Store so the filing handlers and their doubles are untouched.
type PermitStore interface {
	CreatePermit(ctx context.Context, p *domain.Permit, meta EventMeta) error
	GetPermit(ctx context.Context, id, today string) (*domain.Permit, error)
	GetPermitDetail(ctx context.Context, id, today string) (*domain.PermitDetail, error)
	ListPermits(ctx context.Context, f PermitFilter) ([]domain.Permit, error)
	PermitSummary(ctx context.Context, legalEntityID, today string) (*domain.PermitSummary, error)
	RecordPermitIssue(ctx context.Context, id string, r domain.RecordIssueRequest, today string, meta EventMeta) (*domain.Permit, error)
	RecordRenewalApplication(ctx context.Context, id string, r domain.RenewalApplicationRequest, today string, meta EventMeta) (*domain.Permit, error)
	RenewPermit(ctx context.Context, id string, r domain.RenewRequest, today string, meta EventMeta) (*domain.Permit, error)
	SuspendPermit(ctx context.Context, id string, r domain.StatusChangeRequest, today string, meta EventMeta) (*domain.Permit, error)
	ReinstatePermit(ctx context.Context, id string, r domain.StatusChangeRequest, today string, meta EventMeta) (*domain.Permit, error)
	RevokePermit(ctx context.Context, id string, r domain.StatusChangeRequest, today string, meta EventMeta) (*domain.Permit, error)
	SurrenderPermit(ctx context.Context, id string, r domain.StatusChangeRequest, today string, meta EventMeta) (*domain.Permit, error)
	// WithdrawPermit withdraws an application the authority has not yet decided. Only an APPLIED permit can be withdrawn.
	WithdrawPermit(ctx context.Context, id string, r domain.StatusChangeRequest, today string, meta EventMeta) (*domain.Permit, error)
	AddPermitScopeItem(ctx context.Context, id string, r domain.AddScopeItemRequest, today string, meta EventMeta) (*domain.PermitScopeItem, error)
	EndPermitScopeItem(ctx context.Context, id, scopeID string, r domain.EndScopeItemRequest, today string, meta EventMeta) (*domain.PermitScopeItem, error)
	ListPermitScope(ctx context.Context, id string) ([]domain.PermitScopeItem, error)
	// SubmitPermitApplication moves an APPLIED permit to PENDING: submitted to the authority, with its reference.
	SubmitPermitApplication(ctx context.Context, id string, r domain.SubmitApplicationRequest, today string, meta EventMeta) (*domain.Permit, error)
	// RecordPermitExpiry records expiry against the authority's evidence. It is final.
	RecordPermitExpiry(ctx context.Context, id string, r domain.RecordExpiryRequest, today string, meta EventMeta) (*domain.Permit, error)
	AddPermitCondition(ctx context.Context, id string, r domain.AddConditionRequest, today string, meta EventMeta) (*domain.PermitCondition, error)
	MeetPermitCondition(ctx context.Context, id, conditionID string, r domain.MeetConditionRequest, today string, meta EventMeta) (*domain.PermitCondition, error)
	ListPermitConditions(ctx context.Context, id, today string) ([]domain.PermitCondition, error)
	// ListRegisterConditions lists the entity's open conditions on live permits, overdue first, optionally only
	// those due within withinDays (0 = all open, including undated).
	ListRegisterConditions(ctx context.Context, legalEntityID, today string, withinDays int) ([]domain.PermitCondition, error)
	AddPermitEvidence(ctx context.Context, id string, r domain.AddPermitEvidenceRequest, meta EventMeta) (*domain.PermitEvidence, error)
	ListPermitEvidence(ctx context.Context, id string) ([]domain.PermitEvidence, error)
	ListPermitEvents(ctx context.Context, id string) ([]domain.PermitEvent, error)
}

var _ PermitStore = (*PgStore)(nil)

const permitColumns = `permit_id, tenant_id, legal_entity_id, permit_type, title, authority, jurisdiction_id, scope, status,
	COALESCE(permit_no,''), COALESCE(TO_CHAR(applied_on,'YYYY-MM-DD'),''), COALESCE(TO_CHAR(issued_on,'YYYY-MM-DD'),''),
	COALESCE(TO_CHAR(valid_from,'YYYY-MM-DD'),''), COALESCE(TO_CHAR(expires_on,'YYYY-MM-DD'),''),
	COALESCE(TO_CHAR(renewal_applied_on,'YYYY-MM-DD'),''), COALESCE(renewal_application_ref,''), COALESCE(status_reason,''),
	COALESCE(TO_CHAR(status_changed_on,'YYYY-MM-DD'),''), COALESCE(status_changed_by,''),
	COALESCE(TO_CHAR(submitted_on,'YYYY-MM-DD'),''), COALESCE(submission_ref,''), created_by, created_at, updated_at, jurisdiction_check, row_version,
	conflict_status, issued_precision, valid_from_precision, expiry_precision`

func scanPermit(r pgx.Row, today string) (*domain.Permit, error) {
	var p domain.Permit
	var typ, st string
	if err := r.Scan(&p.PermitID, &p.TenantID, &p.LegalEntityID, &typ, &p.Title, &p.Authority, &p.JurisdictionID, &p.Scope, &st,
		&p.PermitNo, &p.AppliedOn, &p.IssuedOn, &p.ValidFrom, &p.ExpiresOn, &p.RenewalAppliedOn, &p.RenewalApplicationRef,
		&p.StatusReason, &p.StatusChangedOn, &p.StatusChangedBy, &p.SubmittedOn, &p.SubmissionRef, &p.CreatedBy, &p.CreatedAt, &p.UpdatedAt, &p.JurisdictionCheck, &p.RowVersion,
		&p.ConflictStatus, &p.IssuedPrecision, &p.ValidFromPrecision, &p.ExpiryPrecision); err != nil {
		return nil, err
	}
	p.PermitType, p.Status = domain.PermitType(typ), domain.PermitStatus(st)
	p.Derive(today)
	return &p, nil
}

func todayUTC() string { return time.Now().UTC().Format("2006-01-02") }

func (s *PgStore) beginTenant(ctx context.Context) (pgx.Tx, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	if err := s.setRLS(ctx, tx); err != nil {
		_ = tx.Rollback(ctx)
		return nil, err
	}
	return tx, nil
}

func lockPermit(ctx context.Context, tx pgx.Tx, id, today string) (*domain.Permit, error) {
	p, err := scanPermit(tx.QueryRow(ctx, `SELECT `+permitColumns+` FROM permits WHERE permit_id = $1 AND tenant_id = $2 FOR UPDATE`,
		id, middleware.GetTenantID(ctx)), today)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, domain.ErrPermitNotFound
	}
	return p, err
}

func reloadPermit(ctx context.Context, tx pgx.Tx, p *domain.Permit, today string) (*domain.Permit, error) {
	return scanPermit(tx.QueryRow(ctx, `SELECT `+permitColumns+` FROM permits WHERE permit_id = $1 AND tenant_id = $2`, p.PermitID, p.TenantID), today)
}

// permitEmit writes the permit's history row and its outbox event in the transaction of the change itself.
func permitEmit(ctx context.Context, tx pgx.Tx, p *domain.Permit, eventType string, meta EventMeta, detail map[string]interface{}) error {
	if meta.ActorID == "" {
		return domain.ErrActorRequired
	}
	if detail == nil {
		detail = map[string]interface{}{}
	}
	body, err := json.Marshal(detail)
	if err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `INSERT INTO permit_events (event_id, tenant_id, permit_id, event_type, actor_id, detail) VALUES ($1,$2,$3,$4,$5,$6)`,
		"pev-"+uuid.NewString(), p.TenantID, p.PermitID, eventType, meta.ActorID, body); err != nil {
		return err
	}
	id := uuid.NewString()
	// A10: the version is read back inside the transaction, after the write, so it is the one this event describes.
	var rv *int64
	var v int64
	if err := tx.QueryRow(ctx, `SELECT row_version FROM permits WHERE permit_id = $1 AND tenant_id = $2`, p.PermitID, p.TenantID).Scan(&v); err == nil {
		rv = &v
	}
	evidence, _ := detail["evidence_ref"].(string)
	if err := outbox.Insert(ctx, tx, outbox.Event{
		OutboxEventID: id, AggregateType: "permit", AggregateID: p.PermitID, EventType: eventType,
		TenantID: p.TenantID, LegalEntityID: p.LegalEntityID, ActorID: meta.ActorID, CorrelationID: meta.CorrelationID,
		Payload: events.Canonical(events.NewPermitEvent(id, eventType, p.PermitID, p.TenantID, p.LegalEntityID, p.JurisdictionID, meta.ActorID, meta.CorrelationID,
			map[string]interface{}{"permit": p, "detail": detail}).WithLegal(events.NewLegalFacts(rv, evidence))),
	}); err != nil {
		return fmt.Errorf("emit %s: %w", eventType, err)
	}
	return nil
}

func (s *PgStore) CreatePermit(ctx context.Context, p *domain.Permit, meta EventMeta) error {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	p.PermitID, p.TenantID = "prm-"+uuid.NewString(), middleware.GetTenantID(ctx)
	if _, err := tx.Exec(ctx, `INSERT INTO permits (permit_id, tenant_id, legal_entity_id, permit_type, title, authority, jurisdiction_id, scope,
		applied_on, created_by, jurisdiction_check) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,NULLIF($9,'')::date,$10,$11)`,
		p.PermitID, p.TenantID, p.LegalEntityID, string(p.PermitType), p.Title, p.Authority, p.JurisdictionID, p.Scope, p.AppliedOn, meta.ActorID, leadCheckOrDefault(p.JurisdictionCheck)); err != nil {
		return fmt.Errorf("insert permit: %w", err)
	}
	got, err := reloadPermit(ctx, tx, p, todayUTC())
	if err != nil {
		return err
	}
	if err := permitEmit(ctx, tx, got, "permit.applied", meta, map[string]interface{}{"permit_type": got.PermitType, "authority": got.Authority}); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return err
	}
	*p = *got
	return nil
}

func (s *PgStore) GetPermit(ctx context.Context, id, today string) (*domain.Permit, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	p, err := scanPermit(tx.QueryRow(ctx, `SELECT `+permitColumns+` FROM permits WHERE permit_id = $1 AND tenant_id = $2`, id, middleware.GetTenantID(ctx)), today)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, domain.ErrPermitNotFound
	}
	return p, err
}

func (s *PgStore) GetPermitDetail(ctx context.Context, id, today string) (*domain.PermitDetail, error) {
	p, err := s.GetPermit(ctx, id, today)
	if err != nil {
		return nil, err
	}
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	d := &domain.PermitDetail{Permit: *p}
	err = tx.QueryRow(ctx, `SELECT
		(SELECT count(*) FROM permit_conditions WHERE permit_id = $1 AND tenant_id = $2 AND status = 'OPEN'),
		(SELECT count(*) FROM permit_conditions WHERE permit_id = $1 AND tenant_id = $2 AND status = 'OPEN' AND due_date < $3::date),
		(SELECT count(*) FROM permit_evidence WHERE permit_id = $1 AND tenant_id = $2)`, id, middleware.GetTenantID(ctx), today).
		Scan(&d.OpenConditions, &d.OverdueConditions, &d.EvidenceLinks)
	if err != nil {
		return nil, err
	}
	a, err := loadAssurance(ctx, tx, &d.Permit, today)
	if err != nil {
		return nil, err
	}
	d.Assurance = a
	return d, nil
}

func (s *PgStore) ListPermits(ctx context.Context, f PermitFilter) ([]domain.Permit, error) {
	if f.Limit <= 0 || f.Limit > 200 {
		f.Limit = 50
	}
	if f.Offset < 0 {
		f.Offset = 0
	}
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	// Derived statuses are filtered here with the same rule as Permit.Derive.
	rows, err := tx.Query(ctx, `SELECT `+permitColumns+` FROM permits
		WHERE tenant_id = $1 AND legal_entity_id = $2 AND ($3 = '' OR permit_type = $3) AND ($4 = '' OR jurisdiction_id = $4)
		  AND ($5 = '' OR CASE $5
		        WHEN 'EXPIRED' THEN status = 'EXPIRED' OR (status = 'ACTIVE' AND expires_on < $6::date)
		        WHEN 'RENEWAL_PENDING' THEN status = 'ACTIVE' AND renewal_applied_on IS NOT NULL AND (expires_on IS NULL OR expires_on >= $6::date)
		        WHEN 'ACTIVE' THEN status = 'ACTIVE' AND renewal_applied_on IS NULL AND (expires_on IS NULL OR expires_on >= $6::date)
		        ELSE status = $5 END)
		  AND ($7 = 0 OR (status = 'ACTIVE' AND expires_on BETWEEN $6::date AND $6::date + $7))
		ORDER BY expires_on NULLS LAST, created_at DESC, permit_id LIMIT $8 OFFSET $9`,
		middleware.GetTenantID(ctx), f.LegalEntityID, f.PermitType, f.JurisdictionID, f.Status, f.Today, f.ExpiringWithinDays, f.Limit, f.Offset)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []domain.Permit{}
	for rows.Next() {
		p, err := scanPermit(rows, f.Today)
		if err != nil {
			return nil, err
		}
		out = append(out, *p)
	}
	return out, rows.Err()
}

func (s *PgStore) PermitSummary(ctx context.Context, legalEntityID, today string) (*domain.PermitSummary, error) {
	list, err := s.ListPermits(ctx, PermitFilter{LegalEntityID: legalEntityID, Today: today, Limit: 200})
	if err != nil {
		return nil, err
	}
	sum := &domain.PermitSummary{ByStatus: map[string]int{}}
	for _, p := range list {
		sum.ByStatus[p.EffectiveStatus]++
		if p.Status == domain.PermitActive && p.DaysToExpiry != nil && *p.DaysToExpiry >= 0 && *p.DaysToExpiry <= 90 {
			sum.ExpiringWithin90++
		}
	}
	conds, err := s.ListRegisterConditions(ctx, legalEntityID, today, 0)
	if err != nil {
		return nil, err
	}
	for _, c := range conds {
		if c.EffectiveStatus == "OVERDUE" {
			sum.OverdueConditions++
		}
	}
	return sum, nil
}

// change runs one permit command: lock the permit, apply fn (which validates the step and returns the event),
// reload and emit, all in one transaction.
func (s *PgStore) change(ctx context.Context, id, today string, meta EventMeta,
	fn func(ctx context.Context, tx pgx.Tx, p *domain.Permit) (event string, detail map[string]interface{}, err error)) (*domain.Permit, error) {
	if meta.ActorID == "" {
		return nil, domain.ErrActorRequired
	}
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	p, err := lockPermit(ctx, tx, id, today)
	if err != nil {
		return nil, err
	}
	if err := checkExpectedVersion(ctx, p.RowVersion); err != nil {
		return nil, err
	}
	event, detail, err := fn(ctx, tx, p)
	if err != nil {
		return nil, err
	}
	got, err := reloadPermit(ctx, tx, p, today)
	if err != nil {
		return nil, err
	}
	detail["from"] = p.Status
	if err := permitEmit(ctx, tx, got, event, meta, detail); err != nil {
		return nil, err
	}
	return got, tx.Commit(ctx)
}

func (s *PgStore) RecordPermitIssue(ctx context.Context, id string, r domain.RecordIssueRequest, today string, meta EventMeta) (*domain.Permit, error) {
	return s.change(ctx, id, today, meta, func(ctx context.Context, tx pgx.Tx, p *domain.Permit) (string, map[string]interface{}, error) {
		if p.Status != domain.PermitApplied && p.Status != domain.PermitPending {
			return "", nil, domain.ErrPermitWrongStatus
		}
		if p.ConflictStatus == domain.ConflictAuthority {
			return "", nil, domain.ErrPermitAuthorityConflict
		}
		// A submission reference is the authority acknowledging receipt, never the grant (ZS-LEG-DEC-055 L14).
		if p.SubmissionRef != "" && strings.EqualFold(strings.TrimSpace(r.PermitNo), p.SubmissionRef) {
			return "", nil, domain.ErrPermitSubmissionRefNotGrant
		}
		if _, err := tx.Exec(ctx, `UPDATE permits SET status = 'ACTIVE', permit_no = $3, issued_on = $4::date, valid_from = $5::date,
			expires_on = NULLIF($6,'')::date, issued_precision = $7, valid_from_precision = $8, expiry_precision = $9, updated_at = now()
			WHERE permit_id = $1 AND tenant_id = $2`,
			p.PermitID, p.TenantID, r.PermitNo, r.IssuedOn, r.ValidFrom, r.ExpiresOn,
			domain.PrecisionOrUnstated(r.IssuedPrecision), domain.PrecisionOrUnstated(r.ValidFromPrecision), domain.PrecisionOrUnstated(r.ExpiryPrecision)); err != nil {
			return "", nil, err
		}
		if err := insertEvidence(ctx, tx, p, r.EvidenceRef, r.EvidenceDigest, "GRANT", "Permit document recorded with the grant", meta.ActorID); err != nil {
			return "", nil, err
		}
		return "permit.issued", map[string]interface{}{"permit_no": r.PermitNo, "issued_on": r.IssuedOn, "valid_from": r.ValidFrom,
			"expires_on": r.ExpiresOn, "evidence_ref": r.EvidenceRef, "evidence_digest": r.EvidenceDigest,
			"evidence_verification": "NOT_CHECKED"}, nil
	})
}

func (s *PgStore) RecordRenewalApplication(ctx context.Context, id string, r domain.RenewalApplicationRequest, today string, meta EventMeta) (*domain.Permit, error) {
	return s.change(ctx, id, today, meta, func(ctx context.Context, tx pgx.Tx, p *domain.Permit) (string, map[string]interface{}, error) {
		if p.Status != domain.PermitActive {
			return "", nil, domain.ErrPermitWrongStatus
		}
		// A renewal request never extends the expiry and is never lodged twice: one application is open at a time and an
		// application reference is used once.
		if p.RenewalAppliedOn != "" {
			return "", nil, domain.ErrPermitRenewalPending
		}
		var used bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM permit_renewals WHERE tenant_id = $1 AND permit_id = $2 AND event = 'APPLIED' AND application_ref = $3)`,
			p.TenantID, p.PermitID, r.ApplicationRef).Scan(&used); err != nil {
			return "", nil, err
		}
		if used {
			return "", nil, domain.ErrPermitRenewalPending
		}
		if _, err := tx.Exec(ctx, `UPDATE permits SET renewal_applied_on = $3::date, renewal_application_ref = $4, updated_at = now()
			WHERE permit_id = $1 AND tenant_id = $2`, p.PermitID, p.TenantID, r.AppliedOn, r.ApplicationRef); err != nil {
			return "", nil, err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO permit_renewals (renewal_id, tenant_id, permit_id, event, application_ref, occurred_on, previous_expires_on, recorded_by)
			VALUES ($1,$2,$3,'APPLIED',$4,$5::date,NULLIF($6,'')::date,$7)`, "prn-"+uuid.NewString(), p.TenantID, p.PermitID, r.ApplicationRef, r.AppliedOn, p.ExpiresOn, meta.ActorID); err != nil {
			return "", nil, err
		}
		return "permit.renewal_applied", map[string]interface{}{"application_ref": r.ApplicationRef, "applied_on": r.AppliedOn,
			"expires_on_unchanged": p.ExpiresOn}, nil
	})
}

// RenewPermit records that the authority renewed the permit: the expiry moves later and the open renewal
// application is closed. The date it replaced is kept in the history.
func (s *PgStore) RenewPermit(ctx context.Context, id string, r domain.RenewRequest, today string, meta EventMeta) (*domain.Permit, error) {
	return s.change(ctx, id, today, meta, func(ctx context.Context, tx pgx.Tx, p *domain.Permit) (string, map[string]interface{}, error) {
		if p.Status != domain.PermitActive || p.ExpiresOn == "" {
			return "", nil, domain.ErrPermitNotRenewable
		}
		if r.NewExpiresOn <= p.ExpiresOn {
			return "", nil, domain.ErrPermitRenewalNotExtend
		}
		if p.ConflictStatus == domain.ConflictAuthority {
			return "", nil, domain.ErrPermitAuthorityConflict
		}
		if _, err := tx.Exec(ctx, `UPDATE permits SET expires_on = $3::date, renewal_applied_on = NULL, renewal_application_ref = NULL, updated_at = now()
			WHERE permit_id = $1 AND tenant_id = $2`, p.PermitID, p.TenantID, r.NewExpiresOn); err != nil {
			return "", nil, err
		}
		ref := p.RenewalApplicationRef
		if ref == "" {
			ref = "(none recorded)"
		}
		if _, err := tx.Exec(ctx, `INSERT INTO permit_renewals (renewal_id, tenant_id, permit_id, event, application_ref, occurred_on, previous_expires_on, new_expires_on, evidence_ref, recorded_by)
			VALUES ($1,$2,$3,'GRANTED',$4,$5::date,$6::date,$7::date,$8,$9)`, "prn-"+uuid.NewString(), p.TenantID, p.PermitID, ref, r.RenewedOn, p.ExpiresOn, r.NewExpiresOn, r.EvidenceRef, meta.ActorID); err != nil {
			return "", nil, err
		}
		if err := insertEvidence(ctx, tx, p, r.EvidenceRef, "", "AUTHORITY_ACTION", "Authority evidence recorded with the renewal", meta.ActorID); err != nil {
			return "", nil, err
		}
		return "permit.renewed", map[string]interface{}{"previous_expires_on": p.ExpiresOn, "new_expires_on": r.NewExpiresOn,
			"renewed_on": r.RenewedOn, "evidence_ref": r.EvidenceRef, "closed_application_ref": p.RenewalApplicationRef}, nil
	})
}

func (s *PgStore) statusChange(ctx context.Context, id string, r domain.StatusChangeRequest, today string, meta EventMeta,
	to domain.PermitStatus, allowedFrom []domain.PermitStatus, event string) (*domain.Permit, error) {
	return s.change(ctx, id, today, meta, func(ctx context.Context, tx pgx.Tx, p *domain.Permit) (string, map[string]interface{}, error) {
		return applyStatusChange(ctx, tx, p, r, to, allowedFrom, event, meta)
	})
}

// applyStatusChange is the transition itself, shared by the direct commands (surrender, withdraw, reject) and by the
// approval of a maker-checker change request (suspend, revoke, reinstate).
func applyStatusChange(ctx context.Context, tx pgx.Tx, p *domain.Permit, r domain.StatusChangeRequest, to domain.PermitStatus,
	allowedFrom []domain.PermitStatus, event string, meta EventMeta) (string, map[string]interface{}, error) {
	ok := false
	for _, f := range allowedFrom {
		ok = ok || p.Status == f
	}
	if !ok {
		return "", nil, domain.ErrPermitWrongStatus
	}
	if _, err := tx.Exec(ctx, `UPDATE permits SET status = $3, status_reason = $4, status_changed_on = $5::date, status_changed_by = $6, updated_at = now()
		WHERE permit_id = $1 AND tenant_id = $2`, p.PermitID, p.TenantID, string(to), r.Reason, r.EffectiveOn, meta.ActorID); err != nil {
		return "", nil, err
	}
	// Evidence given with a status change is linked to the permit, so it reads back as authority evidence.
	if r.EvidenceRef != "" {
		if err := insertEvidence(ctx, tx, p, r.EvidenceRef, r.EvidenceDigest, "AUTHORITY_ACTION", "Evidence recorded with "+event, meta.ActorID); err != nil {
			return "", nil, err
		}
	}
	return event, map[string]interface{}{"reason": r.Reason, "effective_on": r.EffectiveOn, "evidence_ref": r.EvidenceRef, "evidence_digest": r.EvidenceDigest}, nil
}

// insertEvidence links an evidence reference to the permit. The digest is optional; verification starts NOT_CHECKED.
func insertEvidence(ctx context.Context, tx pgx.Tx, p *domain.Permit, ref, digest, role, description, actor string) error {
	_, err := tx.Exec(ctx, `INSERT INTO permit_evidence (evidence_id, tenant_id, permit_id, document_ref, description, added_by, evidence_digest, evidence_role)
		VALUES ($1,$2,$3,$4,$5,$6,NULLIF($7,''),$8)`, "pre-"+uuid.NewString(), p.TenantID, p.PermitID, ref, description, actor, digest, role)
	return err
}

func (s *PgStore) SuspendPermit(ctx context.Context, id string, r domain.StatusChangeRequest, today string, meta EventMeta) (*domain.Permit, error) {
	return s.statusChange(ctx, id, r, today, meta, domain.PermitSuspended, []domain.PermitStatus{domain.PermitActive}, "permit.suspended")
}
func (s *PgStore) ReinstatePermit(ctx context.Context, id string, r domain.StatusChangeRequest, today string, meta EventMeta) (*domain.Permit, error) {
	return s.statusChange(ctx, id, r, today, meta, domain.PermitActive, []domain.PermitStatus{domain.PermitSuspended}, "permit.reinstated")
}
func (s *PgStore) RevokePermit(ctx context.Context, id string, r domain.StatusChangeRequest, today string, meta EventMeta) (*domain.Permit, error) {
	return s.statusChange(ctx, id, r, today, meta, domain.PermitRevoked, []domain.PermitStatus{domain.PermitActive, domain.PermitSuspended}, "permit.revoked")
}
func (s *PgStore) SurrenderPermit(ctx context.Context, id string, r domain.StatusChangeRequest, today string, meta EventMeta) (*domain.Permit, error) {
	return s.statusChange(ctx, id, r, today, meta, domain.PermitSurrendered, []domain.PermitStatus{domain.PermitActive, domain.PermitSuspended}, "permit.surrendered")
}

func (s *PgStore) SubmitPermitApplication(ctx context.Context, id string, r domain.SubmitApplicationRequest, today string, meta EventMeta) (*domain.Permit, error) {
	return s.change(ctx, id, today, meta, func(ctx context.Context, tx pgx.Tx, p *domain.Permit) (string, map[string]interface{}, error) {
		if p.Status != domain.PermitApplied {
			return "", nil, domain.ErrPermitWrongStatus
		}
		if _, err := tx.Exec(ctx, `UPDATE permits SET status = 'PENDING', submitted_on = $3::date, submission_ref = $4, updated_at = now()
			WHERE permit_id = $1 AND tenant_id = $2`, p.PermitID, p.TenantID, r.SubmittedOn, r.SubmissionRef); err != nil {
			return "", nil, err
		}
		return "permit.submitted", map[string]interface{}{"submission_ref": r.SubmissionRef, "submitted_on": r.SubmittedOn}, nil
	})
}

// RecordPermitExpiry records that the authority treats a granted permit as expired. Only a granted permit can expire,
// and the record needs the authority's evidence: a date passing is reported, but is not the authority's decision.
func (s *PgStore) RecordPermitExpiry(ctx context.Context, id string, r domain.RecordExpiryRequest, today string, meta EventMeta) (*domain.Permit, error) {
	return s.change(ctx, id, today, meta, func(ctx context.Context, tx pgx.Tx, p *domain.Permit) (string, map[string]interface{}, error) {
		if p.Status != domain.PermitActive && p.Status != domain.PermitSuspended {
			return "", nil, domain.ErrPermitWrongStatus
		}
		if _, err := tx.Exec(ctx, `UPDATE permits SET status = 'EXPIRED', status_reason = $3, status_changed_on = $4::date, status_changed_by = $5, updated_at = now()
			WHERE permit_id = $1 AND tenant_id = $2`, p.PermitID, p.TenantID, r.Reason, r.ExpiredOn, meta.ActorID); err != nil {
			return "", nil, err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO permit_evidence (evidence_id, tenant_id, permit_id, document_ref, description, added_by)
			VALUES ($1,$2,$3,$4,'Authority evidence recorded with the expiry',$5)`, "pre-"+uuid.NewString(), p.TenantID, p.PermitID, r.EvidenceRef, meta.ActorID); err != nil {
			return "", nil, err
		}
		return "permit.expired", map[string]interface{}{"expired_on": r.ExpiredOn, "reason": r.Reason, "evidence_ref": r.EvidenceRef,
			"stored_expires_on": p.ExpiresOn}, nil
	})
}

// RejectPermitApplication records that the authority refused an application. The authority's decision is the evidence;
// nothing here performs or simulates that decision. Final.
func (s *PgStore) RejectPermitApplication(ctx context.Context, id string, r domain.RejectApplicationRequest, today string, meta EventMeta) (*domain.Permit, error) {
	sc := domain.StatusChangeRequest{Reason: r.Reason, EffectiveOn: r.DecidedOn, EvidenceRef: r.EvidenceRef, EvidenceDigest: r.EvidenceDigest}
	return s.statusChange(ctx, id, sc, today, meta, domain.PermitRejected, []domain.PermitStatus{domain.PermitApplied, domain.PermitPending}, "permit.rejected")
}

func (s *PgStore) WithdrawPermit(ctx context.Context, id string, r domain.StatusChangeRequest, today string, meta EventMeta) (*domain.Permit, error) {
	return s.statusChange(ctx, id, r, today, meta, domain.PermitWithdrawn, []domain.PermitStatus{domain.PermitApplied, domain.PermitPending}, "permit.withdrawn")
}

const scopeColumns = `scope_id, permit_id, kind, value, detail, added_by, added_at, COALESCE(TO_CHAR(ended_on,'YYYY-MM-DD'),''), COALESCE(ended_by,''), COALESCE(end_reason,'')`

func scanScope(r pgx.Row) (*domain.PermitScopeItem, error) {
	var i domain.PermitScopeItem
	if err := r.Scan(&i.ScopeID, &i.PermitID, &i.Kind, &i.Value, &i.Detail, &i.AddedBy, &i.AddedAt, &i.EndedOn, &i.EndedBy, &i.EndReason); err != nil {
		return nil, err
	}
	i.Derive()
	return &i, nil
}

func (s *PgStore) AddPermitScopeItem(ctx context.Context, id string, r domain.AddScopeItemRequest, today string, meta EventMeta) (*domain.PermitScopeItem, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	p, err := lockPermit(ctx, tx, id, today)
	if err != nil {
		return nil, err
	}
	if p.Status.Final() {
		return nil, domain.ErrPermitWrongStatus
	}
	sid := "psc-" + uuid.NewString()
	if _, err := tx.Exec(ctx, `INSERT INTO permit_scope_items (scope_id, tenant_id, permit_id, kind, value, detail, added_by) VALUES ($1,$2,$3,$4,$5,$6,$7)`,
		sid, p.TenantID, id, r.Kind, r.Value, r.Detail, meta.ActorID); err != nil {
		return nil, err
	}
	item, err := scanScope(tx.QueryRow(ctx, `SELECT `+scopeColumns+` FROM permit_scope_items WHERE scope_id = $1 AND tenant_id = $2`, sid, p.TenantID))
	if err != nil {
		return nil, err
	}
	if err := permitEmit(ctx, tx, p, "permit.scope_added", meta, map[string]interface{}{"scope_id": sid, "kind": r.Kind, "value": r.Value}); err != nil {
		return nil, err
	}
	return item, tx.Commit(ctx)
}

func (s *PgStore) EndPermitScopeItem(ctx context.Context, id, scopeID string, r domain.EndScopeItemRequest, today string, meta EventMeta) (*domain.PermitScopeItem, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	p, err := lockPermit(ctx, tx, id, today)
	if err != nil {
		return nil, err
	}
	cur, err := scanScope(tx.QueryRow(ctx, `SELECT `+scopeColumns+` FROM permit_scope_items WHERE scope_id = $1 AND permit_id = $2 AND tenant_id = $3 FOR UPDATE`, scopeID, id, p.TenantID))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, domain.ErrPermitScopeNotFound
	}
	if err != nil {
		return nil, err
	}
	if cur.EndedOn != "" {
		return nil, domain.ErrPermitScopeEnded
	}
	if p.Status.Final() {
		return nil, domain.ErrPermitWrongStatus
	}
	if _, err := tx.Exec(ctx, `UPDATE permit_scope_items SET ended_on = $4::date, ended_by = $5, end_reason = $6 WHERE scope_id = $1 AND permit_id = $2 AND tenant_id = $3`,
		scopeID, id, p.TenantID, r.EndedOn, meta.ActorID, r.Reason); err != nil {
		return nil, err
	}
	out, err := scanScope(tx.QueryRow(ctx, `SELECT `+scopeColumns+` FROM permit_scope_items WHERE scope_id = $1 AND tenant_id = $2`, scopeID, p.TenantID))
	if err != nil {
		return nil, err
	}
	if err := permitEmit(ctx, tx, p, "permit.scope_ended", meta, map[string]interface{}{"scope_id": scopeID, "kind": cur.Kind, "value": cur.Value, "ended_on": r.EndedOn, "reason": r.Reason}); err != nil {
		return nil, err
	}
	return out, tx.Commit(ctx)
}

func (s *PgStore) ListPermitScope(ctx context.Context, id string) ([]domain.PermitScopeItem, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	rows, err := tx.Query(ctx, `SELECT `+scopeColumns+` FROM permit_scope_items WHERE permit_id = $1 AND tenant_id = $2 ORDER BY added_at, scope_id`, id, middleware.GetTenantID(ctx))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []domain.PermitScopeItem{}
	for rows.Next() {
		i, err := scanScope(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *i)
	}
	return out, rows.Err()
}

const conditionColumns = `condition_id, permit_id, description, COALESCE(TO_CHAR(due_date,'YYYY-MM-DD'),''), status,
	COALESCE(TO_CHAR(met_on,'YYYY-MM-DD'),''), COALESCE(met_by,''), COALESCE(evidence_ref,''), created_by, created_at,
	COALESCE(TO_CHAR(waived_on,'YYYY-MM-DD'),''), COALESCE(waived_by,''), COALESCE(waive_reason,''), COALESCE(waive_evidence_ref,'')`

func scanCondition(r pgx.Row, today string) (*domain.PermitCondition, error) {
	var c domain.PermitCondition
	if err := r.Scan(&c.ConditionID, &c.PermitID, &c.Description, &c.DueDate, &c.Status, &c.MetOn, &c.MetBy, &c.EvidenceRef, &c.CreatedBy, &c.CreatedAt,
		&c.WaivedOn, &c.WaivedBy, &c.WaiveReason, &c.WaiveEvidenceRef); err != nil {
		return nil, err
	}
	c.Derive(today)
	return &c, nil
}

func (s *PgStore) AddPermitCondition(ctx context.Context, id string, r domain.AddConditionRequest, today string, meta EventMeta) (*domain.PermitCondition, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	p, err := lockPermit(ctx, tx, id, today)
	if err != nil {
		return nil, err
	}
	if p.Status.Final() {
		return nil, domain.ErrPermitWrongStatus
	}
	cid := "pcn-" + uuid.NewString()
	if _, err := tx.Exec(ctx, `INSERT INTO permit_conditions (condition_id, tenant_id, permit_id, description, due_date, created_by)
		VALUES ($1,$2,$3,$4,NULLIF($5,'')::date,$6)`, cid, p.TenantID, id, r.Description, r.DueDate, meta.ActorID); err != nil {
		return nil, err
	}
	c, err := scanCondition(tx.QueryRow(ctx, `SELECT `+conditionColumns+` FROM permit_conditions WHERE condition_id = $1 AND tenant_id = $2`, cid, p.TenantID), today)
	if err != nil {
		return nil, err
	}
	if err := permitEmit(ctx, tx, p, "permit.condition_added", meta, map[string]interface{}{"condition_id": cid, "description": r.Description, "due_date": r.DueDate}); err != nil {
		return nil, err
	}
	return c, tx.Commit(ctx)
}

func (s *PgStore) MeetPermitCondition(ctx context.Context, id, conditionID string, r domain.MeetConditionRequest, today string, meta EventMeta) (*domain.PermitCondition, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	p, err := lockPermit(ctx, tx, id, today)
	if err != nil {
		return nil, err
	}
	c, err := scanCondition(tx.QueryRow(ctx, `SELECT `+conditionColumns+` FROM permit_conditions WHERE condition_id = $1 AND permit_id = $2 AND tenant_id = $3 FOR UPDATE`,
		conditionID, id, p.TenantID), today)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, domain.ErrPermitConditionNotFound
	}
	if err != nil {
		return nil, err
	}
	if c.Status == "MET" {
		return nil, domain.ErrPermitConditionMet
	}
	if c.Status == "WAIVED" {
		return nil, domain.ErrPermitConditionWaived
	}
	if p.Status.Final() {
		return nil, domain.ErrPermitWrongStatus
	}
	if _, err := tx.Exec(ctx, `UPDATE permit_conditions SET status = 'MET', met_on = $4::date, met_by = $5, evidence_ref = $6
		WHERE condition_id = $1 AND permit_id = $2 AND tenant_id = $3`, conditionID, id, p.TenantID, r.MetOn, meta.ActorID, r.EvidenceRef); err != nil {
		return nil, err
	}
	done, err := scanCondition(tx.QueryRow(ctx, `SELECT `+conditionColumns+` FROM permit_conditions WHERE condition_id = $1 AND tenant_id = $2`, conditionID, p.TenantID), today)
	if err != nil {
		return nil, err
	}
	late := c.DueDate != "" && r.MetOn > c.DueDate
	if err := permitEmit(ctx, tx, p, "permit.condition_met", meta, map[string]interface{}{"condition_id": conditionID, "met_on": r.MetOn,
		"evidence_ref": r.EvidenceRef, "met_late": late}); err != nil {
		return nil, err
	}
	return done, tx.Commit(ctx)
}

func (s *PgStore) ListPermitConditions(ctx context.Context, id, today string) ([]domain.PermitCondition, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	rows, err := tx.Query(ctx, `SELECT `+conditionColumns+` FROM permit_conditions WHERE permit_id = $1 AND tenant_id = $2
		ORDER BY due_date NULLS LAST, created_at, condition_id`, id, middleware.GetTenantID(ctx))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []domain.PermitCondition{}
	for rows.Next() {
		c, err := scanCondition(rows, today)
		if err != nil {
			return nil, err
		}
		out = append(out, *c)
	}
	return out, rows.Err()
}

func (s *PgStore) ListRegisterConditions(ctx context.Context, legalEntityID, today string, withinDays int) ([]domain.PermitCondition, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	rows, err := tx.Query(ctx, `SELECT c.condition_id, c.permit_id, c.description, COALESCE(TO_CHAR(c.due_date,'YYYY-MM-DD'),''), c.status,
		COALESCE(TO_CHAR(c.met_on,'YYYY-MM-DD'),''), COALESCE(c.met_by,''), COALESCE(c.evidence_ref,''), c.created_by, c.created_at, p.title
		FROM permit_conditions c JOIN permits p ON p.permit_id = c.permit_id AND p.tenant_id = c.tenant_id
		WHERE c.tenant_id = $1 AND p.legal_entity_id = $2 AND c.status = 'OPEN' AND p.status NOT IN ('REVOKED','SURRENDERED')
		  AND ($4 = 0 OR (c.due_date IS NOT NULL AND c.due_date <= $3::date + $4))
		ORDER BY c.due_date NULLS LAST, c.condition_id`, middleware.GetTenantID(ctx), legalEntityID, today, withinDays)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []domain.PermitCondition{}
	for rows.Next() {
		var c domain.PermitCondition
		if err := rows.Scan(&c.ConditionID, &c.PermitID, &c.Description, &c.DueDate, &c.Status, &c.MetOn, &c.MetBy, &c.EvidenceRef,
			&c.CreatedBy, &c.CreatedAt, &c.PermitTitle); err != nil {
			return nil, err
		}
		c.Derive(today)
		out = append(out, c)
	}
	return out, rows.Err()
}

func (s *PgStore) AddPermitEvidence(ctx context.Context, id string, r domain.AddPermitEvidenceRequest, meta EventMeta) (*domain.PermitEvidence, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	p, err := lockPermit(ctx, tx, id, todayUTC())
	if err != nil {
		return nil, err
	}
	e := &domain.PermitEvidence{EvidenceID: "pre-" + uuid.NewString(), PermitID: id, DocumentRef: r.DocumentRef, Description: r.Description, AddedBy: meta.ActorID,
		EvidenceDigest: r.EvidenceDigest, EvidenceRole: "SUPPORTING", VerificationStatus: "NOT_CHECKED"}
	if err := tx.QueryRow(ctx, `INSERT INTO permit_evidence (evidence_id, tenant_id, permit_id, document_ref, description, added_by, evidence_digest)
		VALUES ($1,$2,$3,$4,$5,$6,NULLIF($7,'')) RETURNING added_at`, e.EvidenceID, p.TenantID, id, e.DocumentRef, e.Description, meta.ActorID, e.EvidenceDigest).Scan(&e.AddedAt); err != nil {
		return nil, err
	}
	if err := permitEmit(ctx, tx, p, "permit.evidence_linked", meta, map[string]interface{}{"evidence_id": e.EvidenceID, "document_ref": e.DocumentRef,
		"evidence_digest": e.EvidenceDigest, "verification_status": "NOT_CHECKED"}); err != nil {
		return nil, err
	}
	return e, tx.Commit(ctx)
}

func (s *PgStore) ListPermitEvidence(ctx context.Context, id string) ([]domain.PermitEvidence, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	rows, err := tx.Query(ctx, `SELECT e.evidence_id, e.permit_id, e.document_ref, e.description, e.added_by, e.added_at,
		COALESCE(e.evidence_digest,''), e.evidence_role,
		COALESCE((SELECT v.status FROM permit_evidence_verifications v WHERE v.tenant_id = e.tenant_id AND v.evidence_id = e.evidence_id
		          ORDER BY v.verified_at DESC, v.verification_id DESC LIMIT 1), 'NOT_CHECKED')
		FROM permit_evidence e WHERE e.permit_id = $1 AND e.tenant_id = $2 ORDER BY e.added_at, e.evidence_id`, id, middleware.GetTenantID(ctx))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []domain.PermitEvidence{}
	for rows.Next() {
		var e domain.PermitEvidence
		if err := rows.Scan(&e.EvidenceID, &e.PermitID, &e.DocumentRef, &e.Description, &e.AddedBy, &e.AddedAt, &e.EvidenceDigest, &e.EvidenceRole, &e.VerificationStatus); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

func (s *PgStore) ListPermitEvents(ctx context.Context, id string) ([]domain.PermitEvent, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	rows, err := tx.Query(ctx, `SELECT event_id, permit_id, event_type, actor_id, detail, occurred_at FROM permit_events
		WHERE permit_id = $1 AND tenant_id = $2 ORDER BY occurred_at, event_id`, id, middleware.GetTenantID(ctx))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []domain.PermitEvent{}
	for rows.Next() {
		var e domain.PermitEvent
		var detail []byte
		if err := rows.Scan(&e.EventID, &e.PermitID, &e.EventType, &e.ActorID, &detail, &e.OccurredAt); err != nil {
			return nil, err
		}
		_ = json.Unmarshal(detail, &e.Detail)
		out = append(out, e)
	}
	return out, rows.Err()
}
