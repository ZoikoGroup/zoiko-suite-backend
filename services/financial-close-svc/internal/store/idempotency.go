package store

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"zoiko.io/financial-close-svc/internal/domain"
	svcmiddleware "zoiko.io/financial-close-svc/internal/middleware"
)

// Command names recorded in command_idempotency (migration 000021). A key
// replays only the command it was first used for.
const (
	CommandCreateAccrual        = "CreateAccrual"
	CommandCreatePrepayment     = "CreateRecognitionSchedule"
	CommandCreateAllocationRule = "CreateAllocationRule"
	CommandStartRevaluation     = "StartRevaluation"

	// ACC-07 accrual lifecycle commands (SPEC_DEVIATIONS A11). Each claims
	// the same targetAccrualSchedule column CreateAccrual does; the command
	// name is what disambiguates a key reused for the wrong lifecycle step.
	CommandSubmitAccrual  = "SubmitAccrual"
	CommandApproveAccrual = "ApproveAccrual"
	CommandCancelAccrual  = "CancelAccrual"

	// ACC-08 prepayment lifecycle commands (SPEC_DEVIATIONS A11), the mirror
	// of the ACC-07 set above; each claims targetPrepaymentSchedule.
	CommandApprovePrepayment   = "ApprovePrepayment"
	CommandTerminatePrepayment = "TerminatePrepayment"

	// ACC-07 AmendFutureSchedule and ACC-08 ModifyFutureSchedule request an amendment, which a second person approves or
	// rejects (tracker PC-06, migration 000035). Each claims targetScheduleAmendment. The names differ from the retired
	// "AmendFutureSchedule"/"ModifyPrepayment" (which changed the schedule at once and claimed it), so a key first used
	// before PC-06 is answered with a conflict, never replayed as an amendment it did not create.
	CommandRequestAccrualAmendment       = "RequestAccrualAmendment"
	CommandRequestPrepaymentModification = "RequestPrepaymentModification"
	CommandApproveScheduleAmendment      = "ApproveScheduleAmendment"
	CommandRejectScheduleAmendment       = "RejectScheduleAmendment"

	// ACC-09 allocation rule lifecycle commands (SPEC_DEVIATIONS A11).
	// ApproveAllocationRule is a transition (claims the existing version's
	// id); SupersedeAllocationRule mints a new version each call, like
	// CreateAllocationRule, so it claims that new id instead.
	CommandApproveAllocationRule   = "ApproveAllocationRule"
	CommandSupersedeAllocationRule = "SupersedeAllocationRule"

	// ACC-10 FX revaluation approve (SPEC_DEVIATIONS A11). Post already has
	// its own idempotency (an already-POSTED run returns itself unchanged,
	// checked in the handler) and is not part of this claim.
	CommandApproveFXRevaluation = "ApproveFXRevaluation"

	// ACC-17's migration batch approve/certify command names were retired
	// along with its handlers and store methods — see SPEC_DEVIATIONS.md A9.

	// ACC-14 period transitions (SPEC_DEVIATIONS A11). Only the two simple,
	// single-UPDATE transitions are claimed; HardClose/Reclose/Reopen are
	// not — see the SPEC_DEVIATIONS note on why.
	CommandStartSoftClose   = "StartSoftClose"
	CommandEnterCloseReview = "EnterCloseReview"

	// ACC-06 RunSubledgerControl (tracker ID-01, migration 000028): a retry must return the original run, not append a second one.
	CommandRunSubledgerControl = "RunSubledgerControl"
	// ACC-18 VerifyTracePath (tracker ID-01, migration 000029): a retry returns the first verification, not a second record.
	CommandVerifyTracePath = "VerifyTracePath"
	// ACC-14 RequestReopen (tracker ID-01, migration 000030): a retry returns the request it created instead of 409 pending.
	CommandRequestReopen = "RequestReopen"
	// ACC-16 snapshot creates (tracker ID-01, migration 000031): a retry returns the first DRAFT, not a second one.
	CommandCreateFinancialSnapshot       = "CreateFinancialSnapshot"
	CommandCreateFinancialSnapshotFromTB = "CreateFinancialSnapshotFromTrialBalance"
	// ACC-16 SupersedeSnapshot (tracker PC-03h): a retry returns the first replacement, not a second DRAFT. The claim
	// names the replacement it created, like the creates; no migration, the column exists since 000031.
	CommandSupersedeFinancialSnapshot = "SupersedeFinancialSnapshot"
	// ACC-06 ReperformControl (tracker PC-04): a retry returns the first reperformance, not a second run. The claim names the
	// reperformance run it created; no new claim column, subledger_control_run_id exists since 000028.
	CommandReperformControl = "ReperformControl"
)

