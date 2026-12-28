package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"zoiko.io/contract-lifecycle-svc/internal/domain"
	"zoiko.io/contract-lifecycle-svc/internal/events"
	"zoiko.io/contract-lifecycle-svc/internal/middleware"
	"zoiko.io/contract-lifecycle-svc/internal/outbox"
)

// MatterStore is the persistence for LEG-09. It is separate from Store so the contract handlers and their test
// doubles are unaffected.
type MatterStore interface {
	OpenMatter(ctx context.Context, m *domain.Matter, a Audit) error
	GetMatter(ctx context.Context, id string) (*domain.Matter, error)
	GetMatterDetail(ctx context.Context, id, today string) (*domain.MatterDetail, error)
	// ListMatters returns the entity's matters. Restricted matters are returned only when principalID is on their
	// access list; the rest are left out, with no count of them.
	ListMatters(ctx context.Context, legalEntityID, status, principalID, today string, limit, offset int) ([]domain.Matter, error)
	// ListRegisterMatterDeadlines lists the entity's open deadlines on matters the principal may see, soonest first,
	// optionally only those due within withinDays. A restricted matter's deadlines are returned only to its access
	// list: to everyone else they are neither returned nor counted.
	ListRegisterMatterDeadlines(ctx context.Context, legalEntityID, principalID, today string, withinDays int) ([]domain.MatterDeadline, error)
	ListCounsel(ctx context.Context, matterID string) ([]domain.Counsel, error)
	// ListMatterAccess lists the explicit access grants on a matter, revoked ones included.
	ListMatterAccess(ctx context.Context, matterID, today string) ([]domain.AccessGrant, error)
	AssignCounsel(ctx context.Context, matterID string, req domain.AssignCounselRequest, a Audit) (*domain.Counsel, error)
	AddIssue(ctx context.Context, matterID string, req domain.AddIssueRequest, a Audit) (*domain.MatterIssue, error)
	ListIssues(ctx context.Context, matterID string) ([]domain.MatterIssue, error)
	AddDeadline(ctx context.Context, matterID string, req domain.AddDeadlineRequest, a Audit) (*domain.MatterDeadline, error)
	CompleteDeadline(ctx context.Context, matterID, deadlineID string, req domain.CompleteDeadlineRequest, a Audit) (*domain.MatterDeadline, error)
	ListDeadlines(ctx context.Context, matterID, today string) ([]domain.MatterDeadline, error)
	ClassifyPrivilege(ctx context.Context, matterID string, req domain.ClassifyPrivilegeRequest, a Audit) (*domain.Matter, error)
	AddEvidence(ctx context.Context, matterID string, req domain.AddEvidenceRequest, a Audit) (*domain.MatterEvidence, error)
	ListEvidence(ctx context.Context, matterID string) ([]domain.MatterEvidence, error)
	BeginHoldRequest(ctx context.Context, matterID string, req domain.RequestHoldRequest, a Audit) (*domain.HoldRequest, error)
	FinishHoldRequest(ctx context.Context, requestID, holdID, failure string, a Audit) (*domain.HoldRequest, error)
	ListHoldRequests(ctx context.Context, matterID string) ([]domain.HoldRequest, error)
	RecordSettlement(ctx context.Context, matterID string, req domain.RecordSettlementRequest, a Audit) (*domain.Matter, error)
	// CloseMatter closes the matter. expectedHoldRequests is the number of hold requests the caller checked: if
	// another has been added since, the close is refused so a hold cannot slip in unchecked.
	CloseMatter(ctx context.Context, matterID string, req domain.CloseMatterRequest, expectedHoldRequests int, a Audit) (*domain.Matter, error)
	ReopenMatter(ctx context.Context, matterID string, req domain.ReopenMatterRequest, a Audit) (*domain.Matter, error)
	ListMatterEvents(ctx context.Context, matterID string) ([]domain.MatterEvent, error)
}

var _ MatterStore = (*PgStore)(nil)

const matterColumns = `matter_id, tenant_id, legal_entity_id, matter_type, title, description, forum, jurisdiction, status,
	privilege_class, COALESCE(intake_ref,''), COALESCE(contract_id,''), opened_by, opened_at,
	COALESCE(settlement_ref,''), settlement_amount::float8, COALESCE(settlement_currency,''),
	COALESCE(TO_CHAR(settlement_date,'YYYY-MM-DD'),''), COALESCE(settlement_by,''),
	COALESCE(closed_by,''), closed_at, COALESCE(close_basis,''), reopen_count,
	COALESCE(hold_reason,''), COALESCE(held_by,''), held_at, COALESCE(resume_status,''),
	COALESCE(archived_by,''), archived_at, COALESCE(archive_reason,''), created_at, updated_at, row_version`

