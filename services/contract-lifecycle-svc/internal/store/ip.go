package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"zoiko.io/contract-lifecycle-svc/internal/domain"
	"zoiko.io/contract-lifecycle-svc/internal/events"
	"zoiko.io/contract-lifecycle-svc/internal/middleware"
	"zoiko.io/contract-lifecycle-svc/internal/outbox"
)

// IPFilter narrows the register list. ExpiringWithinDays and Status "EXPIRED" are judged against Today.
type IPFilter struct {
	LegalEntityID      string
	IPType             string
	Status             string // a stored status, or the derived EXPIRED
	Jurisdiction       string
	ExpiringWithinDays int // 0 = no filter
	Today              string
	Limit, Offset      int
}

// IPStore is the persistence for LEG-11, separate from Store so contract handlers and their doubles are untouched.
type IPStore interface {
	CreateIPAsset(ctx context.Context, a *domain.IPAsset, au Audit) error
	GetIPAsset(ctx context.Context, id, today string) (*domain.IPAsset, error)
	GetIPAssetDetail(ctx context.Context, id, today string) (*domain.IPAssetDetail, error)
	ListIPAssets(ctx context.Context, f IPFilter) ([]domain.IPAsset, error)
	RecordIPRegistration(ctx context.Context, id string, r domain.RecordRegistrationRequest, today string, au Audit) (*domain.IPAsset, error)
	AddIPDeadline(ctx context.Context, id string, r domain.AddIPDeadlineRequest, au Audit) (*domain.IPDeadline, error)
	CompleteIPDeadline(ctx context.Context, id, deadlineID string, r domain.CompleteIPDeadlineRequest, today string, au Audit) (*domain.IPDeadline, error)
	ListIPDeadlines(ctx context.Context, id, today string) ([]domain.IPDeadline, error)
	// ListRegisterDeadlines lists the entity's open deadlines on live assets, overdue first, optionally only those
	// due within withinDays (0 = all open).
	ListRegisterDeadlines(ctx context.Context, legalEntityID, today string, withinDays int) ([]domain.IPDeadline, error)
	AddIPLicence(ctx context.Context, id string, r domain.AddLicenceRequest, today string, au Audit) (*domain.IPLicence, error)
	TerminateIPLicence(ctx context.Context, id, licenceID string, r domain.TerminateLicenceRequest, today string, au Audit) (*domain.IPLicence, error)
	ListIPLicences(ctx context.Context, id, today string) ([]domain.IPLicence, error)
	AssignIPAsset(ctx context.Context, id string, r domain.AssignIPAssetRequest, today string, au Audit) (*domain.IPAsset, error)
	// RecordIPExpiry records expiry of a registered right against the office's evidence. Final.
	RecordIPExpiry(ctx context.Context, id string, r domain.RecordIPExpiryRequest, today string, au Audit) (*domain.IPAsset, error)
	// CancelIPRight records that the office cancelled a registered or pending right, against its evidence. Final.
	CancelIPRight(ctx context.Context, id string, r domain.CancelIPRightRequest, today string, au Audit) (*domain.IPAsset, error)
	AbandonIPAsset(ctx context.Context, id string, r domain.AbandonIPAssetRequest, today string, au Audit) (*domain.IPAsset, error)
	AddIPEvidence(ctx context.Context, id string, r domain.AddIPEvidenceRequest, au Audit) (*domain.IPEvidence, error)
	ListIPEvidence(ctx context.Context, id string) ([]domain.IPEvidence, error)
	ListIPEvents(ctx context.Context, id string) ([]domain.IPEvent, error)
}

var _ IPStore = (*PgStore)(nil)

const ipAssetColumns = `asset_id, tenant_id, legal_entity_id, ip_type, title, description, jurisdiction, status,
	COALESCE(application_no,''), COALESCE(TO_CHAR(filed_on,'YYYY-MM-DD'),''), COALESCE(registration_no,''),
	COALESCE(TO_CHAR(registered_on,'YYYY-MM-DD'),''), COALESCE(TO_CHAR(expires_on,'YYYY-MM-DD'),''),
	COALESCE(TO_CHAR(abandoned_on,'YYYY-MM-DD'),''), COALESCE(abandon_reason,''), COALESCE(assignee,''),
	COALESCE(TO_CHAR(assigned_on,'YYYY-MM-DD'),''), COALESCE(assignment_ref,''), COALESCE(assignment_contract_id,''),
	COALESCE(TO_CHAR(office_ended_on,'YYYY-MM-DD'),''), COALESCE(office_end_reason,''), created_by, created_at, updated_at,
	COALESCE(TO_CHAR(priority_date,'YYYY-MM-DD'),''), COALESCE(priority_country,''), COALESCE(priority_application_no,''), priority_country_check, row_version`

