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

// CorporateRecordStore is the persistence for LEG-01.
type CorporateRecordStore interface {
	CreateRecord(ctx context.Context, rec *domain.CorporateRecord) error
	GetRecord(ctx context.Context, id string) (*domain.CorporateRecord, error)
	ListRecordBook(ctx context.Context, f domain.RecordFilter, limit, offset int) ([]domain.CorporateRecord, error)
	// GetAsOfRecord returns the records in force on a date. basis is "effective" (by legal effective dates) or
	// "recorded" (by when the book was updated).
	GetAsOfRecord(ctx context.Context, legalEntityID, recordType, seriesKey, asOf, basis string) ([]domain.CorporateRecord, error)
	ApproveRecord(ctx context.Context, id, principalID string) (*domain.CorporateRecord, error)
	RecordFilingSubmission(ctx context.Context, id, principalID string, req domain.FileRecordRequest) (*domain.RecordFiling, error)
	LinkRegistryAcknowledgement(ctx context.Context, id, principalID string, req domain.AcknowledgeRecordRequest) (*domain.RecordFiling, error)
	MakeEffective(ctx context.Context, id, principalID, effectiveFrom string) (*domain.CorporateRecord, error)
	SupersedeRecord(ctx context.Context, id, principalID string, req domain.SupersedeRecordRequest) (*domain.CorporateRecord, error)
	WithdrawRecord(ctx context.Context, id, principalID, reason string) (*domain.CorporateRecord, error)
	ArchiveRecord(ctx context.Context, id, principalID string) (*domain.CorporateRecord, error)
	GetRecordDetail(ctx context.Context, id string) (*domain.RecordDetail, error)
	ListFilingHistory(ctx context.Context, id string) ([]domain.RecordFiling, error)
	// RecordCheck appends the result of a check run against the record (append-only).
	RecordCheck(ctx context.Context, c *domain.RecordCheck) error
	ListChecks(ctx context.Context, id string) ([]domain.RecordCheck, error)
}

var _ CorporateRecordStore = (*PgStore)(nil)

// latestCheck is the scalar subquery for the latest recorded check of one kind on the record being selected ('{}' when
// none has been made). Every record read uses it, so the document and legal-hold markers are always what was last
// recorded, never an assumption. Every query of corporate_records that selects recordColumns must not alias the table.
func latestCheck(kind string) string {
	return `COALESCE((SELECT jsonb_build_object('result', k.result, 'reason', k.reason, 'checked_at', k.checked_at)
		FROM corporate_record_checks k WHERE k.record_id = corporate_records.record_id AND k.tenant_id = corporate_records.tenant_id
		  AND k.check_kind = '` + kind + `' ORDER BY k.checked_at DESC, k.check_id DESC LIMIT 1), '{}'::jsonb)`
}

var recordColumns = `record_id, tenant_id, legal_entity_id, record_type, series_key, title, particulars,
	COALESCE(document_ref,''), COALESCE(digest_sha256,''), COALESCE(parent_record_id,''), COALESCE(resolution_id,''),
	filing_required, status, COALESCE(TO_CHAR(effective_from,'YYYY-MM-DD'),''), COALESCE(TO_CHAR(effective_to,'YYYY-MM-DD'),''),
	COALESCE(supersedes_record_id,''), COALESCE(superseded_by_record_id,''), COALESCE(withdrawn_reason,''),
	created_by, COALESCE(approved_by,''), approved_at, effective_recorded_at, superseded_recorded_at, created_at, updated_at, row_version,
	` + latestCheck(domain.CheckDocument) + `, ` + latestCheck(domain.CheckLegalHold)

