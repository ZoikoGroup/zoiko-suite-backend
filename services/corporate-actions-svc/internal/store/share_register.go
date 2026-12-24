package store

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"zoiko.io/corporate-actions-svc/internal/domain"
	"zoiko.io/corporate-actions-svc/internal/middleware"
)

// ShareRegisterStore is the persistence for LEG-03. It is a separate interface from Store so the corporate
// action handlers and their test doubles are unaffected.
type ShareRegisterStore interface {
	CreateShareClass(ctx context.Context, c *domain.ShareClass) error
	GetShareClass(ctx context.Context, id string) (*domain.ShareClass, error)
	ListShareClasses(ctx context.Context, legalEntityID string) ([]domain.ShareClass, error)

	CreateShareTransaction(ctx context.Context, t *domain.ShareTransaction) error
	GetShareTransaction(ctx context.Context, id string) (*domain.ShareTransaction, error)
	ListShareTransactions(ctx context.Context, f domain.ShareTransactionFilter, limit, offset int) ([]domain.ShareTransaction, error)
	ApproveShareTransaction(ctx context.Context, id, principalID string) (*domain.ShareTransaction, error)
	EffectShareTransaction(ctx context.Context, id, principalID string) (*domain.ShareTransaction, error)
	RegisterShareTransaction(ctx context.Context, id, principalID, registerRef string) (*domain.ShareTransaction, error)
	ReverseShareTransaction(ctx context.Context, id, principalID, reason string) (*domain.ShareTransaction, error)

	CapTable(ctx context.Context, legalEntityID, asOf string) (*domain.CapTable, error)
	CertifySnapshot(ctx context.Context, legalEntityID, asOf, principalID string) (*domain.OwnershipSnapshot, error)
	GetSnapshot(ctx context.Context, id string) (*domain.OwnershipSnapshot, error)
	ListSnapshots(ctx context.Context, legalEntityID string) ([]domain.OwnershipSnapshot, error)
}

var _ ShareRegisterStore = (*PgStore)(nil)

const shareTxnColumns = `txn_id, tenant_id, legal_entity_id, share_class_id, txn_type, quantity,
	COALESCE(from_holder_id,''), COALESCE(to_holder_id,''), TO_CHAR(effective_date,'YYYY-MM-DD'), status,
	COALESCE(resolution_id,''), COALESCE(consideration_ref,''), COALESCE(instrument_ref,''),
	COALESCE(reverses_txn_id,''), COALESCE(reversal_reason,''), COALESCE(register_ref,''),
	created_by, COALESCE(approved_by,''), approved_at, COALESCE(effected_by,''), effected_at,
	COALESCE(registered_by,''), registered_at, created_at, updated_at, row_version`

const shareClassColumns = `share_class_id, tenant_id, legal_entity_id, class_code, name, nominal_value::text,
	currency, authorized_quantity, voting_rights, status, created_by, created_at`

type rowScanner interface{ Scan(dest ...any) error }

func scanShareTxn(r rowScanner) (*domain.ShareTransaction, error) {
	var t domain.ShareTransaction
	var typ, status string
	if err := r.Scan(&t.TxnID, &t.TenantID, &t.LegalEntityID, &t.ShareClassID, &typ, &t.Quantity,
		&t.FromHolderID, &t.ToHolderID, &t.EffectiveDate, &status,
		&t.ResolutionID, &t.ConsiderationRef, &t.InstrumentRef,
		&t.ReversesTxnID, &t.ReversalReason, &t.RegisterRef,
		&t.CreatedBy, &t.ApprovedBy, &t.ApprovedAt, &t.EffectedBy, &t.EffectedAt,
		&t.RegisteredBy, &t.RegisteredAt, &t.CreatedAt, &t.UpdatedAt, &t.RowVersion); err != nil {
		return nil, err
	}
	t.TxnType = domain.ShareTxnType(typ)
	t.Status = domain.ShareTxnStatus(status)
	return &t, nil
}

func scanShareClass(r rowScanner) (*domain.ShareClass, error) {
	var c domain.ShareClass
	if err := r.Scan(&c.ShareClassID, &c.TenantID, &c.LegalEntityID, &c.ClassCode, &c.Name, &c.NominalValue,
		&c.Currency, &c.AuthorizedQuantity, &c.VotingRights, &c.Status, &c.CreatedBy, &c.CreatedAt); err != nil {
		return nil, err
	}
	return &c, nil
}