func scanMatter(r pgx.Row) (*domain.Matter, error) {
	var m domain.Matter
	var typ, status, priv, resume string
	if err := r.Scan(&m.MatterID, &m.TenantID, &m.LegalEntityID, &typ, &m.Title, &m.Description, &m.Forum, &m.Jurisdiction,
		&status, &priv, &m.IntakeRef, &m.ContractID, &m.OpenedBy, &m.OpenedAt, &m.SettlementRef, &m.SettlementAmount,
		&m.SettlementCurrency, &m.SettlementDate, &m.SettlementBy, &m.ClosedBy, &m.ClosedAt, &m.CloseBasis,
		&m.ReopenCount, &m.HoldReason, &m.HeldBy, &m.HeldAt, &resume, &m.ArchivedBy, &m.ArchivedAt, &m.ArchiveReason,
		&m.CreatedAt, &m.UpdatedAt, &m.RowVersion); err != nil {
		return nil, err
	}
	m.MatterType, m.Status, m.PrivilegeClass = domain.MatterType(typ), domain.MatterStatus(status), domain.PrivilegeClass(priv)
	m.ResumeStatus = domain.MatterStatus(resume)
	return &m, nil
}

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

// matterEmit writes the matter's history row and its outbox event in the transaction of the change itself.
func matterEmit(ctx context.Context, tx pgx.Tx, m *domain.Matter, eventType string, a Audit, detail map[string]interface{}) error {
	if a.ActorID == "" {
		return fmt.Errorf("emit %s: actor is required", eventType)
	}
	if detail == nil {
		detail = map[string]interface{}{}
	}
	body, err := json.Marshal(detail)
	if err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `INSERT INTO legal_matter_events (event_id, tenant_id, matter_id, event_type, actor_id, detail)
		VALUES ($1,$2,$3,$4,$5,$6)`, "mev-"+uuid.NewString(), m.TenantID, m.MatterID, eventType, a.ActorID, body); err != nil {
		return err
	}
	id := uuid.NewString()
	rv, rvErr := eventRowVersion(ctx, tx, "legal_matters", "matter_id", m.MatterID, m.TenantID)
	if rvErr != nil {
		return fmt.Errorf("emit event row version: %w", rvErr)
	}
	_, err = outbox.Insert(ctx, tx, outbox.Event{
		OutboxEventID: id, AggregateType: "matter", AggregateID: m.MatterID, EventType: eventType,
		TenantID: m.TenantID, LegalEntityID: m.LegalEntityID, ActorID: a.ActorID, CorrelationID: a.CorrelationID,
		Payload: events.Canonical(events.NewMatterEvent(id, eventType, m.MatterID, m.TenantID, m.LegalEntityID, a.ActorID, a.CorrelationID,
			map[string]interface{}{"matter": m, "detail": detail}).WithRowVersion(rv)),
	})
	if err != nil {
		return fmt.Errorf("emit %s: %w", eventType, err)
	}
	return nil
}

func lockMatter(ctx context.Context, tx pgx.Tx, id string) (*domain.Matter, error) {
	m, err := scanMatter(tx.QueryRow(ctx, `SELECT `+matterColumns+` FROM legal_matters
		WHERE matter_id = $1 AND tenant_id = $2 FOR UPDATE`, id, middleware.GetTenantID(ctx)))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, domain.ErrMatterNotFound
	}
	if err == nil {
		if verr := checkExpectedVersion(ctx, m.RowVersion); verr != nil {
			return nil, verr
		}
	}
	return m, err
}

func reloadMatter(ctx context.Context, tx pgx.Tx, m *domain.Matter) (*domain.Matter, error) {
	return scanMatter(tx.QueryRow(ctx, `SELECT `+matterColumns+` FROM legal_matters WHERE matter_id = $1 AND tenant_id = $2`,
		m.MatterID, m.TenantID))
}

func (s *PgStore) OpenMatter(ctx context.Context, m *domain.Matter, a Audit) error {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	m.MatterID = "mtr-" + uuid.NewString()
	m.TenantID = middleware.GetTenantID(ctx)
	if m.ContractID != "" {
		var n int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM contracts WHERE contract_id = $1 AND tenant_id = $2 AND legal_entity_id = $3`,
			m.ContractID, m.TenantID, m.LegalEntityID).Scan(&n); err != nil {
			return err
		}
		if n == 0 {
			return domain.ErrContractNotFound
		}
	}
	status := string(domain.MatterOpen)
	if m.Status == domain.MatterIntake {
		status = string(domain.MatterIntake)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO legal_matters (matter_id, tenant_id, legal_entity_id, matter_type, title, description,
		forum, jurisdiction, privilege_class, intake_ref, contract_id, opened_by, status)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,NULLIF($10,''),NULLIF($11,''),$12,$13)`,
		m.MatterID, m.TenantID, m.LegalEntityID, string(m.MatterType), m.Title, m.Description, m.Forum, m.Jurisdiction,
		string(m.PrivilegeClass), m.IntakeRef, m.ContractID, a.ActorID, status); err != nil {
		return fmt.Errorf("insert matter: %w", err)
	}
	got, err := reloadMatter(ctx, tx, m)
	if err != nil {
		return err
	}
	if err := matterEmit(ctx, tx, got, "matter.opened", a, map[string]interface{}{
		"matter_type": got.MatterType, "privilege_class": got.PrivilegeClass, "status": got.Status}); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return err
	}
	*m = *got
	return nil
}

