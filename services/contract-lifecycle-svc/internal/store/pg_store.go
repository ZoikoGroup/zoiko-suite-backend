// Package store provides the PostgreSQL implementation of
// contract-lifecycle-svc's persistence layer.
//
// Every method wraps its work in setRLS, which sets app.tenant_id on the
// transaction, and the Row-Level Security policies in
// 000001_initial_schema.up.sql are correctly written. That is NOT sufficient on
// its own: this pool connects as a Postgres superuser (the DATABASE_URL in
// deployments/docker-compose.yml is postgres:postgres, same as every other
// service on this platform), and Postgres superusers unconditionally bypass Row
// Level Security no matter what policies exist — ENABLE ROW LEVEL SECURITY is
// also skipped for a table's owner unless FORCE ROW LEVEL SECURITY is set, and
// here the owner is postgres too.
//
// So every method ALSO filters explicitly by tenant_id in its own SQL. This is
// the same belt-and-braces already documented in purchase-order-svc's store,
// where it was adopted after genuine CI failures in general-ledger-svc and
// tenant-entity-registry-svc. This service was written relying on RLS alone,
// which meant any caller could read and mutate another tenant's contracts
// simply by sending a different X-Tenant-Id — verified live before this was
// added, with a second tenant reading all four of the first tenant's rows.
package store

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"zoiko.io/contract-lifecycle-svc/internal/domain"
	"zoiko.io/contract-lifecycle-svc/internal/events"
	"zoiko.io/contract-lifecycle-svc/internal/middleware"
	"zoiko.io/contract-lifecycle-svc/internal/outbox"
)

// Audit identifies who caused a write and the request it belongs to. ActorID
// is the authenticated principal (X-Principal-Id) — never a request-body
// value — and is what every *_by column of the write records. It is also
// stamped on the outbox event the write emits in the same transaction.
type Audit struct {
	ActorID       string
	CorrelationID string
}

// Store defines all persistence operations for the contract lifecycle service.
type Store interface {
	CreateContract(ctx context.Context, c *domain.Contract, a Audit) error
	GetContract(ctx context.Context, id string) (*domain.Contract, error)
	// ListContracts returns one page of contracts matching the filter, newest
	// first, and the total number matching (ignoring Limit/Offset).
	ListContracts(ctx context.Context, f domain.ContractFilter) ([]domain.Contract, int, error)
	// SummarizeContracts returns the KPI aggregate for the tenant, optionally
	// scoped to one legal entity.
	SummarizeContracts(ctx context.Context, legalEntityID string, renewalWindowDays int, now time.Time) (*domain.ContractSummary, error)
	// UpdateContract is LEG-05's named CreateVersion command: it may only act
	// while the contract is DRAFT or REVIEW — an approved-for-signature
	// version is immutable (LEG-05 §7.1).
	UpdateContract(ctx context.Context, c *domain.Contract, changeSummary string, a Audit) error
	SubmitReview(ctx context.Context, id string, a Audit) (*domain.Contract, error)
	// ApproveContract moves REVIEW -> APPROVED. The approver (a.ActorID) is re-checked
	// against the locked row's submitter for segregation of duties, the same
	// two-layer pattern used across this codebase.
	ApproveContract(ctx context.Context, id, governanceDecisionID string, a Audit) (*domain.Contract, error)
	SendForSignature(ctx context.Context, id string, a Audit) (*domain.Contract, error)
	RecordExecution(ctx context.Context, id string, req *domain.RecordExecutionRequest, a Audit) (*domain.Contract, error)
	AmendContract(ctx context.Context, id string, req *domain.AmendContractRequest, a Audit) (*domain.Contract, error)
	RenewContract(ctx context.Context, id string, req *domain.RenewContractRequest, a Audit) (*domain.Contract, error)
	TerminateContract(ctx context.Context, id string, req *domain.TerminateContractRequest, a Audit) (*domain.Contract, error)
	ListContractVersions(ctx context.Context, contractID string) ([]domain.ContractVersion, error)

	// CreateDeviation records a deviation from standard clause language against a
	// contract that has not been executed. RecordExecution refuses while any
	// deviation is neither CLEARED nor WITHDRAWN.
	CreateDeviation(ctx context.Context, d *domain.Deviation, a Audit) error
	// DecideDeviation clears, rejects or withdraws a deviation; see PgStore.
	DecideDeviation(ctx context.Context, contractID, deviationID string, decision domain.DeviationDecision, note string, a Audit) (*domain.Deviation, error)
	ListDeviations(ctx context.Context, contractID string) ([]domain.Deviation, error)

	// Variations: proposed changes to an EFFECTIVE contract. Requested, approved and
	// applied are separate facts; only ApplyVariation writes to the contract.
	CreateVariation(ctx context.Context, req *domain.ProposeVariationRequest, contractID string, a Audit) (*domain.Variation, error)
	DecideVariation(ctx context.Context, contractID, variationID string, decision domain.VariationDecision, note string, a Audit) (*domain.Variation, error)
	ApplyVariation(ctx context.Context, contractID, variationID string, a Audit) (*domain.Contract, *domain.Variation, error)
	ListVariations(ctx context.Context, contractID string) ([]domain.Variation, error)
	SummariseVariations(ctx context.Context, contractIDs []string) (map[string]domain.VariationSummary, error)
}

