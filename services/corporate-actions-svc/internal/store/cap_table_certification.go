package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"zoiko.io/corporate-actions-svc/internal/domain"
	"zoiko.io/corporate-actions-svc/internal/events"
	"zoiko.io/corporate-actions-svc/internal/middleware"
)

// Cap-table certification persistence (L20 phase 1). See deployments/migrations/000020 and
// LEGAL_L20_CAP_TABLE_CERTIFICATION_DESIGN.md.
//
// Every transition writes its history row and its outbox event in the SAME transaction as the status change. Anything that
// reads the ledger to certify or to gate first takes FOR SHARE locks on the entity's share classes, and
// EffectShareTransaction already holds FOR UPDATE on the class it changes, so a certification can never be approved on a
// ledger that an effecting transaction is changing underneath it, and the effect always sees (and invalidates) a
// certification that was approved before it.

type CapTableCertificationStore interface {
	SubmitCertification(ctx context.Context, snapshotID string, evidenceIDs []string, principalID string) (*domain.CapTableCertification, error)
	// DecideCertification approves (needs VERIFIED evidence, a manifest reference and an attestation: directive 083 C10) or rejects.
	DecideCertification(ctx context.Context, id, principalID string, approve bool, req domain.DecideCertificationRequest) (*domain.CapTableCertification, error)
	// SuspendCertification is the immediate protective suspension of reliance (directive 083 E4).
	SuspendCertification(ctx context.Context, id, principalID string, req domain.SuspendCertificationRequest) (*domain.CapTableCertification, error)
	// RequestRevocation is the maker step of a permanent revocation; ApproveRevocation is the checker step (directive 083 E4).
	RequestRevocation(ctx context.Context, id, principalID, reason string) (*domain.CapTableCertification, error)
	ApproveRevocation(ctx context.Context, id, principalID, reason string) (*domain.CapTableCertification, error)
	GetCertification(ctx context.Context, id string) (*domain.CapTableCertification, error)
	ListCertifications(ctx context.Context, legalEntityID string) ([]domain.CapTableCertification, error)
	CertificationHistory(ctx context.Context, id string) ([]domain.CertificationHistoryEntry, error)
	// CurrentCertification answers "is there a usable certification for this entity and date" without writing anything.
	CurrentCertification(ctx context.Context, legalEntityID, asOf string, maxAge time.Duration) (*domain.GateUsable, error)
}

var _ CapTableCertificationStore = (*PgStore)(nil)

type correlationKey struct{}

// WithCorrelationID carries the request's correlation id to store calls that write history and events themselves.
func WithCorrelationID(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, correlationKey{}, id)
}

func correlationFrom(ctx context.Context) string {
	v, _ := ctx.Value(correlationKey{}).(string)
	return v
}

const certColumns = `certification_id, tenant_id, legal_entity_id, TO_CHAR(as_of,'YYYY-MM-DD'), snapshot_id, snapshot_content_hash,
	snapshot_certified_by, ledger_fingerprint, status, submitted_by, submitted_at, COALESCE(decided_by,''), decided_at,
	COALESCE(decision_reason,''), invalidated_at, COALESCE(invalidated_by_txn_id,''), COALESCE(invalidation_reason,''),
	COALESCE(revoked_by,''), revoked_at, COALESCE(revoke_reason,''), row_version,
	COALESCE(population_manifest_ref,''), COALESCE(attestation_statement,''), COALESCE(suspended_by,''), suspended_at,
	COALESCE(suspend_reason,''), COALESCE(suspend_evidence_ref,''), COALESCE(revoke_requested_by,''), revoke_requested_at,
	COALESCE(revoke_request_reason,'')`

func scanCert(r rowScanner) (*domain.CapTableCertification, error) {
	var c domain.CapTableCertification
	var status string
	if err := r.Scan(&c.CertificationID, &c.TenantID, &c.LegalEntityID, &c.AsOf, &c.SnapshotID, &c.SnapshotContentHash,
		&c.SnapshotCertifiedBy, &c.LedgerFingerprint, &status, &c.SubmittedBy, &c.SubmittedAt, &c.DecidedBy, &c.DecidedAt,
		&c.DecisionReason, &c.InvalidatedAt, &c.InvalidatedByTxnID, &c.InvalidationReason,
		&c.RevokedBy, &c.RevokedAt, &c.RevokeReason, &c.RowVersion,
		&c.PopulationManifestRef, &c.AttestationStatement, &c.SuspendedBy, &c.SuspendedAt,
		&c.SuspendReason, &c.SuspendEvidenceRef, &c.RevokeRequestedBy, &c.RevokeRequestedAt, &c.RevokeRequestReason); err != nil {
		return nil, err
	}
	c.Status = domain.CertificationStatus(status)
	c.Evidence = []domain.CertificationEvidence{}
	return &c, nil
}

func loadCert(ctx context.Context, tx pgx.Tx, id string, forUpdate bool) (*domain.CapTableCertification, error) {
	q := `SELECT ` + certColumns + ` FROM cap_table_certifications WHERE certification_id = $1 AND tenant_id = $2`
	if forUpdate {
		q += ` FOR UPDATE`
	}
	c, err := scanCert(tx.QueryRow(ctx, q, id, middleware.GetTenantID(ctx)))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, domain.ErrCertificationNotFound
	}
	return c, err
}

// loadManifestCheck restores what the vault said about the manifest at approval from the append-only history. A
// certification with no recorded lookup keeps the default UNVERIFIED label.
func loadManifestCheck(ctx context.Context, tx pgx.Tx, c *domain.CapTableCertification) error {
	if c.PopulationManifestRef == "" {
		return nil
	}
	var check, reason *string
	err := tx.QueryRow(ctx, `SELECT detail->>'manifest_check', detail->>'manifest_check_reason' FROM cap_table_certification_history
		WHERE certification_id = $1 AND tenant_id = $2 AND action = 'APPROVE' ORDER BY row_version DESC LIMIT 1`,
		c.CertificationID, c.TenantID).Scan(&check, &reason)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if check != nil && *check == domain.CheckVerified {
		c.ManifestCheck = domain.CheckVerified
	}
	if reason != nil {
		c.ManifestCheckReason = *reason
	}
	return nil
}