func (s *PgStore) GetMatter(ctx context.Context, id string) (*domain.Matter, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	m, err := scanMatter(tx.QueryRow(ctx, `SELECT `+matterColumns+` FROM legal_matters WHERE matter_id = $1 AND tenant_id = $2`,
		id, middleware.GetTenantID(ctx)))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, domain.ErrMatterNotFound
	}
	return m, err
}

func (s *PgStore) GetMatterDetail(ctx context.Context, id, today string) (*domain.MatterDetail, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	tenant := middleware.GetTenantID(ctx)
	m, err := scanMatter(tx.QueryRow(ctx, `SELECT `+matterColumns+` FROM legal_matters WHERE matter_id = $1 AND tenant_id = $2`, id, tenant))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, domain.ErrMatterNotFound
	}
	if err != nil {
		return nil, err
	}
	d := &domain.MatterDetail{Matter: *m}
	err = tx.QueryRow(ctx, `SELECT
		(SELECT count(*) FROM legal_matter_counsel WHERE matter_id = $1 AND tenant_id = $2),
		(SELECT count(*) FROM legal_matter_issues WHERE matter_id = $1 AND tenant_id = $2),
		(SELECT count(*) FROM legal_matter_deadlines WHERE matter_id = $1 AND tenant_id = $2 AND status = 'OPEN'),
		(SELECT count(*) FROM legal_matter_deadlines WHERE matter_id = $1 AND tenant_id = $2 AND status = 'OPEN' AND due_date < $3::date AND NOT EXISTS (SELECT 1 FROM legal_matters pm WHERE pm.matter_id = $1 AND pm.tenant_id = $2 AND pm.status = 'ON_HOLD')),
		(SELECT count(*) FROM legal_matter_hold_requests WHERE matter_id = $1 AND tenant_id = $2),
		(SELECT count(*) FROM legal_matter_evidence WHERE matter_id = $1 AND tenant_id = $2)`, id, tenant, today).
		Scan(&d.CounselCount, &d.IssueCount, &d.OpenDeadlines, &d.OverdueDeadlines, &d.HoldRequestCount, &d.EvidenceLinkCount)
	return d, err
}

func (s *PgStore) ListMatters(ctx context.Context, legalEntityID, status, principalID, today string, limit, offset int) ([]domain.Matter, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	if offset < 0 {
		offset = 0
	}
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	// A restricted matter is listed only to a principal on its access list: whoever opened it, or counsel acting
	// as that principal inside their window. The rest are not returned and not counted.
	rows, err := tx.Query(ctx, `SELECT `+matterColumns+` FROM legal_matters m
		WHERE tenant_id = $1 AND legal_entity_id = $2 AND (($3 = '' AND status <> 'ARCHIVED') OR status = $3)
		  AND (privilege_class = 'STANDARD' OR opened_by = $4 OR EXISTS (
		        SELECT 1 FROM legal_matter_access g WHERE g.matter_id = m.matter_id AND g.tenant_id = m.tenant_id
		          AND g.principal_id = $4 AND g.revoked_at IS NULL AND g.access_from <= $5::date AND (g.access_until IS NULL OR g.access_until >= $5::date)) OR EXISTS (
		        SELECT 1 FROM legal_matter_counsel c WHERE c.matter_id = m.matter_id AND c.tenant_id = m.tenant_id
		          AND c.principal_id = $4 AND c.access_from <= $5::date AND (c.access_until IS NULL OR c.access_until >= $5::date)))
		ORDER BY opened_at DESC, matter_id LIMIT $6 OFFSET $7`,
		middleware.GetTenantID(ctx), legalEntityID, status, principalID, today, limit, offset)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []domain.Matter{}
	for rows.Next() {
		m, err := scanMatter(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *m)
	}
	return out, rows.Err()
}