func (s *PgStore) beginTenant(ctx context.Context) (pgx.Tx, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	if err := s.setRLS(ctx, tx); err != nil {
		_ = tx.Rollback(ctx)
		return nil, err
	}
	return tx, nil
}

func isUniqueViolation(err error, constraint string) bool {
	var pe *pgconn.PgError
	return errors.As(err, &pe) && pe.Code == "23505" && (constraint == "" || pe.ConstraintName == constraint)
}

func (s *PgStore) CreateShareClass(ctx context.Context, c *domain.ShareClass) error {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	c.ShareClassID = "shc-" + uuid.New().String()
	c.TenantID = middleware.GetTenantID(ctx)
	c.Status = "ACTIVE"
	if c.NominalValue == "" {
		c.NominalValue = "0"
	}
	err = tx.QueryRow(ctx, `
		INSERT INTO share_classes (share_class_id, tenant_id, legal_entity_id, class_code, name, nominal_value,
		                           currency, authorized_quantity, voting_rights, status, created_by)
		VALUES ($1,$2,$3,$4,$5,$6::numeric,$7,$8,$9,$10,$11)
		RETURNING created_at, nominal_value::text`,
		c.ShareClassID, c.TenantID, c.LegalEntityID, c.ClassCode, c.Name, c.NominalValue,
		c.Currency, c.AuthorizedQuantity, c.VotingRights, c.Status, c.CreatedBy,
	).Scan(&c.CreatedAt, &c.NominalValue)
	if err != nil {
		if isUniqueViolation(err, "uq_share_class_code") {
			return domain.ErrShareClassExists
		}
		return fmt.Errorf("insert share class: %w", err)
	}
	if err := s.flushEvents(ctx, tx, c); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func (s *PgStore) GetShareClass(ctx context.Context, id string) (*domain.ShareClass, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	c, err := scanShareClass(tx.QueryRow(ctx,
		`SELECT `+shareClassColumns+` FROM share_classes WHERE share_class_id = $1 AND tenant_id = $2`,
		id, middleware.GetTenantID(ctx)))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, domain.ErrShareClassNotFound
	}
	return c, err
}

func (s *PgStore) ListShareClasses(ctx context.Context, legalEntityID string) ([]domain.ShareClass, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	return listShareClasses(ctx, tx, legalEntityID)
}

func listShareClasses(ctx context.Context, tx pgx.Tx, legalEntityID string) ([]domain.ShareClass, error) {
	rows, err := tx.Query(ctx, `SELECT `+shareClassColumns+` FROM share_classes
		WHERE tenant_id = $1 AND ($2 = '' OR legal_entity_id = $2) ORDER BY legal_entity_id, class_code`,
		middleware.GetTenantID(ctx), legalEntityID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []domain.ShareClass{}
	for rows.Next() {
		c, err := scanShareClass(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *c)
	}
	return out, rows.Err()
}

func (s *PgStore) CreateShareTransaction(ctx context.Context, t *domain.ShareTransaction) error {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var closed bool
	err = tx.QueryRow(ctx, `SELECT status = 'CLOSED' FROM share_classes
		WHERE share_class_id = $1 AND tenant_id = $2 AND legal_entity_id = $3`,
		t.ShareClassID, middleware.GetTenantID(ctx), t.LegalEntityID).Scan(&closed)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.ErrShareClassNotFound
	}
	if err != nil {
		return err
	}
	if closed {
		return domain.ErrShareClassClosed
	}
	if err := insertShareTxn(ctx, tx, t); err != nil {
		return err
	}
	if err := s.flushEvents(ctx, tx, t); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func insertShareTxn(ctx context.Context, tx pgx.Tx, t *domain.ShareTransaction) error {
	t.TxnID = "stx-" + uuid.New().String()
	t.TenantID = middleware.GetTenantID(ctx)
	t.Status = domain.ShareTxnProposed
	_, err := tx.Exec(ctx, `
		INSERT INTO share_transactions (txn_id, tenant_id, legal_entity_id, share_class_id, txn_type, quantity,
			from_holder_id, to_holder_id, effective_date, status, resolution_id, consideration_ref, instrument_ref,
			reverses_txn_id, reversal_reason, created_by)
		VALUES ($1,$2,$3,$4,$5,$6,NULLIF($7,''),NULLIF($8,''),$9::date,$10,NULLIF($11,''),NULLIF($12,''),NULLIF($13,''),
		        NULLIF($14,''),NULLIF($15,''),$16)`,
		t.TxnID, t.TenantID, t.LegalEntityID, t.ShareClassID, string(t.TxnType), t.Quantity,
		t.FromHolderID, t.ToHolderID, t.EffectiveDate, string(t.Status), t.ResolutionID, t.ConsiderationRef,
		t.InstrumentRef, t.ReversesTxnID, t.ReversalReason, t.CreatedBy)
	if err != nil {
		if isUniqueViolation(err, "uq_share_txn_reverses") {
			return domain.ErrShareTxnReversed
		}
		return fmt.Errorf("insert share transaction: %w", err)
	}
	got, err := scanShareTxn(tx.QueryRow(ctx, `SELECT `+shareTxnColumns+` FROM share_transactions
		WHERE txn_id = $1 AND tenant_id = $2`, t.TxnID, t.TenantID))
	if err != nil {
		return err
	}
	*t = *got
	return nil
}

func (s *PgStore) GetShareTransaction(ctx context.Context, id string) (*domain.ShareTransaction, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	return getShareTxnTx(ctx, tx, id)
}

// getShareTxnTx reads one share transaction inside the caller's transaction, so a mutation can announce the state it just wrote.
func getShareTxnTx(ctx context.Context, tx pgx.Tx, id string) (*domain.ShareTransaction, error) {
	t, err := scanShareTxn(tx.QueryRow(ctx, `SELECT `+shareTxnColumns+` FROM share_transactions
		WHERE txn_id = $1 AND tenant_id = $2`, id, middleware.GetTenantID(ctx)))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, domain.ErrShareTxnNotFound
	}
	return t, err
}