func scanIPAsset(r pgx.Row, today string) (*domain.IPAsset, error) {
	var a domain.IPAsset
	var typ, st string
	if err := r.Scan(&a.AssetID, &a.TenantID, &a.LegalEntityID, &typ, &a.Title, &a.Description, &a.Jurisdiction, &st,
		&a.ApplicationNo, &a.FiledOn, &a.RegistrationNo, &a.RegisteredOn, &a.ExpiresOn, &a.AbandonedOn, &a.AbandonReason,
		&a.Assignee, &a.AssignedOn, &a.AssignmentRef, &a.AssignmentContractID, &a.OfficeEndedOn, &a.OfficeEndReason, &a.CreatedBy, &a.CreatedAt, &a.UpdatedAt,
		&a.PriorityDate, &a.PriorityCountry, &a.PriorityApplicationNo, &a.PriorityCountryCheck, &a.RowVersion); err != nil {
		return nil, err
	}
	a.IPType, a.Status = domain.IPType(typ), domain.IPStatus(st)
	a.Derive(today)
	return &a, nil
}

func lockIPAsset(ctx context.Context, tx pgx.Tx, id, today string) (*domain.IPAsset, error) {
	a, err := scanIPAsset(tx.QueryRow(ctx, `SELECT `+ipAssetColumns+` FROM ip_assets WHERE asset_id = $1 AND tenant_id = $2 FOR UPDATE`,
		id, middleware.GetTenantID(ctx)), today)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, domain.ErrIPAssetNotFound
	}
	if err == nil {
		if verr := checkExpectedVersion(ctx, a.RowVersion); verr != nil {
			return nil, verr
		}
	}
	return a, err
}

func reloadIPAsset(ctx context.Context, tx pgx.Tx, a *domain.IPAsset, today string) (*domain.IPAsset, error) {
	return scanIPAsset(tx.QueryRow(ctx, `SELECT `+ipAssetColumns+` FROM ip_assets WHERE asset_id = $1 AND tenant_id = $2`, a.AssetID, a.TenantID), today)
}

// ipEmit writes the asset's history row and its outbox event in the transaction of the change itself.
func ipEmit(ctx context.Context, tx pgx.Tx, a *domain.IPAsset, eventType string, au Audit, detail map[string]interface{}) error {
	if au.ActorID == "" {
		return fmt.Errorf("emit %s: actor is required", eventType)
	}
	if detail == nil {
		detail = map[string]interface{}{}
	}
	body, err := json.Marshal(detail)
	if err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `INSERT INTO ip_events (event_id, tenant_id, asset_id, event_type, actor_id, detail) VALUES ($1,$2,$3,$4,$5,$6)`,
		"iev-"+uuid.NewString(), a.TenantID, a.AssetID, eventType, au.ActorID, body); err != nil {
		return err
	}
	id := uuid.NewString()
	rv, rvErr := eventRowVersion(ctx, tx, "ip_assets", "asset_id", a.AssetID, a.TenantID)
	if rvErr != nil {
		return fmt.Errorf("emit event row version: %w", rvErr)
	}
	if _, err := outbox.Insert(ctx, tx, outbox.Event{
		OutboxEventID: id, AggregateType: "ip_asset", AggregateID: a.AssetID, EventType: eventType,
		TenantID: a.TenantID, LegalEntityID: a.LegalEntityID, ActorID: au.ActorID, CorrelationID: au.CorrelationID,
		Payload: events.Canonical(events.NewIPEvent(id, eventType, a.AssetID, a.TenantID, a.LegalEntityID, au.ActorID, au.CorrelationID,
			map[string]interface{}{"asset": a, "detail": detail}).WithRowVersion(rv)),
	}); err != nil {
		return fmt.Errorf("emit %s: %w", eventType, err)
	}
	return nil
}

// requireExecutedContract confirms a contract of this entity exists and has been executed. An instrument that was
// only drafted, reviewed or approved is not an executed instrument.
func requireExecutedContract(ctx context.Context, tx pgx.Tx, a *domain.IPAsset, contractID string) error {
	var executed bool
	err := tx.QueryRow(ctx, `SELECT executed_at IS NOT NULL FROM contracts WHERE contract_id = $1 AND tenant_id = $2 AND legal_entity_id = $3`,
		contractID, a.TenantID, a.LegalEntityID).Scan(&executed)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.ErrContractNotFound
	}
	if err != nil {
		return err
	}
	if !executed {
		return domain.ErrIPInstrumentNotExecuted
	}
	return nil
}

// insertSourceEvidence records the office document an application or registration rests on, unverified, in the
// transaction of the change itself.
func insertSourceEvidence(ctx context.Context, tx pgx.Tx, a *domain.IPAsset, ref, description string, au Audit) error {
	_, err := tx.Exec(ctx, `INSERT INTO ip_evidence (evidence_id, tenant_id, asset_id, document_ref, description, added_by) VALUES ($1,$2,$3,$4,$5,$6)`,
		"ipe-"+uuid.NewString(), a.TenantID, a.AssetID, ref, description, au.ActorID)
	return err
}