func (s *PgStore) ListCounsel(ctx context.Context, matterID string) ([]domain.Counsel, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	rows, err := tx.Query(ctx, `SELECT counsel_id, matter_id, kind, display_name, COALESCE(principal_id,''),
		TO_CHAR(access_from,'YYYY-MM-DD'), COALESCE(TO_CHAR(access_until,'YYYY-MM-DD'),''), scope, assigned_by, assigned_at
		FROM legal_matter_counsel WHERE matter_id = $1 AND tenant_id = $2 ORDER BY assigned_at, counsel_id`,
		matterID, middleware.GetTenantID(ctx))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []domain.Counsel{}
	for rows.Next() {
		var c domain.Counsel
		if err := rows.Scan(&c.CounselID, &c.MatterID, &c.Kind, &c.DisplayName, &c.PrincipalID, &c.AccessFrom, &c.AccessUntil,
			&c.Scope, &c.AssignedBy, &c.AssignedAt); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

func (s *PgStore) AssignCounsel(ctx context.Context, matterID string, req domain.AssignCounselRequest, a Audit) (*domain.Counsel, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	m, err := lockMatter(ctx, tx, matterID)
	if err != nil {
		return nil, err
	}
	if m.Status.Closed() {
		return nil, domain.ErrMatterWrongStatus
	}
	c := &domain.Counsel{CounselID: "csl-" + uuid.NewString(), MatterID: matterID, Kind: req.Kind, DisplayName: req.DisplayName,
		PrincipalID: req.PrincipalID, AccessFrom: req.AccessFrom, AccessUntil: req.AccessUntil, Scope: req.Scope, AssignedBy: a.ActorID}
	if err := tx.QueryRow(ctx, `INSERT INTO legal_matter_counsel (counsel_id, tenant_id, matter_id, kind, display_name, principal_id,
		access_from, access_until, scope, assigned_by)
		VALUES ($1,$2,$3,$4,$5,NULLIF($6,''),$7::date,NULLIF($8,'')::date,$9,$10) RETURNING assigned_at`,
		c.CounselID, m.TenantID, matterID, c.Kind, c.DisplayName, c.PrincipalID, c.AccessFrom, c.AccessUntil, c.Scope, a.ActorID).
		Scan(&c.AssignedAt); err != nil {
		return nil, err
	}
	// The first counsel takes an OPEN matter to ACTIVE.
	if m.Status == domain.MatterOpen {
		if _, err := tx.Exec(ctx, `UPDATE legal_matters SET status = 'ACTIVE', updated_at = now() WHERE matter_id = $1 AND tenant_id = $2`,
			matterID, m.TenantID); err != nil {
			return nil, err
		}
		m.Status = domain.MatterActive
	}
	if err := matterEmit(ctx, tx, m, "matter.counsel_assigned", a, map[string]interface{}{
		"counsel_id": c.CounselID, "kind": c.Kind, "display_name": c.DisplayName, "access_until": c.AccessUntil}); err != nil {
		return nil, err
	}
	return c, tx.Commit(ctx)
}

func (s *PgStore) AddIssue(ctx context.Context, matterID string, req domain.AddIssueRequest, a Audit) (*domain.MatterIssue, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	m, err := lockMatter(ctx, tx, matterID)
	if err != nil {
		return nil, err
	}
	if m.Status.Closed() {
		return nil, domain.ErrMatterWrongStatus
	}
	i := &domain.MatterIssue{IssueID: "iss-" + uuid.NewString(), MatterID: matterID, Title: req.Title, Description: req.Description, CreatedBy: a.ActorID}
	if err := tx.QueryRow(ctx, `INSERT INTO legal_matter_issues (issue_id, tenant_id, matter_id, title, description, created_by)
		VALUES ($1,$2,$3,$4,$5,$6) RETURNING created_at`, i.IssueID, m.TenantID, matterID, i.Title, i.Description, a.ActorID).
		Scan(&i.CreatedAt); err != nil {
		return nil, err
	}
	if err := matterEmit(ctx, tx, m, "matter.issue_added", a, map[string]interface{}{"issue_id": i.IssueID, "title": i.Title}); err != nil {
		return nil, err
	}
	return i, tx.Commit(ctx)
}

func (s *PgStore) ListIssues(ctx context.Context, matterID string) ([]domain.MatterIssue, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	rows, err := tx.Query(ctx, `SELECT issue_id, matter_id, title, description, created_by, created_at FROM legal_matter_issues
		WHERE matter_id = $1 AND tenant_id = $2 ORDER BY created_at, issue_id`, matterID, middleware.GetTenantID(ctx))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []domain.MatterIssue{}
	for rows.Next() {
		var i domain.MatterIssue
		if err := rows.Scan(&i.IssueID, &i.MatterID, &i.Title, &i.Description, &i.CreatedBy, &i.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, i)
	}
	return out, rows.Err()
}

const deadlineColumns = `deadline_id, matter_id, title, TO_CHAR(due_date,'YYYY-MM-DD'), basis, COALESCE(owner_principal_id,''), status,
	COALESCE(TO_CHAR(completed_on,'YYYY-MM-DD'),''), COALESCE(completed_by,''), COALESCE(evidence_ref,''), created_by, created_at`

func scanDeadline(r pgx.Row, today string) (*domain.MatterDeadline, error) {
	var d domain.MatterDeadline
	if err := r.Scan(&d.DeadlineID, &d.MatterID, &d.Title, &d.DueDate, &d.Basis, &d.OwnerPrincipalID, &d.Status,
		&d.CompletedOn, &d.CompletedBy, &d.EvidenceRef, &d.CreatedBy, &d.CreatedAt); err != nil {
		return nil, err
	}
	d.Derive(today)
	return &d, nil
}

func todayUTC() string { return time.Now().UTC().Format("2006-01-02") }

func (s *PgStore) AddDeadline(ctx context.Context, matterID string, req domain.AddDeadlineRequest, a Audit) (*domain.MatterDeadline, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	m, err := lockMatter(ctx, tx, matterID)
	if err != nil {
		return nil, err
	}
	if m.Status.Closed() {
		return nil, domain.ErrMatterWrongStatus
	}
	id := "dln-" + uuid.NewString()
	if _, err := tx.Exec(ctx, `INSERT INTO legal_matter_deadlines (deadline_id, tenant_id, matter_id, title, due_date, basis,
		owner_principal_id, created_by) VALUES ($1,$2,$3,$4,$5::date,$6,NULLIF($7,''),$8)`,
		id, m.TenantID, matterID, req.Title, req.DueDate, req.Basis, req.OwnerPrincipalID, a.ActorID); err != nil {
		return nil, err
	}
	d, err := scanDeadline(tx.QueryRow(ctx, `SELECT `+deadlineColumns+` FROM legal_matter_deadlines WHERE deadline_id = $1 AND tenant_id = $2`,
		id, m.TenantID), todayUTC())
	if err != nil {
		return nil, err
	}
	if err := matterEmit(ctx, tx, m, "matter.deadline_added", a, map[string]interface{}{
		"deadline_id": id, "title": d.Title, "due_date": d.DueDate, "basis": d.Basis}); err != nil {
		return nil, err
	}
	return d, tx.Commit(ctx)
}

func (s *PgStore) CompleteDeadline(ctx context.Context, matterID, deadlineID string, req domain.CompleteDeadlineRequest, a Audit) (*domain.MatterDeadline, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	m, err := lockMatter(ctx, tx, matterID)
	if err != nil {
		return nil, err
	}
	if m.Status.Closed() {
		return nil, domain.ErrMatterWrongStatus
	}
	d, err := scanDeadline(tx.QueryRow(ctx, `SELECT `+deadlineColumns+` FROM legal_matter_deadlines
		WHERE deadline_id = $1 AND matter_id = $2 AND tenant_id = $3 FOR UPDATE`, deadlineID, matterID, m.TenantID), todayUTC())
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, domain.ErrDeadlineNotFound
	}
	if err != nil {
		return nil, err
	}
	if d.Status == "COMPLETED" {
		return nil, domain.ErrDeadlineCompleted
	}
	if _, err := tx.Exec(ctx, `UPDATE legal_matter_deadlines SET status = 'COMPLETED', completed_on = $4::date, completed_by = $5,
		evidence_ref = $6 WHERE deadline_id = $1 AND matter_id = $2 AND tenant_id = $3`,
		deadlineID, matterID, m.TenantID, req.CompletedOn, a.ActorID, req.EvidenceRef); err != nil {
		return nil, err
	}
	done, err := scanDeadline(tx.QueryRow(ctx, `SELECT `+deadlineColumns+` FROM legal_matter_deadlines WHERE deadline_id = $1 AND tenant_id = $2`,
		deadlineID, m.TenantID), todayUTC())
	if err != nil {
		return nil, err
	}
	if err := matterEmit(ctx, tx, m, "matter.deadline_completed", a, map[string]interface{}{
		"deadline_id": deadlineID, "completed_on": req.CompletedOn, "evidence_ref": req.EvidenceRef}); err != nil {
		return nil, err
	}
	return done, tx.Commit(ctx)
}

func (s *PgStore) ListDeadlines(ctx context.Context, matterID, today string) ([]domain.MatterDeadline, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var onHold bool
	if err := tx.QueryRow(ctx, `SELECT status = 'ON_HOLD' FROM legal_matters WHERE matter_id = $1 AND tenant_id = $2`, matterID, middleware.GetTenantID(ctx)).Scan(&onHold); err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return nil, err
	}
	rows, err := tx.Query(ctx, `SELECT `+deadlineColumns+` FROM legal_matter_deadlines WHERE matter_id = $1 AND tenant_id = $2
		ORDER BY due_date, deadline_id`, matterID, middleware.GetTenantID(ctx))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []domain.MatterDeadline{}
	for rows.Next() {
		d, err := scanDeadline(rows, today)
		if err != nil {
			return nil, err
		}
		d.DeriveFor(today, onHold)
		out = append(out, *d)
	}
	return out, rows.Err()
}