// loadCertEvidence reads the cited references that are still visible: a reference whose evidence link has since been
// restricted is not disclosed (the same filter as every normal evidence read).
func loadCertEvidence(ctx context.Context, tx pgx.Tx, c *domain.CapTableCertification) error {
	rows, err := tx.Query(ctx, `SELECT ce.evidence_id, ce.document_check FROM cap_table_certification_evidence ce
		JOIN register_evidence_links l ON l.evidence_id = ce.evidence_id AND l.tenant_id = ce.tenant_id
		WHERE ce.certification_id = $1 AND ce.tenant_id = $2 AND l.link_status <> 'RESTRICTED' ORDER BY ce.evidence_id`,
		c.CertificationID, c.TenantID)
	if err != nil {
		return err
	}
	defer rows.Close()
	c.Evidence = []domain.CertificationEvidence{}
	for rows.Next() {
		var e domain.CertificationEvidence
		if err := rows.Scan(&e.EvidenceID, &e.DocumentCheck); err != nil {
			return err
		}
		c.Evidence = append(c.Evidence, e)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	c.Decorate()
	// After Decorate: it sets the default label, the history holds what the vault said at approval.
	if err := loadManifestCheck(ctx, tx, c); err != nil {
		return err
	}
	return nil
}

// lockEntityClasses takes FOR SHARE locks on the entity's share classes. EffectShareTransaction takes FOR UPDATE on the
// class it changes, so the two exclude each other.
func lockEntityClasses(ctx context.Context, tx pgx.Tx, legalEntityID string) error {
	rows, err := tx.Query(ctx, `SELECT share_class_id FROM share_classes WHERE tenant_id = $1 AND legal_entity_id = $2
		ORDER BY share_class_id FOR SHARE`, middleware.GetTenantID(ctx), legalEntityID)
	if err != nil {
		return err
	}
	rows.Close()
	return rows.Err()
}

// ledgerFingerprintTx computes the fingerprint of the entity's ledger as of a date.
func ledgerFingerprintTx(ctx context.Context, tx pgx.Tx, legalEntityID, asOf string) (string, error) {
	tenant := middleware.GetTenantID(ctx)
	rows, err := tx.Query(ctx, `SELECT txn_id, status, COALESCE(reverses_txn_id,'') FROM share_transactions
		WHERE tenant_id = $1 AND legal_entity_id = $2 AND status IN ('EFFECTIVE','REGISTERED','SUPERSEDED')
		  AND effective_date <= $3::date ORDER BY txn_id`, tenant, legalEntityID, asOf)
	if err != nil {
		return "", err
	}
	var txns []domain.FingerprintTxn
	for rows.Next() {
		var t domain.FingerprintTxn
		if err := rows.Scan(&t.TxnID, &t.Status, &t.ReversesTxnID); err != nil {
			rows.Close()
			return "", err
		}
		txns = append(txns, t)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return "", err
	}
	crows, err := tx.Query(ctx, `SELECT share_class_id, authorized_quantity, status FROM share_classes
		WHERE tenant_id = $1 AND legal_entity_id = $2 ORDER BY share_class_id`, tenant, legalEntityID)
	if err != nil {
		return "", err
	}
	defer crows.Close()
	var classes []domain.FingerprintClass
	for crows.Next() {
		var c domain.FingerprintClass
		if err := crows.Scan(&c.ShareClassID, &c.AuthorizedQuantity, &c.Status); err != nil {
			return "", err
		}
		classes = append(classes, c)
	}
	if err := crows.Err(); err != nil {
		return "", err
	}
	return domain.LedgerFingerprint(txns, classes), nil
}

func insertCertHistory(ctx context.Context, tx pgx.Tx, c *domain.CapTableCertification, action, actor, from string, detail map[string]interface{}) error {
	if detail == nil {
		detail = map[string]interface{}{}
	}
	body, err := json.Marshal(detail)
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `INSERT INTO cap_table_certification_history
		(certification_id, tenant_id, action, actor_id, from_status, to_status, row_version, correlation_id, detail)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9)`,
		c.CertificationID, c.TenantID, action, actor, from, string(c.Status), c.RowVersion, correlationFrom(ctx), body)
	return err
}

// CertificationEventPayload is the canonical constructor of every certification event's payload: ids, hashes, status and
// reason codes only.
func CertificationEventPayload(c *domain.CapTableCertification, from string, mod func(*events.CapTableCertificationPayload)) events.CapTableCertificationPayload {
	p := events.NewCapTableCertificationPayload(events.CapTableCertificationPayload{
		CertificationID: c.CertificationID, LegalEntityID: c.LegalEntityID, AsOf: c.AsOf, SnapshotID: c.SnapshotID,
		SnapshotContentHash: c.SnapshotContentHash, LedgerFingerprint: c.LedgerFingerprint, FromStatus: from,
		Status: string(c.Status), RowVersion: c.RowVersion, EvidenceCount: len(c.Evidence),
	})
	if mod != nil {
		mod(&p)
	}
	return p
}

func emitCert(ctx context.Context, tx pgx.Tx, eventType string, c *domain.CapTableCertification, from, actor string, mod func(*events.CapTableCertificationPayload)) error {
	return insertDraft(ctx, tx, EventDraft{
		EventType: eventType, AggregateType: "cap_table_certification", AggregateID: c.CertificationID, LegalEntityID: c.LegalEntityID,
		ActorID: actor, CorrelationID: correlationFrom(ctx), Payload: CertificationEventPayload(c, from, mod),
		AggregateRowVersion: rowVersionOf(c, c.CertificationID),
	})
}

// invalidateCert moves a CERTIFIED certification to INVALIDATED (history and event in the caller's transaction). The row
// must already be locked by the caller. actor is a person only for a gate self-heal never; it is the system label.
func invalidateCert(ctx context.Context, tx pgx.Tx, c *domain.CapTableCertification, causedByTxn, reasonCode, reasonText string) error {
	return invalidateCertDetail(ctx, tx, c, causedByTxn, reasonCode, reasonText, nil)
}