// Close gate modes (tracker PC-05b, migration 000039): each claims targetCloseGateMode.
const (
	CommandRequestCloseGateMode = "RequestCloseGateMode"
	CommandApproveCloseGateMode = "ApproveCloseGateMode"
	CommandRejectCloseGateMode  = "RejectCloseGateMode"
)

const targetCloseGateMode claimTarget = "close_gate_mode_id"

// claimTarget is the command_idempotency column naming what a command
// created. The column is always one of the constants below, never caller
// input, so it is safe to place in SQL text.
type claimTarget string

const (
	targetAccrualSchedule    claimTarget = "accrual_schedule_id"
	targetPrepaymentSchedule claimTarget = "prepayment_schedule_id"
	targetAllocationRule     claimTarget = "allocation_rule_version_id"
	targetFXRevaluationRun   claimTarget = "fx_revaluation_run_id"
	targetFiscalPeriod       claimTarget = "fiscal_period_id"
	targetControlRun         claimTarget = "subledger_control_run_id"
	targetTraceVerification  claimTarget = "trace_verification_id"
	targetReopenRequest      claimTarget = "reopen_request_id"
	targetFinancialSnapshot  claimTarget = "financial_snapshot_id"
	targetScheduleAmendment  claimTarget = "schedule_amendment_id"
)

// commandClaim is one command_idempotency row.
type commandClaim struct {
	Command     string
	RequestHash string
	TargetID    string
}

func lookupCommandClaim(ctx context.Context, tx pgx.Tx, tenantID, idempotencyKey string) (*commandClaim, error) {
	var c commandClaim
	err := tx.QueryRow(ctx, `
		SELECT command, request_hash,
		       COALESCE(accrual_schedule_id, prepayment_schedule_id,
		                allocation_rule_version_id, fx_revaluation_run_id,
		                migration_batch_id, fiscal_period_id, subledger_control_run_id,
		                trace_verification_id, reopen_request_id, financial_snapshot_id, schedule_amendment_id,
		                close_gate_mode_id)::text
		FROM command_idempotency
		WHERE tenant_id = $1 AND idempotency_key = $2
	`, tenantID, idempotencyKey).Scan(&c.Command, &c.RequestHash, &c.TargetID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &c, nil
}

// createWithClaim is the platform's command_idempotency rule for a command
// that creates one resource: in one transaction, either replay what an
// earlier use of the key created (load fills the caller's value from that
// resource), or perform insert and record the claim beside it, so a refused
// create never consumes its key and a committed one always leaves its claim.
//
// The same key for a different command or a different request body is
// ErrIdempotencyKeyConflict — it is never answered with another request's
// result. Two concurrent first attempts with one key race on the claim's
// primary key; the loser's transaction rolls back whole and the retry reads
// the winner's committed claim and replays it.
func (s *PgStore) createWithClaim(ctx context.Context, idempotencyKey, command, requestHash string, target claimTarget, targetID string,
	insert func(tx pgx.Tx) error, load func(tx pgx.Tx, id string) error) (replay bool, err error) {
	if idempotencyKey == "" {
		return false, domain.ErrIdempotencyKeyRequired
	}
	tenantID := svcmiddleware.TenantFromContext(ctx)
	if tenantID == "" {
		return false, domain.ErrIdentityMissing
	}
	attempt := func() (bool, error) {
		replayed := false
		err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
			claim, err := lookupCommandClaim(ctx, tx, tenantID, idempotencyKey)
			if err != nil {
				return err
			}
			if claim != nil {
				if claim.Command != command || claim.RequestHash != requestHash {
					return fmt.Errorf("%w: key %q was used for %s", domain.ErrIdempotencyKeyConflict, idempotencyKey, claim.Command)
				}
				replayed = true
				return load(tx, claim.TargetID)
			}
			if err := insert(tx); err != nil {
				return err
			}
			_, err = tx.Exec(ctx, fmt.Sprintf(`
				INSERT INTO command_idempotency (tenant_id, idempotency_key, command, request_hash, %s)
				VALUES ($1, $2, $3, $4, $5)`, target), tenantID, idempotencyKey, command, requestHash, targetID)
			return err
		})
		return replayed, err
	}
	replay, err = attempt()
	if isUniqueViolation(err, "command_idempotency_pkey") {
		replay, err = attempt()
	}
	return replay, mapPgError(err)
}

