package store

import (
	"context"
	"errors"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"zoiko.io/contract-lifecycle-svc/internal/domain"
	"zoiko.io/contract-lifecycle-svc/internal/middleware"
)

// MatterStateStore holds the ON_HOLD and ARCHIVED states and the explicit access list of LEG-09. It is a separate
// interface from MatterStore so the matter handlers' existing doubles are untouched.
type MatterStateStore interface {
	// PauseMatter moves an OPEN, ACTIVE or SETTLING matter to ON_HOLD, recording the status to resume to.
	PauseMatter(ctx context.Context, matterID string, req domain.ReasonRequest, a Audit) (*domain.Matter, error)
	// ResumeMatter returns an ON_HOLD matter to the status it was paused from.
	ResumeMatter(ctx context.Context, matterID string, req domain.ReasonRequest, a Audit) (*domain.Matter, error)
	// ArchiveMatter archives a CLOSED matter.
	ArchiveMatter(ctx context.Context, matterID string, req domain.ReasonRequest, a Audit) (*domain.Matter, error)
	// UnarchiveMatter returns an ARCHIVED matter to CLOSED.
	UnarchiveMatter(ctx context.Context, matterID string, req domain.ReasonRequest, a Audit) (*domain.Matter, error)
	// AcceptIntake moves an INTAKE matter to OPEN.
	AcceptIntake(ctx context.Context, matterID string, req domain.ReasonRequest, a Audit) (*domain.Matter, error)
	// DeclineIntake closes an INTAKE matter; the reason is kept as its close basis.
	DeclineIntake(ctx context.Context, matterID string, req domain.ReasonRequest, a Audit) (*domain.Matter, error)
	GrantMatterAccess(ctx context.Context, matterID string, req domain.GrantAccessRequest, today string, a Audit) (*domain.AccessGrant, error)
	RevokeMatterAccess(ctx context.Context, matterID, accessID string, req domain.ReasonRequest, today string, a Audit) (*domain.AccessGrant, error)
}

var _ MatterStateStore = (*PgStore)(nil)

func (s *PgStore) AcceptIntake(ctx context.Context, matterID string, req domain.ReasonRequest, a Audit) (*domain.Matter, error) {
	return s.leaveIntake(ctx, matterID, req, a, true)
}

func (s *PgStore) DeclineIntake(ctx context.Context, matterID string, req domain.ReasonRequest, a Audit) (*domain.Matter, error) {
	return s.leaveIntake(ctx, matterID, req, a, false)
}

func (s *PgStore) leaveIntake(ctx context.Context, matterID string, req domain.ReasonRequest, a Audit, accept bool) (*domain.Matter, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	m, err := lockMatter(ctx, tx, matterID)
	if err != nil {
		return nil, err
	}
	if m.Status != domain.MatterIntake {
		return nil, domain.ErrMatterWrongStatus
	}
	event := "matter.intake_accepted"
	if accept {
		_, err = tx.Exec(ctx, `UPDATE legal_matters SET status = 'OPEN', updated_at = now() WHERE matter_id = $1 AND tenant_id = $2`, matterID, m.TenantID)
	} else {
		event = "matter.intake_declined"
		_, err = tx.Exec(ctx, `UPDATE legal_matters SET status = 'CLOSED', closed_by = $3, closed_at = now(), close_basis = $4,
			updated_at = now() WHERE matter_id = $1 AND tenant_id = $2`, matterID, m.TenantID, a.ActorID, "Declined at intake: "+req.Reason)
	}
	if err != nil {
		return nil, err
	}
	got, err := reloadMatter(ctx, tx, m)
	if err != nil {
		return nil, err
	}
	if err := matterEmit(ctx, tx, got, event, a, map[string]interface{}{"reason": req.Reason}); err != nil {
		return nil, err
	}
	return got, tx.Commit(ctx)
}