// invalidateCertDetail is invalidateCert with extra provenance in the history row (directive 083 C5 labels the human-recorded
// registry acknowledgement that caused it). The event payload still carries only ids, hashes and the reason code.
func invalidateCertDetail(ctx context.Context, tx pgx.Tx, c *domain.CapTableCertification, causedByTxn, reasonCode, reasonText string, extra map[string]interface{}) error {
	if err := tx.QueryRow(ctx, `UPDATE cap_table_certifications SET status = 'INVALIDATED', invalidated_at = clock_timestamp(),
		invalidated_by_txn_id = NULLIF($3,''), invalidation_reason = $4
		WHERE certification_id = $1 AND tenant_id = $2 AND status = 'CERTIFIED' RETURNING row_version, invalidated_at`,
		c.CertificationID, c.TenantID, causedByTxn, reasonText).Scan(&c.RowVersion, &c.InvalidatedAt); err != nil {
		return fmt.Errorf("invalidate certification: %w", err)
	}
	c.Status = domain.CertInvalidated
	c.InvalidatedByTxnID, c.InvalidationReason = causedByTxn, reasonText
	detail := map[string]interface{}{"reason_code": reasonCode, "reason": reasonText}
	for k, v := range extra {
		detail[k] = v
	}

	if causedByTxn != "" {
		detail["caused_by_txn_id"] = causedByTxn
	}
	if err := loadCertEvidence(ctx, tx, c); err != nil {
		return err
	}
	if err := insertCertHistory(ctx, tx, c, "INVALIDATE", domain.SystemRegisterChangeActor, string(domain.CertCertified), detail); err != nil {
		return err
	}
	return emitCert(ctx, tx, events.CapTableCertificationInvalidated, c, string(domain.CertCertified), domain.SystemRegisterChangeActor,
		func(p *events.CapTableCertificationPayload) { p.ReasonCode = reasonCode; p.CausedByTxnID = causedByTxn })
}

// invalidateOnEffect runs inside EffectShareTransaction's transaction, after it holds the class lock: every CERTIFIED
// certification of the entity dated on or after the effective date of the transaction is invalidated (history, event, same
// transaction). A rolled-back effect leaves no invalidation behind. The S2 registry callback never reaches this code.
func invalidateOnEffect(ctx context.Context, tx pgx.Tx, t *domain.ShareTransaction) error {
	rows, err := tx.Query(ctx, `SELECT `+certColumns+` FROM cap_table_certifications
		WHERE tenant_id = $1 AND legal_entity_id = $2 AND status = 'CERTIFIED' AND as_of >= $3::date ORDER BY certification_id FOR UPDATE`,
		middleware.GetTenantID(ctx), t.LegalEntityID, t.EffectiveDate)
	if err != nil {
		return err
	}
	var certs []*domain.CapTableCertification
	for rows.Next() {
		c, err := scanCert(rows)
		if err != nil {
			rows.Close()
			return err
		}
		certs = append(certs, c)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, c := range certs {
		if err := invalidateCert(ctx, tx, c, t.TxnID, events.ReasonRegisterChange,
			"a share transaction took effect on or before the certified date"); err != nil {
			return err
		}
	}
	return nil
}

func (s *PgStore) SubmitCertification(ctx context.Context, snapshotID string, evidenceIDs []string, principalID string) (*domain.CapTableCertification, error) {
	if len(evidenceIDs) == 0 {
		return nil, domain.ErrCertificationNoEvidence
	}
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	tenant := middleware.GetTenantID(ctx)

	snap, err := scanSnapshot(tx.QueryRow(ctx, `SELECT `+snapshotColumns+` FROM ownership_snapshots WHERE snapshot_id = $1 AND tenant_id = $2`, snapshotID, tenant))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, domain.ErrSnapshotNotFound
	}
	if err != nil {
		return nil, err
	}
	if err := lockEntityClasses(ctx, tx, snap.LegalEntityID); err != nil {
		return nil, err
	}
	if err := markCurrency(ctx, tx, []*domain.OwnershipSnapshot{snap}); err != nil {
		return nil, err
	}
	if !snap.Current {
		return nil, domain.ErrCertificationStale
	}
	fp, err := ledgerFingerprintTx(ctx, tx, snap.LegalEntityID, snap.AsOf)
	if err != nil {
		return nil, err
	}

	// An open certification for this entity and date: a PROPOSED one is superseded by this proposal; a CERTIFIED one that is
	// no longer true is invalidated here; a CERTIFIED one that is still true must be revoked first (a proposal never quietly
	// removes a certification that a gate may be relying on).
	var openID string
	if err := tx.QueryRow(ctx, `SELECT certification_id FROM cap_table_certifications WHERE tenant_id = $1 AND legal_entity_id = $2
		AND as_of = $3::date AND status IN ('PROPOSED','CERTIFIED') FOR UPDATE`, tenant, snap.LegalEntityID, snap.AsOf).Scan(&openID); err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return nil, err
	}
	if openID != "" {
		open, err := loadCert(ctx, tx, openID, true)
		if err != nil {
			return nil, err
		}
		switch open.Status {
		case domain.CertCertified:
			if open.LedgerFingerprint == fp {
				return nil, domain.ErrCertificationOpen
			}
			if err := invalidateCert(ctx, tx, open, "", events.ReasonLedgerFingerprintOff, "ledger fingerprint no longer matches the register"); err != nil {
				return nil, err
			}
		case domain.CertProposed:
			if err := tx.QueryRow(ctx, `UPDATE cap_table_certifications SET status = 'SUPERSEDED', superseded_at = clock_timestamp()
				WHERE certification_id = $1 AND tenant_id = $2 AND status = 'PROPOSED' RETURNING row_version`, open.CertificationID, tenant).Scan(&open.RowVersion); err != nil {
				return nil, err
			}
			open.Status = domain.CertSuperseded
			if err := insertCertHistory(ctx, tx, open, "SUPERSEDE", principalID, string(domain.CertProposed),
				map[string]interface{}{"superseded_by_snapshot_id": snap.SnapshotID}); err != nil {
				return nil, err
			}
		}
	}

	// Evidence references: the evidence must exist for this entity and not be restricted. document_check is copied as it is.
	seen := map[string]bool{}
	var ev []domain.CertificationEvidence
	for _, raw := range evidenceIDs {
		id := strings.TrimSpace(raw)
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		var check string
		err := tx.QueryRow(ctx, `SELECT document_check FROM register_evidence_links WHERE tenant_id = $1 AND evidence_id = $2
			AND legal_entity_id = $3 AND link_status = 'ACTIVE'`, tenant, id, snap.LegalEntityID).Scan(&check)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, domain.ErrCertificationEvidence
		}
		if err != nil {
			return nil, err
		}
		ev = append(ev, domain.CertificationEvidence{EvidenceID: id, DocumentCheck: check})
	}
	if len(ev) == 0 {
		return nil, domain.ErrCertificationNoEvidence
	}

	c := &domain.CapTableCertification{
		CertificationID: "ctc-" + uuid.NewString(), TenantID: tenant, LegalEntityID: snap.LegalEntityID, AsOf: snap.AsOf,
		SnapshotID: snap.SnapshotID, SnapshotContentHash: snap.ContentHash, SnapshotCertifiedBy: snap.CertifiedBy,
		LedgerFingerprint: fp, Status: domain.CertProposed, SubmittedBy: principalID, Evidence: ev,
	}
	if err := tx.QueryRow(ctx, `INSERT INTO cap_table_certifications (certification_id, tenant_id, legal_entity_id, as_of, snapshot_id,
		snapshot_content_hash, snapshot_certified_by, ledger_fingerprint, scope_statement, submitted_by)
		VALUES ($1,$2,$3,$4::date,$5,$6,$7,$8,$9,$10) RETURNING submitted_at, row_version`,
		c.CertificationID, tenant, c.LegalEntityID, c.AsOf, c.SnapshotID, c.SnapshotContentHash, c.SnapshotCertifiedBy,
		c.LedgerFingerprint, domain.CertificationScopeStatement, principalID).Scan(&c.SubmittedAt, &c.RowVersion); err != nil {
		if isUniqueViolation(err, "uq_cap_cert_open") {
			return nil, domain.ErrCertificationOpen
		}
		return nil, fmt.Errorf("insert cap table certification: %w", err)
	}
	for _, e := range ev {
		if _, err := tx.Exec(ctx, `INSERT INTO cap_table_certification_evidence (certification_id, tenant_id, evidence_id, document_check, attached_by)
			VALUES ($1,$2,$3,$4,$5)`, c.CertificationID, tenant, e.EvidenceID, e.DocumentCheck, principalID); err != nil {
			return nil, err
		}
	}
	if err := insertCertHistory(ctx, tx, c, "SUBMIT", principalID, "", map[string]interface{}{"snapshot_id": c.SnapshotID, "evidence_count": len(ev)}); err != nil {
		return nil, err
	}
	if err := emitCert(ctx, tx, events.CapTableCertificationSubmitted, c, "", principalID, nil); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	c.Decorate()
	return c, nil
}

