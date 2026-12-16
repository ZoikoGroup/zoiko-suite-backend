package store

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"zoiko.io/corporate-actions-svc/internal/domain"
	"zoiko.io/corporate-actions-svc/internal/middleware"
)

// TermEndingEvent is the history row that marks an appointment's approaching end of term as announced, once per
// scheduled end date.
const TermEndingEvent = "TERM_ENDING"

var errOfficerActorRequired = errors.New("actor is required")

// OfficerLeadStore reads and sets the term-notice lead profiles.
type OfficerLeadStore interface {
	SetOfficerLeadProfile(ctx context.Context, r domain.SetOfficerLeadRequest, actor string) (*domain.OfficerLeadProfile, error)
	ListOfficerLeadProfiles(ctx context.Context, legalEntityID string, history bool) ([]domain.OfficerLeadProfile, error)
}

const officerLeadColumns = `profile_id, tenant_id, legal_entity_id, version, term_notice_lead_days, reason, set_by, set_at`

func scanOfficerLead(r pgx.Row) (*domain.OfficerLeadProfile, error) {
	var l domain.OfficerLeadProfile
	if err := r.Scan(&l.ProfileID, &l.TenantID, &l.LegalEntityID, &l.Version, &l.TermNoticeLeadDays, &l.Reason, &l.SetBy, &l.SetAt); err != nil {
		return nil, err
	}
	return &l, nil
}

