package store

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"zoiko.io/corporate-actions-svc/internal/domain"
	"zoiko.io/corporate-actions-svc/internal/middleware"
)

// RegisterEvidenceStore is the persistence for evidence attached to register records and for registry filings linked
// to share register changes. It is separate from the register stores so their test doubles are unaffected. Evidence
// and filings are append-only child rows: none of these methods changes the aggregate it points at.
type RegisterEvidenceStore interface {
	// ResolveSubject finds the register record evidence or a filing is about and returns its legal entity and,
	// where the record has one, its row_version (0 when it has none).
	ResolveSubject(ctx context.Context, subject domain.EvidenceSubject, id string) (*EvidenceSubjectRef, error)
	AttachEvidence(ctx context.Context, e *domain.RegisterEvidence) error
	ListEvidence(ctx context.Context, subject domain.EvidenceSubject, id string) ([]domain.RegisterEvidence, error)

	SubmitShareFiling(ctx context.Context, subject domain.ShareFilingSubject, id, principalID string, req domain.SubmitShareFilingRequest) (*domain.ShareFiling, error)
	GetShareFiling(ctx context.Context, filingID string) (*domain.ShareFiling, error)
	AcknowledgeShareFiling(ctx context.Context, subject domain.ShareFilingSubject, id, filingID, principalID string, req domain.AcknowledgeShareFilingRequest) (*domain.ShareFiling, error)
	ListShareFilings(ctx context.Context, subject domain.ShareFilingSubject, id string) ([]domain.ShareFiling, error)
	ListOfficerFilings(ctx context.Context, appointmentID string) ([]domain.OfficerFiling, error)

	ShareClassCapital(ctx context.Context, shareClassID, asOf string) (*domain.ShareClassCapital, error)

	// Q5: independent attestation of share register filings.
	FilingAttestationContext(ctx context.Context, subject domain.ShareFilingSubject, id, filingID string) (*domain.FilingContext, error)
	ReviewShareFiling(ctx context.Context, subject domain.ShareFilingSubject, id, filingID, principalID string, req domain.ReviewShareFilingRequest) (*domain.ShareFilingReview, error)
	ResolveShareFiling(ctx context.Context, subject domain.ShareFilingSubject, id, filingID, principalID string, req domain.ResolveShareFilingRequest) (*domain.ShareFiling, error)
	RecordRegistryCallback(ctx context.Context, cb domain.RegistryCallback, workloadID, payloadDigest, correlationID string) (ev *domain.TransportEvent, duplicate bool, err error)
	ListFilingTransportEvents(ctx context.Context, subject domain.ShareFilingSubject, id string) ([]domain.TransportEvent, error)
	ListShareFilingReviews(ctx context.Context, subject domain.ShareFilingSubject, id, filingID string) ([]domain.ShareFilingReview, error)

	// Q6: evidence link supersession and restriction. Append-only; nothing here edits or deletes a link.
	GetEvidenceLink(ctx context.Context, evidenceID string) (*domain.RegisterEvidence, error)
	ListEvidenceSupersessions(ctx context.Context, subject domain.EvidenceSubject, id, status string) ([]domain.EvidenceSupersession, error)
	ProposeEvidenceSupersession(ctx context.Context, evidenceID, principalID, correlationID string, req domain.SupersedeEvidenceLinkRequest, successorCheck, successorCheckReason string) (*domain.EvidenceSupersession, error)
	ApproveEvidenceSupersession(ctx context.Context, evidenceID, proposalID, principalID, actingFor, correlationID string) (*domain.EvidenceSupersession, error)
	RestrictEvidenceLink(ctx context.Context, evidenceID, principalID, correlationID string, req domain.RestrictEvidenceLinkRequest) (*domain.EvidenceRestriction, error)
}

var _ RegisterEvidenceStore = (*PgStore)(nil)

// EvidenceSubjectRef is what the service needs to know about a register record to authorise a command on it.
type EvidenceSubjectRef struct {
	Subject       domain.EvidenceSubject
	ID            string
	LegalEntityID string
	// RowVersion is the record's row_version, or 0 when the record has none (a share class is never changed).
	RowVersion int64
	// PreparedBy is who created the register change (a transaction's proposer, or a class's creator), when known.
	PreparedBy string
	// Status and TxnType are set for a share transaction.
	Status  string
	TxnType domain.ShareTxnType
}

