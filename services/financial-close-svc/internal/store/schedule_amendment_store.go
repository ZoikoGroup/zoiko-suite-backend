package store

import (
	"context"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/jackc/pgx/v5"
	"go.uber.org/zap"

	"zoiko.io/financial-close-svc/internal/domain"
	svcmiddleware "zoiko.io/financial-close-svc/internal/middleware"
)

// Schedule amendments (ACC-07 AmendFutureSchedule, ACC-08 ModifyFutureSchedule; migration 000035, tracker PC-06).
//
// A request records the new terms as PENDING_APPROVAL and leaves the schedule as it is. A principal other than the requester
// approves it: the schedule takes the new terms and its schedule_version steps by one, in the transaction that marks the
// amendment APPROVED; or anyone with approve permission rejects it, with a reason. While an amendment is pending the
// schedule is not recognized. A schedule with recognized periods is amended only for a change in estimate: the recognized
// periods are preserved and the rest is re-spread over the remaining eligible periods (tracker PC-06a, migration 000038,
// domain.ComputeRespread); anything else goes to the Controller.
//
// Lock order, everywhere: the schedule row, then the amendment row. Recognition takes the schedule row FOR SHARE before it
// records an instance (CreateRecognitionInstance, CreatePrepaymentRecognition), so an approval and a recognition of the same
// schedule never interleave: whichever commits second sees the other.

// scheduleKindSQL names the tables and outcomes of one schedule kind. Every value is a constant chosen by kind, never caller
// input, so it is safe to place in SQL text.
type scheduleKindSQL struct {
	schedules, instances, amendmentFK string
	notFound, invalidTransition       error
	amendable                         [2]string
	requestCommand                    string
}

func scheduleSQL(kind string) (scheduleKindSQL, error) {
	switch kind {
	case domain.ScheduleKindAccrual:
		return scheduleKindSQL{
			schedules: "accrual_schedules", instances: "accrual_recognition_instances", amendmentFK: "accrual_schedule_id",
			notFound: domain.ErrAccrualNotFound, invalidTransition: domain.ErrInvalidAccrualTransition,
			amendable:      [2]string{domain.AccrualStatusApproved, domain.AccrualStatusActive},
			requestCommand: CommandRequestAccrualAmendment,
		}, nil
	case domain.ScheduleKindPrepayment:
		return scheduleKindSQL{
			schedules: "prepayment_schedules", instances: "prepayment_recognition_instances", amendmentFK: "prepayment_schedule_id",
			notFound: domain.ErrPrepaymentNotFound, invalidTransition: domain.ErrInvalidPrepaymentTransition,
			amendable:      [2]string{domain.PrepaymentStatusApproved, domain.PrepaymentStatusActive},
			requestCommand: CommandRequestPrepaymentModification,
		}, nil
	}
	return scheduleKindSQL{}, fmt.Errorf("unknown schedule kind %q", kind)
}

const scheduleAmendmentColumns = `
	amendment_id::text, tenant_id, legal_entity_id, schedule_kind, COALESCE(accrual_schedule_id, prepayment_schedule_id)::text,
	status, reason, from_schedule_version, previous_total_amount, previous_period_count, total_amount, period_count,
	proposed_by_principal_id, proposed_at, decided_by_principal_id, decided_at, decision_reason, resulting_schedule_version,
	change_class, recognized_amount, recognized_periods, eligible_periods`

func scanScheduleAmendment(row pgx.Row) (*domain.ScheduleAmendment, error) {
	var a domain.ScheduleAmendment
	if err := row.Scan(&a.AmendmentID, &a.TenantID, &a.LegalEntityID, &a.ScheduleKind, &a.ScheduleID,
		&a.Status, &a.Reason, &a.FromScheduleVersion, &a.PreviousTotalAmount, &a.PreviousPeriodCount, &a.TotalAmount, &a.PeriodCount,
		&a.ProposedByPrincipalID, &a.ProposedAt, &a.DecidedByPrincipalID, &a.DecidedAt, &a.DecisionReason, &a.ResultingScheduleVersion,
		&a.ChangeClass, &a.RecognizedAmount, &a.RecognizedPeriods, &a.EligiblePeriods,
	); err != nil {
		return nil, err
	}
	return &a, nil
}