func (s *PgStore) CreateIPAsset(ctx context.Context, a *domain.IPAsset, au Audit) error {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	// An application or a registration is recorded against the office's own document, never on a bare number.
	if (a.ApplicationNo != "" || a.RegistrationNo != "") && strings.TrimSpace(a.SourceEvidenceRef) == "" {
		return domain.ErrIPEvidenceRequired
	}
	a.AssetID, a.TenantID = "ipa-"+uuid.NewString(), middleware.GetTenantID(ctx)
	if _, err := tx.Exec(ctx, `INSERT INTO ip_assets (asset_id, tenant_id, legal_entity_id, ip_type, title, description, jurisdiction, status,
		application_no, filed_on, registration_no, registered_on, expires_on, created_by)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,NULLIF($9,''),NULLIF($10,'')::date,NULLIF($11,''),NULLIF($12,'')::date,NULLIF($13,'')::date,$14)`,
		a.AssetID, a.TenantID, a.LegalEntityID, string(a.IPType), a.Title, a.Description, a.Jurisdiction, string(a.Status),
		a.ApplicationNo, a.FiledOn, a.RegistrationNo, a.RegisteredOn, a.ExpiresOn, au.ActorID); err != nil {
		return fmt.Errorf("insert ip asset: %w", err)
	}
	if strings.TrimSpace(a.SourceEvidenceRef) != "" {
		if err := insertSourceEvidence(ctx, tx, a, strings.TrimSpace(a.SourceEvidenceRef), "Office document recorded with the application or registration", au); err != nil {
			return err
		}
	}
	got, err := reloadIPAsset(ctx, tx, a, todayUTC())
	if err != nil {
		return err
	}
	if err := ipEmit(ctx, tx, got, "ip.asset_added", au, map[string]interface{}{"ip_type": got.IPType, "status": got.Status}); err != nil {
		return err
	}
	if err := s.scheduleOnCreationTx(ctx, tx, got, au); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return err
	}
	*a = *got
	return nil
}

func (s *PgStore) GetIPAsset(ctx context.Context, id, today string) (*domain.IPAsset, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	a, err := scanIPAsset(tx.QueryRow(ctx, `SELECT `+ipAssetColumns+` FROM ip_assets WHERE asset_id = $1 AND tenant_id = $2`,
		id, middleware.GetTenantID(ctx)), today)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, domain.ErrIPAssetNotFound
	}
	return a, err
}

func (s *PgStore) GetIPAssetDetail(ctx context.Context, id, today string) (*domain.IPAssetDetail, error) {
	a, err := s.GetIPAsset(ctx, id, today)
	if err != nil {
		return nil, err
	}
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	d := &domain.IPAssetDetail{IPAsset: *a}
	err = tx.QueryRow(ctx, `SELECT
		(SELECT count(*) FROM ip_asset_deadlines WHERE asset_id = $1 AND tenant_id = $2 AND status = 'OPEN'),
		(SELECT count(*) FROM ip_asset_deadlines WHERE asset_id = $1 AND tenant_id = $2 AND status = 'OPEN' AND due_date < $3::date),
		(SELECT count(*) FROM ip_licences WHERE asset_id = $1 AND tenant_id = $2 AND starts_on <= $3::date
		    AND (ends_on IS NULL OR ends_on >= $3::date) AND (terminated_on IS NULL OR terminated_on > $3::date)),
		(SELECT count(*) FROM ip_evidence WHERE asset_id = $1 AND tenant_id = $2),
		(SELECT count(*) FROM ip_ownership WHERE asset_id = $1 AND tenant_id = $2),
		(SELECT count(*) FROM ip_asset_classes WHERE asset_id = $1 AND tenant_id = $2 AND status = 'ACTIVE'),
		(SELECT count(*) FROM ip_asset_territories WHERE asset_id = $1 AND tenant_id = $2),
		(SELECT count(*) FROM ip_encumbrances WHERE asset_id = $1 AND tenant_id = $2 AND status = 'ACTIVE')`, id, middleware.GetTenantID(ctx), today).
		Scan(&d.OpenDeadlines, &d.OverdueDeadlines, &d.ActiveLicences, &d.EvidenceLinks, &d.OwnershipChanges, &d.ActiveClasses, &d.Territories, &d.ActiveEncumbrances)
	if err != nil {
		return nil, err
	}
	owners, err := listOwnership(ctx, tx, id, d.TenantID)
	if err != nil {
		return nil, err
	}
	co := domain.CurrentOwner(a, owners)
	d.CurrentOwner = &co
	return d, nil
}

func (s *PgStore) ListIPAssets(ctx context.Context, f IPFilter) ([]domain.IPAsset, error) {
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
	rows, err := tx.Query(ctx, `SELECT `+ipAssetColumns+` FROM ip_assets
		WHERE tenant_id = $1 AND legal_entity_id = $2 AND ($3 = '' OR ip_type = $3) AND ($4 = '' OR jurisdiction = $4)
		  AND ($5 = '' OR ($5 = 'EXPIRED' AND (status = 'EXPIRED' OR (status = 'REGISTERED' AND expires_on < $6::date)))
		              OR ($5 <> 'EXPIRED' AND status = $5 AND NOT ($5 = 'REGISTERED' AND expires_on < $6::date)))
		  AND ($7 = 0 OR (status = 'REGISTERED' AND expires_on BETWEEN $6::date AND $6::date + $7))
		ORDER BY expires_on NULLS LAST, created_at DESC, asset_id LIMIT $8 OFFSET $9`,
		middleware.GetTenantID(ctx), f.LegalEntityID, f.IPType, f.Jurisdiction, f.Status, f.Today, f.ExpiringWithinDays, f.Limit, f.Offset)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []domain.IPAsset{}
	for rows.Next() {
		a, err := scanIPAsset(rows, f.Today)
		if err != nil {
			return nil, err
		}
		out = append(out, *a)
	}
	return out, rows.Err()
}