// effectiveDateColumns is the SELECT fragment for the two effective-date
// columns, which MUST be read as text.
//
// effective_from/effective_to are DATE columns, but domain.Contract and
// domain.ContractVersion declare them as string / *string because the API
// contract is a plain "YYYY-MM-DD" — not an RFC3339 timestamp. pgx will happily
// ENCODE a Go string into a DATE parameter (it parses the literal), so every
// write path worked; it cannot DECODE a DATE into a *string, so every read that
// actually scanned a row failed. That asymmetry is why the service looked
// healthy: POST returned 201, and only GET/PUT/submit/activate/terminate — all
// of which load the row first — returned 500. A read matching zero rows also
// looked fine, because there was nothing to scan.
//
// Casting in SQL rather than changing the Go type keeps the wire shape
// identical: switching EffectiveFrom to time.Time would serialise as
// "2026-08-01T00:00:00Z" and silently break every consumer.
//
// TO_CHAR rather than ::TEXT so the format does not depend on the session's
// DateStyle. NULL effective_to passes through as NULL.
const effectiveDateColumns = `TO_CHAR(effective_from, 'YYYY-MM-DD'), TO_CHAR(effective_to, 'YYYY-MM-DD')`

// PgStore implements Store using a PostgreSQL connection pool with RLS.
type PgStore struct {
	pool *pgxpool.Pool
}

// NewPgStore creates a new PgStore instance.
func NewPgStore(pool *pgxpool.Pool) *PgStore {
	return &PgStore{pool: pool}
}

// setRLS sets the RLS tenant context variable for the current transaction.
//
// Kept even though the superuser connection bypasses the policies (see the
// package comment): it costs one statement, and it is what makes the policies
// work the moment this service is given a non-superuser role. It is defence in
// depth, never the only defence — the explicit tenant_id predicate is.
func (s *PgStore) setRLS(ctx context.Context, tx pgx.Tx) error {
	tenantID := middleware.GetTenantID(ctx)
	if tenantID == "" {
		return domain.ErrTenantMissing
	}
	_, err := tx.Exec(ctx, "SELECT set_config('app.tenant_id', $1, true)", tenantID)
	return err
}

// emit writes the domain event for c into the transactional outbox using the
// caller's transaction, so the state change and its event commit or roll back
// together. The payload is the full envelope, exactly as the previous direct
// publish built it.
func (s *PgStore) emit(ctx context.Context, tx pgx.Tx, eventType string, c *domain.Contract, a Audit) error {
	if a.ActorID == "" {
		return fmt.Errorf("emit %s: actor is required", eventType)
	}
	id := uuid.NewString()
	rv, rvErr := eventRowVersion(ctx, tx, "contracts", "contract_id", c.ContractID, c.TenantID)
	if rvErr != nil {
		return fmt.Errorf("emit event row version: %w", rvErr)
	}
	_, err := outbox.Insert(ctx, tx, outbox.Event{
		OutboxEventID: id,
		AggregateType: "contract",
		AggregateID:   c.ContractID,
		EventType:     eventType,
		TenantID:      c.TenantID,
		LegalEntityID: c.LegalEntityID,
		ActorID:       a.ActorID,
		CorrelationID: a.CorrelationID,
		Payload: events.Canonical(events.NewEvent(id, events.PublishParams{
			AggregateRowVersion: rv, EventType: eventType, ContractID: c.ContractID, TenantID: c.TenantID,
			LegalEntityID: c.LegalEntityID, ActorID: a.ActorID, CorrelationID: a.CorrelationID,
			Payload: c,
		})),
	})
	if err != nil {
		return fmt.Errorf("emit %s: %w", eventType, err)
	}
	return nil
}

// snapshotVersion creates an immutable version record for audit lineage.
func (s *PgStore) snapshotVersion(ctx context.Context, tx pgx.Tx, c *domain.Contract, summary string) error {
	v := &domain.ContractVersion{
		VersionID:     "cv-" + uuid.New().String(),
		ContractID:    c.ContractID,
		TenantID:      c.TenantID,
		VersionNumber: c.Version,
		Status:        c.Status,
		Title:         c.Title,
		Description:   c.Description,
		EffectiveFrom: c.EffectiveFrom,
		EffectiveTo:   c.EffectiveTo,
		ChangeSummary: summary,
		CreatedBy:     c.CreatedBy,
		CreatedAt:     time.Now().UTC(),
	}
	_, err := tx.Exec(ctx, `
		INSERT INTO contract_versions
			(version_id, contract_id, tenant_id, version_number, status, title, description,
			 effective_from, effective_to, change_summary, created_by, created_at,
			 counterparty_name, currency, total_value, jurisdiction, template_id, document_hash, content_captured)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,NULLIF($16,''),NULLIF($17,''),$18,true)`,
		v.VersionID, v.ContractID, v.TenantID, v.VersionNumber, string(v.Status), v.Title,
		v.Description, v.EffectiveFrom, v.EffectiveTo, v.ChangeSummary, v.CreatedBy, v.CreatedAt,
		c.CounterpartyName, c.Currency, c.TotalValue, c.Jurisdiction, c.TemplateID, c.DocumentHash,
	)
	return err
}