func (s *PgStore) ListShareTransactions(ctx context.Context, f domain.ShareTransactionFilter, limit, offset int) ([]domain.ShareTransaction, error) {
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
	rows, err := tx.Query(ctx, `SELECT `+shareTxnColumns+` FROM share_transactions
		WHERE tenant_id = $1
		  AND ($2 = '' OR legal_entity_id = $2)
		  AND ($3 = '' OR share_class_id = $3)
		  AND ($4 = '' OR from_holder_id = $4 OR to_holder_id = $4)
		  AND ($5 = '' OR status = $5)
		  AND ($6 = '' OR txn_type = $6)
		ORDER BY effective_date DESC, created_at DESC, txn_id
		LIMIT $7 OFFSET $8`,
		middleware.GetTenantID(ctx), f.LegalEntityID, f.ShareClassID, f.HolderID, f.Status, f.TxnType, limit, offset)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []domain.ShareTransaction{}
	for rows.Next() {
		t, err := scanShareTxn(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *t)
	}
	return out, rows.Err()
}

func lockShareTxn(ctx context.Context, tx pgx.Tx, id string) (*domain.ShareTransaction, error) {
	t, err := scanShareTxn(tx.QueryRow(ctx, `SELECT `+shareTxnColumns+` FROM share_transactions
		WHERE txn_id = $1 AND tenant_id = $2 FOR UPDATE`, id, middleware.GetTenantID(ctx)))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, domain.ErrShareTxnNotFound
	}
	return t, err
}