func (s *PgStore) ClassifyPrivilege(ctx context.Context, matterID string, req domain.ClassifyPrivilegeRequest, a Audit) (*domain.Matter, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	m, err := lockMatter(ctx, tx, matterID)
	if err != nil {
		return nil, err
	}
	if m.Status == domain.MatterArchived {
		return nil, domain.ErrMatterWrongStatus
	}
	if m.PrivilegeClass == req.PrivilegeClass {
		return m, nil
	}
	from := m.PrivilegeClass
	if _, err := tx.Exec(ctx, `UPDATE legal_matters SET privilege_class = $3, updated_at = now() WHERE matter_id = $1 AND tenant_id = $2`,
		matterID, m.TenantID, string(req.PrivilegeClass)); err != nil {
		return nil, err
	}
	m.PrivilegeClass = req.PrivilegeClass
	if got, rerr := reloadMatter(ctx, tx, m); rerr != nil {
		return nil, rerr
	} else {
		m = got
	}
	if err := matterEmit(ctx, tx, m, "matter.privilege_class_changed", a, map[string]interface{}{
		"from": from, "to": req.PrivilegeClass, "reason": req.Reason}); err != nil {
		return nil, err
	}
	return m, tx.Commit(ctx)
}

func (s *PgStore) AddEvidence(ctx context.Context, matterID string, req domain.AddEvidenceRequest, a Audit) (*domain.MatterEvidence, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	m, err := lockMatter(ctx, tx, matterID)
	if err != nil {
		return nil, err
	}
	if m.Status.Closed() {
		return nil, domain.ErrMatterWrongStatus
	}
	e := &domain.MatterEvidence{EvidenceID: "evd-" + uuid.NewString(), MatterID: matterID, DocumentRef: req.DocumentRef,
		Description: req.Description, AddedBy: a.ActorID}
	if err := tx.QueryRow(ctx, `INSERT INTO legal_matter_evidence (evidence_id, tenant_id, matter_id, document_ref, description, added_by)
		VALUES ($1,$2,$3,$4,$5,$6) RETURNING added_at`, e.EvidenceID, m.TenantID, matterID, e.DocumentRef, e.Description, a.ActorID).
		Scan(&e.AddedAt); err != nil {
		return nil, err
	}
	if err := matterEmit(ctx, tx, m, "matter.evidence_linked", a, map[string]interface{}{
		"evidence_id": e.EvidenceID, "document_ref": e.DocumentRef}); err != nil {
		return nil, err
	}
	return e, tx.Commit(ctx)
}