// CreateContract inserts a new contract in DRAFT status.
func (s *PgStore) CreateContract(ctx context.Context, c *domain.Contract, a Audit) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := s.setRLS(ctx, tx); err != nil {
		return err
	}

	if c.ContractID == "" {
		c.ContractID = "ctr-" + uuid.New().String()
	}
	c.TenantID = middleware.GetTenantID(ctx)
	now := time.Now().UTC()
	c.CreatedAt = now
	c.UpdatedAt = now
	if c.Status == "" {
		c.Status = domain.ContractStatusDraft
	}
	c.Version = 1
	c.RowVersion = 1

	if c.SignatureStatus == "" {
		c.SignatureStatus = domain.SignatureStatusNotRequested
	}

	_, err = tx.Exec(ctx, `
		INSERT INTO contracts
			(contract_id, tenant_id, legal_entity_id, contract_type, title, description,
			 counterparty_id, counterparty_name, status, signature_status, version, effective_from, effective_to,
			 currency, total_value, created_by, created_at, updated_at,
			 jurisdiction, template_id, auto_renew, renewal_notice_days)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,
		        NULLIF($19,''), NULLIF($20,''), $21, $22)`,
		c.ContractID, c.TenantID, c.LegalEntityID, string(c.ContractType), c.Title, c.Description,
		c.CounterpartyID, c.CounterpartyName, string(c.Status), string(c.SignatureStatus), c.Version, c.EffectiveFrom, c.EffectiveTo,
		c.Currency, c.TotalValue, c.CreatedBy, c.CreatedAt, c.UpdatedAt,
		c.Jurisdiction, c.TemplateID, c.AutoRenew, c.RenewalNoticeDays,
	)
	if err != nil {
		return fmt.Errorf("insert contract: %w", err)
	}
	if err := insertProfileTx(ctx, tx, c); err != nil {
		return fmt.Errorf("insert jurisdiction profile: %w", err)
	}

	if err := s.snapshotVersion(ctx, tx, c, "Initial draft"); err != nil {
		return fmt.Errorf("snapshot version: %w", err)
	}
	if err := s.emit(ctx, tx, "contract.created", c, a); err != nil {
		return err
	}

	return tx.Commit(ctx)
}

// GetContract retrieves a single contract by ID.
func (s *PgStore) GetContract(ctx context.Context, id string) (*domain.Contract, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := s.setRLS(ctx, tx); err != nil {
		return nil, err
	}

	var c domain.Contract
	var ctype, status, sigStatus string
	err = tx.QueryRow(ctx, `
		SELECT contract_id, tenant_id, legal_entity_id, contract_type, title,
		       COALESCE(description,''), counterparty_id, counterparty_name, status, signature_status, version,
		       `+effectiveDateColumns+`,
		       submitted_at, submitted_by, approved_at, approved_by, signature_sent_at, executed_at, signed_by,
		       effective_at, amended_at, amended_by, renewed_at, renewed_by,
		       terminated_at, terminated_by, termination_note,
		       currency, total_value, document_vault_id, governance_decision_id, created_by, created_at, updated_at,
		       execution_recorded_by,
		       COALESCE(jurisdiction,''), COALESCE(template_id,''), document_hash, auto_renew, renewal_notice_days, row_version
		FROM contracts WHERE contract_id = $1 AND tenant_id = $2`,
		id, middleware.GetTenantID(ctx),
	).Scan(
		&c.ContractID, &c.TenantID, &c.LegalEntityID, &ctype, &c.Title,
		&c.Description, &c.CounterpartyID, &c.CounterpartyName, &status, &sigStatus, &c.Version,
		&c.EffectiveFrom, &c.EffectiveTo,
		&c.SubmittedAt, &c.SubmittedBy, &c.ApprovedAt, &c.ApprovedBy, &c.SignatureSentAt, &c.ExecutedAt, &c.SignedBy,
		&c.EffectiveAt, &c.AmendedAt, &c.AmendedBy, &c.RenewedAt, &c.RenewedBy,
		&c.TerminatedAt, &c.TerminatedBy, &c.TerminationNote,
		&c.Currency, &c.TotalValue, &c.DocumentVaultID, &c.GovernanceDecisionID, &c.CreatedBy, &c.CreatedAt, &c.UpdatedAt,
		&c.ExecutionRecordedBy,
		&c.Jurisdiction, &c.TemplateID, &c.DocumentHash, &c.AutoRenew, &c.RenewalNoticeDays, &c.RowVersion,
	)
	if err != nil {
		if errorsIs(err, pgx.ErrNoRows) {
			return nil, domain.ErrContractNotFound
		}
		return nil, err
	}
	c.ContractType = domain.ContractType(ctype)
	c.Status = domain.ContractStatus(status)
	c.SignatureStatus = domain.SignatureStatus(sigStatus)
	_ = tx.Commit(ctx)
	return &c, nil
}