func subjectNotFound(subject domain.EvidenceSubject) error {
	switch subject {
	case domain.EvidenceSubjectShareClass:
		return domain.ErrShareClassNotFound
	case domain.EvidenceSubjectShareTxn:
		return domain.ErrShareTxnNotFound
	case domain.EvidenceSubjectOfficer:
		return domain.ErrOfficerNotFound
	default:
		return domain.ErrBeneficialOwnerNotFound
	}
}

// loadSubject reads the record in tx. lock takes the row lock a command needs: FOR UPDATE where the record has a
// row_version to compare, FOR SHARE for a share class (never changed, but it must still exist when the row commits).
func loadSubject(ctx context.Context, tx pgx.Tx, subject domain.EvidenceSubject, id string, lock bool) (*EvidenceSubjectRef, error) {
	tenant := middleware.GetTenantID(ctx)
	ref := &EvidenceSubjectRef{Subject: subject, ID: id}
	var q string
	var dest []any
	switch subject {
	case domain.EvidenceSubjectShareClass:
		q = `SELECT legal_entity_id, created_by FROM share_classes WHERE share_class_id = $1 AND tenant_id = $2`
		dest = []any{&ref.LegalEntityID, &ref.PreparedBy}
		if lock {
			q += ` FOR SHARE`
		}
	case domain.EvidenceSubjectShareTxn:
		q = `SELECT legal_entity_id, row_version, status, txn_type, created_by FROM share_transactions WHERE txn_id = $1 AND tenant_id = $2`
		var tt string
		dest = []any{&ref.LegalEntityID, &ref.RowVersion, &ref.Status, &tt, &ref.PreparedBy}
		defer func() { ref.TxnType = domain.ShareTxnType(tt) }()
		if lock {
			q += ` FOR UPDATE`
		}
	case domain.EvidenceSubjectOfficer:
		q = `SELECT legal_entity_id, row_version, status FROM officer_appointments WHERE appointment_id = $1 AND tenant_id = $2`
		dest = []any{&ref.LegalEntityID, &ref.RowVersion, &ref.Status}
		if lock {
			q += ` FOR UPDATE`
		}
	case domain.EvidenceSubjectBeneficial:
		q = `SELECT legal_entity_id, row_version, status FROM beneficial_owner_declarations WHERE ubo_id = $1 AND tenant_id = $2`
		dest = []any{&ref.LegalEntityID, &ref.RowVersion, &ref.Status}
		if lock {
			q += ` FOR UPDATE`
		}
	default:
		return nil, domain.ErrEvidenceSubjectType
	}
	if err := tx.QueryRow(ctx, q, id, tenant).Scan(dest...); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, subjectNotFound(subject)
		}
		return nil, err
	}
	return ref, nil
}

func (s *PgStore) ResolveSubject(ctx context.Context, subject domain.EvidenceSubject, id string) (*EvidenceSubjectRef, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	return loadSubject(ctx, tx, subject, id, false)
}

const evidenceColumns = `evidence_id, tenant_id, legal_entity_id, subject_type, subject_id, evidence_type, COALESCE(description,''),
	document_ref, digest_sha256, document_check, COALESCE(document_check_reason,''), recorded_by, recorded_at`

// evidenceLinkColumns reads an evidence link through register_evidence_links, which adds its derived standing.
const evidenceLinkColumns = evidenceColumns + `, link_status, link_version, COALESCE(superseded_by_evidence_id,'')`

// scanEvidenceLink scans evidenceLinkColumns. Reads built on it select WHERE link_status <> 'RESTRICTED', so a
// restricted link never reaches a normal read, search or derivative.
func scanEvidenceLink(r rowScanner) (*domain.RegisterEvidence, error) {
	var e domain.RegisterEvidence
	var subject string
	if err := r.Scan(&e.EvidenceID, &e.TenantID, &e.LegalEntityID, &subject, &e.SubjectID, &e.EvidenceType, &e.Description,
		&e.DocumentRef, &e.DigestSHA256, &e.DocumentCheck, &e.DocumentCheckReason, &e.RecordedBy, &e.RecordedAt,
		&e.LinkStatus, &e.LinkVersion, &e.SupersededByEvidenceID); err != nil {
		return nil, err
	}
	e.SubjectType = domain.EvidenceSubject(subject)
	e.ActivelyRelied = e.LinkStatus == domain.LinkActive
	return &e, nil
}

