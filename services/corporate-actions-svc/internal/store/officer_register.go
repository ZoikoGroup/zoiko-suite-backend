package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"zoiko.io/corporate-actions-svc/internal/domain"
	"zoiko.io/corporate-actions-svc/internal/middleware"
)

// OfficerRegisterStore is the persistence for LEG-02. Like ShareRegisterStore it is separate from Store so the
// corporate action handlers and their test doubles are unaffected.
type OfficerRegisterStore interface {
	ProposeAppointment(ctx context.Context, a *domain.OfficerAppointment) error
	GetAppointment(ctx context.Context, id string) (*domain.OfficerAppointment, error)
	ListAppointments(ctx context.Context, f domain.OfficerFilter, limit, offset int) ([]domain.OfficerAppointment, error)
	// ListHeldAsOf returns the appointments in force on a date, by tenure rather than by today's status.
	ListHeldAsOf(ctx context.Context, legalEntityID, officeCategory, asOf string) ([]domain.OfficerAppointment, error)
	ApproveAppointment(ctx context.Context, id, principalID, resolutionID string) (*domain.OfficerAppointment, error)
	RecordAppointment(ctx context.Context, id, principalID, consentRef string) (*domain.OfficerAppointment, error)
	RecordResignation(ctx context.Context, id, principalID string, req domain.RecordResignationRequest) (*domain.OfficerAppointment, error)
	RemoveOfficer(ctx context.Context, id, principalID string, req domain.RemoveOfficerRequest) (*domain.OfficerAppointment, error)
	RecordFiling(ctx context.Context, id, principalID string, req domain.RecordFilingRequest) (*domain.OfficerFiling, error)
	GetEvidence(ctx context.Context, id string) (*domain.AppointmentEvidence, error)
}

var _ OfficerRegisterStore = (*PgStore)(nil)

const officerColumns = `appointment_id, tenant_id, legal_entity_id, person_id, office_category, office_title, status,
	TO_CHAR(term_start,'YYYY-MM-DD'), COALESCE(TO_CHAR(term_end,'YYYY-MM-DD'),''),
	COALESCE(resolution_id,''), COALESCE(consent_ref,''),
	COALESCE(TO_CHAR(ended_on,'YYYY-MM-DD'),''), COALESCE(end_basis,''), COALESCE(end_reason,''),
	COALESCE(end_resolution_id,''), COALESCE(end_evidence_ref,''),
	created_by, COALESCE(approved_by,''), COALESCE(appointed_by,''), COALESCE(ended_by,''),
	approved_at, appointed_at, ended_recorded_at, created_at, updated_at, row_version`

func today() string { return time.Now().UTC().Format("2006-01-02") }

func scanOfficer(r rowScanner) (*domain.OfficerAppointment, error) {
	var a domain.OfficerAppointment
	var cat, status string
	if err := r.Scan(&a.AppointmentID, &a.TenantID, &a.LegalEntityID, &a.PersonID, &cat, &a.OfficeTitle, &status,
		&a.TermStart, &a.TermEnd, &a.ResolutionID, &a.ConsentRef, &a.EndedOn, &a.EndBasis, &a.EndReason,
		&a.EndResolutionID, &a.EndEvidenceRef, &a.CreatedBy, &a.ApprovedBy, &a.AppointedBy, &a.EndedBy,
		&a.ApprovedAt, &a.AppointedAt, &a.EndedRecordedAt, &a.CreatedAt, &a.UpdatedAt, &a.RowVersion); err != nil {
		return nil, err
	}
	a.OfficeCategory = domain.OfficeCategory(cat)
	a.Status = domain.OfficerStatus(status)
	a.Derive(today())
	return &a, nil
}

func lockOfficer(ctx context.Context, tx pgx.Tx, id string) (*domain.OfficerAppointment, error) {
	a, err := scanOfficer(tx.QueryRow(ctx, `SELECT `+officerColumns+` FROM officer_appointments
		WHERE appointment_id = $1 AND tenant_id = $2 FOR UPDATE`, id, middleware.GetTenantID(ctx)))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, domain.ErrOfficerNotFound
	}
	return a, err
}

