// Package store implements payment-run-svc's persistence.
package store

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.uber.org/zap"

	"zoiko.io/payment-run-svc/internal/domain"
	"zoiko.io/payment-run-svc/internal/middleware"
)

func isInvalidUUID(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "22P02"
}

func isUniqueViolation(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23505"
}

type nullString struct{ dest *string }

func (n *nullString) Scan(src interface{}) error {
	if src == nil {
		*n.dest = ""
		return nil
	}
	s, _ := src.(string)
	*n.dest = s
	return nil
}

// Store is the interface the handler depends on.
type Store interface {
	// QueryUnappliedSupplierPayments serves the FIN-CTRL-030 control population (see control_population.go).
	QueryUnappliedSupplierPayments(ctx context.Context, tenantID string, q domain.UnappliedPaymentsQuery) (*domain.ControlPopulationPage, error)

	CreateRun(ctx context.Context, tenantID string, req domain.CreateRunRequest, instructions []domain.RunInstruction, principalID string) (*domain.PaymentRun, []domain.RunInstruction, error)
	// ReplayCreateRun and CreateRunClaimed are CreateRun under an Idempotency-Key (tracker ID-06).
	ReplayCreateRun(ctx context.Context, tenantID, idempotencyKey, requestHash string) (*domain.PaymentRun, []domain.RunInstruction, bool, error)
	CreateRunClaimed(ctx context.Context, tenantID string, req domain.CreateRunRequest, instructions []domain.RunInstruction, principalID, idempotencyKey, requestHash string) (*domain.PaymentRun, []domain.RunInstruction, bool, error)
	FindRun(ctx context.Context, runID string) (*domain.PaymentRun, error)
	ListInstructions(ctx context.Context, runID string) ([]domain.RunInstruction, error)
	FindInstruction(ctx context.Context, instructionID string) (*domain.RunInstruction, error)

	ValidateRun(ctx context.Context, runID, principalID string) (*domain.PaymentRun, error)
	MarkInstructionConsumed(ctx context.Context, instructionID string) error
	SetInstructionAttemptID(ctx context.Context, instructionID, providerAttemptID string) error
	SetInstructionBnk07PaymentID(ctx context.Context, instructionID, bnk07PaymentID string) error
	LockRun(ctx context.Context, runID, principalID string) (*domain.PaymentRun, error)
	MarkRunException(ctx context.Context, runID, reason, principalID string) (*domain.PaymentRun, error)
	// BindSubmitKey records the run's submit idempotency key the first time
	// SubmitPaymentRun is called on a LOCKED run, before anything is sent to
	// Banking. A later call with a different key gets
	// ErrIdempotencyKeyMismatch.
	BindSubmitKey(ctx context.Context, runID, idempotencyKey string) (*domain.PaymentRun, error)
	SubmitRun(ctx context.Context, runID, idempotencyKey, principalID string) (*domain.PaymentRun, error)

	ListUnappliedPayables(ctx context.Context, instructionID string) ([]domain.InstructionPayable, error)
	MarkPayableApplied(ctx context.Context, instructionID, payableSource, sourceReference string) error
	CancelRun(ctx context.Context, runID string, req domain.CancelRunRequest, principalID string) (*domain.PaymentRun, error)
	CloseRun(ctx context.Context, runID string, req domain.CloseRunRequest, principalID string) (*domain.PaymentRun, error)

	ReconcileInstruction(ctx context.Context, req domain.ReconcileInstructionRequest, principalID string) (*domain.RunInstruction, bool, error)
	UpdateRunAggregateStatus(ctx context.Context, runID string, newStatus domain.RunStatus, principalID string) (*domain.PaymentRun, error)
	RetryInstruction(ctx context.Context, instructionID, principalID string) error

	ListEvents(ctx context.Context, runID string) ([]domain.RunEvent, error)

	ListAccountingRequests(ctx context.Context, runID string) ([]AccountingRequest, error)
	RequeueAccountingRequests(ctx context.Context, runID string) (int64, error)
}

type PgStore struct {
	accounting AccountingConfig
	pool       *pgxpool.Pool
	log        *zap.Logger
}

func NewPgStore(pool *pgxpool.Pool, log *zap.Logger) *PgStore {
	return &PgStore{pool: pool, log: log, accounting: DefaultAccountingConfig()}
}

func (s *PgStore) withTenant(ctx context.Context, fn func(pgx.Tx) error) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if _, err := tx.Exec(ctx, "SELECT set_config('app.tenant_id', $1, true)", middleware.TenantFromContext(ctx)); err != nil {
		return fmt.Errorf("set_config app.tenant_id: %w", err)
	}
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func (s *PgStore) recordEvent(ctx context.Context, tx pgx.Tx, tenantID *string, runID, eventType, detail, actorPrincipalID string) error {
	_, err := tx.Exec(ctx, `
		INSERT INTO run_events (event_id, tenant_id, run_id, event_type, detail, actor_principal_id)
		VALUES ($1, $2, $3, $4, $5, $6)`,
		uuid.New().String(), tenantID, runID, eventType, detail, actorPrincipalID,
	)
	return err
}