func loadScheduleAmendment(ctx context.Context, tx pgx.Tx, a *domain.ScheduleAmendment, id string) error {
	got, err := scanScheduleAmendment(tx.QueryRow(ctx, `SELECT `+scheduleAmendmentColumns+` FROM schedule_amendments
		WHERE tenant_id = $1 AND amendment_id = $2`, tenantOf(ctx), id))
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.ErrScheduleAmendmentNotFound
	}
	if err != nil {
		return err
	}
	*a = *got
	return nil
}

type scheduleTerms struct {
	legalEntityID, status, currency string
	total                           float64
	periodCount, scheduleVersion    int
	rowVersion                      int64
}

// scheduleStart is the first fiscal period of a schedule (read under the lock lockScheduleTerms took).
func scheduleStart(ctx context.Context, tx pgx.Tx, k scheduleKindSQL, scheduleID string) (string, error) {
	var start string
	err := tx.QueryRow(ctx, `SELECT start_fiscal_period FROM `+k.schedules+` WHERE tenant_id = $1 AND schedule_id = $2`,
		tenantOf(ctx), scheduleID).Scan(&start)
	return start, err
}

// lockScheduleTerms locks the schedule row FOR UPDATE and reads its terms.
func lockScheduleTerms(ctx context.Context, tx pgx.Tx, k scheduleKindSQL, scheduleID string) (scheduleTerms, error) {
	var t scheduleTerms
	err := tx.QueryRow(ctx, `SELECT legal_entity_id, status, COALESCE(currency_code, ''), total_amount, period_count, schedule_version, version
		FROM `+k.schedules+` WHERE tenant_id = $1 AND schedule_id = $2 FOR UPDATE`, tenantOf(ctx), scheduleID).
		Scan(&t.legalEntityID, &t.status, &t.currency, &t.total, &t.periodCount, &t.scheduleVersion, &t.rowVersion)
	if errors.Is(err, pgx.ErrNoRows) {
		return t, k.notFound
	}
	return t, err
}

func (k scheduleKindSQL) isAmendable(status string) bool {
	return status == k.amendable[0] || status == k.amendable[1]
}