func (s *PgStore) RecordIPRegistration(ctx context.Context, id string, r domain.RecordRegistrationRequest, today string, au Audit) (*domain.IPAsset, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	a, err := lockIPAsset(ctx, tx, id, today)
	if err != nil {
		return nil, err
	}
	if a.Status != domain.IPPending && a.Status != domain.IPUnregistered {
		return nil, domain.ErrIPAssetWrongStatus
	}
	if strings.TrimSpace(r.EvidenceRef) == "" {
		return nil, domain.ErrIPEvidenceRequired
	}
	if err := insertSourceEvidence(ctx, tx, a, strings.TrimSpace(r.EvidenceRef), "Registration document recorded with the registration", au); err != nil {
		return nil, err
	}
	if _, err := tx.Exec(ctx, `UPDATE ip_assets SET status = 'REGISTERED', registration_no = $3, registered_on = $4::date,
		expires_on = NULLIF($5,'')::date, updated_at = now() WHERE asset_id = $1 AND tenant_id = $2`,
		id, a.TenantID, r.RegistrationNo, r.RegisteredOn, r.ExpiresOn); err != nil {
		return nil, err
	}
	got, err := reloadIPAsset(ctx, tx, a, today)
	if err != nil {
		return nil, err
	}
	if err := ipEmit(ctx, tx, got, "ip.registered", au, map[string]interface{}{"from": a.Status, "registration_no": r.RegistrationNo,
		"registered_on": r.RegisteredOn, "expires_on": r.ExpiresOn, "evidence_ref": r.EvidenceRef}); err != nil {
		return nil, err
	}
	return got, tx.Commit(ctx)
}

const ipDeadlineColumns = `deadline_id, asset_id, kind, title, TO_CHAR(due_date,'YYYY-MM-DD'), basis, status,
	COALESCE(TO_CHAR(completed_on,'YYYY-MM-DD'),''), COALESCE(completed_by,''), COALESCE(evidence_ref,''), created_by, created_at`

func scanIPDeadline(r pgx.Row, today string) (*domain.IPDeadline, error) {
	var d domain.IPDeadline
	if err := r.Scan(&d.DeadlineID, &d.AssetID, &d.Kind, &d.Title, &d.DueDate, &d.Basis, &d.Status, &d.CompletedOn,
		&d.CompletedBy, &d.EvidenceRef, &d.CreatedBy, &d.CreatedAt); err != nil {
		return nil, err
	}
	d.Derive(today)
	return &d, nil
}

func (s *PgStore) AddIPDeadline(ctx context.Context, id string, r domain.AddIPDeadlineRequest, au Audit) (*domain.IPDeadline, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	a, err := lockIPAsset(ctx, tx, id, todayUTC())
	if err != nil {
		return nil, err
	}
	if a.Status.Final() {
		return nil, domain.ErrIPAssetWrongStatus
	}
	did := "ipd-" + uuid.NewString()
	if _, err := tx.Exec(ctx, `INSERT INTO ip_asset_deadlines (deadline_id, tenant_id, asset_id, kind, title, due_date, basis, created_by)
		VALUES ($1,$2,$3,$4,$5,$6::date,$7,$8)`, did, a.TenantID, id, r.Kind, r.Title, r.DueDate, r.Basis, au.ActorID); err != nil {
		return nil, err
	}
	d, err := scanIPDeadline(tx.QueryRow(ctx, `SELECT `+ipDeadlineColumns+` FROM ip_asset_deadlines WHERE deadline_id = $1 AND tenant_id = $2`, did, a.TenantID), todayUTC())
	if err != nil {
		return nil, err
	}
	if err := ipEmit(ctx, tx, a, "ip.deadline_added", au, map[string]interface{}{"deadline_id": did, "kind": r.Kind, "due_date": r.DueDate, "basis": r.Basis}); err != nil {
		return nil, err
	}
	return d, tx.Commit(ctx)
}