// ListContracts returns one page of the tenant's contracts matching f.
func (s *PgStore) ListContracts(ctx context.Context, f domain.ContractFilter) ([]domain.Contract, int, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := s.setRLS(ctx, tx); err != nil {
		return nil, 0, err
	}

	where, args := contractWhere(f, middleware.GetTenantID(ctx))

	var total int
	if err := tx.QueryRow(ctx, `SELECT COUNT(*) FROM contracts c WHERE `+where, args...).Scan(&total); err != nil {
		return nil, 0, err
	}

	limit := f.Limit
	if limit <= 0 {
		limit = domain.DefaultListLimit
	}
	if limit > domain.MaxListLimit {
		limit = domain.MaxListLimit
	}
	offset := f.Offset
	if offset < 0 {
		offset = 0
	}
	args = append(args, limit, offset)

	rows, err := tx.Query(ctx, `
		SELECT contract_id, tenant_id, legal_entity_id, contract_type, title,
		       COALESCE(description,''), counterparty_id, counterparty_name, status, signature_status, version,
		       `+effectiveDateColumns+`,
		       submitted_at, submitted_by, approved_at, approved_by, signature_sent_at, executed_at, signed_by,
		       effective_at, amended_at, amended_by, renewed_at, renewed_by,
		       terminated_at, terminated_by, termination_note,
		       currency, total_value, document_vault_id, governance_decision_id, created_by, created_at, updated_at,
		       execution_recorded_by,
		       COALESCE(jurisdiction,''), COALESCE(template_id,''), document_hash, auto_renew, renewal_notice_days, row_version
		FROM contracts c
		WHERE `+where+fmt.Sprintf(`
		ORDER BY c.created_at DESC, c.contract_id
		LIMIT $%d OFFSET $%d`, len(args)-1, len(args)),
		args...,
	)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()

	var out []domain.Contract
	for rows.Next() {
		var c domain.Contract
		var ctype, status, sigStatus string
		if err := rows.Scan(
			&c.ContractID, &c.TenantID, &c.LegalEntityID, &ctype, &c.Title,
			&c.Description, &c.CounterpartyID, &c.CounterpartyName, &status, &sigStatus, &c.Version,
			&c.EffectiveFrom, &c.EffectiveTo,
			&c.SubmittedAt, &c.SubmittedBy, &c.ApprovedAt, &c.ApprovedBy, &c.SignatureSentAt, &c.ExecutedAt, &c.SignedBy,
			&c.EffectiveAt, &c.AmendedAt, &c.AmendedBy, &c.RenewedAt, &c.RenewedBy,
			&c.TerminatedAt, &c.TerminatedBy, &c.TerminationNote,
			&c.Currency, &c.TotalValue, &c.DocumentVaultID, &c.GovernanceDecisionID, &c.CreatedBy, &c.CreatedAt, &c.UpdatedAt,
			&c.ExecutionRecordedBy,
		&c.Jurisdiction, &c.TemplateID, &c.DocumentHash, &c.AutoRenew, &c.RenewalNoticeDays, &c.RowVersion,
		); err != nil {
			return nil, 0, err
		}
		c.ContractType = domain.ContractType(ctype)
		c.Status = domain.ContractStatus(status)
		c.SignatureStatus = domain.SignatureStatus(sigStatus)
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}
	_ = tx.Commit(ctx)
	return out, total, nil
}

// UpdateContract is LEG-05's named CreateVersion command. It may only act
// while the contract is DRAFT or REVIEW: an approved-for-signature version
// is immutable (LEG-05 §7.1) — ApproveContract and everything after it is
// what makes this refuse past that point, by locking the row and checking
// status before any write, the same pattern as every other protected
// transition in this codebase.
func (s *PgStore) UpdateContract(ctx context.Context, c *domain.Contract, changeSummary string, a Audit) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := s.setRLS(ctx, tx); err != nil {
		return err
	}

	var currentStatus string
	var currentRowVersion int64
	if err := tx.QueryRow(ctx,
		`SELECT status, row_version FROM contracts WHERE contract_id=$1 AND tenant_id=$2 FOR UPDATE`,
		c.ContractID, middleware.GetTenantID(ctx),
	).Scan(&currentStatus, &currentRowVersion); err != nil {
		if errorsIs(err, pgx.ErrNoRows) {
			return domain.ErrContractNotFound
		}
		return err
	}
	if err := checkExpectedVersion(ctx, currentRowVersion); err != nil {
		return err
	}
	if domain.ContractStatus(currentStatus) != domain.ContractStatusDraft && domain.ContractStatus(currentStatus) != domain.ContractStatusReview {
		return domain.ErrWrongLifecycleStatus
	}

	c.Version++
	c.UpdatedAt = time.Now().UTC()

	_, err = tx.Exec(ctx, `
		UPDATE contracts
		SET title=$1, description=$2, counterparty_name=$3, effective_to=$4,
		    currency=$5, total_value=$6, version=$7, updated_at=$8,
		    jurisdiction=NULLIF($11,''), template_id=NULLIF($12,''),
		    auto_renew=$13, renewal_notice_days=$14
		WHERE contract_id=$9 AND tenant_id=$10`,
		c.Title, c.Description, c.CounterpartyName, c.EffectiveTo,
		c.Currency, c.TotalValue, c.Version, c.UpdatedAt, c.ContractID,
		middleware.GetTenantID(ctx),
		c.Jurisdiction, c.TemplateID, c.AutoRenew, c.RenewalNoticeDays,
	)
	if err != nil {
		return fmt.Errorf("update contract: %w", err)
	}
	if err := updateProfileTx(ctx, tx, c); err != nil {
		return fmt.Errorf("update jurisdiction profile: %w", err)
	}

	if err := s.snapshotVersion(ctx, tx, c, changeSummary); err != nil {
		return fmt.Errorf("snapshot version: %w", err)
	}
	if err := s.emit(ctx, tx, "contract.updated", c, a); err != nil {
		return err
	}

	return s.commitContract(ctx, tx, c)
}