func (s *PgStore) PauseMatter(ctx context.Context, matterID string, req domain.ReasonRequest, a Audit) (*domain.Matter, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	m, err := lockMatter(ctx, tx, matterID)
	if err != nil {
		return nil, err
	}
	if m.Status != domain.MatterOpen && m.Status != domain.MatterActive && m.Status != domain.MatterSettling {
		return nil, domain.ErrMatterWrongStatus
	}
	if _, err := tx.Exec(ctx, `UPDATE legal_matters SET status = 'ON_HOLD', hold_reason = $3, held_by = $4, held_at = now(),
		resume_status = $5, updated_at = now() WHERE matter_id = $1 AND tenant_id = $2`,
		matterID, m.TenantID, req.Reason, a.ActorID, string(m.Status)); err != nil {
		return nil, err
	}
	got, err := reloadMatter(ctx, tx, m)
	if err != nil {
		return nil, err
	}
	if err := matterEmit(ctx, tx, got, "matter.paused", a, map[string]interface{}{"reason": req.Reason, "from": m.Status}); err != nil {
		return nil, err
	}
	return got, tx.Commit(ctx)
}

func (s *PgStore) ResumeMatter(ctx context.Context, matterID string, req domain.ReasonRequest, a Audit) (*domain.Matter, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	m, err := lockMatter(ctx, tx, matterID)
	if err != nil {
		return nil, err
	}
	if m.Status != domain.MatterOnHold {
		return nil, domain.ErrMatterWrongStatus
	}
	prev := map[string]interface{}{"held_by": m.HeldBy, "held_at": m.HeldAt, "hold_reason": m.HoldReason, "reason": req.Reason, "to": m.ResumeStatus}
	if _, err := tx.Exec(ctx, `UPDATE legal_matters SET status = resume_status, hold_reason = NULL, held_by = NULL, held_at = NULL,
		resume_status = NULL, updated_at = now() WHERE matter_id = $1 AND tenant_id = $2`, matterID, m.TenantID); err != nil {
		return nil, err
	}
	got, err := reloadMatter(ctx, tx, m)
	if err != nil {
		return nil, err
	}
	// The pause that is being lifted stays readable in the history.
	if err := matterEmit(ctx, tx, got, "matter.resumed", a, prev); err != nil {
		return nil, err
	}
	return got, tx.Commit(ctx)
}

func (s *PgStore) ArchiveMatter(ctx context.Context, matterID string, req domain.ReasonRequest, a Audit) (*domain.Matter, error) {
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
	if _, err := tx.Exec(ctx, `UPDATE legal_matters SET status = 'ARCHIVED', archived_by = $3, archived_at = now(), archive_reason = $4,
		updated_at = now() WHERE matter_id = $1 AND tenant_id = $2`, matterID, m.TenantID, a.ActorID, req.Reason); err != nil {
		return nil, err
	}
	got, err := reloadMatter(ctx, tx, m)
	if err != nil {
		return nil, err
	}
	if err := matterEmit(ctx, tx, got, "matter.archived", a, map[string]interface{}{"reason": req.Reason}); err != nil {
		return nil, err
	}
	return got, tx.Commit(ctx)
}

func (s *PgStore) UnarchiveMatter(ctx context.Context, matterID string, req domain.ReasonRequest, a Audit) (*domain.Matter, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	m, err := lockMatter(ctx, tx, matterID)
	if err != nil {
		return nil, err
	}
	if m.Status != domain.MatterArchived {
		return nil, domain.ErrMatterWrongStatus
	}
	prev := map[string]interface{}{"archived_by": m.ArchivedBy, "archived_at": m.ArchivedAt, "archive_reason": m.ArchiveReason, "reason": req.Reason}
	if _, err := tx.Exec(ctx, `UPDATE legal_matters SET status = 'CLOSED', archived_by = NULL, archived_at = NULL, archive_reason = NULL,
		updated_at = now() WHERE matter_id = $1 AND tenant_id = $2`, matterID, m.TenantID); err != nil {
		return nil, err
	}
	got, err := reloadMatter(ctx, tx, m)
	if err != nil {
		return nil, err
	}
	if err := matterEmit(ctx, tx, got, "matter.unarchived", a, prev); err != nil {
		return nil, err
	}
	return got, tx.Commit(ctx)
}

const accessColumns = `access_id, matter_id, principal_id, role, TO_CHAR(access_from,'YYYY-MM-DD'), COALESCE(TO_CHAR(access_until,'YYYY-MM-DD'),''),
	reason, granted_by, granted_at, COALESCE(revoked_by,''), revoked_at, COALESCE(revoke_reason,'')`