// DecideCertification approves or rejects a PROPOSED certification. The checker must differ from the maker and from the
// snapshot's certifier. Approval re-verifies the ledger under the class locks: a certification is never approved on a
// ledger that has moved since it was proposed.
func (s *PgStore) DecideCertification(ctx context.Context, id, principalID string, approve bool, req domain.DecideCertificationRequest) (*domain.CapTableCertification, error) {
	reason := req.Reason
	if !approve && strings.TrimSpace(reason) == "" {
		return nil, domain.ErrCertificationReason
	}
	manifest, attestation := strings.TrimSpace(req.PopulationManifestRef), strings.TrimSpace(req.AttestationStatement)
	if approve {
		if manifest == "" {
			return nil, domain.ErrCertificationManifestRequired
		}
		if attestation == "" {
			return nil, domain.ErrCertificationAttestation
		}
	}
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	head, err := loadCert(ctx, tx, id, false)
	if err != nil {
		return nil, err
	}
	if err := lockEntityClasses(ctx, tx, head.LegalEntityID); err != nil {
		return nil, err
	}
	c, err := loadCert(ctx, tx, id, true)
	if err != nil {
		return nil, err
	}
	if err := CheckExpectedVersion(ctx, c.RowVersion); err != nil {
		return nil, err
	}
	if c.Status != domain.CertProposed {
		return nil, domain.ErrCertificationStatus
	}
	if !domain.DistinctPrincipals(principalID, c.SubmittedBy, c.SnapshotCertifiedBy) {
		return nil, domain.ErrCertificationChecker
	}
	if approve {
		// Directive 083 C2 (Q13, decided 29 Dec 2026): executors of counted transactions cannot certify. Executor means the
		// person who took the transaction into effect (effected_by), not the person who registered it, over the same
		// population the ledger fingerprint counts. Proposers and approvers are NOT excluded, and "where conflict applies" is not defined, so nothing wider
		// is enforced. Rejecting is not certifying and stays open to anyone independent of the maker.
		var executed bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM share_transactions
			WHERE tenant_id = $1 AND legal_entity_id = $2 AND status IN ('EFFECTIVE','REGISTERED','SUPERSEDED')
			  AND effective_date <= $3::date
			  AND lower(btrim(effected_by)) = $4)`,
			c.TenantID, c.LegalEntityID, c.AsOf, domain.NormalizeSubject(principalID)).Scan(&executed); err != nil {
			return nil, err
		}
		if executed {
			return nil, domain.ErrCertificationExecutor
		}
	}
	to, action, eventType := domain.CertRejected, "REJECT", events.CapTableCertificationRejected
	if approve {
		// Directive 083 C10: at least one cited evidence reference must be VERIFIED against the document vault now (the link
		// must still be ACTIVE and its recorded check VERIFIED). NOT_CHECKED evidence, including everything attached while the
		// vault is not configured, cannot support a CERTIFIED state: the approve path refuses rather than passes.
		var verified int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM cap_table_certification_evidence ce
			JOIN register_evidence_links l ON l.evidence_id = ce.evidence_id AND l.tenant_id = ce.tenant_id
			WHERE ce.certification_id = $1 AND ce.tenant_id = $2 AND ce.document_check = 'VERIFIED'
			  AND l.link_status = 'ACTIVE' AND l.document_check = 'VERIFIED'`, c.CertificationID, c.TenantID).Scan(&verified); err != nil {
			return nil, err
		}
		if verified == 0 {
			return nil, domain.ErrCertificationEvidenceUnverified
		}
		fp, err := ledgerFingerprintTx(ctx, tx, c.LegalEntityID, c.AsOf)
		if err != nil {
			return nil, err
		}
		snap, err := scanSnapshot(tx.QueryRow(ctx, `SELECT `+snapshotColumns+` FROM ownership_snapshots WHERE snapshot_id = $1 AND tenant_id = $2`, c.SnapshotID, c.TenantID))
		if err != nil {
			return nil, err
		}
		if err := markCurrency(ctx, tx, []*domain.OwnershipSnapshot{snap}); err != nil {
			return nil, err
		}
		if fp != c.LedgerFingerprint || !snap.Current {
			return nil, domain.ErrCertificationStale
		}
		to, action, eventType = domain.CertCertified, "APPROVE", events.CapTableCertificationCertified
	}
	if !approve {
		manifest, attestation = "", ""
	}
	if err := tx.QueryRow(ctx, `UPDATE cap_table_certifications SET status = $3, decided_by = $4, decided_at = clock_timestamp(),
		decision_reason = NULLIF($5,''), population_manifest_ref = NULLIF($6,''), attestation_statement = NULLIF($7,'')
		WHERE certification_id = $1 AND tenant_id = $2 AND status = 'PROPOSED'
		RETURNING decided_at, row_version`, c.CertificationID, c.TenantID, string(to), principalID, strings.TrimSpace(reason), manifest, attestation).
		Scan(&c.DecidedAt, &c.RowVersion); err != nil {
		return nil, fmt.Errorf("decide cap table certification: %w", err)
	}
	c.Status, c.DecidedBy, c.DecisionReason = to, principalID, strings.TrimSpace(reason)
	c.PopulationManifestRef, c.AttestationStatement = manifest, attestation
	if err := loadCertEvidence(ctx, tx, c); err != nil {
		return nil, err
	}
	detail := map[string]interface{}{"reason": c.DecisionReason}
	if approve {
		detail["population_manifest_ref"], detail["attestation_statement"] = manifest, attestation
		detail["manifest_check"], c.ManifestCheck = "UNVERIFIED", "UNVERIFIED"
		if l := req.ManifestLookup; l != nil {
			if l.Check == domain.CheckVerified {
				detail["manifest_check"], c.ManifestCheck = domain.CheckVerified, domain.CheckVerified
			} else {
				detail["manifest_check_reason"], c.ManifestCheckReason = l.Reason, l.Reason
			}
			detail["manifest_lookup"] = l.Detail
		} else {
			detail["manifest_check_reason"], c.ManifestCheckReason = "NOT_LOOKED_UP", "NOT_LOOKED_UP"
		}
	}
	if err := insertCertHistory(ctx, tx, c, action, principalID, string(domain.CertProposed), detail); err != nil {

		return nil, err
	}
	if err := emitCert(ctx, tx, eventType, c, string(domain.CertProposed), principalID,
		func(p *events.CapTableCertificationPayload) { p.ReasonRecorded = c.DecisionReason != "" }); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return c, nil
}