// ── runs ─────────────────────────────────────────────────────────────────────

const runColumns = `
	run_id, tenant_id, legal_entity_id, paying_bank_account_ref, currency, value_date, payment_method,
	status, idempotency_key, created_by_principal_id, validated_at, locked_at, submitted_at, closed_at,
	exception_reason, cancel_reason, close_note, created_at, updated_at`

func scanRun(row pgx.Row) (*domain.PaymentRun, error) {
	r := &domain.PaymentRun{}
	err := row.Scan(&r.RunID, &r.TenantID, &r.LegalEntityID, &r.PayingBankAccountRef, &r.Currency, &r.ValueDate,
		&r.PaymentMethod, &r.Status, &nullString{&r.IdempotencyKey}, &r.CreatedByPrincipalID, &r.ValidatedAt,
		&r.LockedAt, &r.SubmittedAt, &r.ClosedAt, &nullString{&r.ExceptionReason}, &nullString{&r.CancelReason},
		&nullString{&r.CloseNote}, &r.CreatedAt, &r.UpdatedAt)
	if err != nil {
		return nil, err
	}
	return r, nil
}

const instructionInsertColumns = `
	instruction_id, tenant_id, run_id, authorization_id, authorization_fingerprint, payee_ref, net_amount, currency, status, status_reason, consumed_at,
	provider_attempt_id, bnk07_payment_id, created_at`

// instructionColumns reads the insert columns plus net_amount's own text, the
// exact amount sent to Banking (tracker PY-07).
const instructionColumns = instructionInsertColumns + `, net_amount::text`

func scanInstruction(row pgx.Row) (*domain.RunInstruction, error) {
	i := &domain.RunInstruction{}
	err := row.Scan(&i.InstructionID, &i.TenantID, &i.RunID, &i.AuthorizationID, &i.AuthorizationFingerprint, &i.PayeeRef, &i.NetAmount,
		&i.Currency, &i.Status, &i.StatusReason, &i.ConsumedAt, &i.ProviderAttemptID, &i.Bnk07PaymentID, &i.CreatedAt, &i.NetAmountText)
	if err != nil {
		return nil, err
	}
	return i, nil
}

const instructionPayableColumns = `
	instruction_id, payable_source, source_reference, gross_amount, withholding_amount, net_amount, payable_applied_at`

func scanInstructionPayable(row pgx.Row) (*domain.InstructionPayable, error) {
	p := &domain.InstructionPayable{}
	err := row.Scan(&p.InstructionID, &p.PayableSource, &p.SourceReference, &p.GrossAmount, &p.WithholdingAmount, &p.NetAmount, &p.PayableAppliedAt)
	if err != nil {
		return nil, err
	}
	return p, nil
}

// CreateRun relies on the migration's unique index on
// (authorization_id, payee_ref) to reject an authorization already used by
// another run. Each instruction's payables are inserted in the same
// transaction.
func (s *PgStore) CreateRun(ctx context.Context, tenantID string, req domain.CreateRunRequest, instructions []domain.RunInstruction, principalID string) (*domain.PaymentRun, []domain.RunInstruction, error) {
	var run *domain.PaymentRun
	var out []domain.RunInstruction
	err := s.withTenant(ctx, func(tx pgx.Tx) error {
		var err error
		run, out, err = s.insertRun(ctx, tx, tenantID, req, instructions, principalID)
		return err
	})
	if isUniqueViolation(err) {
		return nil, nil, domain.ErrAuthorizationNotEligible
	}
	if errors.Is(err, domain.ErrAmountNotExact) {
		return nil, nil, err
	}
	if err != nil {
		s.log.Error("pg CreateRun failed", zap.Error(err))
		return nil, nil, fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}
	return run, out, nil
}