func officerEvent(ctx context.Context, tx pgx.Tx, appointmentID, eventType, actor string, detail map[string]interface{}) error {
	if detail == nil {
		detail = map[string]interface{}{}
	}
	body, err := json.Marshal(detail)
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `INSERT INTO officer_appointment_events (event_id, tenant_id, appointment_id, event_type, actor_id, detail)
		VALUES ($1,$2,$3,$4,$5,$6)`, "oev-"+uuid.New().String(), middleware.GetTenantID(ctx), appointmentID, eventType, actor, body)
	return err
}

func (s *PgStore) ProposeAppointment(ctx context.Context, a *domain.OfficerAppointment) error {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	a.AppointmentID = "ofc-" + uuid.New().String()
	a.TenantID = middleware.GetTenantID(ctx)
	if _, err := tx.Exec(ctx, `INSERT INTO officer_appointments (appointment_id, tenant_id, legal_entity_id, person_id,
		office_category, office_title, status, term_start, term_end, resolution_id, created_by)
		VALUES ($1,$2,$3,$4,$5,$6,'PROPOSED',$7::date,NULLIF($8,'')::date,NULLIF($9,''),$10)`,
		a.AppointmentID, a.TenantID, a.LegalEntityID, a.PersonID, string(a.OfficeCategory), a.OfficeTitle,
		a.TermStart, a.TermEnd, a.ResolutionID, a.CreatedBy); err != nil {
		return fmt.Errorf("insert officer appointment: %w", err)
	}
	if err := officerEvent(ctx, tx, a.AppointmentID, "PROPOSED", a.CreatedBy, map[string]interface{}{
		"person_id": a.PersonID, "office_title": a.OfficeTitle, "term_start": a.TermStart, "term_end": a.TermEnd}); err != nil {
		return err
	}
	got, err := scanOfficer(tx.QueryRow(ctx, `SELECT `+officerColumns+` FROM officer_appointments
		WHERE appointment_id = $1 AND tenant_id = $2`, a.AppointmentID, a.TenantID))
	if err != nil {
		return err
	}
	if err := s.flushEvents(ctx, tx, got); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return err
	}
	*a = *got
	return nil
}

func (s *PgStore) GetAppointment(ctx context.Context, id string) (*domain.OfficerAppointment, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	return getAppointmentTx(ctx, tx, id)
}

// getAppointmentTx reads one appointment inside the caller's transaction, so a mutation can announce the state it just wrote.
func getAppointmentTx(ctx context.Context, tx pgx.Tx, id string) (*domain.OfficerAppointment, error) {
	a, err := scanOfficer(tx.QueryRow(ctx, `SELECT `+officerColumns+` FROM officer_appointments
		WHERE appointment_id = $1 AND tenant_id = $2`, id, middleware.GetTenantID(ctx)))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, domain.ErrOfficerNotFound
	}
	return a, err
}

func (s *PgStore) ListAppointments(ctx context.Context, f domain.OfficerFilter, limit, offset int) ([]domain.OfficerAppointment, error) {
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
	rows, err := tx.Query(ctx, `SELECT `+officerColumns+` FROM officer_appointments
		WHERE tenant_id = $1 AND ($2 = '' OR legal_entity_id = $2) AND ($3 = '' OR person_id = $3)
		  AND ($4 = '' OR office_category = $4) AND ($5 = '' OR status = $5)
		ORDER BY term_start DESC, created_at DESC, appointment_id LIMIT $6 OFFSET $7`,
		middleware.GetTenantID(ctx), f.LegalEntityID, f.PersonID, f.OfficeCategory, f.Status, limit, offset)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []domain.OfficerAppointment{}
	for rows.Next() {
		a, err := scanOfficer(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *a)
	}
	return out, rows.Err()
}