// lockCertForChange loads a certification FOR UPDATE and checks expected_version.
func lockCertForChange(ctx context.Context, tx pgx.Tx, id string) (*domain.CapTableCertification, error) {
	c, err := loadCert(ctx, tx, id, true)
	if err != nil {
		return nil, err
	}
	if err := CheckExpectedVersion(ctx, c.RowVersion); err != nil {
		return nil, err
	}
	return c, nil
}

// SuspendCertification is the protective suspension of reliance (directive 083 E4): immediate, by an authorised officer, a reason
// and an evidence reference are mandatory, and it is never undone in place (no reinstatement: a second person approves the
// revocation, or a new independent certification replaces it). The certification row and its history are kept.
func (s *PgStore) SuspendCertification(ctx context.Context, id, principalID string, req domain.SuspendCertificationRequest) (*domain.CapTableCertification, error) {
	reason, evRef := strings.TrimSpace(req.Reason), strings.TrimSpace(req.EvidenceRef)
	if reason == "" || evRef == "" {
		return nil, domain.ErrSuspendEvidenceRequired
	}
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	c, err := lockCertForChange(ctx, tx, id)
	if err != nil {
		return nil, err
	}
	if c.Status != domain.CertCertified {
		return nil, domain.ErrCertificationStatus
	}
	if err := tx.QueryRow(ctx, `UPDATE cap_table_certifications SET status = 'SUSPENDED', suspended_by = $3, suspended_at = clock_timestamp(),
		suspend_reason = $4, suspend_evidence_ref = $5 WHERE certification_id = $1 AND tenant_id = $2 AND status = 'CERTIFIED'
		RETURNING suspended_at, row_version`, c.CertificationID, c.TenantID, principalID, reason, evRef).Scan(&c.SuspendedAt, &c.RowVersion); err != nil {
		return nil, fmt.Errorf("suspend cap table certification: %w", err)
	}
	c.Status, c.SuspendedBy, c.SuspendReason, c.SuspendEvidenceRef = domain.CertSuspended, principalID, reason, evRef
	if err := loadCertEvidence(ctx, tx, c); err != nil {
		return nil, err
	}
	if err := insertCertHistory(ctx, tx, c, "SUSPEND", principalID, string(domain.CertCertified),
		map[string]interface{}{"reason": reason, "evidence_ref": evRef, "reason_code": events.ReasonProtectiveSuspension, "independent_review": "REQUIRED"}); err != nil {
		return nil, err
	}
	if err := emitCert(ctx, tx, events.CapTableCertificationSuspended, c, string(domain.CertCertified), principalID,
		func(p *events.CapTableCertificationPayload) { p.ReasonCode = events.ReasonProtectiveSuspension; p.ReasonRecorded = true }); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return c, nil
}