// recognizedPeriods reads every recognition instance of a schedule as (period, cents), oldest period first. The schedule
// row is locked by the caller, so no recognition can be recorded meanwhile.
func recognizedPeriods(ctx context.Context, tx pgx.Tx, k scheduleKindSQL, scheduleID string) ([]domain.RecognizedPeriod, error) {
	rows, err := tx.Query(ctx, `SELECT fiscal_period, (recognized_amount * 100)::bigint FROM `+k.instances+`
		WHERE tenant_id = $1 AND schedule_id = $2 ORDER BY fiscal_period`, tenantOf(ctx), scheduleID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []domain.RecognizedPeriod
	for rows.Next() {
		var rp domain.RecognizedPeriod
		if err := rows.Scan(&rp.Period, &rp.Cents); err != nil {
			return nil, err
		}
		out = append(out, rp)
	}
	return out, rows.Err()
}

// closedPeriodsOf returns a predicate that reports a period of the legal entity this service has recorded as no longer
// taking close journals at now (domain.FiscalPeriod.CloseJournalsAllowed). A period nobody registered is open, the same
// doctrine as the recognition handler.
func closedPeriodsOf(ctx context.Context, tx pgx.Tx, legalEntityID string, periods []string, now time.Time) (func(string) bool, error) {
	rows, err := tx.Query(ctx, `SELECT `+fiscalPeriodColumns+` FROM fiscal_periods
		WHERE tenant_id = $1 AND legal_entity_id = $2 AND period_name = ANY($3::text[])`, tenantOf(ctx), legalEntityID, periods)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	closed := map[string]bool{}
	for rows.Next() {
		var fp domain.FiscalPeriod
		if err := rows.Scan(&fp.FiscalPeriodID, &fp.TenantID, &fp.LegalEntityID, &fp.PeriodName, &fp.PeriodStart, &fp.PeriodEnd,
			&fp.CloseStatus, &fp.CloseLockedAt, &fp.EvidenceDocumentID, &fp.ReopenedAt, &fp.ReopenExpiresAt); err != nil {
			return nil, err
		}
		if !fp.CloseJournalsAllowed(now) {
			closed[fp.PeriodName] = true
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return func(p string) bool { return closed[p] }, nil
}

// respreadFor decides, under the schedule's lock, whether new terms (totalCents over periodCount periods) may replace the
// schedule's, and how: with nothing recognized, the even spread applies (zero Respread); with recognized periods, only a
// change in estimate is accepted and domain.ComputeRespread preserves them and spreads the rest.
func respreadFor(ctx context.Context, tx pgx.Tx, k scheduleKindSQL, t scheduleTerms, scheduleID, changeClass string,
	totalCents int64, periodCount int, now time.Time) (domain.Respread, error) {
	recognized, err := recognizedPeriods(ctx, tx, k, scheduleID)
	if err != nil || len(recognized) == 0 {
		return domain.Respread{RecognizedPeriods: []string{}, EligiblePeriods: []string{}}, err
	}
	if changeClass != domain.ChangeClassEstimate {
		return domain.Respread{}, domain.ErrScheduleChangeRoutedToController
	}
	start, err := scheduleStart(ctx, tx, k, scheduleID)
	if err != nil {
		return domain.Respread{}, err
	}
	horizon, err := domain.SchedulePeriods(start, periodCount)
	if err != nil {
		return domain.Respread{}, err
	}
	closed, err := closedPeriodsOf(ctx, tx, t.legalEntityID, horizon, now)
	if err != nil {
		return domain.Respread{}, err
	}
	return domain.ComputeRespread(totalCents, horizon, recognized, closed)
}

// amountCents is a NUMERIC(18,2) amount carried as float64, in cents.
func amountCents(v float64) int64 { return int64(math.Round(v * 100)) }

// nonNil makes an empty TEXT[] of a nil slice (pgx encodes nil as NULL; the columns are NOT NULL).
func nonNil(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

// ScheduleSpreadBasis returns the re-spread a schedule at scheduleVersion recognizes by: the decision of the APPROVED
// amendment that produced that version, when it preserved recognized periods. nil means the even spread of total_amount
// over period_count applies (no amendment, or one approved before anything was recognized).
func (s *PgStore) ScheduleSpreadBasis(ctx context.Context, kind, scheduleID string, scheduleVersion int) (*domain.SpreadBasis, error) {
	k, err := scheduleSQL(kind)
	if err != nil {
		return nil, err
	}
	tenantID := svcmiddleware.TenantFromContext(ctx)
	if tenantID == "" {
		return nil, domain.ErrIdentityMissing
	}
	var b *domain.SpreadBasis
	err = s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		var got domain.SpreadBasis
		err := tx.QueryRow(ctx, `SELECT resulting_schedule_version, recognized_periods, eligible_periods,
				((total_amount - recognized_amount) * 100)::bigint
			FROM schedule_amendments
			WHERE tenant_id = $1 AND `+k.amendmentFK+` = $2 AND status = $3 AND resulting_schedule_version = $4
			  AND cardinality(eligible_periods) > 0`,
			tenantID, scheduleID, domain.AmendmentStatusApproved, scheduleVersion).
			Scan(&got.ScheduleVersion, &got.RecognizedPeriods, &got.EligiblePeriods, &got.RemainingCents)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		b = &got
		return nil
	})
	return b, err
}

func pendingAmendmentExists(ctx context.Context, tx pgx.Tx, k scheduleKindSQL, scheduleID string) (bool, error) {
	var pending bool
	err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM schedule_amendments
		WHERE tenant_id = $1 AND `+k.amendmentFK+` = $2 AND status = $3)`,
		tenantOf(ctx), scheduleID, domain.AmendmentStatusPendingApproval).Scan(&pending)
	return pending, err
}

// RequestScheduleAmendment records a (ScheduleKind, ScheduleID, TotalAmount, PeriodCount, Reason, ProposedByPrincipalID,
// ProposedAt) as PENDING_APPROVAL under the caller's Idempotency-Key, after checking the If-Match version
// (domain.WithExpectedVersion). The schedule must be APPROVED or ACTIVE, have no recognized period and no other pending
// amendment. On return *a holds the recorded amendment; on a replay, the one the key first recorded.
func (s *PgStore) RequestScheduleAmendment(ctx context.Context, a *domain.ScheduleAmendment, idempotencyKey, requestHash string) (replay bool, err error) {
	k, err := scheduleSQL(a.ScheduleKind)
	if err != nil {
		return false, err
	}
	return s.createWithClaim(ctx, idempotencyKey, k.requestCommand, requestHash, targetScheduleAmendment, a.AmendmentID,
		func(tx pgx.Tx) error {
			if err := checkExpectedVersion(ctx, tx, k.schedules, a.ScheduleID); err != nil {
				return err
			}
			t, err := lockScheduleTerms(ctx, tx, k, a.ScheduleID)
			if err != nil {
				return err
			}
			if !k.isAmendable(t.status) {
				return k.invalidTransition
			}
			if a.ChangeClass == "" {
				a.ChangeClass = domain.ChangeClassUnspecified
			}
			// Checked now so a request that cannot be applied is refused at once; checked again at approval, because
			// periods can be recognized or closed in between.
			if _, err := respreadFor(ctx, tx, k, t, a.ScheduleID, a.ChangeClass, amountCents(a.TotalAmount), a.PeriodCount, a.ProposedAt); err != nil {
				return err
			}
			if pending, err := pendingAmendmentExists(ctx, tx, k, a.ScheduleID); err != nil {
				return err
			} else if pending {
				return domain.ErrScheduleAmendmentPending
			}
			if _, err := tx.Exec(ctx, `
				INSERT INTO schedule_amendments (
					amendment_id, tenant_id, legal_entity_id, schedule_kind, `+k.amendmentFK+`, status, reason,
					from_schedule_version, previous_total_amount, previous_period_count, total_amount, period_count,
					proposed_by_principal_id, proposed_at, change_class)
				SELECT $1, $2, $3, $4, $5, $6, $7, $8, s.total_amount, s.period_count, $9, $10, $11, $12, $14
				  FROM `+k.schedules+` s WHERE s.tenant_id = $13 AND s.schedule_id = $5`,
				a.AmendmentID, tenantOf(ctx), t.legalEntityID, a.ScheduleKind, a.ScheduleID, domain.AmendmentStatusPendingApproval,
				a.Reason, t.scheduleVersion, a.TotalAmount, a.PeriodCount, a.ProposedByPrincipalID, a.ProposedAt, tenantOf(ctx),
				a.ChangeClass); err != nil {
				if isUniqueViolation(err, "") {
					return domain.ErrScheduleAmendmentPending
				}
				return mapPgError(err)
			}
			return loadScheduleAmendment(ctx, tx, a, a.AmendmentID)
		},
		func(tx pgx.Tx, id string) error { return loadScheduleAmendment(ctx, tx, a, id) })
}

// lockPendingAmendment locks the schedule, then the amendment, and checks the amendment belongs to the schedule and is
// still pending. It returns the schedule's terms and the amendment as stored.
func lockPendingAmendment(ctx context.Context, tx pgx.Tx, k scheduleKindSQL, scheduleID, amendmentID string) (scheduleTerms, *domain.ScheduleAmendment, error) {
	t, err := lockScheduleTerms(ctx, tx, k, scheduleID)
	if err != nil {
		return t, nil, err
	}
	a, err := scanScheduleAmendment(tx.QueryRow(ctx, `SELECT `+scheduleAmendmentColumns+` FROM schedule_amendments
		WHERE tenant_id = $1 AND amendment_id = $2 AND `+k.amendmentFK+` = $3 FOR UPDATE`, tenantOf(ctx), amendmentID, scheduleID))
	if errors.Is(err, pgx.ErrNoRows) {
		return t, nil, domain.ErrScheduleAmendmentNotFound
	}
	if err != nil {
		return t, nil, mapPgError(err)
	}
	if a.Status != domain.AmendmentStatusPendingApproval {
		return t, nil, domain.ErrScheduleAmendmentNotPending
	}
	return t, a, nil
}

// ApproveScheduleAmendment applies a pending amendment: in one transaction, under the caller's Idempotency-Key, the
// amendment becomes APPROVED by principalID (who must not be its requester), the schedule takes its terms and steps
// schedule_version, and future-periods-amended is published. Refused if the schedule is no longer APPROVED or ACTIVE, if its
// terms changed since the request, or if a period was recognized meanwhile. On return *a holds the amendment as decided.
func (s *PgStore) ApproveScheduleAmendment(ctx context.Context, kind, scheduleID, amendmentID, principalID, note string, now time.Time,
	a *domain.ScheduleAmendment, idempotencyKey, requestHash string) (replay bool, err error) {
	k, err := scheduleSQL(kind)
	if err != nil {
		return false, err
	}
	load := func(tx pgx.Tx, id string) error { return loadScheduleAmendment(ctx, tx, a, id) }
	return s.transitionWithClaim(ctx, idempotencyKey, CommandApproveScheduleAmendment, requestHash, targetScheduleAmendment, amendmentID,
		func(tx pgx.Tx) error {
			t, cur, err := lockPendingAmendment(ctx, tx, k, scheduleID, amendmentID)
			if err != nil {
				return err
			}
			if cur.ProposedByPrincipalID == principalID {
				return domain.ErrSelfApproval
			}
			if !k.isAmendable(t.status) {
				return k.invalidTransition
			}
			if t.scheduleVersion != cur.FromScheduleVersion {
				return domain.ErrScheduleAmendmentStale
			}
			// Recomputed from what is recognized and closed now, not at request: that is what the new version preserves.
			rs, err := respreadFor(ctx, tx, k, t, scheduleID, cur.ChangeClass, amountCents(cur.TotalAmount), cur.PeriodCount, now)
			if err != nil {
				return err
			}
			tenantID := tenantOf(ctx)
			if _, err := tx.Exec(ctx, `UPDATE schedule_amendments
				SET status = $3, decided_by_principal_id = $4, decided_at = $5, decision_reason = NULLIF(btrim($6), ''),
				    resulting_schedule_version = from_schedule_version + 1,
				    recognized_amount = ($7::bigint)::numeric / 100, recognized_periods = $8::text[], eligible_periods = $9::text[]
				WHERE tenant_id = $1 AND amendment_id = $2`,
				tenantID, amendmentID, domain.AmendmentStatusApproved, principalID, now, note,
				rs.RecognizedCents, nonNil(rs.RecognizedPeriods), nonNil(rs.EligiblePeriods)); err != nil {
				return mapPgError(err)
			}
			// The terms are copied from the amendment row, so the database's own guard (trg_*_schedules_terms) compares
			// equal NUMERIC values.
			tag, err := tx.Exec(ctx, `UPDATE `+k.schedules+` s
				SET total_amount = a.total_amount, period_count = a.period_count, schedule_version = a.resulting_schedule_version
				FROM schedule_amendments a
				WHERE s.tenant_id = $1 AND s.schedule_id = $2 AND a.tenant_id = $1 AND a.amendment_id = $3`,
				tenantID, scheduleID, amendmentID)
			if err != nil {
				return mapPgError(err)
			}
			if tag.RowsAffected() != 1 {
				return k.invalidTransition
			}
			if err := load(tx, amendmentID); err != nil {
				return err
			}
			return s.enqueueScheduleAmended(ctx, tx, k, kind, tenantID, scheduleID, a, now)
		}, load)
}

// enqueueScheduleAmended publishes <accrual|prepayment>-schedule.future-periods-amended for the amendment a just approved
// (ACC-08 RecognitionScheduleModified; ACC-07 names no event for AmendFutureSchedule, the same fact is published for it).
// Amounts are NUMERIC text read from the rows, never a formatted float. The actor is the approver; the requester is
// amended_by_principal_id.
func (s *PgStore) enqueueScheduleAmended(ctx context.Context, tx pgx.Tx, k scheduleKindSQL, kind, tenantID, scheduleID string,
	a *domain.ScheduleAmendment, at time.Time) error {
	var previousTotal, total string
	if err := tx.QueryRow(ctx, `SELECT previous_total_amount::text, total_amount::text FROM schedule_amendments
		WHERE tenant_id = $1 AND amendment_id = $2`, tenantID, a.AmendmentID).Scan(&previousTotal, &total); err != nil {
		return err
	}
	data := map[string]any{
		"schedule_id":               scheduleID,
		"amendment_id":              a.AmendmentID,
		"reason":                    a.Reason,
		"previous_total_amount":     previousTotal,
		"total_amount":              total,
		"previous_period_count":     a.PreviousPeriodCount,
		"period_count":              a.PeriodCount,
		"previous_schedule_version": a.FromScheduleVersion,
		"schedule_version":          *a.ResultingScheduleVersion,
		"amended_by_principal_id":   a.ProposedByPrincipalID,
		"approved_by_principal_id":  *a.DecidedByPrincipalID,
		"amended_at":                at,
	}
	// PC-06a: why the terms changed and, for a re-spread, what was preserved and which periods carry the rest.
	var recognizedAmount string
	if err := tx.QueryRow(ctx, `SELECT recognized_amount::text FROM schedule_amendments WHERE tenant_id = $1 AND amendment_id = $2`,
		tenantID, a.AmendmentID).Scan(&recognizedAmount); err != nil {
		return err
	}
	data["change_class"], data["recognized_amount"] = a.ChangeClass, recognizedAmount
	data["recognized_periods"], data["eligible_periods"] = nonNil(a.RecognizedPeriods), nonNil(a.EligiblePeriods)
	if kind == domain.ScheduleKindPrepayment {
		f, err := prepaymentScheduleFacts(ctx, tx, tenantID, scheduleID)
		if err != nil {
			return err
		}
		data["legal_entity_id"], data["currency_code"], data["version"] = f.legalEntityID, f.currency, f.version
		data["recognized_total"], data["remaining_balance"] = f.recognized, f.remaining
		return s.enqueuePrepaymentEvent(ctx, tx, "future-periods-amended", tenantID, f.legalEntityID, scheduleID, *a.DecidedByPrincipalID, data)
	}
	legalEntityID, _, currency, err := accrualScheduleFacts(ctx, tx, tenantID, scheduleID)
	if err != nil {
		return err
	}
	var version int64
	if err := tx.QueryRow(ctx, `SELECT version FROM `+k.schedules+` WHERE tenant_id = $1 AND schedule_id = $2`, tenantID, scheduleID).Scan(&version); err != nil {
		return err
	}
	data["legal_entity_id"], data["currency_code"], data["version"] = legalEntityID, currency, version
	return s.enqueueAccrualEvent(ctx, tx, "future-periods-amended", tenantID, legalEntityID, scheduleID, *a.DecidedByPrincipalID, data)
}

// RejectScheduleAmendment marks a pending amendment REJECTED by principalID with reason, under the caller's Idempotency-Key.
// The schedule is untouched. Rejecting needs no second person: it changes nothing (a requester may withdraw their own).
func (s *PgStore) RejectScheduleAmendment(ctx context.Context, kind, scheduleID, amendmentID, principalID, reason string, now time.Time,
	a *domain.ScheduleAmendment, idempotencyKey, requestHash string) (replay bool, err error) {
	k, err := scheduleSQL(kind)
	if err != nil {
		return false, err
	}
	load := func(tx pgx.Tx, id string) error { return loadScheduleAmendment(ctx, tx, a, id) }
	return s.transitionWithClaim(ctx, idempotencyKey, CommandRejectScheduleAmendment, requestHash, targetScheduleAmendment, amendmentID,
		func(tx pgx.Tx) error {
			if _, _, err := lockPendingAmendment(ctx, tx, k, scheduleID, amendmentID); err != nil {
				return err
			}
			_, err := tx.Exec(ctx, `UPDATE schedule_amendments
				SET status = $3, decided_by_principal_id = $4, decided_at = $5, decision_reason = $6
				WHERE tenant_id = $1 AND amendment_id = $2`,
				tenantOf(ctx), amendmentID, domain.AmendmentStatusRejected, principalID, now, reason)
			return mapPgError(err)
		}, load)
}

// ListScheduleAmendments returns every amendment of a schedule, oldest first: its version history (ACC-08
// ExplainScheduleVersion) with the requests that were rejected or are pending.
func (s *PgStore) ListScheduleAmendments(ctx context.Context, kind, scheduleID string) ([]domain.ScheduleAmendment, error) {
	k, err := scheduleSQL(kind)
	if err != nil {
		return nil, err
	}
	tenantID := svcmiddleware.TenantFromContext(ctx)
	if tenantID == "" {
		return nil, domain.ErrIdentityMissing
	}
	out := []domain.ScheduleAmendment{}
	err = s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT `+scheduleAmendmentColumns+` FROM schedule_amendments
			WHERE tenant_id = $1 AND `+k.amendmentFK+` = $2 ORDER BY proposed_at, amendment_id`, tenantID, scheduleID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			a, err := scanScheduleAmendment(rows)
			if err != nil {
				return err
			}
			out = append(out, *a)
		}
		return rows.Err()
	})
	return out, mapPgError(err)
}