func (s *PgStore) ListHeldAsOf(ctx context.Context, legalEntityID, officeCategory, asOf string) ([]domain.OfficerAppointment, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	rows, err := tx.Query(ctx, `SELECT `+officerColumns+` FROM officer_appointments
		WHERE tenant_id = $1 AND legal_entity_id = $2 AND ($3 = '' OR office_category = $3)
		  AND status IN ('APPOINTED','RESIGNED','REMOVED') AND term_start <= $4::date
		ORDER BY office_category, office_title, term_start, appointment_id`,
		middleware.GetTenantID(ctx), legalEntityID, officeCategory, asOf)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []domain.OfficerAppointment{}
	for rows.Next() {
		a, err := scanOfficer(rows)
		if err != nil {
			return nil, err
		}
		if a.HeldOn(asOf) {
			out = append(out, *a)
		}
	}
	return out, rows.Err()
}

func (s *PgStore) ApproveAppointment(ctx context.Context, id, principalID, resolutionID string) (*domain.OfficerAppointment, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	a, err := lockOfficer(ctx, tx, id)
	if err != nil {
		return nil, err
	}
	if err := CheckExpectedVersion(ctx, a.RowVersion); err != nil {
		return nil, err
	}
	if a.Status != domain.OfficerProposed {
		return nil, domain.ErrOfficerWrongStatus
	}
	// Maker-checker: whoever proposed the appointment cannot approve it.
	if a.CreatedBy == principalID {
		return nil, domain.ErrSelfApprovalNotAllowed
	}
	if resolutionID == "" {
		resolutionID = a.ResolutionID
	}
	// A director is appointed by a body, so the governance basis is required before approval.
	if a.OfficeCategory == domain.OfficeDirector && resolutionID == "" {
		return nil, fmt.Errorf("%w: a director appointment needs a resolution_id", domain.ErrOfficerBasisMissing)
	}
	if _, err := tx.Exec(ctx, `UPDATE officer_appointments SET status = 'APPROVED', approved_by = $3, approved_at = now(),
		resolution_id = NULLIF($4,''), updated_at = now() WHERE appointment_id = $1 AND tenant_id = $2`,
		id, middleware.GetTenantID(ctx), principalID, resolutionID); err != nil {
		return nil, err
	}
	if err := officerEvent(ctx, tx, id, "APPROVED", principalID, map[string]interface{}{"resolution_id": resolutionID}); err != nil {
		return nil, err
	}
	out, err := getAppointmentTx(ctx, tx, id)
	if err != nil {
		return nil, err
	}
	if err := s.flushEvents(ctx, tx, out); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return out, nil
}