func (s *PgStore) ListEvidence(ctx context.Context, matterID string) ([]domain.MatterEvidence, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	rows, err := tx.Query(ctx, `SELECT evidence_id, matter_id, document_ref, description, added_by, added_at FROM legal_matter_evidence
		WHERE matter_id = $1 AND tenant_id = $2 ORDER BY added_at, evidence_id`, matterID, middleware.GetTenantID(ctx))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []domain.MatterEvidence{}
	for rows.Next() {
		var e domain.MatterEvidence
		if err := rows.Scan(&e.EvidenceID, &e.MatterID, &e.DocumentRef, &e.Description, &e.AddedBy, &e.AddedAt); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// BeginHoldRequest records that a hold has been asked for, before retention-registry-svc is called, so the ask is
// never lost if that call fails.
func (s *PgStore) BeginHoldRequest(ctx context.Context, matterID string, req domain.RequestHoldRequest, a Audit) (*domain.HoldRequest, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	m, err := lockMatter(ctx, tx, matterID)
	if err != nil {
		return nil, err
	}
	// An archived matter is read-only. A hold on a closed one is still possible: a closed file can come back into dispute.
	if m.Status == domain.MatterArchived {
		return nil, domain.ErrMatterWrongStatus
	}
	h := &domain.HoldRequest{RequestID: "hrq-" + uuid.NewString(), MatterID: matterID, Status: "PENDING", Reason: req.Reason,
		ScopeDescription: req.ScopeDescription, Authority: req.Authority, RequestedBy: a.ActorID}
	if err := tx.QueryRow(ctx, `INSERT INTO legal_matter_hold_requests (request_id, tenant_id, matter_id, reason, scope_description,
		authority, requested_by) VALUES ($1,$2,$3,$4,$5,$6,$7) RETURNING requested_at`,
		h.RequestID, m.TenantID, matterID, h.Reason, h.ScopeDescription, h.Authority, a.ActorID).Scan(&h.RequestedAt); err != nil {
		return nil, err
	}
	return h, tx.Commit(ctx)
}

func (s *PgStore) FinishHoldRequest(ctx context.Context, requestID, holdID, failure string, a Audit) (*domain.HoldRequest, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	tenant := middleware.GetTenantID(ctx)
	status := "CREATED"
	if holdID == "" {
		status = "FAILED"
	}
	var matterID string
	if err := tx.QueryRow(ctx, `UPDATE legal_matter_hold_requests SET status = $3, hold_id = NULLIF($4,''), failure = NULLIF($5,'')
		WHERE request_id = $1 AND tenant_id = $2 AND status = 'PENDING' RETURNING matter_id`,
		requestID, tenant, status, holdID, failure).Scan(&matterID); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, domain.ErrMatterWrongStatus
		}
		return nil, err
	}
	m, err := lockMatter(ctx, tx, matterID)
	if err != nil {
		return nil, err
	}
	eventType := "matter.hold_requested"
	if status == "FAILED" {
		eventType = "matter.hold_request_failed"
	}
	if err := matterEmit(ctx, tx, m, eventType, a, map[string]interface{}{"request_id": requestID, "hold_id": holdID, "failure": failure}); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	list, err := s.ListHoldRequests(ctx, matterID)
	if err != nil {
		return nil, err
	}
	for i := range list {
		if list[i].RequestID == requestID {
			return &list[i], nil
		}
	}
	return nil, domain.ErrMatterNotFound
}