// RequestRevocation is the MAKER step of a permanent revocation (CAP_TABLE_CERTIFICATION_REVOKE). The status does not change
// and reliance is unchanged by it (suspension is the immediate protective step); a second person approves with
// ApproveRevocation (CAP_TABLE_CERTIFICATION_REVOKE_APPROVE).
func (s *PgStore) RequestRevocation(ctx context.Context, id, principalID, reason string) (*domain.CapTableCertification, error) {
	reason = strings.TrimSpace(reason)
	if reason == "" {
		return nil, domain.ErrCertificationReason
	}
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	c, err := lockCertForChange(ctx, tx, id)
	if err != nil {
		return nil, err
	}
	if c.Status != domain.CertCertified && c.Status != domain.CertSuspended {
		return nil, domain.ErrCertificationStatus
	}
	if c.RevokeRequestedBy != "" {
		return nil, domain.ErrRevocationAlreadyRequested
	}
	if err := tx.QueryRow(ctx, `UPDATE cap_table_certifications SET revoke_requested_by = $3, revoke_requested_at = clock_timestamp(),
		revoke_request_reason = $4 WHERE certification_id = $1 AND tenant_id = $2 AND status IN ('CERTIFIED','SUSPENDED')
		AND revoke_requested_at IS NULL RETURNING revoke_requested_at, row_version`,
		c.CertificationID, c.TenantID, principalID, reason).Scan(&c.RevokeRequestedAt, &c.RowVersion); err != nil {
		return nil, fmt.Errorf("request cap table certification revocation: %w", err)
	}
	c.RevokeRequestedBy, c.RevokeRequestReason = principalID, reason
	if err := loadCertEvidence(ctx, tx, c); err != nil {
		return nil, err
	}
	if err := insertCertHistory(ctx, tx, c, "REVOKE_REQUEST", principalID, string(c.Status), map[string]interface{}{"reason": reason}); err != nil {
		return nil, err
	}
	if err := emitCert(ctx, tx, events.CapTableCertificationRevocationRequested, c, string(c.Status), principalID,
		func(p *events.CapTableCertificationPayload) { p.ReasonRecorded = true }); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return c, nil
}

// ApproveRevocation is the CHECKER step: it needs a prior request, a different person from the requester and from whoever
// suspended the certification, and moves it to REVOKED. The certification, its evidence and its history are never erased.
func (s *PgStore) ApproveRevocation(ctx context.Context, id, principalID, reason string) (*domain.CapTableCertification, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	c, err := lockCertForChange(ctx, tx, id)
	if err != nil {
		return nil, err
	}
	if c.Status != domain.CertCertified && c.Status != domain.CertSuspended {
		return nil, domain.ErrCertificationStatus
	}
	if c.RevokeRequestedBy == "" {
		return nil, domain.ErrRevocationNotRequested
	}
	if !domain.DistinctPrincipals(principalID, c.RevokeRequestedBy, c.SuspendedBy) {
		return nil, domain.ErrRevocationChecker
	}
	reason = strings.TrimSpace(reason)
	if reason == "" {
		reason = c.RevokeRequestReason
	}
	from := string(c.Status)
	if err := tx.QueryRow(ctx, `UPDATE cap_table_certifications SET status = 'REVOKED', revoked_by = $3, revoked_at = clock_timestamp(), revoke_reason = $4
		WHERE certification_id = $1 AND tenant_id = $2 AND status IN ('CERTIFIED','SUSPENDED') RETURNING revoked_at, row_version`,
		c.CertificationID, c.TenantID, principalID, reason).Scan(&c.RevokedAt, &c.RowVersion); err != nil {
		return nil, fmt.Errorf("revoke cap table certification: %w", err)
	}
	c.Status, c.RevokedBy, c.RevokeReason = domain.CertRevoked, principalID, reason
	if err := loadCertEvidence(ctx, tx, c); err != nil {
		return nil, err
	}
	if err := insertCertHistory(ctx, tx, c, "REVOKE", principalID, from,
		map[string]interface{}{"reason": reason, "requested_by": c.RevokeRequestedBy, "suspended_by": c.SuspendedBy}); err != nil {
		return nil, err
	}
	if err := emitCert(ctx, tx, events.CapTableCertificationRevoked, c, from, principalID,
		func(p *events.CapTableCertificationPayload) { p.ReasonRecorded = true }); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return c, nil
}

func (s *PgStore) GetCertification(ctx context.Context, id string) (*domain.CapTableCertification, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	c, err := loadCert(ctx, tx, id, false)
	if err != nil {
		return nil, err
	}
	if err := loadCertEvidence(ctx, tx, c); err != nil {
		return nil, err
	}
	return c, nil
}