// RecordAppointment records the appointment as made. Concurrent appointments in one legal entity are serialised so
// the same person cannot be recorded in the same office for overlapping periods.
func (s *PgStore) RecordAppointment(ctx context.Context, id, principalID, consentRef string) (*domain.OfficerAppointment, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	a, err := lockOfficer(ctx, tx, id)
	if err != nil {
		return nil, err
	}
	if err := CheckExpectedVersion(ctx, a.RowVersion); err != nil {
		return nil, err
	}
	if a.Status != domain.OfficerApproved {
		return nil, domain.ErrOfficerWrongStatus
	}
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext($1))`, a.TenantID+"/officers/"+a.LegalEntityID); err != nil {
		return nil, err
	}
	rows, err := tx.Query(ctx, `SELECT `+officerColumns+` FROM officer_appointments
		WHERE tenant_id = $1 AND legal_entity_id = $2 AND person_id = $3 AND office_title = $4
		  AND status IN ('APPOINTED','RESIGNED','REMOVED') AND appointment_id <> $5`,
		a.TenantID, a.LegalEntityID, a.PersonID, a.OfficeTitle, id)
	if err != nil {
		return nil, err
	}
	var clash bool
	for rows.Next() {
		other, err := scanOfficer(rows)
		if err != nil {
			rows.Close()
			return nil, err
		}
		if domain.Overlaps(*a, *other) {
			clash = true
		}
	}
	rows.Close()
	if clash {
		return nil, domain.ErrOfficerOverlap
	}
	if _, err := tx.Exec(ctx, `UPDATE officer_appointments SET status = 'APPOINTED', appointed_by = $3, appointed_at = now(),
		consent_ref = $4, updated_at = now() WHERE appointment_id = $1 AND tenant_id = $2`,
		id, a.TenantID, principalID, consentRef); err != nil {
		return nil, err
	}
	if err := officerEvent(ctx, tx, id, "APPOINTED", principalID, map[string]interface{}{
		"consent_ref": consentRef, "resolution_id": a.ResolutionID, "term_start": a.TermStart}); err != nil {
		return nil, err
	}
	out, err := getAppointmentTx(ctx, tx, id)
	if err != nil {
		return nil, err
	}
	if err := s.flushEvents(ctx, tx, out); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return out, nil
}

// endOffice records how an office ended. The tenure stays: only the end date and its basis are added.
func (s *PgStore) endOffice(ctx context.Context, id, principalID, date, basis, newStatus, reason, resolutionID, evidenceRef string) (*domain.OfficerAppointment, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	a, err := lockOfficer(ctx, tx, id)
	if err != nil {
		return nil, err
	}
	if err := CheckExpectedVersion(ctx, a.RowVersion); err != nil {
		return nil, err
	}
	if a.Status != domain.OfficerAppointed {
		return nil, domain.ErrOfficerWrongStatus
	}
	// The office must have started, and cannot end after its own term has already run out.
	if date < a.TermStart || (a.TermEnd != "" && date > a.TermEnd) {
		return nil, domain.ErrOfficerDate
	}
	if _, err := tx.Exec(ctx, `UPDATE officer_appointments SET status = $3, ended_on = $4::date, end_basis = $5,
		end_reason = NULLIF($6,''), end_resolution_id = NULLIF($7,''), end_evidence_ref = NULLIF($8,''),
		ended_by = $9, ended_recorded_at = now(), updated_at = now() WHERE appointment_id = $1 AND tenant_id = $2`,
		id, a.TenantID, newStatus, date, basis, reason, resolutionID, evidenceRef, principalID); err != nil {
		return nil, err
	}
	if err := officerEvent(ctx, tx, id, newStatus, principalID, map[string]interface{}{
		"ended_on": date, "reason": reason, "resolution_id": resolutionID, "evidence_ref": evidenceRef}); err != nil {
		return nil, err
	}
	out, err := getAppointmentTx(ctx, tx, id)
	if err != nil {
		return nil, err
	}
	if err := s.flushEvents(ctx, tx, out); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return out, nil
}

func (s *PgStore) RecordResignation(ctx context.Context, id, principalID string, req domain.RecordResignationRequest) (*domain.OfficerAppointment, error) {
	return s.endOffice(ctx, id, principalID, req.ResignedOn, domain.EndBasisResignation, string(domain.OfficerResigned),
		req.Reason, "", req.EvidenceRef)
}

func (s *PgStore) RemoveOfficer(ctx context.Context, id, principalID string, req domain.RemoveOfficerRequest) (*domain.OfficerAppointment, error) {
	return s.endOffice(ctx, id, principalID, req.RemovedOn, domain.EndBasisRemoval, string(domain.OfficerRemoved),
		req.Reason, req.ResolutionID, "")
}

// RecordFiling records a registry receipt. It never changes the office's status or dates: filing late does not
// change when the office took effect.
func (s *PgStore) RecordFiling(ctx context.Context, id, principalID string, req domain.RecordFilingRequest) (*domain.OfficerFiling, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	a, err := lockOfficer(ctx, tx, id)
	if err != nil {
		return nil, err
	}
	if err := CheckExpectedVersion(ctx, a.RowVersion); err != nil {
		return nil, err
	}
	switch req.FilingType {
	case "APPOINTMENT":
		if a.Status == domain.OfficerProposed || a.Status == domain.OfficerApproved {
			return nil, domain.ErrOfficerWrongStatus
		}
	case "CESSATION":
		if end, _ := a.EffectiveEnd(); a.Status == domain.OfficerProposed || a.Status == domain.OfficerApproved || end == "" {
			return nil, domain.ErrOfficerWrongStatus
		}
	}
	f := &domain.OfficerFiling{FilingID: "ofl-" + uuid.New().String(), AppointmentID: id, FilingType: req.FilingType,
		ReceiptRef: req.ReceiptRef, FiledOn: req.FiledOn, RecordedBy: principalID}
	if err := tx.QueryRow(ctx, `INSERT INTO officer_filings (filing_id, tenant_id, appointment_id, filing_type, receipt_ref, filed_on, recorded_by)
		VALUES ($1,$2,$3,$4,$5,$6::date,$7) RETURNING recorded_at`,
		f.FilingID, a.TenantID, id, f.FilingType, f.ReceiptRef, f.FiledOn, principalID).Scan(&f.RecordedAt); err != nil {
		return nil, err
	}
	if err := officerEvent(ctx, tx, id, "FILING_RECORDED", principalID, map[string]interface{}{
		"filing_type": f.FilingType, "receipt_ref": f.ReceiptRef, "filed_on": f.FiledOn}); err != nil {
		return nil, err
	}
	if err := s.flushEvents(ctx, tx, f); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return f, nil
}

func (s *PgStore) GetEvidence(ctx context.Context, id string) (*domain.AppointmentEvidence, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	tenant := middleware.GetTenantID(ctx)
	a, err := scanOfficer(tx.QueryRow(ctx, `SELECT `+officerColumns+` FROM officer_appointments
		WHERE appointment_id = $1 AND tenant_id = $2`, id, tenant))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, domain.ErrOfficerNotFound
	}
	if err != nil {
		return nil, err
	}
	out := &domain.AppointmentEvidence{Appointment: *a, Events: []domain.OfficerEvent{}, Filings: []domain.OfficerFiling{},
		Attachments: []domain.RegisterEvidence{}, RegistryAdapter: "NOT_CONNECTED"}

	erows, err := tx.Query(ctx, `SELECT event_id, appointment_id, event_type, actor_id, detail, occurred_at
		FROM officer_appointment_events WHERE appointment_id = $1 AND tenant_id = $2 ORDER BY occurred_at, event_id`, id, tenant)
	if err != nil {
		return nil, err
	}
	for erows.Next() {
		var e domain.OfficerEvent
		var detail []byte
		if err := erows.Scan(&e.EventID, &e.AppointmentID, &e.EventType, &e.ActorID, &detail, &e.OccurredAt); err != nil {
			erows.Close()
			return nil, err
		}
		_ = json.Unmarshal(detail, &e.Detail)
		out.Events = append(out.Events, e)
	}
	erows.Close()

	arows, err := tx.Query(ctx, `SELECT `+evidenceLinkColumns+` FROM register_evidence_links
		WHERE tenant_id = $1 AND subject_type = $2 AND subject_id = $3 AND link_status <> 'RESTRICTED' ORDER BY recorded_at, evidence_id`,
		tenant, string(domain.EvidenceSubjectOfficer), id)
	if err != nil {
		return nil, err
	}
	for arows.Next() {
		e, err := scanEvidenceLink(arows)
		if err != nil {
			arows.Close()
			return nil, err
		}
		out.Attachments = append(out.Attachments, *e)
	}
	arows.Close()
	if err := arows.Err(); err != nil {
		return nil, err
	}

	frows, err := tx.Query(ctx, `SELECT filing_id, appointment_id, filing_type, receipt_ref, TO_CHAR(filed_on,'YYYY-MM-DD'),
		recorded_by, recorded_at FROM officer_filings WHERE appointment_id = $1 AND tenant_id = $2 ORDER BY filed_on, filing_id`, id, tenant)
	if err != nil {
		return nil, err
	}
	defer frows.Close()
	for frows.Next() {
		var f domain.OfficerFiling
		if err := frows.Scan(&f.FilingID, &f.AppointmentID, &f.FilingType, &f.ReceiptRef, &f.FiledOn, &f.RecordedBy, &f.RecordedAt); err != nil {
			return nil, err
		}
		out.Filings = append(out.Filings, f)
	}
	return out, frows.Err()
}