// insertRun writes one DRAFT run, its per-payee instructions and their payables, and the created event, in tx.
func (s *PgStore) insertRun(ctx context.Context, tx pgx.Tx, tenantID string, req domain.CreateRunRequest, instructions []domain.RunInstruction, principalID string) (*domain.PaymentRun, []domain.RunInstruction, error) {
	runID := uuid.New().String()
	var out []domain.RunInstruction
	run, err := scanRun(tx.QueryRow(ctx, `
			INSERT INTO payment_runs (`+runColumns+`)
			VALUES ($1, $2, $3, $4, $5, $6, $7, 'DRAFT', '', $8, NULL, NULL, NULL, NULL, '', '', '', NOW(), NOW())
			RETURNING `+runColumns,
		runID, nullableTenant(tenantID), req.LegalEntityID, req.PayingBankAccountRef, req.Currency,
		req.ValueDate, req.PaymentMethod, principalID,
	))
	if err != nil {
		return nil, nil, err
	}
	for _, ins := range instructions {
		// The net amount is written from its exact text, never from the
		// float64: the column must hold what Banking will be sent (PY-07).
		if cents, err := domain.ParseCents(ins.NetAmountText); err != nil || cents <= 0 {
			return nil, nil, fmt.Errorf("instruction for payee %q: %w", ins.PayeeRef, domain.ErrAmountNotExact)
		}
		id := uuid.New().String()
		created, err := scanInstruction(tx.QueryRow(ctx, `
			INSERT INTO run_instructions (`+instructionInsertColumns+`)
			VALUES ($1, $2, $3, $4, $5, $6, $7::numeric, $8, 'PENDING', '', NULL, '', '', NOW())
			RETURNING `+instructionColumns,
			id, run.TenantID, runID, ins.AuthorizationID, ins.AuthorizationFingerprint, ins.PayeeRef, ins.NetAmountText, ins.Currency,
		))
		if err != nil {
			return nil, nil, err
		}
		for _, p := range ins.Payables {
			cp, err := scanInstructionPayable(tx.QueryRow(ctx, `
				INSERT INTO run_instruction_payables (instruction_id, tenant_id, payable_source, source_reference, gross_amount, withholding_amount, net_amount)
				VALUES ($1, $2, $3, $4, $5, $6, $7)
				RETURNING `+instructionPayableColumns,
				id, run.TenantID, p.PayableSource, p.SourceReference, p.GrossAmount, p.WithholdingAmount, p.NetAmount,
			))
			if err != nil {
				return nil, nil, err
			}
			created.Payables = append(created.Payables, *cp)
		}
		out = append(out, *created)
	}
	return run, out, s.recordAndEnqueue(ctx, tx, run, domain.EventRunCreated, "", principalID)
}

const commandCreateRun = "CreateRun"

// claimedRunTx looks up an Idempotency-Key claim in tx. found=false means the key is unused. A claim for another command
// or another request is ErrIdempotencyKeyConflict. Otherwise it loads the claimed run as it stands now, every query
// filtered on the tenant explicitly (the runtime connects as a superuser, which bypasses RLS).
func (s *PgStore) claimedRunTx(ctx context.Context, tx pgx.Tx, tenantID, idempotencyKey, requestHash string) (*domain.PaymentRun, []domain.RunInstruction, bool, error) {
	var command, hash, runID string
	err := tx.QueryRow(ctx, `SELECT command, request_hash, run_id::text FROM command_idempotency
		WHERE tenant_id = $1 AND idempotency_key = $2`, tenantID, idempotencyKey).Scan(&command, &hash, &runID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil, false, nil
	}
	if err != nil {
		return nil, nil, false, err
	}
	if command != commandCreateRun || hash != requestHash {
		return nil, nil, false, domain.ErrIdempotencyKeyConflict
	}
	run, err := scanRun(tx.QueryRow(ctx, `SELECT `+runColumns+` FROM payment_runs WHERE tenant_id = $1 AND run_id = $2`, tenantID, runID))
	if err != nil {
		return nil, nil, false, err
	}
	rows, err := tx.Query(ctx, `SELECT `+instructionColumns+` FROM run_instructions
		WHERE tenant_id = $1 AND run_id = $2 ORDER BY created_at, instruction_id`, tenantID, runID)
	if err != nil {
		return nil, nil, false, err
	}
	var out []domain.RunInstruction
	for rows.Next() {
		i, err := scanInstruction(rows)
		if err != nil {
			rows.Close()
			return nil, nil, false, err
		}
		out = append(out, *i)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, nil, false, err
	}
	byID := make(map[string]int, len(out))
	for idx := range out {
		byID[out[idx].InstructionID] = idx
	}
	prows, err := tx.Query(ctx, `SELECT `+instructionPayableColumns+` FROM run_instruction_payables
		WHERE tenant_id = $1 AND instruction_id IN (SELECT instruction_id FROM run_instructions WHERE tenant_id = $1 AND run_id = $2)
		ORDER BY instruction_id, payable_source, source_reference`, tenantID, runID)
	if err != nil {
		return nil, nil, false, err
	}
	defer prows.Close()
	for prows.Next() {
		p, err := scanInstructionPayable(prows)
		if err != nil {
			return nil, nil, false, err
		}
		if idx, ok := byID[p.InstructionID]; ok {
			out[idx].Payables = append(out[idx].Payables, *p)
		}
	}
	return run, out, true, prows.Err()
}