func (s *PgStore) ListCertifications(ctx context.Context, legalEntityID string) ([]domain.CapTableCertification, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	rows, err := tx.Query(ctx, `SELECT `+certColumns+` FROM cap_table_certifications WHERE tenant_id = $1 AND legal_entity_id = $2
		ORDER BY as_of DESC, submitted_at DESC LIMIT 200`, middleware.GetTenantID(ctx), legalEntityID)
	if err != nil {
		return nil, err
	}
	var ptrs []*domain.CapTableCertification
	for rows.Next() {
		c, err := scanCert(rows)
		if err != nil {
			rows.Close()
			return nil, err
		}
		ptrs = append(ptrs, c)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := make([]domain.CapTableCertification, 0, len(ptrs))
	for _, c := range ptrs {
		if err := loadCertEvidence(ctx, tx, c); err != nil {
			return nil, err
		}
		out = append(out, *c)
	}
	return out, nil
}

func (s *PgStore) CertificationHistory(ctx context.Context, id string) ([]domain.CertificationHistoryEntry, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := loadCert(ctx, tx, id, false); err != nil {
		return nil, err
	}
	rows, err := tx.Query(ctx, `SELECT audit_id, certification_id, action, actor_id, from_status, to_status, row_version, correlation_id, detail, at
		FROM cap_table_certification_history WHERE certification_id = $1 AND tenant_id = $2 ORDER BY audit_id`, id, middleware.GetTenantID(ctx))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []domain.CertificationHistoryEntry{}
	for rows.Next() {
		var e domain.CertificationHistoryEntry
		var detail []byte
		if err := rows.Scan(&e.AuditID, &e.CertificationID, &e.Action, &e.ActorID, &e.FromStatus, &e.ToStatus, &e.RowVersion, &e.CorrelationID, &detail, &e.At); err != nil {
			return nil, err
		}
		_ = json.Unmarshal(detail, &e.Detail)
		out = append(out, e)
	}
	return out, rows.Err()
}

func (s *PgStore) CurrentCertification(ctx context.Context, legalEntityID, asOf string, maxAge time.Duration) (*domain.GateUsable, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	return gateCheckTx(ctx, tx, legalEntityID, asOf, maxAge, time.Now(), false)
}

// ---- the gate ----

// gateCheckTx is the single implementation of the gate check. It never trusts the stored status alone: it recomputes the
// ledger fingerprint and the snapshot drift now. heal=true (enforcing gate) locks the entity's classes and, when a CERTIFIED
// row is found stale, records the invalidation in the same transaction (self-healing). Any error is returned to the caller,
// who must refuse (fail closed).
func gateCheckTx(ctx context.Context, tx pgx.Tx, legalEntityID, asOf string, maxAge time.Duration, now time.Time, heal bool) (*domain.GateUsable, error) {
	res := &domain.GateUsable{LegalEntityID: legalEntityID, AsOf: asOf, ReasonCodes: []string{}, HolderIdentity: "UNVERIFIED", RegistryAccept: "NOT_CONNECTED"}
	if heal {
		if err := lockEntityClasses(ctx, tx, legalEntityID); err != nil {
			return nil, err
		}
	}
	q := `SELECT ` + certColumns + ` FROM cap_table_certifications WHERE tenant_id = $1 AND legal_entity_id = $2 AND as_of = $3::date
		ORDER BY (status IN ('PROPOSED','CERTIFIED')) DESC, submitted_at DESC LIMIT 1`
	if heal {
		q += ` FOR UPDATE`
	}
	c, err := scanCert(tx.QueryRow(ctx, q, middleware.GetTenantID(ctx), legalEntityID, asOf))
	if errors.Is(err, pgx.ErrNoRows) {
		res.ReasonCodes = append(res.ReasonCodes, domain.GateCodeRequired)
		return res, nil
	}
	if err != nil {
		return nil, err
	}
	res.CertificationID, res.Status = c.CertificationID, string(c.Status)
	if c.Status != domain.CertCertified {
		res.ReasonCodes = append(res.ReasonCodes, domain.GateCodeStatusPrefix+strings.ToLower(string(c.Status)))
		return res, nil
	}
	fp, err := ledgerFingerprintTx(ctx, tx, legalEntityID, asOf)
	if err != nil {
		return nil, err
	}
	snap, err := scanSnapshot(tx.QueryRow(ctx, `SELECT `+snapshotColumns+` FROM ownership_snapshots WHERE snapshot_id = $1 AND tenant_id = $2`, c.SnapshotID, c.TenantID))
	if err != nil {
		return nil, err
	}
	if err := markCurrency(ctx, tx, []*domain.OwnershipSnapshot{snap}); err != nil {
		return nil, err
	}
	var stale []string
	if fp != c.LedgerFingerprint {
		stale = append(stale, "ledger_fingerprint_changed")
	}
	if !snap.Current {
		stale = append(stale, "snapshot_drift")
	}
	if len(stale) > 0 {
		res.ReasonCodes = append(res.ReasonCodes, domain.GateCodeStale)
		res.ReasonCodes = append(res.ReasonCodes, stale...)
		if heal {
			if err := invalidateCert(ctx, tx, c, "", events.ReasonLedgerFingerprintOff, "found stale at gate time: "+strings.Join(stale, ", ")); err != nil {
				return nil, err
			}
			res.Healed, res.Status = true, string(domain.CertInvalidated)
		}
		return res, nil
	}
	if maxAge > 0 && c.DecidedAt != nil && now.Sub(*c.DecidedAt) > maxAge {
		res.ReasonCodes = append(res.ReasonCodes, domain.GateCodeExpired)
		return res, nil
	}
	res.Usable = true
	return res, nil
}

// CapTableGateRequest asks ExecuteAction to run the gate inside its own transaction, under the action row lock, so the
// check and the act cannot be separated by a register change. The store fills Result (and Err when the check could not be
// made). Enforce=false is shadow mode: the check runs and is recorded, and the action is never refused for it.
type CapTableGateRequest struct {
	Enforce     bool
	ActionTypes map[string]bool
	MaxAge      time.Duration
	Now         func() time.Time
	// Contain is consulted before the certification is read (directive 083 C7): while containment applies to the entity (a
	// per-entity switch of the OWNERSHIP_SNAPSHOT_CERTIFICATION class, or a tenant-wide switch) an existing CERTIFIED
	// certification cannot satisfy the gate. A nil error lets the check proceed. nil Contain is treated as "containment cannot
	// be determined": the enforcing gate fails closed.
	Contain func(ctx context.Context, legalEntityID string) error

	Result *domain.GateUsable
	Err    error
}

type gateKey struct{}

func WithCapTableGate(ctx context.Context, r *CapTableGateRequest) context.Context {
	return context.WithValue(ctx, gateKey{}, r)
}

func capTableGateFrom(ctx context.Context) *CapTableGateRequest {
	r, _ := ctx.Value(gateKey{}).(*CapTableGateRequest)
	return r
}

// CapTableGateRefusal is returned by ExecuteAction when the enforcing gate refuses the action.
type CapTableGateRefusal struct{ Usable domain.GateUsable }

func (e *CapTableGateRefusal) Error() string {
	return "cap table certification gate refused: " + strings.Join(e.Usable.ReasonCodes, ",")
}

// Code is the primary refusal code.
func (e *CapTableGateRefusal) Code() string {
	if len(e.Usable.ReasonCodes) == 0 {
		return domain.GateCodeRequired
	}
	return e.Usable.ReasonCodes[0]
}

// CapTableGateContained is returned by the enforcing gate while containment applies (directive 083 C7). Err is the guard's
// answer: a *containment.ContainedError (423 containment_active) or any other error (the switch state is unknown: 503).
type CapTableGateContained struct{ Err error }

func (e *CapTableGateContained) Error() string { return "cap table gate refused under containment: " + e.Err.Error() }
func (e *CapTableGateContained) Unwrap() error { return e.Err }

// CapTableGateUnavailable means the check could not be made; the enforcing gate fails closed.
type CapTableGateUnavailable struct{ Err error }

func (e *CapTableGateUnavailable) Error() string { return "cap table gate unavailable: " + e.Err.Error() }
func (e *CapTableGateUnavailable) Unwrap() error { return e.Err }

var shadowWouldBlock atomic.Int64

// ShadowWouldBlockCount is how many gated actions the shadow gate would have refused since the process started.
func ShadowWouldBlockCount() int64 { return shadowWouldBlock.Load() }

// applyCapTableGate runs the gate for one action inside ExecuteAction's transaction, under a savepoint so that a failing
// check (for example a missing table) cannot poison the action's transaction in shadow mode. It returns nil to let the
// action proceed.
func applyCapTableGate(ctx context.Context, tx pgx.Tx, gr *CapTableGateRequest, entityID, asOf string) error {
	now := time.Now()
	if gr.Now != nil {
		now = gr.Now()
	}
	// C7: containment first. It is evaluated live on every call, so restoring the switch makes the certification usable again
	// subject to the normal freshness, revocation and quarantine checks below (re-evaluation on restore).
	var cerr error = errors.New("containment state not wired")
	if gr.Contain != nil {
		cerr = gr.Contain(ctx, entityID)
	}
	if cerr != nil {
		gr.Result = &domain.GateUsable{LegalEntityID: entityID, AsOf: asOf, ReasonCodes: []string{domain.GateCodeContained},
			HolderIdentity: "UNVERIFIED", RegistryAccept: "NOT_CONNECTED"}
		gr.Err = cerr
		if gr.Enforce {
			return &CapTableGateContained{Err: cerr}
		}
		shadowWouldBlock.Add(1)
		return nil
	}
	sub, err := tx.Begin(ctx)

	if err != nil {
		gr.Err = err
		if gr.Enforce {
			return &CapTableGateUnavailable{Err: err}
		}
		return nil
	}
	res, err := gateCheckTx(ctx, sub, entityID, asOf, gr.MaxAge, now, gr.Enforce)
	if err != nil {
		_ = sub.Rollback(ctx)
		gr.Err = err
		if gr.Enforce {
			return &CapTableGateUnavailable{Err: err}
		}
		return nil
	}
	gr.Result = res
	if err := sub.Commit(ctx); err != nil {
		gr.Err = err
		if gr.Enforce {
			return &CapTableGateUnavailable{Err: err}
		}
		return nil
	}
	if res.Usable {
		return nil
	}
	if !gr.Enforce {
		shadowWouldBlock.Add(1)
		return nil
	}
	return &CapTableGateRefusal{Usable: *res}
}

// CapTableGateRequestFrom exposes the gate request attached to ctx, so a test double standing in for the store can assert
// what the handler asked the store to enforce.
func CapTableGateRequestFrom(ctx context.Context) *CapTableGateRequest { return capTableGateFrom(ctx) }

// invalidateOnRegistryRejection (directive 083 C5) runs in the transaction that records a human-attested REJECTED registry
// acknowledgement. Every CERTIFIED certification of the entity that relies on the rejected holdings is moved to INVALIDATED
// with reason code REGISTRY_REJECTION_CONFLICT (history kept, event emitted), so reliance stops pending independent
// reconciliation and a NEW independent certification is required. Reliance means: for a rejected share transaction (always a
// counted EFFECTIVE or REGISTERED one, lockFilingSubject refuses anything else) the certifications dated on or after its
// effective date; for a rejected share class every certification of the entity. Certifications that cannot rely on the
// rejected change, and every other state (PROPOSED, REJECTED, REVOKED, ...), are untouched. The provenance is labelled in the
// history row: a human-recorded acknowledgement, not a registry callback, and not verified against the registry.
func invalidateOnRegistryRejection(ctx context.Context, tx pgx.Tx, subject domain.ShareFilingSubject, subjectID, legalEntityID, filingID, recordedBy string) error {
	tenant := middleware.GetTenantID(ctx)
	q := `SELECT ` + certColumns + ` FROM cap_table_certifications WHERE tenant_id = $1 AND legal_entity_id = $2 AND status = 'CERTIFIED'`
	args := []interface{}{tenant, legalEntityID}
	causedBy := ""
	if subject == domain.ShareFilingSubjectTxn {
		var eff string
		if err := tx.QueryRow(ctx, `SELECT TO_CHAR(effective_date,'YYYY-MM-DD') FROM share_transactions WHERE tenant_id = $1 AND txn_id = $2`,
			tenant, subjectID).Scan(&eff); err != nil {
			return err
		}
		q += ` AND as_of >= $3::date`
		args = append(args, eff)
		causedBy = subjectID
	}
	rows, err := tx.Query(ctx, q+` ORDER BY certification_id FOR UPDATE`, args...)
	if err != nil {
		return err
	}
	var certs []*domain.CapTableCertification
	for rows.Next() {
		c, err := scanCert(rows)
		if err != nil {
			rows.Close()
			return err
		}
		certs = append(certs, c)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, c := range certs {
		if err := invalidateCertDetail(ctx, tx, c, causedBy, events.ReasonRegistryRejectionConflict,
			"a registry rejection was recorded against holdings this certification relies on; independent reconciliation and a new certification are required",
			map[string]interface{}{
				"provenance": "HUMAN_RECORDED_REGISTRY_ACKNOWLEDGEMENT", "registry_verification": "NOT_CONNECTED",
				"rejected_filing_id": filingID, "rejected_subject_type": string(subject), "rejected_subject_id": subjectID,
				"acknowledgement_recorded_by": recordedBy,
			}); err != nil {
			return err
		}
	}
	return nil
}