// transitionWithClaim is createWithClaim's rule applied to a command that
// moves an EXISTING resource instead of minting one: targetID is already
// known (the caller supplies it, e.g. from the URL), and perform is the
// guarded status transition rather than an INSERT. It cannot simply call
// createWithClaim, though: createWithClaim's own non-replay path never calls
// load, which is correct for a create (the caller's struct already holds
// everything it just inserted) but wrong here — the caller's struct reflects
// the resource's state BEFORE the transition, so after a genuinely new,
// successful transition the caller is left holding stale data (e.g. still
// DRAFT after a successful Submit) unless this also reloads it. So
// transitionWithClaim calls load(tx, targetID) once more after perform
// succeeds and the claim is recorded, in the same transaction.
//
// The same rules as createWithClaim otherwise apply: a refused transition
// rolls the whole attempt back and never claims the key; a replay loads what
// the first application left rather than re-running the transition. Because
// the resource id is caller-supplied, not generated, requestHash must fold
// the id in (the handler does this) so the same key reused against a
// different resource is a conflict rather than a silent replay of the first
// one.
func (s *PgStore) transitionWithClaim(ctx context.Context, idempotencyKey, command, requestHash string, target claimTarget, targetID string,
	perform func(tx pgx.Tx) error, load func(tx pgx.Tx, id string) error) (replay bool, err error) {
	if idempotencyKey == "" {
		return false, domain.ErrIdempotencyKeyRequired
	}
	tenantID := svcmiddleware.TenantFromContext(ctx)
	if tenantID == "" {
		return false, domain.ErrIdentityMissing
	}
	attempt := func() (bool, error) {
		replayed := false
		err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
			claim, err := lookupCommandClaim(ctx, tx, tenantID, idempotencyKey)
			if err != nil {
				return err
			}
			if claim != nil {
				if claim.Command != command || claim.RequestHash != requestHash {
					return fmt.Errorf("%w: key %q was used for %s", domain.ErrIdempotencyKeyConflict, idempotencyKey, claim.Command)
				}
				replayed = true
				return load(tx, claim.TargetID)
			}
			if err := perform(tx); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, fmt.Sprintf(`
				INSERT INTO command_idempotency (tenant_id, idempotency_key, command, request_hash, %s)
				VALUES ($1, $2, $3, $4, $5)`, target), tenantID, idempotencyKey, command, requestHash, targetID); err != nil {
				return err
			}
			return load(tx, targetID)
		})
		return replayed, err
	}
	replay, err = attempt()
	if isUniqueViolation(err, "command_idempotency_pkey") {
		replay, err = attempt()
	}
	return replay, mapPgError(err)
}

// isUniqueViolation reports PostgreSQL's unique-constraint error (23505) on
// the named constraint, or on any constraint when name is empty.
func isUniqueViolation(err error, name string) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23505" && (name == "" || pgErr.ConstraintName == name)
}

// CreateControlRunClaimed records a subledger control run under the caller's Idempotency-Key (tracker ID-01): the first use inserts the
// run (and its exception event, if any) and the claim in one transaction; a retry with the same key and request returns the run the
// first use recorded, appending nothing. replay reports which happened; on a replay *run is overwritten with the stored run.
func (s *PgStore) CreateControlRunClaimed(ctx context.Context, run *domain.SubledgerControlRun, correlationID, actorID, idempotencyKey, requestHash string) (bool, error) {
	return s.createWithClaim(ctx, idempotencyKey, CommandRunSubledgerControl, requestHash, targetControlRun, run.ControlRunID,
		func(tx pgx.Tx) error { return s.insertControlRun(ctx, tx, run, correlationID, actorID) },
		func(tx pgx.Tx, id string) error {
			got, err := scanSubledgerControlRun(tx.QueryRow(ctx, `SELECT `+subledgerControlRunColumns+`
				FROM subledger_control_runs WHERE tenant_id = $1 AND control_run_id = $2`, svcmiddleware.TenantFromContext(ctx), id))
			if err != nil {
				return err
			}
			*run = *got
			return nil
		})
}