// lockContract reads a contract FOR UPDATE inside an open transaction — the
// row lock that makes a read-then-write lifecycle transition atomic, same
// pattern as board-resolutions-svc's scanResolution.
func (s *PgStore) lockContract(ctx context.Context, tx pgx.Tx, id string) (*domain.Contract, error) {
	var c domain.Contract
	var ctype, status, sigStatus string
	err := tx.QueryRow(ctx, `
		SELECT contract_id, tenant_id, legal_entity_id, contract_type, title,
		       COALESCE(description,''), counterparty_id, counterparty_name, status, signature_status, version,
		       `+effectiveDateColumns+`,
		       submitted_at, submitted_by, approved_at, approved_by, signature_sent_at, executed_at, signed_by,
		       effective_at, amended_at, amended_by, renewed_at, renewed_by,
		       terminated_at, terminated_by, termination_note,
		       currency, total_value, document_vault_id, governance_decision_id, created_by, created_at, updated_at,
		       execution_recorded_by,
		       COALESCE(jurisdiction,''), COALESCE(template_id,''), document_hash, auto_renew, renewal_notice_days, row_version
		FROM contracts WHERE contract_id = $1 AND tenant_id = $2 FOR UPDATE`,
		id, middleware.GetTenantID(ctx),
	).Scan(
		&c.ContractID, &c.TenantID, &c.LegalEntityID, &ctype, &c.Title,
		&c.Description, &c.CounterpartyID, &c.CounterpartyName, &status, &sigStatus, &c.Version,
		&c.EffectiveFrom, &c.EffectiveTo,
		&c.SubmittedAt, &c.SubmittedBy, &c.ApprovedAt, &c.ApprovedBy, &c.SignatureSentAt, &c.ExecutedAt, &c.SignedBy,
		&c.EffectiveAt, &c.AmendedAt, &c.AmendedBy, &c.RenewedAt, &c.RenewedBy,
		&c.TerminatedAt, &c.TerminatedBy, &c.TerminationNote,
		&c.Currency, &c.TotalValue, &c.DocumentVaultID, &c.GovernanceDecisionID, &c.CreatedBy, &c.CreatedAt, &c.UpdatedAt,
		&c.ExecutionRecordedBy,
		&c.Jurisdiction, &c.TemplateID, &c.DocumentHash, &c.AutoRenew, &c.RenewalNoticeDays, &c.RowVersion,
	)
	if err != nil {
		if errorsIs(err, pgx.ErrNoRows) {
			return nil, domain.ErrContractNotFound
		}
		return nil, err
	}
	if err := checkExpectedVersion(ctx, c.RowVersion); err != nil {
		return nil, err
	}
	c.ContractType = domain.ContractType(ctype)
	c.Status = domain.ContractStatus(status)
	c.SignatureStatus = domain.SignatureStatus(sigStatus)
	return &c, nil
}

// SubmitReview moves DRAFT -> REVIEW.
func (s *PgStore) SubmitReview(ctx context.Context, id string, a Audit) (*domain.Contract, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := s.setRLS(ctx, tx); err != nil {
		return nil, err
	}

	c, err := s.lockContract(ctx, tx, id)
	if err != nil {
		return nil, err
	}
	if c.Status != domain.ContractStatusDraft {
		return nil, domain.ErrWrongLifecycleStatus
	}

	now := time.Now().UTC()
	c.Status = domain.ContractStatusReview
	submittedBy := a.ActorID
	c.SubmittedBy = &submittedBy
	c.SubmittedAt = &now
	c.UpdatedAt = now

	if _, err := tx.Exec(ctx, `
		UPDATE contracts SET status=$1, submitted_by=$2, submitted_at=$3, updated_at=$4
		WHERE contract_id=$5 AND tenant_id=$6`,
		string(c.Status), c.SubmittedBy, c.SubmittedAt, c.UpdatedAt, id, middleware.GetTenantID(ctx),
	); err != nil {
		return nil, err
	}
	if err := s.emit(ctx, tx, "contract.submitted_for_review", c, a); err != nil {
		return nil, err
	}
	if err := s.trail(ctx, tx, c, domain.TrailSubmitted, a, "", "", ""); err != nil {
		return nil, err
	}
	if err := s.commitContract(ctx, tx, c); err != nil {
		return nil, err
	}
	return c, nil
}

// ApproveContract moves REVIEW -> APPROVED, past which the version is
// immutable (LEG-05 §7.1). Segregation of duties (LEG-05 §Authorization/SoD:
// "self-approval blocked") is re-checked against the locked row: the
// principal who submitted the contract for review may not be the one who
// approves it.
func (s *PgStore) ApproveContract(ctx context.Context, id, governanceDecisionID string, a Audit) (*domain.Contract, error) {
	return s.ApproveContractSealed(ctx, id, governanceDecisionID, "", "", a)
}

// ApproveContractSealed is ApproveContract that also seals the digest of the final document (and where it is
// held) at approval. Execution later must present the same digest, or the approval is invalidated. An empty
// digest seals nothing, which leaves the contract with no digest to compare against.
//
// Approval is also refused while a policy-required review is not approved for this version, or while a linked
// clause is not active or not found.
func (s *PgStore) ApproveContractSealed(ctx context.Context, id, governanceDecisionID, vaultID, docHash string, a Audit) (*domain.Contract, error) {
	approvedBy := a.ActorID
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := s.setRLS(ctx, tx); err != nil {
		return nil, err
	}

	c, err := s.lockContract(ctx, tx, id)
	if err != nil {
		return nil, err
	}
	if c.Status != domain.ContractStatusReview {
		return nil, domain.ErrWrongLifecycleStatus
	}
	if c.SubmittedBy != nil && *c.SubmittedBy == approvedBy {
		return nil, domain.ErrSelfApprovalNotAllowed
	}
	if err := jurisdictionGateTx(ctx, tx, c, domain.ActionApprove); err != nil {
		return nil, err
	}
	if out, err := outstandingReviews(ctx, tx, c); err != nil {
		return nil, err
	} else if len(out) > 0 {
		return nil, fmt.Errorf("%w: %s", domain.ErrReviewsOutstanding, strings.Join(out, ", "))
	}
	if n, err := unusableClauseLinks(ctx, tx, c); err != nil {
		return nil, err
	} else if n > 0 {
		return nil, domain.ErrClauseNotUsable
	}

	now := time.Now().UTC()
	c.Status = domain.ContractStatusApproved
	c.ApprovedBy = &approvedBy
	c.ApprovedAt = &now
	c.GovernanceDecisionID = &governanceDecisionID
	c.UpdatedAt = now
	c.Version++

	if _, err := tx.Exec(ctx, `
		UPDATE contracts
		SET status=$1, approved_by=$2, approved_at=$3, governance_decision_id=$4, version=$5, updated_at=$6
		WHERE contract_id=$7 AND tenant_id=$8`,
		string(c.Status), c.ApprovedBy, c.ApprovedAt, c.GovernanceDecisionID, c.Version, c.UpdatedAt, id,
		middleware.GetTenantID(ctx),
	); err != nil {
		return nil, err
	}
	if _, err := tx.Exec(ctx, `
		UPDATE contracts SET approved_document_hash=NULLIF($1,''), approved_document_vault_id=NULLIF($2,'')
		WHERE contract_id=$3 AND tenant_id=$4`, docHash, vaultID, id, middleware.GetTenantID(ctx)); err != nil {
		return nil, err
	}
	if err := s.trail(ctx, tx, c, domain.TrailApproved, a, governanceDecisionID, docHash, ""); err != nil {
		return nil, err
	}
	if err := s.snapshotVersion(ctx, tx, c, "Contract approved"); err != nil {
		return nil, err
	}
	if err := s.emit(ctx, tx, "contract.approved", c, a); err != nil {
		return nil, err
	}
	if err := s.commitContract(ctx, tx, c); err != nil {
		return nil, err
	}
	return c, nil
}