// CompleteIPDeadline completes a deadline with its evidence. Completing a RENEWAL moves the asset's expiry date
// to NewExpiresOn in the same transaction; the date it replaced is kept in the history.
func (s *PgStore) CompleteIPDeadline(ctx context.Context, id, deadlineID string, r domain.CompleteIPDeadlineRequest, today string, au Audit) (*domain.IPDeadline, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	a, err := lockIPAsset(ctx, tx, id, today)
	if err != nil {
		return nil, err
	}
	d, err := scanIPDeadline(tx.QueryRow(ctx, `SELECT `+ipDeadlineColumns+` FROM ip_asset_deadlines
		WHERE deadline_id = $1 AND asset_id = $2 AND tenant_id = $3 FOR UPDATE`, deadlineID, id, a.TenantID), today)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, domain.ErrIPDeadlineNotFound
	}
	if err != nil {
		return nil, err
	}
	if d.Status == "COMPLETED" {
		return nil, domain.ErrIPDeadlineCompleted
	}
	if a.Status.Final() {
		return nil, domain.ErrIPAssetWrongStatus
	}
	detail := map[string]interface{}{"deadline_id": deadlineID, "kind": d.Kind, "completed_on": r.CompletedOn, "evidence_ref": r.EvidenceRef}
	if d.Kind == "RENEWAL" {
		switch {
		case r.NewExpiresOn == "":
			return nil, domain.ErrIPRenewalNeedsExpiry
		case a.Status != domain.IPRegistered:
			return nil, domain.ErrIPAssetWrongStatus
		case a.ExpiresOn != "" && r.NewExpiresOn <= a.ExpiresOn:
			return nil, domain.ErrIPExpiryNotExtended
		}
		if _, err := tx.Exec(ctx, `UPDATE ip_assets SET expires_on = $3::date, updated_at = now() WHERE asset_id = $1 AND tenant_id = $2`,
			id, a.TenantID, r.NewExpiresOn); err != nil {
			return nil, err
		}
		detail["previous_expires_on"], detail["new_expires_on"] = a.ExpiresOn, r.NewExpiresOn
	}
	if _, err := tx.Exec(ctx, `UPDATE ip_asset_deadlines SET status = 'COMPLETED', completed_on = $4::date, completed_by = $5, evidence_ref = $6
		WHERE deadline_id = $1 AND asset_id = $2 AND tenant_id = $3`, deadlineID, id, a.TenantID, r.CompletedOn, au.ActorID, r.EvidenceRef); err != nil {
		return nil, err
	}
	done, err := scanIPDeadline(tx.QueryRow(ctx, `SELECT `+ipDeadlineColumns+` FROM ip_asset_deadlines WHERE deadline_id = $1 AND tenant_id = $2`, deadlineID, a.TenantID), today)
	if err != nil {
		return nil, err
	}
	if err := ipEmit(ctx, tx, a, "ip.deadline_completed", au, detail); err != nil {
		return nil, err
	}
	return done, tx.Commit(ctx)
}

func (s *PgStore) ListIPDeadlines(ctx context.Context, id, today string) ([]domain.IPDeadline, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	rows, err := tx.Query(ctx, `SELECT `+ipDeadlineColumns+` FROM ip_asset_deadlines WHERE asset_id = $1 AND tenant_id = $2
		ORDER BY due_date, deadline_id`, id, middleware.GetTenantID(ctx))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []domain.IPDeadline{}
	for rows.Next() {
		d, err := scanIPDeadline(rows, today)
		if err != nil {
			return nil, err
		}
		out = append(out, *d)
	}
	return out, rows.Err()
}

func (s *PgStore) ListRegisterDeadlines(ctx context.Context, legalEntityID, today string, withinDays int) ([]domain.IPDeadline, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	rows, err := tx.Query(ctx, `SELECT d.deadline_id, d.asset_id, d.kind, d.title, TO_CHAR(d.due_date,'YYYY-MM-DD'), d.basis, d.status,
		COALESCE(TO_CHAR(d.completed_on,'YYYY-MM-DD'),''), COALESCE(d.completed_by,''), COALESCE(d.evidence_ref,''), d.created_by, d.created_at, a.title
		FROM ip_asset_deadlines d JOIN ip_assets a ON a.asset_id = d.asset_id AND a.tenant_id = d.tenant_id
		WHERE d.tenant_id = $1 AND a.legal_entity_id = $2 AND d.status = 'OPEN' AND a.status NOT IN ('ABANDONED','ASSIGNED_OUT','EXPIRED','CANCELLED')
		  AND ($4 = 0 OR d.due_date <= $3::date + $4)
		ORDER BY d.due_date, d.deadline_id`, middleware.GetTenantID(ctx), legalEntityID, today, withinDays)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []domain.IPDeadline{}
	for rows.Next() {
		var d domain.IPDeadline
		if err := rows.Scan(&d.DeadlineID, &d.AssetID, &d.Kind, &d.Title, &d.DueDate, &d.Basis, &d.Status, &d.CompletedOn,
			&d.CompletedBy, &d.EvidenceRef, &d.CreatedBy, &d.CreatedAt, &d.AssetTitle); err != nil {
			return nil, err
		}
		d.Derive(today)
		out = append(out, d)
	}
	return out, rows.Err()
}

const ipLicenceColumns = `licence_id, asset_id, direction, counterparty_name, COALESCE(contract_id,''), territory, field_of_use, exclusive,
	TO_CHAR(starts_on,'YYYY-MM-DD'), COALESCE(TO_CHAR(ends_on,'YYYY-MM-DD'),''), COALESCE(TO_CHAR(terminated_on,'YYYY-MM-DD'),''),
	COALESCE(terminated_by,''), COALESCE(termination_reason,''), created_by, created_at`