func scanEvidence(r rowScanner) (*domain.RegisterEvidence, error) {
	var e domain.RegisterEvidence
	var subject string
	if err := r.Scan(&e.EvidenceID, &e.TenantID, &e.LegalEntityID, &subject, &e.SubjectID, &e.EvidenceType, &e.Description,
		&e.DocumentRef, &e.DigestSHA256, &e.DocumentCheck, &e.DocumentCheckReason, &e.RecordedBy, &e.RecordedAt); err != nil {
		return nil, err
	}
	e.SubjectType = domain.EvidenceSubject(subject)
	// A link that has just been attached has no state events: it is ACTIVE at version 1.
	e.LinkStatus, e.LinkVersion, e.ActivelyRelied = domain.LinkActive, 1, true
	return &e, nil
}

// AttachEvidence records one document against a register record. The record is locked and re-read in the
// transaction, so the evidence is attached to the legal entity the record really belongs to and an expected_version
// the caller sent is compared with the locked row. The record itself is not changed.
func (s *PgStore) AttachEvidence(ctx context.Context, e *domain.RegisterEvidence) error {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	ref, err := loadSubject(ctx, tx, e.SubjectType, e.SubjectID, true)
	if err != nil {
		return err
	}
	if ref.RowVersion > 0 {
		if err := CheckExpectedVersion(ctx, ref.RowVersion); err != nil {
			return err
		}
	}
	e.EvidenceID = "evd-" + uuid.New().String()
	e.TenantID = middleware.GetTenantID(ctx)
	e.LegalEntityID = ref.LegalEntityID
	got, err := scanEvidence(tx.QueryRow(ctx, `INSERT INTO register_evidence (evidence_id, tenant_id, legal_entity_id, subject_type,
		subject_id, evidence_type, description, document_ref, digest_sha256, document_check, document_check_reason, recorded_by)
		VALUES ($1,$2,$3,$4,$5,$6,NULLIF($7,''),$8,$9,$10,NULLIF($11,''),$12) RETURNING `+evidenceColumns,
		e.EvidenceID, e.TenantID, e.LegalEntityID, string(e.SubjectType), e.SubjectID, e.EvidenceType, e.Description,
		e.DocumentRef, e.DigestSHA256, e.DocumentCheck, e.DocumentCheckReason, e.RecordedBy))
	if err != nil {
		if isUniqueViolation(err, "uq_register_evidence_document") {
			return domain.ErrEvidenceDuplicate
		}
		return fmt.Errorf("insert register evidence: %w", err)
	}
	if err := s.flushEvents(ctx, tx, got); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return err
	}
	*e = *got
	return nil
}