// SendForSignature moves the Signature dimension NOT_REQUESTED -> SENT.
// Requires the contract already be APPROVED — the Instrument lifecycle
// dimension is untouched, per LEG-05 §2.2's orthogonality rule.
func (s *PgStore) SendForSignature(ctx context.Context, id string, a Audit) (*domain.Contract, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := s.setRLS(ctx, tx); err != nil {
		return nil, err
	}

	c, err := s.lockContract(ctx, tx, id)
	if err != nil {
		return nil, err
	}
	if c.Status != domain.ContractStatusApproved {
		return nil, domain.ErrWrongLifecycleStatus
	}
	if err := jurisdictionGateTx(ctx, tx, c, domain.ActionSendForSignature); err != nil {
		return nil, err
	}

	now := time.Now().UTC()
	c.SignatureStatus = domain.SignatureStatusSent
	c.SignatureSentAt = &now
	c.UpdatedAt = now

	if _, err := tx.Exec(ctx, `
		UPDATE contracts SET signature_status=$1, signature_sent_at=$2, updated_at=$3
		WHERE contract_id=$4 AND tenant_id=$5`,
		string(c.SignatureStatus), c.SignatureSentAt, c.UpdatedAt, id, middleware.GetTenantID(ctx),
	); err != nil {
		return nil, err
	}
	if err := s.emit(ctx, tx, "contract.sent_for_signature", c, a); err != nil {
		return nil, err
	}
	if err := s.trail(ctx, tx, c, domain.TrailSentForSignature, a, "", "", ""); err != nil {
		return nil, err
	}
	if err := s.commitContract(ctx, tx, c); err != nil {
		return nil, err
	}
	return c, nil
}

