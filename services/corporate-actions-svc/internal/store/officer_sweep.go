package store

import (
	"context"
	"fmt"
	"time"

	"zoiko.io/corporate-actions-svc/internal/domain"
	"zoiko.io/corporate-actions-svc/internal/middleware"
)

// OfficerSweepActor is recorded as the actor of every notice the officer term sweep writes.
const OfficerSweepActor = "system:officer-term-sweep"

// TermNoticeEvent is the history row that marks an appointment's end of term as announced.
const TermNoticeEvent = "TERM_EXPIRED"

// TermDue names an appointment whose scheduled end of term has passed and has not been announced.
type TermDue struct{ TenantID, AppointmentID string }

// ListTermsDue returns up to limit APPOINTED appointments whose term_end is before now and that have no TERM_EXPIRED
// history row yet. It reads across tenants through a SELECT-only policy and writes nothing.
func (s *PgStore) ListTermsDue(ctx context.Context, now time.Time, limit int) ([]TermDue, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin officer sweep scan: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, "SELECT set_config('app.officer_sweep', 'true', true)"); err != nil {
		return nil, fmt.Errorf("set officer sweep context: %w", err)
	}
	rows, err := tx.Query(ctx, `SELECT a.tenant_id, a.appointment_id FROM officer_appointments a
		WHERE a.status = 'APPOINTED' AND a.term_end < $1::date
		  AND NOT EXISTS (SELECT 1 FROM officer_appointment_events e WHERE e.tenant_id = a.tenant_id
		        AND e.appointment_id = a.appointment_id AND e.event_type = $2)
		ORDER BY a.term_end LIMIT $3`, now.UTC().Format("2006-01-02"), TermNoticeEvent, limit)
	if err != nil {
		return nil, fmt.Errorf("scan appointments due a term notice: %w", err)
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

// TermDueAppointment loads a due appointment in its own tenant and confirms it is still due: APPOINTED, with an end
// of term that has passed. It returns nil, with no error, when it is not (it resigned, was removed or was changed since
// the scan).
func (s *PgStore) TermDueAppointment(ctx context.Context, d TermDue, now time.Time) (*domain.OfficerAppointment, error) {
	a, err := s.GetAppointment(middleware.WithTenant(ctx, d.TenantID), d.AppointmentID)
	if err != nil {
		if err == domain.ErrOfficerNotFound {
			return nil, nil
		}
		return nil, err
	}
	if a.Status != domain.OfficerAppointed || a.TermEnd == "" || a.TermEnd >= now.UTC().Format("2006-01-02") {
		return nil, nil
	}
	return a, nil
}

// RecordTermNotice writes the TERM_EXPIRED history row for a due appointment, once. It returns false when the row was
// already there or the appointment is no longer due. The sweep attaches the event to ctx (store.WithDrafts); it
// is written to the outbox in this same transaction, so the notice and the event are recorded together or not at all.
func (s *PgStore) RecordTermNotice(ctx context.Context, d TermDue, now time.Time) (bool, error) {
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
	if a.Status != domain.OfficerAppointed || a.TermEnd == "" || a.TermEnd >= now.UTC().Format("2006-01-02") {
		return false, nil
	}
	var seen bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM officer_appointment_events WHERE appointment_id = $1 AND tenant_id = $2 AND event_type = $3)`,
		a.AppointmentID, a.TenantID, TermNoticeEvent).Scan(&seen); err != nil {
		return false, err
	}
	if seen {
		return false, nil
	}
	if err := officerEvent(ctx, tx, a.AppointmentID, TermNoticeEvent, OfficerSweepActor, map[string]interface{}{
		"term_end": a.TermEnd, "basis": "SCHEDULED_TERM_END"}); err != nil {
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