// ReperformControlRunClaimed records run as the reperformance of priorID (ACC-06 ReperformControl, tracker PC-04) under the caller's
// Idempotency-Key. In ONE transaction it takes the control's lock, locks the prior run, checks domain.ControlReperformBlock (the prior
// is the control's latest run, uncertified, not already reperformed, and its exception, if any, is RESOLVED), inserts run pointing at
// the prior (publishing control-run.started, and subledger-control-exception if the reperformance still breaks), publishes
// control-run.reperformed and claims the key for run. run must measure the prior's control: same entity, period, subledger, book and
// control account. A retry under the same key returns the first reperformance; requestHash must fold in priorID (the handler does).
//
// The same request sent twice at once: both find no claim and the second waits on the control's lock; when it gets it, the prior is
// reperformed, by this very key, whose claim is now committed. That is a retry, so the attempt is rolled back and run again, and the
// second run replays instead of answering 409 (the PC-03h pattern).
func (s *PgStore) ReperformControlRunClaimed(ctx context.Context, priorID string, run *domain.SubledgerControlRun, correlationID, actorID, idempotencyKey, requestHash string) (bool, error) {
	replay, err := s.reperformControlRunOnce(ctx, priorID, run, correlationID, actorID, idempotencyKey, requestHash)
	if errors.Is(err, errReperformRacedItsRetry) {
		replay, err = s.reperformControlRunOnce(ctx, priorID, run, correlationID, actorID, idempotencyKey, requestHash)
	}
	return replay, err
}

// errReperformRacedItsRetry: the prior was reperformed, while this attempt waited for it, by a request under the same key.
var errReperformRacedItsRetry = errors.New("control run reperformed concurrently under the same idempotency key")

// errReperformMeasuresAnotherControl: a reperformance must measure exactly the prior run's control. Only a caller bug reaches it.
var errReperformMeasuresAnotherControl = errors.New("reperformance does not measure the prior run's control")

func (s *PgStore) reperformControlRunOnce(ctx context.Context, priorID string, run *domain.SubledgerControlRun, correlationID, actorID, idempotencyKey, requestHash string) (bool, error) {
	tenantID := svcmiddleware.TenantFromContext(ctx)
	load := func(tx pgx.Tx, id string) error {
		got, err := scanSubledgerControlRun(tx.QueryRow(ctx, `SELECT `+subledgerControlRunColumns+`
			FROM subledger_control_runs WHERE tenant_id = $1 AND control_run_id = $2`, tenantID, id))
		if err != nil {
			return err
		}
		*run = *got
		return nil
	}
	return s.createWithClaim(ctx, idempotencyKey, CommandReperformControl, requestHash, targetControlRun, run.ControlRunID,
		func(tx pgx.Tx) error {
			byID := `SELECT ` + subledgerControlRunColumns + ` FROM subledger_control_runs WHERE tenant_id = $1 AND control_run_id = $2`
			prior, err := scanSubledgerControlRun(tx.QueryRow(ctx, byID, tenantID, priorID))
			if errors.Is(err, pgx.ErrNoRows) {
				return domain.ErrNoControlRunForScope
			}
			if err != nil {
				return err
			}
			if err := controlKeyLock(ctx, tx, tenantID, prior.LegalEntityID, prior.FiscalPeriod, prior.Subledger, prior.BookID); err != nil {
				return err
			}
			if prior, err = scanSubledgerControlRun(tx.QueryRow(ctx, byID+` FOR UPDATE`, tenantID, priorID)); err != nil {
				return err
			}
			if _, reperformed, err := controlRunFollowUps(ctx, tx, tenantID, priorID); err != nil {
				return err
			} else if reperformed {
				if claim, err := lookupCommandClaim(ctx, tx, tenantID, idempotencyKey); err != nil {
					return err
				} else if claim != nil {
					return errReperformRacedItsRetry
				}
			}
			if err := controlReperformCheck(ctx, tx, tenantID, prior); err != nil {
				return err
			}
			if run.LegalEntityID != prior.LegalEntityID || run.FiscalPeriod != prior.FiscalPeriod || run.Subledger != prior.Subledger ||
				run.BookID != prior.BookID || run.ControlAccountCode != prior.ControlAccountCode {
				return errReperformMeasuresAnotherControl
			}
			run.ReperformanceOfRunID = priorID
			if err := s.insertControlRun(ctx, tx, run, correlationID, actorID); err != nil {
				return err
			}
			return s.enqueueFact(ctx, tx, "control-run", "reperformed", tenantID, run.LegalEntityID, run.ControlRunID, correlationID, actorID, map[string]any{
				"control_run_id":              run.ControlRunID,
				"reperformance_of_run_id":     priorID,
				"legal_entity_id":             run.LegalEntityID,
				"fiscal_period":               run.FiscalPeriod,
				"subledger":                   run.Subledger,
				"book_id":                     run.BookID,
				"control_account_code":        run.ControlAccountCode,
				"prior_status":                prior.Status,
				"status":                      run.Status,
				"subledger_total_amount":      run.SubledgerTotalAmount,
				"gl_control_balance_amount":   run.GLControlBalanceAmount,
				"difference_amount":           run.DifferenceAmount,
				"reperformed_by_principal_id": run.RunByPrincipalID,
				"reperformed_at":              run.RunAt,
			})
		}, load)
}