// RecordExecution moves the Signature dimension to COMPLETED and the
// Instrument lifecycle dimension APPROVED -> EXECUTED -> EFFECTIVE.
//
// Executed immediately implies Effective in this pass: a future-dated
// effective_from that differs from the execution date would need a
// scheduler this service does not have — documented limitation, same
// honesty as the voter-roster and tax-jurisdiction deferrals elsewhere in
// this codebase.
//
// signed_by is signing evidence (the signatory named on the instrument), not
// the caller; the authenticated principal who recorded the execution is
// stored separately as execution_recorded_by.
func (s *PgStore) RecordExecution(ctx context.Context, id string, req *domain.RecordExecutionRequest, a Audit) (*domain.Contract, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := s.setRLS(ctx, tx); err != nil {
		return nil, err
	}

	c, err := s.lockContract(ctx, tx, id)
	if err != nil {
		return nil, err
	}
	if c.Status != domain.ContractStatusApproved {
		return nil, domain.ErrWrongLifecycleStatus
	}
	if c.SignatureStatus != domain.SignatureStatusSent && c.SignatureStatus != domain.SignatureStatusPartiallySigned {
		return nil, domain.ErrSignatureNotSent
	}
	if err := jurisdictionGateTx(ctx, tx, c, domain.ActionExecute); err != nil {
		return nil, err
	}
	// Q11: no APPROVED execution policy for this contract type x jurisdiction x PROVIDER_ESIGN blocks verified
	// execution, and a mandatory formality the provider path cannot evidence is never waived.
	policy, err := providerPolicyGateTx(ctx, tx, c)
	if err != nil {
		return nil, err
	}
	// The execution gate's deviation check, repeated here under the contract row
	// lock. The handler checks it too, to tell the caller why; this is the check
	// that cannot be raced, because CreateDeviation and DecideDeviation lock the
	// same row.
	blocking, err := countBlockingDeviations(ctx, tx, id)
	if err != nil {
		return nil, err
	}
	if blocking > 0 {
		return nil, domain.ErrDeviationsUncleared
	}

	// The digest sealed at approval is what was approved for signature. If a document is presented that differs, the
	// approval no longer covers it: invalidate it (and commit that) rather than execute something else.
	var approvedHash *string
	if err := tx.QueryRow(ctx, `SELECT approved_document_hash FROM contracts WHERE contract_id=$1 AND tenant_id=$2`,
		id, middleware.GetTenantID(ctx)).Scan(&approvedHash); err != nil {
		return nil, err
	}
	if approvedHash != nil {
		presented := strings.ToLower(strings.TrimSpace(req.DocumentHash))
		if presented == "" {
			return nil, domain.ErrDocumentDigestRequired
		}
		if presented != *approvedHash {
			reason := "document digest at execution (" + presented + ") differs from the approved digest (" + *approvedHash + ")"
			if err := s.invalidateApprovalTx(ctx, tx, c, a, reason); err != nil {
				return nil, err
			}
			if err := tx.Commit(ctx); err != nil {
				return nil, err
			}
			return nil, domain.ErrDocumentDigestChanged
		}
	}

	now := time.Now().UTC()
	c.Status = domain.ContractStatusEffective
	c.SignatureStatus = domain.SignatureStatusCompleted
	c.ExecutedAt = &now
	c.EffectiveAt = &now
	signedBy := req.SignedBy
	c.SignedBy = &signedBy
	recordedBy := a.ActorID
	c.ExecutionRecordedBy = &recordedBy
	c.DocumentVaultID = req.DocumentVaultID
	if req.DocumentHash != "" {
		h := req.DocumentHash
		c.DocumentHash = &h
	}
	c.UpdatedAt = now
	c.Version++

	if _, err := tx.Exec(ctx, `
		UPDATE contracts
		SET status=$1, signature_status=$2, executed_at=$3, effective_at=$4, signed_by=$5,
		    document_vault_id=$6, version=$7, updated_at=$8, execution_recorded_by=$11,
		    document_hash=$12
		WHERE contract_id=$9 AND tenant_id=$10`,
		string(c.Status), string(c.SignatureStatus), c.ExecutedAt, c.EffectiveAt, c.SignedBy,
		c.DocumentVaultID, c.Version, c.UpdatedAt, id, middleware.GetTenantID(ctx), c.ExecutionRecordedBy,
		c.DocumentHash,
	); err != nil {
		return nil, err
	}
	provArts := []domain.EvidenceArtefact{}
	if c.DocumentVaultID != nil && c.DocumentHash != nil {
		provArts = append(provArts, domain.EvidenceArtefact{Ref: *c.DocumentVaultID, SHA256: *c.DocumentHash})
	}
	if err := insertExecutionRecordTx(ctx, tx, c, &domain.ExecutionRecord{
		ExecutionMethod: domain.FormProviderESign, PolicyID: policy.PolicyID, PolicyKey: policy.PolicyKey, PolicyVersion: policy.PolicyVersion,
		EvidenceArtefacts: provArts, RecordedBy: a.ActorID, RecordedAt: now,
	}); err != nil {
		return nil, fmt.Errorf("insert execution record: %w", err)
	}
	summary := "Contract executed and effective"
	if req.SignatoryPrincipalID != "" {
		summary += "; signatory " + req.SignatoryPrincipalID + " validated for CONTRACT_SIGN"
	}
	if err := s.snapshotVersion(ctx, tx, c, summary); err != nil {
		return nil, err
	}
	if err := s.emit(ctx, tx, "contract.executed", c, a); err != nil {
		return nil, err
	}
	docHash := ""
	if c.DocumentHash != nil {
		docHash = *c.DocumentHash
	}
	if err := s.trail(ctx, tx, c, domain.TrailExecuted, a, "", docHash, ""); err != nil {
		return nil, err
	}
	if err := s.commitContract(ctx, tx, c); err != nil {
		return nil, err
	}
	return c, nil
}

// AmendContract records a protected change to an EFFECTIVE contract. The
// contract itself stays EFFECTIVE throughout — amendment is an event and a
// new immutable version, not a new status (see migration 000003's doc
// comment for why).
//
// amended_by is the authenticated principal (a.ActorID), never the body's
// amended_by — the handler refuses a body value that disagrees.
func (s *PgStore) AmendContract(ctx context.Context, id string, req *domain.AmendContractRequest, a Audit) (*domain.Contract, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := s.setRLS(ctx, tx); err != nil {
		return nil, err
	}

	c, err := s.lockContract(ctx, tx, id)
	if err != nil {
		return nil, err
	}
	if c.Status != domain.ContractStatusEffective {
		return nil, domain.ErrWrongLifecycleStatus
	}

	if req.Title != "" {
		c.Title = req.Title
	}
	if req.Description != "" {
		c.Description = req.Description
	}
	if req.CounterpartyName != "" {
		c.CounterpartyName = req.CounterpartyName
	}
	if req.TotalValue > 0 {
		c.TotalValue = req.TotalValue
	}
	now := time.Now().UTC()
	amendedBy := a.ActorID
	c.AmendedBy = &amendedBy
	c.AmendedAt = &now
	c.UpdatedAt = now
	c.Version++

	if _, err := tx.Exec(ctx, `
		UPDATE contracts
		SET title=$1, description=$2, counterparty_name=$3, total_value=$4,
		    amended_by=$5, amended_at=$6, version=$7, updated_at=$8
		WHERE contract_id=$9 AND tenant_id=$10`,
		c.Title, c.Description, c.CounterpartyName, c.TotalValue,
		c.AmendedBy, c.AmendedAt, c.Version, c.UpdatedAt, id, middleware.GetTenantID(ctx),
	); err != nil {
		return nil, err
	}
	summary := req.ChangeSummary
	if summary == "" {
		summary = "Contract amended"
	}
	const eventType = "contract.amended"
	if err := s.snapshotVersion(ctx, tx, c, summary); err != nil {
		return nil, err
	}
	if err := s.emit(ctx, tx, eventType, c, a); err != nil {
		return nil, err
	}
	if err := s.commitContract(ctx, tx, c); err != nil {
		return nil, err
	}
	return c, nil
}