func scanIPLicence(r pgx.Row, today string) (*domain.IPLicence, error) {
	var l domain.IPLicence
	if err := r.Scan(&l.LicenceID, &l.AssetID, &l.Direction, &l.CounterpartyName, &l.ContractID, &l.Territory, &l.FieldOfUse, &l.Exclusive,
		&l.StartsOn, &l.EndsOn, &l.TerminatedOn, &l.TerminatedBy, &l.TerminationReason, &l.CreatedBy, &l.CreatedAt); err != nil {
		return nil, err
	}
	l.Derive(today)
	return &l, nil
}

func (s *PgStore) AddIPLicence(ctx context.Context, id string, r domain.AddLicenceRequest, today string, au Audit) (*domain.IPLicence, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	a, err := lockIPAsset(ctx, tx, id, today)
	if err != nil {
		return nil, err
	}
	if a.Status.Final() {
		return nil, domain.ErrIPAssetWrongStatus
	}
	// A licence that names a contract names an executed one. A licence with no contract is allowed: the spec says
	// "where applicable".
	if r.ContractID != "" {
		if err := requireExecutedContract(ctx, tx, a, r.ContractID); err != nil {
			return nil, err
		}
	}
	if err := r.CheckAgainstAssetExpiry(a.ExpiresOn); err != nil {
		return nil, err
	}
	nl := domain.IPLicence{StartsOn: r.StartsOn, EndsOn: r.EndsOn, Exclusive: r.Exclusive}
	if r.Direction == "OUT" {
		// An exclusive outbound licence excludes every other outbound licence for the territory over the same period.
		others, err := queryIPLicences(ctx, tx, `SELECT `+ipLicenceColumns+` FROM ip_licences WHERE asset_id = $1 AND tenant_id = $2
			AND direction = 'OUT' AND lower(territory) = lower($3)`, today, id, a.TenantID, r.Territory)
		if err != nil {
			return nil, err
		}
		for _, o := range others {
			if (nl.Exclusive || o.Exclusive) && nl.Overlaps(o) {
				return nil, domain.ErrIPExclusiveConflict
			}
		}
	}
	lid := "ipl-" + uuid.NewString()
	if _, err := tx.Exec(ctx, `INSERT INTO ip_licences (licence_id, tenant_id, asset_id, direction, counterparty_name, contract_id, territory,
		field_of_use, exclusive, starts_on, ends_on, created_by)
		VALUES ($1,$2,$3,$4,$5,NULLIF($6,''),$7,$8,$9,$10::date,NULLIF($11,'')::date,$12)`,
		lid, a.TenantID, id, r.Direction, r.CounterpartyName, r.ContractID, r.Territory, r.FieldOfUse, r.Exclusive, r.StartsOn, r.EndsOn, au.ActorID); err != nil {
		return nil, err
	}
	l, err := scanIPLicence(tx.QueryRow(ctx, `SELECT `+ipLicenceColumns+` FROM ip_licences WHERE licence_id = $1 AND tenant_id = $2`, lid, a.TenantID), today)
	if err != nil {
		return nil, err
	}
	if err := ipEmit(ctx, tx, a, "ip.licence_added", au, map[string]interface{}{"licence_id": lid, "direction": r.Direction,
		"counterparty_name": r.CounterpartyName, "territory": r.Territory, "exclusive": r.Exclusive}); err != nil {
		return nil, err
	}
	return l, tx.Commit(ctx)
}

func queryIPLicences(ctx context.Context, tx pgx.Tx, sql, today string, args ...interface{}) ([]domain.IPLicence, error) {
	rows, err := tx.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []domain.IPLicence{}
	for rows.Next() {
		l, err := scanIPLicence(rows, today)
		if err != nil {
			return nil, err
		}
		out = append(out, *l)
	}
	return out, rows.Err()
}

func (s *PgStore) TerminateIPLicence(ctx context.Context, id, licenceID string, r domain.TerminateLicenceRequest, today string, au Audit) (*domain.IPLicence, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	a, err := lockIPAsset(ctx, tx, id, today)
	if err != nil {
		return nil, err
	}
	l, err := scanIPLicence(tx.QueryRow(ctx, `SELECT `+ipLicenceColumns+` FROM ip_licences WHERE licence_id = $1 AND asset_id = $2 AND tenant_id = $3 FOR UPDATE`,
		licenceID, id, a.TenantID), today)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, domain.ErrIPLicenceNotFound
	}
	if err != nil {
		return nil, err
	}
	if l.TerminatedOn != "" {
		return nil, domain.ErrIPLicenceTerminated
	}
	if r.TerminatedOn < l.StartsOn {
		return nil, fmt.Errorf("terminated_on cannot be before the licence starts (%s)", l.StartsOn)
	}
	if _, err := tx.Exec(ctx, `UPDATE ip_licences SET terminated_on = $4::date, terminated_by = $5, termination_reason = $6
		WHERE licence_id = $1 AND asset_id = $2 AND tenant_id = $3`, licenceID, id, a.TenantID, r.TerminatedOn, au.ActorID, r.Reason); err != nil {
		return nil, err
	}
	got, err := scanIPLicence(tx.QueryRow(ctx, `SELECT `+ipLicenceColumns+` FROM ip_licences WHERE licence_id = $1 AND tenant_id = $2`, licenceID, a.TenantID), today)
	if err != nil {
		return nil, err
	}
	if err := ipEmit(ctx, tx, a, "ip.licence_terminated", au, map[string]interface{}{"licence_id": licenceID, "terminated_on": r.TerminatedOn, "reason": r.Reason}); err != nil {
		return nil, err
	}
	return got, tx.Commit(ctx)
}