func scanRecord(r rowScanner) (*domain.CorporateRecord, error) {
	var c domain.CorporateRecord
	var typ, status string
	var particulars, docCheck, holdCheck []byte
	if err := r.Scan(&c.RecordID, &c.TenantID, &c.LegalEntityID, &typ, &c.SeriesKey, &c.Title, &particulars,
		&c.DocumentRef, &c.DigestSHA256, &c.ParentRecord, &c.ResolutionID, &c.FilingRequired, &status,
		&c.EffectiveFrom, &c.EffectiveTo, &c.Supersedes, &c.SupersededBy, &c.WithdrawnReason, &c.CreatedBy,
		&c.ApprovedBy, &c.ApprovedAt, &c.EffectiveRecordedAt, &c.SupersededRecordedAt, &c.CreatedAt, &c.UpdatedAt, &c.RowVersion,
		&docCheck, &holdCheck); err != nil {
		return nil, err
	}
	c.RecordType, c.Status = domain.RecordType(typ), domain.RecordStatus(status)
	if len(particulars) > 0 {
		_ = json.Unmarshal(particulars, &c.Particulars)
	}
	if len(c.Particulars) == 0 {
		c.Particulars = nil
	}
	c.Mark()
	c.ApplyChecks(parseCheck(docCheck), parseCheck(holdCheck))
	return &c, nil
}

// parseCheck reads latestCheck's JSON; nil when no check of that kind has been made.
func parseCheck(b []byte) *domain.CheckSummary {
	var s domain.CheckSummary
	if len(b) == 0 || json.Unmarshal(b, &s) != nil || s.Result == "" {
		return nil
	}
	return &s
}

func lockRecord(ctx context.Context, tx pgx.Tx, id string) (*domain.CorporateRecord, error) {
	c, err := scanRecord(tx.QueryRow(ctx, `SELECT `+recordColumns+` FROM corporate_records
		WHERE record_id = $1 AND tenant_id = $2 FOR UPDATE`, id, middleware.GetTenantID(ctx)))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, domain.ErrRecordNotFound
	}
	return c, err
}

func recordEvent(ctx context.Context, tx pgx.Tx, recordID, eventType, actor string, detail map[string]interface{}) error {
	if detail == nil {
		detail = map[string]interface{}{}
	}
	body, err := json.Marshal(detail)
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `INSERT INTO corporate_record_events (event_id, tenant_id, record_id, event_type, actor_id, detail)
		VALUES ($1,$2,$3,$4,$5,$6)`, "cre-"+uuid.New().String(), middleware.GetTenantID(ctx), recordID, eventType, actor, body)
	return err
}