func (s *PgStore) ListHoldRequests(ctx context.Context, matterID string) ([]domain.HoldRequest, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	rows, err := tx.Query(ctx, `SELECT request_id, matter_id, COALESCE(hold_id,''), status, reason, scope_description, authority,
		COALESCE(failure,''), requested_by, requested_at FROM legal_matter_hold_requests
		WHERE matter_id = $1 AND tenant_id = $2 ORDER BY requested_at, request_id`, matterID, middleware.GetTenantID(ctx))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []domain.HoldRequest{}
	for rows.Next() {
		var h domain.HoldRequest
		if err := rows.Scan(&h.RequestID, &h.MatterID, &h.HoldID, &h.Status, &h.Reason, &h.ScopeDescription, &h.Authority,
			&h.Failure, &h.RequestedBy, &h.RequestedAt); err != nil {
			return nil, err
		}
		out = append(out, h)
	}
	return out, rows.Err()
}

func (s *PgStore) RecordSettlement(ctx context.Context, matterID string, req domain.RecordSettlementRequest, a Audit) (*domain.Matter, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	m, err := lockMatter(ctx, tx, matterID)
	if err != nil {
		return nil, err
	}
	// A paused matter is resumed before a settlement is recorded: the settlement moves it to SETTLING, and the
	// pause records the status it resumes to.
	if m.Status.Closed() || m.Status == domain.MatterOnHold || m.Status == domain.MatterIntake {
		return nil, domain.ErrMatterWrongStatus
	}
	if _, err := tx.Exec(ctx, `UPDATE legal_matters SET status = 'SETTLING', settlement_ref = $3, settlement_amount = $4,
		settlement_currency = NULLIF($5,''), settlement_date = $6::date, settlement_by = $7, updated_at = now()
		WHERE matter_id = $1 AND tenant_id = $2`, matterID, m.TenantID, req.SettlementRef, req.Amount, req.Currency, req.SettledOn, a.ActorID); err != nil {
		return nil, err
	}
	got, err := reloadMatter(ctx, tx, m)
	if err != nil {
		return nil, err
	}
	if err := matterEmit(ctx, tx, got, "matter.settlement_recorded", a, map[string]interface{}{
		"settlement_ref": req.SettlementRef, "amount": req.Amount, "currency": req.Currency, "settled_on": req.SettledOn}); err != nil {
		return nil, err
	}
	return got, tx.Commit(ctx)
}