func (s *PgStore) ApproveShareTransaction(ctx context.Context, id, principalID string) (*domain.ShareTransaction, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	t, err := lockShareTxn(ctx, tx, id)
	if err != nil {
		return nil, err
	}
	if err := CheckExpectedVersion(ctx, t.RowVersion); err != nil {
		return nil, err
	}
	if t.Status != domain.ShareTxnProposed {
		return nil, domain.ErrShareTxnWrongStatus
	}
	// Maker-checker: the proposer cannot approve their own transaction.
	if t.CreatedBy == principalID {
		return nil, domain.ErrSelfApprovalNotAllowed
	}
	if _, err := tx.Exec(ctx, `UPDATE share_transactions SET status = 'APPROVED', approved_by = $3, approved_at = now(),
		updated_at = now() WHERE txn_id = $1 AND tenant_id = $2`, id, middleware.GetTenantID(ctx), principalID); err != nil {
		return nil, err
	}
	out, err := getShareTxnTx(ctx, tx, id)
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

// loadCounted returns the transactions that currently affect one class's positions.
func loadCounted(ctx context.Context, tx pgx.Tx, legalEntityID, classID string) ([]domain.ShareTransaction, error) {
	rows, err := tx.Query(ctx, `SELECT `+shareTxnColumns+` FROM share_transactions
		WHERE tenant_id = $1 AND legal_entity_id = $2 AND share_class_id = $3
		  AND status IN ('EFFECTIVE','REGISTERED') AND reverses_txn_id IS NULL`,
		middleware.GetTenantID(ctx), legalEntityID, classID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []domain.ShareTransaction
	for rows.Next() {
		t, err := scanShareTxn(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *t)
	}
	return out, rows.Err()
}

// EffectShareTransaction takes an approved transaction (or reversal) into effect. The class row is locked so two
// transactions on one class are checked and applied one at a time; the full ledger is replayed with the change
// applied, so no holder can go negative at any date and issued capital cannot pass the authorised quantity.
func (s *PgStore) EffectShareTransaction(ctx context.Context, id, principalID string) (*domain.ShareTransaction, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	t, err := lockShareTxn(ctx, tx, id)
	if err != nil {
		return nil, err
	}
	if err := CheckExpectedVersion(ctx, t.RowVersion); err != nil {
		return nil, err
	}
	if t.Status != domain.ShareTxnApproved {
		return nil, domain.ErrShareTxnWrongStatus
	}
	var authorized int64
	var classStatus string
	if err := tx.QueryRow(ctx, `SELECT authorized_quantity, status FROM share_classes
		WHERE share_class_id = $1 AND tenant_id = $2 FOR UPDATE`, t.ShareClassID, middleware.GetTenantID(ctx)).
		Scan(&authorized, &classStatus); err != nil {
		return nil, err
	}
	if classStatus == "CLOSED" && t.TxnType == domain.ShareTxnIssue && t.ReversesTxnID == "" {
		return nil, domain.ErrShareClassClosed
	}
	counted, err := loadCounted(ctx, tx, t.LegalEntityID, t.ShareClassID)
	if err != nil {
		return nil, err
	}
	if t.ReversesTxnID != "" {
		orig, err := lockShareTxn(ctx, tx, t.ReversesTxnID)
		if err != nil {
			return nil, err
		}
		if orig.Status != domain.ShareTxnEffective && orig.Status != domain.ShareTxnRegistered {
			return nil, domain.ErrShareTxnWrongStatus
		}
		if err := domain.CheckLedgerWith(counted, nil, orig.TxnID, authorized); err != nil {
			return nil, err
		}
		if _, err := tx.Exec(ctx, `UPDATE share_transactions SET status = 'SUPERSEDED', updated_at = now()
			WHERE txn_id = $1 AND tenant_id = $2`, orig.TxnID, middleware.GetTenantID(ctx)); err != nil {
			return nil, err
		}
	} else if err := domain.CheckLedgerWith(counted, t, "", authorized); err != nil {
		return nil, err
	}
	if _, err := tx.Exec(ctx, `UPDATE share_transactions SET status = 'EFFECTIVE', effected_by = $3, effected_at = now(),
		updated_at = now() WHERE txn_id = $1 AND tenant_id = $2`, id, middleware.GetTenantID(ctx), principalID); err != nil {
		return nil, err
	}
	out, err := getShareTxnTx(ctx, tx, id)
	if err != nil {
		return nil, err
	}
	if err := s.flushEvents(ctx, tx, out); err != nil {
		return nil, err
	}
	// Certified snapshots this transaction has just made out of date are announced with it, in the same
	// transaction: a snapshot is immutable, so it is not changed, but it is no longer current (spec T08).
	snaps, err := listSnapshotsTx(ctx, tx, out.LegalEntityID)
	if err != nil {
		return nil, err
	}
	if err := s.flushEvents(ctx, tx, StaleSnapshots{Txn: out, Snapshots: staleSince(snaps, out)}); err != nil {
		return nil, err
	}
	// L20: every CERTIFIED cap-table certification this transaction made untrue is invalidated in the same transaction
	// (history row and event included). The registry callback (S2) does not come through here.
	if err := invalidateOnEffect(ctx, tx, out); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return out, nil
}

func (s *PgStore) RegisterShareTransaction(ctx context.Context, id, principalID, registerRef string) (*domain.ShareTransaction, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	t, err := lockShareTxn(ctx, tx, id)
	if err != nil {
		return nil, err
	}
	if err := CheckExpectedVersion(ctx, t.RowVersion); err != nil {
		return nil, err
	}
	if t.Status != domain.ShareTxnEffective {
		return nil, domain.ErrShareTxnWrongStatus
	}
	if _, err := tx.Exec(ctx, `UPDATE share_transactions SET status = 'REGISTERED', registered_by = $3, registered_at = now(),
		register_ref = $4, updated_at = now() WHERE txn_id = $1 AND tenant_id = $2`,
		id, middleware.GetTenantID(ctx), principalID, registerRef); err != nil {
		return nil, err
	}
	out, err := getShareTxnTx(ctx, tx, id)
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

// ReverseShareTransaction files a correction: a new PROPOSED transaction that, once approved and effective,
// supersedes the original. The original is not touched until then.
func (s *PgStore) ReverseShareTransaction(ctx context.Context, id, principalID, reason string) (*domain.ShareTransaction, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	orig, err := lockShareTxn(ctx, tx, id)
	if err != nil {
		return nil, err
	}
	if err := CheckExpectedVersion(ctx, orig.RowVersion); err != nil {
		return nil, err
	}
	if orig.ReversesTxnID != "" || (orig.Status != domain.ShareTxnEffective && orig.Status != domain.ShareTxnRegistered) {
		if orig.Status == domain.ShareTxnSuperseded {
			return nil, domain.ErrShareTxnReversed
		}
		return nil, domain.ErrShareTxnWrongStatus
	}
	rev := &domain.ShareTransaction{
		LegalEntityID: orig.LegalEntityID, ShareClassID: orig.ShareClassID, TxnType: orig.TxnType, Quantity: orig.Quantity,
		FromHolderID: orig.FromHolderID, ToHolderID: orig.ToHolderID, EffectiveDate: orig.EffectiveDate,
		ResolutionID: orig.ResolutionID, InstrumentRef: orig.InstrumentRef, ReversesTxnID: orig.TxnID,
		ReversalReason: reason, CreatedBy: principalID,
	}
	if err := insertShareTxn(ctx, tx, rev); err != nil {
		return nil, err
	}
	if err := s.flushEvents(ctx, tx, rev); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return rev, nil
}

func capTableTx(ctx context.Context, tx pgx.Tx, legalEntityID, asOf string) (*domain.CapTable, error) {
	classes, err := listShareClasses(ctx, tx, legalEntityID)
	if err != nil {
		return nil, err
	}
	out := &domain.CapTable{LegalEntityID: legalEntityID, AsOf: asOf, Classes: []domain.ClassCapTable{},
		Reconciled: true, HolderIdentity: "UNVERIFIED"}
	for _, c := range classes {
		counted, err := loadCounted(ctx, tx, legalEntityID, c.ShareClassID)
		if err != nil {
			return nil, err
		}
		ct, err := domain.BuildClassCapTable(c, counted, asOf)
		if err != nil {
			return nil, err
		}
		out.Classes = append(out.Classes, ct)
		out.Reconciled = out.Reconciled && ct.Reconciled
	}
	return out, nil
}

func (s *PgStore) CapTable(ctx context.Context, legalEntityID, asOf string) (*domain.CapTable, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	return capTableTx(ctx, tx, legalEntityID, asOf)
}

func hashCapTable(ct domain.CapTable) (string, error) {
	b, err := json.Marshal(ct)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:]), nil
}

// CertifySnapshot freezes the cap table at a date. It is refused when the register does not reconcile.
func (s *PgStore) CertifySnapshot(ctx context.Context, legalEntityID, asOf, principalID string) (*domain.OwnershipSnapshot, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	ct, err := capTableTx(ctx, tx, legalEntityID, asOf)
	if err != nil {
		return nil, err
	}
	if len(ct.Classes) == 0 {
		return nil, domain.ErrShareClassNotFound
	}
	if !ct.Reconciled {
		return nil, domain.ErrShareRegisterUnreconciled
	}
	hash, err := hashCapTable(*ct)
	if err != nil {
		return nil, err
	}
	body, err := json.Marshal(ct)
	if err != nil {
		return nil, err
	}
	snap := &domain.OwnershipSnapshot{
		SnapshotID: "ows-" + uuid.New().String(), TenantID: middleware.GetTenantID(ctx), LegalEntityID: legalEntityID,
		AsOf: asOf, CapTable: *ct, ContentHash: hash, CertifiedBy: principalID,
	}
	if err := tx.QueryRow(ctx, `INSERT INTO ownership_snapshots
		(snapshot_id, tenant_id, legal_entity_id, as_of, cap_table, content_hash, certified_by)
		VALUES ($1,$2,$3,$4::date,$5,$6,$7) RETURNING certified_at`,
		snap.SnapshotID, snap.TenantID, legalEntityID, asOf, body, hash, principalID).Scan(&snap.CertifiedAt); err != nil {
		return nil, fmt.Errorf("insert ownership snapshot: %w", err)
	}
	snap.Current = true // certified just now from the register as it stands
	if err := s.flushEvents(ctx, tx, snap); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return snap, nil
}

const snapshotColumns = `snapshot_id, tenant_id, legal_entity_id, TO_CHAR(as_of,'YYYY-MM-DD'), cap_table, content_hash, certified_by, certified_at`

func scanSnapshot(r rowScanner) (*domain.OwnershipSnapshot, error) {
	var snap domain.OwnershipSnapshot
	var body []byte
	if err := r.Scan(&snap.SnapshotID, &snap.TenantID, &snap.LegalEntityID, &snap.AsOf, &body, &snap.ContentHash,
		&snap.CertifiedBy, &snap.CertifiedAt); err != nil {
		return nil, err
	}
	if err := json.Unmarshal(body, &snap.CapTable); err != nil {
		return nil, err
	}
	return &snap, nil
}

// markCurrency fills Current and Drift by recomputing the cap table for the snapshot's date. Recomputations are
// shared between snapshots of the same entity and date.
func markCurrency(ctx context.Context, tx pgx.Tx, snaps []*domain.OwnershipSnapshot) error {
	cache := map[string]*domain.CapTable{}
	for _, sn := range snaps {
		key := sn.LegalEntityID + "|" + sn.AsOf
		ct, ok := cache[key]
		if !ok {
			var err error
			if ct, err = capTableTx(ctx, tx, sn.LegalEntityID, sn.AsOf); err != nil {
				return err
			}
			cache[key] = ct
		}
		sn.Drift = domain.SnapshotDrift(sn.CapTable, *ct)
		sn.Current = len(sn.Drift) == 0
	}
	return nil
}

func (s *PgStore) GetSnapshot(ctx context.Context, id string) (*domain.OwnershipSnapshot, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	snap, err := scanSnapshot(tx.QueryRow(ctx, `SELECT `+snapshotColumns+` FROM ownership_snapshots
		WHERE snapshot_id = $1 AND tenant_id = $2`, id, middleware.GetTenantID(ctx)))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, domain.ErrSnapshotNotFound
	}
	if err != nil {
		return nil, err
	}
	if err := markCurrency(ctx, tx, []*domain.OwnershipSnapshot{snap}); err != nil {
		return nil, err
	}
	return snap, nil
}

