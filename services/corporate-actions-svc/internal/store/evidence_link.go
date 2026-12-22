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

// CTO directive Q6: evidence link supersession and restriction. Every write here appends a register_evidence_link_events
// row (and, when a supersession is approved, the successor's register_evidence row). Nothing updates or deletes the
// prior link, its file reference or its digest, and nothing touches ownership_snapshots or any other certified record.
//
// The events announced from here carry manifest_rebuild_required for evidence-manifest-svc's side of the work, which
// this service does not call.

// loadLinkForUpdate locks the link's base row (the serialisation point for its state events) and reads its standing.
// A restricted link is reported as not found: it is out of every normal read.
func loadLinkForUpdate(ctx context.Context, tx pgx.Tx, evidenceID string) (*domain.RegisterEvidence, error) {
	tenant := middleware.GetTenantID(ctx)
	var locked string
	if err := tx.QueryRow(ctx, `SELECT evidence_id FROM register_evidence WHERE evidence_id = $1 AND tenant_id = $2 FOR UPDATE`,
		evidenceID, tenant).Scan(&locked); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, domain.ErrEvidenceLinkNotFound
		}
		return nil, err
	}
	e, err := scanEvidenceLink(tx.QueryRow(ctx, `SELECT `+evidenceLinkColumns+` FROM register_evidence_links
		WHERE evidence_id = $1 AND tenant_id = $2 AND link_status <> 'RESTRICTED'`, evidenceID, tenant))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, domain.ErrEvidenceLinkNotFound
	}
	return e, err
}

func (s *PgStore) GetEvidenceLink(ctx context.Context, evidenceID string) (*domain.RegisterEvidence, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	e, err := scanEvidenceLink(tx.QueryRow(ctx, `SELECT `+evidenceLinkColumns+` FROM register_evidence_links
		WHERE evidence_id = $1 AND tenant_id = $2 AND link_status <> 'RESTRICTED'`, evidenceID, middleware.GetTenantID(ctx)))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, domain.ErrEvidenceLinkNotFound
	}
	return e, err
}

const supersessionColumns = `p.link_event_id, p.tenant_id, p.legal_entity_id, p.evidence_id, p.disposition,
	COALESCE(p.successor_evidence_type,''), COALESCE(p.successor_description,''), COALESCE(p.successor_document_ref,''),
	COALESCE(p.successor_digest_sha256,''), COALESCE(p.successor_document_check,''), TO_CHAR(p.effective_date,'YYYY-MM-DD'),
	p.reason, p.source, COALESCE(p.correlation_id,''), p.actor_id, COALESCE(p.on_behalf_of,''), p.recorded_at, p.link_version_after,
	e.document_ref, e.digest_sha256,
	COALESCE(a.link_event_id,''), COALESCE(a.successor_evidence_id,''), COALESCE(a.actor_id,''), a.recorded_at, COALESCE(a.link_version_after, 0)`

const supersessionFrom = ` FROM register_evidence_link_events p
	JOIN register_evidence e ON e.evidence_id = p.evidence_id AND e.tenant_id = p.tenant_id
	LEFT JOIN register_evidence_link_events a ON a.tenant_id = p.tenant_id AND a.proposal_id = p.link_event_id AND a.event_type = 'SUPERSESSION_APPROVED'`

func scanSupersession(r rowScanner) (*domain.EvidenceSupersession, error) {
	var v domain.EvidenceSupersession
	var typ, desc, ref, digest, check, approvalID string
	var approvedBy string
	var approvedAt *time.Time
	var approvedVersion int64
	if err := r.Scan(&v.SupersessionID, &v.TenantID, &v.LegalEntityID, &v.EvidenceID, &v.Disposition, &typ, &desc, &ref, &digest, &check,
		&v.EffectiveDate, &v.Reason, &v.Source, &v.CorrelationID, &v.ProposedBy, &v.ProposedOnBehalfOf, &v.ProposedAt, &v.LinkVersion,
		&v.PriorDocumentRef, &v.PriorDigest, &approvalID, &v.SuccessorEvidenceID, &approvedBy, &approvedAt, &approvedVersion); err != nil {
		return nil, err
	}
	if typ != "" {
		v.Successor = &domain.SuccessorEvidence{EvidenceType: typ, Description: desc, DocumentRef: ref, DigestSHA256: digest}
		v.SuccessorDocCheck = check
	}
	v.Status = domain.SupersessionProposed
	if approvalID != "" {
		v.Status, v.ApprovedBy, v.ApprovedAt, v.LinkVersion = domain.SupersessionApproved, approvedBy, approvedAt, approvedVersion
		v.ManifestRebuildRequired = true
	}
	return &v, nil
}

