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
	DecideCertification(ctx context.Context, id, principalID string, approve bool, reason string) (*domain.CapTableCertification, error)
	RevokeCertification(ctx context.Context, id, principalID, reason string) (*domain.CapTableCertification, error)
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
	COALESCE(revoked_by,''), revoked_at, COALESCE(revoke_reason,''), row_version`

func scanCert(r rowScanner) (*domain.CapTableCertification, error) {
	var c domain.CapTableCertification
	var status string
	if err := r.Scan(&c.CertificationID, &c.TenantID, &c.LegalEntityID, &c.AsOf, &c.SnapshotID, &c.SnapshotContentHash,
		&c.SnapshotCertifiedBy, &c.LedgerFingerprint, &status, &c.SubmittedBy, &c.SubmittedAt, &c.DecidedBy, &c.DecidedAt,
		&c.DecisionReason, &c.InvalidatedAt, &c.InvalidatedByTxnID, &c.InvalidationReason,
		&c.RevokedBy, &c.RevokedAt, &c.RevokeReason, &c.RowVersion); err != nil {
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
	})
}

// invalidateCert moves a CERTIFIED certification to INVALIDATED (history and event in the caller's transaction). The row
// must already be locked by the caller. actor is a person only for a gate self-heal never; it is the system label.
func invalidateCert(ctx context.Context, tx pgx.Tx, c *domain.CapTableCertification, causedByTxn, reasonCode, reasonText string) error {
	if err := tx.QueryRow(ctx, `UPDATE cap_table_certifications SET status = 'INVALIDATED', invalidated_at = clock_timestamp(),
		invalidated_by_txn_id = NULLIF($3,''), invalidation_reason = $4
		WHERE certification_id = $1 AND tenant_id = $2 AND status = 'CERTIFIED' RETURNING row_version, invalidated_at`,
		c.CertificationID, c.TenantID, causedByTxn, reasonText).Scan(&c.RowVersion, &c.InvalidatedAt); err != nil {
		return fmt.Errorf("invalidate certification: %w", err)
	}
	c.Status = domain.CertInvalidated
	c.InvalidatedByTxnID, c.InvalidationReason = causedByTxn, reasonText
	detail := map[string]interface{}{"reason_code": reasonCode, "reason": reasonText}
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
func (s *PgStore) DecideCertification(ctx context.Context, id, principalID string, approve bool, reason string) (*domain.CapTableCertification, error) {
	if !approve && strings.TrimSpace(reason) == "" {
		return nil, domain.ErrCertificationReason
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
	to, action, eventType := domain.CertRejected, "REJECT", events.CapTableCertificationRejected
	if approve {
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
	if err := tx.QueryRow(ctx, `UPDATE cap_table_certifications SET status = $3, decided_by = $4, decided_at = clock_timestamp(),
		decision_reason = NULLIF($5,'') WHERE certification_id = $1 AND tenant_id = $2 AND status = 'PROPOSED'
		RETURNING decided_at, row_version`, c.CertificationID, c.TenantID, string(to), principalID, strings.TrimSpace(reason)).
		Scan(&c.DecidedAt, &c.RowVersion); err != nil {
		return nil, fmt.Errorf("decide cap table certification: %w", err)
	}
	c.Status, c.DecidedBy, c.DecisionReason = to, principalID, strings.TrimSpace(reason)
	if err := loadCertEvidence(ctx, tx, c); err != nil {
		return nil, err
	}
	if err := insertCertHistory(ctx, tx, c, action, principalID, string(domain.CertProposed), map[string]interface{}{"reason": c.DecisionReason}); err != nil {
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

// RevokeCertification withdraws reliance on a CERTIFIED certification. It needs a reason and a different action
// (CAP_TABLE_CERTIFICATION_REVOKE) but no second person: it only reduces reliance.
func (s *PgStore) RevokeCertification(ctx context.Context, id, principalID, reason string) (*domain.CapTableCertification, error) {
	reason = strings.TrimSpace(reason)
	if reason == "" {
		return nil, domain.ErrCertificationReason
	}
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	c, err := loadCert(ctx, tx, id, true)
	if err != nil {
		return nil, err
	}
	if err := CheckExpectedVersion(ctx, c.RowVersion); err != nil {
		return nil, err
	}
	if c.Status != domain.CertCertified {
		return nil, domain.ErrCertificationStatus
	}
	if err := tx.QueryRow(ctx, `UPDATE cap_table_certifications SET status = 'REVOKED', revoked_by = $3, revoked_at = clock_timestamp(), revoke_reason = $4
		WHERE certification_id = $1 AND tenant_id = $2 AND status = 'CERTIFIED' RETURNING revoked_at, row_version`,
		c.CertificationID, c.TenantID, principalID, reason).Scan(&c.RevokedAt, &c.RowVersion); err != nil {
		return nil, fmt.Errorf("revoke cap table certification: %w", err)
	}
	c.Status, c.RevokedBy, c.RevokeReason = domain.CertRevoked, principalID, reason
	if err := loadCertEvidence(ctx, tx, c); err != nil {
		return nil, err
	}
	if err := insertCertHistory(ctx, tx, c, "REVOKE", principalID, string(domain.CertCertified), map[string]interface{}{"reason": reason}); err != nil {
		return nil, err
	}
	if err := emitCert(ctx, tx, events.CapTableCertificationRevoked, c, string(domain.CertCertified), principalID,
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