// claimErr maps a claimed-command failure: conflict and tenant errors pass through, a non-UUID tenant is a caller
// error (it can never own a run), anything else is the store being unavailable.
func (s *PgStore) claimErr(op string, err error) error {
	switch {
	case errors.Is(err, domain.ErrIdempotencyKeyConflict), errors.Is(err, domain.ErrAuthorizationNotEligible),
		errors.Is(err, domain.ErrAmountNotExact):
		return err
	case isInvalidUUID(err):
		return domain.ErrTenantRequired
	}
	s.log.Error("pg "+op+" failed", zap.Error(err))
	return fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
}

// ReplayCreateRun answers a retried CreateRun from its claim BEFORE the handler calls payment-authorization-svc and
// payment-proposal-svc: a retry must be answered even when those are down, or when the authorization it used now reads
// as no longer eligible because the first attempt used it.
func (s *PgStore) ReplayCreateRun(ctx context.Context, tenantID, idempotencyKey, requestHash string) (*domain.PaymentRun, []domain.RunInstruction, bool, error) {
	if tenantID == "" {
		return nil, nil, false, domain.ErrTenantRequired
	}
	var run *domain.PaymentRun
	var out []domain.RunInstruction
	found := false
	err := s.withTenant(ctx, func(tx pgx.Tx) error {
		var err error
		run, out, found, err = s.claimedRunTx(ctx, tx, tenantID, idempotencyKey, requestHash)
		return err
	})
	if err != nil {
		return nil, nil, false, s.claimErr("ReplayCreateRun", err)
	}
	return run, out, found, nil
}

// CreateRunClaimed creates the run and claims the key in ONE transaction, or replays the claim if a concurrent attempt
// under the same key won meanwhile (replay=true). A unique violation means either that race (the claim's primary key)
// or that an authorization is already in another run (uq_run_instructions_authorization_payee); the whole transaction
// rolled back, so the claim is looked up again to tell the two apart.
func (s *PgStore) CreateRunClaimed(ctx context.Context, tenantID string, req domain.CreateRunRequest, instructions []domain.RunInstruction, principalID, idempotencyKey, requestHash string) (*domain.PaymentRun, []domain.RunInstruction, bool, error) {
	if idempotencyKey == "" {
		return nil, nil, false, domain.ErrIdempotencyKeyRequired
	}
	if tenantID == "" {
		return nil, nil, false, domain.ErrTenantRequired
	}
	var run *domain.PaymentRun
	var out []domain.RunInstruction
	replay := false
	err := s.withTenant(ctx, func(tx pgx.Tx) error {
		var err error
		if run, out, replay, err = s.claimedRunTx(ctx, tx, tenantID, idempotencyKey, requestHash); err != nil || replay {
			return err
		}
		if run, out, err = s.insertRun(ctx, tx, tenantID, req, instructions, principalID); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `INSERT INTO command_idempotency (tenant_id, idempotency_key, command, request_hash, run_id)
			VALUES ($1, $2, $3, $4, $5)`, tenantID, idempotencyKey, commandCreateRun, requestHash, run.RunID)
		return err
	})
	if isUniqueViolation(err) {
		run, out, replay, err = s.ReplayCreateRun(ctx, tenantID, idempotencyKey, requestHash)
		if err == nil && !replay {
			err = domain.ErrAuthorizationNotEligible
		}
		if err != nil {
			return nil, nil, false, err
		}
		return run, out, true, nil
	}
	if err != nil {
		return nil, nil, false, s.claimErr("CreateRunClaimed", err)
	}
	return run, out, replay, nil
}

func nullableTenant(tenantID string) *string {
	if tenantID == "" {
		return nil
	}
	return &tenantID
}

func (s *PgStore) FindRun(ctx context.Context, runID string) (*domain.PaymentRun, error) {
	var r *domain.PaymentRun
	err := s.withTenant(ctx, func(tx pgx.Tx) error {
		var err error
		r, err = scanRun(tx.QueryRow(ctx, `SELECT `+runColumns+` FROM payment_runs WHERE run_id = $1`, runID))
		return err
	})
	if errors.Is(err, pgx.ErrNoRows) || isInvalidUUID(err) {
		return nil, domain.ErrRunNotFound
	}
	if err != nil {
		s.log.Error("pg FindRun failed", zap.Error(err))
		return nil, fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}
	return r, nil
}