// RenewContract extends an EFFECTIVE contract's term. Like AmendContract,
// the contract stays EFFECTIVE — renewal is an event and a new version, not
// a status change.
//
// renewed_by is the authenticated principal (a.ActorID).
func (s *PgStore) RenewContract(ctx context.Context, id string, req *domain.RenewContractRequest, a Audit) (*domain.Contract, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := s.setRLS(ctx, tx); err != nil {
		return nil, err
	}

	c, err := s.lockContract(ctx, tx, id)
	if err != nil {
		return nil, err
	}
	if c.Status != domain.ContractStatusEffective {
		return nil, domain.ErrWrongLifecycleStatus
	}

	now := time.Now().UTC()
	newEffectiveTo := req.NewEffectiveTo
	c.EffectiveTo = &newEffectiveTo
	renewedBy := a.ActorID
	c.RenewedBy = &renewedBy
	c.RenewedAt = &now
	c.UpdatedAt = now
	c.Version++

	if _, err := tx.Exec(ctx, `
		UPDATE contracts
		SET effective_to=$1, renewed_by=$2, renewed_at=$3, version=$4, updated_at=$5
		WHERE contract_id=$6 AND tenant_id=$7`,
		c.EffectiveTo, c.RenewedBy, c.RenewedAt, c.Version, c.UpdatedAt, id, middleware.GetTenantID(ctx),
	); err != nil {
		return nil, err
	}
	summary := req.ChangeSummary
	if summary == "" {
		summary = "Contract renewed"
	}
	const eventType = "contract.renewed"
	if err := s.snapshotVersion(ctx, tx, c, summary); err != nil {
		return nil, err
	}
	if err := s.emit(ctx, tx, eventType, c, a); err != nil {
		return nil, err
	}
	if err := s.commitContract(ctx, tx, c); err != nil {
		return nil, err
	}
	return c, nil
}

// TerminateContract marks a contract TERMINATED and records termination
// metadata. Only a contract that has actually reached APPROVED or later may
// be terminated — a DRAFT/REVIEW contract was never in force and has
// nothing to terminate.
//
// terminated_by is the authenticated principal (a.ActorID).
func (s *PgStore) TerminateContract(ctx context.Context, id string, req *domain.TerminateContractRequest, a Audit) (*domain.Contract, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := s.setRLS(ctx, tx); err != nil {
		return nil, err
	}

	c, err := s.lockContract(ctx, tx, id)
	if err != nil {
		return nil, err
	}
	if c.Status.IsFinal() {
		return nil, domain.ErrContractTerminated
	}
	if c.Status == domain.ContractStatusDraft || c.Status == domain.ContractStatusReview {
		return nil, domain.ErrWrongLifecycleStatus
	}

	now := time.Now().UTC()
	todayStr := now.Format("2006-01-02")
	c.Status = domain.ContractStatusTerminated
	terminatedBy := a.ActorID
	c.TerminatedBy = &terminatedBy
	c.TerminatedAt = &now
	note := req.TerminationNote
	c.TerminationNote = &note
	c.EffectiveTo = &todayStr
	c.UpdatedAt = now
	c.Version++

	_, err = tx.Exec(ctx, `
		UPDATE contracts
		SET status=$1, terminated_by=$2, terminated_at=$3, termination_note=$4,
		    effective_to=$5, version=$6, updated_at=$7
		WHERE contract_id=$8 AND tenant_id=$9`,
		string(c.Status), c.TerminatedBy, c.TerminatedAt, c.TerminationNote,
		c.EffectiveTo, c.Version, c.UpdatedAt, id, middleware.GetTenantID(ctx),
	)
	if err != nil {
		return nil, err
	}

	if err := s.snapshotVersion(ctx, tx, c, "Contract terminated: "+req.TerminationNote); err != nil {
		return nil, err
	}
	if err := s.emit(ctx, tx, "contract.terminated", c, a); err != nil {
		return nil, err
	}

	if err := s.commitContract(ctx, tx, c); err != nil {
		return nil, err
	}
	return c, nil
}

// ListContractVersions returns the immutable version history of a contract.
func (s *PgStore) ListContractVersions(ctx context.Context, contractID string) ([]domain.ContractVersion, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := s.setRLS(ctx, tx); err != nil {
		return nil, err
	}

	rows, err := tx.Query(ctx, `
		SELECT version_id, contract_id, tenant_id, version_number, status, title,
		       COALESCE(description,''), `+effectiveDateColumns+`, change_summary, created_by, created_at
		FROM contract_versions
		WHERE contract_id=$1 AND tenant_id=$2
		ORDER BY version_number ASC`,
		contractID, middleware.GetTenantID(ctx),
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []domain.ContractVersion
	for rows.Next() {
		var v domain.ContractVersion
		var status string
		if err := rows.Scan(
			&v.VersionID, &v.ContractID, &v.TenantID, &v.VersionNumber, &status, &v.Title,
			&v.Description, &v.EffectiveFrom, &v.EffectiveTo, &v.ChangeSummary, &v.CreatedBy, &v.CreatedAt,
		); err != nil {
			return nil, err
		}
		v.Status = domain.ContractStatus(status)
		out = append(out, v)
	}
	_ = tx.Commit(ctx)
	return out, nil
}

func errorsIs(err, target error) bool {
	return err == target || (err != nil && err.Error() == target.Error())
}