func (s *PgStore) ListEvidence(ctx context.Context, subject domain.EvidenceSubject, id string) ([]domain.RegisterEvidence, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := loadSubject(ctx, tx, subject, id, false); err != nil {
		return nil, err
	}
	rows, err := tx.Query(ctx, `SELECT `+evidenceLinkColumns+` FROM register_evidence_links
		WHERE tenant_id = $1 AND subject_type = $2 AND subject_id = $3 AND link_status <> 'RESTRICTED' ORDER BY recorded_at, evidence_id`,
		middleware.GetTenantID(ctx), string(subject), id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []domain.RegisterEvidence{}
	for rows.Next() {
		e, err := scanEvidenceLink(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *e)
	}
	return out, rows.Err()
}

const shareFilingColumns = `filing_id, tenant_id, legal_entity_id, subject_type, subject_id, filing_type, kind, outcome,
	COALESCE(registry_ref,''), TO_CHAR(occurred_on,'YYYY-MM-DD'), COALESCE(reason,''), COALESCE(answers_filing_id,''),
	recorded_by, recorded_at, COALESCE(on_behalf_of,''), COALESCE(prepared_by,''), COALESCE(form_code,''),
	COALESCE(TO_CHAR(due_date,'YYYY-MM-DD'),''), COALESCE(rule_pack_ref,''), COALESCE(review_id,''), COALESCE(reviewed_by,''),
	COALESCE(authority_reference,''), received_at, COALESCE(document_hash,''), COALESCE(source_artifact_ref,'')`

func scanShareFiling(r rowScanner) (*domain.ShareFiling, error) {
	var f domain.ShareFiling
	var subject string
	if err := r.Scan(&f.FilingID, &f.TenantID, &f.LegalEntityID, &subject, &f.SubjectID, &f.FilingType, &f.Kind, &f.Outcome,
		&f.RegistryRef, &f.OccurredOn, &f.Reason, &f.AnswersFilingID, &f.RecordedBy, &f.RecordedAt, &f.OnBehalfOf, &f.PreparedBy,
		&f.FormCode, &f.DueDate, &f.RulePackRef, &f.ReviewID, &f.ReviewedBy, &f.AuthorityReference, &f.ReceivedAt, &f.DocumentHash,
		&f.SourceArtifactRef); err != nil {
		return nil, err
	}
	f.SubjectType = domain.ShareFilingSubject(subject)
	return &f, nil
}

func evidenceSubjectOf(s domain.ShareFilingSubject) domain.EvidenceSubject {
	if s == domain.ShareFilingSubjectClass {
		return domain.EvidenceSubjectShareClass
	}
	return domain.EvidenceSubjectShareTxn
}

// lockFilingSubject locks the register change a filing is about, compares an expected_version the caller sent, and
// returns the filing type it is filed as. A transaction can be filed against once it has taken effect: a filing
// about a proposal or an unapproved change would describe something that has not happened.
func lockFilingSubject(ctx context.Context, tx pgx.Tx, subject domain.ShareFilingSubject, id string) (*EvidenceSubjectRef, string, error) {
	ref, err := loadSubject(ctx, tx, evidenceSubjectOf(subject), id, true)
	if err != nil {
		return nil, "", err
	}
	if ref.RowVersion > 0 {
		if err := CheckExpectedVersion(ctx, ref.RowVersion); err != nil {
			return nil, "", err
		}
	}
	if subject == domain.ShareFilingSubjectClass {
		return ref, domain.ShareFilingClassCreation, nil
	}
	if ref.Status != string(domain.ShareTxnEffective) && ref.Status != string(domain.ShareTxnRegistered) {
		return nil, "", domain.ErrShareFilingStatus
	}
	return ref, domain.ShareFilingTypeFor(ref.TxnType), nil
}

// SubmitShareFiling records an attempt to file a share register change with its registry. A timeout is recorded as
// PENDING (outcome unknown). The change's own status and effective date are not touched.
func (s *PgStore) SubmitShareFiling(ctx context.Context, subject domain.ShareFilingSubject, id, principalID string, req domain.SubmitShareFilingRequest) (*domain.ShareFiling, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	ref, filingType, err := lockFilingSubject(ctx, tx, subject, id)
	if err != nil {
		return nil, err
	}
	tenant := middleware.GetTenantID(ctx)
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext($1))`, tenant+"/share-filings/"+string(subject)+"/"+id); err != nil {
		return nil, err
	}
	// The latest submission decides whether another can be made: not while it awaits an answer, not once it was
	// accepted. A PENDING one (outcome unknown) or a rejected one can be filed again.
	var lastOutcome string
	var answer *string
	err = tx.QueryRow(ctx, `SELECT s.outcome, (SELECT a.outcome FROM share_register_filings a
			WHERE a.tenant_id = s.tenant_id AND a.answers_filing_id = s.filing_id)
		FROM share_register_filings s WHERE s.tenant_id = $1 AND s.subject_type = $2 AND s.subject_id = $3 AND s.kind = 'SUBMISSION'
		ORDER BY s.recorded_at DESC, s.filing_id DESC LIMIT 1`, tenant, string(subject), id).Scan(&lastOutcome, &answer)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
	case err != nil:
		return nil, err
	case answer != nil && *answer == domain.FilingAccepted:
		return nil, domain.ErrShareFilingOpen
	case answer == nil:
		// Awaiting an answer (SUBMITTED), or outcome unknown (PENDING_UNKNOWN after a timeout): the original attempt has to
		// be resolved, by the registry's answer or by a resolution as not received, before another is made.
		return nil, domain.ErrShareFilingOpen
	}
	f, err := scanShareFiling(tx.QueryRow(ctx, `INSERT INTO share_register_filings (filing_id, tenant_id, legal_entity_id, subject_type,
		subject_id, filing_type, kind, outcome, registry_ref, occurred_on, reason, recorded_by, on_behalf_of, prepared_by,
		form_code, due_date, rule_pack_ref)
		VALUES ($1,$2,$3,$4,$5,$6,'SUBMISSION',$7,NULLIF($8,''),$9::date,NULLIF($10,''),$11,NULLIF($12,''),NULLIF($13,''),
		NULLIF($14,''),NULLIF($15,'')::date,NULLIF($16,'')) RETURNING `+shareFilingColumns,
		"sfl-"+uuid.New().String(), tenant, ref.LegalEntityID, string(subject), id, filingType, req.Outcome, req.RegistryRef,
		req.SubmittedOn, req.Reason, principalID, req.ActingFor, req.PreparedBy, req.FormCode, req.DueDate, req.RulePackRef))
	if err != nil {
		return nil, fmt.Errorf("insert share filing: %w", err)
	}
	if err := s.flushEvents(ctx, tx, f); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return f, nil
}

func (s *PgStore) GetShareFiling(ctx context.Context, filingID string) (*domain.ShareFiling, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	f, err := scanShareFiling(tx.QueryRow(ctx, `SELECT `+shareFilingColumns+` FROM share_register_filings
		WHERE filing_id = $1 AND tenant_id = $2`, filingID, middleware.GetTenantID(ctx)))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, domain.ErrShareFilingNotFound
	}
	return f, err
}

func (s *PgStore) ListShareFilings(ctx context.Context, subject domain.ShareFilingSubject, id string) ([]domain.ShareFiling, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := loadSubject(ctx, tx, evidenceSubjectOf(subject), id, false); err != nil {
		return nil, err
	}
	rows, err := tx.Query(ctx, `SELECT `+shareFilingColumns+` FROM share_register_filings
		WHERE tenant_id = $1 AND subject_type = $2 AND subject_id = $3 ORDER BY recorded_at, filing_id`,
		middleware.GetTenantID(ctx), string(subject), id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []domain.ShareFiling{}
	for rows.Next() {
		f, err := scanShareFiling(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *f)
	}
	return out, rows.Err()
}

func (s *PgStore) ListOfficerFilings(ctx context.Context, appointmentID string) ([]domain.OfficerFiling, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := loadSubject(ctx, tx, domain.EvidenceSubjectOfficer, appointmentID, false); err != nil {
		return nil, err
	}
	rows, err := tx.Query(ctx, `SELECT filing_id, appointment_id, filing_type, receipt_ref, TO_CHAR(filed_on,'YYYY-MM-DD'),
		recorded_by, recorded_at FROM officer_filings WHERE appointment_id = $1 AND tenant_id = $2 ORDER BY filed_on, filing_id`,
		appointmentID, middleware.GetTenantID(ctx))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []domain.OfficerFiling{}
	for rows.Next() {
		var f domain.OfficerFiling
		if err := rows.Scan(&f.FilingID, &f.AppointmentID, &f.FilingType, &f.ReceiptRef, &f.FiledOn, &f.RecordedBy, &f.RecordedAt); err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

// ShareClassCapital reads a class's definition together with what its ledger says at asOf. Nothing here is stored.
func (s *PgStore) ShareClassCapital(ctx context.Context, shareClassID, asOf string) (*domain.ShareClassCapital, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	tenant := middleware.GetTenantID(ctx)
	c, err := scanShareClass(tx.QueryRow(ctx, `SELECT `+shareClassColumns+` FROM share_classes WHERE share_class_id = $1 AND tenant_id = $2`,
		shareClassID, tenant))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, domain.ErrShareClassNotFound
	}
	if err != nil {
		return nil, err
	}
	counted, err := loadCounted(ctx, tx, c.LegalEntityID, c.ShareClassID)
	if err != nil {
		return nil, err
	}
	ct, err := domain.BuildClassCapTable(*c, counted, asOf)
	if err != nil {
		return nil, err
	}
	out := &domain.ShareClassCapital{Class: *c, AsOf: asOf, IssuedQuantity: ct.IssuedQuantity,
		UnissuedAuthorized: c.AuthorizedQuantity - ct.IssuedQuantity, HolderCount: len(ct.Holders), Holders: ct.Holders,
		Reconciled: ct.Reconciled, HolderIdentity: "UNVERIFIED"}
	if err := tx.QueryRow(ctx, `SELECT count(*), COALESCE(sum(quantity),0)::bigint FROM share_transactions
		WHERE tenant_id = $1 AND share_class_id = $2 AND status IN ('PROPOSED','APPROVED')`, tenant, shareClassID).
		Scan(&out.PendingTransactions, &out.PendingQuantity); err != nil {
		return nil, err
	}
	if err := tx.QueryRow(ctx, `SELECT count(*) FILTER (WHERE link_status = 'ACTIVE'), count(*) FILTER (WHERE link_status <> 'RESTRICTED')
		FROM register_evidence_links WHERE tenant_id = $1 AND subject_type = 'SHARE_CLASS' AND subject_id = $2`,
		tenant, shareClassID).Scan(&out.ActiveEvidenceCount, &out.EvidenceCount); err != nil {
		return nil, err
	}
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM share_register_filings WHERE tenant_id = $1 AND subject_type = 'SHARE_CLASS'
		AND subject_id = $2 AND kind = 'SUBMISSION'`, tenant, shareClassID).Scan(&out.FilingCount); err != nil {
		return nil, err
	}
	return out, nil
}