// ScheduleRecognitionBlocker reports why fiscalPeriod of a schedule may not be recognized now, or nil: an amendment is
// awaiting a decision (ErrScheduleAmendmentPending), or a period was recognized under terms an approved amendment has since
// replaced (ErrScheduleSpreadUndecided). A period already recognized is never blocked: recognizing it again is a replay that
// returns the recorded instance. The recognition handler asks before it posts a journal.
func (s *PgStore) ScheduleRecognitionBlocker(ctx context.Context, kind, scheduleID, fiscalPeriod string) error {
	k, err := scheduleSQL(kind)
	if err != nil {
		return err
	}
	tenantID := svcmiddleware.TenantFromContext(ctx)
	if tenantID == "" {
		return domain.ErrIdentityMissing
	}
	return s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		var replay bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM `+k.instances+`
			WHERE tenant_id = $1 AND schedule_id = $2 AND fiscal_period = $3)`, tenantID, scheduleID, fiscalPeriod).Scan(&replay); err != nil {
			return err
		}
		if replay {
			return nil
		}
		if pending, err := pendingAmendmentExists(ctx, tx, k, scheduleID); err != nil {
			return err
		} else if pending {
			return domain.ErrScheduleAmendmentPending
		}
		// An instance of an earlier version is expected when the current version's approved amendment preserved it
		// (PC-06a); one it did not preserve was recognized from replaced terms while the amendment was being approved.
		var superseded bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM `+k.instances+` i JOIN `+k.schedules+` s
				ON s.tenant_id = i.tenant_id AND s.schedule_id = i.schedule_id
			WHERE i.tenant_id = $1 AND i.schedule_id = $2 AND i.schedule_version <> s.schedule_version
			  AND NOT EXISTS (SELECT 1 FROM schedule_amendments a
			                   WHERE a.tenant_id = s.tenant_id AND a.`+k.amendmentFK+` = s.schedule_id AND a.status = $3
			                     AND a.resulting_schedule_version = s.schedule_version
			                     AND i.fiscal_period = ANY (a.recognized_periods)))`,
			tenantID, scheduleID, domain.AmendmentStatusApproved).Scan(&superseded); err != nil {
			return err
		}
		if superseded {
			return domain.ErrScheduleSpreadUndecided
		}
		return nil
	})
}