func (s *PgStore) ListInstructions(ctx context.Context, runID string) ([]domain.RunInstruction, error) {
	var out []domain.RunInstruction
	err := s.withTenant(ctx, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT `+instructionColumns+` FROM run_instructions WHERE run_id = $1 ORDER BY created_at ASC`, runID)
		if err != nil {
			return err
		}
		for rows.Next() {
			i, err := scanInstruction(rows)
			if err != nil {
				rows.Close()
				return err
			}
			out = append(out, *i)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}

		byID := make(map[string]int, len(out))
		for idx := range out {
			byID[out[idx].InstructionID] = idx
		}
		prows, err := tx.Query(ctx, `
			SELECT `+instructionPayableColumns+` FROM run_instruction_payables
			WHERE instruction_id IN (SELECT instruction_id FROM run_instructions WHERE run_id = $1)
			ORDER BY instruction_id, payable_source, source_reference`, runID)
		if err != nil {
			return err
		}
		defer prows.Close()
		for prows.Next() {
			p, err := scanInstructionPayable(prows)
			if err != nil {
				return err
			}
			if idx, ok := byID[p.InstructionID]; ok {
				out[idx].Payables = append(out[idx].Payables, *p)
			}
		}
		return prows.Err()
	})
	if isInvalidUUID(err) {
		return nil, nil
	}
	if err != nil {
		s.log.Error("pg ListInstructions failed", zap.Error(err))
		return nil, fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}
	return out, nil
}

func (s *PgStore) FindInstruction(ctx context.Context, instructionID string) (*domain.RunInstruction, error) {
	var i *domain.RunInstruction
	err := s.withTenant(ctx, func(tx pgx.Tx) error {
		var err error
		i, err = scanInstruction(tx.QueryRow(ctx, `SELECT `+instructionColumns+` FROM run_instructions WHERE instruction_id = $1`, instructionID))
		return err
	})
	if errors.Is(err, pgx.ErrNoRows) || isInvalidUUID(err) {
		return nil, domain.ErrInstructionNotFound
	}
	if err != nil {
		s.log.Error("pg FindInstruction failed", zap.Error(err))
		return nil, fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}
	return i, nil
}

// ── lifecycle ────────────────────────────────────────────────────────────────

func (s *PgStore) ValidateRun(ctx context.Context, runID, principalID string) (*domain.PaymentRun, error) {
	var r *domain.PaymentRun
	err := s.withTenant(ctx, func(tx pgx.Tx) error {
		var err error
		r, err = scanRun(tx.QueryRow(ctx, `
			UPDATE payment_runs SET status = 'VALIDATED', validated_at = NOW(), updated_at = NOW()
			WHERE run_id = $1 AND status = 'DRAFT'
			RETURNING `+runColumns,
			runID,
		))
		if err != nil {
			return err
		}
		return s.recordAndEnqueue(ctx, tx, r, domain.EventRunValidated, "", principalID)
	})
	if errors.Is(err, pgx.ErrNoRows) || isInvalidUUID(err) {
		return nil, domain.ErrInvalidTransition
	}
	if err != nil {
		s.log.Error("pg ValidateRun failed", zap.Error(err))
		return nil, fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}
	return r, nil
}

func (s *PgStore) MarkInstructionConsumed(ctx context.Context, instructionID string) error {
	err := s.withTenant(ctx, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `UPDATE run_instructions SET consumed_at = NOW() WHERE instruction_id = $1 AND consumed_at IS NULL`, instructionID)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return domain.ErrInstructionNotFound
		}
		return nil
	})
	if errors.Is(err, domain.ErrInstructionNotFound) || isInvalidUUID(err) {
		return domain.ErrInstructionNotFound
	}
	if err != nil {
		s.log.Error("pg MarkInstructionConsumed failed", zap.Error(err))
		return fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}
	return nil
}

// setInstructionRefOnce sets a write-once Banking reference column. Setting
// it again to the same value is a no-op (a resumed submit); a different
// value is refused — 000004's trigger enforces the same at the database.
func (s *PgStore) setInstructionRefOnce(ctx context.Context, column, instructionID, value string) error {
	err := s.withTenant(ctx, func(tx pgx.Tx) error {
		var current string
		if err := tx.QueryRow(ctx, `SELECT `+column+` FROM run_instructions WHERE instruction_id = $1 FOR UPDATE`, instructionID).Scan(&current); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return domain.ErrInstructionNotFound
			}
			return err
		}
		if current == value {
			return nil
		}
		if current != "" {
			return fmt.Errorf("%s already set to a different value for instruction %s", column, instructionID)
		}
		_, err := tx.Exec(ctx, `UPDATE run_instructions SET `+column+` = $1 WHERE instruction_id = $2`, value, instructionID)
		return err
	})
	if errors.Is(err, domain.ErrInstructionNotFound) || isInvalidUUID(err) {
		return domain.ErrInstructionNotFound
	}
	if err != nil {
		s.log.Error("pg setInstructionRefOnce failed", zap.String("column", column), zap.Error(err))
		return fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}
	return nil
}

func (s *PgStore) SetInstructionAttemptID(ctx context.Context, instructionID, providerAttemptID string) error {
	return s.setInstructionRefOnce(ctx, "provider_attempt_id", instructionID, providerAttemptID)
}

func (s *PgStore) SetInstructionBnk07PaymentID(ctx context.Context, instructionID, bnk07PaymentID string) error {
	return s.setInstructionRefOnce(ctx, "bnk07_payment_id", instructionID, bnk07PaymentID)
}

func (s *PgStore) LockRun(ctx context.Context, runID, principalID string) (*domain.PaymentRun, error) {
	var r *domain.PaymentRun
	err := s.withTenant(ctx, func(tx pgx.Tx) error {
		var err error
		r, err = scanRun(tx.QueryRow(ctx, `
			UPDATE payment_runs SET status = 'LOCKED', locked_at = NOW(), updated_at = NOW()
			WHERE run_id = $1 AND status = 'VALIDATED'
			RETURNING `+runColumns,
			runID,
		))
		if err != nil {
			return err
		}
		return s.recordAndEnqueue(ctx, tx, r, domain.EventRunLocked, "", principalID)
	})
	if errors.Is(err, pgx.ErrNoRows) || isInvalidUUID(err) {
		return nil, domain.ErrInvalidTransition
	}
	if err != nil {
		s.log.Error("pg LockRun failed", zap.Error(err))
		return nil, fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}
	return r, nil
}

// MarkRunException moves a run to EXCEPTION from any non-terminal status —
// used when LockRun's authorization-consumption sequence fails partway
// through, so a partial consumption is never silently left looking like a
// normal in-progress run.
func (s *PgStore) MarkRunException(ctx context.Context, runID, reason, principalID string) (*domain.PaymentRun, error) {
	var r *domain.PaymentRun
	err := s.withTenant(ctx, func(tx pgx.Tx) error {
		var err error
		r, err = scanRun(tx.QueryRow(ctx, `
			UPDATE payment_runs SET status = 'EXCEPTION', exception_reason = $2, updated_at = NOW()
			WHERE run_id = $1 AND status NOT IN ('COMPLETED', 'CANCELLED')
			RETURNING `+runColumns,
			runID, reason,
		))
		if err != nil {
			return err
		}
		return s.recordAndEnqueue(ctx, tx, r, domain.EventRunExceptionRaised, reason, principalID)
	})
	if errors.Is(err, pgx.ErrNoRows) || isInvalidUUID(err) {
		return nil, domain.ErrInvalidTransition
	}
	if err != nil {
		s.log.Error("pg MarkRunException failed", zap.Error(err))
		return nil, fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}
	return r, nil
}

func (s *PgStore) BindSubmitKey(ctx context.Context, runID, idempotencyKey string) (*domain.PaymentRun, error) {
	var r *domain.PaymentRun
	err := s.withTenant(ctx, func(tx pgx.Tx) error {
		var err error
		r, err = scanRun(tx.QueryRow(ctx, `SELECT `+runColumns+` FROM payment_runs WHERE run_id = $1 FOR UPDATE`, runID))
		if err != nil {
			return err
		}
		if r.IdempotencyKey != "" {
			if r.IdempotencyKey != idempotencyKey {
				return domain.ErrIdempotencyKeyMismatch
			}
			return nil
		}
		if r.Status != domain.StatusLocked {
			return domain.ErrInvalidTransition
		}
		r, err = scanRun(tx.QueryRow(ctx, `
			UPDATE payment_runs SET idempotency_key = $2, updated_at = NOW()
			WHERE run_id = $1
			RETURNING `+runColumns,
			runID, idempotencyKey,
		))
		return err
	})
	if errors.Is(err, pgx.ErrNoRows) || isInvalidUUID(err) {
		return nil, domain.ErrRunNotFound
	}
	if errors.Is(err, domain.ErrIdempotencyKeyMismatch) || errors.Is(err, domain.ErrInvalidTransition) {
		return nil, err
	}
	if err != nil {
		s.log.Error("pg BindSubmitKey failed", zap.Error(err))
		return nil, fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}
	return r, nil
}

// SubmitRun is idempotent on idempotency_key — negative-path scenario #1
// ("payment run replayed after timeout"). A repeat call on an already-
// SUBMITTED run with the SAME key is a no-op returning the current row; a
// different key is rejected by the caller (handler checks before calling
// this) rather than silently re-submitting.
func (s *PgStore) SubmitRun(ctx context.Context, runID, idempotencyKey, principalID string) (*domain.PaymentRun, error) {
	var r *domain.PaymentRun
	err := s.withTenant(ctx, func(tx pgx.Tx) error {
		var err error
		r, err = scanRun(tx.QueryRow(ctx, `
			UPDATE payment_runs SET status = 'SUBMITTED', idempotency_key = $2, submitted_at = NOW(), updated_at = NOW()
			WHERE run_id = $1 AND status = 'LOCKED'
			RETURNING `+runColumns,
			runID, idempotencyKey,
		))
		if err != nil {
			return err
		}
		return s.recordAndEnqueue(ctx, tx, r, domain.EventRunSubmitted, "", principalID)
	})
	if errors.Is(err, pgx.ErrNoRows) || isInvalidUUID(err) {
		return nil, domain.ErrInvalidTransition
	}
	if err != nil {
		s.log.Error("pg SubmitRun failed", zap.Error(err))
		return nil, fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}
	return r, nil
}

func (s *PgStore) CancelRun(ctx context.Context, runID string, req domain.CancelRunRequest, principalID string) (*domain.PaymentRun, error) {
	var r *domain.PaymentRun
	err := s.withTenant(ctx, func(tx pgx.Tx) error {
		var err error
		r, err = scanRun(tx.QueryRow(ctx, `
			UPDATE payment_runs SET status = 'CANCELLED', cancel_reason = $2, updated_at = NOW()
			WHERE run_id = $1 AND status IN ('DRAFT', 'VALIDATED')
			RETURNING `+runColumns,
			runID, req.Reason,
		))
		if err != nil {
			return err
		}
		return s.recordAndEnqueue(ctx, tx, r, domain.EventRunCancelled, req.Reason, principalID)
	})
	if errors.Is(err, pgx.ErrNoRows) || isInvalidUUID(err) {
		return nil, domain.ErrInvalidTransition
	}
	if err != nil {
		s.log.Error("pg CancelRun failed", zap.Error(err))
		return nil, fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}
	return r, nil
}

func (s *PgStore) CloseRun(ctx context.Context, runID string, req domain.CloseRunRequest, principalID string) (*domain.PaymentRun, error) {
	var r *domain.PaymentRun
	err := s.withTenant(ctx, func(tx pgx.Tx) error {
		var err error
		r, err = scanRun(tx.QueryRow(ctx, `
			UPDATE payment_runs SET status = 'COMPLETED', close_note = $2, closed_at = NOW(), updated_at = NOW()
			WHERE run_id = $1 AND status IN ('SETTLED', 'REJECTED', 'PARTIALLY_ACCEPTED', 'EXCEPTION')
			RETURNING `+runColumns,
			runID, req.Note,
		))
		if err != nil {
			return err
		}
		return s.recordAndEnqueue(ctx, tx, r, domain.EventRunCompleted, req.Note, principalID)
	})
	if errors.Is(err, pgx.ErrNoRows) || isInvalidUUID(err) {
		return nil, domain.ErrInvalidTransition
	}
	if err != nil {
		s.log.Error("pg CloseRun failed", zap.Error(err))
		return nil, fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}
	return r, nil
}

// ── reconciliation ───────────────────────────────────────────────────────────

// ReconcileInstruction inserts an append-only reconciliation event and
// updates the instruction's cached status. Relies on the migration's
// unique index on (instruction_id, provider_event_ref) for idempotency —
// negative-path scenario #2's real, buildable equivalent (see
// internal/domain's package doc). Returns applied=false, no error, if this
// exact event was already recorded.
func (s *PgStore) ReconcileInstruction(ctx context.Context, req domain.ReconcileInstructionRequest, principalID string) (*domain.RunInstruction, bool, error) {
	var i *domain.RunInstruction
	applied := true
	err := s.withTenant(ctx, func(tx pgx.Tx) error {
		var tenantID *string
		if err := tx.QueryRow(ctx, `SELECT tenant_id FROM run_instructions WHERE instruction_id = $1`, req.InstructionID).Scan(&tenantID); err != nil {
			if errors.Is(err, pgx.ErrNoRows) || isInvalidUUID(err) {
				return domain.ErrInstructionNotFound
			}
			return err
		}

		// ON CONFLICT DO NOTHING rather than catching the unique violation:
		// a failed INSERT would abort the transaction and the read-back
		// below would fail with 25P02.
		tag, err := tx.Exec(ctx, `
			INSERT INTO instruction_reconciliation_events (event_id, tenant_id, instruction_id, provider_event_ref, external_status, reason, recorded_by_principal_id)
			VALUES ($1, $2, $3, $4, $5, $6, $7)
			ON CONFLICT (instruction_id, provider_event_ref) DO NOTHING`,
			uuid.New().String(), tenantID, req.InstructionID, req.ProviderEventRef, req.ExternalStatus, req.Reason, principalID,
		)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			applied = false
			i, err = scanInstruction(tx.QueryRow(ctx, `SELECT `+instructionColumns+` FROM run_instructions WHERE instruction_id = $1`, req.InstructionID))
			return err
		}

		i, err = scanInstruction(tx.QueryRow(ctx, `
			UPDATE run_instructions SET status = $2, status_reason = $3 WHERE instruction_id = $1
			RETURNING `+instructionColumns,
			req.InstructionID, req.ExternalStatus, req.Reason,
		))
		if err != nil {
			return err
		}
		// The instruction's event and, for SETTLED, its accounting posting
		// request commit with the status change itself.
		return s.afterInstructionStatus(ctx, tx, i, req.Reason, principalID)
	})
	if errors.Is(err, domain.ErrInstructionNotFound) {
		return nil, false, domain.ErrInstructionNotFound
	}
	if err != nil {
		s.log.Error("pg ReconcileInstruction failed", zap.Error(err))
		return nil, false, fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}
	return i, applied, nil
}

func (s *PgStore) UpdateRunAggregateStatus(ctx context.Context, runID string, newStatus domain.RunStatus, principalID string) (*domain.PaymentRun, error) {
	var r *domain.PaymentRun
	err := s.withTenant(ctx, func(tx pgx.Tx) error {
		var err error
		r, err = scanRun(tx.QueryRow(ctx, `
			UPDATE payment_runs SET status = $2, updated_at = NOW()
			WHERE run_id = $1 AND status IN ('SUBMITTED', 'PENDING_UNKNOWN', 'ACCEPTED', 'REJECTED', 'PARTIALLY_ACCEPTED', 'EXCEPTION')
			RETURNING `+runColumns,
			runID, string(newStatus),
		))
		if err != nil {
			return err
		}
		return s.recordEvent(ctx, tx, r.TenantID, runID, "PAYMENT_RUN_STATUS_"+string(newStatus), "", principalID)
	})
	if errors.Is(err, pgx.ErrNoRows) || isInvalidUUID(err) {
		return nil, domain.ErrInvalidTransition
	}
	if err != nil {
		s.log.Error("pg UpdateRunAggregateStatus failed", zap.Error(err))
		return nil, fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}
	return r, nil
}

// RetryInstruction records that a retry was attempted — reusing the run's
// already-captured idempotency key rather than minting a new submission —
// without creating any new state. Only meaningful evidence, since there is
// no real provider to actually re-send to (see internal/domain's package
// doc).
func (s *PgStore) RetryInstruction(ctx context.Context, instructionID, principalID string) error {
	var runID string
	var tenantID *string
	err := s.withTenant(ctx, func(tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, `SELECT run_id, tenant_id FROM run_instructions WHERE instruction_id = $1`, instructionID).Scan(&runID, &tenantID); err != nil {
			if errors.Is(err, pgx.ErrNoRows) || isInvalidUUID(err) {
				return domain.ErrInstructionNotFound
			}
			return err
		}
		return s.recordEvent(ctx, tx, tenantID, runID, domain.EventInstructionRetried, instructionID, principalID)
	})
	if errors.Is(err, domain.ErrInstructionNotFound) {
		return domain.ErrInstructionNotFound
	}
	if err != nil {
		s.log.Error("pg RetryInstruction failed", zap.Error(err))
		return fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}
	return nil
}

// ── AP-08 settlement application ─────────────────────────────────────────────

func (s *PgStore) ListUnappliedPayables(ctx context.Context, instructionID string) ([]domain.InstructionPayable, error) {
	var out []domain.InstructionPayable
	err := s.withTenant(ctx, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT `+instructionPayableColumns+` FROM run_instruction_payables
			WHERE instruction_id = $1 AND payable_applied_at IS NULL
			ORDER BY payable_source, source_reference`, instructionID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			p, err := scanInstructionPayable(rows)
			if err != nil {
				return err
			}
			out = append(out, *p)
		}
		return rows.Err()
	})
	if isInvalidUUID(err) {
		return nil, nil
	}
	if err != nil {
		s.log.Error("pg ListUnappliedPayables failed", zap.Error(err))
		return nil, fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}
	return out, nil
}