func (s *PgStore) ListIPLicences(ctx context.Context, id, today string) ([]domain.IPLicence, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	return queryIPLicences(ctx, tx, `SELECT `+ipLicenceColumns+` FROM ip_licences WHERE asset_id = $1 AND tenant_id = $2 ORDER BY starts_on, licence_id`,
		today, id, middleware.GetTenantID(ctx))
}

func (s *PgStore) AssignIPAsset(ctx context.Context, id string, r domain.AssignIPAssetRequest, today string, au Audit) (*domain.IPAsset, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	a, err := lockIPAsset(ctx, tx, id, today)
	if err != nil {
		return nil, err
	}
	if a.Status.Final() {
		return nil, domain.ErrIPAssetWrongStatus
	}
	// The assignment needs its executed instrument (spec T35).
	if err := requireExecutedContract(ctx, tx, a, r.ContractID); err != nil {
		return nil, err
	}
	if err := requireNoActiveEncumbrance(ctx, tx, a); err != nil {
		return nil, err
	}
	var live int
	_ = tx.QueryRow(ctx, `SELECT count(*) FROM ip_licences WHERE asset_id = $1 AND tenant_id = $2 AND terminated_on IS NULL
		AND (ends_on IS NULL OR ends_on >= $3::date)`, id, a.TenantID, today).Scan(&live)
	if _, err := tx.Exec(ctx, `UPDATE ip_assets SET status = 'ASSIGNED_OUT', assignee = $3, assigned_on = $4::date, assignment_ref = $5, assignment_contract_id = $6, updated_at = now()
		WHERE asset_id = $1 AND tenant_id = $2`, id, a.TenantID, r.Assignee, r.AssignedOn, r.AssignmentRef, r.ContractID); err != nil {
		return nil, err
	}
	// The assignment is also an ownership change: the history shows the assignee as owner from that day.
	if err := appendAssignmentOwnership(ctx, tx, a, r, au); err != nil {
		return nil, err
	}
	got, err := reloadIPAsset(ctx, tx, a, today)
	if err != nil {
		return nil, err
	}
	// Licences are left as they are: they may run with the asset. The count is recorded so it is not a surprise.
	if err := ipEmit(ctx, tx, got, "ip.assigned_out", au, map[string]interface{}{"from": a.Status, "assignee": r.Assignee,
		"assigned_on": r.AssignedOn, "assignment_ref": r.AssignmentRef, "contract_id": r.ContractID, "licences_not_ended": live}); err != nil {
		return nil, err
	}
	return got, tx.Commit(ctx)
}

// RecordIPExpiry records that the office treats a registered right as expired. Only a registered right can expire,
// and it needs the office's evidence: the date passing is reported, but it is not the office's decision.
func (s *PgStore) RecordIPExpiry(ctx context.Context, id string, r domain.RecordIPExpiryRequest, today string, au Audit) (*domain.IPAsset, error) {
	return s.endByOffice(ctx, id, today, au, domain.IPExpired, "ip.expired", []domain.IPStatus{domain.IPRegistered}, r.ExpiredOn, r.Reason, r.EvidenceRef,
		"Office evidence recorded with the expiry")
}

// CancelIPRight records that the office cancelled or invalidated a right. The platform does not decide that.
func (s *PgStore) CancelIPRight(ctx context.Context, id string, r domain.CancelIPRightRequest, today string, au Audit) (*domain.IPAsset, error) {
	return s.endByOffice(ctx, id, today, au, domain.IPCancelled, "ip.cancelled", []domain.IPStatus{domain.IPRegistered, domain.IPPending}, r.CancelledOn, r.Reason, r.EvidenceRef,
		"Office evidence recorded with the cancellation")
}

func (s *PgStore) endByOffice(ctx context.Context, id, today string, au Audit, to domain.IPStatus, event string, from []domain.IPStatus,
	on, reason, evidenceRef, evidenceNote string) (*domain.IPAsset, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	a, err := lockIPAsset(ctx, tx, id, today)
	if err != nil {
		return nil, err
	}
	ok := false
	for _, f := range from {
		ok = ok || a.Status == f
	}
	if !ok {
		return nil, domain.ErrIPAssetWrongStatus
	}
	if strings.TrimSpace(evidenceRef) == "" {
		return nil, domain.ErrIPEvidenceRequired
	}
	if err := insertSourceEvidence(ctx, tx, a, strings.TrimSpace(evidenceRef), evidenceNote, au); err != nil {
		return nil, err
	}
	if _, err := tx.Exec(ctx, `UPDATE ip_assets SET status = $3, office_ended_on = $4::date, office_end_reason = $5, updated_at = now()
		WHERE asset_id = $1 AND tenant_id = $2`, id, a.TenantID, string(to), on, reason); err != nil {
		return nil, err
	}
	got, err := reloadIPAsset(ctx, tx, a, today)
	if err != nil {
		return nil, err
	}
	if err := ipEmit(ctx, tx, got, event, au, map[string]interface{}{"from": a.Status, "on": on, "reason": reason, "evidence_ref": evidenceRef,
		"stored_expires_on": a.ExpiresOn}); err != nil {
		return nil, err
	}
	return got, tx.Commit(ctx)
}