// lockScheduleForRecognition takes the schedule row FOR SHARE inside a recognition's transaction and returns its current
// schedule_version. An approval (FOR UPDATE) of the same schedule waits for the recognition to commit and then sees it.
func lockScheduleForRecognition(ctx context.Context, tx pgx.Tx, table, tenantID, scheduleID string) (int, error) {
	var v int
	err := tx.QueryRow(ctx, `SELECT schedule_version FROM `+table+` WHERE tenant_id = $1 AND schedule_id = $2 FOR SHARE`,
		tenantID, scheduleID).Scan(&v)
	return v, err
}

// recognitionScheduleVersion is the version recorded on a recognition instance: the one its amount was computed from, or,
// when the caller did not say (0), the schedule's current version.
func recognitionScheduleVersion(computedFrom, current int) int {
	if computedFrom < 1 {
		return current
	}
	return computedFrom
}

// warnSupersededRecognition logs a recognition whose amount was computed from terms an amendment replaced while its journal
// was being posted. The instance is still recorded (the journal is posted; its evidence must exist) under the version it
// used, and ScheduleRecognitionBlocker then refuses the schedule's further recognition (ErrScheduleSpreadUndecided).
func (s *PgStore) warnSupersededRecognition(kind, scheduleID, fiscalPeriod string, computedFrom, current int) {
	if computedFrom >= 1 && computedFrom != current && s.log != nil {
		s.log.Warn("recognition computed from superseded schedule terms; further recognition of this schedule is blocked (tracker PC-06a)",
			zap.String("schedule_kind", kind), zap.String("schedule_id", scheduleID), zap.String("fiscal_period", fiscalPeriod),
			zap.Int("computed_from_schedule_version", computedFrom), zap.Int("current_schedule_version", current))
	}
}