func (s *PgStore) CreateRecord(ctx context.Context, c *domain.CorporateRecord) error {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	c.RecordID = "crec-" + uuid.New().String()
	c.TenantID = middleware.GetTenantID(ctx)
	if c.SeriesKey == "" {
		c.SeriesKey = c.RecordID
	}
	if c.RecordType == domain.RecordCertificate {
		// A certificate certifies a record of the same legal entity.
		var entity string
		err := tx.QueryRow(ctx, `SELECT legal_entity_id FROM corporate_records WHERE record_id = $1 AND tenant_id = $2`,
			c.ParentRecord, c.TenantID).Scan(&entity)
		if errors.Is(err, pgx.ErrNoRows) || (err == nil && entity != c.LegalEntityID) {
			return domain.ErrRecordNotFound
		}
		if err != nil {
			return err
		}
	}
	particulars, err := json.Marshal(c.Particulars)
	if err != nil {
		return err
	}
	if c.Particulars == nil {
		particulars = []byte(`{}`)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO corporate_records (record_id, tenant_id, legal_entity_id, record_type, series_key,
		title, particulars, document_ref, digest_sha256, parent_record_id, resolution_id, filing_required, created_by)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,NULLIF($9,''),NULLIF($10,''),NULLIF($11,''),$12,$13)`,
		c.RecordID, c.TenantID, c.LegalEntityID, string(c.RecordType), c.SeriesKey, c.Title, particulars,
		c.DocumentRef, c.DigestSHA256, c.ParentRecord, c.ResolutionID, c.FilingRequired, c.CreatedBy); err != nil {
		return fmt.Errorf("insert corporate record: %w", err)
	}
	if err := recordEvent(ctx, tx, c.RecordID, "CREATED", c.CreatedBy, map[string]interface{}{
		"record_type": string(c.RecordType), "series_key": c.SeriesKey, "document_ref": c.DocumentRef}); err != nil {
		return err
	}
	got, err := scanRecord(tx.QueryRow(ctx, `SELECT `+recordColumns+` FROM corporate_records WHERE record_id = $1 AND tenant_id = $2`,
		c.RecordID, c.TenantID))
	if err != nil {
		return err
	}
	if err := s.flushEvents(ctx, tx, got); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return err
	}
	*c = *got
	return nil
}

func (s *PgStore) GetRecord(ctx context.Context, id string) (*domain.CorporateRecord, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	return getRecordTx(ctx, tx, id)
}

// getRecordTx reads one record inside the caller's transaction, so a mutation can announce the state it just wrote.
func getRecordTx(ctx context.Context, tx pgx.Tx, id string) (*domain.CorporateRecord, error) {
	c, err := scanRecord(tx.QueryRow(ctx, `SELECT `+recordColumns+` FROM corporate_records WHERE record_id = $1 AND tenant_id = $2`,
		id, middleware.GetTenantID(ctx)))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, domain.ErrRecordNotFound
	}
	return c, err
}

func (s *PgStore) queryRecords(ctx context.Context, sql string, args ...interface{}) ([]domain.CorporateRecord, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	rows, err := tx.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []domain.CorporateRecord{}
	for rows.Next() {
		c, err := scanRecord(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *c)
	}
	return out, rows.Err()
}

func (s *PgStore) ListRecordBook(ctx context.Context, f domain.RecordFilter, limit, offset int) ([]domain.CorporateRecord, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	if offset < 0 {
		offset = 0
	}
	return s.queryRecords(ctx, `SELECT `+recordColumns+` FROM corporate_records
		WHERE tenant_id = $1 AND legal_entity_id = $2 AND ($3 = '' OR record_type = $3) AND ($4 = '' OR series_key = $4)
		  AND ($5 = '' OR status = $5)
		ORDER BY record_type, series_key, effective_from NULLS LAST, created_at, record_id LIMIT $6 OFFSET $7`,
		middleware.GetTenantID(ctx), f.LegalEntityID, f.RecordType, f.SeriesKey, f.Status, limit, offset)
}

func (s *PgStore) GetAsOfRecord(ctx context.Context, legalEntityID, recordType, seriesKey, asOf, basis string) ([]domain.CorporateRecord, error) {
	if basis == "recorded" {
		// In the book on that day: made effective on or before it and not yet superseded by it.
		return s.queryRecords(ctx, `SELECT `+recordColumns+` FROM corporate_records
			WHERE tenant_id = $1 AND legal_entity_id = $2 AND ($3 = '' OR record_type = $3) AND ($4 = '' OR series_key = $4)
			  AND effective_recorded_at IS NOT NULL AND effective_recorded_at < ($5::date + 1)
			  AND (superseded_recorded_at IS NULL OR superseded_recorded_at >= ($5::date + 1))
			ORDER BY record_type, series_key, effective_from, record_id`,
			middleware.GetTenantID(ctx), legalEntityID, recordType, seriesKey, asOf)
	}
	return s.queryRecords(ctx, `SELECT `+recordColumns+` FROM corporate_records
		WHERE tenant_id = $1 AND legal_entity_id = $2 AND ($3 = '' OR record_type = $3) AND ($4 = '' OR series_key = $4)
		  AND status IN ('EFFECTIVE','SUPERSEDED','ARCHIVED') AND effective_from IS NOT NULL AND effective_from <= $5::date
		  AND (effective_to IS NULL OR effective_to >= $5::date)
		ORDER BY record_type, series_key, effective_from, record_id`,
		middleware.GetTenantID(ctx), legalEntityID, recordType, seriesKey, asOf)
}

func (s *PgStore) ApproveRecord(ctx context.Context, id, principalID string) (*domain.CorporateRecord, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	c, err := lockRecord(ctx, tx, id)
	if err != nil {
		return nil, err
	}
	if err := CheckExpectedVersion(ctx, c.RowVersion); err != nil {
		return nil, err
	}
	if c.Status != domain.RecordDraft {
		return nil, domain.ErrRecordWrongStatus
	}
	// Maker-checker: the maker cannot approve their own record.
	if c.CreatedBy == principalID {
		return nil, domain.ErrSelfApprovalNotAllowed
	}
	if _, err := tx.Exec(ctx, `UPDATE corporate_records SET status = 'APPROVED', approved_by = $3, approved_at = now(), updated_at = now()
		WHERE record_id = $1 AND tenant_id = $2`, id, c.TenantID, principalID); err != nil {
		return nil, err
	}
	if err := recordEvent(ctx, tx, id, "APPROVED", principalID, nil); err != nil {
		return nil, err
	}
	out, err := getRecordTx(ctx, tx, id)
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

func insertFiling(ctx context.Context, tx pgx.Tx, c *domain.CorporateRecord, kind, outcome, ref, on, reason, answers, principalID string) (*domain.RecordFiling, error) {
	f := &domain.RecordFiling{FilingID: "crf-" + uuid.New().String(), RecordID: c.RecordID, Kind: kind, Outcome: outcome,
		RegistryRef: ref, OccurredOn: on, Reason: reason, AnswersFilingID: answers, RecordedBy: principalID}
	err := tx.QueryRow(ctx, `INSERT INTO corporate_record_filings (filing_id, tenant_id, record_id, kind, outcome, registry_ref,
		occurred_on, reason, answers_filing_id, recorded_by) VALUES ($1,$2,$3,$4,$5,NULLIF($6,''),$7::date,NULLIF($8,''),NULLIF($9,''),$10)
		RETURNING recorded_at`, f.FilingID, c.TenantID, c.RecordID, kind, outcome, ref, on, reason, answers, principalID).Scan(&f.RecordedAt)
	return f, err
}

// RecordFilingSubmission records an attempt to file the record. The original attempt is kept whatever happens next:
// a timeout is a PENDING attempt, not a failure, and a rejected record can be filed again as a new attempt.
func (s *PgStore) RecordFilingSubmission(ctx context.Context, id, principalID string, req domain.FileRecordRequest) (*domain.RecordFiling, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	c, err := lockRecord(ctx, tx, id)
	if err != nil {
		return nil, err
	}
	if err := CheckExpectedVersion(ctx, c.RowVersion); err != nil {
		return nil, err
	}
	if !c.FilingRequired {
		return nil, fmt.Errorf("%w: this record is not marked as needing a registry filing", domain.ErrRecordFiling)
	}
	// A record that is FILED already has an attempt out; one that is APPROVED or REJECTED can be filed.
	if c.Status != domain.RecordApproved && c.Status != domain.RecordRejected {
		return nil, domain.ErrRecordWrongStatus
	}
	f, err := insertFiling(ctx, tx, c, domain.FilingSubmission, req.Outcome, req.RegistryRef, req.SubmittedOn, req.Reason, "", principalID)
	if err != nil {
		return nil, err
	}
	if _, err := tx.Exec(ctx, `UPDATE corporate_records SET status = 'FILED', updated_at = now() WHERE record_id = $1 AND tenant_id = $2`,
		id, c.TenantID); err != nil {
		return nil, err
	}
	if err := recordEvent(ctx, tx, id, "FILING_SUBMITTED", principalID, map[string]interface{}{
		"filing_id": f.FilingID, "outcome": f.Outcome, "registry_ref": req.RegistryRef, "submitted_on": req.SubmittedOn}); err != nil {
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

// LinkRegistryAcknowledgement records the registry's answer to the latest submission. Acceptance moves the record
// to ACCEPTED; it does not make it effective, because the legal effective date is separate.
func (s *PgStore) LinkRegistryAcknowledgement(ctx context.Context, id, principalID string, req domain.AcknowledgeRecordRequest) (*domain.RecordFiling, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	c, err := lockRecord(ctx, tx, id)
	if err != nil {
		return nil, err
	}
	if err := CheckExpectedVersion(ctx, c.RowVersion); err != nil {
		return nil, err
	}
	if c.Status != domain.RecordFiled {
		return nil, domain.ErrRecordWrongStatus
	}
	var answers string
	if err := tx.QueryRow(ctx, `SELECT filing_id FROM corporate_record_filings WHERE record_id = $1 AND tenant_id = $2
		AND kind = 'SUBMISSION' ORDER BY recorded_at DESC, filing_id DESC LIMIT 1`, id, c.TenantID).Scan(&answers); err != nil {
		return nil, err
	}
	f, err := insertFiling(ctx, tx, c, domain.FilingAcknowledgement, req.Outcome, req.RegistryRef, req.DecidedOn, req.Reason, answers, principalID)
	if err != nil {
		return nil, err
	}
	next, evType := "ACCEPTED", "FILING_ACCEPTED"
	if req.Outcome == domain.FilingRejected {
		next, evType = "REJECTED", "FILING_REJECTED"
	}
	if _, err := tx.Exec(ctx, `UPDATE corporate_records SET status = $3, updated_at = now() WHERE record_id = $1 AND tenant_id = $2`,
		id, c.TenantID, next); err != nil {
		return nil, err
	}
	if err := recordEvent(ctx, tx, id, evType, principalID, map[string]interface{}{
		"filing_id": f.FilingID, "answers_filing_id": answers, "registry_ref": req.RegistryRef, "decided_on": req.DecidedOn, "reason": req.Reason}); err != nil {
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

// canTakeEffect: a record that needs no filing is ready once approved; one that does is ready once accepted.
func readyToTakeEffect(c *domain.CorporateRecord) bool {
	if c.FilingRequired {
		return c.Status == domain.RecordAccepted
	}
	return c.Status == domain.RecordApproved
}

func serialiseSeries(ctx context.Context, tx pgx.Tx, c *domain.CorporateRecord) error {
	_, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext($1))`, c.TenantID+"/corp-records/"+c.LegalEntityID+"/"+c.SeriesKey)
	return err
}