func (s *PgStore) AbandonIPAsset(ctx context.Context, id string, r domain.AbandonIPAssetRequest, today string, au Audit) (*domain.IPAsset, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	a, err := lockIPAsset(ctx, tx, id, today)
	if err != nil {
		return nil, err
	}
	if a.Status.Final() {
		return nil, domain.ErrIPAssetWrongStatus
	}
	if err := requireNoActiveEncumbrance(ctx, tx, a); err != nil {
		return nil, err
	}
	if _, err := tx.Exec(ctx, `UPDATE ip_assets SET status = 'ABANDONED', abandoned_on = $3::date, abandon_reason = $4, updated_at = now()
		WHERE asset_id = $1 AND tenant_id = $2`, id, a.TenantID, r.AbandonedOn, r.Reason); err != nil {
		return nil, err
	}
	got, err := reloadIPAsset(ctx, tx, a, today)
	if err != nil {
		return nil, err
	}
	if err := ipEmit(ctx, tx, got, "ip.abandoned", au, map[string]interface{}{"from": a.Status, "abandoned_on": r.AbandonedOn, "reason": r.Reason}); err != nil {
		return nil, err
	}
	return got, tx.Commit(ctx)
}

func (s *PgStore) AddIPEvidence(ctx context.Context, id string, r domain.AddIPEvidenceRequest, au Audit) (*domain.IPEvidence, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	a, err := lockIPAsset(ctx, tx, id, todayUTC())
	if err != nil {
		return nil, err
	}
	e := &domain.IPEvidence{EvidenceID: "ipe-" + uuid.NewString(), AssetID: id, DocumentRef: r.DocumentRef, Description: r.Description, AddedBy: au.ActorID}
	if err := tx.QueryRow(ctx, `INSERT INTO ip_evidence (evidence_id, tenant_id, asset_id, document_ref, description, added_by)
		VALUES ($1,$2,$3,$4,$5,$6) RETURNING added_at`, e.EvidenceID, a.TenantID, id, e.DocumentRef, e.Description, au.ActorID).Scan(&e.AddedAt); err != nil {
		return nil, err
	}
	if err := ipEmit(ctx, tx, a, "ip.evidence_linked", au, map[string]interface{}{"evidence_id": e.EvidenceID, "document_ref": e.DocumentRef}); err != nil {
		return nil, err
	}
	return e, tx.Commit(ctx)
}

func (s *PgStore) ListIPEvidence(ctx context.Context, id string) ([]domain.IPEvidence, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	rows, err := tx.Query(ctx, `SELECT evidence_id, asset_id, document_ref, description, added_by, added_at FROM ip_evidence
		WHERE asset_id = $1 AND tenant_id = $2 ORDER BY added_at, evidence_id`, id, middleware.GetTenantID(ctx))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []domain.IPEvidence{}
	for rows.Next() {
		var e domain.IPEvidence
		if err := rows.Scan(&e.EvidenceID, &e.AssetID, &e.DocumentRef, &e.Description, &e.AddedBy, &e.AddedAt); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

func (s *PgStore) ListIPEvents(ctx context.Context, id string) ([]domain.IPEvent, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	rows, err := tx.Query(ctx, `SELECT event_id, asset_id, event_type, actor_id, detail, occurred_at FROM ip_events
		WHERE asset_id = $1 AND tenant_id = $2 ORDER BY occurred_at, event_id`, id, middleware.GetTenantID(ctx))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []domain.IPEvent{}
	for rows.Next() {
		var e domain.IPEvent
		var detail []byte
		if err := rows.Scan(&e.EventID, &e.AssetID, &e.EventType, &e.ActorID, &detail, &e.OccurredAt); err != nil {
			return nil, err
		}
		_ = json.Unmarshal(detail, &e.Detail)
		out = append(out, e)
	}
	return out, rows.Err()
}

// scheduleOnCreationTx gives a new asset its review schedule in the same transaction when a review policy or a certified pack
// record already covers it (CTO Q5(d)). An asset nothing covers yet is left to the sweep, which gives it the labelled
// internal default; a failure here fails the creation, so no asset exists without the schedule or work item it is owed.
func (s *PgStore) scheduleOnCreationTx(ctx context.Context, tx pgx.Tx, a *domain.IPAsset, au Audit) error {
	if a.Status.Final() {
		return nil
	}
	in, err := loadScheduleInputsTx(ctx, tx, a.AssetID)
	if err != nil {
		return err
	}
	today := todayUTC()
	pol, pack := in.resolve(a, today)
	if pol == nil && pack.Status == domain.PackRequirementUnknown {
		return nil
	}
	_, err = s.recomputeTx(ctx, tx, a, today, au, recomputeOpts{kind: domain.ChangeAutoRecompute, reason: "automatic review schedule at asset creation"})
	return err
}