func scanAccess(r pgx.Row, today string) (*domain.AccessGrant, error) {
	var g domain.AccessGrant
	var role string
	if err := r.Scan(&g.AccessID, &g.MatterID, &g.PrincipalID, &role, &g.AccessFrom, &g.AccessUntil, &g.Reason, &g.GrantedBy,
		&g.GrantedAt, &g.RevokedBy, &g.RevokedAt, &g.RevokeReason); err != nil {
		return nil, err
	}
	g.Role = domain.AccessRole(role)
	g.Derive(today)
	return &g, nil
}

func (s *PgStore) GrantMatterAccess(ctx context.Context, matterID string, req domain.GrantAccessRequest, today string, a Audit) (*domain.AccessGrant, error) {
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
	id := "acc-" + uuid.NewString()
	if _, err := tx.Exec(ctx, `INSERT INTO legal_matter_access (access_id, tenant_id, matter_id, principal_id, role, access_from, access_until, reason, granted_by)
		VALUES ($1,$2,$3,$4,$5,$6::date,NULLIF($7,'')::date,$8,$9)`,
		id, m.TenantID, matterID, req.PrincipalID, string(req.Role), req.AccessFrom, req.AccessUntil, req.Reason, a.ActorID); err != nil {
		return nil, err
	}
	g, err := scanAccess(tx.QueryRow(ctx, `SELECT `+accessColumns+` FROM legal_matter_access WHERE access_id = $1 AND tenant_id = $2`, id, m.TenantID), today)
	if err != nil {
		return nil, err
	}
	if err := matterEmit(ctx, tx, m, "matter.access_granted", a, map[string]interface{}{"access_id": id, "principal_id": req.PrincipalID,
		"role": req.Role, "access_until": req.AccessUntil, "reason": req.Reason}); err != nil {
		return nil, err
	}
	return g, tx.Commit(ctx)
}

// RevokeMatterAccess ends a grant at once. It is allowed on a closed or archived matter: taking access away never
// has to wait for the matter to be reopened.
func (s *PgStore) RevokeMatterAccess(ctx context.Context, matterID, accessID string, req domain.ReasonRequest, today string, a Audit) (*domain.AccessGrant, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	m, err := lockMatter(ctx, tx, matterID)
	if err != nil {
		return nil, err
	}
	cur, err := scanAccess(tx.QueryRow(ctx, `SELECT `+accessColumns+` FROM legal_matter_access WHERE access_id = $1 AND matter_id = $2 AND tenant_id = $3 FOR UPDATE`,
		accessID, matterID, m.TenantID), today)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, domain.ErrMatterAccessNotFound
	}
	if err != nil {
		return nil, err
	}
	if cur.RevokedAt != nil {
		return nil, domain.ErrMatterAccessRevoked
	}
	if _, err := tx.Exec(ctx, `UPDATE legal_matter_access SET revoked_by = $4, revoked_at = now(), revoke_reason = $5
		WHERE access_id = $1 AND matter_id = $2 AND tenant_id = $3`, accessID, matterID, m.TenantID, a.ActorID, req.Reason); err != nil {
		return nil, err
	}
	out, err := scanAccess(tx.QueryRow(ctx, `SELECT `+accessColumns+` FROM legal_matter_access WHERE access_id = $1 AND tenant_id = $2`, accessID, m.TenantID), today)
	if err != nil {
		return nil, err
	}
	if err := matterEmit(ctx, tx, m, "matter.access_revoked", a, map[string]interface{}{"access_id": accessID,
		"principal_id": cur.PrincipalID, "role": cur.Role, "reason": req.Reason}); err != nil {
		return nil, err
	}
	return out, tx.Commit(ctx)
}

func (s *PgStore) ListMatterAccess(ctx context.Context, matterID, today string) ([]domain.AccessGrant, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	rows, err := tx.Query(ctx, `SELECT `+accessColumns+` FROM legal_matter_access WHERE matter_id = $1 AND tenant_id = $2 ORDER BY granted_at, access_id`,
		matterID, middleware.GetTenantID(ctx))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []domain.AccessGrant{}
	for rows.Next() {
		g, err := scanAccess(rows, today)
		if err != nil {
			return nil, err
		}
		out = append(out, *g)
	}
	return out, rows.Err()
}