func (s *PgStore) MakeEffective(ctx context.Context, id, principalID, effectiveFrom string) (*domain.CorporateRecord, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	c, err := lockRecord(ctx, tx, id)
	if err != nil {
		return nil, err
	}
	if err := CheckExpectedVersion(ctx, c.RowVersion); err != nil {
		return nil, err
	}
	if !readyToTakeEffect(c) {
		return nil, domain.ErrRecordWrongStatus
	}
	if c.RecordType.Material() && c.CreatedBy == principalID {
		return nil, domain.ErrSelfApprovalNotAllowed
	}
	if err := serialiseSeries(ctx, tx, c); err != nil {
		return nil, err
	}
	if c.RecordType.Material() {
		var n int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM corporate_records WHERE tenant_id = $1 AND legal_entity_id = $2
			AND series_key = $3 AND status = 'EFFECTIVE'`, c.TenantID, c.LegalEntityID, c.SeriesKey).Scan(&n); err != nil {
			return nil, err
		}
		if n > 0 {
			return nil, domain.ErrRecordSeriesBusy
		}
	}
	if _, err := tx.Exec(ctx, `UPDATE corporate_records SET status = 'EFFECTIVE', effective_from = $3::date,
		effective_recorded_at = now(), updated_at = now() WHERE record_id = $1 AND tenant_id = $2`, id, c.TenantID, effectiveFrom); err != nil {
		return nil, err
	}
	if err := recordEvent(ctx, tx, id, "EFFECTIVE", principalID, map[string]interface{}{"effective_from": effectiveFrom}); err != nil {
		return nil, err
	}
	out, err := getRecordTx(ctx, tx, id)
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

// SupersedeRecord replaces an in-force record with a ready successor of the same series. Both change together, the
// predecessor's range ends the day before the successor starts, and the predecessor is kept.
func (s *PgStore) SupersedeRecord(ctx context.Context, id, principalID string, req domain.SupersedeRecordRequest) (*domain.CorporateRecord, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	old, err := lockRecord(ctx, tx, id)
	if err != nil {
		return nil, err
	}
	if err := CheckExpectedVersion(ctx, old.RowVersion); err != nil {
		return nil, err
	}
	if old.Status != domain.RecordEffective {
		return nil, domain.ErrRecordWrongStatus
	}
	next, err := lockRecord(ctx, tx, req.SuccessorRecordID)
	if err != nil {
		return nil, err
	}
	if next.RecordID == old.RecordID || next.LegalEntityID != old.LegalEntityID || next.RecordType != old.RecordType || next.SeriesKey != old.SeriesKey {
		return nil, domain.ErrRecordSeries
	}
	if !readyToTakeEffect(next) {
		return nil, domain.ErrRecordWrongStatus
	}
	// Maker-checker for a correction to the constitutional record: whoever made the successor cannot put it in force.
	if next.RecordType.Material() && next.CreatedBy == principalID {
		return nil, domain.ErrSelfApprovalNotAllowed
	}
	if err := serialiseSeries(ctx, tx, old); err != nil {
		return nil, err
	}
	from, _ := time.Parse("2006-01-02", req.EffectiveFrom)
	if old.EffectiveFrom == "" || req.EffectiveFrom <= old.EffectiveFrom {
		return nil, domain.ErrRecordDate
	}
	end := from.AddDate(0, 0, -1).Format("2006-01-02")
	if _, err := tx.Exec(ctx, `UPDATE corporate_records SET status = 'SUPERSEDED', effective_to = $3::date,
		superseded_by_record_id = $4, superseded_recorded_at = now(), updated_at = now() WHERE record_id = $1 AND tenant_id = $2`,
		old.RecordID, old.TenantID, end, next.RecordID); err != nil {
		return nil, err
	}
	if _, err := tx.Exec(ctx, `UPDATE corporate_records SET status = 'EFFECTIVE', effective_from = $3::date, effective_recorded_at = now(),
		supersedes_record_id = $4, updated_at = now() WHERE record_id = $1 AND tenant_id = $2`,
		next.RecordID, next.TenantID, req.EffectiveFrom, old.RecordID); err != nil {
		return nil, err
	}
	detail := map[string]interface{}{"successor_record_id": next.RecordID, "effective_from": req.EffectiveFrom, "effective_to": end}
	if err := recordEvent(ctx, tx, old.RecordID, "SUPERSEDED", principalID, detail); err != nil {
		return nil, err
	}
	if err := recordEvent(ctx, tx, next.RecordID, "EFFECTIVE", principalID, map[string]interface{}{
		"effective_from": req.EffectiveFrom, "supersedes_record_id": old.RecordID}); err != nil {
		return nil, err
	}
	out, err := getRecordTx(ctx, tx, old.RecordID)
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

// WithdrawRecord withdraws a record that never took effect. One in force is superseded, not withdrawn.
func (s *PgStore) WithdrawRecord(ctx context.Context, id, principalID, reason string) (*domain.CorporateRecord, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	c, err := lockRecord(ctx, tx, id)
	if err != nil {
		return nil, err
	}
	if err := CheckExpectedVersion(ctx, c.RowVersion); err != nil {
		return nil, err
	}
	switch c.Status {
	case domain.RecordDraft, domain.RecordApproved, domain.RecordRejected, domain.RecordAccepted:
	default:
		return nil, domain.ErrRecordWrongStatus
	}
	if _, err := tx.Exec(ctx, `UPDATE corporate_records SET status = 'WITHDRAWN', withdrawn_reason = $3, updated_at = now()
		WHERE record_id = $1 AND tenant_id = $2`, id, c.TenantID, reason); err != nil {
		return nil, err
	}
	if err := recordEvent(ctx, tx, id, "WITHDRAWN", principalID, map[string]interface{}{"reason": reason, "from_status": string(c.Status)}); err != nil {
		return nil, err
	}
	out, err := getRecordTx(ctx, tx, id)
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

// ArchiveRecord shelves a record that is no longer in force. Nothing is deleted.
func (s *PgStore) ArchiveRecord(ctx context.Context, id, principalID string) (*domain.CorporateRecord, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	c, err := lockRecord(ctx, tx, id)
	if err != nil {
		return nil, err
	}
	if err := CheckExpectedVersion(ctx, c.RowVersion); err != nil {
		return nil, err
	}
	if c.Status != domain.RecordSuperseded && c.Status != domain.RecordWithdrawn {
		return nil, domain.ErrRecordWrongStatus
	}
	if _, err := tx.Exec(ctx, `UPDATE corporate_records SET status = 'ARCHIVED', updated_at = now() WHERE record_id = $1 AND tenant_id = $2`,
		id, c.TenantID); err != nil {
		return nil, err
	}
	if err := recordEvent(ctx, tx, id, "ARCHIVED", principalID, map[string]interface{}{"from_status": string(c.Status)}); err != nil {
		return nil, err
	}
	out, err := getRecordTx(ctx, tx, id)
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

func (s *PgStore) ListFilingHistory(ctx context.Context, id string) ([]domain.RecordFiling, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	return listFilings(ctx, tx, id)
}

func listFilings(ctx context.Context, tx pgx.Tx, id string) ([]domain.RecordFiling, error) {
	rows, err := tx.Query(ctx, `SELECT filing_id, record_id, kind, outcome, COALESCE(registry_ref,''), TO_CHAR(occurred_on,'YYYY-MM-DD'),
		COALESCE(reason,''), COALESCE(answers_filing_id,''), recorded_by, recorded_at
		FROM corporate_record_filings WHERE record_id = $1 AND tenant_id = $2 ORDER BY recorded_at, filing_id`, id, middleware.GetTenantID(ctx))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []domain.RecordFiling{}
	for rows.Next() {
		var f domain.RecordFiling
		if err := rows.Scan(&f.FilingID, &f.RecordID, &f.Kind, &f.Outcome, &f.RegistryRef, &f.OccurredOn, &f.Reason,
			&f.AnswersFilingID, &f.RecordedBy, &f.RecordedAt); err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

func (s *PgStore) GetRecordDetail(ctx context.Context, id string) (*domain.RecordDetail, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	tenant := middleware.GetTenantID(ctx)
	c, err := scanRecord(tx.QueryRow(ctx, `SELECT `+recordColumns+` FROM corporate_records WHERE record_id = $1 AND tenant_id = $2`, id, tenant))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, domain.ErrRecordNotFound
	}
	if err != nil {
		return nil, err
	}
	out := &domain.RecordDetail{Record: *c, Events: []domain.RecordEvent{}, RegistryAdapter: "NOT_CONNECTED"}
	erows, err := tx.Query(ctx, `SELECT event_id, record_id, event_type, actor_id, detail, occurred_at FROM corporate_record_events
		WHERE record_id = $1 AND tenant_id = $2 ORDER BY occurred_at, event_id`, id, tenant)
	if err != nil {
		return nil, err
	}
	for erows.Next() {
		var e domain.RecordEvent
		var detail []byte
		if err := erows.Scan(&e.EventID, &e.RecordID, &e.EventType, &e.ActorID, &detail, &e.OccurredAt); err != nil {
			erows.Close()
			return nil, err
		}
		_ = json.Unmarshal(detail, &e.Detail)
		out.Events = append(out.Events, e)
	}
	erows.Close()
	if out.Filings, err = listFilings(ctx, tx, id); err != nil {
		return nil, err
	}
	if out.Checks, err = listChecks(ctx, tx, id); err != nil {
		return nil, err
	}
	return out, nil
}

// RecordCheck appends the result of a check to the record's history. It never changes the record.
func (s *PgStore) RecordCheck(ctx context.Context, c *domain.RecordCheck) error {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if c.CheckID == "" {
		c.CheckID = "chk-" + uuid.New().String()
	}
	detail, err := json.Marshal(c.Detail)
	if err != nil {
		return err
	}
	if len(c.Detail) == 0 {
		detail = []byte(`{}`)
	}
	if err := tx.QueryRow(ctx, `INSERT INTO corporate_record_checks (check_id, tenant_id, record_id, check_kind, result, reason, detail, trigger_action, checked_by)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9) RETURNING checked_at`,
		c.CheckID, middleware.GetTenantID(ctx), c.RecordID, c.Kind, c.Result, c.Reason, detail, c.Trigger, c.CheckedBy).Scan(&c.CheckedAt); err != nil {
		return fmt.Errorf("insert record check: %w", err)
	}
	return tx.Commit(ctx)
}

func (s *PgStore) ListChecks(ctx context.Context, id string) ([]domain.RecordCheck, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	return listChecks(ctx, tx, id)
}

func listChecks(ctx context.Context, tx pgx.Tx, id string) ([]domain.RecordCheck, error) {
	rows, err := tx.Query(ctx, `SELECT check_id, record_id, check_kind, result, reason, detail, trigger_action, checked_by, checked_at
		FROM corporate_record_checks WHERE record_id = $1 AND tenant_id = $2 ORDER BY checked_at, check_id`, id, middleware.GetTenantID(ctx))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []domain.RecordCheck{}
	for rows.Next() {
		var c domain.RecordCheck
		var detail []byte
		if err := rows.Scan(&c.CheckID, &c.RecordID, &c.Kind, &c.Result, &c.Reason, &detail, &c.Trigger, &c.CheckedBy, &c.CheckedAt); err != nil {
			return nil, err
		}
		_ = json.Unmarshal(detail, &c.Detail)
		out = append(out, c)
	}
	return out, rows.Err()
}