// ReplayControlRun answers a RunSubledgerControl retry BEFORE the handler recomputes anything: the stored run when the key was already
// used for the same request (so a retry does not depend on the ledger and subledger services being reachable again), nil when the key
// is unused, and ErrIdempotencyKeyConflict when it was used for something else.
func (s *PgStore) ReplayControlRun(ctx context.Context, idempotencyKey, requestHash string) (*domain.SubledgerControlRun, error) {
	return s.replayControlRunCommand(ctx, CommandRunSubledgerControl, idempotencyKey, requestHash)
}

// ReplayControlReperformance is ReplayControlRun for ReperformControl (tracker PC-04): the stored reperformance when the key was
// already used for the same request, nil when unused, ErrIdempotencyKeyConflict otherwise.
func (s *PgStore) ReplayControlReperformance(ctx context.Context, idempotencyKey, requestHash string) (*domain.SubledgerControlRun, error) {
	return s.replayControlRunCommand(ctx, CommandReperformControl, idempotencyKey, requestHash)
}

func (s *PgStore) replayControlRunCommand(ctx context.Context, command, idempotencyKey, requestHash string) (*domain.SubledgerControlRun, error) {
	tenantID := svcmiddleware.TenantFromContext(ctx)
	if tenantID == "" {
		return nil, domain.ErrIdentityMissing
	}
	var out *domain.SubledgerControlRun
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		claim, err := lookupCommandClaim(ctx, tx, tenantID, idempotencyKey)
		if err != nil || claim == nil {
			return err
		}
		if claim.Command != command || claim.RequestHash != requestHash {
			return fmt.Errorf("%w: key %q was used for %s", domain.ErrIdempotencyKeyConflict, idempotencyKey, claim.Command)
		}
		out, err = scanSubledgerControlRun(tx.QueryRow(ctx, `SELECT `+subledgerControlRunColumns+`
			FROM subledger_control_runs WHERE tenant_id = $1 AND control_run_id = $2`, tenantID, claim.TargetID))
		return err
	})
	return out, mapPgError(err)
}

// checkExpectedVersion enforces expected_version (tracker ID-01, migration 000032) inside a command's own transaction: the schedule is
// locked and its version compared with the one the caller read (If-Match). A missing row is left to the command's own not-found
// handling. table is one of two constants, never caller input.
func checkExpectedVersion(ctx context.Context, tx pgx.Tx, table, scheduleID string) error {
	want, ok := domain.ExpectedVersion(ctx)
	if !ok {
		return domain.ErrExpectedVersionRequired
	}
	var have int64
	err := tx.QueryRow(ctx, `SELECT version FROM `+table+` WHERE tenant_id = $1 AND schedule_id = $2 FOR UPDATE`,
		svcmiddleware.TenantFromContext(ctx), scheduleID).Scan(&have)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if have != want {
		return domain.ErrStaleVersion
	}
	return nil
}