// ProposeEvidenceSupersession records a proposal to mark the link SUPERSEDED or DISPUTED. It changes nothing about the
// link yet: only an approval by a second person does. expected_version is compared with the link's version.
func (s *PgStore) ProposeEvidenceSupersession(ctx context.Context, evidenceID, principalID, correlationID string, req domain.SupersedeEvidenceLinkRequest, successorCheck, successorCheckReason string) (*domain.EvidenceSupersession, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	link, err := loadLinkForUpdate(ctx, tx, evidenceID)
	if err != nil {
		return nil, err
	}
	if err := CheckExpectedVersion(ctx, link.LinkVersion); err != nil {
		return nil, err
	}
	if link.LinkStatus == domain.LinkSuperseded || (link.LinkStatus == domain.LinkDisputed && req.Disposition == domain.LinkDisputed) {
		return nil, domain.ErrEvidenceLinkNotActive
	}
	var typ, desc, ref, digest string
	if req.Successor != nil {
		typ, desc, ref, digest = req.Successor.EvidenceType, req.Successor.Description, req.Successor.DocumentRef, req.Successor.DigestSHA256
	}
	id := "lke-" + uuid.New().String()
	if _, err := tx.Exec(ctx, `INSERT INTO register_evidence_link_events (link_event_id, tenant_id, legal_entity_id, evidence_id, event_type,
		disposition, link_version_after, successor_evidence_type, successor_description, successor_document_ref, successor_digest_sha256,
		successor_document_check, successor_document_check_reason, effective_date, reason, source, correlation_id, actor_id, on_behalf_of)
		VALUES ($1,$2,$3,$4,'SUPERSESSION_PROPOSED',$5,$6,NULLIF($7,''),NULLIF($8,''),NULLIF($9,''),NULLIF($10,''),NULLIF($11,''),NULLIF($12,''),
		$13::date,$14,$15,NULLIF($16,''),$17,NULLIF($18,''))`,
		id, middleware.GetTenantID(ctx), link.LegalEntityID, evidenceID, req.Disposition, link.LinkVersion, typ, desc, ref, digest,
		successorCheck, successorCheckReason, req.EffectiveDate, req.Reason, req.Source, correlationID, principalID, req.ActingFor); err != nil {
		return nil, fmt.Errorf("insert supersession proposal: %w", err)
	}
	out, err := scanSupersession(tx.QueryRow(ctx, `SELECT `+supersessionColumns+supersessionFrom+`
		WHERE p.link_event_id = $1 AND p.tenant_id = $2`, id, middleware.GetTenantID(ctx)))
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

// ApproveEvidenceSupersession is the second person's approval. It changes the link's standing (and attaches the
// successor), so it needs the link at the version the proposal saw: a link that has changed since is a version
// conflict and the proposal has to be made again. The approver must be a different human from the proposer.
func (s *PgStore) ApproveEvidenceSupersession(ctx context.Context, evidenceID, proposalID, principalID, actingFor, correlationID string) (*domain.EvidenceSupersession, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	tenant := middleware.GetTenantID(ctx)
	link, err := loadLinkForUpdate(ctx, tx, evidenceID)
	if err != nil {
		return nil, err
	}
	if err := CheckExpectedVersion(ctx, link.LinkVersion); err != nil {
		return nil, err
	}
	prop, err := scanSupersession(tx.QueryRow(ctx, `SELECT `+supersessionColumns+supersessionFrom+`
		WHERE p.link_event_id = $1 AND p.tenant_id = $2 AND p.event_type = 'SUPERSESSION_PROPOSED'`, proposalID, tenant))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, domain.ErrSupersessionNotFound
	}
	if err != nil {
		return nil, err
	}
	switch {
	case prop.EvidenceID != evidenceID:
		return nil, domain.ErrSupersessionMismatch
	case prop.Status == domain.SupersessionApproved:
		return nil, domain.ErrSupersessionDecided
	case link.LinkStatus == domain.LinkSuperseded:
		return nil, domain.ErrEvidenceLinkNotActive
	case prop.LinkVersion != link.LinkVersion:
		return nil, &domain.VersionConflict{Expected: prop.LinkVersion, Current: link.LinkVersion}
	}
	if err := domain.CheckIndependentAttestation(domain.Identity{Subject: principalID, ActingFor: actingFor},
		[]domain.InvolvedParty{{Stage: "proposer", Identity: domain.Identity{Subject: prop.ProposedBy, ActingFor: prop.ProposedOnBehalfOf}}}); err != nil {
		return nil, err
	}
	var successorID string
	if prop.Disposition == domain.LinkSuperseded {
		var check, reason string
		if err := tx.QueryRow(ctx, `SELECT COALESCE(successor_document_check,'NOT_CHECKED'), COALESCE(successor_document_check_reason,'')
			FROM register_evidence_link_events WHERE link_event_id = $1 AND tenant_id = $2`, proposalID, tenant).Scan(&check, &reason); err != nil {
			return nil, err
		}
		successorID = "evd-" + uuid.New().String()
		if _, err := tx.Exec(ctx, `INSERT INTO register_evidence (evidence_id, tenant_id, legal_entity_id, subject_type, subject_id, evidence_type,
			description, document_ref, digest_sha256, document_check, document_check_reason, recorded_by)
			SELECT $1, $2, $3, e.subject_type, e.subject_id, $4, NULLIF($5,''), $6, $7, $8, NULLIF($9,''), $10
			FROM register_evidence e WHERE e.evidence_id = $11 AND e.tenant_id = $2`,
			successorID, tenant, prop.LegalEntityID, prop.Successor.EvidenceType, prop.Successor.Description, prop.Successor.DocumentRef,
			prop.Successor.DigestSHA256, check, reason, prop.ProposedBy, evidenceID); err != nil {
			if isUniqueViolation(err, "uq_register_evidence_document") {
				return nil, domain.ErrEvidenceDuplicate
			}
			return nil, fmt.Errorf("insert successor evidence: %w", err)
		}
	}
	if _, err := tx.Exec(ctx, `INSERT INTO register_evidence_link_events (link_event_id, tenant_id, legal_entity_id, evidence_id, event_type,
		proposal_id, disposition, resulting_status, link_version_after, successor_evidence_id, effective_date, reason, source, correlation_id,
		actor_id, on_behalf_of)
		VALUES ($1,$2,$3,$4,'SUPERSESSION_APPROVED',$5,$6,$6,$7,NULLIF($8,''),$9::date,$10,$11,NULLIF($12,''),$13,NULLIF($14,''))`,
		"lke-"+uuid.New().String(), tenant, prop.LegalEntityID, evidenceID, proposalID, prop.Disposition, link.LinkVersion+1, successorID,
		prop.EffectiveDate, prop.Reason, prop.Source, correlationID, principalID, actingFor); err != nil {
		if isIndependenceViolation(err) {
			return nil, domain.ErrAttestationNotIndependent
		}
		if isUniqueViolation(err, "uq_link_event_proposal") {
			return nil, domain.ErrSupersessionDecided
		}
		if isUniqueViolation(err, "uq_link_event_version") {
			return nil, &domain.VersionConflict{Expected: link.LinkVersion, Current: link.LinkVersion + 1}
		}
		return nil, fmt.Errorf("insert supersession approval: %w", err)
	}
	out, err := scanSupersession(tx.QueryRow(ctx, `SELECT `+supersessionColumns+supersessionFrom+`
		WHERE p.link_event_id = $1 AND p.tenant_id = $2`, proposalID, tenant))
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

// RestrictEvidenceLink marks a link as holding restricted or personal data that should not be there. The effect is
// immediate and single-person on purpose (a misattachment is an incident): the link drops out of every normal read,
// search and derivative the moment this commits. Nothing is deleted.
func (s *PgStore) RestrictEvidenceLink(ctx context.Context, evidenceID, principalID, correlationID string, req domain.RestrictEvidenceLinkRequest) (*domain.EvidenceRestriction, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	tenant := middleware.GetTenantID(ctx)
	link, err := loadLinkForUpdate(ctx, tx, evidenceID)
	if err != nil {
		return nil, err
	}
	if err := CheckExpectedVersion(ctx, link.LinkVersion); err != nil {
		return nil, err
	}
	out := &domain.EvidenceRestriction{RestrictionID: "lke-" + uuid.New().String(), TenantID: tenant, LegalEntityID: link.LegalEntityID,
		EvidenceID: evidenceID, SubjectType: string(link.SubjectType), SubjectID: link.SubjectID, RestrictionClass: req.RestrictionClass,
		Reason: req.Reason, RestrictedBy: principalID, LinkVersion: link.LinkVersion + 1, ManifestRebuildRequired: true}
	if err := tx.QueryRow(ctx, `INSERT INTO register_evidence_link_events (link_event_id, tenant_id, legal_entity_id, evidence_id, event_type,
		resulting_status, link_version_after, reason, source, restriction_class, correlation_id, actor_id, on_behalf_of)
		VALUES ($1,$2,$3,$4,'RESTRICTED','RESTRICTED',$5,$6,'RESTRICT_COMMAND',$7,NULLIF($8,''),$9,NULLIF($10,'')) RETURNING recorded_at`,
		out.RestrictionID, tenant, link.LegalEntityID, evidenceID, out.LinkVersion, req.Reason, req.RestrictionClass, correlationID,
		principalID, req.ActingFor).Scan(&out.RecordedAt); err != nil {
		if isUniqueViolation(err, "uq_link_event_version") {
			return nil, &domain.VersionConflict{Expected: link.LinkVersion, Current: link.LinkVersion + 1}
		}
		return nil, fmt.Errorf("insert evidence restriction: %w", err)
	}
	if err := s.flushEvents(ctx, tx, out); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return out, nil
}

// ListEvidenceSupersessions lists the correction proposals made against the evidence links of one register record,
// oldest first, each PROPOSED (waiting for a second person) or APPROVED. status narrows it ("" lists both). Proposals
// against a restricted link are left out, as the link itself is. It reads recorded facts; an approval is a separate
// event made by someone other than the proposer.
func (s *PgStore) ListEvidenceSupersessions(ctx context.Context, subject domain.EvidenceSubject, id, status string) ([]domain.EvidenceSupersession, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := loadSubject(ctx, tx, subject, id, false); err != nil {
		return nil, err
	}
	rows, err := tx.Query(ctx, `SELECT `+supersessionColumns+supersessionFrom+`
		WHERE p.tenant_id = $1 AND p.event_type = 'SUPERSESSION_PROPOSED'
		  AND p.evidence_id IN (SELECT evidence_id FROM register_evidence_links
		        WHERE tenant_id = $1 AND subject_type = $2 AND subject_id = $3 AND link_status <> 'RESTRICTED')
		  AND ($4 = '' OR ($4 = 'PROPOSED' AND a.link_event_id IS NULL) OR ($4 = 'APPROVED' AND a.link_event_id IS NOT NULL))
		ORDER BY p.recorded_at, p.link_event_id`, middleware.GetTenantID(ctx), string(subject), id, status)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []domain.EvidenceSupersession{}
	for rows.Next() {
		v, err := scanSupersession(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *v)
	}
	return out, rows.Err()
}