// SetOfficerLeadProfile appends the next version of the entity's profile.
func (s *PgStore) SetOfficerLeadProfile(ctx context.Context, r domain.SetOfficerLeadRequest, actor string) (*domain.OfficerLeadProfile, error) {
	if actor == "" {
		return nil, errOfficerActorRequired
	}
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	tenant := middleware.GetTenantID(ctx)
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext($1))`, "officer-lead|"+tenant+"|"+r.LegalEntityID); err != nil {
		return nil, err
	}
	var next int
	if err := tx.QueryRow(ctx, `SELECT COALESCE(MAX(version),0)+1 FROM officer_term_lead_profiles WHERE tenant_id = $1 AND legal_entity_id = $2`,
		tenant, r.LegalEntityID).Scan(&next); err != nil {
		return nil, err
	}
	got, err := scanOfficerLead(tx.QueryRow(ctx, `INSERT INTO officer_term_lead_profiles
		(profile_id, tenant_id, legal_entity_id, version, term_notice_lead_days, reason, set_by) VALUES ($1,$2,$3,$4,$5,$6,$7)
		RETURNING `+officerLeadColumns, "otl-"+uuid.NewString(), tenant, r.LegalEntityID, next, r.TermNoticeLeadDays, r.Reason, actor))
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return got, nil
}

// ListOfficerLeadProfiles returns the entity's current profile, or every version when history is set.
func (s *PgStore) ListOfficerLeadProfiles(ctx context.Context, legalEntityID string, history bool) ([]domain.OfficerLeadProfile, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	q := `SELECT ` + officerLeadColumns + ` FROM officer_term_lead_profiles p WHERE tenant_id = $1 AND legal_entity_id = $2`
	if !history {
		q += ` AND version = (SELECT MAX(version) FROM officer_term_lead_profiles m WHERE m.tenant_id = p.tenant_id AND m.legal_entity_id = p.legal_entity_id)`
	}
	q += ` ORDER BY version DESC`
	rows, err := tx.Query(ctx, q, middleware.GetTenantID(ctx), legalEntityID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []domain.OfficerLeadProfile{}
	for rows.Next() {
		l, err := scanOfficerLead(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *l)
	}
	return out, rows.Err()
}

// ListTermsEnding returns up to limit APPOINTED appointments whose scheduled end of term is today or later but within
// their entity's term-notice lead, and that have not been announced for that end date. An entity with no profile has
// no early notice. It reads across tenants through SELECT-only policies and writes nothing.
func (s *PgStore) ListTermsEnding(ctx context.Context, now time.Time, limit int) ([]TermDue, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin officer ending scan: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, "SELECT set_config('app.officer_sweep', 'true', true)"); err != nil {
		return nil, fmt.Errorf("set officer sweep context: %w", err)
	}
	rows, err := tx.Query(ctx, `SELECT a.tenant_id, a.appointment_id FROM officer_appointments a
		JOIN LATERAL (SELECT lp.term_notice_lead_days AS days FROM officer_term_lead_profiles lp
		               WHERE lp.tenant_id = a.tenant_id AND lp.legal_entity_id = a.legal_entity_id ORDER BY lp.version DESC LIMIT 1) l ON true
		WHERE a.status = 'APPOINTED' AND a.term_end >= $1::date AND a.term_end <= $1::date + l.days
		  AND NOT EXISTS (SELECT 1 FROM officer_appointment_events e WHERE e.tenant_id = a.tenant_id
		        AND e.appointment_id = a.appointment_id AND e.event_type = $2 AND e.detail->>'term_end' = TO_CHAR(a.term_end,'YYYY-MM-DD'))
		ORDER BY a.term_end LIMIT $3`, now.UTC().Format("2006-01-02"), TermEndingEvent, limit)
	if err != nil {
		return nil, fmt.Errorf("scan appointments with a term ending: %w", err)
	}
	defer rows.Close()
	var out []TermDue
	for rows.Next() {
		var d TermDue
		if err := rows.Scan(&d.TenantID, &d.AppointmentID); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

func currentTermLead(ctx context.Context, tx pgx.Tx, tenantID, entityID string) (int, bool, error) {
	var days int
	err := tx.QueryRow(ctx, `SELECT term_notice_lead_days FROM officer_term_lead_profiles WHERE tenant_id = $1 AND legal_entity_id = $2
		ORDER BY version DESC LIMIT 1`, tenantID, entityID).Scan(&days)
	if err == pgx.ErrNoRows {
		return 0, false, nil
	}
	return days, err == nil, err
}

func endingStillDue(a *domain.OfficerAppointment, lead int, today string) bool {
	if a.Status != domain.OfficerAppointed || a.TermEnd == "" || a.TermEnd < today {
		return false
	}
	day, _ := time.Parse("2006-01-02", today)
	return a.TermEnd <= day.AddDate(0, 0, lead).Format("2006-01-02")
}

// TermEndingAppointment loads an appointment in its own tenant and returns it with the lead in force, or nil with no
// error when its term is no longer due a notice (resigned, removed, term moved, or the profile withdrawn from view).
func (s *PgStore) TermEndingAppointment(ctx context.Context, d TermDue, now time.Time) (*domain.OfficerAppointment, int, error) {
	ctx = middleware.WithTenant(ctx, d.TenantID)
	a, err := s.GetAppointment(ctx, d.AppointmentID)
	if err != nil {
		if err == domain.ErrOfficerNotFound {
			return nil, 0, nil
		}
		return nil, 0, err
	}
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	lead, ok, err := currentTermLead(ctx, tx, a.TenantID, a.LegalEntityID)
	if err != nil || !ok || !endingStillDue(a, lead, now.UTC().Format("2006-01-02")) {
		return nil, 0, err
	}
	return a, lead, nil
}

// RecordTermEndingNotice writes the TERM_ENDING history row for the appointment's current end date, once. It returns
// false when the row was already there or the appointment is no longer due. Call it after the event has been
// published, so a failure in between repeats the event rather than losing it.
func (s *PgStore) RecordTermEndingNotice(ctx context.Context, d TermDue, now time.Time) (bool, error) {
	ctx = middleware.WithTenant(ctx, d.TenantID)
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	a, err := lockOfficer(ctx, tx, d.AppointmentID)
	if err != nil {
		if err == domain.ErrOfficerNotFound {
			return false, nil
		}
		return false, err
	}
	today := now.UTC().Format("2006-01-02")
	lead, ok, err := currentTermLead(ctx, tx, a.TenantID, a.LegalEntityID)
	if err != nil || !ok || !endingStillDue(a, lead, today) {
		return false, err
	}
	var seen bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM officer_appointment_events WHERE appointment_id = $1 AND tenant_id = $2
		AND event_type = $3 AND detail->>'term_end' = $4)`, a.AppointmentID, a.TenantID, TermEndingEvent, a.TermEnd).Scan(&seen); err != nil {
		return false, err
	}
	if seen {
		return false, nil
	}
	if err := officerEvent(ctx, tx, a.AppointmentID, TermEndingEvent, OfficerSweepActor, map[string]interface{}{
		"term_end": a.TermEnd, "basis": "SCHEDULED_TERM_END", "lead_days": lead, "lead_source": "PROFILE"}); err != nil {
		return false, err
	}
	if err := s.flushEvents(ctx, tx, a); err != nil {
		return false, err
	}
	if err := tx.Commit(ctx); err != nil {
		return false, err
	}
	return true, nil
}