func (s *PgStore) MarkPayableApplied(ctx context.Context, instructionID, payableSource, sourceReference string) error {
	err := s.withTenant(ctx, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `
			UPDATE run_instruction_payables SET payable_applied_at = NOW()
			WHERE instruction_id = $1 AND payable_source = $2 AND source_reference = $3 AND payable_applied_at IS NULL`,
			instructionID, payableSource, sourceReference,
		)
		return err
	})
	if err != nil {
		s.log.Error("pg MarkPayableApplied failed", zap.Error(err))
		return fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}
	return nil
}

// ── events ───────────────────────────────────────────────────────────────────

func (s *PgStore) ListEvents(ctx context.Context, runID string) ([]domain.RunEvent, error) {
	var out []domain.RunEvent
	err := s.withTenant(ctx, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT event_id, tenant_id, run_id, event_type, detail, actor_principal_id, created_at
			FROM run_events WHERE run_id = $1 ORDER BY created_at ASC`, runID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var e domain.RunEvent
			if err := rows.Scan(&e.EventID, &e.TenantID, &e.RunID, &e.EventType, &nullString{&e.Detail}, &e.ActorPrincipalID, &e.CreatedAt); err != nil {
				return err
			}
			out = append(out, e)
		}
		return rows.Err()
	})
	if isInvalidUUID(err) {
		return nil, nil
	}
	if err != nil {
		s.log.Error("pg ListEvents failed", zap.Error(err))
		return nil, fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}
	return out, nil
}