func (s *PgStore) CloseMatter(ctx context.Context, matterID string, req domain.CloseMatterRequest, expectedHoldRequests int, a Audit) (*domain.Matter, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	m, err := lockMatter(ctx, tx, matterID)
	if err != nil {
		return nil, err
	}
	// A matter still at intake is accepted or declined, never closed directly.
	if m.Status.Closed() || m.Status == domain.MatterIntake {
		return nil, domain.ErrMatterWrongStatus
	}
	var open, holds int
	if err := tx.QueryRow(ctx, `SELECT
		(SELECT count(*) FROM legal_matter_deadlines WHERE matter_id = $1 AND tenant_id = $2 AND status = 'OPEN'),
		(SELECT count(*) FROM legal_matter_hold_requests WHERE matter_id = $1 AND tenant_id = $2)`, matterID, m.TenantID).Scan(&open, &holds); err != nil {
		return nil, err
	}
	if holds != expectedHoldRequests {
		return nil, domain.ErrMatterChanged
	}
	blockers := closeBlockers(ctx)
	if open > 0 && blockers.Deadlines {
		return nil, fmt.Errorf("%w: %d deadline(s) are still open", domain.ErrMatterCloseBlocked, open)
	}
	if blockers.Workstreams {
		var unfinished int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM legal_matter_workstreams WHERE matter_id = $1 AND tenant_id = $2
			AND status NOT IN ('COMPLETED','ABANDONED')`, matterID, m.TenantID).Scan(&unfinished); err != nil {
			return nil, err
		}
		if unfinished > 0 {
			return nil, fmt.Errorf("%w: %d workstream(s) are unfinished", domain.ErrMatterCloseBlocked, unfinished)
		}
	}
	if _, err := tx.Exec(ctx, `UPDATE legal_matters SET status = 'CLOSED', closed_by = $3, closed_at = now(), close_basis = $4,
		hold_reason = NULL, held_by = NULL, held_at = NULL, resume_status = NULL, updated_at = now() WHERE matter_id = $1 AND tenant_id = $2`, matterID, m.TenantID, a.ActorID, req.CloseBasis); err != nil {
		return nil, err
	}
	got, err := reloadMatter(ctx, tx, m)
	if err != nil {
		return nil, err
	}
	if err := matterEmit(ctx, tx, got, "matter.closed", a, map[string]interface{}{"close_basis": req.CloseBasis, "from": m.Status}); err != nil {
		return nil, err
	}
	return got, tx.Commit(ctx)
}

func (s *PgStore) ReopenMatter(ctx context.Context, matterID string, req domain.ReopenMatterRequest, a Audit) (*domain.Matter, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	m, err := lockMatter(ctx, tx, matterID)
	if err != nil {
		return nil, err
	}
	if m.Status != domain.MatterClosed {
		return nil, domain.ErrMatterWrongStatus
	}
	prev := map[string]interface{}{"closed_by": m.ClosedBy, "closed_at": m.ClosedAt, "close_basis": m.CloseBasis, "reason": req.Reason}
	if _, err := tx.Exec(ctx, `UPDATE legal_matters SET status = 'ACTIVE', closed_by = NULL, closed_at = NULL, close_basis = NULL,
		reopen_count = reopen_count + 1, updated_at = now() WHERE matter_id = $1 AND tenant_id = $2`, matterID, m.TenantID); err != nil {
		return nil, err
	}
	got, err := reloadMatter(ctx, tx, m)
	if err != nil {
		return nil, err
	}
	// The closure that is being undone stays readable in the history.
	if err := matterEmit(ctx, tx, got, "matter.reopened", a, prev); err != nil {
		return nil, err
	}
	return got, tx.Commit(ctx)
}

func (s *PgStore) ListMatterEvents(ctx context.Context, matterID string) ([]domain.MatterEvent, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	rows, err := tx.Query(ctx, `SELECT event_id, matter_id, event_type, actor_id, detail, occurred_at FROM legal_matter_events
		WHERE matter_id = $1 AND tenant_id = $2 ORDER BY occurred_at, event_id`, matterID, middleware.GetTenantID(ctx))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []domain.MatterEvent{}
	for rows.Next() {
		var e domain.MatterEvent
		var detail []byte
		if err := rows.Scan(&e.EventID, &e.MatterID, &e.EventType, &e.ActorID, &detail, &e.OccurredAt); err != nil {
			return nil, err
		}
		_ = json.Unmarshal(detail, &e.Detail)
		out = append(out, e)
	}
	return out, rows.Err()
}

func (s *PgStore) ListRegisterMatterDeadlines(ctx context.Context, legalEntityID, principalID, today string, withinDays int) ([]domain.MatterDeadline, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	rows, err := tx.Query(ctx, `SELECT d.deadline_id, d.matter_id, d.title, TO_CHAR(d.due_date,'YYYY-MM-DD'), d.basis, COALESCE(d.owner_principal_id,''),
		d.status, COALESCE(TO_CHAR(d.completed_on,'YYYY-MM-DD'),''), COALESCE(d.completed_by,''), COALESCE(d.evidence_ref,''),
		d.created_by, d.created_at, m.title, m.status = 'ON_HOLD'
		FROM legal_matter_deadlines d JOIN legal_matters m ON m.matter_id = d.matter_id AND m.tenant_id = d.tenant_id
		WHERE d.tenant_id = $1 AND m.legal_entity_id = $2 AND d.status = 'OPEN' AND m.status NOT IN ('CLOSED','ARCHIVED')
		  AND ($6 = 0 OR d.due_date <= $5::date + $6)
		  AND (m.privilege_class = 'STANDARD' OR m.opened_by = $3 OR EXISTS (
		        SELECT 1 FROM legal_matter_access g WHERE g.matter_id = m.matter_id AND g.tenant_id = m.tenant_id
		          AND g.principal_id = $3 AND g.revoked_at IS NULL AND g.access_from <= $4::date AND (g.access_until IS NULL OR g.access_until >= $4::date)) OR EXISTS (
		        SELECT 1 FROM legal_matter_counsel c WHERE c.matter_id = m.matter_id AND c.tenant_id = m.tenant_id
		          AND c.principal_id = $3 AND c.access_from <= $4::date AND (c.access_until IS NULL OR c.access_until >= $4::date)))
		ORDER BY d.due_date, d.deadline_id`, middleware.GetTenantID(ctx), legalEntityID, principalID, today, today, withinDays)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []domain.MatterDeadline{}
	for rows.Next() {
		var d domain.MatterDeadline
		var onHold bool
		if err := rows.Scan(&d.DeadlineID, &d.MatterID, &d.Title, &d.DueDate, &d.Basis, &d.OwnerPrincipalID, &d.Status, &d.CompletedOn,
			&d.CompletedBy, &d.EvidenceRef, &d.CreatedBy, &d.CreatedAt, &d.MatterTitle, &onHold); err != nil {
			return nil, err
		}
		d.DeriveFor(today, onHold)
		out = append(out, d)
	}
	return out, rows.Err()
}