func (s *PgStore) ListSnapshots(ctx context.Context, legalEntityID string) ([]domain.OwnershipSnapshot, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	return listSnapshotsTx(ctx, tx, legalEntityID)
}

// listSnapshotsTx lists certified snapshots with their currency marked, inside the caller's transaction.
func listSnapshotsTx(ctx context.Context, tx pgx.Tx, legalEntityID string) ([]domain.OwnershipSnapshot, error) {
	rows, err := tx.Query(ctx, `SELECT `+snapshotColumns+` FROM ownership_snapshots
		WHERE tenant_id = $1 AND ($2 = '' OR legal_entity_id = $2) ORDER BY as_of DESC, certified_at DESC LIMIT 200`,
		middleware.GetTenantID(ctx), legalEntityID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ptrs []*domain.OwnershipSnapshot
	for rows.Next() {
		snap, err := scanSnapshot(rows)
		if err != nil {
			return nil, err
		}
		ptrs = append(ptrs, snap)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows.Close()
	if err := markCurrency(ctx, tx, ptrs); err != nil {
		return nil, err
	}
	out := make([]domain.OwnershipSnapshot, 0, len(ptrs))
	for _, p := range ptrs {
		out = append(out, *p)
	}
	return out, nil
}

// StaleSnapshots is what EffectShareTransaction offers the event builders besides the transaction itself: the
// certified snapshots that taking it into effect made out of date.
type StaleSnapshots struct {
	Txn       *domain.ShareTransaction
	Snapshots []domain.OwnershipSnapshot
}

// staleSince keeps the snapshots a transaction made stale: not current, and dated on or after its effective date.
// A snapshot that is stale for another reason (an earlier date) is not this transaction's doing.
func staleSince(snaps []domain.OwnershipSnapshot, t *domain.ShareTransaction) []domain.OwnershipSnapshot {
	var out []domain.OwnershipSnapshot
	for _, sn := range snaps {
		if sn.Current || sn.AsOf < t.EffectiveDate {
			continue
		}
		out = append(out, sn)
	}
	return out
}
